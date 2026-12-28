// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Package availability checks whether a block device can be opened without blocking, using sysfs and device-mapper status.
package availability

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/siderolabs/go-blockdevice/v2/devicemapper"
)

// DRBDMajor is the Linux block major reserved for DRBD devices.
const DRBDMajor = 147

// ErrDeviceUnavailable reports a known veto to probing a block device.
// A nil availability result is not a guarantee that a subsequent I/O will finish.
var ErrDeviceUnavailable = errors.New("block device unavailable")

var errTopologyLimit = errors.New("device topology cycle or limit")

type mapStatus interface {
	// TargetTypes must not wait for the backing devices, as it is called before they are checked.
	TargetTypes(devicemapper.DeviceID) (devicemapper.Status, error)
	Status(devicemapper.DeviceID) (devicemapper.Status, error)
}

// A provider without the optional queries gets the conservative checks.
type (
	mapTable interface {
		Table(devicemapper.DeviceID) ([]devicemapper.Target, error)
	}
	mapDependencies interface {
		Dependencies(devicemapper.DeviceID) ([]uint64, error)
	}
)

// Checker inspects sysfs topology and live map status without opening the target.
// A checker does not cache results; callers should recheck before each risky operation.
type Checker struct {
	status  mapStatus
	sysRoot string
}

// NewChecker constructs an inspector for a sysfs root and DM status provider.
// sysRoot is /sys in production; alternate roots permit synthetic topology checks.
func NewChecker(sysRoot string, status mapStatus) *Checker {
	return &Checker{sysRoot: sysRoot, status: status}
}

// CheckPath inspects an existing block path (including aliases) before opening it.
// It stats the target node but does not open or read media from the target.
// readOnly is for read-only probes: a failed mirror leg can still receive writes.
func CheckPath(path string, readOnly bool) error {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return err
	}

	if st.Mode&unix.S_IFMT != unix.S_IFBLK {
		return fmt.Errorf("%s is not a block device", path)
	}

	return NewChecker("/sys", linuxMapStatus{}).checkDevice(st.Rdev, readOnly)
}

type linuxMapStatus struct{}

var (
	_ mapTable        = linuxMapStatus{}
	_ mapDependencies = linuxMapStatus{}
)

func (linuxMapStatus) TargetTypes(id devicemapper.DeviceID) (devicemapper.Status, error) {
	control, err := devicemapper.NewControl()
	if err != nil {
		return devicemapper.Status{}, fmt.Errorf("open device-mapper control: %w", err)
	}
	defer control.Close() //nolint:errcheck

	return control.TargetTypes(id)
}

func (linuxMapStatus) Dependencies(id devicemapper.DeviceID) ([]uint64, error) {
	control, err := devicemapper.NewControl()
	if err != nil {
		return nil, fmt.Errorf("open device-mapper control: %w", err)
	}
	defer control.Close() //nolint:errcheck

	return control.Dependencies(id)
}

func (linuxMapStatus) Status(id devicemapper.DeviceID) (devicemapper.Status, error) {
	control, err := devicemapper.NewControl()
	if err != nil {
		return devicemapper.Status{}, fmt.Errorf("open device-mapper control: %w", err)
	}
	defer control.Close() //nolint:errcheck

	return control.Status(id)
}

func (linuxMapStatus) Table(id devicemapper.DeviceID) ([]devicemapper.Target, error) {
	control, err := devicemapper.NewControl()
	if err != nil {
		return nil, fmt.Errorf("open device-mapper control: %w", err)
	}
	defer control.Close() //nolint:errcheck

	return control.Table(id)
}

// CheckDevice inspects the current sysfs topology of a device number.
// The result is a snapshot, not an I/O reservation or an identity lease.
func (c *Checker) CheckDevice(dev uint64) error {
	return c.checkDevice(dev, false)
}

// CheckDeviceForRead checks a device number for a read-only probe.
func (c *Checker) CheckDeviceForRead(dev uint64) error {
	return c.checkDevice(dev, true)
}

func (c *Checker) checkDevice(dev uint64, readOnly bool) error {
	return c.check(dev, &traversal{
		visiting:  make(map[uint64]bool),
		seen:      make(map[uint64]bool),
		completed: make(map[traversalKey]error),
		readOnly:  readOnly,
	}, false)
}

const (
	maxDepth = 32
	maxNodes = 1024
)

type traversalKey struct {
	dev      uint64
	drbdOnly bool
}

type traversal struct {
	visiting  map[uint64]bool
	seen      map[uint64]bool
	completed map[traversalKey]error
	readOnly  bool
}

// drbdOnly traverses a deliberately out-of-service device without judging
// its health: DRBD is still prohibited even below that device.
func (c *Checker) check(dev uint64, walk *traversal, drbdOnly bool) error {
	if unix.Major(dev) == DRBDMajor {
		return fmt.Errorf("DRBD device %s: %w", formatDev(dev), ErrDeviceUnavailable)
	}

	if len(walk.visiting) >= maxDepth || walk.visiting[dev] {
		return fmt.Errorf("%w at %s", errTopologyLimit, formatDev(dev))
	}

	key := traversalKey{dev: dev, drbdOnly: drbdOnly}
	if result, ok := walk.completed[key]; ok {
		return result
	}

	if !walk.seen[dev] && len(walk.seen) >= maxNodes {
		return fmt.Errorf("%w at %s", errTopologyLimit, formatDev(dev))
	}

	walk.seen[dev] = true

	walk.visiting[dev] = true
	defer delete(walk.visiting, dev)

	result := c.checkNode(dev, walk, drbdOnly)
	// Cycle and depth errors depend on the current ancestry, not only the device.
	if !errors.Is(result, errTopologyLimit) {
		walk.completed[key] = result
	}

	return result
}

func (c *Checker) checkNode(dev uint64, walk *traversal, drbdOnly bool) error {
	path := c.devPath(dev)

	resolvedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}

	identity, err := readAttr(resolvedPath, "dev")
	if err != nil {
		return err
	}

	if identity != formatDev(dev) {
		return fmt.Errorf("device identity changed at %s", path)
	}

	partition, err := exists(resolvedPath, "partition")
	if err != nil {
		return err
	}

	if partition {
		parent, parentErr := readDev(filepath.Dir(resolvedPath))
		if parentErr != nil {
			return fmt.Errorf("partition parent of %s: %w", path, parentErr)
		}

		return c.check(parent, walk, drbdOnly)
	}

	slaves, err := os.ReadDir(filepath.Join(resolvedPath, "slaves"))
	if err != nil {
		return err
	}

	if drbdOnly {
		return c.checkSlaves(resolvedPath, slaves, walk, true, false)
	}

	handled, mapErr := c.checkMap(resolvedPath, slaves, walk)
	if handled || mapErr != nil {
		return mapErr
	}

	if err := checkSCSIState(resolvedPath); err != nil {
		return err
	}

	md, mdErr := checkMDState(resolvedPath, walk.readOnly)
	if mdErr != nil {
		return mdErr
	}

	return c.checkSlaves(resolvedPath, slaves, walk, false, md)
}

// checkMap checks a device-mapper device along with its slaves, and reports whether the device is one.
func (c *Checker) checkMap(path string, slaves []os.DirEntry, walk *traversal) (bool, error) {
	if dm, err := exists(path, "dm"); !dm || err != nil {
		return false, err
	}

	if err := checkMapSuspension(path); err != nil {
		return true, err
	}

	id, err := mapID(path)
	if err != nil {
		return true, err
	}

	if c.status == nil {
		return true, fmt.Errorf("missing device-mapper status provider for %s", path)
	}

	types, err := queryMap(path, id, c.status.TargetTypes)
	if err != nil {
		return true, err
	}

	if types.InactiveTable() {
		if slaves, err = c.liveSlaves(path, id, slaves); err != nil {
			return true, err
		}
	}

	if len(slaves) == 0 {
		for _, target := range types.Targets {
			if target.Type != "zero" && target.Type != "error" {
				return true, fmt.Errorf("device-mapper device %s has no backing devices: %w", path, ErrDeviceUnavailable)
			}
		}

		return true, nil
	}

	return true, c.checkMapSlaves(path, id, types.Targets, slaves, walk)
}

func (c *Checker) checkMapSlaves(path string, id devicemapper.DeviceID, types []devicemapper.Target, slaves []os.DirEntry, walk *traversal) error {
	// The status of some targets waits for metadata I/O (e.g. "thin"), so only query it for
	// the targets which need it to tell the usable slaves.
	if !slices.ContainsFunc(types, func(target devicemapper.Target) bool {
		return target.Type == "multipath" || target.Type == "raid" || target.Type == "mirror" && walk.readOnly
	}) {
		return c.checkSlaves(path, slaves, walk, false, false)
	}

	status, err := queryMap(path, id, c.status.Status)
	if err != nil {
		return err
	}

	for _, target := range status.Targets {
		if target.Type == "multipath" {
			return c.checkMultipath(path, status.Targets, slaves, walk)
		}
	}

	if handled, err := c.checkRaidMap(path, id, status.Targets, slaves, walk); handled || err != nil {
		return err
	}

	return c.checkSlaves(path, slaves, walk, false, false)
}

func queryMap(path string, id devicemapper.DeviceID, query func(devicemapper.DeviceID) (devicemapper.Status, error)) (devicemapper.Status, error) {
	status, err := query(id)
	if err != nil {
		return status, fmt.Errorf("device-mapper status %s: %w", id, err)
	}

	if status.Suspended() {
		return status, fmt.Errorf("device-mapper device %s suspended: %w", path, ErrDeviceUnavailable)
	}

	if len(status.Targets) == 0 {
		return status, fmt.Errorf("device-mapper device %s has no live targets: %w", path, ErrDeviceUnavailable)
	}

	return status, nil
}

// liveSlaves drops the slaves which only the inactive table uses: the kernel links the devices
// of a table when it is loaded, not when it goes live.
func (c *Checker) liveSlaves(path string, id devicemapper.DeviceID, slaves []os.DirEntry) ([]os.DirEntry, error) {
	provider, ok := c.status.(mapDependencies)
	if !ok {
		return slaves, nil
	}

	deps, err := provider.Dependencies(id)
	if err != nil {
		return nil, fmt.Errorf("device-mapper dependencies %s: %w", id, err)
	}

	unlinked := make(map[uint64]bool, len(deps))
	for _, dev := range deps {
		unlinked[dev] = true
	}

	var live, dangling []os.DirEntry

	for _, slave := range slaves {
		dev, gone, err := readSlave(path, slave.Name())

		switch {
		case gone:
			dangling = append(dangling, slave)
		case err != nil:
			return nil, err
		case unlinked[dev]:
			live = append(live, slave)

			delete(unlinked, dev)
		}
	}

	if len(unlinked) == 0 {
		return live, nil
	}

	// A dangling link has no device number, so any of them may belong to a removed live device.
	for dev := range unlinked {
		if len(dangling) == 0 || !c.devMissing(dev) {
			return nil, fmt.Errorf("live dependency %s absent from slaves of %s", formatDev(dev), path)
		}
	}

	return append(live, dangling...), nil
}

func (c *Checker) checkSlaves(path string, slaves []os.DirEntry, walk *traversal, drbdOnly, md bool) error {
	members := make([]mdMember, 0, len(slaves))

	for _, slave := range slaves {
		var member mdMember

		if md {
			var err error

			if member, err = readMDMember(path, slave.Name(), walk.readOnly); err != nil {
				return err
			}

			members = append(members, member)
		}

		optional := drbdOnly || member.out

		child, gone, err := readSlave(path, slave.Name())
		if err == nil {
			err = c.check(child, walk, optional)
			gone = c.pathDeleted(child, err)
		}

		switch {
		case gone && optional:
		case gone:
			// Not os.ErrNotExist: the checked device itself still exists.
			return fmt.Errorf("dependency %s of %s is removed: %w", slave.Name(), path, ErrDeviceUnavailable)
		case err != nil:
			return err
		}
	}

	if md {
		return checkMDRedundancy(path, members)
	}

	return nil
}

func (c *Checker) devPath(dev uint64) string {
	return filepath.Join(c.sysRoot, "dev", "block", formatDev(dev))
}

func (c *Checker) devMissing(dev uint64) bool {
	_, err := filepath.EvalSymlinks(c.devPath(dev))

	return errors.Is(err, os.ErrNotExist)
}

// pathDeleted reports whether a check failed because the device itself is gone,
// rather than one of its attributes or dependencies.
func (c *Checker) pathDeleted(dev uint64, err error) bool {
	return errors.Is(err, os.ErrNotExist) && c.devMissing(dev)
}

func mapID(path string) (devicemapper.DeviceID, error) {
	uuid, err := readAttr(path, "dm", "uuid")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return devicemapper.DeviceID{}, err
	}

	if uuid != "" {
		return devicemapper.ByUUID(uuid), nil
	}

	name, err := readAttr(path, "dm", "name")
	if err != nil {
		return devicemapper.DeviceID{}, err
	}

	if name == "" {
		return devicemapper.DeviceID{}, fmt.Errorf("device-mapper device %s has no name or UUID", path)
	}

	return devicemapper.ByName(name), nil
}

func checkMapSuspension(path string) error {
	state, err := readAttr(path, "dm", "suspended")
	if err != nil {
		return err
	}

	switch state {
	case "0":
		return nil
	case "1":
		return fmt.Errorf("device-mapper device %s suspended: %w", path, ErrDeviceUnavailable)
	default:
		return fmt.Errorf("invalid suspension state for %s", path)
	}
}

func checkSCSIState(path string) error {
	// device/state exists on other transports too; only SCSI defines this vocabulary.
	subsystem, err := os.Readlink(filepath.Join(path, "device", "subsystem"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	if filepath.Base(subsystem) != "scsi" {
		return nil
	}

	state, err := readAttr(path, "device", "state")
	if err != nil {
		return err
	}

	switch state {
	case "running":
		return nil
	case "offline", "blocked", "quiesce", "deleted", "cancel", "transport-offline":
		return fmt.Errorf("device %s transport offline: %w", path, ErrDeviceUnavailable)
	default:
		return fmt.Errorf("unknown SCSI transport state for %s: %q", path, state)
	}
}

// readAttr reads a sysfs attribute without its trailing newline.
func readAttr(elem ...string) (string, error) {
	data, err := os.ReadFile(filepath.Join(elem...))

	return strings.TrimSpace(string(data)), err
}

func exists(elem ...string) (bool, error) {
	_, err := os.Stat(filepath.Join(elem...))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	return err == nil, err
}

func formatDev(dev uint64) string {
	return fmt.Sprintf("%d:%d", unix.Major(dev), unix.Minor(dev))
}

// readSlave reads the device number of a slave. A deleted device can leave a dangling
// link while its holder still reports it: gone is set only for a missing link target,
// not for a missing dev file.
func readSlave(path, name string) (dev uint64, gone bool, err error) {
	resolved, err := filepath.EvalSymlinks(filepath.Join(path, "slaves", name))
	if err != nil {
		return 0, errors.Is(err, os.ErrNotExist), err
	}

	dev, err = readDev(resolved)

	return dev, false, err
}

func readDev(path string) (uint64, error) {
	raw, err := readAttr(path, "dev")
	if err != nil {
		return 0, err
	}

	return parseDev(raw)
}

func parseDev(s string) (uint64, error) {
	major, minor, ok := strings.Cut(s, ":")
	if !ok {
		return 0, fmt.Errorf("invalid device number %q", s)
	}

	maj, err := strconv.ParseUint(major, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid major %q: %w", major, err)
	}

	minorNumber, err := strconv.ParseUint(minor, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid minor %q: %w", minor, err)
	}

	return unix.Mkdev(uint32(maj), uint32(minorNumber)), nil
}

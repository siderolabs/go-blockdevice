// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package block

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/siderolabs/go-blockdevice/v2/devicemapper"
)

// DRBDMajor is the Linux block major reserved for DRBD devices.
const DRBDMajor = 147

// ErrDeviceUnavailable reports a known veto to probing a block device.
// A nil availability result is not a guarantee that a subsequent I/O will finish.
var ErrDeviceUnavailable = errors.New("block device unavailable")

var (
	errDRBD          = errors.New("DRBD device")
	errTopologyLimit = errors.New("device topology cycle or limit")
)

type mapStatus interface {
	Status(devicemapper.DeviceID) (devicemapper.Status, error)
}

// AvailabilityChecker inspects sysfs topology and live map status without opening the target.
// A checker does not cache results; callers should recheck before each risky operation.
type AvailabilityChecker struct {
	status  mapStatus
	sysRoot string
}

// NewAvailabilityChecker constructs an inspector for a sysfs root and DM status provider.
// sysRoot is /sys in production; alternate roots permit synthetic topology checks.
func NewAvailabilityChecker(sysRoot string, status interface {
	Status(devicemapper.DeviceID) (devicemapper.Status, error)
},
) *AvailabilityChecker {
	return &AvailabilityChecker{sysRoot: sysRoot, status: status}
}

// CheckAvailability inspects an existing block path (including aliases) before opening it.
// It stats the target node but does not open or read media from the target.
func CheckAvailability(path string) error {
	return checkPath(path, false)
}

// CheckReadAvailability is for read-only probes. A failed mirror leg can still receive writes.
func CheckReadAvailability(path string) error {
	return checkPath(path, true)
}

func checkPath(path string, readOnly bool) error {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return err
	}

	if st.Mode&unix.S_IFMT != unix.S_IFBLK {
		return fmt.Errorf("%s is not a block device", path)
	}

	return NewAvailabilityChecker("/sys", linuxMapStatus{}).checkDevice(st.Rdev, readOnly)
}

type linuxMapStatus struct{}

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
func (c *AvailabilityChecker) CheckDevice(dev uint64) error {
	return c.checkDevice(dev, false)
}

// CheckDeviceForRead checks a device number for a read-only probe.
func (c *AvailabilityChecker) CheckDeviceForRead(dev uint64) error {
	return c.checkDevice(dev, true)
}

func (c *AvailabilityChecker) checkDevice(dev uint64, readOnly bool) error {
	return c.check(dev, &availabilityWalk{
		visiting:  make(map[uint64]bool),
		seen:      make(map[uint64]bool),
		completed: make(map[availabilityKey]error),
		readOnly:  readOnly,
	}, false)
}

const (
	maxAvailabilityDepth = 32
	maxAvailabilityNodes = 1024
)

type availabilityKey struct {
	dev      uint64
	drbdOnly bool
}

type availabilityWalk struct {
	visiting  map[uint64]bool
	seen      map[uint64]bool
	completed map[availabilityKey]error
	readOnly  bool
}

// drbdOnly traverses a deliberately out-of-service MD member without judging
// its health: DRBD is still prohibited even below that member.
func (c *AvailabilityChecker) check(dev uint64, walk *availabilityWalk, drbdOnly bool) error {
	if unix.Major(dev) == DRBDMajor {
		return fmt.Errorf("device %d:%d: %w", unix.Major(dev), unix.Minor(dev), errors.Join(ErrDeviceUnavailable, errDRBD))
	}

	if len(walk.visiting) >= maxAvailabilityDepth || walk.visiting[dev] {
		return fmt.Errorf("%w at %d:%d", errTopologyLimit, unix.Major(dev), unix.Minor(dev))
	}

	key := availabilityKey{dev: dev, drbdOnly: drbdOnly}
	if result, ok := walk.completed[key]; ok {
		return result
	}

	if !walk.seen[dev] && len(walk.seen) >= maxAvailabilityNodes {
		return fmt.Errorf("%w at %d:%d", errTopologyLimit, unix.Major(dev), unix.Minor(dev))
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

func (c *AvailabilityChecker) checkNode(dev uint64, walk *availabilityWalk, drbdOnly bool) error {
	number := fmt.Sprintf("%d:%d", unix.Major(dev), unix.Minor(dev))
	path := filepath.Join(c.sysRoot, "dev", "block", number)

	resolvedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}

	identity, err := os.ReadFile(filepath.Join(resolvedPath, "dev"))
	if err != nil {
		return err
	}

	if strings.TrimSpace(string(identity)) != number {
		return fmt.Errorf("device identity changed at %s", path)
	}

	if _, err = os.Stat(filepath.Join(resolvedPath, "partition")); err == nil {
		parent, parentErr := readDev(filepath.Dir(resolvedPath))
		if parentErr != nil {
			return fmt.Errorf("partition parent of %s: %w", path, parentErr)
		}

		return c.check(parent, walk, drbdOnly)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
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

	md, mdErr := checkMDState(resolvedPath)
	if mdErr != nil {
		return mdErr
	}

	return c.checkSlaves(resolvedPath, slaves, walk, false, md)
}

func (c *AvailabilityChecker) checkMap(path string, slaves []os.DirEntry, walk *availabilityWalk) (bool, error) {
	_, statErr := os.Stat(filepath.Join(path, "dm"))
	if errors.Is(statErr, os.ErrNotExist) {
		return false, nil
	}

	if statErr != nil {
		return false, statErr
	}

	if err := checkMapSuspension(path); err != nil {
		return false, err
	}

	id, err := mapID(path)
	if err != nil {
		return false, err
	}

	if c.status == nil {
		return false, fmt.Errorf("missing device-mapper status provider for %s", path)
	}

	status, err := c.status.Status(id)
	if err != nil {
		return false, fmt.Errorf("device-mapper status %s: %w", id, err)
	}

	if status.Suspended() {
		return false, fmt.Errorf("device-mapper device %s suspended: %w", path, ErrDeviceUnavailable)
	}

	targets := status.Targets
	if len(targets) == 0 {
		return false, fmt.Errorf("device-mapper device %s has no live targets: %w", path, ErrDeviceUnavailable)
	}

	if len(slaves) == 0 {
		for _, target := range targets {
			if target.Type != "zero" && target.Type != "error" {
				return false, fmt.Errorf("device-mapper device %s has no backing devices: %w", path, ErrDeviceUnavailable)
			}
		}

		return false, nil
	}

	for _, target := range targets {
		if target.Type == "multipath" {
			return true, c.checkMultipath(path, targets, slaves, walk)
		}
	}

	return c.checkRaidMap(path, id, targets, slaves, walk)
}

func checkMDState(path string) (bool, error) {
	_, err := os.Stat(filepath.Join(path, "md"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	state, err := readMDState(filepath.Join(path, "md", "array_state"), func(state string) bool {
		return state == "write-pending"
	})
	if err != nil {
		return false, err
	}

	switch state {
	case "readonly", "read-auto", "clean", "active", "active-idle":
		return true, nil
	default:
		return false, fmt.Errorf("non-serving MD array %s: %w", path, ErrDeviceUnavailable)
	}
}

func (c *AvailabilityChecker) checkSlaves(path string, slaves []os.DirEntry, walk *availabilityWalk, drbdOnly, md bool) error {
	usable := 0

	for _, slave := range slaves {
		out := false

		if md {
			memberOut, err := mdMemberOutOfService(path, slave.Name())
			if err != nil {
				return err
			}

			out = memberOut
		}

		child, err := readDev(filepath.Join(path, "slaves", slave.Name()))
		if err != nil {
			if out && errors.Is(err, os.ErrNotExist) {
				continue
			}

			return err
		}

		if out {
			if err := c.check(child, walk, true); err != nil {
				return err
			}

			continue
		}

		if err := c.check(child, walk, drbdOnly); err != nil {
			return err
		}

		usable++
	}

	if md && usable == 0 {
		return fmt.Errorf("MD array %s has no usable members: %w", path, ErrDeviceUnavailable)
	}

	return nil
}

func (c *AvailabilityChecker) multipathMembers(path string, slaves []os.DirEntry, walk *availabilityWalk) (map[uint64]bool, bool, error) {
	members := make(map[uint64]bool, len(slaves))
	dangling := false

	for _, slave := range slaves {
		link := filepath.Join(path, "slaves", slave.Name())

		resolved, err := filepath.EvalSymlinks(link)
		if errors.Is(err, os.ErrNotExist) {
			// A deleted path can leave a dangling slave link while DM still
			// reports it. Only the missing link target is optional, not its dev file.
			dangling = true

			continue
		}

		if err != nil {
			return nil, false, err
		}

		dev, err := readDev(resolved)
		if err != nil {
			return nil, false, err
		}

		members[dev] = true
		// Failed paths need no transport check, but no DRBD dependency may
		// hide behind an inactive route.
		if err := c.check(dev, walk, true); err != nil {
			if !errors.Is(err, os.ErrNotExist) || !c.deletedMultipathPath(dev) {
				return nil, false, err
			}
		}
	}

	return members, dangling, nil
}

func (c *AvailabilityChecker) multipathRegion(path string, target devicemapper.Target, members map[uint64]bool, dangling bool) ([]uint64, error) {
	if target.Type != "multipath" {
		return nil, fmt.Errorf("unexpected target %q for %s", target.Type, path)
	}

	statusPaths, err := devicemapper.MultipathStatusPaths(target.Params)
	if err != nil {
		return nil, fmt.Errorf("multipath status %s: %w", path, err)
	}

	var region []uint64

	for _, statusPath := range statusPaths {
		dev, err := parseDev(statusPath.Device)
		if err != nil {
			return nil, err
		}

		// Check status numbers even for failed paths with no sysfs entry.
		if unix.Major(dev) == DRBDMajor {
			return nil, fmt.Errorf("device %s: %w", statusPath.Device, errors.Join(ErrDeviceUnavailable, errDRBD))
		}

		if !statusPath.Active {
			continue
		}

		if !members[dev] {
			if dangling && c.deletedMultipathPath(dev) {
				continue
			}

			return nil, fmt.Errorf("multipath active path %s not in slaves of %s", statusPath.Device, path)
		}

		region = append(region, dev)
	}

	return region, nil
}

func (c *AvailabilityChecker) deletedMultipathPath(dev uint64) bool {
	link := filepath.Join(c.sysRoot, "dev", "block", fmt.Sprintf("%d:%d", unix.Major(dev), unix.Minor(dev)))
	_, err := filepath.EvalSymlinks(link)

	return errors.Is(err, os.ErrNotExist)
}

func (c *AvailabilityChecker) checkMultipath(path string, targets []devicemapper.Target, slaves []os.DirEntry, walk *availabilityWalk) error {
	members, dangling, err := c.multipathMembers(path, slaves, walk)
	if err != nil {
		return err
	}

	paths := make([][]uint64, 0, len(targets))
	for _, target := range targets {
		region, err := c.multipathRegion(path, target, members, dangling)
		if err != nil {
			return err
		}

		paths = append(paths, region)
	}

	for i, region := range paths {
		usable := false

		for _, dev := range region {
			if err := c.check(dev, walk, false); err == nil {
				usable = true
			} else if errors.Is(err, os.ErrNotExist) && c.deletedMultipathPath(dev) {
				continue
			} else if !errors.Is(err, ErrDeviceUnavailable) {
				return err
			}
		}

		if !usable {
			return fmt.Errorf("multipath target at sector %d of %s has no usable paths: %w", targets[i].SectorStart, path, ErrDeviceUnavailable)
		}
	}

	return nil
}

func mdMemberOutOfService(path, name string) (bool, error) {
	state, err := readMDState(filepath.Join(path, "md", "dev-"+name, "state"), func(state string) bool {
		return mdFlag(state, "blocked") && !mdFlag(state, "faulty") && !mdFlag(state, "spare")
	})
	if err != nil {
		return false, err
	}

	if mdFlag(state, "faulty") || mdFlag(state, "spare") {
		slot, err := os.ReadFile(filepath.Join(path, "md", "dev-"+name, "slot"))
		if err != nil {
			return false, err
		}

		switch strings.TrimSpace(string(slot)) {
		case "none":
			return true, nil
		case "journal":
			if mdFlag(state, "faulty") {
				return true, nil
			}
		}
		// A failed member may still occupy an active slot until MD evicts it.
	}

	if mdFlag(state, "blocked") {
		return false, fmt.Errorf("MD member %s blocked: %w", name, ErrDeviceUnavailable)
	}

	return false, nil
}

func mdFlag(state, flag string) bool {
	for part := range strings.SplitSeq(state, ",") {
		if part == flag {
			return true
		}
	}

	return false
}

// Only retry states that MD can leave without intervention; a lasting veto remains bounded.
func readMDState(path string, retry func(string) bool) (string, error) {
	for retries := 4; ; retries-- {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}

		state := strings.TrimSpace(string(data))
		if retries == 0 || !retry(state) {
			return state, nil
		}

		time.Sleep(10 * time.Millisecond)
	}
}

func mapID(path string) (devicemapper.DeviceID, error) {
	uuid, err := os.ReadFile(filepath.Join(path, "dm", "uuid"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return devicemapper.DeviceID{}, err
	}

	if id := strings.TrimSpace(string(uuid)); id != "" {
		return devicemapper.ByUUID(id), nil
	}

	name, err := os.ReadFile(filepath.Join(path, "dm", "name"))
	if err != nil {
		return devicemapper.DeviceID{}, err
	}

	if id := strings.TrimSpace(string(name)); id != "" {
		return devicemapper.ByName(id), nil
	}

	return devicemapper.DeviceID{}, fmt.Errorf("device-mapper device %s has no name or UUID", path)
}

func checkMapSuspension(path string) error {
	state, err := os.ReadFile(filepath.Join(path, "dm", "suspended"))
	if err != nil {
		return err
	}

	switch strings.TrimSpace(string(state)) {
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

	state, err := os.ReadFile(filepath.Join(path, "device", "state"))
	if err != nil {
		return err
	}

	switch strings.TrimSpace(string(state)) {
	case "running":
		return nil
	case "offline", "blocked", "quiesce", "deleted", "cancel", "transport-offline":
		return fmt.Errorf("device %s transport offline: %w", path, ErrDeviceUnavailable)
	default:
		return fmt.Errorf("unknown SCSI transport state for %s: %q", path, strings.TrimSpace(string(state)))
	}
}

func readDev(path string) (uint64, error) {
	data, err := os.ReadFile(filepath.Join(path, "dev"))
	if err != nil {
		return 0, err
	}

	return parseDev(strings.TrimSpace(string(data)))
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

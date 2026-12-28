// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package devicemapper

import (
	"fmt"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/siderolabs/go-blockdevice/v2/internal/dmioctl"
)

// ControlPath is the path of the device-mapper control device.
const ControlPath = "/dev/mapper/control"

// Initial buffer size for commands which have the kernel write a reply.
const listBufferSize = 16 * 1024

// Control is an open handle for the device-mapper control device.
type Control struct {
	f *os.File
}

// NewControl opens the device-mapper control device.
//
// The returned Control should be closed.
func NewControl() (*Control, error) {
	f, err := os.OpenFile(ControlPath, os.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to open the device-mapper control device: %w", err)
	}

	return &Control{f: f}, nil
}

// Close the control device.
func (c *Control) Close() error {
	return c.f.Close()
}

// Version returns the version of the device-mapper driver in the kernel.
func (c *Control) Version() (Version, error) {
	payload, err := dmioctl.Payload{}.Build()
	if err != nil {
		return Version{}, err
	}

	if err = c.ioctl(dmioctl.VersionRequest, payload); err != nil {
		return Version{}, fmt.Errorf("failed to query the device-mapper version: %w", err)
	}

	header := dmioctl.Header(payload)

	return Version{
		Major: header.Get_version_major(),
		Minor: header.Get_version_minor(),
		Patch: header.Get_version_patch(),
	}, nil
}

// CreateDevice creates a device-mapper device, gives it the table and resumes it, so that the
// device is live when the call returns.
//
// If the table can't be loaded, the device is removed again rather than left behind without one.
func (c *Control) CreateDevice(id DeviceID, targets []Target, opts ...TableOption) error {
	if err := c.command(dmioctl.DevCreateRequest, id, 0, nil); err != nil {
		return fmt.Errorf("failed to create device-mapper device %s: %w", id, err)
	}

	if err := c.loadAndResume(id, targets, opts...); err != nil {
		if removeErr := c.RemoveDevice(id); removeErr != nil {
			return fmt.Errorf("%w (removing the device failed as well: %w)", err, removeErr)
		}

		return err
	}

	return nil
}

// ReloadDevice replaces the table of an existing device-mapper device and resumes it.
//
// The filesystem on the device, if any, is not frozen while the table is swapped.
func (c *Control) ReloadDevice(id DeviceID, targets []Target, opts ...TableOption) error {
	return c.loadAndResume(id, targets, opts...)
}

// RemoveDevice removes a device-mapper device.
//
// Removing a device which doesn't exist fails with unix.ENXIO, and removing one which is held open
// fails with unix.EBUSY.
//
// A device which was only just created is held open for as long as whatever watches block devices
// takes to probe it, so a caller removing a device it has just made should expect unix.EBUSY and
// retry: this is the race 'dmsetup remove --retry' exists for.
func (c *Control) RemoveDevice(id DeviceID) error {
	if err := c.command(dmioctl.DevRemoveRequest, id.lookup(), 0, nil); err != nil {
		return fmt.Errorf("failed to remove device-mapper device %s: %w", id, err)
	}

	return nil
}

// ListDevices returns every device-mapper device in the kernel.
func (c *Control) ListDevices() ([]DeviceInfo, error) {
	for size := listBufferSize; size <= maxListBufferSize; size *= 2 {
		payload, err := dmioctl.Payload{MinSize: size}.Build()
		if err != nil {
			return nil, err
		}

		if err = c.ioctl(dmioctl.ListDevicesRequest, payload); err != nil {
			return nil, fmt.Errorf("failed to list device-mapper devices: %w", err)
		}

		if dmioctl.Header(payload).Get_flags()&dmioctl.BufferFullFlag != 0 {
			// the reply didn't fit, so try again with a bigger buffer
			continue
		}

		entries, err := dmioctl.ParseNameList(payload)
		if err != nil {
			return nil, fmt.Errorf("failed to parse the device-mapper device list: %w", err)
		}

		devices := make([]DeviceInfo, 0, len(entries))

		for _, entry := range entries {
			devices = append(devices, DeviceInfo{
				Name:  entry.Name,
				DevNo: entry.Dev,
			})
		}

		return devices, nil
	}

	return nil, fmt.Errorf("failed to list device-mapper devices: the reply exceeds %d bytes", maxListBufferSize)
}

// Table returns the live table of a device-mapper device, as 'dmsetup table' shows it.
//
// A device which has no live table yields no targets.
//
// The parameters of some targets carry secrets: the table of a "crypt" target holds the volume key,
// in hex, unless it was loaded from the kernel keyring. The kernel is asked to wipe its copy of the
// reply, and the buffer the reply is read into is cleared once it has been parsed; the parameters
// returned are Go strings, though, which can't be wiped: they stay in memory until they are garbage
// collected. The caller should not log or keep the parameters of such targets.
func (c *Control) Table(id DeviceID) ([]Target, error) {
	status, err := c.readTargets(id, dmioctl.StatusTableFlag|dmioctl.SecureDataFlag, "table", dmioctl.ParseTargets)

	return status.Targets, err
}

// Status returns live target status (as in 'dmsetup status'), not the table parameters.
// A device without a live table yields no targets. This reads metadata via the control
// device and does not open the mapped block device. NoFlush avoids flushing
// target changes; the ioctl may still block on kernel locks, and on I/O to the backing
// devices for some targets, e.g. "thin".
func (c *Control) Status(id DeviceID) (Status, error) {
	return c.readTargets(id, dmioctl.NoFlushFlag, "status", dmioctl.ParseTargets)
}

// TargetTypes returns the live targets and device flags like Status, but with no target parameters.
//
// It is built from the table, which the targets format from memory: unlike Status, it does not
// wait for I/O to the backing devices.
func (c *Control) TargetTypes(id DeviceID) (Status, error) {
	return c.readTargets(id, dmioctl.StatusTableFlag|dmioctl.SecureDataFlag, "target types", dmioctl.ParseTargetTypes)
}

// Dependencies returns the device numbers of the devices the live table of a device-mapper device uses.
func (c *Control) Dependencies(id DeviceID) ([]uint64, error) {
	var devs []uint64

	err := c.query(id, dmioctl.TableDepsRequest, 0, "dependencies", func(payload []byte) error {
		deps, err := dmioctl.ParseDeps(payload)
		if err != nil {
			return err
		}

		devs = make([]uint64, 0, len(deps))

		for _, dep := range deps {
			devs = append(devs, unix.Mkdev(dmioctl.DecodeDev(dep)))
		}

		return nil
	})

	return devs, err
}

func (c *Control) readTargets(id DeviceID, flags uint32, description string, parse func([]byte) ([]dmioctl.Target, error)) (Status, error) {
	var status Status

	err := c.query(id, dmioctl.TableStatusRequest, flags, description, func(payload []byte) error {
		parsed, err := parse(payload)
		if err != nil {
			return err
		}

		status = Status{Flags: dmioctl.Header(payload).Get_flags(), Targets: make([]Target, 0, len(parsed))}

		for _, target := range parsed {
			status.Targets = append(status.Targets, Target{
				Type:        target.Type,
				Params:      target.Params,
				SectorStart: target.SectorStart,
				Length:      target.Length,
			})
		}

		return nil
	})

	return status, err
}

// query runs a command which has the kernel write a reply, growing the buffer until the reply fits.
func (c *Control) query(id DeviceID, request uintptr, flags uint32, description string, parse func([]byte) error) error {
	for size := listBufferSize; size <= maxListBufferSize; size *= 2 {
		retry, err := c.queryWithBuffer(id, request, size, flags, parse)
		if err != nil {
			return fmt.Errorf("failed to read the %s of device-mapper device %s: %w", description, id, err)
		}

		if !retry {
			return nil
		}
	}

	return fmt.Errorf("failed to read the %s of device-mapper device %s: the reply exceeds %d bytes", description, id, maxListBufferSize)
}

func (c *Control) queryWithBuffer(id DeviceID, request uintptr, size int, flags uint32, parse func([]byte) error) (bool, error) {
	lookup := id.lookup()

	payload, err := dmioctl.Payload{
		Name:    lookup.Name,
		UUID:    lookup.UUID,
		Flags:   flags,
		MinSize: size,
	}.Build()
	if err != nil {
		return false, err
	}

	defer clear(payload)

	if err = c.ioctl(request, payload); err != nil {
		return false, err
	}

	if dmioctl.Header(payload).Get_flags()&dmioctl.BufferFullFlag != 0 {
		// the reply didn't fit, so try again with a bigger buffer
		return true, nil
	}

	return false, parse(payload)
}

// loadAndResume loads a table as the inactive table of the device and then resumes the device,
// which is what makes the kernel swap the new table in.
func (c *Control) loadAndResume(id DeviceID, targets []Target, opts ...TableOption) error {
	var options tableOptions

	for _, opt := range opts {
		opt(&options)
	}

	if err := c.command(dmioctl.TableLoadRequest, id.lookup(), options.flags(), targets); err != nil {
		return fmt.Errorf("failed to load the table of device-mapper device %s: %w", id, err)
	}

	// a resume is DevSuspendRequest without the suspend flag; the kernel suspends the device
	// itself, if it isn't suspended already, before swapping the table in
	//
	// that implicit suspend freezes the filesystem on the device unless it is told not to, which
	// would block every writer to a mounted filesystem for the duration of the call; the tables
	// loaded here only remap sectors, so there is nothing for a freeze to make consistent
	if err := c.command(dmioctl.DevSuspendRequest, id.lookup(), dmioctl.SkipLockfsFlag, nil); err != nil {
		return fmt.Errorf("failed to resume device-mapper device %s: %w", id, err)
	}

	return nil
}

// command assembles a payload and runs one ioctl with it.
func (c *Control) command(request uintptr, id DeviceID, flags uint32, targets []Target) error {
	payload, err := dmioctl.Payload{
		Name:    id.Name,
		UUID:    id.UUID,
		Targets: encodeTargets(targets),
		Flags:   flags,
	}.Build()
	if err != nil {
		return err
	}

	return c.ioctl(request, payload)
}

func encodeTargets(targets []Target) []dmioctl.Target {
	if len(targets) == 0 {
		return nil
	}

	encoded := make([]dmioctl.Target, 0, len(targets))

	for _, target := range targets {
		encoded = append(encoded, dmioctl.Target{
			Type:        target.Type,
			Params:      target.Params,
			SectorStart: target.SectorStart,
			Length:      target.Length,
		})
	}

	return encoded
}

func (c *Control) ioctl(request uintptr, payload []byte) error {
	_, _, errno := unix.Syscall(
		unix.SYS_IOCTL,
		c.f.Fd(),
		request,
		uintptr(unsafe.Pointer(&payload[0])),
	)

	runtime.KeepAlive(c)
	runtime.KeepAlive(payload)

	if errno != 0 {
		return errno
	}

	return nil
}

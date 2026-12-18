// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package mapping

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"golang.org/x/sys/unix"

	"github.com/siderolabs/go-blockdevice/v2/devicemapper"
	"github.com/siderolabs/go-blockdevice/v2/encryption"
)

const (
	// teardownTimeout bounds the attempts to close a mapping in Teardown.
	teardownTimeout = 10 * time.Second

	// teardownRetryInterval is the wait between the attempts while the mapping is busy.
	teardownRetryInterval = 100 * time.Millisecond
)

// Verify checks the live table of the mapped device against the expected mapping.
func Verify(name string, expected Expected) error {
	control, err := devicemapper.NewControl()
	if err != nil {
		return err
	}

	defer control.Close() //nolint:errcheck

	targets, err := control.Table(devicemapper.ByName(name))
	if err != nil {
		return err
	}

	return Check(targets, expected)
}

// DeviceNumber returns the "major:minor" of the device, or an empty string if it isn't a block device.
func DeviceNumber(path string) (string, error) {
	var st unix.Stat_t

	if err := unix.Stat(path, &st); err != nil {
		return "", fmt.Errorf("failed to stat %q: %w", path, err)
	}

	if st.Mode&unix.S_IFMT != unix.S_IFBLK {
		// cryptsetup maps a regular file through a loop device it sets up itself
		return "", nil
	}

	return fmt.Sprintf("%d:%d", unix.Major(st.Rdev), unix.Minor(st.Rdev)), nil
}

// DeviceSize returns the size of the device (or of the regular file), in bytes.
func DeviceSize(path string) (uint64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}

	defer f.Close() //nolint:errcheck

	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, fmt.Errorf("failed to get the size of %q: %w", path, err)
	}

	return uint64(size), nil
}

// Disable replaces the table of the mapped device with an 'error' target of the same size, so
// that it fails every I/O.
func Disable(name string) error {
	control, err := devicemapper.NewControl()
	if err != nil {
		return err
	}

	defer control.Close() //nolint:errcheck

	targets, err := control.Table(devicemapper.ByName(name))
	if err != nil {
		return err
	}

	var length uint64

	for _, target := range targets {
		length = max(length, target.SectorStart+target.Length)
	}

	if length == 0 {
		// no table, so nothing to serve I/O from
		return nil
	}

	return control.ReloadDevice(devicemapper.ByName(name), []devicemapper.Target{{Type: "error", Length: length}})
}

// Remove removes the mapped device through the device-mapper; a device which is already gone
// counts as removed.
func Remove(name string) error {
	control, err := devicemapper.NewControl()
	if err != nil {
		return err
	}

	defer control.Close() //nolint:errcheck

	if err = control.RemoveDevice(devicemapper.ByName(name)); err != nil && !errors.Is(err, unix.ENXIO) {
		return err
	}

	return nil
}

// Teardown gets rid of a mapping which failed verification, so that it doesn't stay around to be
// picked up as an open one.
//
// The table of the mapping is replaced with an 'error' target first, so that the mapping fails
// every I/O even if it can't be removed. Then the mapping is closed with closeFn, retrying while
// it is busy (see CloseWithRetries), and removed through the device-mapper directly if that fails.
// Teardown doesn't give up when the context of the caller is done.
func Teardown(ctx context.Context, name string, closeFn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), teardownTimeout)
	defer cancel()

	disableErr := Disable(name)

	err := CloseWithRetries(
		ctx,
		teardownRetryInterval,
		func() error { return closeFn(ctx) },
		func() error { return Remove(name) },
	)

	if err != nil && disableErr != nil {
		return fmt.Errorf("%w (disabling the mapping failed as well: %w)", err, disableErr)
	}

	return err
}

// CloseWithRetries runs closeFn until it succeeds, for as long as it reports the device as busy
// (encryption.ErrDeviceBusy) and the context isn't done, and then falls back to removeFn.
//
// A device which was only just created is held open for as long as whatever watches block devices
// takes to probe it, hence the retries.
func CloseWithRetries(ctx context.Context, interval time.Duration, closeFn, removeFn func() error) error {
	var err error

	for {
		if err = closeFn(); err == nil {
			return nil
		}

		if !errors.Is(err, encryption.ErrDeviceBusy) {
			break
		}

		select {
		case <-ctx.Done():
		case <-time.After(interval):
			continue
		}

		break
	}

	if removeErr := removeFn(); removeErr != nil {
		return fmt.Errorf("%w (removing the device-mapper device failed as well: %w)", err, removeErr)
	}

	return nil
}

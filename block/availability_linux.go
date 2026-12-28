// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package block

import "github.com/siderolabs/go-blockdevice/v2/block/internal/availability"

// DRBDMajor is the Linux block major reserved for DRBD devices.
const DRBDMajor = availability.DRBDMajor

// ErrDeviceUnavailable reports a known veto to probing a block device.
// A nil availability result is not a guarantee that a subsequent I/O will finish.
var ErrDeviceUnavailable = availability.ErrDeviceUnavailable

// CheckAvailability inspects an existing block path (including aliases) before opening it.
// It stats the target node but does not open or read media from the target.
func CheckAvailability(path string) error {
	return availability.CheckPath(path, false)
}

// CheckReadAvailability is for read-only probes. A failed mirror leg can still receive writes.
func CheckReadAvailability(path string) error {
	return availability.CheckPath(path, true)
}

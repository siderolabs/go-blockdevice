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

// CheckReadAvailability is CheckAvailability for callers which only read from the device.
//
// It accepts devices which serve reads, but on which a write can block: a device-mapper mirror
// with a failed leg, an MD RAID1/10 array with a pending superblock update ("write-pending"),
// and an MD array with a "blocked" member. Use CheckAvailability if the device can be written to.
func CheckReadAvailability(path string) error {
	return availability.CheckPath(path, true)
}

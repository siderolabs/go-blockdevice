// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package luks

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/siderolabs/go-blockdevice/v2/devicemapper"
	"github.com/siderolabs/go-blockdevice/v2/encryption/luks/internal/mapping"
)

// verifyMapping checks the mapping set up for the device against the validated LUKS2 header.
func verifyMapping(deviceName, mappedName string, header *luksHeader) error {
	expected, err := expectedMapping(deviceName, header)
	if err != nil {
		return err
	}

	return mapping.Verify(mappedName, expected)
}

// expectedMapping returns the device-mapper mapping the validated LUKS2 header describes for the
// device: a single 'crypt' target with the cipher, key size, data offset, sector size and size of
// segment 0, on top of the device.
func expectedMapping(deviceName string, header *luksHeader) (mapping.Expected, error) {
	segment := header.jsonMetadata.Segments["0"]

	if header.volumeKeySize == 0 {
		return mapping.Expected{}, errors.New("no keyslot holds the volume key of segment 0")
	}

	device, err := mapping.DeviceNumber(deviceName)
	if err != nil {
		return mapping.Expected{}, err
	}

	expected := mapping.Expected{
		Cipher:     segment.Encryption,
		Device:     device,
		KeySize:    header.volumeKeySize,
		Offset:     uint64(segment.Offset),
		SectorSize: uint64(segment.SectorSize),
	}

	if segment.IVTweak != "" {
		if expected.IVOffset, err = strconv.ParseUint(segment.IVTweak, 10, 64); err != nil {
			return mapping.Expected{}, fmt.Errorf("invalid segment IV tweak %q", segment.IVTweak)
		}
	}

	if segment.Size != "dynamic" {
		if expected.Size, err = strconv.ParseUint(segment.Size, 10, 64); err != nil || expected.Size == 0 {
			return mapping.Expected{}, fmt.Errorf("invalid segment size %q", segment.Size)
		}

		return expected, nil
	}

	// the segment runs to the end of the device, in whole sectors, as dm-crypt requires
	deviceSize, err := mapping.DeviceSize(deviceName)
	if err != nil {
		return mapping.Expected{}, err
	}

	if deviceSize <= expected.Offset {
		return mapping.Expected{}, fmt.Errorf("data offset %d is beyond the end of the device (%d bytes)", expected.Offset, deviceSize)
	}

	sectorSize := max(expected.SectorSize, devicemapper.SectorSize)
	expected.Size = (deviceSize - expected.Offset) / sectorSize * sectorSize

	return expected, nil
}

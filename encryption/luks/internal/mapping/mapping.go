// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Package mapping checks the device-mapper mapping of an opened LUKS2 volume.
package mapping

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/siderolabs/go-blockdevice/v2/devicemapper"
)

// Expected is the mapping a LUKS2 volume is expected to have: a single 'crypt' target.
type Expected struct {
	// Cipher of the target, e.g. "aes-xts-plain64".
	Cipher string
	// Device is the "major:minor" of the underlying device, or empty to leave it unchecked.
	Device string
	// IVOffset is the IV offset of the target (the iv_tweak of the LUKS2 segment).
	IVOffset uint64
	// KeySize is the size of the volume key, in bytes.
	KeySize uint64
	// Offset of the data on the underlying device, in bytes.
	Offset uint64
	// SectorSize is the encryption sector size, in bytes; zero means 512.
	SectorSize uint64
	// Size of the mapping, in bytes. For a segment which runs to the end of the device, it is what
	// is left of the device after the data offset, rounded down to whole sectors (of SectorSize).
	Size uint64
}

// Check checks the table of a mapping against the expected mapping.
//
// The parameters of a 'crypt' target hold the volume key (unless it comes from the kernel
// keyring), so they never go into an error message.
func Check(targets []devicemapper.Target, expected Expected) error {
	if len(targets) != 1 {
		return fmt.Errorf("expected exactly 1 target in the mapping, got %d", len(targets))
	}

	target := targets[0]

	if target.Type != "crypt" {
		return fmt.Errorf("unexpected target type %q in the mapping", target.Type)
	}

	if target.SectorStart != 0 || target.Length == 0 {
		return fmt.Errorf("unexpected target range in the mapping: start %d, length %d", target.SectorStart, target.Length)
	}

	params, err := parseCryptParams(target.Params)
	if err != nil {
		return err
	}

	if err = params.check(expected); err != nil {
		return err
	}

	if target.Length*devicemapper.SectorSize != expected.Size {
		return fmt.Errorf("mapping length %d sectors doesn't match the expected size %d bytes", target.Length, expected.Size)
	}

	return nil
}

type cryptParams struct {
	cipher     string
	device     string
	ivOffset   uint64
	keySize    uint64
	offset     uint64
	sectorSize uint64
}

func (params cryptParams) check(expected Expected) error {
	if params.cipher != expected.Cipher {
		return fmt.Errorf("cipher %q in the mapping doesn't match the expected cipher %q", params.cipher, expected.Cipher)
	}

	if params.keySize != expected.KeySize {
		return fmt.Errorf("key size %d in the mapping doesn't match the expected key size %d", params.keySize, expected.KeySize)
	}

	if params.ivOffset != expected.IVOffset {
		return fmt.Errorf("IV offset %d in the mapping doesn't match the expected IV offset %d", params.ivOffset, expected.IVOffset)
	}

	if expected.Device != "" && params.device != expected.Device {
		return fmt.Errorf("device %q in the mapping doesn't match the expected device %q", params.device, expected.Device)
	}

	if expected.Offset%devicemapper.SectorSize != 0 || params.offset != expected.Offset/devicemapper.SectorSize {
		return fmt.Errorf("data offset %d sectors in the mapping doesn't match the expected data offset %d bytes", params.offset, expected.Offset)
	}

	expectedSectorSize := expected.SectorSize
	if expectedSectorSize == 0 {
		expectedSectorSize = devicemapper.SectorSize
	}

	if params.sectorSize != expectedSectorSize {
		return fmt.Errorf("sector size %d in the mapping doesn't match the expected sector size %d", params.sectorSize, expectedSectorSize)
	}

	return nil
}

// parseCryptParams parses the table parameters of a dm-crypt target:
//
//	<cipher> <key> <iv_offset> <device> <offset> [<#opt_params> <opt_params>...]
//
// The key is either the key in hex, or ":<key_size>:<key_type>:<key_description>" for a key in the
// kernel keyring; only its size is kept.
func parseCryptParams(params string) (cryptParams, error) {
	fields := strings.Fields(params)

	if len(fields) < 5 {
		return cryptParams{}, fmt.Errorf("unexpected number of crypt target parameters: %d", len(fields))
	}

	result := cryptParams{
		cipher:     fields[0],
		device:     fields[3],
		sectorSize: devicemapper.SectorSize,
	}

	key := fields[1]

	switch {
	case strings.HasPrefix(key, ":"):
		keySizeField, _, _ := strings.Cut(key[1:], ":")

		keySize, err := strconv.ParseUint(keySizeField, 10, 32)
		if err != nil {
			return cryptParams{}, errors.New("invalid keyring key size in the crypt target parameters")
		}

		result.keySize = keySize
	case key == "-":
		// no key at all
	default:
		if len(key)%2 != 0 {
			return cryptParams{}, errors.New("invalid key in the crypt target parameters")
		}

		result.keySize = uint64(len(key) / 2)
	}

	var err error

	if result.ivOffset, err = strconv.ParseUint(fields[2], 10, 64); err != nil {
		return cryptParams{}, fmt.Errorf("invalid IV offset %q in the crypt target parameters", fields[2])
	}

	if result.offset, err = strconv.ParseUint(fields[4], 10, 64); err != nil {
		return cryptParams{}, fmt.Errorf("invalid offset %q in the crypt target parameters", fields[4])
	}

	if len(fields) == 5 {
		return result, nil
	}

	numOpts, err := strconv.Atoi(fields[5])
	if err != nil || numOpts != len(fields)-6 {
		return cryptParams{}, fmt.Errorf("invalid optional parameter count %q in the crypt target parameters", fields[5])
	}

	for _, opt := range fields[6:] {
		if value, ok := strings.CutPrefix(opt, "sector_size:"); ok {
			sectorSize, err := strconv.ParseUint(value, 10, 32)
			if err != nil {
				return cryptParams{}, fmt.Errorf("invalid sector size %q in the crypt target parameters", value)
			}

			result.sectorSize = sectorSize
		}
	}

	return result, nil
}

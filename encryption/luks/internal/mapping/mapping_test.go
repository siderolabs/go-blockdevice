// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package mapping_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/siderolabs/go-blockdevice/v2/devicemapper"
	"github.com/siderolabs/go-blockdevice/v2/encryption"
	"github.com/siderolabs/go-blockdevice/v2/encryption/luks/internal/mapping"
)

func expectedAES() mapping.Expected {
	return mapping.Expected{
		Cipher:     "aes-xts-plain64",
		Device:     "7:0",
		KeySize:    64,
		Offset:     16777216,
		SectorSize: 4096,
		Size:       974848 * devicemapper.SectorSize,
	}
}

func cryptTarget(params string) []devicemapper.Target {
	return []devicemapper.Target{{Type: "crypt", Params: params, Length: 974848}}
}

func TestCheck(t *testing.T) {
	t.Parallel()

	hexKey := strings.Repeat("ab", 64)

	for _, tt := range []struct {
		expected    func(*mapping.Expected)
		name        string
		wantContain string
		targets     []devicemapper.Target
	}{
		{
			name:    "keyring key",
			targets: cryptTarget("aes-xts-plain64 :64:logon:cryptsetup:3e0bf4cd-1bf7-4c5e-8e48-2c4b2c4f4b1f-d0 0 7:0 32768 1 sector_size:4096"),
		},
		{
			name:    "hex key and more options",
			targets: cryptTarget("aes-xts-plain64 " + hexKey + " 0 7:0 32768 3 allow_discards same_cpu_crypt sector_size:4096"),
		},
		{
			name:     "device not checked",
			expected: func(e *mapping.Expected) { e.Device = "" },
			targets:  cryptTarget("aes-xts-plain64 " + hexKey + " 0 7:1 32768 1 sector_size:4096"),
		},
		{
			name:     "512-byte sectors",
			expected: func(e *mapping.Expected) { e.SectorSize = 512 },
			targets:  cryptTarget("aes-xts-plain64 " + hexKey + " 0 7:0 32768"),
		},
		{
			name:     "default sector size",
			expected: func(e *mapping.Expected) { e.SectorSize = 0 },
			targets:  cryptTarget("aes-xts-plain64 " + hexKey + " 0 7:0 32768"),
		},
		{
			name: "xchacha12",
			expected: func(e *mapping.Expected) {
				e.Cipher = "xchacha12,aes-adiantum-plain64"
				e.KeySize = 32
			},
			targets: cryptTarget("xchacha12,aes-adiantum-plain64 :32:logon:cryptsetup:x-d0 0 7:0 32768 1 sector_size:4096"),
		},
		{
			name:     "IV offset",
			expected: func(e *mapping.Expected) { e.IVOffset = 7 },
			targets:  cryptTarget("aes-xts-plain64 " + hexKey + " 7 7:0 32768 1 sector_size:4096"),
		},
		{
			name:        "other cipher",
			targets:     cryptTarget("aes-cbc-essiv:sha256 " + hexKey + " 0 7:0 32768 1 sector_size:4096"),
			wantContain: `cipher "aes-cbc-essiv:sha256" in the mapping doesn't match the expected cipher "aes-xts-plain64"`,
		},
		{
			name:        "not a crypt target",
			targets:     []devicemapper.Target{{Type: "linear", Params: "7:0 32768", Length: 974848}},
			wantContain: `unexpected target type "linear"`,
		},
		{
			name: "two targets",
			targets: append(
				cryptTarget("aes-xts-plain64 "+hexKey+" 0 7:0 32768 1 sector_size:4096"),
				devicemapper.Target{Type: "linear", Params: "7:0 0", SectorStart: 974848, Length: 8},
			),
			wantContain: "expected exactly 1 target",
		},
		{
			name:        "no table",
			wantContain: "expected exactly 1 target",
		},
		{
			name:        "target not at the start",
			targets:     []devicemapper.Target{{Type: "crypt", Params: "aes-xts-plain64 " + hexKey + " 0 7:0 32768 1 sector_size:4096", SectorStart: 8, Length: 974848}},
			wantContain: "unexpected target range",
		},
		{
			name:        "short key",
			targets:     cryptTarget("aes-xts-plain64 " + hexKey[:64] + " 0 7:0 32768 1 sector_size:4096"),
			wantContain: "key size 32 in the mapping doesn't match the expected key size 64",
		},
		{
			name:        "no key",
			targets:     cryptTarget("aes-xts-plain64 - 0 7:0 32768 1 sector_size:4096"),
			wantContain: "key size 0 in the mapping",
		},
		{
			name:        "odd hex key",
			targets:     cryptTarget("aes-xts-plain64 " + hexKey[:127] + " 0 7:0 32768 1 sector_size:4096"),
			wantContain: "invalid key in the crypt target parameters",
		},
		{
			name:        "wrong IV offset",
			targets:     cryptTarget("aes-xts-plain64 " + hexKey + " 1 7:0 32768 1 sector_size:4096"),
			wantContain: "IV offset 1 in the mapping doesn't match the expected IV offset 0",
		},
		{
			name:        "wrong device",
			targets:     cryptTarget("aes-xts-plain64 " + hexKey + " 0 7:1 32768 1 sector_size:4096"),
			wantContain: `device "7:1" in the mapping doesn't match the expected device "7:0"`,
		},
		{
			name:        "wrong data offset",
			targets:     cryptTarget("aes-xts-plain64 " + hexKey + " 0 7:0 0 1 sector_size:4096"),
			wantContain: "data offset 0 sectors",
		},
		{
			name:        "data offset not on a sector boundary",
			expected:    func(e *mapping.Expected) { e.Offset = 16777217 },
			targets:     cryptTarget("aes-xts-plain64 " + hexKey + " 0 7:0 32768 1 sector_size:4096"),
			wantContain: "data offset 32768 sectors",
		},
		{
			name:        "wrong sector size",
			targets:     cryptTarget("aes-xts-plain64 " + hexKey + " 0 7:0 32768"),
			wantContain: "sector size 512 in the mapping doesn't match the expected sector size 4096",
		},
		{
			name:        "wrong size",
			expected:    func(e *mapping.Expected) { e.Size = 1048576 },
			targets:     cryptTarget("aes-xts-plain64 " + hexKey + " 0 7:0 32768 1 sector_size:4096"),
			wantContain: "mapping length 974848 sectors doesn't match the expected size 1048576 bytes",
		},
		{
			// a mapping of only the start of the device
			name:        "too short",
			targets:     []devicemapper.Target{{Type: "crypt", Params: "aes-xts-plain64 " + hexKey + " 0 7:0 32768 1 sector_size:4096", Length: 8}},
			wantContain: "mapping length 8 sectors doesn't match the expected size",
		},
		{
			name:        "malformed",
			targets:     cryptTarget("aes-xts-plain64 " + hexKey + " 0"),
			wantContain: "unexpected number of crypt target parameters",
		},
		{
			name:        "bad optional parameter count",
			targets:     cryptTarget("aes-xts-plain64 " + hexKey + " 0 7:0 32768 2 sector_size:4096"),
			wantContain: "invalid optional parameter count",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			expected := expectedAES()
			if tt.expected != nil {
				tt.expected(&expected)
			}

			err := mapping.Check(tt.targets, expected)

			if tt.wantContain == "" {
				require.NoError(t, err)

				return
			}

			require.ErrorContains(t, err, tt.wantContain)

			// the key must never leak into the error
			require.NotContains(t, err.Error(), hexKey[:16])
		})
	}
}

func TestCloseWithRetries(t *testing.T) {
	t.Parallel()

	errRemove := errors.New("remove failed")
	errClose := errors.New("close failed")

	for _, tt := range []struct {
		removeErr   error
		name        string
		closeErrs   []error
		wantErrs    []error
		wantCloses  int
		wantRemoves int
		expired     bool
	}{
		{
			name:       "closed at once",
			closeErrs:  []error{nil},
			wantCloses: 1,
		},
		{
			name:       "closed once it isn't busy anymore",
			closeErrs:  []error{encryption.ErrDeviceBusy, encryption.ErrDeviceBusy, nil},
			wantCloses: 3,
		},
		{
			name:        "removed when closing fails",
			closeErrs:   []error{errClose},
			wantCloses:  1,
			wantRemoves: 1,
		},
		{
			name:        "busy until the time is up, then removed",
			closeErrs:   []error{encryption.ErrDeviceBusy},
			expired:     true,
			wantCloses:  1,
			wantRemoves: 1,
		},
		{
			name:        "neither closed nor removed",
			closeErrs:   []error{encryption.ErrDeviceBusy, errClose},
			removeErr:   errRemove,
			wantCloses:  2,
			wantRemoves: 1,
			wantErrs:    []error{errClose, errRemove},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			if tt.expired {
				cancel()
			}

			var closes, removes int

			err := mapping.CloseWithRetries(
				ctx,
				time.Millisecond,
				func() error {
					closes++

					return tt.closeErrs[closes-1]
				},
				func() error {
					removes++

					return tt.removeErr
				},
			)

			for _, wantErr := range tt.wantErrs {
				require.ErrorIs(t, err, wantErr)
			}

			if len(tt.wantErrs) == 0 {
				require.NoError(t, err)
			}

			assert.Equal(t, tt.wantCloses, closes)
			assert.Equal(t, tt.wantRemoves, removes)
		})
	}
}

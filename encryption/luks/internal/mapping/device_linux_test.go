// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package mapping_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	randv2 "math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/freddierice/go-losetup/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/siderolabs/go-blockdevice/v2/devicemapper"
	"github.com/siderolabs/go-blockdevice/v2/encryption/luks/internal/mapping"
)

func TestDeviceNumberAndSize(t *testing.T) {
	t.Parallel()

	file := filepath.Join(t.TempDir(), "image.raw")
	require.NoError(t, os.WriteFile(file, nil, 0o600))

	// a regular file isn't mapped directly, so there is no device to check
	dev, err := mapping.DeviceNumber(file)
	require.NoError(t, err)
	assert.Empty(t, dev)

	require.NoError(t, os.Truncate(file, 12345))

	size, err := mapping.DeviceSize(file)
	require.NoError(t, err)
	assert.EqualValues(t, 12345, size)

	_, err = mapping.DeviceNumber(filepath.Join(t.TempDir(), "missing"))
	require.ErrorIs(t, err, unix.ENOENT)
}

//nolint:gocyclo,cyclop
func TestDevice(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("can't run the test as non-root")
	}

	if _, err := os.Stat(devicemapper.ControlPath); err != nil {
		t.Skip("device-mapper control device is not available")
	}

	const (
		imageSize  = 64 * 1024 * 1024
		dataOffset = 16 * 1024 * 1024
		length     = (imageSize - dataOffset) / devicemapper.SectorSize
	)

	rawImage := filepath.Join(t.TempDir(), "image.raw")

	f, err := os.Create(rawImage)
	require.NoError(t, err)

	require.NoError(t, f.Truncate(imageSize))
	require.NoError(t, f.Close())

	loDev := losetupAttachHelper(t, rawImage)

	t.Cleanup(func() {
		assert.NoError(t, loDev.Detach())
	})

	dev, err := mapping.DeviceNumber(loDev.Path())
	require.NoError(t, err)

	var st unix.Stat_t

	require.NoError(t, unix.Stat(loDev.Path(), &st))
	assert.Equal(t, fmt.Sprintf("%d:%d", unix.Major(st.Rdev), unix.Minor(st.Rdev)), dev)

	key := make([]byte, 64)

	_, err = rand.Read(key)
	require.NoError(t, err)

	hexKey := fmt.Sprintf("%x", key)

	expected := mapping.Expected{
		Cipher:     "aes-xts-plain64",
		Device:     dev,
		KeySize:    64,
		Offset:     dataOffset,
		SectorSize: 4096,
		Size:       length * devicemapper.SectorSize,
	}

	size, err := mapping.DeviceSize(loDev.Path())
	require.NoError(t, err)
	assert.EqualValues(t, imageSize, size)

	cryptParams := func(cipher, key string, offset uint64) string {
		return fmt.Sprintf("%s %s 0 %s %d 1 sector_size:4096", cipher, key, dev, offset/devicemapper.SectorSize)
	}

	control, err := devicemapper.NewControl()
	require.NoError(t, err)

	t.Cleanup(func() {
		assert.NoError(t, control.Close())
	})

	prefix := fmt.Sprintf("gbd-mapping-test-%08x", randv2.Uint32())

	createDevice := func(t *testing.T, name string, target devicemapper.Target) string {
		t.Helper()

		name = prefix + "-" + name

		require.NoError(t, control.CreateDevice(devicemapper.ByName(name), []devicemapper.Target{target}))

		t.Cleanup(func() {
			removeDeviceHelper(t, control, name)
		})

		return name
	}

	t.Run("verify", func(t *testing.T) {
		for _, test := range []struct {
			name        string
			wantContain string
			target      devicemapper.Target
		}{
			{
				name:   "matching",
				target: devicemapper.Target{Type: "crypt", Params: cryptParams("aes-xts-plain64", hexKey, dataOffset), Length: length},
			},
			{
				name:        "other cipher",
				target:      devicemapper.Target{Type: "crypt", Params: cryptParams("aes-cbc-essiv:sha256", hexKey[:64], dataOffset), Length: length},
				wantContain: `cipher "aes-cbc-essiv:sha256" in the mapping`,
			},
			{
				name:        "not a crypt target",
				target:      devicemapper.Target{Type: "linear", Params: fmt.Sprintf("%s %d", dev, dataOffset/devicemapper.SectorSize), Length: length},
				wantContain: `unexpected target type "linear"`,
			},
			{
				name:        "wrong data offset",
				target:      devicemapper.Target{Type: "crypt", Params: cryptParams("aes-xts-plain64", hexKey, 2*dataOffset), Length: length - dataOffset/devicemapper.SectorSize},
				wantContain: "data offset",
			},
		} {
			t.Run(test.name, func(t *testing.T) {
				name := createDevice(t, "verify", test.target)

				err := mapping.Verify(name, expected)

				if test.wantContain == "" {
					require.NoError(t, err)

					return
				}

				require.ErrorContains(t, err, test.wantContain)

				// the key in the table must not leak into the error
				require.NotContains(t, err.Error(), hexKey[:16])
			})
		}

		require.ErrorIs(t, mapping.Verify(prefix+"-missing", expected), unix.ENXIO)
	})

	t.Run("disable", func(t *testing.T) {
		name := createDevice(t, "disable", devicemapper.Target{Type: "crypt", Params: cryptParams("aes-xts-plain64", hexKey, dataOffset), Length: length})

		require.NoError(t, mapping.Disable(name))

		table, err := control.Table(devicemapper.ByName(name))
		require.NoError(t, err)
		assert.Equal(t, []devicemapper.Target{{Type: "error", Length: length}}, table)

		require.ErrorContains(t, mapping.Verify(name, expected), `unexpected target type "error"`)
	})

	t.Run("remove", func(t *testing.T) {
		name := createDevice(t, "remove", devicemapper.Target{Type: "zero", Length: length})

		require.NoError(t, mapping.Remove(name))

		_, err := control.Table(devicemapper.ByName(name))
		require.ErrorIs(t, err, unix.ENXIO)

		// a device which is gone already counts as removed
		require.NoError(t, mapping.Remove(name))
	})

	t.Run("teardown", func(t *testing.T) {
		errClose := errors.New("close failed")

		name := createDevice(t, "teardown", devicemapper.Target{Type: "crypt", Params: cryptParams("aes-xts-plain64", hexKey, dataOffset), Length: length})

		var closes int

		// closing fails, so the device is disabled and then removed through the device-mapper
		require.NoError(t, mapping.Teardown(t.Context(), name, func(context.Context) error {
			closes++

			return errClose
		}))

		assert.Equal(t, 1, closes)

		_, err := control.Table(devicemapper.ByName(name))
		require.ErrorIs(t, err, unix.ENXIO)
	})
}

// removeDeviceHelper removes a device-mapper device, retrying while udev still holds it open; a
// device which is gone already is fine.
func removeDeviceHelper(t *testing.T, control *devicemapper.Control, name string) {
	t.Helper()

	var err error

	for range 50 {
		err = control.RemoveDevice(devicemapper.ByName(name))
		if !errors.Is(err, unix.EBUSY) {
			break
		}

		time.Sleep(100 * time.Millisecond)
	}

	if !errors.Is(err, unix.ENXIO) {
		assert.NoError(t, err)
	}
}

func losetupAttachHelper(t *testing.T, rawImage string) losetup.Device {
	t.Helper()

	for range 10 {
		loDev, err := losetup.Attach(rawImage, 0, false)
		if errors.Is(err, unix.EBUSY) {
			time.Sleep(time.Duration(max(randv2.ExpFloat64(), 2.0) * float64(time.Second)))

			continue
		}

		require.NoError(t, err)

		return loDev
	}

	t.Fatal("failed to attach loop device") //nolint:revive

	panic("unreachable")
}

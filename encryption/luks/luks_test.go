// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package luks_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	randv2 "math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/freddierice/go-losetup/v2"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/siderolabs/go-blockdevice/v2/block"
	"github.com/siderolabs/go-blockdevice/v2/devicemapper"
	"github.com/siderolabs/go-blockdevice/v2/encryption"
	"github.com/siderolabs/go-blockdevice/v2/encryption/luks"
	"github.com/siderolabs/go-blockdevice/v2/fstrim"
	"github.com/siderolabs/go-blockdevice/v2/partitioning/gpt"
)

const (
	size = 1024 * 1024 * 512
)

func TestLUKSEncrypt(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("can't run the test as non-root")
	}

	if hostname, _ := os.Hostname(); hostname == "buildkitsandbox" { //nolint:errcheck
		t.Skip("test not supported under buildkit as partition devices are not propagated from /dev")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)

	tmpDir := t.TempDir()

	rawImage := filepath.Join(tmpDir, "image.raw")

	f, err := os.Create(rawImage)
	require.NoError(t, err)

	require.NoError(t, f.Truncate(int64(size)))
	require.NoError(t, f.Close())

	loDev := losetupAttachHelper(t, rawImage)

	t.Cleanup(func() {
		assert.NoError(t, loDev.Detach())
	})

	devPath := loDev.Path()

	blkdev, err := block.NewFromPath(devPath, block.OpenForWrite())
	require.NoError(t, err)

	t.Cleanup(func() {
		assert.NoError(t, blkdev.Close())
	})

	require.NoError(t, blkdev.Lock(true))

	t.Cleanup(func() {
		assert.NoError(t, blkdev.Unlock())
	})

	gptdev, err := gpt.DeviceFromBlockDevice(blkdev)
	require.NoError(t, err)

	partitions, err := gpt.New(gptdev)
	require.NoError(t, err)

	const (
		bootSize   = 1024 * 512
		configSize = 1024 * 1024 * 32
	)

	_, _, err = partitions.AllocatePartition(bootSize, "boot", uuid.MustParse("C12A7328-F81F-11D2-BA4B-00A0C93EC93B"))
	require.NoError(t, err)

	_, _, err = partitions.AllocatePartition(configSize, "config", uuid.MustParse("C12A7328-F81F-11D2-BA4B-00A0C93EC93B"))
	require.NoError(t, err)

	require.NoError(t, partitions.Write())

	var _ encryption.Provider = &luks.LUKS{}

	key := encryption.NewKey(0, []byte("changeme"))
	keyExtra := encryption.NewKey(1, []byte("hello\nworld"))

	provider := luks.New(
		luks.AESXTSPlain64Cipher,
		luks.WithIterTime(time.Millisecond*100),
		luks.WithPerfOptions(luks.PerfSameCPUCrypt),
	)

	path, err := blkdev.GetPartitionDevName(2)
	require.NoError(t, err)

	mappedName := filepath.Base(path) + "-encrypted"

	t.Logf("unencrypted partition path %s", path)

	isOpen, _, err := provider.IsOpen(ctx, path, mappedName)
	require.NoError(t, err)
	require.False(t, isOpen)

	require.NoError(t, provider.Encrypt(ctx, path, key))

	isOpen, _, err = provider.IsOpen(ctx, path, mappedName)
	require.NoError(t, err)
	require.False(t, isOpen)

	encryptedPath, err := provider.Open(ctx, path, mappedName, key)
	require.NoError(t, err)

	isOpen, isOpenPath, err := provider.IsOpen(ctx, path, mappedName)
	require.NoError(t, err)
	require.True(t, isOpen)
	require.Equal(t, encryptedPath, isOpenPath)

	require.NoError(t, provider.Resize(ctx, encryptedPath, key))

	require.NoError(t, provider.AddKey(ctx, path, key, keyExtra))

	valid, err := provider.CheckKey(ctx, path, keyExtra)
	require.NoError(t, err)
	require.True(t, valid)

	valid, err = provider.CheckKey(ctx, path, encryption.NewKey(1, []byte("nope")))
	require.NoError(t, err)
	require.False(t, valid)

	mountPath := t.TempDir()

	cmd := exec.CommandContext(t.Context(), "mkfs.vfat", "-I", "-F", "32", "-n", "config", encryptedPath)
	require.NoError(t, cmd.Run())

	type SealedKey struct {
		SealedKey string `json:"sealed_key"`
	}

	token := &luks.Token[SealedKey]{
		UserData: SealedKey{
			SealedKey: strings.Repeat("aaaa", 1024), // 4KB
		},
		Type: "sealedkey",
	}

	err = provider.SetToken(ctx, path, 0, token)
	require.NoError(t, err)

	err = provider.ReadToken(ctx, path, 0, token)
	require.NoError(t, err)

	require.Equal(t, token.UserData.SealedKey, token.UserData.SealedKey)

	require.NoError(t, provider.RemoveToken(ctx, path, 0))
	require.Error(t, provider.ReadToken(ctx, path, 0, token))

	// create and replace token
	err = provider.SetToken(ctx, path, 0, token)
	require.NoError(t, err)

	token.UserData.SealedKey = "bbbb"

	err = provider.SetToken(ctx, path, 0, token)
	require.NoError(t, err)

	require.NoError(t, unix.Mount(encryptedPath, mountPath, "vfat", 0, ""))
	require.NoError(t, unix.Unmount(mountPath, 0))

	require.NoError(t, provider.Close(ctx, encryptedPath))

	isOpen, _, err = provider.IsOpen(ctx, path, mappedName)
	require.NoError(t, err)
	require.False(t, isOpen)

	require.Error(t, provider.Close(ctx, encryptedPath))

	// second key slot
	encryptedPath, err = provider.Open(ctx, path, mappedName, keyExtra)
	require.NoError(t, err)
	require.NoError(t, provider.Close(ctx, encryptedPath))

	// check keyslots list
	keyslots, err := provider.ReadKeyslots(path)
	require.NoError(t, err)

	_, ok := keyslots.Keyslots["0"]
	require.True(t, ok)
	_, ok = keyslots.Keyslots["1"]
	require.True(t, ok)

	// remove key slot
	err = provider.RemoveKey(ctx, path, 1, key)
	require.NoError(t, err)
	_, err = provider.Open(ctx, path, mappedName, keyExtra)
	require.Equal(t, err, encryption.ErrEncryptionKeyRejected)

	valid, err = provider.CheckKey(ctx, path, key)
	require.NoError(t, err)
	require.True(t, valid)

	// unhappy cases
	_, err = provider.Open(ctx, path, mappedName, encryption.NewKey(0, []byte("エクスプロシオン")))
	require.Equal(t, err, encryption.ErrEncryptionKeyRejected)

	_, err = provider.Open(ctx, "/dev/nosuchdevice", mappedName, encryption.NewKey(0, []byte("エクスプロシオン")))
	require.Error(t, err)

	_, err = provider.Open(ctx, loDev.Path(), mappedName, key)
	require.Error(t, err)

	// tamper the on-disk header: corrupt KDF type in both JSON areas (keeping the checksums valid)
	rewriteHeaderMetadata(t, path, func(metadata string) string {
		return strings.ReplaceAll(metadata, `"argon2id"`, `"argon2xx"`)
	})

	_, err = provider.Open(ctx, path, mappedName, key)
	require.ErrorContains(t, err, "unexpected KDF type")
}

func TestLUKSKeyRotation(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("can't run the test as non-root")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)

	tmpDir := t.TempDir()

	rawImage := filepath.Join(tmpDir, "image.raw")

	f, err := os.Create(rawImage)
	require.NoError(t, err)

	require.NoError(t, f.Truncate(int64(size)))
	require.NoError(t, f.Close())

	loDev := losetupAttachHelper(t, rawImage)

	t.Cleanup(func() {
		assert.NoError(t, loDev.Detach())
	})

	devPath := loDev.Path()
	mappedName := filepath.Base(devPath) + "-encrypted"

	t.Logf("unencrypted partition path %s", devPath)

	keys := [][]byte{ //nolint:prealloc // this is a test
		[]byte("topsecretlongsecretprettymuch"),
		[]byte("keywith\nnewlines\nandstuff"),
		[]byte("short"),
	}

	randomKey := make([]byte, 64)

	_, err = io.ReadFull(rand.Reader, randomKey)
	require.NoError(t, err)

	keys = append(keys, randomKey)

	provider := luks.New(
		luks.AESXTSPlain64Cipher,
		luks.WithIterTime(time.Millisecond*100),
		luks.WithPerfOptions(luks.PerfSameCPUCrypt),
	)

	oldKey := &encryption.Key{
		Value: keys[0],
		Slot:  0,
	}

	// encrypt with the first key
	require.NoError(t, provider.Encrypt(ctx, devPath, oldKey))

	encryptedPath, err := provider.Open(ctx, devPath, mappedName, oldKey)
	require.NoError(t, err)

	t.Cleanup(func() {
		assert.NoError(t, provider.Close(context.Background(), encryptedPath))
	})

	for _, newKeyValue := range keys[1:] {
		t.Logf("rotating key to %q", newKeyValue)

		newKey := &encryption.Key{
			Value: newKeyValue,
			Slot:  (oldKey.Slot + 1) % 2, // rotate between slot 0 and 1
		}

		// add new key
		require.NoError(t, provider.AddKey(ctx, devPath, oldKey, newKey))

		// both keys should be valid now
		valid, err := provider.CheckKey(ctx, devPath, newKey)
		require.NoError(t, err)
		require.True(t, valid)

		valid, err = provider.CheckKey(ctx, devPath, oldKey)
		require.NoError(t, err)
		require.True(t, valid)

		// drop old key
		require.NoError(t, provider.RemoveKey(ctx, devPath, oldKey.Slot, newKey))

		// old key should be invalid now
		valid, err = provider.CheckKey(ctx, devPath, oldKey)
		require.NoError(t, err)
		require.False(t, valid)

		oldKey = newKey
	}
}

func TestLUKSFstrim(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("can't run the test as non-root")
	}

	if _, err := exec.LookPath("mkfs.xfs"); err != nil {
		t.Skip("mkfs.xfs is not available")
	}

	t.Run("with discards allowed", func(t *testing.T) {
		// discards are allowed end-to-end (xfs -> dm-crypt -> loop device), so fstrim succeeds
		mountPath := setupEncryptedXFS(t, luks.WithAllowDiscards())

		trimmed, err := fstrim.Fstrim(mountPath)
		require.NoError(t, err)

		t.Logf("trimmed %d bytes", trimmed)
		require.NotZero(t, trimmed)
	})

	t.Run("chunked", func(t *testing.T) {
		mountPath := setupEncryptedXFS(t, luks.WithAllowDiscards())

		// XFS doesn't track trimmed state, so each run reports all the free space
		single, err := fstrim.Fstrim(mountPath)
		require.NoError(t, err)

		// XFS issues discards asynchronously and skips the free extents which are still busy
		// (being discarded) on the next FITRIM call, so give the previous run a chance to finish
		time.Sleep(100 * time.Millisecond)

		// the chunk size matches the allocation group size, so free extents never cross
		// chunk boundaries (XFS free extents don't cross allocation groups)
		chunked, err := fstrim.FstrimChunked(t.Context(), mountPath, fstrim.Options{
			ChunkSize: xfsAGSize(t, mountPath),
			Delay:     10 * time.Millisecond,
		})
		require.NoError(t, err)

		t.Logf("trimmed %d bytes (single), %d bytes (chunked)", single, chunked)

		require.NotZero(t, chunked)

		// each chunk covers whole allocation groups, so the total should match the single run,
		// unless some free extents were skipped as busy (see above), so allow for a lenient lower bound
		require.LessOrEqual(t, chunked, single)
		require.GreaterOrEqual(t, chunked, single/2)
	})

	t.Run("chunked canceled", func(t *testing.T) {
		mountPath := setupEncryptedXFS(t, luks.WithAllowDiscards())

		for _, chunkSize := range []uint64{0, xfsAGSize(t, mountPath)} {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			trimmed, err := fstrim.FstrimChunked(ctx, mountPath, fstrim.Options{
				ChunkSize: chunkSize,
			})
			require.ErrorIs(t, err, context.Canceled)
			require.Zero(t, trimmed)
		}
	})

	t.Run("without discards allowed", func(t *testing.T) {
		// without --allow-discards dm-crypt blocks TRIM, so the filesystem reports discard as unsupported
		mountPath := setupEncryptedXFS(t)

		_, err := fstrim.Fstrim(mountPath)
		require.ErrorIs(t, err, fstrim.ErrNotSupported)
	})
}

// setupEncryptedXFS creates a loop-backed LUKS volume, opens it with the given options,
// formats it with XFS and mounts it, returning the mount path. All resources are cleaned
// up via t.Cleanup.
func setupEncryptedXFS(t *testing.T, opts ...luks.Option) string {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)

	tmpDir := t.TempDir()

	rawImage := filepath.Join(tmpDir, "image.raw")

	f, err := os.Create(rawImage)
	require.NoError(t, err)

	require.NoError(t, f.Truncate(int64(size)))
	require.NoError(t, f.Close())

	loDev := losetupAttachHelper(t, rawImage)

	t.Cleanup(func() {
		assert.NoError(t, loDev.Detach())
	})

	devPath := loDev.Path()
	mappedName := filepath.Base(devPath) + "-encrypted"

	key := encryption.NewKey(0, []byte("changeme"))

	provider := luks.New(
		luks.AESXTSPlain64Cipher,
		slices.Concat([]luks.Option{luks.WithIterTime(time.Millisecond * 100)}, opts)...,
	)

	require.NoError(t, provider.Encrypt(ctx, devPath, key))

	encryptedPath, err := provider.Open(ctx, devPath, mappedName, key)
	require.NoError(t, err)

	t.Cleanup(func() {
		assert.NoError(t, provider.Close(context.Background(), encryptedPath))
	})

	// format an XFS filesystem on top of the encrypted device
	cmd := exec.CommandContext(ctx, "mkfs.xfs", "-f", "-q", encryptedPath)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "mkfs.xfs failed: %s", out)

	mountPath := t.TempDir()

	require.NoError(t, unix.Mount(encryptedPath, mountPath, "xfs", 0, ""))

	t.Cleanup(func() {
		assert.NoError(t, unix.Unmount(mountPath, 0))
	})

	return mountPath
}

// xfsAGSize returns the allocation group size (in bytes) of the mounted XFS filesystem.
func xfsAGSize(t *testing.T, mountPath string) uint64 {
	t.Helper()

	if _, err := exec.LookPath("xfs_info"); err != nil {
		t.Skip("xfs_info is not available")
	}

	out, err := exec.CommandContext(t.Context(), "xfs_info", mountPath).CombinedOutput()
	require.NoError(t, err, "xfs_info failed: %s", out)

	// meta-data=/dev/mapper/loop0-encrypted isize=512    agcount=4, agsize=31744 blks
	// ...
	// data     =                       bsize=4096   blocks=126976, imaxpct=25
	agSize := regexp.MustCompile(`agsize=(\d+) blks`).FindSubmatch(out)
	require.NotNil(t, agSize, "failed to parse agsize: %s", out)

	blockSize := regexp.MustCompile(`(?m)^data\s*=.*bsize=(\d+)`).FindSubmatch(out)
	require.NotNil(t, blockSize, "failed to parse bsize: %s", out)

	agBlocks, err := strconv.ParseUint(string(agSize[1]), 10, 64)
	require.NoError(t, err)

	bsize, err := strconv.ParseUint(string(blockSize[1]), 10, 64)
	require.NoError(t, err)

	t.Logf("XFS allocation group size: %d blocks of %d bytes", agBlocks, bsize)

	return agBlocks * bsize
}

// TestLUKSOpenMapping checks the mapping Open sets up and checks, for genuine volumes and for
// volumes with a damaged copy of the header.
func TestLUKSOpenMapping(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("can't run the test as non-root")
	}

	if _, err := os.Stat(devicemapper.ControlPath); err != nil {
		t.Skip("device-mapper control device is not available")
	}

	const imageSize = 64 * 1024 * 1024

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)

	rawImage := filepath.Join(t.TempDir(), "image.raw")

	f, err := os.Create(rawImage)
	require.NoError(t, err)

	require.NoError(t, f.Truncate(imageSize))
	require.NoError(t, f.Close())

	loDev := losetupAttachHelper(t, rawImage)

	t.Cleanup(func() {
		assert.NoError(t, loDev.Detach())
	})

	devPath := loDev.Path()
	suffix := fmt.Sprintf("%08x", randv2.Uint32())
	mappedName := "gbd-luks-test-" + suffix

	key := encryption.NewKey(0, []byte("changeme"))

	var provider *luks.LUKS

	// the last cipher is the one the volume is left encrypted with for the rest of the test
	for _, cipher := range []luks.Cipher{luks.XChaCha12Cipher, luks.XChaCha20Cipher, luks.AESXTSPlain64Cipher} {
		cipherName, nameErr := cipher.String()
		require.NoError(t, nameErr)

		provider = luks.New(cipher, luks.WithIterTime(time.Millisecond*100))

		t.Run("genuine "+cipherName, func(t *testing.T) {
			require.NoError(t, provider.Encrypt(ctx, devPath, key))

			// Open checks the mapping cryptsetup set up, so this passing is the check passing
			encryptedPath, openErr := provider.Open(ctx, devPath, mappedName, key)
			require.NoError(t, openErr)

			assertCryptMapping(t, mappedName, cipherName)
			require.NoError(t, provider.Close(ctx, encryptedPath))
		})
	}

	// cryptsetup's default data offset, in sectors
	const dataOffset = 16 * 1024 * 1024 / devicemapper.SectorSize

	// a single damaged copy of the header is fine: cryptsetup uses the other one, and so does the check
	t.Run("damaged secondary header copy", func(t *testing.T) {
		damageHeaderCopy(t, devPath, 1)

		encryptedPath, openErr := provider.Open(ctx, devPath, mappedName, key)
		require.NoError(t, openErr)

		assertCryptMapping(t, mappedName, luks.AESXTSPlain64CipherString)
		require.NoError(t, provider.Close(ctx, encryptedPath))
	})

	t.Run("both header copies damaged", func(t *testing.T) {
		// cryptsetup luksClose repairs a damaged copy on its own, so damage both again
		damageHeaderCopy(t, devPath, 0)
		damageHeaderCopy(t, devPath, 1)

		_, openErr := provider.Open(ctx, devPath, mappedName, key)
		require.ErrorContains(t, openErr, "both LUKS2 header copies are damaged")
	})

	// the detached header is the headers and the keyslots area, which needn't reach the data
	t.Run("data offset beyond the keyslots area", func(t *testing.T) {
		cmd := exec.CommandContext(ctx, "cryptsetup", "luksFormat", "-q", "--type", "luks2",
			"--luks2-keyslots-size", "1M", "--offset", strconv.Itoa(dataOffset),
			"--pbkdf-force-iterations", "4", "--pbkdf-memory", "32", "--key-file=-", devPath)
		cmd.Stdin = bytes.NewReader(key.Value)

		out, cmdErr := cmd.CombinedOutput()
		require.NoError(t, cmdErr, "cryptsetup luksFormat failed: %s", out)

		encryptedPath, openErr := provider.Open(ctx, devPath, mappedName, key)
		require.NoError(t, openErr)

		assertCryptMapping(t, mappedName, luks.AESXTSPlain64CipherString)
		require.NoError(t, provider.Close(ctx, encryptedPath))
	})
}

// assertCryptMapping checks that the mapped device is a single 'crypt' target with the cipher.
func assertCryptMapping(t *testing.T, mappedName, cipher string) {
	t.Helper()

	control, err := devicemapper.NewControl()
	require.NoError(t, err)

	defer control.Close() //nolint:errcheck

	table, err := control.Table(devicemapper.ByName(mappedName))
	require.NoError(t, err)
	require.Len(t, table, 1)

	assert.Equal(t, "crypt", table[0].Type)
	assert.True(t, strings.HasPrefix(table[0].Params, cipher+" "), "unexpected cipher in the mapping")
}

func losetupAttachHelper(t *testing.T, rawImage string) losetup.Device {
	t.Helper()

	for range 10 {
		loDev, err := losetup.Attach(rawImage, 0, false)
		if err != nil {
			if errors.Is(err, unix.EBUSY) {
				spraySleep := max(randv2.ExpFloat64(), 2.0)

				t.Logf("retrying after %v seconds", spraySleep)

				time.Sleep(time.Duration(spraySleep * float64(time.Second)))

				continue
			}
		}

		require.NoError(t, err)

		return loDev
	}

	t.Fatal("failed to attach loop device") //nolint:revive

	panic("unreachable")
}

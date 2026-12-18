// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package luks_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/siderolabs/go-blockdevice/v2/encryption/luks"
)

const (
	fixtureHdrSize   = 0x4000
	fixtureImageSize = 1024*1024*1024 + 1024*1024
)

// fixtureJSON is LUKS2 metadata the way cryptsetup 2.8 writes it for a fresh aes-xts-plain64 volume.
const fixtureJSON = `{"keyslots":{"0":{"type":"luks2","key_size":64,"af":{"type":"luks1","stripes":4000,"hash":"sha256"},` +
	`"area":{"type":"raw","offset":"32768","size":"258048","encryption":"aes-xts-plain64","key_size":64},` +
	`"kdf":{"type":"argon2id","time":4,"memory":32,"cpus":4,"salt":"VEvNozxYkzEmzQQMikzZIeki0PgZ6JljZFToj24slbA="}}},` +
	`"tokens":{},` +
	`"segments":{"0":{"type":"crypt","offset":"16777216","size":"dynamic","iv_tweak":"0","encryption":"aes-xts-plain64","sector_size":4096}},` +
	`"digests":{"0":{"type":"pbkdf2","keyslots":["0"],"segments":["0"],"hash":"sha256","iterations":1000,` +
	`"salt":"qOCTeoEg6g3iaoIJrscwQgjncIgE0CgFcIxNhzTDqdE=","digest":"/SkjjtEK7wwhb4EaSPalEs7HczOkF4fr5LrUPcdLPps="}},` +
	`"config":{"json_size":"12288","keyslots_size":"16744448"}}`

// replaceInSegment replaces the first occurrence of old in the "segments" part of the metadata,
// leaving the keyslots (which use the same key names) untouched.
func replaceInSegment(t *testing.T, metadata, old, replacement string) string {
	t.Helper()

	head, tail, ok := strings.Cut(metadata, `"segments":`)
	require.True(t, ok)
	require.Contains(t, tail, old)

	return head + `"segments":` + strings.Replace(tail, old, replacement, 1)
}

// invalidMetadata are rewrites of the metadata outside of the strict subset of JSON the LUKS2
// metadata is held to, or outside of what is supported; every one of them has to be rejected.
var invalidMetadata = []struct {
	name        string
	mutate      func(t *testing.T, metadata string) string
	wantContain string
}{
	{
		name: "duplicate keys (case-insensitive) in a segment",
		mutate: func(t *testing.T, metadata string) string {
			return replaceInSegment(t, metadata, `"encryption":"aes-xts-plain64"`, `"encryption":"aes-xts-plain64","ENCRYPTION":"aes-xts-plain64"`)
		},
		wantContain: `duplicate object keys "encryption" and "ENCRYPTION" (case-insensitive) at $.segments.0`,
	},
	{
		name: "duplicate segment type keys (case-insensitive)",
		mutate: func(t *testing.T, metadata string) string {
			return replaceInSegment(t, metadata, `"type":"crypt"`, `"type":"crypt","TYPE":"crypt"`)
		},
		wantContain: `duplicate object keys "type" and "TYPE" (case-insensitive) at $.segments.0`,
	},
	{
		name: "unsupported segment encryption",
		mutate: func(t *testing.T, metadata string) string {
			return replaceInSegment(t, metadata, `"encryption":"aes-xts-plain64"`, `"encryption":"aes-cbc-essiv:sha256"`)
		},
		wantContain: `segment 0 has unexpected encryption "aes-cbc-essiv:sha256"`,
	},
	{
		name: "duplicate key",
		mutate: func(t *testing.T, metadata string) string {
			return replaceInSegment(t, metadata, `"encryption":"aes-xts-plain64"`, `"encryption":"aes-xts-plain64","encryption":"aes-xts-plain64"`)
		},
		wantContain: `duplicate object key "encryption" at $.segments.0`,
	},
	{
		name: "duplicate segment",
		mutate: func(t *testing.T, metadata string) string {
			return replaceInSegment(t, metadata, `"0":{"type":"crypt"`, `"0":{"type":"crypt","offset":"16777216","size":"dynamic"},"0":{"type":"crypt"`)
		},
		wantContain: `duplicate object key "0" at $.segments`,
	},
	{
		name: "duplicate keys (case-insensitive) in a keyslot",
		mutate: func(t *testing.T, metadata string) string {
			return strings.Replace(metadata, `"type":"argon2id"`, `"type":"argon2id","Type":"argon2id"`, 1)
		},
		wantContain: `duplicate object keys "type" and "Type" (case-insensitive) at $.keyslots.0.kdf`,
	},
	{
		name: "non-ASCII key",
		mutate: func(t *testing.T, metadata string) string {
			return strings.Replace(metadata, `"kdf":`, `"\u212adf":`, 1)
		},
		wantContain: "isn't printable ASCII",
	},
	{
		name: "control character in a key",
		mutate: func(t *testing.T, metadata string) string {
			return replaceInSegment(t, metadata, `"encryption":"aes-xts-plain64"`, `"encryption":"aes-xts-plain64","encryption\u0000":"aes-xts-plain64"`)
		},
		wantContain: "isn't printable ASCII",
	},
	{
		name: "top-level key spelled in another case",
		mutate: func(t *testing.T, metadata string) string {
			return strings.Replace(metadata, `"segments":`, `"Segments":`, 1)
		},
		wantContain: `object key "Segments" at $ should be spelled "segments"`,
	},
	{
		name: "segment key spelled in another case",
		mutate: func(t *testing.T, metadata string) string {
			return replaceInSegment(t, metadata, `"encryption":"aes-xts-plain64"`, `"Encryption":"aes-xts-plain64"`)
		},
		wantContain: `object key "Encryption" at $.segments.0 should be spelled "encryption"`,
	},
	{
		name: "NUL in a value",
		mutate: func(t *testing.T, metadata string) string {
			return replaceInSegment(t, metadata, `"size":"dynamic"`, `"size":"dynamic\u0000"`)
		},
		wantContain: "string with a NUL byte at $.segments.0.size",
	},
}

// headerCopyBytes builds one copy of the LUKS2 header (binary header and JSON area) with a valid checksum.
func headerCopyBytes(offset uint64, metadata string, seqid uint64) []byte {
	return headerCopyBytesSized(offset, fixtureHdrSize, metadata, seqid)
}

// headerCopyBytesSized builds one copy of the LUKS2 header of the given size.
func headerCopyBytesSized(offset, hdrSize uint64, metadata string, seqid uint64) []byte {
	raw := make([]byte, hdrSize)

	if offset == 0 {
		copy(raw, "LUKS\xba\xbe")
	} else {
		copy(raw, "SKUL\xba\xbe")
	}

	binary.BigEndian.PutUint16(raw[6:8], 2)
	binary.BigEndian.PutUint64(raw[8:16], hdrSize)
	binary.BigEndian.PutUint64(raw[16:24], seqid)
	copy(raw[72:104], "sha256")
	copy(raw[168:208], "3e0bf4cd-1bf7-4c5e-8e48-2c4b2c4f4b1f")
	binary.BigEndian.PutUint64(raw[256:264], offset)
	copy(raw[4096:], metadata)

	sealHeaderCopy(raw)

	return raw
}

// sealHeaderCopy recomputes the SHA-256 checksum of a header copy.
func sealHeaderCopy(raw []byte) {
	clear(raw[448:512])

	sum := sha256.Sum256(raw)
	copy(raw[448:], sum[:])
}

func writeFixtureImage(t *testing.T, primary, secondary []byte) string {
	t.Helper()

	return writeFixtureImageAt(t, fixtureChunk{0, primary}, fixtureChunk{int64(len(primary)), secondary})
}

// fixtureChunk is data to write at an offset of a fixture image.
type fixtureChunk struct { //nolint:govet // offset first reads better in the fixtures
	offset int64
	data   []byte
}

// writeFixtureImageAt writes the chunks, in order, to a fresh fixture image.
func writeFixtureImageAt(t *testing.T, chunks ...fixtureChunk) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "image.raw")

	f, err := os.Create(path)
	require.NoError(t, err)

	defer f.Close() //nolint:errcheck

	// sparse, large enough for a large data offset
	require.NoError(t, f.Truncate(fixtureImageSize))

	for _, chunk := range chunks {
		_, err = f.WriteAt(chunk.data, chunk.offset)
		require.NoError(t, err)
	}

	return path
}

// damaged returns a copy of a header copy with a byte of its JSON area changed, so that its
// checksum doesn't match anymore.
func damaged(raw []byte) []byte {
	raw = bytes.Clone(raw)
	raw[len(raw)-1] ^= 0xff

	return raw
}

// resealed applies the change to a header copy and recomputes its checksum.
func resealed(raw []byte, change func([]byte)) []byte {
	raw = bytes.Clone(raw)
	change(raw)
	sealHeaderCopy(raw)

	return raw
}

// withKeySize sets the key size of keyslot 0 in the metadata, to tell header copies apart.
func withKeySize(t *testing.T, metadata string, keySize int) string {
	t.Helper()

	require.Contains(t, metadata, `"type":"luks2","key_size":64,"af"`)

	return strings.Replace(metadata, `"type":"luks2","key_size":64,"af"`, fmt.Sprintf(`"type":"luks2","key_size":%d,"af"`, keySize), 1)
}

// withLargeHeaders resizes the metadata areas the way cryptsetup does for copies of the header of
// largeHdrSize bytes: the keyslots area shrinks to leave the data offset where it is.
func withLargeHeaders(t *testing.T, metadata string) string {
	t.Helper()

	old := `"config":{"json_size":"12288","keyslots_size":"16744448"}`
	require.Contains(t, metadata, old)

	return strings.Replace(metadata, old, fmt.Sprintf(`"config":{"json_size":"%d","keyslots_size":"%d"}`,
		largeHdrSize-4096, 16777216-2*largeHdrSize), 1)
}

// withSecondKeyslot adds keyslot 1, a copy of keyslot 0 with another key size, bound to segment 0
// or not.
func withSecondKeyslot(t *testing.T, metadata string, keySize int, bound bool) string {
	t.Helper()

	keyslot := withKeySize(t, `"type":"luks2","key_size":64,"af"`, keySize)
	_, rest, ok := strings.Cut(metadata, `"keyslots":{"0":{"type":"luks2","key_size":64,"af"`)
	require.True(t, ok)

	keyslot0, _, ok := strings.Cut(rest, `}}},"tokens"`)
	require.True(t, ok)

	metadata = strings.Replace(metadata, `}}},"tokens"`, `}},"1":{`+keyslot+keyslot0+`}}},"tokens"`, 1)

	if bound {
		metadata = strings.Replace(metadata, `"keyslots":["0"]`, `"keyslots":["0","1"]`, 1)
	}

	return metadata
}

// rewriteHeaderMetadata rewrites the JSON metadata of both copies of an existing LUKS2 header,
// bumping the seqid and recomputing the checksums, so that the header stays consistent.
func rewriteHeaderMetadata(t *testing.T, path string, mutate func(string) string) {
	t.Helper()

	f, err := os.OpenFile(path, os.O_RDWR, 0)
	require.NoError(t, err)

	defer f.Close() //nolint:errcheck

	binHdr := make([]byte, 24)
	_, err = io.ReadFull(f, binHdr)
	require.NoError(t, err)

	hdrSize := binary.BigEndian.Uint64(binHdr[8:16])

	copies := make([][]byte, 2)

	var seqid uint64

	for i := range copies {
		copies[i] = make([]byte, hdrSize)

		_, err = f.ReadAt(copies[i], int64(i)*int64(hdrSize))
		require.NoError(t, err)

		seqid = max(seqid, binary.BigEndian.Uint64(copies[i][16:24]))
	}

	for i, raw := range copies {
		metadata, _, _ := bytes.Cut(raw[4096:], []byte{0})
		rewritten := mutate(string(metadata))
		require.Less(t, len(rewritten), len(raw)-4096)

		clear(raw[4096:])
		copy(raw[4096:], rewritten)
		binary.BigEndian.PutUint64(raw[16:24], seqid+1)
		sealHeaderCopy(raw)

		_, err = f.WriteAt(raw, int64(i)*int64(hdrSize))
		require.NoError(t, err)
	}
}

// damageHeaderCopy sets the last byte of the JSON area (zero padding) of a copy of the header on
// disk (0 is the primary copy, 1 the secondary one), so that its checksum doesn't match anymore.
func damageHeaderCopy(t *testing.T, path string, index int) {
	t.Helper()

	f, err := os.OpenFile(path, os.O_RDWR, 0)
	require.NoError(t, err)

	defer f.Close() //nolint:errcheck

	binHdr := make([]byte, 16)
	_, err = io.ReadFull(f, binHdr)
	require.NoError(t, err)

	hdrSize := int64(binary.BigEndian.Uint64(binHdr[8:16]))
	offset := int64(index+1)*hdrSize - 1

	_, err = f.WriteAt([]byte{0xff}, offset)
	require.NoError(t, err)
}

func readKeyslots(path string) error {
	_, err := luks.New(luks.AESXTSPlain64Cipher).ReadKeyslots(path)

	return err
}

func TestReadHeaderGenuine(t *testing.T) {
	t.Parallel()

	path := writeFixtureImage(t, headerCopyBytes(0, fixtureJSON, 3), headerCopyBytes(fixtureHdrSize, fixtureJSON, 3))

	keyslots, err := luks.New(luks.AESXTSPlain64Cipher).ReadKeyslots(path)
	require.NoError(t, err)

	require.Contains(t, keyslots.Keyslots, "0")
	assert.Equal(t, "argon2id", keyslots.Keyslots["0"].KDF.Type)
}

func TestReadHeaderInvalidMetadata(t *testing.T) {
	t.Parallel()

	for _, test := range invalidMetadata {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			metadata := test.mutate(t, fixtureJSON)

			path := writeFixtureImage(t, headerCopyBytes(0, metadata, 4), headerCopyBytes(fixtureHdrSize, metadata, 4))

			assert.ErrorContains(t, readKeyslots(path), test.wantContain)
		})
	}
}

// headerCopiesTest is a fixture image, and how reading its header has to turn out.
type headerCopiesTest struct {
	name        string
	wantContain string
	chunks      []fixtureChunk
	// wantKeySize tells which copy was used, if the header is accepted
	wantKeySize int64
}

func runHeaderCopiesTests(t *testing.T, tests []headerCopiesTest) {
	t.Helper()

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			path := writeFixtureImageAt(t, test.chunks...)

			keyslots, err := luks.New(luks.AESXTSPlain64Cipher).ReadKeyslots(path)

			if test.wantContain != "" {
				require.ErrorContains(t, err, test.wantContain)

				return
			}

			require.NoError(t, err)
			require.Contains(t, keyslots.Keyslots, "0")
			assert.Equal(t, test.wantKeySize, keyslots.Keyslots["0"].KeySize)
		})
	}
}

// fixtureVariants are the variants of the fixture metadata used by the header tests.
type fixtureVariants struct {
	invalid, keySize32, beyondDevice, largeOffset, largeKeyslotsArea, customToken, unterminated string
}

func newFixtureVariants(t *testing.T) fixtureVariants {
	t.Helper()

	return fixtureVariants{
		invalid:           invalidMetadata[0].mutate(t, fixtureJSON),
		keySize32:         withKeySize(t, fixtureJSON, 32),
		beyondDevice:      strings.Replace(fixtureJSON, `"offset":"16777216"`, `"offset":"2147483648"`, 1),
		largeOffset:       withKeySize(t, strings.Replace(fixtureJSON, `"offset":"16777216"`, `"offset":"1073741824"`, 1), 32),
		largeKeyslotsArea: strings.Replace(fixtureJSON, `"keyslots_size":"16744448"`, `"keyslots_size":"268435456"`, 1),
		customToken:       strings.Replace(fixtureJSON, `"tokens":{}`, `"tokens":{"0":{"type":"custom","keyslots":["0"],"UserData":{"sealedKey":"abc"}}}`, 1),
		unterminated:      fixtureJSON[:len(fixtureJSON)-1] + strings.Repeat(" ", fixtureHdrSize-4096-len(fixtureJSON)) + "}",
	}
}

const largeHdrSize = 2 * fixtureHdrSize

// TestReadHeaderCopies checks which copy of the header is used, and when.
func TestReadHeaderCopies(t *testing.T) {
	t.Parallel()

	v := newFixtureVariants(t)

	runHeaderCopiesTests(t, []headerCopiesTest{
		{
			name: "both copies intact",
			chunks: []fixtureChunk{
				{0, headerCopyBytes(0, fixtureJSON, 3)},
				{fixtureHdrSize, headerCopyBytes(fixtureHdrSize, fixtureJSON, 3)},
			},
			wantKeySize: 64,
		},
		{
			name: "secondary with a higher seqid",
			chunks: []fixtureChunk{
				{0, headerCopyBytes(0, fixtureJSON, 3)},
				{fixtureHdrSize, headerCopyBytes(fixtureHdrSize, v.keySize32, 4)},
			},
			wantKeySize: 32,
		},
		{
			name: "primary with a higher seqid",
			chunks: []fixtureChunk{
				{0, headerCopyBytes(0, v.keySize32, 4)},
				{fixtureHdrSize, headerCopyBytes(fixtureHdrSize, fixtureJSON, 3)},
			},
			wantKeySize: 32,
		},
		{
			name: "larger headers",
			chunks: []fixtureChunk{
				{0, headerCopyBytesSized(0, largeHdrSize, withLargeHeaders(t, fixtureJSON), 3)},
				{largeHdrSize, headerCopyBytesSized(largeHdrSize, largeHdrSize, withLargeHeaders(t, v.keySize32), 4)},
			},
			wantKeySize: 32,
		},
		{
			name: "damaged primary with a higher seqid",
			chunks: []fixtureChunk{
				{0, damaged(headerCopyBytes(0, fixtureJSON, 4))},
				{fixtureHdrSize, headerCopyBytes(fixtureHdrSize, v.keySize32, 3)},
			},
			wantKeySize: 32,
		},
		{
			name: "primary with the wrong magic",
			chunks: []fixtureChunk{
				{0, resealed(headerCopyBytes(0, fixtureJSON, 4), func(raw []byte) { raw[0] = 'X' })},
				{fixtureHdrSize, headerCopyBytes(fixtureHdrSize, v.keySize32, 3)},
			},
			wantKeySize: 32,
		},
		{
			name: "damaged secondary with a higher seqid",
			chunks: []fixtureChunk{
				{0, headerCopyBytes(0, fixtureJSON, 3)},
				{fixtureHdrSize, damaged(headerCopyBytes(fixtureHdrSize, v.keySize32, 4))},
			},
			wantKeySize: 64,
		},
		{
			name: "secondary at the wrong offset",
			chunks: []fixtureChunk{
				{0, headerCopyBytes(0, fixtureJSON, 3)},
				{fixtureHdrSize, resealed(headerCopyBytes(fixtureHdrSize, v.keySize32, 4), func(raw []byte) {
					binary.BigEndian.PutUint64(raw[256:264], 2*fixtureHdrSize)
				})},
			},
			wantKeySize: 64,
		},
		{
			name: "both copies damaged",
			chunks: []fixtureChunk{
				{0, damaged(headerCopyBytes(0, fixtureJSON, 3))},
				{fixtureHdrSize, damaged(headerCopyBytes(fixtureHdrSize, fixtureJSON, 3))},
			},
			wantContain: "both LUKS2 header copies are damaged",
		},
		{
			name: "damaged primary, invalid secondary",
			chunks: []fixtureChunk{
				{0, damaged(headerCopyBytes(0, fixtureJSON, 4))},
				{fixtureHdrSize, headerCopyBytes(fixtureHdrSize, v.invalid, 3)},
			},
			wantContain: "secondary LUKS2 header at offset 16384: JSON metadata: duplicate object keys",
		},
		{
			name: "invalid primary, damaged secondary",
			chunks: []fixtureChunk{
				{0, headerCopyBytes(0, v.invalid, 3)},
				{fixtureHdrSize, damaged(headerCopyBytes(fixtureHdrSize, fixtureJSON, 4))},
			},
			wantContain: "primary LUKS2 header: JSON metadata: duplicate object keys",
		},
		{
			name: "invalid secondary with a higher seqid",
			chunks: []fixtureChunk{
				{0, headerCopyBytes(0, fixtureJSON, 3)},
				{fixtureHdrSize, headerCopyBytes(fixtureHdrSize, v.invalid, 4)},
			},
			wantContain: "secondary LUKS2 header: JSON metadata: duplicate object keys",
		},
		{
			// both copies are validated, whichever has the higher seqid
			name: "invalid secondary with a lower seqid",
			chunks: []fixtureChunk{
				{0, headerCopyBytes(0, fixtureJSON, 4)},
				{fixtureHdrSize, headerCopyBytes(fixtureHdrSize, v.invalid, 3)},
			},
			wantContain: "secondary LUKS2 header: JSON metadata: duplicate object keys",
		},
		{
			name: "invalid primary with a lower seqid",
			chunks: []fixtureChunk{
				{0, headerCopyBytes(0, v.invalid, 3)},
				{fixtureHdrSize, headerCopyBytes(fixtureHdrSize, fixtureJSON, 4)},
			},
			wantContain: "primary LUKS2 header: JSON metadata: duplicate object keys",
		},
		{
			// the secondary copy is looked for at every offset it may be at, in order
			name: "damaged primary, secondary found at the first possible offset",
			chunks: []fixtureChunk{
				{0, damaged(headerCopyBytesSized(0, largeHdrSize, fixtureJSON, 4))},
				{fixtureHdrSize, headerCopyBytesSized(fixtureHdrSize, fixtureHdrSize, v.keySize32, 3)},
				{largeHdrSize, headerCopyBytesSized(largeHdrSize, largeHdrSize, fixtureJSON, 3)},
			},
			wantKeySize: 32,
		},
		{
			name: "damaged primary, invalid secondary at the first possible offset",
			chunks: []fixtureChunk{
				{0, damaged(headerCopyBytesSized(0, largeHdrSize, fixtureJSON, 4))},
				{fixtureHdrSize, headerCopyBytesSized(fixtureHdrSize, fixtureHdrSize, v.invalid, 3)},
				{largeHdrSize, headerCopyBytesSized(largeHdrSize, largeHdrSize, fixtureJSON, 3)},
			},
			wantContain: "secondary LUKS2 header at offset 16384: JSON metadata: duplicate object keys",
		},
	})
}

// TestReadHeaderChecks checks the checks of a single copy of the header.
func TestReadHeaderChecks(t *testing.T) {
	t.Parallel()

	v := newFixtureVariants(t)

	runHeaderCopiesTests(t, []headerCopiesTest{
		{
			// the checksum of the copy can't be checked, so it is validated as if it were intact
			name: "secondary with an unsupported checksum algorithm",
			chunks: []fixtureChunk{
				{0, headerCopyBytes(0, fixtureJSON, 3)},
				{fixtureHdrSize, resealed(headerCopyBytes(fixtureHdrSize, v.keySize32, 4), func(raw []byte) {
					clear(raw[72:104])
					copy(raw[72:104], "sha3-256")
				})},
			},
			wantKeySize: 32,
		},
		{
			name: "secondary with an unsupported checksum algorithm and invalid metadata",
			chunks: []fixtureChunk{
				{0, headerCopyBytes(0, fixtureJSON, 4)},
				{fixtureHdrSize, resealed(headerCopyBytes(fixtureHdrSize, v.invalid, 3), func(raw []byte) {
					clear(raw[72:104])
					copy(raw[72:104], "sha3-256")
				})},
			},
			wantContain: "secondary LUKS2 header: JSON metadata: duplicate object keys",
		},
		{
			name: "damaged primary, secondary with an unsupported checksum algorithm",
			chunks: []fixtureChunk{
				{0, damaged(headerCopyBytes(0, fixtureJSON, 4))},
				{fixtureHdrSize, resealed(headerCopyBytes(fixtureHdrSize, fixtureJSON, 3), func(raw []byte) {
					clear(raw[72:104])
					copy(raw[72:104], "sha3-256")
				})},
			},
			wantContain: `secondary LUKS2 header at offset 16384: checksum can't be verified: unsupported checksum algorithm "sha3-256"`,
		},
		{
			// sha1 isn't something cryptsetup writes, and it isn't available in FIPS 140-only mode
			name: "primary with an unsupported checksum algorithm",
			chunks: []fixtureChunk{
				{0, resealed(headerCopyBytes(0, fixtureJSON, 3), func(raw []byte) {
					clear(raw[72:104])
					copy(raw[72:104], "sha1")
				})},
				{fixtureHdrSize, headerCopyBytes(fixtureHdrSize, fixtureJSON, 3)},
			},
			wantContain: `primary LUKS2 header: checksum can't be verified: unsupported checksum algorithm "sha1"`,
		},
		{
			name: "custom token keys",
			chunks: []fixtureChunk{
				{0, headerCopyBytes(0, v.customToken, 3)},
				{fixtureHdrSize, headerCopyBytes(fixtureHdrSize, v.customToken, 3)},
			},
			wantKeySize: 64,
		},
		{
			name: "JSON metadata without a terminating zero",
			chunks: []fixtureChunk{
				{0, headerCopyBytes(0, v.unterminated, 3)},
				{fixtureHdrSize, headerCopyBytes(fixtureHdrSize, v.unterminated, 3)},
			},
			wantContain: "JSON metadata isn't terminated",
		},
		{
			name: "same seqid, different metadata",
			chunks: []fixtureChunk{
				{0, headerCopyBytes(0, fixtureJSON, 3)},
				{fixtureHdrSize, headerCopyBytes(fixtureHdrSize, v.keySize32, 3)},
			},
			wantContain: "same seqid but different JSON areas",
		},
		{
			name: "data after the JSON metadata",
			chunks: []fixtureChunk{
				{0, resealed(headerCopyBytes(0, fixtureJSON, 3), func(raw []byte) { raw[len(raw)-1] = '}' })},
				{fixtureHdrSize, headerCopyBytes(fixtureHdrSize, fixtureJSON, 3)},
			},
			wantContain: "unexpected data after the JSON metadata",
		},
		{
			name: "whitespace after the JSON metadata",
			chunks: []fixtureChunk{
				{0, headerCopyBytes(0, fixtureJSON+" ", 3)},
				{fixtureHdrSize, headerCopyBytes(fixtureHdrSize, fixtureJSON+" ", 3)},
			},
			wantContain: "JSON metadata isn't a single JSON object",
		},
		{
			name: "data offset beyond the device",
			chunks: []fixtureChunk{
				{0, headerCopyBytes(0, v.beyondDevice, 3)},
				{fixtureHdrSize, headerCopyBytes(fixtureHdrSize, v.beyondDevice, 3)},
			},
			wantContain: "beyond the end of the device",
		},
		{
			// only the headers and the keyslots area are read, however far the data is
			name: "large data offset",
			chunks: []fixtureChunk{
				{0, headerCopyBytes(0, v.largeOffset, 3)},
				{fixtureHdrSize, headerCopyBytes(fixtureHdrSize, v.largeOffset, 3)},
			},
			wantKeySize: 32,
		},
		{
			name:        "keyslots area overlapping the data",
			chunks:      bothCopies(strings.Replace(fixtureJSON, `"keyslots_size":"16744448"`, `"keyslots_size":"16777216"`, 1)),
			wantContain: "data offset 16777216 overlaps the LUKS2 header area (16809984 bytes)",
		},
		{
			name: "keyslots area too large",
			chunks: []fixtureChunk{
				{0, headerCopyBytes(0, v.largeKeyslotsArea, 3)},
				{fixtureHdrSize, headerCopyBytes(fixtureHdrSize, v.largeKeyslotsArea, 3)},
			},
			wantContain: "invalid LUKS2 keyslots area size 268435456",
		},
	})
}

// bothCopies is a fixture image with both copies of the header holding the metadata.
func bothCopies(metadata string) []fixtureChunk {
	return []fixtureChunk{
		{0, headerCopyBytes(0, metadata, 3)},
		{fixtureHdrSize, headerCopyBytes(fixtureHdrSize, metadata, 3)},
	}
}

// TestReadHeaderKeySize checks the volume key size the keyslots of the header describe.
func TestReadHeaderKeySize(t *testing.T) {
	t.Parallel()

	runHeaderCopiesTests(t, []headerCopiesTest{
		{
			name:        "bound keyslots with the same key size",
			chunks:      bothCopies(withSecondKeyslot(t, fixtureJSON, 64, true)),
			wantKeySize: 64,
		},
		{
			name:        "bound keyslots with different key sizes",
			chunks:      bothCopies(withSecondKeyslot(t, fixtureJSON, 32, true)),
			wantContain: "keyslots disagree on the key size",
		},
		{
			// cryptsetup luksAddKey --unbound --key-size 256
			name:        "unbound keyslot with another key size",
			chunks:      bothCopies(withSecondKeyslot(t, fixtureJSON, 32, false)),
			wantKeySize: 64,
		},
		{
			name:        "key size unsupported by the cipher",
			chunks:      bothCopies(withKeySize(t, fixtureJSON, 16)),
			wantContain: `unexpected key size 16 for cipher "aes-xts-plain64"`,
		},
		{
			name:        "AES-192-XTS",
			chunks:      bothCopies(withKeySize(t, fixtureJSON, 48)),
			wantKeySize: 48,
		},
	})
}

// TestReadHeaderLongKey makes sure the time to check the metadata doesn't grow with the length of
// a key times the number of the values under it.
func TestReadHeaderLongKey(t *testing.T) {
	t.Parallel()

	const hdrSize = 0x400000

	metadata := `{"` + strings.Repeat("k", 512*1024) + `":[` + strings.Repeat("1,", 256*1024) + `1]}`

	path := writeFixtureImageAt(
		t,
		fixtureChunk{0, headerCopyBytesSized(0, hdrSize, metadata, 3)},
		fixtureChunk{hdrSize, headerCopyBytesSized(hdrSize, hdrSize, metadata, 3)},
	)

	start := time.Now()

	// the metadata is fine as JSON, it just isn't LUKS2 metadata
	_, err := luks.New(luks.AESXTSPlain64Cipher).ReadKeyslots(path)
	require.ErrorContains(t, err, "LUKS2 header validation error")

	assert.Less(t, time.Since(start), 5*time.Second)
}

// TestReadHeaderCryptsetup runs the header checks on headers made by cryptsetup.
//
// It needs cryptsetup, but not root: the volume is an image file, and nothing is opened.
func TestReadHeaderCryptsetup(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("cryptsetup"); err != nil {
		t.Skip("cryptsetup is not available")
	}

	format := func(t *testing.T) string {
		t.Helper()

		path := filepath.Join(t.TempDir(), "image.raw")

		f, err := os.Create(path)
		require.NoError(t, err)
		require.NoError(t, f.Truncate(32*1024*1024))
		require.NoError(t, f.Close())

		cmd := exec.CommandContext(t.Context(), "cryptsetup", "luksFormat", "-q", "--type", "luks2",
			"--pbkdf-force-iterations", "4", "--pbkdf-memory", "32", "--key-file=-", path)
		cmd.Stdin = strings.NewReader("changeme")

		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "cryptsetup luksFormat failed: %s", out)

		return path
	}

	luksDump := func(t *testing.T, path string) error {
		t.Helper()

		out, err := exec.CommandContext(t.Context(), "cryptsetup", "luksDump", path).CombinedOutput()
		if err != nil {
			t.Logf("cryptsetup luksDump: %s", out)
		}

		return err
	}

	t.Run("genuine", func(t *testing.T) {
		t.Parallel()

		assert.NoError(t, readKeyslots(format(t)))
	})

	// a single damaged copy is fine, for cryptsetup and here alike
	for _, damage := range []struct {
		name    string
		copies  []int
		wantErr bool
	}{
		{name: "damaged primary", copies: []int{0}},
		{name: "damaged secondary", copies: []int{1}},
		{name: "both copies damaged", copies: []int{0, 1}, wantErr: true},
	} {
		t.Run(damage.name, func(t *testing.T) {
			t.Parallel()

			path := format(t)

			for _, index := range damage.copies {
				damageHeaderCopy(t, path, index)
			}

			err := readKeyslots(path)

			if damage.wantErr {
				require.ErrorContains(t, err, "both LUKS2 header copies are damaged")
				require.Error(t, luksDump(t, path))
			} else {
				require.NoError(t, err)
				require.NoError(t, luksDump(t, path))
			}
		})
	}

	for _, test := range invalidMetadata {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			path := format(t)

			rewriteHeaderMetadata(t, path, func(metadata string) string { return test.mutate(t, metadata) })

			assert.ErrorContains(t, readKeyslots(path), test.wantContain)
		})
	}
}

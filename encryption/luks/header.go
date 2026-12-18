// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package luks

import (
	"bytes"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/siderolabs/go-blockdevice/v2/block"
	"github.com/siderolabs/go-blockdevice/v2/encryption"
	"github.com/siderolabs/go-blockdevice/v2/internal/luks2"
)

// Layout of the LUKS2 header, see the LUKS2 on-disk format specification.
const (
	binaryHeaderSize = 4096

	secondaryMagic = "SKUL\xba\xbe"

	checksumOffset = 448
	checksumSize   = 64

	minHeaderSize = 0x4000
	maxHeaderSize = 0x400000

	// maxKeyslotsAreaSize is the largest keyslots area cryptsetup allows.
	maxKeyslotsAreaSize = 0x8000000
)

// secondaryHeaderOffsets are the offsets the secondary copy of the header is looked for at, in
// this order, when the primary copy is damaged and doesn't say where the secondary copy is.
var secondaryHeaderOffsets = []uint64{0x4000, 0x8000, 0x10000, 0x20000, 0x40000, 0x80000, 0x100000, 0x200000, 0x400000}

// validHeaderSizes are the sizes (binary header and JSON area) a LUKS2 header may have.
var validHeaderSizes = map[uint64]struct{}{
	0x4000:   {},
	0x8000:   {},
	0x10000:  {},
	0x20000:  {},
	0x40000:  {},
	0x80000:  {},
	0x100000: {},
	0x200000: {},
	0x400000: {},
}

// checksumAlgorithms are the header checksum algorithms accepted: cryptsetup writes sha256.
//
// LUKS2 allows sha1 as well, but nothing writes it, and it isn't available in FIPS 140-only mode.
var checksumAlgorithms = map[string]func() hash.Hash{
	"sha256": sha256.New,
	"sha512": sha512.New,
}

// errDamagedCopy marks a copy of the header which is damaged (wrong magic, bad checksum, ...).
//
// A damaged copy is skipped, and the other copy is used, the way cryptsetup does it: only the
// conditions under which cryptsetup skips a copy as well count as damage, and any other problem
// with a copy fails the whole header.
var errDamagedCopy = errors.New("damaged")

// errUnverifiableCopy marks a copy of the header whose checksum can't be checked here, as its
// checksum algorithm isn't supported (or its name is garbled).
//
// Such a copy is only accepted as the secondary copy next to an intact primary one, and it has to
// pass validation just like an intact copy.
var errUnverifiableCopy = errors.New("checksum can't be verified")

// knownFieldNames are the keys of the LUKS2 metadata which are decoded into struct fields here:
// they have to be spelled exactly the way cryptsetup writes them.
var knownFieldNames = map[string]struct{}{
	"keyslots":      {},
	"segments":      {},
	"digests":       {},
	"config":        {},
	"keyslots_size": {},
	"type":          {},
	"size":          {},
	"offset":        {},
	"iv_tweak":      {},
	"encryption":    {},
	"sector_size":   {},
	"flags":         {},
	"area":          {},
	"kdf":           {},
	"key_size":      {},
}

// headerExtras is the part of the LUKS2 metadata used here beyond encryption.JSONMetadata.
type headerExtras struct {
	Digests map[string]*headerDigest `json:"digests"`
	Config  struct {
		KeyslotsSize encryption.StringUint `json:"keyslots_size"`
	} `json:"config"`
}

// headerDigest is a LUKS2 digest: it binds the keyslots holding a volume key to the segments
// encrypted with it.
type headerDigest struct {
	Keyslots []string `json:"keyslots"`
	Segments []string `json:"segments"`
}

type luksHeader struct {
	jsonMetadata *encryption.JSONMetadata
	extras       *headerExtras
	header       luks2.Luks2Header
	raw          []byte

	// volumeKeySize is the size of the volume key of segment 0, in bytes, or zero if no keyslot
	// holds it.
	volumeKeySize uint64
}

// headerCopy is one of the two copies of the LUKS2 header, checked and parsed.
type headerCopy struct {
	metadata      *encryption.JSONMetadata
	extras        *headerExtras
	sb            luks2.Luks2Header
	json          []byte
	raw           []byte
	volumeKeySize uint64
	offset        uint64
}

// Read both LUKS headers.
//
// Each intact copy of the header has to pass validation; the copy with the higher seqid is the
// one used. A damaged copy is skipped, as long as the other one is intact.
func (l *LUKS) readHeader(deviceName string) (*luksHeader, error) {
	bd, err := block.NewFromPath(deviceName)
	if err != nil {
		return nil, err
	}

	defer bd.Close() //nolint:errcheck

	return parseHeader(bd.File())
}

func parseHeader(f io.ReadSeeker) (*luksHeader, error) {
	selected, err := selectHeaderCopy(f)
	if err != nil {
		return nil, err
	}

	hdrSize := uint64(len(selected.raw))
	dataOffset := uint64(selected.metadata.Segments["0"].Offset)
	keyslotsSize := uint64(selected.extras.Config.KeyslotsSize)

	if keyslotsSize == 0 || keyslotsSize > maxKeyslotsAreaSize {
		return nil, fmt.Errorf("invalid LUKS2 keyslots area size %d", keyslotsSize)
	}

	// the detached header is both copies of the header and the keyslots area, the way
	// 'cryptsetup luksHeaderBackup' saves it; the data follows it
	headerAreaSize := 2*hdrSize + keyslotsSize

	if dataOffset < headerAreaSize {
		return nil, fmt.Errorf("data offset %d overlaps the LUKS2 header area (%d bytes)", dataOffset, headerAreaSize)
	}

	deviceSize, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, err
	}

	if dataOffset > uint64(deviceSize) {
		return nil, fmt.Errorf("data offset %d is beyond the end of the device (%d bytes)", dataOffset, deviceSize)
	}

	headerData := make([]byte, headerAreaSize)

	if err = readAt(f, headerData, 0); err != nil {
		return nil, err
	}

	// validate the data passed to cryptsetup as the detached header
	final, err := selectHeaderCopy(bytes.NewReader(headerData))
	if err != nil {
		return nil, err
	}

	if final.offset != selected.offset || !bytes.Equal(final.raw, selected.raw) {
		return nil, errors.New("LUKS2 header changed while it was being read")
	}

	return &luksHeader{
		jsonMetadata:  final.metadata,
		extras:        final.extras,
		volumeKeySize: final.volumeKeySize,
		header:        final.sb,
		raw:           headerData,
	}, nil
}

// selectHeaderCopy reads both copies of the header and returns the one to use.
func selectHeaderCopy(f io.ReadSeeker) (*headerCopy, error) {
	var secondary *headerCopy

	primary, err := readHeaderCopy(f, 0, false)

	switch {
	case err == nil:
		// the primary copy says where the secondary copy is
		// a secondary copy whose checksum can't be checked is validated like an intact one
		secondary, err = readHeaderCopy(f, uint64(len(primary.raw)), true)
		if err != nil {
			if !errors.Is(err, errDamagedCopy) {
				return nil, fmt.Errorf("secondary LUKS2 header: %w", err)
			}

			secondary = nil
		}
	case errors.Is(err, errDamagedCopy):
		primary = nil

		// look for the secondary copy at every offset it may be at: the first intact one is the one
		for _, offset := range secondaryHeaderOffsets {
			secondary, err = readHeaderCopy(f, offset, false)
			if err == nil {
				break
			}

			if !errors.Is(err, errDamagedCopy) {
				return nil, fmt.Errorf("secondary LUKS2 header at offset %d: %w", offset, err)
			}

			secondary = nil
		}

		if secondary == nil {
			return nil, errors.New("both LUKS2 header copies are damaged")
		}
	default:
		return nil, fmt.Errorf("primary LUKS2 header: %w", err)
	}

	switch {
	case secondary == nil:
		return primary, nil
	case primary == nil:
		return secondary, nil
	}

	// validate that the headers are identical if they have the same seqid
	if primary.sb.Get_seqid() == secondary.sb.Get_seqid() {
		if !bytes.Equal(primary.json, secondary.json) {
			return nil, errors.New("LUKS2 headers have the same seqid but different JSON areas")
		}
	}

	// pick the header with the higher seqid (primary on a tie)
	if primary.sb.Get_seqid() < secondary.sb.Get_seqid() {
		return secondary, nil
	}

	return primary, nil
}

func readAt(f io.ReadSeeker, buf []byte, offset uint64) error {
	if _, err := f.Seek(int64(offset), io.SeekStart); err != nil {
		return err
	}

	_, err := io.ReadFull(f, buf)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: short read at offset %d", errDamagedCopy, offset)
	}

	return err
}

// readHeaderCopy reads, checks and parses a single copy of the LUKS2 header.
//
// A copy which is damaged gets an error wrapping errDamagedCopy. An intact copy has to pass all
// the other checks: the JSON metadata is held to a strict subset of JSON (see checkStrictJSON),
// and has to pass validateHeader. With allowUnverifiable, a copy whose checksum can't be checked
// is held to the same checks as an intact copy; otherwise, it fails the header.
func readHeaderCopy(f io.ReadSeeker, offset uint64, allowUnverifiable bool) (*headerCopy, error) {
	sb := make(luks2.Luks2Header, binaryHeaderSize)

	if err := readAt(f, sb, offset); err != nil {
		return nil, err
	}

	secondary := offset != 0

	expectedMagic := luks2.MagicValue
	if secondary {
		expectedMagic = secondaryMagic
	}

	if string(sb.Get_magic()) != expectedMagic {
		return nil, fmt.Errorf("%w: invalid magic %q", errDamagedCopy, string(sb.Get_magic()))
	}

	if sb.Get_version() != 2 {
		return nil, fmt.Errorf("%w: unexpected version %d", errDamagedCopy, sb.Get_version())
	}

	if sb.Get_hdr_offset() != offset {
		return nil, fmt.Errorf("%w: header offset %d doesn't match the actual offset %d", errDamagedCopy, sb.Get_hdr_offset(), offset)
	}

	hdrSize := sb.Get_hdr_size()

	if hdrSize < minHeaderSize || hdrSize > maxHeaderSize {
		return nil, fmt.Errorf("%w: invalid header size %d", errDamagedCopy, hdrSize)
	}

	if secondary && hdrSize != offset {
		return nil, fmt.Errorf("%w: header size %d doesn't match the offset %d", errDamagedCopy, hdrSize, offset)
	}

	raw := make([]byte, hdrSize)
	copy(raw, sb)

	if err := readAt(f, raw[binaryHeaderSize:], offset+binaryHeaderSize); err != nil {
		return nil, err
	}

	if err := verifyChecksum(raw); err != nil {
		if !allowUnverifiable || !errors.Is(err, errUnverifiableCopy) {
			return nil, err
		}
	}

	// the copy is intact: from here on, anything wrong with it fails the whole header
	return parseHeaderCopy(raw, offset)
}

// parseHeaderCopy checks and parses an intact copy of the LUKS2 header.
func parseHeaderCopy(raw []byte, offset uint64) (*headerCopy, error) {
	sb := luks2.Luks2Header(raw[:binaryHeaderSize])
	hdrSize := uint64(len(raw))

	if _, ok := validHeaderSizes[hdrSize]; !ok {
		return nil, fmt.Errorf("invalid LUKS2 header size %d", hdrSize)
	}

	jsonArea := raw[binaryHeaderSize:]

	jsonText, padding, terminated := bytes.Cut(jsonArea, []byte{0})

	// the JSON area holds the JSON text, terminated by a zero, and nothing but zeroes after it
	if !terminated {
		return nil, errors.New("JSON metadata isn't terminated")
	}

	if len(bytes.Trim(padding, "\x00")) != 0 {
		return nil, errors.New("unexpected data after the JSON metadata")
	}

	// ... and nothing but the one JSON object, not even whitespace around it
	if len(jsonText) == 0 || jsonText[0] != '{' || jsonText[len(jsonText)-1] != '}' {
		return nil, errors.New("JSON metadata isn't a single JSON object")
	}

	if err := checkStrictJSON(jsonText); err != nil {
		return nil, fmt.Errorf("JSON metadata: %w", err)
	}

	var metadata *encryption.JSONMetadata

	if err := json.Unmarshal(jsonText, &metadata); err != nil {
		return nil, fmt.Errorf("failed to unmarshal JSON area: %w", err)
	}

	if err := validateHeader(sb, metadata); err != nil {
		return nil, fmt.Errorf("LUKS2 header validation error: %w", err)
	}

	var extras *headerExtras

	if err := json.Unmarshal(jsonText, &extras); err != nil || extras == nil {
		return nil, fmt.Errorf("failed to unmarshal JSON area: %w", err)
	}

	volumeKeySize, err := segmentKeySize(metadata, extras.Digests)
	if err != nil {
		return nil, fmt.Errorf("LUKS2 header validation error: %w", err)
	}

	return &headerCopy{
		volumeKeySize: volumeKeySize,
		extras:        extras,
		sb:            sb,
		json:          jsonText,
		raw:           raw,
		offset:        offset,
		metadata:      metadata,
	}, nil
}

// validKeySizes are the volume key sizes, in bytes, accepted for each cipher.
var validKeySizes = map[string][]uint64{
	AESXTSPlain64CipherString: {32, 48, 64}, // AES-128-XTS, AES-192-XTS, AES-256-XTS
	XChaCha12String:           {32},
	XChaCha20String:           {32},
}

// segmentKeySize returns the size of the volume key of segment 0, in bytes, from the keyslots
// which hold it, as the digests say: they all have to agree on its size, and the size has to suit
// the cipher of the segment. It is zero if no keyslot holds the volume key.
//
// Keyslots which aren't bound to the segment (cryptsetup luksAddKey --unbound) are left out.
func segmentKeySize(metadata *encryption.JSONMetadata, digests map[string]*headerDigest) (uint64, error) {
	var keySize int64

	for id, keyslot := range metadata.Keyslots {
		if !keyslotBoundToSegment(digests, id, "0") {
			continue
		}

		if keyslot.KeySize <= 0 {
			return 0, fmt.Errorf("keyslot %s has invalid key size %d", id, keyslot.KeySize)
		}

		if keySize != 0 && keyslot.KeySize != keySize {
			return 0, fmt.Errorf("keyslots disagree on the key size: %d and %d", keySize, keyslot.KeySize)
		}

		keySize = keyslot.KeySize
	}

	if keySize == 0 {
		return 0, nil
	}

	cipher := metadata.Segments["0"].Encryption

	if !slices.Contains(validKeySizes[cipher], uint64(keySize)) {
		return 0, fmt.Errorf("unexpected key size %d for cipher %q", keySize, cipher)
	}

	return uint64(keySize), nil
}

// keyslotBoundToSegment tells whether a digest binds the keyslot to the segment.
func keyslotBoundToSegment(digests map[string]*headerDigest, keyslot, segment string) bool {
	for _, digest := range digests {
		if digest != nil && slices.Contains(digest.Keyslots, keyslot) && slices.Contains(digest.Segments, segment) {
			return true
		}
	}

	return false
}

// verifyChecksum checks the checksum of a header copy: the hash of the whole copy, binary header
// and JSON area, with the checksum field zeroed.
//
// A checksum which doesn't match marks the copy as damaged; a checksum algorithm which isn't
// supported here marks it as unverifiable.
func verifyChecksum(raw []byte) error {
	sb := luks2.Luks2Header(raw[:binaryHeaderSize])

	alg, _, terminated := bytes.Cut(sb.Get_checksum_alg(), []byte{0})
	if !terminated {
		return fmt.Errorf("%w: unterminated checksum algorithm", errUnverifiableCopy)
	}

	newHash, ok := checksumAlgorithms[string(alg)]
	if !ok {
		return fmt.Errorf("%w: unsupported checksum algorithm %q", errUnverifiableCopy, alg)
	}

	h := newHash()

	h.Write(raw[:checksumOffset])
	h.Write(make([]byte, checksumSize))
	h.Write(raw[checksumOffset+checksumSize:])

	sum := h.Sum(nil)

	if !bytes.Equal(sb.Get_csum()[:len(sum)], sum) {
		return fmt.Errorf("%w: checksum mismatch", errDamagedCopy)
	}

	return nil
}

// maxJSONDepth bounds the nesting of the JSON metadata; cryptsetup's own metadata nests four deep.
const maxJSONDepth = 32

// checkStrictJSON holds the JSON metadata to a strict subset of JSON, which is all cryptsetup
// writes:
//   - object keys are unique, compared case-insensitively;
//   - object keys are printable ASCII;
//   - the keys decoded into struct fields are spelled exactly (see knownFieldNames);
//   - strings don't contain NUL bytes;
//   - the document is valid UTF-8, with nothing after the top-level value.
func checkStrictJSON(data []byte) error {
	if !utf8.Valid(data) {
		return errors.New("invalid UTF-8")
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()

	w := jsonWalker{dec: dec}

	if err := w.walkValue(); err != nil {
		return err
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("unexpected data after the top-level value")
	}

	return nil
}

// jsonPathSegment is a step from a JSON value into one of its children: an object key, or an array index.
type jsonPathSegment struct {
	key     string
	index   int
	isIndex bool
}

// jsonWalker walks a JSON document token by token.
//
// It keeps the path to the value being walked as a stack of segments, and only renders it for an
// error message: building the path string for every value takes time quadratic in the size of a
// large document.
type jsonWalker struct {
	dec  *json.Decoder
	path []jsonPathSegment
}

// location renders the path to the value being walked, e.g. "$.keyslots.0.area".
func (w *jsonWalker) location() string {
	var sb strings.Builder

	sb.WriteByte('$')

	for _, segment := range w.path {
		if segment.isIndex {
			sb.WriteByte('[')
			sb.WriteString(strconv.Itoa(segment.index))
			sb.WriteByte(']')
		} else {
			sb.WriteByte('.')
			sb.WriteString(segment.key)
		}
	}

	return sb.String()
}

// walkChild walks the value which is the child of the current one under the segment.
func (w *jsonWalker) walkChild(segment jsonPathSegment) error {
	w.path = append(w.path, segment)

	if err := w.walkValue(); err != nil {
		// the path is left as it is, the walk stops here
		return err
	}

	w.path = w.path[:len(w.path)-1]

	return nil
}

func (w *jsonWalker) walkValue() error {
	if len(w.path) > maxJSONDepth {
		return fmt.Errorf("nesting deeper than %d levels at %s", maxJSONDepth, w.location())
	}

	tok, err := w.dec.Token()
	if err != nil {
		return fmt.Errorf("at %s: %w", w.location(), err)
	}

	switch v := tok.(type) {
	case json.Delim:
		switch v {
		case '{':
			return w.walkObject()
		case '[':
			for i := 0; w.dec.More(); i++ {
				if err = w.walkChild(jsonPathSegment{index: i, isIndex: true}); err != nil {
					return err
				}
			}

			if _, err = w.dec.Token(); err != nil {
				return fmt.Errorf("at %s: %w", w.location(), err)
			}
		default:
			return fmt.Errorf("unexpected delimiter %q at %s", v, w.location())
		}
	case string:
		if strings.IndexByte(v, 0) >= 0 {
			return fmt.Errorf("string with a NUL byte at %s", w.location())
		}
	}

	return nil
}

func (w *jsonWalker) walkObject() error {
	seen := map[string]string{}

	for w.dec.More() {
		tok, err := w.dec.Token()
		if err != nil {
			return fmt.Errorf("at %s: %w", w.location(), err)
		}

		key, ok := tok.(string)
		if !ok {
			return fmt.Errorf("unexpected object key %v at %s", tok, w.location())
		}

		for i := range len(key) {
			if key[i] < 0x20 || key[i] > 0x7e {
				return fmt.Errorf("object key %q at %s has a character which isn't printable ASCII", key, w.location())
			}
		}

		folded := strings.ToLower(key)

		if prev, dup := seen[folded]; dup {
			if prev == key {
				return fmt.Errorf("duplicate object key %q at %s", key, w.location())
			}

			return fmt.Errorf("duplicate object keys %q and %q (case-insensitive) at %s", prev, key, w.location())
		}

		if _, known := knownFieldNames[folded]; known && folded != key {
			return fmt.Errorf("object key %q at %s should be spelled %q", key, w.location(), folded)
		}

		seen[folded] = key

		if err = w.walkChild(jsonPathSegment{key: key}); err != nil {
			return err
		}
	}

	// closing '}'
	if _, err := w.dec.Token(); err != nil {
		return fmt.Errorf("at %s: %w", w.location(), err)
	}

	return nil
}

var validCiphers = map[string]struct{}{
	AESXTSPlain64CipherString: {},
	XChaCha12String:           {},
	XChaCha20String:           {},
}

func validateHeader(sb luks2.Luks2Header, metadata *encryption.JSONMetadata) error {
	if sb.Get_version() != 2 {
		return fmt.Errorf("unexpected LUKS2 primary header version: %d", sb.Get_version())
	}

	if metadata == nil {
		return errors.New("no metadata found")
	}

	if len(metadata.Keyslots) == 0 {
		return errors.New("no keyslots found")
	}

	for id, keyslot := range metadata.Keyslots {
		if keyslot == nil {
			return fmt.Errorf("keyslot %s is empty", id)
		}

		if keyslot.Type != "luks2" {
			return fmt.Errorf("keyslot %s has unexpected type %q", id, keyslot.Type)
		}

		if _, ok := validCiphers[keyslot.Area.Encryption]; !ok {
			return fmt.Errorf("keyslot %s has unexpected area encryption %q", id, keyslot.Area.Encryption)
		}

		// cryptsetup < 2.4.0 (e.g. 2.3.0) defaulted to argon2i, while newer versions default to argon2id.
		switch keyslot.KDF.Type {
		case "argon2id", "argon2i":
		default:
			return fmt.Errorf("keyslot %s has unexpected KDF type %q", id, keyslot.KDF.Type)
		}
	}

	if len(metadata.Segments) != 1 {
		return fmt.Errorf("expected 1 segment, got %d", len(metadata.Segments))
	}

	segment, ok := metadata.Segments["0"]
	if !ok || segment == nil {
		return errors.New("segment 0 not found")
	}

	if segment.Type != "crypt" {
		return fmt.Errorf("segment 0 has unexpected type %q", segment.Type)
	}

	if _, ok := validCiphers[segment.Encryption]; !ok {
		return fmt.Errorf("segment 0 has unexpected encryption %q", segment.Encryption)
	}

	if len(segment.Flags) > 0 {
		return fmt.Errorf("segment 0 has unexpected flags: %v", segment.Flags)
	}

	return nil
}

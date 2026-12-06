// Package searchshard implements a stateless, immutable, two-object binary
// search shard engine (gitslice.searchshard.v1) built directly on top of
// core/objectstore.Store byte-range reads.
//
// Each shard consists of two content-addressed objects:
//   - .toc  : zstd-compressed table of contents (full-read cached in LRU)
//   - .gidx : binary payload of zstd file-table blocks, delta-varint trigram
//     postings, symbol declaration postings, and identifier reference postings
//     (accessed strictly via exact byte-range reads; never downloaded whole).
package searchshard

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"path"
	"regexp/syntax"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

const (
	// FormatVersion is the binary format version of gitslice.searchshard.v1.
	FormatVersion uint32 = 1

	// DataMagic identifies a .gidx shard payload object.
	DataMagic = "GSIDX001"
	// TOCMagic identifies a .toc shard directory object.
	TOCMagic = "GSTOC001"

	// DefaultFileBlockSize is the number of files grouped into each zstd file-table block.
	DefaultFileBlockSize = 128
	// DefaultTargetShardBytes is the default raw source byte budget per shard.
	DefaultTargetShardBytes int64 = 64 << 20
	// DefaultMaxFilesPerShard caps the number of documents in a single shard.
	DefaultMaxFilesPerShard = 16384
	// DefaultMaxIndexableFileBytes skips oversized generated/data files from trigram indexing.
	DefaultMaxIndexableFileBytes = 1 << 20

	dataHeaderSize      = 16
	tocHeaderSize       = 40
	maxSignatureBytes   = 160
	binaryProbeBytes    = 8192
	maxBroadScanFiles   = 2000
	maxSelectiveTriList = 3
)

const (
	RefKindDecl   uint8 = 0
	RefKindRef    uint8 = 1
	RefKindImport uint8 = 2
)

// ErrQueryTooBroad is returned when a search pattern cannot be pruned with
// trigrams (for example <3-char literal or wildcard regex) and the routed scope
// exceeds the safe fallback file budget.
var ErrQueryTooBroad = errors.New("searchshard: query is too broad (provide >=3-char literal or narrow path_prefix)")

var (
	zstdEncOnce sync.Once
	zstdEnc     *zstd.Encoder
	zstdDecOnce sync.Once
	zstdDec     *zstd.Decoder
)

func getZstdEncoder() *zstd.Encoder {
	zstdEncOnce.Do(func() {
		enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
		if err != nil {
			panic(fmt.Sprintf("searchshard: init zstd encoder: %v", err))
		}
		zstdEnc = enc
	})
	return zstdEnc
}

func getZstdDecoder() *zstd.Decoder {
	zstdDecOnce.Do(func() {
		dec, err := zstd.NewReader(nil)
		if err != nil {
			panic(fmt.Sprintf("searchshard: init zstd decoder: %v", err))
		}
		zstdDec = dec
	})
	return zstdDec
}

// ShardTOCKey returns the canonical ObjectStore key for a shard's .toc object.
func ShardTOCKey(shardID string) string {
	h := trimHashPrefix(shardID)
	if len(h) >= 4 {
		return path.Join("search", "shards", h[:2], h[2:4], h+".toc")
	}
	return path.Join("search", "shards", h+".toc")
}

// ShardDataKey returns the canonical ObjectStore key for a shard's .gidx payload object.
func ShardDataKey(shardID string) string {
	h := trimHashPrefix(shardID)
	if len(h) >= 4 {
		return path.Join("search", "shards", h[:2], h[2:4], h+".gidx")
	}
	return path.Join("search", "shards", h+".gidx")
}

// ManifestKey returns the canonical ObjectStore key for a sharded index manifest.
func ManifestKey(manifestID string) string {
	h := trimHashPrefix(manifestID)
	if len(h) >= 4 {
		return path.Join("search", "manifests", h[:2], h[2:4], h+".json")
	}
	return path.Join("search", "manifests", h+".json")
}

func trimHashPrefix(id string) string {
	return strings.TrimPrefix(strings.TrimSpace(id), "sha256:")
}

// Manifest describes a complete immutable sharded search snapshot for a commit.
type Manifest struct {
	FormatVersion uint32      `json:"format_version"`
	CommitHash    string      `json:"commit_hash,omitempty"`
	CreatedAt     time.Time   `json:"created_at"`
	TotalFiles    int         `json:"total_files"`
	TotalRawBytes int64       `json:"total_raw_bytes"`
	Shards        []ShardMeta `json:"shards"`
}

// ShardMeta describes a single immutable shard inside a Manifest.
type ShardMeta struct {
	ShardID   string `json:"shard_id"`
	MinPath   string `json:"min_path"`
	MaxPath   string `json:"max_path"`
	DocCount  int    `json:"doc_count"`
	RawBytes  int64  `json:"raw_bytes"`
	TOCBytes  int64  `json:"toc_bytes"`
	DataBytes int64  `json:"data_bytes"`
}

// FileMeta holds compact per-document metadata stored inside a zstd file-table block.
type FileMeta struct {
	Path        string
	ContentHash string
	Language    string
	RawSize     uint64
}

// BlockLoc identifies a byte range inside a .gidx payload object.
type BlockLoc struct {
	Offset uint64
	Length uint32
}

// TrigramEntry maps a packed 3-byte trigram to its posting byte range and document frequency.
// Packed to 16 bytes (0 padding) to minimize warm multi-hundred-shard TOC RAM;
// uint32 Offset supports shards up to 4 GiB.
type TrigramEntry struct {
	Tri    uint32
	Offset uint32
	Length uint32
	DF     uint32
}

// HashEntry maps a 64-bit lowercase FNV-1a symbol/reference hash to its posting byte range.
// Packed to 16 bytes (0 padding) to minimize warm multi-hundred-shard TOC RAM.
type HashEntry struct {
	Hash   uint64
	Offset uint32
	Length uint32
}

// ShardTOC is the parsed in-memory table of contents for a single shard.
type ShardTOC struct {
	Version       uint32
	DocCount      uint32
	FileBlockSize uint32
	Flags         uint32
	MinPath       string
	MaxPath       string
	FileBlocks    []BlockLoc
	Trigrams      []TrigramEntry // sorted ascending by Tri
	Symbols       []HashEntry    // sorted ascending by Hash
	Refs          []HashEntry    // sorted ascending by Hash
}

// LookupTrigram performs binary search for tri in the shard TOC.
func (t *ShardTOC) LookupTrigram(tri uint32) (TrigramEntry, bool) {
	idx := sort.Search(len(t.Trigrams), func(i int) bool {
		return t.Trigrams[i].Tri >= tri
	})
	if idx < len(t.Trigrams) && t.Trigrams[idx].Tri == tri {
		return t.Trigrams[idx], true
	}
	return TrigramEntry{}, false
}

// LookupSymbol performs binary search for nameHash in the symbol declaration directory.
func (t *ShardTOC) LookupSymbol(nameHash uint64) (HashEntry, bool) {
	idx := sort.Search(len(t.Symbols), func(i int) bool {
		return t.Symbols[i].Hash >= nameHash
	})
	if idx < len(t.Symbols) && t.Symbols[idx].Hash == nameHash {
		return t.Symbols[idx], true
	}
	return HashEntry{}, false
}

// LookupRef performs binary search for nameHash in the identifier reference directory.
func (t *ShardTOC) LookupRef(nameHash uint64) (HashEntry, bool) {
	idx := sort.Search(len(t.Refs), func(i int) bool {
		return t.Refs[i].Hash >= nameHash
	})
	if idx < len(t.Refs) && t.Refs[idx].Hash == nameHash {
		return t.Refs[idx], true
	}
	return HashEntry{}, false
}

// SymbolPosting is a single declaration entry encoded in the symbol posting section.
type SymbolPosting struct {
	DocID     uint32
	Line      uint32
	Column    uint32
	EndLine   uint32
	Kind      string
	Name      string
	Signature string
}

// RefPosting is a single identifier reference entry encoded in the reference posting section.
type RefPosting struct {
	DocID   uint32
	Line    uint32
	Column  uint32
	RefKind uint8
	Name    string
	Target  string
}

// HashName computes a deterministic 64-bit FNV-1a hash of the ASCII-lowercased name.
func HashName(name string) uint64 {
	h := fnv.New64a()
	var buf [64]byte
	for i := 0; i < len(name); {
		n := 0
		for n < len(buf) && i < len(name) {
			buf[n] = asciiLower(name[i])
			n++
			i++
		}
		_, _ = h.Write(buf[:n])
	}
	return h.Sum64()
}

func asciiLower(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

// PackTrigram packs three ASCII-lowercased bytes into a 24-bit trigram key.
func PackTrigram(b0, b1, b2 byte) uint32 {
	return uint32(asciiLower(b0))<<16 | uint32(asciiLower(b1))<<8 | uint32(asciiLower(b2))
}

// IsLikelyBinary reports whether data looks like a binary blob (NUL byte in prefix).
func IsLikelyBinary(data []byte) bool {
	n := len(data)
	if n > binaryProbeBytes {
		n = binaryProbeBytes
	}
	return bytes.IndexByte(data[:n], 0) >= 0
}

// ExtractUniqueTrigrams extracts deduplicated 3-byte ASCII-lowercased trigrams
// from content, returning them sorted ascending.
func ExtractUniqueTrigrams(content []byte) []uint32 {
	if len(content) < 3 || IsLikelyBinary(content) {
		return nil
	}
	seen := make(map[uint32]struct{}, min(len(content), 4096))
	out := make([]uint32, 0, min(len(content), 4096))
	b0 := asciiLower(content[0])
	b1 := asciiLower(content[1])
	for i := 2; i < len(content); i++ {
		b2 := asciiLower(content[i])
		tri := uint32(b0)<<16 | uint32(b1)<<8 | uint32(b2)
		if _, ok := seen[tri]; !ok {
			seen[tri] = struct{}{}
			out = append(out, tri)
		}
		b0, b1 = b1, b2
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// ExtractLiteralTrigrams extracts deduplicated trigrams from a literal query string.
func ExtractLiteralTrigrams(s string) []uint32 {
	if len(s) < 3 {
		return nil
	}
	seen := make(map[uint32]struct{}, len(s))
	out := make([]uint32, 0, len(s)-2)
	b0 := asciiLower(s[0])
	b1 := asciiLower(s[1])
	for i := 2; i < len(s); i++ {
		b2 := asciiLower(s[i])
		tri := uint32(b0)<<16 | uint32(b1)<<8 | uint32(b2)
		if _, ok := seen[tri]; !ok {
			seen[tri] = struct{}{}
			out = append(out, tri)
		}
		b0, b1 = b1, b2
	}
	return out
}

// NormalizePath normalizes repository-relative paths to forward-slash form
// with no leading slash.
func NormalizePath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	p = strings.TrimPrefix(p, "/")
	if p == "" || p == "." {
		return ""
	}
	return path.Clean(p)
}

// NormalizePathPrefixes cleans a list of slice/query path prefixes.
func NormalizePathPrefixes(prefixes []string) []string {
	if len(prefixes) == 0 {
		return nil
	}
	out := make([]string, 0, len(prefixes))
	for _, raw := range prefixes {
		p := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
		p = strings.TrimPrefix(p, "/")
		p = strings.TrimSuffix(p, "/")
		if p == "" || p == "." {
			// Root prefix matches everything.
			return nil
		}
		out = append(out, p)
	}
	return out
}

// PathMatchesPrefixes reports whether normalized path p falls under any prefix.
// An empty prefix list matches all paths.
func PathMatchesPrefixes(p string, prefixes []string) bool {
	if len(prefixes) == 0 {
		return true
	}
	for _, pref := range prefixes {
		if p == pref || strings.HasPrefix(p, pref+"/") {
			return true
		}
	}
	return false
}

// PathRangeOverlapsPrefixes reports whether a shard covering [minPath, maxPath]
// can possibly contain any file matching any normalized prefix in prefixes.
func PathRangeOverlapsPrefixes(minPath, maxPath string, prefixes []string) bool {
	if len(prefixes) == 0 {
		return true
	}
	for _, pref := range prefixes {
		// Upper bound for strings equal to pref or starting with pref+"/":
		// '/' is 0x2F, '0' is 0x30, so pref + "0" > pref + "/" + anything.
		// Using pref + "\xff" safely covers exact match pref and all pref+"/...".
		upper := pref + "\xff"
		if minPath <= upper && maxPath >= pref {
			return true
		}
	}
	return false
}

// EncodeTOC serializes and zstd-compresses a ShardTOC.
func EncodeTOC(toc *ShardTOC) ([]byte, error) {
	if toc == nil {
		return nil, errors.New("searchshard: nil toc")
	}
	var buf bytes.Buffer
	buf.Grow(tocHeaderSize + len(toc.MinPath) + len(toc.MaxPath) +
		len(toc.FileBlocks)*12 + len(toc.Trigrams)*20 +
		(len(toc.Symbols)+len(toc.Refs))*20)

	var hdr [tocHeaderSize]byte
	copy(hdr[0:8], TOCMagic)
	binary.LittleEndian.PutUint32(hdr[8:12], toc.Version)
	binary.LittleEndian.PutUint32(hdr[12:16], toc.DocCount)
	binary.LittleEndian.PutUint32(hdr[16:20], toc.FileBlockSize)
	binary.LittleEndian.PutUint32(hdr[20:24], uint32(len(toc.FileBlocks)))
	binary.LittleEndian.PutUint32(hdr[24:28], uint32(len(toc.Trigrams)))
	binary.LittleEndian.PutUint32(hdr[28:32], uint32(len(toc.Symbols)))
	binary.LittleEndian.PutUint32(hdr[32:36], uint32(len(toc.Refs)))
	binary.LittleEndian.PutUint32(hdr[36:40], toc.Flags)
	buf.Write(hdr[:])

	writeLenString(&buf, toc.MinPath)
	writeLenString(&buf, toc.MaxPath)

	// Delta-encode offsets for high zstd compression ratio.
	var prevOff uint64
	for _, blk := range toc.FileBlocks {
		writeUvarint(&buf, blk.Offset-prevOff)
		writeUvarint(&buf, uint64(blk.Length))
		prevOff = blk.Offset
	}

	var prevTri uint32
	prevOff = 0
	for _, te := range toc.Trigrams {
		writeUvarint(&buf, uint64(te.Tri-prevTri))
		writeUvarint(&buf, uint64(te.Offset)-prevOff)
		writeUvarint(&buf, uint64(te.Length))
		writeUvarint(&buf, uint64(te.DF))
		prevTri = te.Tri
		prevOff = uint64(te.Offset)
	}

	writeHashEntries(&buf, toc.Symbols)
	writeHashEntries(&buf, toc.Refs)

	return getZstdEncoder().EncodeAll(buf.Bytes(), nil), nil
}

func writeHashEntries(buf *bytes.Buffer, entries []HashEntry) {
	var prevHash uint64
	var prevOff uint64
	for _, e := range entries {
		writeUvarint(buf, e.Hash-prevHash)
		writeUvarint(buf, uint64(e.Offset)-prevOff)
		writeUvarint(buf, uint64(e.Length))
		prevHash = e.Hash
		prevOff = uint64(e.Offset)
	}
}

// DecodeTOC decompresses and deserializes a ShardTOC.
func DecodeTOC(raw []byte) (*ShardTOC, error) {
	plain, err := getZstdDecoder().DecodeAll(raw, nil)
	if err != nil {
		return nil, fmt.Errorf("searchshard: decompress toc: %w", err)
	}
	if len(plain) < tocHeaderSize {
		return nil, errors.New("searchshard: truncated toc header")
	}
	if string(plain[0:8]) != TOCMagic {
		return nil, fmt.Errorf("searchshard: invalid toc magic %q", string(plain[0:8]))
	}
	toc := &ShardTOC{
		Version:       binary.LittleEndian.Uint32(plain[8:12]),
		DocCount:      binary.LittleEndian.Uint32(plain[12:16]),
		FileBlockSize: binary.LittleEndian.Uint32(plain[16:20]),
		Flags:         binary.LittleEndian.Uint32(plain[36:40]),
	}
	if toc.Version != FormatVersion {
		return nil, fmt.Errorf("searchshard: unsupported toc version %d", toc.Version)
	}
	fileBlockCount := int(binary.LittleEndian.Uint32(plain[20:24]))
	triCount := int(binary.LittleEndian.Uint32(plain[24:28]))
	symCount := int(binary.LittleEndian.Uint32(plain[28:32]))
	refCount := int(binary.LittleEndian.Uint32(plain[32:36]))

	r := bytes.NewReader(plain[tocHeaderSize:])
	if toc.MinPath, err = readLenString(r); err != nil {
		return nil, fmt.Errorf("searchshard: decode toc min_path: %w", err)
	}
	if toc.MaxPath, err = readLenString(r); err != nil {
		return nil, fmt.Errorf("searchshard: decode toc max_path: %w", err)
	}

	toc.FileBlocks = make([]BlockLoc, fileBlockCount)
	var prevOff uint64
	for i := 0; i < fileBlockCount; i++ {
		delta, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, fmt.Errorf("searchshard: decode file block offset: %w", err)
		}
		length, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, fmt.Errorf("searchshard: decode file block length: %w", err)
		}
		prevOff += delta
		toc.FileBlocks[i] = BlockLoc{Offset: prevOff, Length: uint32(length)}
	}

	toc.Trigrams = make([]TrigramEntry, triCount)
	var prevTri uint32
	prevOff = 0
	for i := 0; i < triCount; i++ {
		triDelta, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, fmt.Errorf("searchshard: decode trigram key: %w", err)
		}
		offDelta, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, fmt.Errorf("searchshard: decode trigram offset: %w", err)
		}
		length, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, fmt.Errorf("searchshard: decode trigram length: %w", err)
		}
		df, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, fmt.Errorf("searchshard: decode trigram df: %w", err)
		}
		prevTri += uint32(triDelta)
		prevOff += offDelta
		toc.Trigrams[i] = TrigramEntry{
			Tri:    prevTri,
			Offset: uint32(prevOff),
			Length: uint32(length),
			DF:     uint32(df),
		}
	}

	if toc.Symbols, err = readHashEntries(r, symCount); err != nil {
		return nil, fmt.Errorf("searchshard: decode symbol toc: %w", err)
	}
	if toc.Refs, err = readHashEntries(r, refCount); err != nil {
		return nil, fmt.Errorf("searchshard: decode ref toc: %w", err)
	}
	return toc, nil
}

func readHashEntries(r *bytes.Reader, count int) ([]HashEntry, error) {
	out := make([]HashEntry, count)
	var prevHash uint64
	var prevOff uint64
	for i := 0; i < count; i++ {
		hDelta, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, err
		}
		offDelta, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, err
		}
		length, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, err
		}
		prevHash += hDelta
		prevOff += offDelta
		out[i] = HashEntry{
			Hash:   prevHash,
			Offset: uint32(prevOff),
			Length: uint32(length),
		}
	}
	return out, nil
}

func encodeFileBlock(files []FileMeta) []byte {
	var buf bytes.Buffer
	writeUvarint(&buf, uint64(len(files)))
	prevPath := ""
	for _, f := range files {
		shared := commonPrefixLen(prevPath, f.Path)
		writeUvarint(&buf, uint64(shared))
		writeLenString(&buf, f.Path[shared:])
		writeLenString(&buf, f.ContentHash)
		writeLenString(&buf, f.Language)
		writeUvarint(&buf, f.RawSize)
		prevPath = f.Path
	}
	return getZstdEncoder().EncodeAll(buf.Bytes(), nil)
}

func decodeFileBlock(raw []byte) ([]FileMeta, error) {
	plain, err := getZstdDecoder().DecodeAll(raw, nil)
	if err != nil {
		return nil, fmt.Errorf("searchshard: decompress file block: %w", err)
	}
	r := bytes.NewReader(plain)
	count, err := binary.ReadUvarint(r)
	if err != nil {
		return nil, fmt.Errorf("searchshard: decode file block count: %w", err)
	}
	out := make([]FileMeta, int(count))
	prevPath := ""
	for i := range out {
		shared, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, err
		}
		if int(shared) > len(prevPath) {
			return nil, errors.New("searchshard: invalid path prefix length in file block")
		}
		suffix, err := readLenString(r)
		if err != nil {
			return nil, err
		}
		fullPath := prevPath[:shared] + suffix
		hash, err := readLenString(r)
		if err != nil {
			return nil, err
		}
		lang, err := readLenString(r)
		if err != nil {
			return nil, err
		}
		size, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, err
		}
		out[i] = FileMeta{
			Path:        fullPath,
			ContentHash: hash,
			Language:    lang,
			RawSize:     size,
		}
		prevPath = fullPath
	}
	return out, nil
}

func encodeDocPostings(docIDs []uint32) []byte {
	var buf bytes.Buffer
	buf.Grow(len(docIDs)*2 + 8)
	writeUvarint(&buf, uint64(len(docIDs)))
	var prev uint32
	for i, id := range docIDs {
		if i == 0 {
			writeUvarint(&buf, uint64(id))
		} else {
			writeUvarint(&buf, uint64(id-prev))
		}
		prev = id
	}
	return buf.Bytes()
}

func decodeDocPostings(raw []byte) ([]uint32, error) {
	r := bytes.NewReader(raw)
	count, err := binary.ReadUvarint(r)
	if err != nil {
		return nil, fmt.Errorf("searchshard: decode doc posting count: %w", err)
	}
	out := make([]uint32, int(count))
	var prev uint32
	for i := range out {
		v, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, fmt.Errorf("searchshard: decode doc posting delta: %w", err)
		}
		if i == 0 {
			prev = uint32(v)
		} else {
			prev += uint32(v)
		}
		out[i] = prev
	}
	return out, nil
}

func encodeSymbolPostings(entries []SymbolPosting) []byte {
	var buf bytes.Buffer
	writeUvarint(&buf, uint64(len(entries)))
	var prevDoc uint32
	prevName := ""
	for i, e := range entries {
		if i == 0 {
			writeUvarint(&buf, uint64(e.DocID))
		} else {
			writeUvarint(&buf, uint64(e.DocID-prevDoc))
		}
		prevDoc = e.DocID
		writeUvarint(&buf, uint64(e.Line))
		writeUvarint(&buf, uint64(e.Column))
		writeUvarint(&buf, uint64(e.EndLine))
		writeLenString(&buf, e.Kind)
		if i > 0 && e.Name == prevName {
			writeLenString(&buf, "")
		} else {
			writeLenString(&buf, e.Name)
			prevName = e.Name
		}
		sig := e.Signature
		if len(sig) > maxSignatureBytes {
			sig = sig[:maxSignatureBytes]
		}
		writeLenString(&buf, sig)
	}
	return buf.Bytes()
}

func decodeSymbolPostings(raw []byte) ([]SymbolPosting, error) {
	r := bytes.NewReader(raw)
	count, err := binary.ReadUvarint(r)
	if err != nil {
		return nil, fmt.Errorf("searchshard: decode symbol posting count: %w", err)
	}
	out := make([]SymbolPosting, int(count))
	var prevDoc uint32
	prevName := ""
	for i := range out {
		d, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, err
		}
		if i == 0 {
			prevDoc = uint32(d)
		} else {
			prevDoc += uint32(d)
		}
		line, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, err
		}
		col, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, err
		}
		endLine, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, err
		}
		kind, err := readLenString(r)
		if err != nil {
			return nil, err
		}
		name, err := readLenString(r)
		if err != nil {
			return nil, err
		}
		if name == "" {
			name = prevName
		} else {
			prevName = name
		}
		sig, err := readLenString(r)
		if err != nil {
			return nil, err
		}
		out[i] = SymbolPosting{
			DocID:     prevDoc,
			Line:      uint32(line),
			Column:    uint32(col),
			EndLine:   uint32(endLine),
			Kind:      kind,
			Name:      name,
			Signature: sig,
		}
	}
	return out, nil
}

func encodeRefPostings(entries []RefPosting) []byte {
	var buf bytes.Buffer
	writeUvarint(&buf, uint64(len(entries)))
	var prevDoc uint32
	prevName := ""
	for i, e := range entries {
		if i == 0 {
			writeUvarint(&buf, uint64(e.DocID))
		} else {
			writeUvarint(&buf, uint64(e.DocID-prevDoc))
		}
		prevDoc = e.DocID
		writeUvarint(&buf, uint64(e.Line))
		writeUvarint(&buf, uint64(e.Column))
		buf.WriteByte(e.RefKind)
		if i > 0 && e.Name == prevName {
			writeLenString(&buf, "")
		} else {
			writeLenString(&buf, e.Name)
			prevName = e.Name
		}
		writeLenString(&buf, e.Target)
	}
	return buf.Bytes()
}

func decodeRefPostings(raw []byte) ([]RefPosting, error) {
	r := bytes.NewReader(raw)
	count, err := binary.ReadUvarint(r)
	if err != nil {
		return nil, fmt.Errorf("searchshard: decode ref posting count: %w", err)
	}
	out := make([]RefPosting, int(count))
	var prevDoc uint32
	prevName := ""
	for i := range out {
		d, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, err
		}
		if i == 0 {
			prevDoc = uint32(d)
		} else {
			prevDoc += uint32(d)
		}
		line, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, err
		}
		col, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, err
		}
		kindByte, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		name, err := readLenString(r)
		if err != nil {
			return nil, err
		}
		if name == "" {
			name = prevName
		} else {
			prevName = name
		}
		target, err := readLenString(r)
		if err != nil {
			return nil, err
		}
		out[i] = RefPosting{
			DocID:   prevDoc,
			Line:    uint32(line),
			Column:  uint32(col),
			RefKind: kindByte,
			Name:    name,
			Target:  target,
		}
	}
	return out, nil
}

func writeUvarint(buf *bytes.Buffer, v uint64) {
	var tmp [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(tmp[:], v)
	buf.Write(tmp[:n])
}

func writeLenString(buf *bytes.Buffer, s string) {
	writeUvarint(buf, uint64(len(s)))
	buf.WriteString(s)
}

func readLenString(r *bytes.Reader) (string, error) {
	n, err := binary.ReadUvarint(r)
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", nil
	}
	if n > uint64(r.Len()) {
		return "", io.ErrUnexpectedEOF
	}
	b := make([]byte, int(n))
	if _, err := io.ReadFull(r, b); err != nil {
		return "", err
	}
	return string(b), nil
}

func commonPrefixLen(a, b string) int {
	n := min(len(a), len(b))
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

// --- Trigram Query Planner (Literal & RE2 Regex AST) ---

type tqOp uint8

const (
	tqAll tqOp = iota
	tqAnd
	tqOr
)

type trigramQuery struct {
	op       tqOp
	trigrams []uint32        // required (tqAnd) or alternative (tqOr) leaf trigrams
	sub      []*trigramQuery // nested predicates
}

func trigramQueryFromLiteral(s string) *trigramQuery {
	tris := ExtractLiteralTrigrams(s)
	if len(tris) == 0 {
		return &trigramQuery{op: tqAll}
	}
	return &trigramQuery{op: tqAnd, trigrams: tris}
}

func trigramQueryFromRegex(pattern string) (*trigramQuery, error) {
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil, err
	}
	re = re.Simplify()
	return regexToTrigramQuery(re), nil
}

func regexToTrigramQuery(re *syntax.Regexp) *trigramQuery {
	if re == nil {
		return &trigramQuery{op: tqAll}
	}
	switch re.Op {
	case syntax.OpLiteral:
		return trigramQueryFromLiteral(string(re.Rune))
	case syntax.OpCapture, syntax.OpPlus:
		if len(re.Sub) == 1 {
			return regexToTrigramQuery(re.Sub[0])
		}
		return &trigramQuery{op: tqAll}
	case syntax.OpConcat:
		// Combine adjacent literal runs so e.g. "(a)(b)(c)" produces trigram "abc".
		var tris []uint32
		var subs []*trigramQuery
		var litBuf strings.Builder
		flushLit := func() {
			if litBuf.Len() >= 3 {
				tris = append(tris, ExtractLiteralTrigrams(litBuf.String())...)
			}
			litBuf.Reset()
		}
		for _, sub := range re.Sub {
			if sub.Op == syntax.OpLiteral {
				litBuf.WriteString(string(sub.Rune))
				continue
			}
			flushLit()
			q := regexToTrigramQuery(sub)
			if q.op == tqAll {
				continue
			}
			if q.op == tqAnd && len(q.sub) == 0 {
				tris = append(tris, q.trigrams...)
			} else {
				subs = append(subs, q)
			}
		}
		flushLit()
		tris = dedupeUint32(tris)
		if len(tris) == 0 && len(subs) == 0 {
			return &trigramQuery{op: tqAll}
		}
		if len(tris) == 0 && len(subs) == 1 {
			return subs[0]
		}
		return &trigramQuery{op: tqAnd, trigrams: tris, sub: subs}
	case syntax.OpAlternate:
		if len(re.Sub) == 0 {
			return &trigramQuery{op: tqAll}
		}
		subs := make([]*trigramQuery, 0, len(re.Sub))
		for _, sub := range re.Sub {
			q := regexToTrigramQuery(sub)
			if q.op == tqAll {
				// One unrestricted branch makes the whole alternation unrestricted.
				return &trigramQuery{op: tqAll}
			}
			subs = append(subs, q)
		}
		return &trigramQuery{op: tqOr, sub: subs}
	default:
		return &trigramQuery{op: tqAll}
	}
}

func dedupeUint32(in []uint32) []uint32 {
	if len(in) <= 1 {
		return in
	}
	sort.Slice(in, func(i, j int) bool { return in[i] < in[j] })
	out := in[:1]
	for _, v := range in[1:] {
		if v != out[len(out)-1] {
			out = append(out, v)
		}
	}
	return out
}

func refKindToString(k uint8) string {
	switch k {
	case RefKindDecl:
		return "declaration"
	case RefKindImport:
		return "import"
	default:
		return "reference"
	}
}

func stringToRefKind(s string) uint8 {
	switch strings.ToLower(s) {
	case "declaration":
		return RefKindDecl
	case "import":
		return RefKindImport
	default:
		return RefKindRef
	}
}

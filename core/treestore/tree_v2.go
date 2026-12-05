package treestore

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

const (
	treeV2Magic            = "GST2"
	treeV2HashDomainPrefix = "gitslice.tree.v2\x00"

	nodeKindLeaf     uint8 = 1
	nodeKindInternal uint8 = 2

	v2EntryKindOther     uint8 = 0
	v2EntryKindFile      uint8 = 1
	v2EntryKindDirectory uint8 = 2

	v2FlagHasTreeID           uint8 = 1 << 0
	v2FlagTreeIDRaw32         uint8 = 1 << 1
	v2FlagHasBlobID           uint8 = 1 << 2
	v2FlagBlobIDRaw32         uint8 = 1 << 3
	v2FlagHasContentHash      uint8 = 1 << 4
	v2FlagContentHashRaw32    uint8 = 1 << 5
	v2FlagContentHashEqBlobID uint8 = 1 << 6
	v2FlagKnownMask           uint8 = (1 << 7) - 1

	sha256Prefix    = "sha256:"
	sha256StringLen = len(sha256Prefix) + sha256.Size*2
)

// prollyHash computes a level-domain-separated 64-bit hash of key with a
// SplitMix64 avalanche finalizer so modulo chunk boundaries distribute
// uniformly even on sequential ASCII names and power-of-two targets.
func prollyHash(level uint8, key string) uint64 {
	h := fnvOffset64 ^ (uint64(level) * 0x9e3779b97f4a7c15)
	h *= fnvPrime64
	for i := 0; i < len(key); i++ {
		h ^= uint64(key[i])
		h *= fnvPrime64
	}
	h ^= h >> 30
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 27
	h *= 0x94d049bb133111eb
	h ^= h >> 31
	return h
}

func (c treeConfig) isBoundary(level uint8, key string, count int) bool {
	if count >= c.maxChunkEntries {
		return true
	}
	if count < c.minChunkEntries {
		return false
	}
	return prollyHash(level, key)%c.boundaryDenom == 0
}

func computeTreeV2ID(payload []byte) string {
	h := sha256.New()
	h.Write([]byte(treeV2HashDomainPrefix))
	h.Write(payload)
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sha256Prefix + hex.EncodeToString(sum[:])
}

// parseCanonicalSHA256 parses a canonical lowercase "sha256:<64-hex>" digest
// into its raw 32 bytes. Non-canonical strings (e.g. uppercase hex or legacy
// synthetic test IDs) return false so they round-trip verbatim as UTF-8 strings.
func parseCanonicalSHA256(s string) ([sha256.Size]byte, bool) {
	var out [sha256.Size]byte
	if len(s) != sha256StringLen || s[:len(sha256Prefix)] != sha256Prefix {
		return out, false
	}
	hexPart := s[len(sha256Prefix):]
	for i := 0; i < sha256.Size; i++ {
		hi, ok1 := lowerHexNibble(hexPart[2*i])
		lo, ok2 := lowerHexNibble(hexPart[2*i+1])
		if !ok1 || !ok2 {
			return out, false
		}
		out[i] = (hi << 4) | lo
	}
	return out, true
}

func lowerHexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	default:
		return 0, false
	}
}

func formatCanonicalSHA256(raw []byte) string {
	var buf [sha256StringLen]byte
	copy(buf[:len(sha256Prefix)], sha256Prefix)
	hex.Encode(buf[len(sha256Prefix):], raw)
	return string(buf[:])
}

func isV2BinaryPayload(data []byte) bool {
	return len(data) >= 4 &&
		data[0] == treeV2Magic[0] &&
		data[1] == treeV2Magic[1] &&
		data[2] == treeV2Magic[2] &&
		data[3] == treeV2Magic[3]
}

// encodeV2LeafNodeAndID encodes sorted entries into canonical binary
// gitslice.tree.v2 leaf format and computes its domain-separated TreeID.
func encodeV2LeafNodeAndID(entries []Entry) (treeID string, payload []byte) {
	estSize := 16 + len(entries)*88
	buf := make([]byte, 0, estSize)
	buf = append(buf, treeV2Magic...)
	buf = append(buf, nodeKindLeaf)
	buf = binary.AppendUvarint(buf, uint64(len(entries)))

	for i := range entries {
		e := &entries[i]
		buf = appendLenString(buf, e.Name)
		switch e.Kind {
		case "file":
			buf = append(buf, v2EntryKindFile)
		case "directory":
			buf = append(buf, v2EntryKindDirectory)
		default:
			buf = append(buf, v2EntryKindOther)
			buf = appendLenString(buf, e.Kind)
		}
		buf = binary.AppendUvarint(buf, uint64(e.Mode))
		buf = binary.AppendVarint(buf, e.Size)

		var flags uint8
		var treeRaw, blobRaw, contentRaw [sha256.Size]byte
		var treeIsRaw, blobIsRaw, contentIsRaw bool

		if e.TreeID != "" {
			flags |= v2FlagHasTreeID
			if treeRaw, treeIsRaw = parseCanonicalSHA256(e.TreeID); treeIsRaw {
				flags |= v2FlagTreeIDRaw32
			}
		}
		if e.BlobID != "" {
			flags |= v2FlagHasBlobID
			if blobRaw, blobIsRaw = parseCanonicalSHA256(e.BlobID); blobIsRaw {
				flags |= v2FlagBlobIDRaw32
			}
		}
		if e.ContentHash != "" {
			if e.BlobID != "" && e.ContentHash == e.BlobID {
				flags |= v2FlagHasContentHash | v2FlagContentHashEqBlobID
			} else {
				flags |= v2FlagHasContentHash
				if contentRaw, contentIsRaw = parseCanonicalSHA256(e.ContentHash); contentIsRaw {
					flags |= v2FlagContentHashRaw32
				}
			}
		}
		buf = append(buf, flags)

		if flags&v2FlagHasTreeID != 0 {
			if treeIsRaw {
				buf = append(buf, treeRaw[:]...)
			} else {
				buf = appendLenString(buf, e.TreeID)
			}
		}
		if flags&v2FlagHasBlobID != 0 {
			if blobIsRaw {
				buf = append(buf, blobRaw[:]...)
			} else {
				buf = appendLenString(buf, e.BlobID)
			}
		}
		if flags&v2FlagHasContentHash != 0 && flags&v2FlagContentHashEqBlobID == 0 {
			if contentIsRaw {
				buf = append(buf, contentRaw[:]...)
			} else {
				buf = appendLenString(buf, e.ContentHash)
			}
		}
	}

	return computeTreeV2ID(buf), buf
}

// encodeV2InternalNodeAndID encodes sorted chunk pointers into canonical binary
// gitslice.tree.v2 internal format and computes its domain-separated TreeID.
func encodeV2InternalNodeAndID(height uint8, chunks []ChunkPtr) (treeID string, payload []byte, totalEntries uint64, err error) {
	if height == 0 {
		return "", nil, 0, fmt.Errorf("internal tree node height must be >= 1")
	}
	if len(chunks) == 0 {
		return "", nil, 0, fmt.Errorf("internal tree node requires at least one chunk")
	}
	for i := range chunks {
		totalEntries += chunks[i].EntryCount
	}

	estSize := 24 + len(chunks)*64
	buf := make([]byte, 0, estSize)
	buf = append(buf, treeV2Magic...)
	buf = append(buf, nodeKindInternal)
	buf = append(buf, height)
	buf = binary.AppendUvarint(buf, totalEntries)
	buf = binary.AppendUvarint(buf, uint64(len(chunks)))

	for i := range chunks {
		ch := &chunks[i]
		rawID, ok := parseCanonicalSHA256(ch.ChunkTreeID)
		if !ok {
			return "", nil, 0, fmt.Errorf("chunk %d has non-canonical tree id %q", i, ch.ChunkTreeID)
		}
		buf = appendLenString(buf, ch.MinName)
		buf = appendLenString(buf, ch.MaxName)
		buf = append(buf, rawID[:]...)
		buf = binary.AppendUvarint(buf, ch.EntryCount)
	}

	return computeTreeV2ID(buf), buf, totalEntries, nil
}

// decodeTreeBytes auto-detects gitslice.tree.v2 binary ("GST2") vs legacy
// gitslice.tree.v1 JSON ('{') payloads and decodes them into a Node.
func decodeTreeBytes(data []byte) (Node, error) {
	if len(data) == 0 {
		return Node{}, fmt.Errorf("empty tree node payload")
	}
	if isV2BinaryPayload(data) {
		return decodeV2Node(data)
	}
	// Legacy gitslice.tree.v1 JSON payload.
	trimmed := data
	for len(trimmed) > 0 && (trimmed[0] == ' ' || trimmed[0] == '\t' || trimmed[0] == '\r' || trimmed[0] == '\n') {
		trimmed = trimmed[1:]
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return Node{}, fmt.Errorf("unrecognized tree payload magic")
	}
	var node Node
	if err := json.Unmarshal(data, &node); err != nil {
		return Node{}, err
	}
	if node.Version == "" {
		node.Version = treeVersionV1
	} else if node.Version != treeVersionV1 {
		return Node{}, fmt.Errorf("unsupported json tree version %q", node.Version)
	}
	node.nodeKind = nodeKindLeaf
	sortEntries(node.Entries)
	return node, nil
}

func decodeV2Node(data []byte) (Node, error) {
	if len(data) < 5 {
		return Node{}, fmt.Errorf("truncated tree v2 header")
	}
	kind := data[4]
	rem := data[5:]
	switch kind {
	case nodeKindLeaf:
		return decodeV2Leaf(rem)
	case nodeKindInternal:
		return decodeV2Internal(rem)
	default:
		return Node{}, fmt.Errorf("unsupported tree v2 node kind %d", kind)
	}
}

func decodeV2Leaf(rem []byte) (Node, error) {
	count, rem, err := readUvarint(rem)
	if err != nil {
		return Node{}, fmt.Errorf("tree v2 leaf count: %w", err)
	}
	// Each entry consumes at least 5 bytes (nameLen + kind + mode + size + flags).
	if count > uint64(len(rem))/5 {
		return Node{}, fmt.Errorf("tree v2 leaf count %d exceeds payload length %d", count, len(rem))
	}
	var entries []Entry
	if count > 0 {
		entries = make([]Entry, int(count))
	}
	for i := 0; i < int(count); i++ {
		var name string
		name, rem, err = readLenString(rem)
		if err != nil {
			return Node{}, fmt.Errorf("tree v2 entry %d name: %w", i, err)
		}
		if i > 0 && name <= entries[i-1].Name {
			return Node{}, fmt.Errorf("tree v2 leaf entries out of order or duplicate at %q", name)
		}
		if len(rem) < 1 {
			return Node{}, fmt.Errorf("tree v2 entry %d truncated kind", i)
		}
		kindByte := rem[0]
		rem = rem[1:]
		var entryKind string
		switch kindByte {
		case v2EntryKindFile:
			entryKind = "file"
		case v2EntryKindDirectory:
			entryKind = "directory"
		case v2EntryKindOther:
			entryKind, rem, err = readLenString(rem)
			if err != nil {
				return Node{}, fmt.Errorf("tree v2 entry %d custom kind: %w", i, err)
			}
		default:
			return Node{}, fmt.Errorf("tree v2 entry %d unknown kind byte %d", i, kindByte)
		}

		var mode uint64
		mode, rem, err = readUvarint(rem)
		if err != nil {
			return Node{}, fmt.Errorf("tree v2 entry %d mode: %w", i, err)
		}
		if mode > uint64(^uint32(0)) {
			return Node{}, fmt.Errorf("tree v2 entry %d mode overflow", i)
		}
		var size int64
		size, rem, err = readVarint(rem)
		if err != nil {
			return Node{}, fmt.Errorf("tree v2 entry %d size: %w", i, err)
		}
		if len(rem) < 1 {
			return Node{}, fmt.Errorf("tree v2 entry %d truncated flags", i)
		}
		flags := rem[0]
		rem = rem[1:]
		if flags&^v2FlagKnownMask != 0 {
			return Node{}, fmt.Errorf("tree v2 entry %d unknown flags 0x%02x", i, flags)
		}

		var treeID, blobID, contentHash string
		if flags&v2FlagHasTreeID != 0 {
			treeID, rem, err = readDigestOrString(rem, flags&v2FlagTreeIDRaw32 != 0)
			if err != nil {
				return Node{}, fmt.Errorf("tree v2 entry %d tree_id: %w", i, err)
			}
		}
		if flags&v2FlagHasBlobID != 0 {
			blobID, rem, err = readDigestOrString(rem, flags&v2FlagBlobIDRaw32 != 0)
			if err != nil {
				return Node{}, fmt.Errorf("tree v2 entry %d blob_id: %w", i, err)
			}
		}
		if flags&v2FlagHasContentHash != 0 {
			if flags&v2FlagContentHashEqBlobID != 0 {
				if flags&v2FlagHasBlobID == 0 {
					return Node{}, fmt.Errorf("tree v2 entry %d sets content_hash==blob_id without blob_id", i)
				}
				contentHash = blobID
			} else {
				contentHash, rem, err = readDigestOrString(rem, flags&v2FlagContentHashRaw32 != 0)
				if err != nil {
					return Node{}, fmt.Errorf("tree v2 entry %d content_hash: %w", i, err)
				}
			}
		}

		entries[i] = Entry{
			Name:        name,
			Kind:        entryKind,
			Mode:        uint32(mode),
			TreeID:      treeID,
			BlobID:      blobID,
			ContentHash: contentHash,
			Size:        size,
		}
	}
	if len(rem) != 0 {
		return Node{}, fmt.Errorf("tree v2 leaf has %d trailing bytes", len(rem))
	}
	return Node{
		Version:  treeVersionV2,
		Entries:  entries,
		nodeKind: nodeKindLeaf,
	}, nil
}

func decodeV2Internal(rem []byte) (Node, error) {
	if len(rem) < 1 {
		return Node{}, fmt.Errorf("tree v2 internal truncated height")
	}
	height := rem[0]
	rem = rem[1:]
	if height == 0 {
		return Node{}, fmt.Errorf("tree v2 internal height must be >= 1")
	}
	totalEntries, rem, err := readUvarint(rem)
	if err != nil {
		return Node{}, fmt.Errorf("tree v2 internal total entries: %w", err)
	}
	chunkCount, rem, err := readUvarint(rem)
	if err != nil {
		return Node{}, fmt.Errorf("tree v2 internal chunk count: %w", err)
	}
	if chunkCount == 0 {
		return Node{}, fmt.Errorf("tree v2 internal has 0 chunks")
	}
	// Each chunk consumes at least 35 bytes (1B minLen + 1B maxLen + 32B hash + 1B count).
	if chunkCount > uint64(len(rem))/35 {
		return Node{}, fmt.Errorf("tree v2 internal chunk count %d exceeds payload length %d", chunkCount, len(rem))
	}
	chunks := make([]ChunkPtr, int(chunkCount))
	var sumEntries uint64
	for i := 0; i < int(chunkCount); i++ {
		var minName, maxName string
		minName, rem, err = readLenString(rem)
		if err != nil {
			return Node{}, fmt.Errorf("tree v2 chunk %d min_name: %w", i, err)
		}
		maxName, rem, err = readLenString(rem)
		if err != nil {
			return Node{}, fmt.Errorf("tree v2 chunk %d max_name: %w", i, err)
		}
		if minName == "" || maxName == "" || minName > maxName {
			return Node{}, fmt.Errorf("tree v2 chunk %d invalid range [%q, %q]", i, minName, maxName)
		}
		if i > 0 && minName <= chunks[i-1].MaxName {
			return Node{}, fmt.Errorf("tree v2 chunk %d overlaps previous chunk (%q <= %q)", i, minName, chunks[i-1].MaxName)
		}
		if len(rem) < sha256.Size {
			return Node{}, fmt.Errorf("tree v2 chunk %d truncated hash", i)
		}
		chunkID := formatCanonicalSHA256(rem[:sha256.Size])
		rem = rem[sha256.Size:]
		var entryCount uint64
		entryCount, rem, err = readUvarint(rem)
		if err != nil {
			return Node{}, fmt.Errorf("tree v2 chunk %d entry_count: %w", i, err)
		}
		if entryCount == 0 {
			return Node{}, fmt.Errorf("tree v2 chunk %d has zero entry_count", i)
		}
		if sumEntries+entryCount < sumEntries {
			return Node{}, fmt.Errorf("tree v2 internal entry_count overflow")
		}
		sumEntries += entryCount
		chunks[i] = ChunkPtr{
			MinName:     minName,
			MaxName:     maxName,
			ChunkTreeID: chunkID,
			EntryCount:  entryCount,
		}
	}
	if len(rem) != 0 {
		return Node{}, fmt.Errorf("tree v2 internal has %d trailing bytes", len(rem))
	}
	if sumEntries != totalEntries {
		return Node{}, fmt.Errorf("tree v2 internal entry count mismatch: header=%d sum=%d", totalEntries, sumEntries)
	}
	return Node{
		Version:      treeVersionV2,
		nodeKind:     nodeKindInternal,
		height:       height,
		totalEntries: totalEntries,
		chunks:       chunks,
	}, nil
}

func appendLenString(dst []byte, s string) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(s)))
	return append(dst, s...)
}

func readUvarint(b []byte) (uint64, []byte, error) {
	v, n := binary.Uvarint(b)
	if n <= 0 {
		return 0, nil, fmt.Errorf("invalid uvarint")
	}
	return v, b[n:], nil
}

func readVarint(b []byte) (int64, []byte, error) {
	v, n := binary.Varint(b)
	if n <= 0 {
		return 0, nil, fmt.Errorf("invalid varint")
	}
	return v, b[n:], nil
}

func readLenString(b []byte) (string, []byte, error) {
	n, rem, err := readUvarint(b)
	if err != nil {
		return "", nil, err
	}
	if n > uint64(len(rem)) {
		return "", nil, fmt.Errorf("string length %d exceeds remaining %d bytes", n, len(rem))
	}
	return string(rem[:int(n)]), rem[int(n):], nil
}

func readDigestOrString(b []byte, raw32 bool) (string, []byte, error) {
	if raw32 {
		if len(b) < sha256.Size {
			return "", nil, fmt.Errorf("truncated 32-byte digest")
		}
		return formatCanonicalSHA256(b[:sha256.Size]), b[sha256.Size:], nil
	}
	return readLenString(b)
}

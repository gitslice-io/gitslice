package treestore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
)

const treeHashDomainPrefix = "gitslice.tree.v1\x00"

// encodeTreeNodeAndID encodes a sorted Node into its canonical JSON payload and
// computes its content-addressed TreeID in a single pass without reflection or
// intermediate []objectid.TreeEntry allocations. The output bytes and SHA-256
// digest are bit-for-bit identical to encoding/json.Marshal(node) and
// objectid.TreeID.
func encodeTreeNodeAndID(entries []Entry) (treeID string, payload []byte) {
	estSize := len(entries)*180 + 48
	payload = make([]byte, 0, estSize)
	payload = append(payload, `{"version":"gitslice.tree.v1","entries":`...)

	h := sha256.New()
	h.Write([]byte(treeHashDomainPrefix))
	idBuf := make([]byte, 0, min(estSize, 32<<10))
	flushID := func() {
		if len(idBuf) > 0 {
			h.Write(idBuf)
			idBuf = idBuf[:0]
		}
	}

	if entries == nil {
		payload = append(payload, "null}"...)
		h.Write([]byte(`{"entries":[]}`))
		var sum [sha256.Size]byte
		h.Sum(sum[:0])
		return "sha256:" + hex.EncodeToString(sum[:]), payload
	}

	payload = append(payload, '[')
	idBuf = append(idBuf, `{"entries":[`...)
	for i := range entries {
		e := &entries[i]
		if i > 0 {
			payload = append(payload, ',')
			idBuf = append(idBuf, ',')
		}
		// Stored Node Entry field order: name, kind, mode, tree_id, blob_id, content_hash, size.
		payload = appendNodeEntryJSON(payload, e)
		// objectid.TreeEntry field order: name, kind, mode, tree_id, blob_id, size, content_hash.
		idBuf = appendObjectIDEntryJSON(idBuf, e)
		if len(idBuf) >= 24<<10 {
			flushID()
		}
	}
	payload = append(payload, "]}"...)
	idBuf = append(idBuf, "]}"...)
	flushID()

	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return "sha256:" + hex.EncodeToString(sum[:]), payload
}

func appendNodeEntryJSON(dst []byte, e *Entry) []byte {
	dst = append(dst, `{"name":`...)
	dst = appendJSONString(dst, e.Name)
	dst = append(dst, `,"kind":`...)
	dst = appendJSONString(dst, e.Kind)
	if e.Mode != 0 {
		dst = append(dst, `,"mode":`...)
		dst = strconv.AppendUint(dst, uint64(e.Mode), 10)
	}
	if e.TreeID != "" {
		dst = append(dst, `,"tree_id":`...)
		dst = appendJSONString(dst, e.TreeID)
	}
	if e.BlobID != "" {
		dst = append(dst, `,"blob_id":`...)
		dst = appendJSONString(dst, e.BlobID)
	}
	if e.ContentHash != "" {
		dst = append(dst, `,"content_hash":`...)
		dst = appendJSONString(dst, e.ContentHash)
	}
	if e.Size != 0 {
		dst = append(dst, `,"size":`...)
		dst = strconv.AppendInt(dst, e.Size, 10)
	}
	return append(dst, '}')
}

func appendObjectIDEntryJSON(dst []byte, e *Entry) []byte {
	dst = append(dst, `{"name":`...)
	dst = appendJSONString(dst, e.Name)
	dst = append(dst, `,"kind":`...)
	dst = appendJSONString(dst, e.Kind)
	if e.Mode != 0 {
		dst = append(dst, `,"mode":`...)
		dst = strconv.AppendUint(dst, uint64(e.Mode), 10)
	}
	if e.TreeID != "" {
		dst = append(dst, `,"tree_id":`...)
		dst = appendJSONString(dst, e.TreeID)
	}
	if e.BlobID != "" {
		dst = append(dst, `,"blob_id":`...)
		dst = appendJSONString(dst, e.BlobID)
	}
	if e.Size != 0 {
		dst = append(dst, `,"size":`...)
		dst = strconv.AppendInt(dst, e.Size, 10)
	}
	if e.ContentHash != "" {
		dst = append(dst, `,"content_hash":`...)
		dst = appendJSONString(dst, e.ContentHash)
	}
	return append(dst, '}')
}

func appendJSONString(dst []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x80 || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			b, _ := json.Marshal(s)
			return append(dst, b...)
		}
	}
	dst = append(dst, '"')
	dst = append(dst, s...)
	return append(dst, '"')
}

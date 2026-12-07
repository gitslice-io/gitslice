package workspace

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

const (
	statCacheBinFile  = "stat_cache.bin"
	statCacheJSONFile = "stat_cache.json"
	statCacheMagic    = "GSSC\x01"

	scFlagExecMode   byte = 1 << 0
	scFlagHashInBase byte = 1 << 1
	scFlagRawSHA256  byte = 1 << 2
	scFlagCustomMode byte = 1 << 3
)

// StatCache caches file content hashes by (size, mtime, mode) in
// .gs/stat_cache.bin (or legacy .gs/stat_cache.json) so workspace scans only
// re-hash modified files.
type StatCache struct {
	Files map[string]StatCacheEntry `json:"files"`
	// writtenAt is the cache file's modification time, on the same clock as
	// the files'.
	writtenAt time.Time
}

// StatCacheEntry records one regular file's stat fingerprint and content hash.
type StatCacheEntry struct {
	Size        int64  `json:"size"`
	ModTimeNs   int64  `json:"mtime_ns"`
	Mode        uint32 `json:"mode"`
	ContentHash string `json:"content_hash"`
}

// StatCacheClockSlack: a scan records only files last modified this long
// before it started, so a file changed while it was being hashed is hashed
// again next time.
const StatCacheClockSlack = 10 * time.Millisecond

// StatCachePath returns the binary stat cache path inside root/.gs.
func StatCachePath(root string) string {
	return filepath.Join(root, ".gs", statCacheBinFile)
}

func statCacheJSONPath(root string) string {
	return filepath.Join(root, ".gs", statCacheJSONFile)
}

// ReadStatCache loads the workspace's stat cache from .gs/stat_cache.bin
// (falling back to legacy .gs/stat_cache.json). If any entries omit their hash
// because they matched the base snapshot, ReadStatCache resolves them from
// ReadBaseSnapshot(root).
func ReadStatCache(root string) StatCache {
	return ReadStatCacheWithBase(root, nil)
}

// ReadStatCacheWithBase loads the workspace's stat cache, resolving
// base-matched hashes against baseFiles (if provided) without re-reading
// .gs/base_snapshot.bin from disk.
func ReadStatCacheWithBase(root string, baseFiles map[string]BaseSnapshotFile) StatCache {
	empty := StatCache{Files: map[string]StatCacheEntry{}}

	binPath := StatCachePath(root)
	if info, err := os.Stat(binPath); err == nil {
		data, err := os.ReadFile(binPath)
		if err != nil {
			return empty
		}
		files, ok := decodeStatCache(data, root, baseFiles)
		if !ok {
			return empty
		}
		return StatCache{Files: files, writtenAt: info.ModTime()}
	}

	// Legacy JSON fallback for existing workspaces.
	p := statCacheJSONPath(root)
	info, err := os.Stat(p)
	if err != nil {
		return empty
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return empty
	}
	var cache StatCache
	if err := json.Unmarshal(data, &cache); err != nil || cache.Files == nil {
		return empty
	}
	cache.writtenAt = info.ModTime()
	return cache
}

// Hash returns a file's recorded content hash when it can be trusted.
func (c StatCache) Hash(rel string, size int64, modTime time.Time, mode uint32) (string, bool) {
	entry, ok := c.Files[rel]
	if !ok || entry.Size != size || entry.ModTimeNs != modTime.UnixNano() || entry.Mode != mode || entry.ContentHash == "" {
		return "", false
	}
	if !modTime.Before(c.writtenAt) {
		return "", false
	}
	return entry.ContentHash, true
}

// WriteStatCache replaces the cache atomically. Failing to write it only costs
// hashing later.
func WriteStatCache(root string, files map[string]StatCacheEntry) {
	WriteStatCacheWithBase(root, files, nil)
}

// WriteStatCacheWithBase replaces .gs/stat_cache.bin atomically, omitting
// per-file SHA-256 bytes for any entry whose content hash matches baseFiles
// (which is 100% of files right after gs init and nearly all files during
// normal work).
func WriteStatCacheWithBase(root string, files map[string]StatCacheEntry, baseFiles map[string]BaseSnapshotFile) {
	dir := filepath.Join(root, ".gs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	data := encodeStatCache(files, baseFiles)
	tmp, err := os.CreateTemp(dir, "stat_cache-*.tmp")
	if err != nil {
		return
	}
	_, writeErr := tmp.Write(data)
	closeErr := tmp.Close()
	if writeErr != nil || closeErr != nil || os.Rename(tmp.Name(), StatCachePath(root)) != nil {
		_ = os.Remove(tmp.Name())
		return
	}
	_ = os.Remove(statCacheJSONPath(root))
}

func encodeStatCache(files map[string]StatCacheEntry, baseFiles map[string]BaseSnapshotFile) []byte {
	rels := make([]string, 0, len(files))
	for rel := range files {
		rels = append(rels, rel)
	}
	sort.Strings(rels)

	var baseByRel map[string]string
	if len(baseFiles) > 0 {
		baseByRel = make(map[string]string, len(baseFiles))
		for _, bf := range baseFiles {
			if bf.RelPath != "" {
				baseByRel[bf.RelPath] = bf.ContentHash
			}
		}
	}

	raw := make([]byte, 0, 16+len(rels)*24)
	raw = binary.AppendUvarint(raw, uint64(len(rels)))

	var prevRel string
	var prevMtime int64
	var digestBuf [32]byte
	for _, rel := range rels {
		entry := files[rel]
		prefix := commonPrefixLen(prevRel, rel)
		suffix := rel[prefix:]
		prevRel = rel

		var flags byte
		switch entry.Mode {
		case 0o100644:
		case 0o100755:
			flags |= scFlagExecMode
		default:
			flags |= scFlagCustomMode
		}

		hashInBase := baseByRel != nil && entry.ContentHash != "" && baseByRel[rel] == entry.ContentHash
		hasRawHash := false
		if hashInBase {
			flags |= scFlagHashInBase
		} else if decodeSHA256Hex(entry.ContentHash, digestBuf[:]) {
			flags |= scFlagRawSHA256
			hasRawHash = true
		}

		raw = append(raw, flags)
		raw = binary.AppendUvarint(raw, uint64(prefix))
		raw = appendString(raw, suffix)
		raw = binary.AppendUvarint(raw, uint64(entry.Size))
		raw = binary.AppendVarint(raw, entry.ModTimeNs-prevMtime)
		prevMtime = entry.ModTimeNs
		if flags&scFlagCustomMode != 0 {
			raw = binary.AppendUvarint(raw, uint64(entry.Mode))
		}
		if !hashInBase {
			if hasRawHash {
				raw = append(raw, digestBuf[:]...)
			} else {
				raw = appendString(raw, entry.ContentHash)
			}
		}
	}

	enc, _ := metaZstd()
	out := make([]byte, len(statCacheMagic), len(statCacheMagic)+len(raw)/2+64)
	copy(out, statCacheMagic)
	out = enc.EncodeAll(raw, out)
	return out
}

func decodeStatCache(data []byte, root string, baseFiles map[string]BaseSnapshotFile) (map[string]StatCacheEntry, bool) {
	if len(data) < len(statCacheMagic) || string(data[:len(statCacheMagic)]) != statCacheMagic {
		return nil, false
	}
	_, dec := metaZstd()
	raw, err := dec.DecodeAll(data[len(statCacheMagic):], nil)
	if err != nil {
		return nil, false
	}
	pos := 0
	count, pos, err := readUvarint(raw, pos)
	if err != nil {
		return nil, false
	}

	files := make(map[string]StatCacheEntry, int(count))
	var baseByRel map[string]string
	loadBaseByRel := func() map[string]string {
		if baseByRel != nil {
			return baseByRel
		}
		src := baseFiles
		if src == nil {
			if snap, snapErr := ReadBaseSnapshot(root); snapErr == nil {
				src = snap.Files
			}
		}
		baseByRel = make(map[string]string, len(src))
		for _, bf := range src {
			if bf.RelPath != "" {
				baseByRel[bf.RelPath] = bf.ContentHash
			}
		}
		return baseByRel
	}

	var prevRel string
	var prevMtime int64
	var hexBuf [7 + 64]byte
	copy(hexBuf[:7], "sha256:")

	for i := uint64(0); i < count; i++ {
		if pos >= len(raw) {
			return nil, false
		}
		flags := raw[pos]
		pos++

		prefix, nextPos, err := readUvarint(raw, pos)
		if err != nil || int(prefix) > len(prevRel) {
			return nil, false
		}
		pos = nextPos
		suffix, nextPos, err := readString(raw, pos)
		if err != nil {
			return nil, false
		}
		pos = nextPos
		rel := prevRel[:prefix] + suffix
		prevRel = rel

		size, nextPos, err := readUvarint(raw, pos)
		if err != nil {
			return nil, false
		}
		pos = nextPos

		mtimeDelta, nextPos, err := readVarint(raw, pos)
		if err != nil {
			return nil, false
		}
		pos = nextPos
		mtime := prevMtime + mtimeDelta
		prevMtime = mtime

		mode := uint32(0o100644)
		switch {
		case flags&scFlagExecMode != 0:
			mode = 0o100755
		case flags&scFlagCustomMode != 0:
			var m uint64
			m, pos, err = readUvarint(raw, pos)
			if err != nil {
				return nil, false
			}
			mode = uint32(m)
		}

		var contentHash string
		switch {
		case flags&scFlagHashInBase != 0:
			contentHash = loadBaseByRel()[rel]
		case flags&scFlagRawSHA256 != 0:
			if pos+32 > len(raw) {
				return nil, false
			}
			hex.Encode(hexBuf[7:], raw[pos:pos+32])
			pos += 32
			contentHash = string(hexBuf[:])
		default:
			contentHash, pos, err = readString(raw, pos)
			if err != nil {
				return nil, false
			}
		}

		if contentHash == "" {
			continue
		}
		files[rel] = StatCacheEntry{
			Size:        int64(size),
			ModTimeNs:   mtime,
			Mode:        mode,
			ContentHash: contentHash,
		}
	}
	return files, true
}

// StatCacheEntryFor describes a regular file as a scan sees it; ok is false
// for anything else.
func StatCacheEntryFor(info fs.FileInfo, contentHash string) (StatCacheEntry, bool) {
	if !info.Mode().IsRegular() {
		return StatCacheEntry{}, false
	}
	mode := uint32(0o100644)
	if info.Mode()&0o111 != 0 {
		mode = 0o100755
	}
	return StatCacheEntry{Size: info.Size(), ModTimeNs: info.ModTime().UnixNano(), Mode: mode, ContentHash: contentHash}, true
}

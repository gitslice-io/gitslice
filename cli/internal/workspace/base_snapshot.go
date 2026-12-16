package workspace

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
)

const (
	baseSnapshotBinFile  = "base_snapshot.bin"
	baseSnapshotJSONFile = "base_snapshot.json"
	baseSnapshotMagic    = "GSBS\x01"

	bsFlagRawSHA256   byte = 1 << 0
	bsFlagCustomRel   byte = 1 << 1
	bsFlagDefaultMode byte = 1 << 2 // 0o100644
	bsFlagExecMode    byte = 1 << 3 // 0o100755
)

var (
	metaZstdOnce sync.Once
	metaZstdEnc  *zstd.Encoder
	metaZstdDec  *zstd.Decoder
)

func metaZstd() (*zstd.Encoder, *zstd.Decoder) {
	metaZstdOnce.Do(func() {
		var err error
		metaZstdEnc, err = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
		if err != nil {
			panic(err)
		}
		metaZstdDec, err = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
		if err != nil {
			panic(err)
		}
	})
	return metaZstdEnc, metaZstdDec
}

// BaseSnapshotBinPath returns the binary base snapshot path inside root/.gs.
func BaseSnapshotBinPath(root string) string {
	return filepath.Join(root, ".gs", baseSnapshotBinFile)
}

// BaseSnapshotJSONPath returns the legacy JSON base snapshot path inside root/.gs.
func BaseSnapshotJSONPath(root string) string {
	return filepath.Join(root, ".gs", baseSnapshotJSONFile)
}

// BaseSnapshotCacheKey computes a deterministic cache key for a full slice
// base snapshot at (sliceID, definitionHash, commitID, fileCount, layout, rootPrefix).
// Legacy nested workspaces (layout == "" && rootPrefix == "") preserve the
// original v1 key format; flat workspaces fold layout and normalized rootPrefix
// into the hash so nested and flat snapshots never collide.
func BaseSnapshotCacheKey(sliceID, definitionHash, commitID string, fileCount int, layout, rootPrefix string) string {
	if sliceID == "" || definitionHash == "" || commitID == "" {
		return ""
	}
	payload := fmt.Sprintf("gsbs-v1|%s|%s|%s|%d", sliceID, definitionHash, commitID, fileCount)
	if layout != "" || rootPrefix != "" {
		payload += fmt.Sprintf("|%s|%s", layout, NormalizeRootPrefix(rootPrefix))
	}
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

// ReadBaseSnapshot reads .gs/base_snapshot.bin if present, falling back to
// legacy .gs/base_snapshot.json. Returns an empty BaseSnapshot if neither exists.
func ReadBaseSnapshot(root string) (BaseSnapshot, error) {
	binPath := BaseSnapshotBinPath(root)
	if data, err := os.ReadFile(binPath); err == nil {
		return DecodeBaseSnapshot(data)
	} else if !errors.Is(err, os.ErrNotExist) {
		return BaseSnapshot{}, err
	}

	var snapshot BaseSnapshot
	err := ReadJSONFile(BaseSnapshotJSONPath(root), &snapshot)
	if errors.Is(err, os.ErrNotExist) {
		snapshot.Files = map[string]BaseSnapshotFile{}
		return snapshot, nil
	}
	if err != nil {
		return snapshot, err
	}
	if snapshot.Files == nil {
		snapshot.Files = map[string]BaseSnapshotFile{}
	}
	return snapshot, nil
}

// WriteBaseSnapshot writes .gs/base_snapshot.bin atomically and removes any
// stale legacy .gs/base_snapshot.json.
func WriteBaseSnapshot(root string, snap BaseSnapshot) error {
	return WriteBaseSnapshotCached(root, snap, "", "")
}

// WriteBaseSnapshotCached writes .gs/base_snapshot.bin. When cacheRoot and
// cacheKey are both non-empty, it stores the encoded snapshot under
// <cacheRoot>/snapshots/v1/<cacheKey>.bin and copy-on-write clones it into
// .gs/base_snapshot.bin, sharing a single copy across workspaces at the same
// slice and commit and skipping encoding entirely on cache hits.
func WriteBaseSnapshotCached(root string, snap BaseSnapshot, cacheRoot, cacheKey string) error {
	if snap.Files == nil {
		snap.Files = map[string]BaseSnapshotFile{}
	}
	gsDir := filepath.Join(root, ".gs")
	if err := os.MkdirAll(gsDir, 0o755); err != nil {
		return err
	}
	dstPath := BaseSnapshotBinPath(root)

	if cacheRoot != "" && cacheKey != "" {
		snapDir := filepath.Join(cacheRoot, "snapshots", "v1")
		cachedPath := filepath.Join(snapDir, cacheKey+".bin")
		if info, err := os.Lstat(cachedPath); err != nil || !info.Mode().IsRegular() {
			encoded, err := EncodeBaseSnapshot(snap)
			if err != nil {
				return err
			}
			if mkErr := os.MkdirAll(snapDir, 0o700); mkErr == nil {
				_ = WriteAtomicFile(cachedPath, encoded, 0o400)
			} else {
				if err := WriteAtomicFile(dstPath, encoded, 0o644); err != nil {
					return err
				}
				_ = os.Remove(BaseSnapshotJSONPath(root))
				return nil
			}
		}
		if err := cloneMetadataFile(cachedPath, dstPath, 0o644); err == nil {
			_ = os.Remove(BaseSnapshotJSONPath(root))
			return nil
		}
		// If the cached file vanished concurrently, fall through to direct write.
	}

	encoded, err := EncodeBaseSnapshot(snap)
	if err != nil {
		return err
	}
	if err := WriteAtomicFile(dstPath, encoded, 0o644); err != nil {
		return err
	}
	_ = os.Remove(BaseSnapshotJSONPath(root))
	return nil
}

// EncodeBaseSnapshot serializes snap into a compact zstd-compressed binary
// representation with sorted prefix-coded paths and raw 32-byte SHA-256 hashes.
func EncodeBaseSnapshot(snap BaseSnapshot) ([]byte, error) {
	paths := make([]string, 0, len(snap.Files))
	for p := range snap.Files {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	raw := make([]byte, 0, 32+len(paths)*56)
	raw = appendString(raw, snap.CommitID)
	raw = binary.AppendUvarint(raw, uint64(len(paths)))

	var prevPath string
	var digestBuf [32]byte
	for _, p := range paths {
		f := snap.Files[p]
		pathKey := p
		if f.Path != "" {
			pathKey = f.Path
		}
		prefix := commonPrefixLen(prevPath, pathKey)
		suffix := pathKey[prefix:]
		prevPath = pathKey

		var flags byte
		hasRawHash := decodeSHA256Hex(f.ContentHash, digestBuf[:])
		if hasRawHash {
			flags |= bsFlagRawSHA256
		}
		defaultRel := strings.TrimPrefix(pathKey, "/")
		if f.RelPath != "" && f.RelPath != defaultRel {
			flags |= bsFlagCustomRel
		}
		switch f.Mode {
		case 0o100644:
			flags |= bsFlagDefaultMode
		case 0o100755:
			flags |= bsFlagExecMode
		}

		raw = append(raw, flags)
		raw = binary.AppendUvarint(raw, uint64(prefix))
		raw = appendString(raw, suffix)
		if flags&bsFlagCustomRel != 0 {
			raw = appendString(raw, f.RelPath)
		}
		if hasRawHash {
			raw = append(raw, digestBuf[:]...)
		} else {
			raw = appendString(raw, f.ContentHash)
		}
		if flags&(bsFlagDefaultMode|bsFlagExecMode) == 0 {
			raw = binary.AppendUvarint(raw, uint64(f.Mode))
		}
		raw = binary.AppendUvarint(raw, uint64(f.Size))
	}

	enc, _ := metaZstd()
	out := make([]byte, len(baseSnapshotMagic), len(baseSnapshotMagic)+len(raw)/2+64)
	copy(out, baseSnapshotMagic)
	out = enc.EncodeAll(raw, out)
	return out, nil
}

// DecodeBaseSnapshot decodes a binary snapshot produced by EncodeBaseSnapshot.
func DecodeBaseSnapshot(data []byte) (BaseSnapshot, error) {
	if len(data) < len(baseSnapshotMagic) || string(data[:len(baseSnapshotMagic)]) != baseSnapshotMagic {
		return BaseSnapshot{}, fmt.Errorf("invalid base snapshot header")
	}
	_, dec := metaZstd()
	raw, err := dec.DecodeAll(data[len(baseSnapshotMagic):], nil)
	if err != nil {
		return BaseSnapshot{}, fmt.Errorf("decompress base snapshot: %w", err)
	}
	pos := 0
	commitID, pos, err := readString(raw, pos)
	if err != nil {
		return BaseSnapshot{}, err
	}
	count, pos, err := readUvarint(raw, pos)
	if err != nil {
		return BaseSnapshot{}, err
	}
	files := make(map[string]BaseSnapshotFile, int(count))
	var prevPath string
	var hexBuf [7 + 64]byte
	copy(hexBuf[:7], "sha256:")

	for i := uint64(0); i < count; i++ {
		if pos >= len(raw) {
			return BaseSnapshot{}, fmt.Errorf("truncated base snapshot entry %d", i)
		}
		flags := raw[pos]
		pos++

		prefix, nextPos, err := readUvarint(raw, pos)
		if err != nil {
			return BaseSnapshot{}, err
		}
		pos = nextPos
		if int(prefix) > len(prevPath) {
			return BaseSnapshot{}, fmt.Errorf("invalid prefix length %d in base snapshot", prefix)
		}
		suffix, nextPos, err := readString(raw, pos)
		if err != nil {
			return BaseSnapshot{}, err
		}
		pos = nextPos
		fullPath := prevPath[:prefix] + suffix
		prevPath = fullPath

		relPath := strings.TrimPrefix(fullPath, "/")
		if flags&bsFlagCustomRel != 0 {
			relPath, pos, err = readString(raw, pos)
			if err != nil {
				return BaseSnapshot{}, err
			}
		}

		var contentHash string
		if flags&bsFlagRawSHA256 != 0 {
			if pos+32 > len(raw) {
				return BaseSnapshot{}, fmt.Errorf("truncated sha256 in base snapshot")
			}
			hex.Encode(hexBuf[7:], raw[pos:pos+32])
			pos += 32
			contentHash = string(hexBuf[:])
		} else {
			contentHash, pos, err = readString(raw, pos)
			if err != nil {
				return BaseSnapshot{}, err
			}
		}

		var mode uint32
		switch {
		case flags&bsFlagDefaultMode != 0:
			mode = 0o100644
		case flags&bsFlagExecMode != 0:
			mode = 0o100755
		default:
			var m uint64
			m, pos, err = readUvarint(raw, pos)
			if err != nil {
				return BaseSnapshot{}, err
			}
			mode = uint32(m)
		}

		size, nextPos, err := readUvarint(raw, pos)
		if err != nil {
			return BaseSnapshot{}, err
		}
		pos = nextPos

		files[fullPath] = BaseSnapshotFile{
			Path:        fullPath,
			RelPath:     relPath,
			ContentHash: contentHash,
			Mode:        mode,
			Size:        int64(size),
		}
	}

	return BaseSnapshot{CommitID: commitID, Files: files}, nil
}

func commonPrefixLen(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

func decodeSHA256Hex(h string, dst []byte) bool {
	if len(h) != 71 || !strings.HasPrefix(h, "sha256:") {
		return false
	}
	n, err := hex.Decode(dst, []byte(h[7:]))
	return err == nil && n == 32
}

func appendString(buf []byte, s string) []byte {
	buf = binary.AppendUvarint(buf, uint64(len(s)))
	return append(buf, s...)
}

func readUvarint(buf []byte, pos int) (uint64, int, error) {
	v, n := binary.Uvarint(buf[pos:])
	if n <= 0 {
		return 0, pos, fmt.Errorf("invalid uvarint at offset %d", pos)
	}
	return v, pos + n, nil
}

func readVarint(buf []byte, pos int) (int64, int, error) {
	v, n := binary.Varint(buf[pos:])
	if n <= 0 {
		return 0, pos, fmt.Errorf("invalid varint at offset %d", pos)
	}
	return v, pos + n, nil
}

func readString(buf []byte, pos int) (string, int, error) {
	n, next, err := readUvarint(buf, pos)
	if err != nil {
		return "", pos, err
	}
	end := next + int(n)
	if end > len(buf) || end < next {
		return "", pos, fmt.Errorf("truncated string at offset %d", pos)
	}
	return string(buf[next:end]), end, nil
}

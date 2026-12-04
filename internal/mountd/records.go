package mountd

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	// BackendAuto selects FUSE on Linux, and macFUSE on macOS with automatic
	// fallback to the kext-less local NFSv3 loopback adapter when macFUSE is
	// unavailable.
	BackendAuto = "auto"
	// BackendFUSE forces the FUSE backend (go-fuse / macFUSE).
	BackendFUSE = "fuse"
	// BackendNFS forces the kext-less local NFSv3 loopback backend.
	BackendNFS = "nfs"
)

// NormalizeMountBackend validates and normalizes a mount backend selector.
// Empty input normalizes to BackendAuto.
func NormalizeMountBackend(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", BackendAuto:
		return BackendAuto, nil
	case BackendFUSE:
		return BackendFUSE, nil
	case BackendNFS:
		return BackendNFS, nil
	default:
		return "", NewError("invalid_args", fmt.Sprintf("unknown mount backend %q", raw), "Use --backend auto, fuse, or nfs.")
	}
}

// Record is a lazy workspace's mount.json.
type Record struct {
	ID             string     `json:"id"`
	Account        string     `json:"account"`
	Slice          string     `json:"slice"`
	MountPath      string     `json:"mount_path"`
	ServerAddr     string     `json:"server_addr"`
	BaseCommit     string     `json:"base_commit"`
	Files          int        `json:"files"`
	CreatedAt      string     `json:"created_at"`
	MountedAt      string     `json:"mounted_at,omitempty"`
	SliceID        string     `json:"slice_id,omitempty"`
	DefinitionHash string     `json:"definition_hash,omitempty"`
	IncludedPaths  []string   `json:"included_paths,omitempty"`
	ReadOnly       bool       `json:"read_only,omitempty"`
	Backend        string     `json:"backend,omitempty"`
	LazyTree       bool       `json:"lazy_tree,omitempty"`
	ConversationID string     `json:"conversation_id,omitempty"`
	Prefetch       []string   `json:"prefetch,omitempty"`
	Redirects      []Redirect `json:"redirects,omitempty"`
}

func (rec Record) Ref() *corev1.SliceRef {
	return &corev1.SliceRef{Account: rec.Account, Slice: rec.Slice}
}

// PrefetchEntries returns the base files matching patterns that cache lacks.
func PrefetchEntries(manifest *lazyfs.Manifest, patterns []string, cache *clientcache.ObjectCache) []lazyfs.BaseEntry {
	var out []lazyfs.BaseEntry
	seen := map[string]bool{}
	manifest.Files(func(entry lazyfs.BaseEntry) {
		if entry.Kind != lazyfs.KindFile || seen[entry.ContentHash] {
			return
		}
		rel := strings.TrimPrefix(entry.Path, "/")
		for _, pattern := range patterns {
			if ok, _ := doublestar.Match(pattern, rel); ok {
				seen[entry.ContentHash] = true
				if !cache.Exists(entry.ContentHash) {
					out = append(out, entry)
				}
				return
			}
		}
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

var ErrInvalidID = errors.New("invalid mount workspace id")

func IsValidID(id string) bool {
	if len(id) != 16 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func ValidateID(id string) error {
	if !IsValidID(id) {
		return fmt.Errorf("%w: %q", ErrInvalidID, id)
	}
	return nil
}

func StateDir(mountsRoot, id string) string {
	if !IsValidID(id) {
		return filepath.Join(mountsRoot, "_invalid_mount_id")
	}
	return filepath.Join(mountsRoot, id)
}

func GsDir(mountsRoot, id string) string {
	return filepath.Join(StateDir(mountsRoot, id), "gs")
}

func NewID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func ReadRecord(mountsRoot, id string) (Record, error) {
	var rec Record
	if err := ValidateID(id); err != nil {
		return rec, err
	}
	raw, err := os.ReadFile(filepath.Join(StateDir(mountsRoot, id), "mount.json"))
	if err != nil {
		return rec, err
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return rec, err
	}
	if rec.ID != id {
		return Record{}, fmt.Errorf("%w: record id %q does not match %q", ErrInvalidID, rec.ID, id)
	}
	return rec, nil
}

func WriteRecord(mountsRoot string, rec Record) error {
	if err := ValidateID(rec.ID); err != nil {
		return err
	}
	stateDir := StateDir(mountsRoot, rec.ID)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(stateDir, "mount.json")
	tmp, err := os.CreateTemp(stateDir, ".mount.json.tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func Records(mountsRoot string) ([]Record, error) {
	entries, err := os.ReadDir(mountsRoot)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Record
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		rec, err := ReadRecord(mountsRoot, entry.Name())
		if err != nil {
			continue
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].MountPath < out[j].MountPath })
	return out, nil
}

func FindRecord(mountsRoot, cwd, selector string) (Record, error) {
	records, err := Records(mountsRoot)
	if err != nil {
		return Record{}, err
	}
	selector = strings.TrimSpace(selector)
	abs := selector
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(cwd, abs)
	}
	abs = filepath.Clean(abs)
	var best Record
	for _, rec := range records {
		if rec.ID == selector {
			return rec, nil
		}
		if abs == rec.MountPath || strings.HasPrefix(abs, rec.MountPath+string(filepath.Separator)) {
			if len(rec.MountPath) > len(best.MountPath) {
				best = rec
			}
		}
	}
	if best.ID == "" {
		return Record{}, NewError("not_a_lazy_workspace", "no lazy workspace at "+abs, "Run gs mount list to see lazy workspaces, or gs mount <slice> <dir> to make one.")
	}
	return best, nil
}

func ManifestPath(mountsRoot, id, commitID string) string {
	key := strings.Map(func(c rune) rune {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.' {
			return c
		}
		return '_'
	}, commitID)
	return filepath.Join(StateDir(mountsRoot, id), "manifest-"+key)
}

func LoadManifest(mountsRoot string, rec Record) (*lazyfs.Manifest, error) {
	m, err := ReadManifest(ManifestPath(mountsRoot, rec.ID, rec.BaseCommit), rec.BaseCommit)
	if errors.Is(err, fs.ErrNotExist) {
		return ReadManifest(filepath.Join(StateDir(mountsRoot, rec.ID), "manifest"), rec.BaseCommit)
	}
	return m, err
}

func RemoveStaleManifests(mountsRoot, id string, keep ...string) {
	want := map[string]bool{}
	for _, commit := range keep {
		want[filepath.Base(ManifestPath(mountsRoot, id, commit))] = true
	}
	entries, err := os.ReadDir(StateDir(mountsRoot, id))
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if (name == "manifest" || strings.HasPrefix(name, "manifest-")) && !want[name] {
			_ = os.Remove(filepath.Join(StateDir(mountsRoot, id), name))
		}
	}
}

func ManifestFileCount(manifest *lazyfs.Manifest) int {
	files := 0
	manifest.Files(func(lazyfs.BaseEntry) { files++ })
	return files
}

const manifestIOBufSize = 256 * 1024

func WriteManifest(path string, entries []lazyfs.BaseEntry) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	w := bufio.NewWriterSize(tmp, manifestIOBufSize)
	enc := json.NewEncoder(w)
	for _, entry := range entries {
		if err := enc.Encode(entry); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := w.Flush(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func ReadManifestEntries(path string) ([]lazyfs.BaseEntry, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var entries []lazyfs.BaseEntry
	if info, err := file.Stat(); err == nil && info.Size() > 0 {
		entries = make([]lazyfs.BaseEntry, 0, int(info.Size()/160)+1)
	}
	r := bufio.NewReaderSize(file, manifestIOBufSize)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			var entry lazyfs.BaseEntry
			if uErr := json.Unmarshal(trimmed, &entry); uErr != nil {
				return nil, uErr
			}
			entries = append(entries, entry)
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return entries, nil
}

func ReadManifest(path, commitID string) (*lazyfs.Manifest, error) {
	entries, err := ReadManifestEntries(path)
	if err != nil {
		return nil, err
	}
	return lazyfs.NewManifest(commitID, entries)
}

func ManifestEntries(listing []*corev1.TreeEntry) []lazyfs.BaseEntry {
	out := make([]lazyfs.BaseEntry, 0, len(listing))
	for _, entry := range listing {
		base := lazyfs.BaseEntry{Path: entry.GetPath(), Mode: entry.GetMode(), Size: entry.GetSize(), ContentHash: entry.GetContentHash(), Target: entry.GetSymlinkTarget()}
		switch entry.GetKind() {
		case corev1.EntryKind_ENTRY_KIND_DIRECTORY:
			base.Kind = lazyfs.KindDir
		case corev1.EntryKind_ENTRY_KIND_SYMLINK:
			base.Kind = lazyfs.KindSymlink
		default:
			if entry.GetMode()&0o170000 == 0o120000 {
				base.Kind = lazyfs.KindSymlink
			} else {
				base.Kind = lazyfs.KindFile
			}
		}
		out = append(out, base)
	}
	return out
}

func LazyWorkspaceID(root string) string {
	var marker struct {
		ID string `json:"id"`
	}
	raw, err := os.ReadFile(filepath.Join(root, ".gs", "lazy.json"))
	if err != nil {
		return ""
	}
	if json.Unmarshal(raw, &marker) != nil || !IsValidID(marker.ID) {
		return ""
	}
	return marker.ID
}

const (
	fnvOffset64 uint64 = 14695981039346656037
	fnvPrime64  uint64 = 1099511628211
)

func fnv64aString(h uint64, s string) uint64 {
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= fnvPrime64
	}
	return h
}

func fnv64aBytes(h uint64, b []byte) uint64 {
	for _, c := range b {
		h ^= uint64(c)
		h *= fnvPrime64
	}
	return h
}

func fnv64String(h uint64, s string) uint64 {
	for i := 0; i < len(s); i++ {
		h *= fnvPrime64
		h ^= uint64(s[i])
	}
	return h
}

func fnv64Bytes(h uint64, b []byte) uint64 {
	for _, c := range b {
		h *= fnvPrime64
		h ^= uint64(c)
	}
	return h
}

func MultisetFileHash(p, contentHash string, mode uint32) (uint64, uint64) {
	var modeBuf [16]byte
	modeBytes := strconv.AppendUint(modeBuf[:0], uint64(mode), 8)

	h1 := fnvOffset64
	h1 = fnv64aString(h1, p)
	h1 *= fnvPrime64 // hash 0 byte (h1 ^= 0; h1 *= prime)
	h1 = fnv64aString(h1, contentHash)
	h1 *= fnvPrime64 // hash 0 byte
	h1 = fnv64aBytes(h1, modeBytes)

	h2 := fnvOffset64
	h2 = fnv64String(h2, "gs-manifest-v1:")
	h2 = fnv64Bytes(h2, modeBytes)
	h2 *= fnvPrime64 // hash 0 byte (h2 *= prime; h2 ^= 0)
	h2 = fnv64String(h2, p)
	h2 *= fnvPrime64 // hash 0 byte
	h2 = fnv64String(h2, contentHash)

	return h1, h2
}

// ManifestSummary returns the file count and digest of manifest in a single pass.
func ManifestSummary(manifest *lazyfs.Manifest) (files int, digest string) {
	if manifest == nil {
		return 0, ""
	}
	var sum1, sum2, xor1 uint64
	manifest.Files(func(entry lazyfs.BaseEntry) {
		files++
		s1, s2 := MultisetFileHash(entry.Path, entry.ContentHash, entry.Mode)
		sum1 += s1
		sum2 += s2
		xor1 ^= s1
	})
	return files, fmt.Sprintf("%d:%016x:%016x:%016x", files, sum1, sum2, xor1)
}

func ManifestDigest(manifest *lazyfs.Manifest) string {
	_, digest := ManifestSummary(manifest)
	return digest
}

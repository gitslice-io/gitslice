package cachecfg

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
)

const (
	// SnapshotManifestFormat identifies the canonical JSON manifest stored as a
	// content-addressed blob and referenced by CacheSnapshot.root_tree_id.
	SnapshotManifestFormat = "gitslice.cache.manifest/v1"

	// MaxSnapshotManifestBytes bounds the size of a warm build-cache manifest
	// blob read during hydration or server garbage collection (64 MiB).
	MaxSnapshotManifestBytes = 64 << 20

	// SnapshotEntryFile represents a regular file inside a cache mount.
	SnapshotEntryFile = "file"
	// SnapshotEntrySymlink represents a relative symbolic link confined inside a cache mount.
	SnapshotEntrySymlink = "symlink"
	// SnapshotEntryDir represents an explicit directory (for example an empty directory) inside a cache mount.
	SnapshotEntryDir = "dir"
)

// SnapshotManifest describes the contents of a single warm build-cache mount
// snapshot stored as a content-addressed blob.
type SnapshotManifest struct {
	Format  string                  `json:"format"`
	Entries []SnapshotManifestEntry `json:"entries"`
}

// SnapshotManifestChunk describes one content-addressed FastCDC chunk that
// makes up a regular file >= 256 KiB in a warm build-cache snapshot.
type SnapshotManifestChunk struct {
	ContentHash string `json:"content_hash"`
	Size        int64  `json:"size"`
}

// SnapshotManifestEntry describes one file, symlink, or directory relative to
// a warm build-cache mount_path.
type SnapshotManifestEntry struct {
	Path          string                  `json:"path"`
	Kind          string                  `json:"kind"`
	ContentHash   string                  `json:"content_hash,omitempty"`
	Chunks        []SnapshotManifestChunk `json:"chunks,omitempty"`
	LinkTarget    string                  `json:"link_target,omitempty"`
	Mode          uint32                  `json:"mode,omitempty"`
	Size          int64                   `json:"size,omitempty"`
	MtimeUnixNano int64                   `json:"mtime_unix_ns,omitempty"`
}

// EncodeSnapshotManifest validates, deterministically sorts, and marshals m
// into canonical JSON bytes.
func EncodeSnapshotManifest(m SnapshotManifest) ([]byte, error) {
	entries := make([]SnapshotManifestEntry, len(m.Entries))
	copy(entries, m.Entries)
	for i := range entries {
		norm, err := validateSnapshotManifestEntry(entries[i])
		if err != nil {
			return nil, fmt.Errorf("entry %d: %w", i, err)
		}
		entries[i] = norm
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Path < entries[j].Path
	})
	for i := 1; i < len(entries); i++ {
		if entries[i].Path == entries[i-1].Path {
			return nil, fmt.Errorf("duplicate manifest entry path %q", entries[i].Path)
		}
	}
	out := SnapshotManifest{
		Format:  SnapshotManifestFormat,
		Entries: entries,
	}
	data, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("marshal cache snapshot manifest: %w", err)
	}
	if len(data) > MaxSnapshotManifestBytes {
		return nil, fmt.Errorf("cache snapshot manifest exceeds maximum size of %d bytes", MaxSnapshotManifestBytes)
	}
	return data, nil
}

// DecodeSnapshotManifest parses and strictly validates a JSON cache snapshot manifest.
func DecodeSnapshotManifest(data []byte) (SnapshotManifest, error) {
	if len(data) == 0 {
		return SnapshotManifest{}, fmt.Errorf("empty cache snapshot manifest")
	}
	if len(data) > MaxSnapshotManifestBytes {
		return SnapshotManifest{}, fmt.Errorf("cache snapshot manifest exceeds maximum size of %d bytes", MaxSnapshotManifestBytes)
	}
	var m SnapshotManifest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return SnapshotManifest{}, fmt.Errorf("decode cache snapshot manifest: %w", err)
	}
	if m.Format != SnapshotManifestFormat {
		return SnapshotManifest{}, fmt.Errorf("unsupported cache snapshot manifest format %q (expected %q)", m.Format, SnapshotManifestFormat)
	}
	seen := make(map[string]struct{}, len(m.Entries))
	for i := range m.Entries {
		norm, err := validateSnapshotManifestEntry(m.Entries[i])
		if err != nil {
			return SnapshotManifest{}, fmt.Errorf("entry %d: %w", i, err)
		}
		if _, dup := seen[norm.Path]; dup {
			return SnapshotManifest{}, fmt.Errorf("duplicate manifest entry path %q", norm.Path)
		}
		seen[norm.Path] = struct{}{}
		m.Entries[i] = norm
	}
	return m, nil
}

// LooksLikeSnapshotManifest reports whether data begins like a JSON cache
// snapshot manifest declaring SnapshotManifestFormat.
func LooksLikeSnapshotManifest(data []byte) bool {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return false
	}
	return bytes.Contains(trimmed, []byte(SnapshotManifestFormat))
}

func validateSnapshotManifestEntry(e SnapshotManifestEntry) (SnapshotManifestEntry, error) {
	cleanPath, err := ValidateManifestEntryPath(e.Path)
	if err != nil {
		return SnapshotManifestEntry{}, err
	}
	e.Path = cleanPath
	e.Kind = strings.ToLower(strings.TrimSpace(e.Kind))
	switch e.Kind {
	case SnapshotEntryFile:
		if err := ValidateManifestContentHash(e.ContentHash); err != nil {
			return SnapshotManifestEntry{}, fmt.Errorf("path %q: %w", cleanPath, err)
		}
		if e.LinkTarget != "" {
			return SnapshotManifestEntry{}, fmt.Errorf("path %q: file entry must not set link_target", cleanPath)
		}
		if e.Size < 0 {
			return SnapshotManifestEntry{}, fmt.Errorf("path %q: size must be non-negative", cleanPath)
		}
		if e.MtimeUnixNano < 0 {
			return SnapshotManifestEntry{}, fmt.Errorf("path %q: mtime_unix_ns must be non-negative", cleanPath)
		}
		if len(e.Chunks) > 0 {
			var chunkTotal int64
			normChunks := make([]SnapshotManifestChunk, len(e.Chunks))
			for i, ch := range e.Chunks {
				if err := ValidateManifestContentHash(ch.ContentHash); err != nil {
					return SnapshotManifestEntry{}, fmt.Errorf("path %q: chunk %d: %w", cleanPath, i, err)
				}
				if ch.Size <= 0 {
					return SnapshotManifestEntry{}, fmt.Errorf("path %q: chunk %d: size must be positive", cleanPath, i)
				}
				chunkTotal += ch.Size
				normChunks[i] = SnapshotManifestChunk{
					ContentHash: strings.TrimSpace(ch.ContentHash),
					Size:        ch.Size,
				}
			}
			if chunkTotal != e.Size {
				return SnapshotManifestEntry{}, fmt.Errorf("path %q: chunk sizes total %d != file size %d", cleanPath, chunkTotal, e.Size)
			}
			e.Chunks = normChunks
		}
		if e.Mode == 0 {
			e.Mode = 0o644
		} else {
			e.Mode = e.Mode & 0o777
		}
	case SnapshotEntrySymlink:
		if err := ValidateManifestSymlinkTarget(cleanPath, e.LinkTarget); err != nil {
			return SnapshotManifestEntry{}, fmt.Errorf("path %q: %w", cleanPath, err)
		}
		if e.ContentHash != "" || len(e.Chunks) > 0 {
			return SnapshotManifestEntry{}, fmt.Errorf("path %q: symlink entry must not set content_hash or chunks", cleanPath)
		}
		e.Mode = 0
		e.Size = 0
		e.MtimeUnixNano = 0
	case SnapshotEntryDir:
		if e.ContentHash != "" || len(e.Chunks) > 0 || e.LinkTarget != "" {
			return SnapshotManifestEntry{}, fmt.Errorf("path %q: directory entry must not set content_hash, chunks, or link_target", cleanPath)
		}
		if e.Mode == 0 {
			e.Mode = 0o755
		} else {
			e.Mode = e.Mode & 0o777
		}
		e.Size = 0
		e.MtimeUnixNano = 0
	default:
		return SnapshotManifestEntry{}, fmt.Errorf("path %q: unsupported entry kind %q", cleanPath, e.Kind)
	}
	return e, nil
}

// ValidateManifestEntryPath validates a mount-relative path inside a cache snapshot manifest.
func ValidateManifestEntryPath(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("manifest path is required")
	}
	if raw != strings.TrimSpace(raw) {
		return "", fmt.Errorf("manifest path %q must not have leading or trailing whitespace", raw)
	}
	if containsControlOrNUL(raw) {
		return "", fmt.Errorf("manifest path %q contains invalid control characters", raw)
	}
	if strings.ContainsRune(raw, '\\') {
		return "", fmt.Errorf("manifest path %q must use forward slashes", raw)
	}
	if strings.HasPrefix(raw, "/") || windowsDriveRE.MatchString(raw) {
		return "", fmt.Errorf("manifest path %q must be relative", raw)
	}
	segments := strings.Split(raw, "/")
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("manifest path %q contains invalid segment", raw)
		}
		if seg == ".gs" || seg == ".git" {
			return "", fmt.Errorf("manifest path %q must not target reserved directory %q", raw, seg)
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("manifest path %q escapes mount root", raw)
	}
	return cleaned, nil
}

// ValidateManifestContentHash validates a canonical sha256 content hash.
func ValidateManifestContentHash(raw string) error {
	h := strings.TrimSpace(raw)
	if !strings.HasPrefix(h, "sha256:") {
		return fmt.Errorf("invalid content_hash %q (expected sha256:<64-hex>)", raw)
	}
	hexPart := strings.TrimPrefix(h, "sha256:")
	if len(hexPart) != 64 {
		return fmt.Errorf("invalid content_hash %q (expected 64 hex chars)", raw)
	}
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return fmt.Errorf("invalid content_hash %q (must be lowercase hex)", raw)
		}
	}
	return nil
}

// ValidateManifestSymlinkTarget verifies that a symlink at entryPath pointing to
// target stays strictly within the cache mount root and never targets .gs/.git.
func ValidateManifestSymlinkTarget(entryPath, target string) error {
	if target == "" {
		return fmt.Errorf("symlink link_target is required")
	}
	if containsControlOrNUL(target) {
		return fmt.Errorf("symlink link_target %q contains invalid control characters", target)
	}
	if strings.ContainsRune(target, '\\') {
		return fmt.Errorf("symlink link_target %q must use forward slashes", target)
	}
	if strings.HasPrefix(target, "/") || windowsDriveRE.MatchString(target) {
		return fmt.Errorf("symlink link_target %q must be relative", target)
	}
	dir := path.Dir(entryPath)
	if dir == "." {
		dir = ""
	}
	// Walk segment by segment to ensure intermediate traversal never escapes above mount root.
	var stack []string
	if dir != "" {
		stack = strings.Split(dir, "/")
	}
	for _, seg := range strings.Split(target, "/") {
		switch seg {
		case "", ".":
			continue
		case "..":
			if len(stack) == 0 {
				return fmt.Errorf("symlink link_target %q escapes mount root", target)
			}
			stack = stack[:len(stack)-1]
		default:
			if seg == ".gs" || seg == ".git" {
				return fmt.Errorf("symlink link_target %q targets reserved directory %q", target, seg)
			}
			stack = append(stack, seg)
		}
	}
	if len(stack) == 0 {
		return fmt.Errorf("symlink link_target %q resolves to mount root", target)
	}
	return nil
}

// Package workspace defines the dependency-inverted Workspace Provider
// interface, fast stat-cached snapshotting, and VFS observed-dependency
// digestion. It has zero dependencies on Gitslice's CLI, VFS, or client cache.
package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// BaseFile describes one tracked file in the workspace's base revision.
type BaseFile struct {
	RelPath     string
	ContentHash string
	Mode        uint32
}

// StatEntry caches a previously hashed file's stat signature to avoid re-reading
// unchanged files on warm runs.
type StatEntry struct {
	Size        int64
	ModTimeNs   int64
	Mode        uint32
	ContentHash string
}

// Metadata holds optional fast-path base revision, native slice identity, and
// stat-cache indices supplied by a workspace adapter (such as Gitslice .gs).
type Metadata struct {
	// BaseFiles maps workspace-relative slash paths to base-revision metadata.
	BaseFiles map[string]BaseFile
	// StatCache maps workspace-relative slash paths to stat-cache entries.
	StatCache map[string]StatEntry
	// ChangedHint, when non-nil, lists paths the VCS already knows are modified
	// or untracked relative to the base revision.
	ChangedHint map[string]bool
	// DiffVerified is true only when a VCS/workspace provider affirmatively
	// verified workspace diffs against the base revision (never true for
	// LocalFSProvider or failed status invocations).
	DiffVerified bool
	// BaseCommit optionally records the base revision identifier.
	BaseCommit string
	// NativeSlice is true when the workspace is backed by a content-addressed
	// native slice metadata store (e.g. Gitslice .gs/slice.json + base_snapshot.bin).
	NativeSlice bool
	// SliceID identifies the bound slice when NativeSlice is true.
	SliceID string
	// SliceDefinitionHash identifies the slice path specification when NativeSlice is true.
	SliceDefinitionHash string
	// BaseTreeDigest is a deterministic SHA-256 Merkle digest over BaseFiles.
	BaseTreeDigest string
}

// ComputeBaseTreeDigest computes a deterministic SHA-256 digest over baseFiles
// (sorted by workspace-relative path, covering normalized content hash and mode).
func ComputeBaseTreeDigest(baseFiles map[string]BaseFile) string {
	if len(baseFiles) == 0 {
		return ""
	}
	paths := make([]string, 0, len(baseFiles))
	for p := range baseFiles {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	h := sha256.New()
	_, _ = h.Write([]byte("slice-base-tree-v1\x00"))
	var modeBuf [4]byte
	for _, p := range paths {
		bf := baseFiles[p]
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(ensureSHA256Prefix(bf.ContentHash)))
		_, _ = h.Write([]byte{0})
		modeBuf[0] = byte(bf.Mode >> 24)
		modeBuf[1] = byte(bf.Mode >> 16)
		modeBuf[2] = byte(bf.Mode >> 8)
		modeBuf[3] = byte(bf.Mode)
		_, _ = h.Write(modeBuf[:])
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// Provider supplies workspace base-revision metadata and base-file bytes
// without coupling the build engine to any specific VCS or object cache.
type Provider interface {
	// LoadMetadata loads base-revision file info and optional stat-cache entries.
	LoadMetadata(workspaceRoot string) (Metadata, error)
	// ReadBaseBlob retrieves the base-revision bytes of relPath (optionally
	// addressed by contentHash) for early-cutoff, symgraph, and spec-audit diffs.
	ReadBaseBlob(workspaceRoot, relPath, contentHash string) ([]byte, bool)
}

// LocalFSProvider is the zero-dependency fallback Provider for plain directories
// without Gitslice or Git metadata.
type LocalFSProvider struct{}

func (LocalFSProvider) LoadMetadata(string) (Metadata, error) {
	return Metadata{}, nil
}

func (LocalFSProvider) ReadBaseBlob(string, string, string) ([]byte, bool) {
	return nil, false
}

// ChainProvider composes an ordered list of Providers, using the first one
// that detects base metadata or resolves a base blob.
type ChainProvider struct {
	Providers []Provider
}

func (c ChainProvider) LoadMetadata(workspaceRoot string) (Metadata, error) {
	for _, p := range c.Providers {
		if p == nil {
			continue
		}
		m, err := p.LoadMetadata(workspaceRoot)
		if err == nil && (m.DiffVerified || len(m.BaseFiles) > 0 || len(m.StatCache) > 0 || m.ChangedHint != nil) {
			return m, nil
		}
	}
	return Metadata{}, nil
}

func (c ChainProvider) ReadBaseBlob(workspaceRoot, relPath, contentHash string) ([]byte, bool) {
	for _, p := range c.Providers {
		if p == nil {
			continue
		}
		if b, ok := p.ReadBaseBlob(workspaceRoot, relPath, contentHash); ok {
			return b, true
		}
	}
	return nil, false
}

// HasDir reports whether dirName exists inside workspaceRoot.
func HasDir(workspaceRoot, dirName string) bool {
	info, err := os.Stat(filepath.Join(workspaceRoot, dirName))
	return err == nil && info.IsDir()
}

func normRel(p string) string {
	return filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(p), "./"))
}

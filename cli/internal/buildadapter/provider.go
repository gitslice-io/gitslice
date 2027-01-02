// Package buildadapter bridges Gitslice's local workspace metadata
// (.gs/base_snapshot.bin, .gs/stat_cache.bin) and shared local ObjectCache to
// the standalone build/workspace.Provider interface, keeping gitslice.io/gitslice/build
// completely free of Gitslice dependencies.
package buildadapter

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	buildws "gitslice.io/gitslice/build/workspace"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
)

// GitsliceProvider implements build/workspace.Provider for .gs workspaces.
type GitsliceProvider struct {
	ObjectCache *clientcache.ObjectCache
}

var _ buildws.Provider = (*GitsliceProvider)(nil)

// NewProvider returns a ChainProvider targeting native Gitslice workspaces
// (.gs/slice.json, .gs/base_snapshot.bin, .gs/stat_cache.bin, ObjectCache),
// falling back only to plain local filesystem hashing for uninitialized dirs.
func NewProvider(objCache *clientcache.ObjectCache) buildws.Provider {
	return buildws.ChainProvider{
		Providers: []buildws.Provider{
			&GitsliceProvider{ObjectCache: objCache},
			buildws.LocalFSProvider{},
		},
	}
}

func (p *GitsliceProvider) LoadMetadata(workspaceRoot string) (buildws.Metadata, error) {
	var sliceCfg workspace.Config
	hasSliceCfg := workspace.ReadJSONFile(filepath.Join(workspaceRoot, ".gs", "slice.json"), &sliceCfg) == nil &&
		(sliceCfg.SliceID != "" || sliceCfg.Slice != "" || sliceCfg.Account != "")

	baseSnap, _ := workspace.ReadBaseSnapshot(workspaceRoot)
	var statCache workspace.StatCache
	if len(baseSnap.Files) > 0 {
		statCache = workspace.ReadStatCacheWithBase(workspaceRoot, baseSnap.Files)
	} else {
		statCache = workspace.ReadStatCache(workspaceRoot)
	}
	if !hasSliceCfg && len(baseSnap.Files) == 0 && len(statCache.Files) == 0 {
		return buildws.Metadata{}, nil
	}

	baseCommit := baseSnap.CommitID
	if baseCommit == "" {
		baseCommit = sliceCfg.BaseCommitID
	}
	meta := buildws.Metadata{
		BaseFiles:           make(map[string]buildws.BaseFile, len(baseSnap.Files)),
		StatCache:           make(map[string]buildws.StatEntry, len(statCache.Files)),
		DiffVerified:        len(baseSnap.Files) > 0,
		BaseCommit:          baseCommit,
		NativeSlice:         hasSliceCfg || len(baseSnap.Files) > 0,
		SliceID:             sliceCfg.SliceID,
		SliceDefinitionHash: sliceCfg.DefinitionHash,
	}
	for globalPath, bf := range baseSnap.Files {
		rel := bf.RelPath
		if rel == "" {
			rel = strings.TrimPrefix(globalPath, "/")
		}
		rel = filepath.ToSlash(strings.TrimPrefix(rel, "./"))
		meta.BaseFiles[rel] = buildws.BaseFile{
			RelPath:     rel,
			ContentHash: bf.ContentHash,
			Mode:        bf.Mode,
		}
	}
	if len(meta.BaseFiles) > 0 {
		meta.BaseTreeDigest = buildws.ComputeBaseTreeDigest(meta.BaseFiles)
	}
	for rel, sc := range statCache.Files {
		// Enforce StatCache.Hash's modTime.Before(writtenAt) racy-stat guard so
		// same-second edits with identical size never reuse a stale cached hash.
		if _, trusted := statCache.Hash(rel, sc.Size, time.Unix(0, sc.ModTimeNs), sc.Mode); !trusted {
			continue
		}
		norm := filepath.ToSlash(strings.TrimPrefix(rel, "./"))
		meta.StatCache[norm] = buildws.StatEntry{
			Size:        sc.Size,
			ModTimeNs:   sc.ModTimeNs,
			Mode:        sc.Mode,
			ContentHash: sc.ContentHash,
		}
	}
	return meta, nil
}

func (p *GitsliceProvider) ReadBaseBlob(_ string, _ string, contentHash string) ([]byte, bool) {
	if p == nil || p.ObjectCache == nil || strings.TrimSpace(contentHash) == "" {
		return nil, false
	}
	objPath, err := p.ObjectCache.Path(contentHash)
	if err != nil {
		return nil, false
	}
	f, err := os.Open(objPath)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, false
	}
	return data, true
}

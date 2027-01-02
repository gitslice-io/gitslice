package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"gitslice.io/gitslice/build/cache"
	"gitslice.io/gitslice/build/graph"
)

// Snapshot holds fast-hashed file digests, changed/deleted paths relative to
// the base revision, optional whole-workspace snapshot digest, and base-vs-curr
// bytes for changed files.
type Snapshot struct {
	FileDigests             map[string]graph.FileDigest
	ChangedPaths            []string
	DeletedPaths            []string
	ChangedBaseBytes        map[string][]byte
	ChangedCurrBytes        map[string][]byte
	WorkspaceSnapshotDigest string
	DiffVerified            bool
	BaseCommit              string
	NativeSlice             bool
	SliceID                 string
	BaseTreeDigest          string
	StatCacheHits           int
	HashedFiles             int
}

func hashLocalEntry(abs string, rel string, statCache map[string]StatEntry) (digest graph.FileDigest, currData []byte, isSymlink bool, statHit bool, deleted bool) {
	info, err := os.Lstat(abs)
	if err != nil {
		return graph.FileDigest{Path: rel, SHA256: "missing"}, nil, false, false, os.IsNotExist(err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, lerr := os.Readlink(abs)
		if lerr != nil {
			return graph.FileDigest{Path: rel, SHA256: "unreadable", Mode: uint32(os.ModeSymlink | info.Mode().Perm())}, nil, true, false, false
		}
		sum := sha256.Sum256([]byte(target))
		hash := "symlink:" + hex.EncodeToString(sum[:])
		currData = []byte(target)
		if targetInfo, serr := os.Stat(abs); serr == nil && targetInfo.Mode().IsRegular() {
			if raw, rerr := os.ReadFile(abs); rerr == nil {
				csum := sha256.Sum256(raw)
				hash += ":" + hex.EncodeToString(csum[:])
				currData = raw
			}
		}
		return graph.FileDigest{Path: rel, SHA256: hash, Mode: uint32(os.ModeSymlink | info.Mode().Perm())}, currData, true, false, false
	}
	mode := uint32(info.Mode().Perm())
	if info.Mode().IsRegular() {
		if sc, ok := statCache[rel]; ok &&
			sc.Size == info.Size() &&
			sc.ModTimeNs == info.ModTime().UnixNano() &&
			(sc.Mode&0o777) == mode &&
			sc.ContentHash != "" {
			return graph.FileDigest{Path: rel, SHA256: ensureSHA256Prefix(sc.ContentHash), Mode: mode}, nil, false, true, false
		}
	}
	raw, rerr := os.ReadFile(abs)
	if rerr != nil {
		return graph.FileDigest{Path: rel, SHA256: "unreadable", Mode: mode}, nil, false, false, false
	}
	sum := sha256.Sum256(raw)
	hash := "sha256:" + hex.EncodeToString(sum[:])
	return graph.FileDigest{Path: rel, SHA256: hash, Mode: mode}, raw, false, false, false
}

func baseFileDiffers(bf BaseFile, digest graph.FileDigest, isSymlink bool) bool {
	baseIsSymlink := (bf.Mode&uint32(os.ModeSymlink)) != 0 || (bf.Mode&0o170000) == 0o120000
	if bf.Mode != 0 {
		if baseIsSymlink != isSymlink {
			return true
		}
		if !isSymlink && (bf.Mode&0o777) != (digest.Mode&0o777) {
			return true
		}
	}
	if isSymlink {
		gotHex := strings.TrimPrefix(digest.SHA256, "symlink:")
		if idx := strings.IndexByte(gotHex, ':'); idx >= 0 {
			gotHex = gotHex[:idx]
		}
		wantHex := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(bf.ContentHash), "symlink:"), "sha256:")
		if idx := strings.IndexByte(wantHex, ':'); idx >= 0 {
			wantHex = wantHex[:idx]
		}
		return gotHex != wantHex
	}
	return ensureSHA256Prefix(bf.ContentHash) != digest.SHA256
}

// CaptureSnapshot hashes all files referenced by g using provider's optional
// stat cache and base metadata, detects modified and deleted paths (including
// removed files or build-excluded files absent from current target inputs), and
// optionally computes a deterministic whole-workspace content digest when any
// target requests whole-workspace snapshot binding.
func CaptureSnapshot(
	workspaceRoot string,
	g *graph.Graph,
	store cache.Store,
	provider Provider,
) (*Snapshot, error) {
	snap := &Snapshot{
		FileDigests:      make(map[string]graph.FileDigest),
		ChangedBaseBytes: make(map[string][]byte),
		ChangedCurrBytes: make(map[string][]byte),
	}

	neededSet := make(map[string]struct{})
	needWholeWorkspace := false
	for _, t := range g.Targets {
		if t.InputCompleteness == graph.InputsWholeWorkspace || t.InputCompleteness == graph.InputsToolchainAndTraced {
			needWholeWorkspace = true
		}
		for _, p := range t.Inputs {
			neededSet[p] = struct{}{}
		}
		for _, p := range t.NonTestInputs {
			neededSet[p] = struct{}{}
		}
	}
	needed := make([]string, 0, len(neededSet))
	for p := range neededSet {
		needed = append(needed, p)
	}
	sort.Strings(needed)

	if provider == nil {
		provider = LocalFSProvider{}
	}
	meta, metaErr := provider.LoadMetadata(workspaceRoot)
	if metaErr == nil {
		snap.DiffVerified = meta.DiffVerified || len(meta.BaseFiles) > 0
		snap.BaseCommit = meta.BaseCommit
		snap.NativeSlice = meta.NativeSlice
		snap.SliceID = meta.SliceID
		snap.BaseTreeDigest = meta.BaseTreeDigest
		if snap.BaseTreeDigest == "" && len(meta.BaseFiles) > 0 {
			snap.BaseTreeDigest = ComputeBaseTreeDigest(meta.BaseFiles)
		}
	}

	type fileResult struct {
		rel      string
		digest   graph.FileDigest
		changed  bool
		deleted  bool
		statHit  bool
		currData []byte
	}
	results := make([]fileResult, len(needed))
	workers := runtime.GOMAXPROCS(0)
	if workers < 2 {
		workers = 2
	}
	jobs := make(chan int, len(needed))
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				rel := needed[idx]
				abs := filepath.Join(workspaceRoot, filepath.FromSlash(rel))
				digest, data, isSymlink, statHit, deleted := hashLocalEntry(abs, rel, meta.StatCache)
				if digest.SHA256 == "missing" {
					results[idx] = fileResult{
						rel:     rel,
						digest:  digest,
						changed: true,
						deleted: deleted,
					}
					continue
				}
				changed := false
				if len(meta.BaseFiles) > 0 {
					if bf, ok := meta.BaseFiles[rel]; ok {
						if baseFileDiffers(bf, digest, isSymlink) {
							changed = true
						}
					} else {
						changed = true
					}
				} else if meta.ChangedHint != nil {
					changed = meta.ChangedHint[rel]
				}
				results[idx] = fileResult{
					rel:      rel,
					digest:   digest,
					changed:  changed,
					statHit:  statHit,
					currData: data,
				}
			}
		}()
	}
	for i := range needed {
		jobs <- i
	}
	close(jobs)
	wg.Wait()

	changedSeen := make(map[string]bool)
	deletedSeen := make(map[string]bool)
	loadBase := func(rel, baseHash string) {
		if _, exists := snap.ChangedBaseBytes[rel]; exists {
			return
		}
		if baseBytes, ok := provider.ReadBaseBlob(workspaceRoot, rel, baseHash); ok {
			snap.ChangedBaseBytes[rel] = baseBytes
		} else if store != nil {
			if baseBytes, ok := store.LoadBaseFile(rel); ok {
				snap.ChangedBaseBytes[rel] = baseBytes
			}
		}
	}

	for _, r := range results {
		snap.FileDigests[r.rel] = r.digest
		if r.statHit {
			snap.StatCacheHits++
		} else {
			snap.HashedFiles++
		}
		if r.changed {
			changedSeen[r.rel] = true
			snap.ChangedPaths = append(snap.ChangedPaths, r.rel)
			if r.deleted {
				deletedSeen[r.rel] = true
				snap.DeletedPaths = append(snap.DeletedPaths, r.rel)
			} else if r.currData != nil {
				snap.ChangedCurrBytes[r.rel] = r.currData
			} else if raw, err := os.ReadFile(filepath.Join(workspaceRoot, filepath.FromSlash(r.rel))); err == nil {
				snap.ChangedCurrBytes[r.rel] = raw
			}
			var baseHash string
			if bf, ok := meta.BaseFiles[r.rel]; ok {
				baseHash = bf.ContentHash
			}
			loadBase(r.rel, baseHash)
		}
	}

	// Detect files present in BaseFiles that vanished from current graph inputs
	// — either deleted from disk OR modified on disk in a way that excluded them
	// from discovery (e.g. adding `//go:build ignore` to an active Go file).
	for rel, bf := range meta.BaseFiles {
		if _, inNeeded := neededSet[rel]; inNeeded {
			continue
		}
		abs := filepath.Join(workspaceRoot, filepath.FromSlash(rel))
		info, err := os.Lstat(abs)
		if err != nil || info.IsDir() {
			if !changedSeen[rel] {
				changedSeen[rel] = true
				snap.ChangedPaths = append(snap.ChangedPaths, rel)
			}
			if !deletedSeen[rel] {
				deletedSeen[rel] = true
				snap.DeletedPaths = append(snap.DeletedPaths, rel)
			}
			loadBase(rel, bf.ContentHash)
			continue
		}
		digest, currData, isSymlink, _, _ := hashLocalEntry(abs, rel, meta.StatCache)
		if baseFileDiffers(bf, digest, isSymlink) {
			if !changedSeen[rel] {
				changedSeen[rel] = true
				snap.ChangedPaths = append(snap.ChangedPaths, rel)
			}
			if !deletedSeen[rel] {
				deletedSeen[rel] = true
				snap.DeletedPaths = append(snap.DeletedPaths, rel)
			}
			if currData != nil {
				snap.ChangedCurrBytes[rel] = currData
			}
			loadBase(rel, bf.ContentHash)
		}
	}

	// Preserve every changed/deleted path reported via ChangedHint even when it
	// is no longer in current target inputs (e.g. a deleted or build-ignored source file).
	for rel, ok := range meta.ChangedHint {
		if !ok || rel == "" {
			continue
		}
		norm := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(rel), "./"))
		if norm == "" || changedSeen[norm] {
			continue
		}
		changedSeen[norm] = true
		snap.ChangedPaths = append(snap.ChangedPaths, norm)
		abs := filepath.Join(workspaceRoot, filepath.FromSlash(norm))
		if raw, err := os.ReadFile(abs); err == nil {
			snap.ChangedCurrBytes[norm] = raw
			if _, inNeeded := neededSet[norm]; !inNeeded && !deletedSeen[norm] {
				deletedSeen[norm] = true
				snap.DeletedPaths = append(snap.DeletedPaths, norm)
			}
		} else if os.IsNotExist(err) {
			if !deletedSeen[norm] {
				deletedSeen[norm] = true
				snap.DeletedPaths = append(snap.DeletedPaths, norm)
			}
		}
		var baseHash string
		if bf, ok := meta.BaseFiles[norm]; ok {
			baseHash = bf.ContentHash
		}
		loadBase(norm, baseHash)
	}

	sort.Strings(snap.ChangedPaths)
	sort.Strings(snap.DeletedPaths)

	if needWholeWorkspace {
		snap.WorkspaceSnapshotDigest = ComputeWorkspaceSnapshotDigest(workspaceRoot, snap.FileDigests, meta.StatCache)
	}
	return snap, nil
}

// MaxWorkspaceSnapshotEntries caps entries hashed by ComputeWorkspaceSnapshotDigest
// before failing closed (returning "") rather than silently omitting paths.
const MaxWorkspaceSnapshotEntries = 50000

// ComputeWorkspaceSnapshotDigest hashes all non-VCS files and directories
// (including empty directories) in workspaceRoot into a deterministic content
// digest so untraced actions with whole-workspace snapshot binding invalidate
// reliably whenever any readable path in the workspace changes. It returns ""
// (failing closed) if the workspace walk encounters an unreadable entry or
// exceeds MaxWorkspaceSnapshotEntries rather than silently excluding paths.
func ComputeWorkspaceSnapshotDigest(workspaceRoot string, known map[string]graph.FileDigest, statCache map[string]StatEntry) string {
	type snapEntry struct {
		rel   string
		isDir bool
		mode  uint32
	}
	var entries []snapEntry
	var walkFailed bool
	err := filepath.WalkDir(workspaceRoot, func(abs string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			walkFailed = true
			return fs.SkipAll
		}
		if abs == workspaceRoot {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".gs":
				return filepath.SkipDir
			}
			rel, rerr := filepath.Rel(workspaceRoot, abs)
			if rerr != nil {
				walkFailed = true
				return fs.SkipAll
			}
			info, ierr := d.Info()
			if ierr != nil {
				walkFailed = true
				return fs.SkipAll
			}
			entries = append(entries, snapEntry{
				rel:   filepath.ToSlash(rel),
				isDir: true,
				mode:  uint32(os.ModeDir | info.Mode().Perm()),
			})
			if len(entries) > MaxWorkspaceSnapshotEntries {
				walkFailed = true
				return fs.SkipAll
			}
			return nil
		}
		rel, rerr := filepath.Rel(workspaceRoot, abs)
		if rerr != nil {
			walkFailed = true
			return fs.SkipAll
		}
		entries = append(entries, snapEntry{
			rel:   filepath.ToSlash(rel),
			isDir: false,
		})
		if len(entries) > MaxWorkspaceSnapshotEntries {
			walkFailed = true
			return fs.SkipAll
		}
		return nil
	})
	if err != nil || walkFailed {
		return ""
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].rel != entries[j].rel {
			return entries[i].rel < entries[j].rel
		}
		return !entries[i].isDir && entries[j].isDir
	})

	h := sha256.New()
	_, _ = h.Write([]byte("ws-snap-v2\x00"))
	for _, e := range entries {
		var modeBuf [4]byte
		if e.isDir {
			_, _ = h.Write([]byte("d\x00"))
			_, _ = h.Write([]byte(e.rel))
			_, _ = h.Write([]byte{0})
			modeBuf[0] = byte(e.mode >> 24)
			modeBuf[1] = byte(e.mode >> 16)
			modeBuf[2] = byte(e.mode >> 8)
			modeBuf[3] = byte(e.mode)
			_, _ = h.Write(modeBuf[:])
			continue
		}
		fd, ok := known[e.rel]
		if !ok {
			abs := filepath.Join(workspaceRoot, filepath.FromSlash(e.rel))
			fd, _, _, _, _ = hashLocalEntry(abs, e.rel, statCache)
		}
		if fd.SHA256 == "unreadable" {
			return ""
		}
		_, _ = h.Write([]byte("f\x00"))
		_, _ = h.Write([]byte(e.rel))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(fd.SHA256))
		_, _ = h.Write([]byte{0})
		modeBuf[0] = byte(fd.Mode >> 24)
		modeBuf[1] = byte(fd.Mode >> 16)
		modeBuf[2] = byte(fd.Mode >> 8)
		modeBuf[3] = byte(fd.Mode)
		_, _ = h.Write(modeBuf[:])
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func ensureSHA256Prefix(h string) string {
	h = strings.TrimSpace(h)
	if h == "" || strings.HasPrefix(h, "sha256:") || strings.HasPrefix(h, "symlink:") {
		return h
	}
	return "sha256:" + h
}

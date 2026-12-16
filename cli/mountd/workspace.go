//go:build linux || darwin

package mountd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// Env provides the runtime hooks and paths needed to attach and supervise
// mounted lazy workspaces.
type Env struct {
	Home                   string
	MountsRoot             string
	RuntimeDir             string
	Insecure               bool
	ObjectCache            func() (*clientcache.ObjectCache, error)
	PruneObjectCache       func()
	DialLazy               func(serverAddr string, insecure bool) (*grpc.ClientConn, error)
	FetchFiles             func(ctx context.Context, conn *grpc.ClientConn, slice *corev1.SliceRef, commitID string, entries []lazyfs.BaseEntry, cache *clientcache.ObjectCache) (int, int64, error)
	WriteLazyWorkspaceInit func(rec Record, manifest *lazyfs.Manifest) error
	ContextPID             ContextPIDFunc
	AuthContext            func(ctx context.Context) (context.Context, error)
	TreeLoader             lazyfs.TreeLoader

	releaseConn func(serverAddr string, insecure bool, conn *grpc.ClientConn)
}

// AttachedWorkspace is a lazy workspace served over FUSE or local NFSv3 by this process.
type AttachedWorkspace struct {
	env       Env
	ctx       context.Context
	rec       Record
	cache     *clientcache.ObjectCache
	conn      *grpc.ClientConn
	closeConn func()
	fetcher   *Fetcher
	layer     *lazyfs.FS
	mounted   mountedFS
	mountedAt time.Time
	logf      func(format string, args ...any)

	moveMu            sync.RWMutex
	metaMu            sync.RWMutex
	redirectMu        sync.Mutex
	cachedBaseDigest  string
	externalStats     ExternalProcessStatsProvider
	journal           any
	redirects         *RedirectManager
	onInvalidatePaths func([]string)
	onUnmount         func()
	onWait            func()
}

func verifyRealWorkspaceDir(dir string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%s is not a real directory", dir)
	}
	return nil
}

// MountTimeoutHint returns platform-specific guidance when a FUSE mount times out.
func MountTimeoutHint(goos string) string {
	if goos == "darwin" {
		return "macFUSE is probably installed but its system extension is not approved yet. " +
			"Open System Settings > Privacy & Security, scroll to the message about blocked system software, " +
			"click Allow for macFUSE, and restart your Mac (on Apple silicon you may first need to allow " +
			"third-party extensions in Recovery mode: Startup Security Utility > Reduced Security). " +
			"Then run gs doctor to check it works. Until then, gs init (without --lazy) checks the slice out as plain files."
	}
	return "The kernel did not answer the FUSE mount. Check that /dev/fuse exists, fusermount3 is installed (package fuse3) and you may use it, then try again. Without FUSE, use gs init."
}

func rootLevelEntries(entries []lazyfs.BaseEntry) []lazyfs.BaseEntry {
	explicit := make(map[string]lazyfs.BaseEntry, min(len(entries), 64))
	synthDirs := make(map[string]bool)
	for _, entry := range entries {
		clean := path.Clean("/" + strings.TrimPrefix(entry.Path, "/"))
		if clean == "/" {
			continue
		}
		if path.Dir(clean) == "/" {
			entry.Path = clean
			explicit[clean] = entry
			continue
		}
		trimmed := strings.TrimPrefix(clean, "/")
		if idx := strings.IndexByte(trimmed, '/'); idx > 0 {
			top := "/" + trimmed[:idx]
			synthDirs[top] = true
		}
	}
	out := make([]lazyfs.BaseEntry, 0, len(explicit)+len(synthDirs))
	for _, entry := range explicit {
		out = append(out, entry)
	}
	for top := range synthDirs {
		if _, ok := explicit[top]; ok {
			continue
		}
		out = append(out, lazyfs.BaseEntry{
			Path: top,
			Kind: lazyfs.KindDir,
			Mode: lazyfs.ModeDir,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func (e Env) loadWorkspaceManifest(ctx context.Context, rec Record, conn *grpc.ClientConn, sliceRef *corev1.SliceRef) (*lazyfs.Manifest, error) {
	prefix := rec.EffectiveRootPrefix()
	loader := e.TreeLoader
	if loader != nil && prefix != "" {
		loader = WrapTreeLoaderRootPrefix(loader, prefix)
	}
	if loader == nil && conn != nil {
		var opts []TreeLoaderOption
		if e.AuthContext != nil {
			opts = append(opts, WithTreeLoaderAuth(e.AuthContext))
		}
		if prefix != "" {
			opts = append(opts, WithTreeLoaderRootPrefix(prefix))
		}
		if e.MountsRoot != "" && IsValidID(rec.ID) {
			opts = append(opts, WithTreeLoaderDiskCache(filepath.Join(StateDir(e.MountsRoot, rec.ID), "dircache")))
		}
		loader = NewConnTreeLoader(conn, sliceRef, opts...)
	}
	if loader == nil {
		entries, err := ReadManifestEntries(ManifestPath(e.MountsRoot, rec.ID, rec.BaseCommit))
		if errors.Is(err, fs.ErrNotExist) {
			entries, err = ReadManifestEntries(filepath.Join(StateDir(e.MountsRoot, rec.ID), "manifest"))
		}
		if err != nil {
			return nil, err
		}
		return lazyfs.NewManifest(rec.BaseCommit, FilterEntriesForRootPrefix(prefix, entries))
	}
	entries, err := ReadManifestEntries(ManifestPath(e.MountsRoot, rec.ID, rec.BaseCommit))
	if errors.Is(err, fs.ErrNotExist) {
		entries, err = ReadManifestEntries(filepath.Join(StateDir(e.MountsRoot, rec.ID), "manifest"))
	}
	if err == nil {
		vfsEntries := FilterEntriesForRootPrefix(prefix, entries)
		if prefix == "" || len(vfsEntries) > 0 {
			return lazyfs.NewLazyManifest(rec.BaseCommit, rootLevelEntries(vfsEntries), loader)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	// No usable VFS root entries on disk: load the root directory lazily via RPC.
	rootEntries, loadErr := loader.ListDir(ctx, rec.BaseCommit, "/")
	if loadErr != nil {
		return nil, loadErr
	}
	return lazyfs.NewLazyManifest(rec.BaseCommit, rootEntries, loader)
}

func (e Env) openWorkspaceLayers(ctx context.Context, rec Record, logf func(format string, args ...any)) (*AttachedWorkspace, *lazyfs.Manifest, string, error) {
	if err := ValidateID(rec.ID); err != nil {
		return nil, nil, "", err
	}
	state := StateDir(e.MountsRoot, rec.ID)
	if err := verifyRealWorkspaceDir(state); err != nil {
		return nil, nil, "", err
	}
	local := filepath.Join(state, "local")
	if err := verifyRealWorkspaceDir(local); err != nil {
		return nil, nil, "", err
	}
	if recorded, err := lazyfs.RecordedBase(local); err == nil && recorded != "" && recorded != rec.BaseCommit {
		if _, err := os.Stat(ManifestPath(e.MountsRoot, rec.ID, recorded)); err == nil || e.TreeLoader != nil || e.DialLazy != nil {
			rec.BaseCommit = recorded
		}
	}
	cache, err := e.ObjectCache()
	if err != nil {
		return nil, nil, "", err
	}
	var conn *grpc.ClientConn
	if e.DialLazy != nil {
		conn, err = e.DialLazy(rec.ServerAddr, e.Insecure)
		if err != nil {
			return nil, nil, "", err
		}
	}
	var closeConnOnce sync.Once
	closeConn := func() {
		closeConnOnce.Do(func() {
			if e.releaseConn != nil {
				e.releaseConn(rec.ServerAddr, e.Insecure, conn)
				return
			}
			if conn != nil {
				_ = conn.Close()
			}
		})
	}
	sliceRef := rec.Ref()
	manifest, err := e.loadWorkspaceManifest(ctx, rec, conn, sliceRef)
	if err != nil {
		closeConn()
		return nil, nil, "", err
	}
	baseFiles, baseDigest := manifestSummaryForRecord(rec, manifest)
	if !IsLazyManifest(manifest) || rec.Files == 0 {
		rec.Files = baseFiles
	}
	var fetchFn FetchFunc
	if e.FetchFiles != nil {
		fetchFn = func(ctx context.Context, commitID string, entries []lazyfs.BaseEntry) (int, int64, error) {
			return e.FetchFiles(ctx, conn, sliceRef, commitID, entries, cache)
		}
	}
	fetcher := NewFetcher(conn, sliceRef, cache, manifest, fetchFn)
	fetcher.SetRootPrefix(rec.EffectiveRootPrefix())
	pidFn := e.ContextPID
	if pidFn == nil {
		pidFn = defaultContextPID
	}
	fetcher.SetContextPIDFunc(pidFn)
	layer, err := lazyfs.Open(local, manifest, Content{CacheContent: CacheContent{Cache: cache}, Fetcher: fetcher}, lazyfs.Options{NoSync: true})
	if err != nil {
		closeConn()
		return nil, nil, "", err
	}
	w := &AttachedWorkspace{
		env:              e,
		ctx:              ctx,
		rec:              rec,
		cache:            cache,
		conn:             conn,
		closeConn:        closeConn,
		fetcher:          fetcher,
		layer:            layer,
		logf:             logf,
		cachedBaseDigest: baseDigest,
		redirects:        NewRedirectManager(e.MountsRoot, rec, layer),
	}
	gsDir := GsDir(e.MountsRoot, rec.ID)
	if err := verifyRealWorkspaceDir(gsDir); err != nil {
		w.Close()
		return nil, nil, "", err
	}
	if err := os.MkdirAll(gsDir, 0o700); err != nil {
		w.Close()
		return nil, nil, "", err
	}
	if e.WriteLazyWorkspaceInit != nil {
		if err := e.WriteLazyWorkspaceInit(rec, manifest); err != nil {
			w.Close()
			return nil, nil, "", err
		}
	}
	if err := verifyRealWorkspaceDir(gsDir); err != nil {
		w.Close()
		return nil, nil, "", err
	}
	return w, manifest, gsDir, nil
}

// AttachWorkspace opens the workspace's layers and mounts them at its mount path.
func (e Env) AttachWorkspace(ctx context.Context, rec Record, debug bool, logf func(format string, args ...any)) (*AttachedWorkspace, error) {
	w, manifest, gsDir, err := e.openWorkspaceLayers(ctx, rec, logf)
	if err != nil {
		return nil, err
	}
	mounted, err := mountWorkspaceFS(w.rec, w.layer, w.fetcher, gsDir, debug, logf)
	if err != nil {
		w.Close()
		return nil, err
	}
	w.mounted = mounted
	w.mountedAt = time.Now().UTC()
	w.rec.MountedAt = w.mountedAt.Format(time.RFC3339)
	_ = WriteRecord(e.MountsRoot, w.rec)
	if len(w.rec.Redirects) > 0 {
		for _, st := range w.applyAllRedirects() {
			if st.Error != "" && w.logf != nil {
				w.logf("redirect %s (%s): %s", st.Path, st.Type, st.Error)
			}
		}
	}
	w.prefetch(manifest)
	return w, nil
}

func (w *AttachedWorkspace) Unmount() {
	w.teardownBindMounts()
	if w.onUnmount != nil {
		w.onUnmount()
		return
	}
	if w.mounted != nil {
		_ = w.mounted.Unmount()
	}
}

func (w *AttachedWorkspace) Wait() {
	if w.onWait != nil {
		w.onWait()
		return
	}
	if w.mounted != nil {
		w.mounted.Wait()
	}
}

func (w *AttachedWorkspace) Close() {
	if w.layer != nil {
		_ = w.layer.Close()
	}
	if w.closeConn != nil {
		w.closeConn()
	} else if w.conn != nil {
		_ = w.conn.Close()
	}
}

func (w *AttachedWorkspace) prefetch(manifest *lazyfs.Manifest) {
	if len(w.rec.Prefetch) == 0 || w.fetcher == nil || w.fetcher.fetchFn == nil {
		return
	}
	go func() {
		expandManifestDirsForPrefetch(w.ctx, manifest, w.rec.Prefetch)
		entries := PrefetchEntries(manifest, w.rec.Prefetch, w.cache)
		if len(entries) == 0 {
			return
		}
		started := time.Now()
		files, bytes, err := w.fetcher.Prefetch(w.ctx, manifest.CommitID(), entries)
		if err != nil {
			w.logf("prefetch %s: %d of %d files fetched: %v", w.rec.ID, files, len(entries), err)
			return
		}
		w.logf("prefetch %s: %d files (%d B) in %s", w.rec.ID, files, bytes, time.Since(started).Round(time.Millisecond))
	}()
}

// expandManifestDirsForPrefetch loads lazy directory subtrees that could contain
// files matching patterns so PrefetchEntries can discover files below the root.
func expandManifestDirsForPrefetch(ctx context.Context, manifest *lazyfs.Manifest, patterns []string) {
	if manifest == nil || len(patterns) == 0 || !IsLazyManifest(manifest) {
		return
	}
	const maxExpandedDirs = 1024
	queue := []string{"/"}
	visited := map[string]bool{"/": true}
	for len(queue) > 0 && len(visited) < maxExpandedDirs {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		dir := queue[0]
		queue = queue[1:]
		if err := manifest.LoadDir(ctx, dir); err != nil {
			continue
		}
		for _, name := range manifest.Children(dir) {
			child := "/" + name
			if dir != "/" {
				child = dir + "/" + name
			}
			entry, ok := manifest.Lookup(child)
			if !ok || entry.Kind != lazyfs.KindDir || visited[child] {
				continue
			}
			if dirCouldMatchPrefetchPatterns(strings.TrimPrefix(child, "/"), patterns) {
				visited[child] = true
				queue = append(queue, child)
			}
		}
	}
}

func dirCouldMatchPrefetchPatterns(relDir string, patterns []string) bool {
	if relDir == "" {
		return true
	}
	dSegs := strings.Split(relDir, "/")
	for _, raw := range patterns {
		p := strings.TrimPrefix(strings.TrimSpace(raw), "/")
		if p == "" {
			continue
		}
		if ok, _ := doublestar.Match(p, relDir); ok {
			return true
		}
		if ok, _ := doublestar.Match(p, relDir+"/"); ok {
			return true
		}
		pSegs := strings.Split(p, "/")
		matched := true
		for i := 0; i < len(dSegs) && i < len(pSegs); i++ {
			if pSegs[i] == "**" {
				return true
			}
			if ok, _ := doublestar.Match(pSegs[i], dSegs[i]); !ok {
				matched = false
				break
			}
		}
		if matched && len(pSegs) >= len(dSegs) {
			return true
		}
	}
	return false
}

func manifestSummaryForRecord(rec Record, manifest *lazyfs.Manifest) (files int, digest string) {
	if !rec.IsFlat() {
		return ManifestSummary(manifest)
	}
	if manifest == nil {
		return 0, ""
	}
	var sum1, sum2, xor1 uint64
	manifest.Files(func(entry lazyfs.BaseEntry) {
		files++
		s1, s2 := MultisetFileHash(rec.VFSToGlobalPath(entry.Path), entry.ContentHash, entry.Mode)
		sum1 += s1
		sum2 += s2
		xor1 ^= s1
	})
	return files, fmt.Sprintf("%d:%016x:%016x:%016x", files, sum1, sum2, xor1)
}

func (w *AttachedWorkspace) loadCommitManifest(commitID string) (*lazyfs.Manifest, error) {
	recCopy := w.rec
	recCopy.BaseCommit = commitID
	return w.env.loadWorkspaceManifest(w.ctx, recCopy, w.conn, w.rec.Ref())
}

func (w *AttachedWorkspace) mapControlPathsToVFS(paths []string) []string {
	if !w.rec.IsFlat() || len(paths) == 0 {
		return paths
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		if vfsPath, ok := w.rec.GlobalToVFSPath(p); ok {
			out = append(out, vfsPath)
		}
	}
	return out
}

func (w *AttachedWorkspace) moveLayers(req ControlRequest, reply *ControlReply) error {
	var (
		loadedBase   *lazyfs.Manifest
		loadedFiles  int
		loadedDigest string
	)
	if req.Commit != "" && req.Commit != w.layer.Base().CommitID() {
		m, err := w.loadCommitManifest(req.Commit)
		if err != nil {
			return fmt.Errorf("no listing of %s for this workspace: %w", req.Commit, err)
		}
		loadedBase = m
		loadedFiles, loadedDigest = manifestSummaryForRecord(w.rec, m)
	}

	w.moveMu.Lock()
	newBase := w.layer.Base()
	var newFiles int
	var newDigest string
	if req.Commit != "" && req.Commit != newBase.CommitID() {
		if loadedBase != nil && loadedBase.CommitID() == req.Commit {
			newBase = loadedBase
			newFiles, newDigest = loadedFiles, loadedDigest
		} else {
			w.moveMu.Unlock()
			m, err := w.loadCommitManifest(req.Commit)
			if err != nil {
				return fmt.Errorf("no listing of %s for this workspace: %w", req.Commit, err)
			}
			loadedBase = m
			loadedFiles, loadedDigest = manifestSummaryForRecord(w.rec, m)
			w.moveMu.Lock()
			newBase = w.layer.Base()
			if req.Commit != newBase.CommitID() {
				newBase = loadedBase
				newFiles, newDigest = loadedFiles, loadedDigest
			} else {
				newFiles, newDigest = w.rec.Files, w.cachedBaseDigest
				if newDigest == "" {
					newFiles, newDigest = manifestSummaryForRecord(w.rec, newBase)
				}
			}
		}
	} else {
		newFiles, newDigest = w.rec.Files, w.cachedBaseDigest
		if newDigest == "" {
			newFiles, newDigest = manifestSummaryForRecord(w.rec, newBase)
		}
	}

	var changed []string
	if req.Op == "rebase" {
		result, err := w.layer.Rebase(context.Background(), newBase, func(ctx context.Context, c lazyfs.MergeCase) (lazyfs.MergeResult, error) {
			globalPath := w.rec.VFSToGlobalPath(c.Path)
			res, ok := req.Resolutions[globalPath]
			if !ok {
				res, ok = req.Resolutions[c.Path]
			}
			if !ok || c.Ours == nil {
				return lazyfs.MergeResult{}, fmt.Errorf("%w: %s", lazyfs.ErrChanged, globalPath)
			}
			oursCanon := *c.Ours
			oursCanon.Path = globalPath
			if res.Ours != EditFingerprint(oursCanon) && res.Ours != EditFingerprint(*c.Ours) {
				return lazyfs.MergeResult{}, fmt.Errorf("%w: %s", lazyfs.ErrChanged, globalPath)
			}
			return res.Result(), nil
		})
		if err != nil {
			w.moveMu.Unlock()
			return err
		}
		if w.rec.IsFlat() && len(result.Conflicts) > 0 {
			conflicts := make([]string, len(result.Conflicts))
			for i, p := range result.Conflicts {
				conflicts[i] = w.rec.VFSToGlobalPath(p)
			}
			reply.Conflicts = conflicts
		} else {
			reply.Conflicts = result.Conflicts
		}
		changed = result.Changed
	} else {
		diff := req.Diff
		keep := req.Keep
		expect := req.Expect
		if w.rec.IsFlat() {
			if len(req.Diff) > 0 {
				diff = make(map[string]*lazyfs.BaseEntry, len(req.Diff))
				for p, entry := range req.Diff {
					vfsPath, ok := w.rec.GlobalToVFSPath(p)
					if !ok || vfsPath == "/" {
						continue
					}
					if entry == nil {
						diff[vfsPath] = nil
						continue
					}
					copied := *entry
					copied.Path = vfsPath
					diff[vfsPath] = &copied
				}
			}
			if len(req.Keep) > 0 {
				keep = w.mapControlPathsToVFS(req.Keep)
			}
			if len(req.Expect) > 0 {
				expect = make([]lazyfs.Edit, 0, len(req.Expect))
				for _, ed := range req.Expect {
					vfsPath, ok := w.rec.GlobalToVFSPath(ed.Path)
					if !ok || vfsPath == "/" {
						continue
					}
					ed.Path = vfsPath
					expect = append(expect, ed)
				}
			}
		}
		var err error
		if changed, err = w.layer.Switch(newBase, diff, keep, expect); err != nil {
			w.moveMu.Unlock()
			return err
		}
	}
	if w.fetcher != nil {
		w.fetcher.SetBase(newBase)
	}
	w.cachedBaseDigest = newDigest
	var staleKeepNew, staleKeepPrev string
	if newBase.CommitID() != w.rec.BaseCommit {
		previous := w.rec.BaseCommit
		w.rec.BaseCommit, w.rec.Files = newBase.CommitID(), newFiles
		if err := WriteRecord(w.env.MountsRoot, w.rec); err != nil {
			w.moveMu.Unlock()
			return err
		}
		staleKeepNew, staleKeepPrev = w.rec.BaseCommit, previous
	}
	w.moveMu.Unlock()

	if staleKeepNew != "" {
		RemoveStaleManifests(w.env.MountsRoot, w.rec.ID, staleKeepNew, staleKeepPrev)
	}
	reqPaths := w.mapControlPathsToVFS(req.Paths)
	if len(reqPaths) > 0 {
		seen := make(map[string]struct{}, len(changed)+len(reqPaths))
		for _, p := range changed {
			seen[p] = struct{}{}
		}
		for _, p := range reqPaths {
			if p == "" {
				continue
			}
			if _, ok := seen[p]; !ok {
				seen[p] = struct{}{}
				changed = append(changed, p)
			}
		}
		sort.Strings(changed)
	}
	w.invalidatePaths(changed)
	if w.hasRedirects() {
		w.applyAllRedirects()
	}
	w.prefetch(newBase)
	reply.Changed = len(changed)
	reply.BaseCommit = newBase.CommitID()
	return nil
}

func (w *AttachedWorkspace) invalidatePaths(paths []string) {
	if len(paths) == 0 {
		return
	}
	if w.onInvalidatePaths != nil {
		w.onInvalidatePaths(paths)
		return
	}
	if w.mounted != nil {
		w.mounted.InvalidatePaths(paths)
	}
}

func (w *AttachedWorkspace) redirectManager() *RedirectManager {
	w.moveMu.RLock()
	rec := w.rec
	w.moveMu.RUnlock()

	w.metaMu.Lock()
	if w.redirects == nil {
		w.redirects = NewRedirectManager(w.env.MountsRoot, rec, w.layer)
	} else {
		w.redirects.setRecord(rec)
	}
	mgr := w.redirects
	w.metaMu.Unlock()
	return mgr
}

func (w *AttachedWorkspace) hasRedirects() bool {
	w.moveMu.RLock()
	n := len(w.rec.Redirects)
	w.moveMu.RUnlock()
	return n > 0
}

func countNonRedirectEdits(redirects []Redirect, edits []lazyfs.Edit) int {
	if len(redirects) == 0 {
		return len(edits)
	}
	n := 0
	for _, edit := range edits {
		if IsRedirectedPath(redirects, edit.Path) {
			continue
		}
		n++
	}
	return n
}

func (w *AttachedWorkspace) teardownBindMounts() {
	// Never acquire w.moveMu here: Unmount must not block behind an in-progress
	// rebase or switch. RedirectManager maintains its own mutex-protected copy
	// of the configured redirects and active bind mounts.
	w.metaMu.RLock()
	mgr := w.redirects
	w.metaMu.RUnlock()
	if mgr == nil {
		return
	}
	for _, err := range mgr.TeardownBindMounts() {
		if w.logf != nil {
			w.logf("teardown redirect: %v", err)
		}
	}
}

func (w *AttachedWorkspace) applyAllRedirects() []RedirectStatus {
	w.redirectMu.Lock()
	defer w.redirectMu.Unlock()
	w.moveMu.RLock()
	configured := append([]Redirect(nil), w.rec.Redirects...)
	w.moveMu.RUnlock()
	mgr := w.redirectManager()
	statuses := make([]RedirectStatus, 0, len(configured))
	for _, r := range configured {
		statuses = append(statuses, mgr.Apply(r, w.invalidatePaths))
	}
	return statuses
}

func (w *AttachedWorkspace) listRedirects() []RedirectStatus {
	w.moveMu.RLock()
	configured := append([]Redirect(nil), w.rec.Redirects...)
	w.moveMu.RUnlock()
	mgr := w.redirectManager()
	statuses := make([]RedirectStatus, 0, len(configured))
	for _, r := range configured {
		statuses = append(statuses, mgr.Inspect(r, true))
	}
	return statuses
}

func (w *AttachedWorkspace) handleRedirectApply(req ControlRequest, reply *ControlReply) error {
	if req.Redirect == nil {
		reply.Redirects = w.applyAllRedirects()
		return nil
	}
	w.redirectMu.Lock()
	defer w.redirectMu.Unlock()

	w.moveMu.RLock()
	rec := w.rec
	existing := append([]Redirect(nil), w.rec.Redirects...)
	w.moveMu.RUnlock()

	norm, err := ValidateRedirect(rec, *req.Redirect)
	if err != nil {
		return err
	}
	if err := CheckRedirectOverlap(existing, norm.Path); err != nil {
		return err
	}
	mgr := w.redirectManager()
	st := mgr.Apply(norm, w.invalidatePaths)
	if st.State != RedirectStateOK {
		if st.Error != "" {
			return errors.New(st.Error)
		}
		return fmt.Errorf("redirect %s could not be applied (state: %s)", norm.Path, st.State)
	}

	w.moveMu.Lock()
	updated := false
	for i := range w.rec.Redirects {
		if w.rec.Redirects[i].Path == norm.Path {
			w.rec.Redirects[i] = norm
			updated = true
			break
		}
	}
	if !updated {
		w.rec.Redirects = append(w.rec.Redirects, norm)
		sort.Slice(w.rec.Redirects, func(i, j int) bool {
			return w.rec.Redirects[i].Path < w.rec.Redirects[j].Path
		})
	}
	recCopy := w.rec
	writeErr := WriteRecord(w.env.MountsRoot, w.rec)
	w.moveMu.Unlock()
	w.metaMu.RLock()
	if w.redirects != nil {
		w.redirects.setRecord(recCopy)
	}
	w.metaMu.RUnlock()
	if writeErr != nil {
		return writeErr
	}
	reply.Redirects = w.listRedirects()
	return nil
}

func (w *AttachedWorkspace) handleRedirectRemove(req ControlRequest, reply *ControlReply) error {
	rawPath := ""
	if req.Redirect != nil {
		rawPath = req.Redirect.Path
	} else if len(req.Paths) > 0 {
		rawPath = req.Paths[0]
	}
	rel, err := NormalizeRedirectPath(rawPath)
	if err != nil {
		return err
	}
	w.redirectMu.Lock()
	defer w.redirectMu.Unlock()

	w.moveMu.RLock()
	var found *Redirect
	for _, r := range w.rec.Redirects {
		if r.Path == rel {
			copied := r
			found = &copied
			break
		}
	}
	w.moveMu.RUnlock()
	if found == nil {
		return fmt.Errorf("no redirect configured for %s", rel)
	}

	mgr := w.redirectManager()
	if err := mgr.Remove(*found, w.invalidatePaths); err != nil {
		return err
	}

	w.moveMu.Lock()
	filtered := make([]Redirect, 0, len(w.rec.Redirects))
	for _, r := range w.rec.Redirects {
		if r.Path != rel {
			filtered = append(filtered, r)
		}
	}
	w.rec.Redirects = filtered
	recCopy := w.rec
	writeErr := WriteRecord(w.env.MountsRoot, w.rec)
	w.moveMu.Unlock()
	w.metaMu.RLock()
	if w.redirects != nil {
		w.redirects.setRecord(recCopy)
	}
	w.metaMu.RUnlock()
	if writeErr != nil {
		return writeErr
	}
	reply.Redirects = w.listRedirects()
	return nil
}

// PopulateReplyBaseFiles fills reply.BaseFilesDigest and reply.BaseFiles for edited paths.
func PopulateReplyBaseFiles(reply *ControlReply, manifest *lazyfs.Manifest, digest string, edits []lazyfs.Edit) {
	populateReplyBaseFilesForRecord(Record{}, reply, manifest, digest, edits)
}

func populateReplyBaseFilesForRecord(rec Record, reply *ControlReply, manifest *lazyfs.Manifest, digest string, vfsEdits []lazyfs.Edit) {
	reply.BaseFilesDigest = digest
	if manifest == nil || len(vfsEdits) == 0 {
		return
	}
	baseFiles := make(map[string]BaseFile, len(vfsEdits))
	for _, edit := range vfsEdits {
		if entry, ok := manifest.Lookup(edit.Path); ok && entry.Kind != lazyfs.KindDir {
			globalPath := rec.VFSToGlobalPath(entry.Path)
			baseFiles[globalPath] = BaseFile{
				Path:        globalPath,
				RelPath:     strings.TrimPrefix(entry.Path, "/"),
				ContentHash: entry.ContentHash,
				Mode:        entry.Mode,
				Size:        entry.Size,
			}
		}
	}
	if len(baseFiles) > 0 {
		reply.BaseFiles = baseFiles
	}
}

// SetExternalStatsProvider attaches an optional filesystem-layer stats source
// (such as fusefs) whose per-PID stats and in-flight operations are merged into
// Op: "top" replies.
func (w *AttachedWorkspace) SetExternalStatsProvider(p ExternalProcessStatsProvider) {
	w.metaMu.Lock()
	w.externalStats = p
	w.metaMu.Unlock()
}

func (w *AttachedWorkspace) externalStatsProvider() ExternalProcessStatsProvider {
	w.metaMu.RLock()
	p := w.externalStats
	w.metaMu.RUnlock()
	if p != nil {
		return p
	}
	if w.mounted != nil {
		if mp, ok := any(w.mounted).(ExternalProcessStatsProvider); ok {
			return mp
		}
	}
	return nil
}

// changeJournalProvider is the minimal interface checked on w.layer (or an
// injected provider) to serve Op: "changes" requests.
type changeJournalProvider interface {
	JournalSeq() uint64
	ChangesSince(since uint64) ChangeLog
}

// SetChangeJournal overrides the change journal provider used for Op: "changes"
// (primarily for tests or custom adapters; by default w.layer is queried).
func (w *AttachedWorkspace) SetChangeJournal(provider any) {
	w.metaMu.Lock()
	w.journal = provider
	w.metaMu.Unlock()
}

func (w *AttachedWorkspace) changesSince(since uint64) (ChangeLog, bool) {
	w.metaMu.RLock()
	provider := w.journal
	w.metaMu.RUnlock()
	if provider == nil && w.layer != nil {
		provider = w.layer
	}
	return queryChangeJournal(provider, since)
}

func convertLazyChangeLog(cl lazyfs.ChangeLog) ChangeLog {
	out := ChangeLog{
		CurrentSeq: cl.CurrentSeq,
		Truncated:  cl.Truncated,
	}
	if len(cl.Events) > 0 {
		out.Events = make([]ChangeEvent, len(cl.Events))
		for i, ev := range cl.Events {
			out.Events[i] = ChangeEvent{
				Seq:     ev.Seq,
				Time:    ev.Time,
				Op:      ev.Op,
				Path:    ev.Path,
				OldPath: ev.OldPath,
			}
		}
	}
	return out
}

// queryChangeJournal reads a change log directly from *lazyfs.FS (or a test
// provider implementing changeJournalProvider / compatible methods).
func queryChangeJournal(provider any, since uint64) (ChangeLog, bool) {
	if provider == nil {
		return ChangeLog{}, false
	}
	if fsLayer, ok := provider.(*lazyfs.FS); ok {
		if fsLayer == nil {
			return ChangeLog{}, false
		}
		return convertLazyChangeLog(fsLayer.ChangesSince(since)), true
	}
	if p, ok := provider.(changeJournalProvider); ok {
		return p.ChangesSince(since), true
	}
	val := reflect.ValueOf(provider)
	if !val.IsValid() || (val.Kind() == reflect.Ptr && val.IsNil()) {
		return ChangeLog{}, false
	}
	seqMethod := val.MethodByName("JournalSeq")
	if !seqMethod.IsValid() || seqMethod.Type().NumIn() != 0 || seqMethod.Type().NumOut() != 1 || seqMethod.Type().Out(0).Kind() != reflect.Uint64 {
		return ChangeLog{}, false
	}
	changesMethod := val.MethodByName("ChangesSince")
	if !changesMethod.IsValid() || changesMethod.Type().NumIn() != 1 || changesMethod.Type().In(0).Kind() != reflect.Uint64 || changesMethod.Type().NumOut() != 1 {
		return ChangeLog{}, false
	}
	res := changesMethod.Call([]reflect.Value{reflect.ValueOf(since)})[0]
	if res.Kind() == reflect.Ptr {
		if res.IsNil() {
			return ChangeLog{}, true
		}
		res = res.Elem()
	}
	if res.Kind() != reflect.Struct {
		return ChangeLog{}, false
	}
	out := ChangeLog{}
	if f := res.FieldByName("CurrentSeq"); f.IsValid() && f.Kind() == reflect.Uint64 {
		out.CurrentSeq = f.Uint()
	}
	if f := res.FieldByName("Truncated"); f.IsValid() && f.Kind() == reflect.Bool {
		out.Truncated = f.Bool()
	}
	if evs := res.FieldByName("Events"); evs.IsValid() && evs.Kind() == reflect.Slice && evs.Len() > 0 {
		out.Events = make([]ChangeEvent, 0, evs.Len())
		for i := 0; i < evs.Len(); i++ {
			elem := evs.Index(i)
			if elem.Kind() == reflect.Ptr {
				if elem.IsNil() {
					continue
				}
				elem = elem.Elem()
			}
			if elem.Kind() != reflect.Struct {
				continue
			}
			var ev ChangeEvent
			if f := elem.FieldByName("Seq"); f.IsValid() && f.Kind() == reflect.Uint64 {
				ev.Seq = f.Uint()
			}
			if f := elem.FieldByName("Time"); f.IsValid() {
				if t, ok := f.Interface().(time.Time); ok {
					ev.Time = t
				}
			}
			if f := elem.FieldByName("Op"); f.IsValid() && f.Kind() == reflect.String {
				ev.Op = f.String()
			}
			if f := elem.FieldByName("Path"); f.IsValid() && f.Kind() == reflect.String {
				ev.Path = f.String()
			}
			if f := elem.FieldByName("OldPath"); f.IsValid() && f.Kind() == reflect.String {
				ev.OldPath = f.String()
			}
			out.Events = append(out.Events, ev)
		}
	}
	return out, true
}

func (w *AttachedWorkspace) Handle(req ControlRequest) (reply ControlReply) {
	defer func() {
		if p := recover(); p != nil {
			reply.Error = fmt.Sprintf("internal error serving %s: %v", req.Op, p)
		}
	}()
	var stats mountStats
	backend := w.rec.Backend
	if w.mounted != nil {
		stats = w.mounted.Stats()
		if b := w.mounted.Backend(); b != "" {
			backend = b
		}
	}
	var files, bytes int64
	if w.fetcher != nil {
		files, bytes = w.fetcher.Stats()
	}
	var baseCommit string
	if w.layer != nil {
		baseCommit = w.layer.Base().CommitID()
	}
	reply = ControlReply{PID: os.Getpid(), Backend: backend, MountedAt: w.mountedAt.Format(time.RFC3339), Opens: stats.Opens, Fetches: stats.Fetches, FetchedFiles: files, FetchedBytes: bytes, Errors: stats.Errors, LastError: stats.LastError, BaseCommit: baseCommit}
	switch req.Op {
	case "rebase", "switch":
		if w.rec.ReadOnly {
			reply.Error = "the workspace is mounted read-only"
			break
		}
		if err := w.moveLayers(req, &reply); err != nil {
			reply.Error = err.Error()
		}
	case "edits":
		w.moveMu.RLock()
		base := w.layer.Base()
		rawEdits, err := w.layer.Edits()
		digest := w.cachedBaseDigest
		rec := w.rec
		if err == nil {
			reply.BaseCommit = base.CommitID()
			if rec.IsFlat() && len(rawEdits) > 0 {
				canonEdits := make([]lazyfs.Edit, len(rawEdits))
				for i, ed := range rawEdits {
					ed.Path = rec.VFSToGlobalPath(ed.Path)
					canonEdits[i] = ed
				}
				reply.Edits = canonEdits
			} else {
				reply.Edits = rawEdits
			}
			populateReplyBaseFilesForRecord(rec, &reply, base, digest, rawEdits)
		}
		w.moveMu.RUnlock()
		if err != nil {
			reply.Error = err.Error()
		}
	case "restore":
		if w.rec.ReadOnly {
			reply.Error = "the workspace is mounted read-only"
			break
		}
		w.moveMu.Lock()
		beforeRaw, _ := w.layer.Edits()
		beforeCount := countNonRedirectEdits(w.rec.Redirects, beforeRaw)
		restored := make([]string, 0, len(req.Paths))
		for _, p := range req.Paths {
			if err := w.layer.Restore(p); err != nil {
				reply.Error = err.Error()
				break
			}
			restored = append(restored, p)
		}
		afterRaw, _ := w.layer.Edits()
		afterCount := countNonRedirectEdits(w.rec.Redirects, afterRaw)
		if beforeCount > afterCount {
			reply.Changed = beforeCount - afterCount
		}
		w.moveMu.Unlock()
		if len(restored) > 0 {
			w.invalidatePaths(restored)
			if w.hasRedirects() {
				w.applyAllRedirects()
			}
		}
	case "redirect_apply":
		if w.rec.ReadOnly {
			reply.Error = "the workspace is mounted read-only"
			break
		}
		if err := w.handleRedirectApply(req, &reply); err != nil {
			reply.Error = err.Error()
		}
	case "redirect_remove":
		if w.rec.ReadOnly {
			reply.Error = "the workspace is mounted read-only"
			break
		}
		if err := w.handleRedirectRemove(req, &reply); err != nil {
			reply.Error = err.Error()
		}
	case "redirect_list":
		reply.Redirects = w.listRedirects()
	case "top":
		var extraStats []ProcessAccessStat
		var extraInFlight []InFlightOp
		if provider := w.externalStatsProvider(); provider != nil {
			extraStats = provider.ProcessAccessStats()
			extraInFlight = provider.InFlightOps()
		}
		if w.fetcher != nil {
			if tracker := w.fetcher.AccessTracker(); tracker != nil {
				reply.Processes, reply.InFlight = tracker.SnapshotMerged(extraStats, extraInFlight)
				break
			}
		}
		if len(extraStats) > 0 || len(extraInFlight) > 0 {
			reply.Processes = MergeProcessStats(nil, extraStats)
			reply.InFlight = extraInFlight
		}
	case "changes":
		log, ok := w.changesSince(req.Since)
		if !ok {
			reply.Error = "change journal is not available for this workspace"
			break
		}
		reply.CurrentSeq = log.CurrentSeq
		reply.Truncated = log.Truncated
		if w.rec.IsFlat() && len(log.Events) > 0 {
			evs := make([]ChangeEvent, len(log.Events))
			for i, ev := range log.Events {
				if ev.Path != "" {
					ev.Path = w.rec.VFSToGlobalPath(ev.Path)
				}
				if ev.OldPath != "" {
					ev.OldPath = w.rec.VFSToGlobalPath(ev.OldPath)
				}
				evs[i] = ev
			}
			reply.Events = evs
		} else {
			reply.Events = log.Events
		}
	case "invalidate":
		paths := w.mapControlPathsToVFS(req.Paths)
		if len(paths) > 0 {
			w.invalidatePaths(paths)
			reply.Changed = len(paths)
		}
	case "unmount":
		go w.Unmount()
	}
	return reply
}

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
	"sort"
	"strings"
	"sync"
	"time"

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

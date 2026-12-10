//go:build linux || darwin

package mountd

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/fusefs"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/client/nfsfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type fakeMountedFS struct {
	backend     string
	activeIno   atomic.Int32
	pruneCalls  atomic.Int32
	lastLimit   atomic.Int32
	extStats    []ProcessAccessStat
	extInFlight []InFlightOp
	unmounted   atomic.Bool
	done        chan struct{}
}

func newFakeMountedFS(backend string) *fakeMountedFS {
	return &fakeMountedFS{backend: backend, done: make(chan struct{})}
}

func (f *fakeMountedFS) Backend() string          { return f.backend }
func (f *fakeMountedFS) Stats() mountStats        { return mountStats{} }
func (f *fakeMountedFS) Invalidate(string)        {}
func (f *fakeMountedFS) InvalidatePaths([]string) {}
func (f *fakeMountedFS) Unmount() error {
	f.unmounted.Store(true)
	select {
	case <-f.done:
	default:
		close(f.done)
	}
	return nil
}
func (f *fakeMountedFS) Wait()                                   { <-f.done }
func (f *fakeMountedFS) ActiveInodes() int                       { return int(f.activeIno.Load()) }
func (f *fakeMountedFS) ProcessAccessStats() []ProcessAccessStat { return f.extStats }
func (f *fakeMountedFS) InFlightOps() []InFlightOp               { return f.extInFlight }
func (f *fakeMountedFS) PruneInodes(maxInodes int) int {
	f.pruneCalls.Add(1)
	f.lastLimit.Store(int32(maxInodes))
	cur := int(f.activeIno.Load())
	if cur <= maxInodes {
		return 0
	}
	evicted := cur - maxInodes
	f.activeIno.Store(int32(maxInodes))
	return evicted
}

func TestIntegrationBackendSelectionAndMacOSAutoFallback(t *testing.T) {
	origFUSE := mountFUSEFunc
	origNFS := mountNFSFunc
	origMacFUSE := macFUSEInstalledFunc
	origNFSAvail := nfsAvailableFunc
	origGOOS := mountGOOS
	t.Cleanup(func() {
		mountFUSEFunc = origFUSE
		mountNFSFunc = origNFS
		macFUSEInstalledFunc = origMacFUSE
		nfsAvailableFunc = origNFSAvail
		mountGOOS = origGOOS
	})

	rec := Record{ID: "0123456789abcdef", Account: "acme", Slice: "app", MountPath: "/tmp/mnt"}

	t.Run("DarwinAutoPrefersNFSEvenWhenMacFUSEInstalled", func(t *testing.T) {
		mountGOOS = func() string { return "darwin" }
		macFUSEInstalledFunc = func() bool { return true }
		nfsAvailableFunc = func() bool { return true }
		fuseCalled := false
		mountFUSEFunc = func(string, *lazyfs.FS, *Fetcher, fusefs.Options) (mountedFS, error) {
			fuseCalled = true
			return newFakeMountedFS(BackendFUSE), nil
		}
		mountNFSFunc = func(string, *lazyfs.FS, *Fetcher, nfsfs.Options) (mountedFS, error) {
			return newFakeMountedFS(BackendNFS), nil
		}
		m, err := mountWorkspaceFS(rec, nil, nil, "", false, nil)
		if err != nil {
			t.Fatalf("mountWorkspaceFS auto darwin with macFUSE installed: %v", err)
		}
		if m.Backend() != BackendNFS || fuseCalled {
			t.Fatalf("backend=%q fuseCalled=%v, want nfs/false", m.Backend(), fuseCalled)
		}
	})

	t.Run("DarwinAutoNoMacFUSEUsesNFS", func(t *testing.T) {
		mountGOOS = func() string { return "darwin" }
		macFUSEInstalledFunc = func() bool { return false }
		nfsAvailableFunc = func() bool { return true }
		fuseCalled := false
		mountFUSEFunc = func(string, *lazyfs.FS, *Fetcher, fusefs.Options) (mountedFS, error) {
			fuseCalled = true
			return nil, errors.New("fuse should not be tried")
		}
		mountNFSFunc = func(string, *lazyfs.FS, *Fetcher, nfsfs.Options) (mountedFS, error) {
			return newFakeMountedFS(BackendNFS), nil
		}
		m, err := mountWorkspaceFS(rec, nil, nil, "", false, nil)
		if err != nil {
			t.Fatalf("mountWorkspaceFS auto darwin no macFUSE: %v", err)
		}
		if m.Backend() != BackendNFS || fuseCalled {
			t.Fatalf("backend=%q fuseCalled=%v, want nfs/false", m.Backend(), fuseCalled)
		}
	})

	t.Run("DarwinAutoNFSFailureFallsBackToMacFUSEWhenInstalled", func(t *testing.T) {
		mountGOOS = func() string { return "darwin" }
		macFUSEInstalledFunc = func() bool { return true }
		nfsAvailableFunc = func() bool { return true }
		mountNFSFunc = func(string, *lazyfs.FS, *Fetcher, nfsfs.Options) (mountedFS, error) {
			return nil, nfsfs.ErrMountTimeout
		}
		mountFUSEFunc = func(string, *lazyfs.FS, *Fetcher, fusefs.Options) (mountedFS, error) {
			return newFakeMountedFS(BackendFUSE), nil
		}
		m, err := mountWorkspaceFS(rec, nil, nil, "", false, nil)
		if err != nil {
			t.Fatalf("mountWorkspaceFS fallback to macFUSE: %v", err)
		}
		if m.Backend() != BackendFUSE {
			t.Fatalf("backend = %q, want fuse", m.Backend())
		}
	})

	t.Run("DarwinAutoNFSFailureWithoutMacFUSESkipsFUSE", func(t *testing.T) {
		mountGOOS = func() string { return "darwin" }
		macFUSEInstalledFunc = func() bool { return false }
		nfsAvailableFunc = func() bool { return true }
		nfsCalls := 0
		fuseCalls := 0
		mountNFSFunc = func(string, *lazyfs.FS, *Fetcher, nfsfs.Options) (mountedFS, error) {
			nfsCalls++
			return nil, errors.New("mount_nfs failed")
		}
		mountFUSEFunc = func(string, *lazyfs.FS, *Fetcher, fusefs.Options) (mountedFS, error) {
			fuseCalls++
			return nil, errors.New("fuse should not be tried when macFUSE absent")
		}
		_, err := mountWorkspaceFS(rec, nil, nil, "", false, nil)
		if err == nil {
			t.Fatal("expected error when NFS fails without macFUSE")
		}
		if nfsCalls != 1 || fuseCalls != 0 {
			t.Fatalf("nfsCalls=%d fuseCalls=%d, want 1/0", nfsCalls, fuseCalls)
		}
		if !strings.Contains(err.Error(), "mount_nfs failed") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("DarwinAutoBothBackendsFailWhenMacFUSEInstalled", func(t *testing.T) {
		mountGOOS = func() string { return "darwin" }
		macFUSEInstalledFunc = func() bool { return true }
		nfsAvailableFunc = func() bool { return true }
		nfsCalls := 0
		fuseCalls := 0
		mountNFSFunc = func(string, *lazyfs.FS, *Fetcher, nfsfs.Options) (mountedFS, error) {
			nfsCalls++
			return nil, errors.New("nfs unavailable")
		}
		mountFUSEFunc = func(string, *lazyfs.FS, *Fetcher, fusefs.Options) (mountedFS, error) {
			fuseCalls++
			return nil, errors.New("macFUSE not approved")
		}
		_, err := mountWorkspaceFS(rec, nil, nil, "", false, nil)
		if err == nil {
			t.Fatal("expected error when both NFS and FUSE fail")
		}
		if nfsCalls != 1 {
			t.Fatalf("mountNFSFunc called %d times, want exactly 1", nfsCalls)
		}
		if fuseCalls != 1 {
			t.Fatalf("mountFUSEFunc called %d times, want exactly 1", fuseCalls)
		}
		if !strings.Contains(err.Error(), "nfs unavailable") || !strings.Contains(err.Error(), "macFUSE not approved") {
			t.Fatalf("combined error missing backend causes: %v", err)
		}
	})

	t.Run("DarwinAutoNFSUnavailableUsesFUSE", func(t *testing.T) {
		mountGOOS = func() string { return "darwin" }
		macFUSEInstalledFunc = func() bool { return true }
		nfsAvailableFunc = func() bool { return false }
		mountNFSFunc = func(string, *lazyfs.FS, *Fetcher, nfsfs.Options) (mountedFS, error) {
			return nil, errors.New("nfs should not be called when unavailable")
		}
		mountFUSEFunc = func(string, *lazyfs.FS, *Fetcher, fusefs.Options) (mountedFS, error) {
			return newFakeMountedFS(BackendFUSE), nil
		}
		m, err := mountWorkspaceFS(rec, nil, nil, "", false, nil)
		if err != nil {
			t.Fatalf("mountWorkspaceFS darwin nfs unavailable: %v", err)
		}
		if m.Backend() != BackendFUSE {
			t.Fatalf("backend = %q, want fuse", m.Backend())
		}
	})

	t.Run("LinuxAutoUsesFUSE", func(t *testing.T) {
		mountGOOS = func() string { return "linux" }
		mountFUSEFunc = func(string, *lazyfs.FS, *Fetcher, fusefs.Options) (mountedFS, error) {
			return newFakeMountedFS(BackendFUSE), nil
		}
		mountNFSFunc = func(string, *lazyfs.FS, *Fetcher, nfsfs.Options) (mountedFS, error) {
			return nil, errors.New("nfs should not be called on linux auto")
		}
		m, err := mountWorkspaceFS(rec, nil, nil, "", false, nil)
		if err != nil {
			t.Fatalf("mountWorkspaceFS linux auto: %v", err)
		}
		if m.Backend() != BackendFUSE {
			t.Fatalf("backend = %q, want fuse", m.Backend())
		}
	})

	t.Run("ExplicitBackendOverridesAndValidation", func(t *testing.T) {
		mountGOOS = func() string { return "darwin" }
		macFUSEInstalledFunc = func() bool { return false }
		nfsAvailableFunc = func() bool { return true }
		mountFUSEFunc = func(string, *lazyfs.FS, *Fetcher, fusefs.Options) (mountedFS, error) {
			return newFakeMountedFS(BackendFUSE), nil
		}
		mountNFSFunc = func(string, *lazyfs.FS, *Fetcher, nfsfs.Options) (mountedFS, error) {
			return newFakeMountedFS(BackendNFS), nil
		}

		rFUSE := rec
		rFUSE.Backend = BackendFUSE
		m, err := mountWorkspaceFS(rFUSE, nil, nil, "", false, nil)
		if err != nil || m.Backend() != BackendFUSE {
			t.Fatalf("explicit fuse = %v err=%v", m, err)
		}

		rNFS := rec
		rNFS.Backend = BackendNFS
		m, err = mountWorkspaceFS(rNFS, nil, nil, "", false, nil)
		if err != nil || m.Backend() != BackendNFS {
			t.Fatalf("explicit nfs = %v err=%v", m, err)
		}

		t.Setenv("GS_MOUNT_BACKEND", "fuse")
		m, err = mountWorkspaceFS(rec, nil, nil, "", false, nil)
		if err != nil || m.Backend() != BackendFUSE {
			t.Fatalf("env GS_MOUNT_BACKEND=fuse = %v err=%v", m, err)
		}

		t.Setenv("GS_MOUNT_BACKEND", "nfs")
		m, err = mountWorkspaceFS(rec, nil, nil, "", false, nil)
		if err != nil || m.Backend() != BackendNFS {
			t.Fatalf("env GS_MOUNT_BACKEND=nfs = %v err=%v", m, err)
		}

		rBad := rec
		rBad.Backend = "bogus"
		if _, err := mountWorkspaceFS(rBad, nil, nil, "", false, nil); err == nil {
			t.Fatal("expected error for invalid backend")
		}
	})
}

func TestIntegrationFuseCallerPIDFlowsIntoFetcherReadAheadAndTop(t *testing.T) {
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("fetched-body")
	tmpCache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	obj, err := tmpCache.PutBytes(payload)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := lazyfs.NewManifest("commit-pid", []lazyfs.BaseEntry{
		{Path: "/a.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(payload)), ContentHash: obj.ContentHash},
	})
	if err != nil {
		t.Fatal(err)
	}

	fetcher := NewFetcher(nil, nil, cache, manifest, func(ctx context.Context, commitID string, entries []lazyfs.BaseEntry) (int, int64, error) {
		if _, err := cache.PutBytes(payload); err != nil {
			return 0, 0, err
		}
		return 1, int64(len(payload)), nil
	})
	// Wire the exact production defaultContextPID extractor (fusefs.CallerPID -> mountd.CallerPID).
	fetcher.SetContextPIDFunc(defaultContextPID)

	// Pass PID via fusefs.WithCallerPID (the exact context helper used by fusefs handlers).
	const callerPID uint32 = 4242
	fuseCtx := fusefs.WithCallerPID(context.Background(), callerPID)
	attr, ok := manifest.Lookup("/a.txt")
	if !ok {
		t.Fatal("missing /a.txt in manifest")
	}
	_, fetched, err := fetcher.Fetch(fuseCtx, "/a.txt", lazyfs.Attr{
		Kind:        attr.Kind,
		Mode:        attr.Mode,
		Size:        attr.Size,
		ContentHash: attr.ContentHash,
	})
	if err != nil || !fetched {
		t.Fatalf("Fetch with fusefs.WithCallerPID = fetched=%v err=%v", fetched, err)
	}

	// Simulate FUSE-layer process stats & in-flight ops exposed via mountedFS (same interface as fuseMountedAdapter).
	now := time.Now().UTC()
	fakeMount := newFakeMountedFS(BackendFUSE)
	fakeMount.extStats = []ProcessAccessStat{
		{PID: callerPID, Opens: 7, Reads: 12, Writes: 3, Lookups: 19, LastPath: "/a.txt", LastSeen: now},
	}
	fakeMount.extInFlight = []InFlightOp{
		{ID: 99, PID: callerPID, Op: "read", Path: "/a.txt", StartedAt: now.Add(-50 * time.Millisecond), DurationMs: 50},
	}

	w := &AttachedWorkspace{
		rec:       Record{ID: "0123456789abcdef", Account: "acme", Slice: "app", BaseCommit: "commit-pid"},
		fetcher:   fetcher,
		mounted:   fakeMount,
		mountedAt: now,
	}

	rep := w.Handle(ControlRequest{Op: "top"})
	if rep.Error != "" {
		t.Fatalf("Op:top error: %s", rep.Error)
	}
	if rep.Backend != BackendFUSE {
		t.Fatalf("reply.Backend = %q, want fuse", rep.Backend)
	}
	var got *ProcessAccessStat
	for i := range rep.Processes {
		if rep.Processes[i].PID == callerPID {
			got = &rep.Processes[i]
			break
		}
	}
	if got == nil {
		t.Fatalf("missing PID %d in top reply: %+v", callerPID, rep.Processes)
	}
	if got.Fetches != 1 || got.FetchedBytes != int64(len(payload)) {
		t.Fatalf("fetcher stats not attributed to fusefs PID %d: %+v", callerPID, *got)
	}
	if got.Opens < 7 || got.Reads != 12 || got.Writes != 3 || got.Lookups != 19 {
		t.Fatalf("external fusefs stats not merged into top reply: %+v", *got)
	}
	if len(rep.InFlight) != 1 || rep.InFlight[0].PID != callerPID || rep.InFlight[0].Op != "read" {
		t.Fatalf("external fusefs in-flight ops not merged into top reply: %+v", rep.InFlight)
	}
}

func TestIntegrationSupervisorInodeMemoryGCLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sup := NewSupervisor(ctx, Env{MountsRoot: t.TempDir(), RuntimeDir: shortTempDir(t, "gsrun-")}, io.Discard)
	sup.gcInterval = 15 * time.Millisecond
	sup.maxInodes = 5

	fake := newFakeMountedFS(BackendFUSE)
	fake.activeIno.Store(14)

	sup.mu.Lock()
	sup.workspaces["0123456789abcdef"] = &AttachedWorkspace{
		rec:     Record{ID: "0123456789abcdef", MountPath: "/tmp/mnt"},
		mounted: fake,
	}
	sup.mu.Unlock()

	stop := make(chan struct{})
	defer close(stop)
	sup.startInodeGCLoop(ctx, stop)

	deadline := time.Now().Add(2 * time.Second)
	for fake.pruneCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if fake.pruneCalls.Load() == 0 {
		t.Fatal("periodic inode GC loop never invoked PruneInodes")
	}
	if got := fake.lastLimit.Load(); got != 5 {
		t.Fatalf("PruneInodes limit = %d, want 5", got)
	}
	if got := fake.ActiveInodes(); got != 5 {
		t.Fatalf("ActiveInodes after GC = %d, want 5", got)
	}
}

func TestIntegrationRealLazyFSChangesSinceThroughMountdControl(t *testing.T) {
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := lazyfs.NewManifest("commit-chg", nil)
	if err != nil {
		t.Fatal(err)
	}
	layer, err := lazyfs.Open(t.TempDir(), manifest, CacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer layer.Close()

	w := &AttachedWorkspace{
		rec:       Record{ID: "0123456789abcdef", Account: "acme", Slice: "app", BaseCommit: "commit-chg"},
		layer:     layer,
		mountedAt: time.Now().UTC(),
	}

	seq0 := layer.JournalSeq()
	if _, err := layer.CreateEmptyWritable(context.Background(), "/hello.txt", lazyfs.ModeFile, true, true); err != nil {
		t.Fatal(err)
	}
	layer.RecordWrite("/hello.txt")
	if err := layer.Rename("/hello.txt", "/world.txt"); err != nil {
		t.Fatal(err)
	}

	rep := w.Handle(ControlRequest{Op: "changes", Since: seq0})
	if rep.Error != "" {
		t.Fatalf("Op:changes error: %s", rep.Error)
	}
	if rep.CurrentSeq <= seq0 || len(rep.Events) < 3 {
		t.Fatalf("unexpected changes reply: seq=%d events=%+v", rep.CurrentSeq, rep.Events)
	}
	var ops []string
	for _, ev := range rep.Events {
		ops = append(ops, ev.Op+":"+ev.Path)
	}
	joined := strings.Join(ops, ",")
	for _, want := range []string{"create:/hello.txt", "write:/hello.txt", "rename:/world.txt"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("changes events %q missing %q", joined, want)
		}
	}

	// Incremental cursor strictly after CurrentSeq returns 0 events.
	rep2 := w.Handle(ControlRequest{Op: "changes", Since: rep.CurrentSeq})
	if rep2.Error != "" || len(rep2.Events) != 0 || rep2.CurrentSeq != rep.CurrentSeq {
		t.Fatalf("incremental changes reply = %+v, want empty at seq %d", rep2, rep.CurrentSeq)
	}
}

type integrationFakeDirLister struct {
	mu    sync.Mutex
	calls map[string]int
	dirs  map[string][]*corev1.TreeEntry
}

func (f *integrationFakeDirLister) ListDirectory(_ context.Context, req *corev1.ListDirectoryRequest, _ ...grpc.CallOption) (*corev1.ListDirectoryResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	p := req.GetPath()
	f.calls[p]++
	return &corev1.ListDirectoryResponse{Entries: f.dirs[p]}, nil
}

func TestIntegrationLazyManifestWithRPCTreeLoaderEndToEnd(t *testing.T) {
	mountsRoot := t.TempDir()
	cacheDir := t.TempDir()
	id := "abcdef0123456789"
	if err := os.MkdirAll(StateDir(mountsRoot, id), 0o700); err != nil {
		t.Fatal(err)
	}

	lister := &integrationFakeDirLister{
		dirs: map[string][]*corev1.TreeEntry{
			"/": {
				{Path: "/pkg", Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY, Mode: lazyfs.ModeDir},
				{Path: "/README.md", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: lazyfs.ModeFile, Size: 5, ContentHash: "sha256:aaa"},
			},
			"/pkg": {
				{Path: "/pkg/sub", Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY, Mode: lazyfs.ModeDir},
			},
			"/pkg/sub": {
				{Path: "/pkg/sub/main.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: lazyfs.ModeFile, Size: 12, ContentHash: "sha256:bbb"},
			},
		},
	}
	loader := NewRPCTreeLoader(lister, &corev1.SliceRef{Account: "acme", Slice: "repo"})

	env := Env{
		MountsRoot: mountsRoot,
		RuntimeDir: shortTempDir(t, "gsrun-"),
		ObjectCache: func() (*clientcache.ObjectCache, error) {
			return clientcache.New(cacheDir)
		},
		TreeLoader: loader,
	}
	rec := Record{
		ID:         id,
		Account:    "acme",
		Slice:      "repo",
		MountPath:  filepath.Join(t.TempDir(), "mnt"),
		BaseCommit: "commit-lazy-1",
		LazyTree:   true,
	}

	// Open with NO manifest file on disk: must fetch only "/" via RPCTreeLoader!
	w, manifest, _, err := env.openWorkspaceLayers(context.Background(), rec, func(string, ...any) {})
	if err != nil {
		t.Fatalf("openWorkspaceLayers lazy tree: %v", err)
	}
	defer w.Close()

	lister.mu.Lock()
	if lister.calls["/"] != 1 || lister.calls["/pkg"] != 0 || lister.calls["/pkg/sub"] != 0 {
		t.Fatalf("unexpected initial ListDirectory calls: %+v", lister.calls)
	}
	lister.mu.Unlock()

	// Accessing deep file triggers lazy loading of /pkg and /pkg/sub on demand.
	attr, err := w.layer.Stat("/pkg/sub/main.go")
	if err != nil || attr.ContentHash != "sha256:bbb" {
		t.Fatalf("Stat(/pkg/sub/main.go) = %+v err=%v", attr, err)
	}
	lister.mu.Lock()
	if lister.calls["/pkg"] != 1 || lister.calls["/pkg/sub"] != 1 {
		t.Fatalf("expected on-demand ListDirectory for /pkg and /pkg/sub, got %+v", lister.calls)
	}
	lister.mu.Unlock()

	// EvictDir reclaims cached subtree and reloads cleanly on next access.
	if evicted := manifest.EvictDir("/pkg"); evicted == 0 {
		t.Fatal("expected EvictDir(/pkg) > 0")
	}
	if _, err := w.layer.Stat("/pkg/sub/main.go"); err != nil {
		t.Fatalf("Stat after EvictDir failed: %v", err)
	}
	lister.mu.Lock()
	if lister.calls["/pkg"] != 2 || lister.calls["/pkg/sub"] != 2 {
		t.Fatalf("expected reload after EvictDir, got %+v", lister.calls)
	}
	lister.mu.Unlock()
}

func TestIntegrationLazyManifestOverFlatOnDiskManifest(t *testing.T) {
	mountsRoot := t.TempDir()
	cacheDir := t.TempDir()
	id := "fedcba0123456789"
	if err := os.MkdirAll(StateDir(mountsRoot, id), 0o700); err != nil {
		t.Fatal(err)
	}
	// Write a standard flat file-only on-disk manifest (no explicit KindDir entries).
	if err := WriteManifest(ManifestPath(mountsRoot, id, "commit-flat-1"), []lazyfs.BaseEntry{
		{Path: "/pkg/sub/main.go", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 12, ContentHash: "sha256:bbb"},
		{Path: "/README.md", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 5, ContentHash: "sha256:aaa"},
	}); err != nil {
		t.Fatal(err)
	}

	lister := &integrationFakeDirLister{
		dirs: map[string][]*corev1.TreeEntry{
			"/pkg": {
				{Path: "/pkg/sub", Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY, Mode: lazyfs.ModeDir},
			},
			"/pkg/sub": {
				{Path: "/pkg/sub/main.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: lazyfs.ModeFile, Size: 12, ContentHash: "sha256:bbb"},
			},
		},
	}
	loader := NewRPCTreeLoader(lister, &corev1.SliceRef{Account: "acme", Slice: "repo"})
	env := Env{
		MountsRoot: mountsRoot,
		RuntimeDir: shortTempDir(t, "gsrun-"),
		ObjectCache: func() (*clientcache.ObjectCache, error) {
			return clientcache.New(cacheDir)
		},
		TreeLoader: loader,
	}
	rec := Record{
		ID:         id,
		Account:    "acme",
		Slice:      "repo",
		MountPath:  filepath.Join(t.TempDir(), "mnt"),
		BaseCommit: "commit-flat-1",
		LazyTree:   true,
	}

	w, _, _, err := env.openWorkspaceLayers(context.Background(), rec, func(string, ...any) {})
	if err != nil {
		t.Fatalf("openWorkspaceLayers flat lazy tree: %v", err)
	}
	defer w.Close()

	entries, err := w.layer.ReadDir("/")
	if err != nil {
		t.Fatalf("ReadDir(/): %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name)
	}
	if strings.Join(names, ",") != "README.md,pkg" {
		t.Fatalf("ReadDir(/) = %v, want [README.md pkg]", names)
	}

	// Root directory was synthesized from the on-disk flat manifest; ListDirectory("/") must NOT be needed.
	lister.mu.Lock()
	if lister.calls["/"] != 0 || lister.calls["/pkg"] != 0 || lister.calls["/pkg/sub"] != 0 {
		t.Fatalf("unexpected eager ListDirectory calls: %+v", lister.calls)
	}
	lister.mu.Unlock()

	// Statting nested path lazy-loads /pkg and /pkg/sub on demand.
	attr, err := w.layer.Stat("/pkg/sub/main.go")
	if err != nil || attr.ContentHash != "sha256:bbb" {
		t.Fatalf("Stat(/pkg/sub/main.go) = %+v err=%v", attr, err)
	}
	lister.mu.Lock()
	if lister.calls["/"] != 0 || lister.calls["/pkg"] != 1 || lister.calls["/pkg/sub"] != 1 {
		t.Fatalf("expected lazy loads only for /pkg and /pkg/sub, got %+v", lister.calls)
	}
	lister.mu.Unlock()
}

func TestIntegrationDefaultTakeoverProviderUnsupportedGuards(t *testing.T) {
	prov := defaultTakeoverProvider{}

	// NFS-backed workspace cleanly reports ErrTakeoverUnsupported on Export.
	nfsWS := &AttachedWorkspace{mounted: newFakeMountedFS(BackendNFS)}
	if _, err := prov.Export(nfsWS); !errors.Is(err, ErrTakeoverUnsupported) {
		t.Fatalf("Export(nfs) = %v, want ErrTakeoverUnsupported", err)
	}

	// Adopt rejects non-FUSE backend or missing FD without leaking descriptors.
	if _, err := prov.Adopt(context.Background(), Env{}, TakeoverWorkspaceMeta{Backend: BackendNFS, HasFD: true}, 0, nil); !errors.Is(err, ErrTakeoverUnsupported) {
		t.Fatalf("Adopt(nfs) = %v, want ErrTakeoverUnsupported", err)
	}
	if _, err := prov.Adopt(context.Background(), Env{}, TakeoverWorkspaceMeta{Backend: BackendFUSE, HasFD: false}, -1, nil); !errors.Is(err, ErrTakeoverUnsupported) {
		t.Fatalf("Adopt(no fd) = %v, want ErrTakeoverUnsupported", err)
	}
}

func TestIntegrationLiveNFSBackendEndToEndAttachAndControl(t *testing.T) {
	if runtime.GOOS != "darwin" || !nfsfs.Available() {
		t.Skip("live unprivileged loopback NFSv3 mount test runs on macOS with mount_nfs")
	}
	mountsRoot := t.TempDir()
	cacheDir := t.TempDir()
	cache, err := clientcache.New(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	baseBytes := []byte("hello from lazy nfs mount\n")
	obj, err := cache.PutBytes(baseBytes)
	if err != nil {
		t.Fatal(err)
	}
	id := "0123456789fedcba"
	mountDir := filepath.Join(t.TempDir(), "mnt")
	if err := os.MkdirAll(mountDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(StateDir(mountsRoot, id), 0o700); err != nil {
		t.Fatal(err)
	}
	entries := []lazyfs.BaseEntry{
		{Path: "/readme.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(baseBytes)), ContentHash: obj.ContentHash},
	}
	if err := WriteManifest(ManifestPath(mountsRoot, id, "commit-nfs-1"), entries); err != nil {
		t.Fatal(err)
	}
	rec := Record{
		ID:         id,
		Account:    "acme",
		Slice:      "nfs-e2e",
		MountPath:  mountDir,
		BaseCommit: "commit-nfs-1",
		Backend:    BackendNFS,
	}
	if err := WriteRecord(mountsRoot, rec); err != nil {
		t.Fatal(err)
	}

	env := Env{
		MountsRoot: mountsRoot,
		RuntimeDir: shortTempDir(t, "gsrun-"),
		ObjectCache: func() (*clientcache.ObjectCache, error) {
			return clientcache.New(cacheDir)
		},
		DialLazy: func(string, bool) (*grpc.ClientConn, error) { return nil, nil },
	}
	w, err := env.AttachWorkspace(context.Background(), rec, false, func(string, ...any) {})
	if err != nil {
		if strings.Contains(err.Error(), "Operation not permitted") || strings.Contains(err.Error(), "Permission denied") {
			t.Skipf("unprivileged mount_nfs not permitted in this environment: %v", err)
		}
		t.Fatalf("AttachWorkspace(nfs): %v", err)
	}
	defer func() {
		w.Unmount()
		w.Wait()
		w.Close()
	}()

	// Verify base file read through live kernel NFSv3 mount.
	got, err := os.ReadFile(filepath.Join(mountDir, "readme.txt"))
	if err != nil || string(got) != string(baseBytes) {
		t.Fatalf("ReadFile(readme.txt) = %q err=%v, want %q", got, err, baseBytes)
	}

	// Verify local write triggers lazyfs change journal visible via Op:"changes".
	seqBefore := w.layer.JournalSeq()
	if err := os.WriteFile(filepath.Join(mountDir, "local.txt"), []byte("local-edit\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(local.txt): %v", err)
	}

	stRep := w.Handle(ControlRequest{Op: "status"})
	if stRep.Error != "" || stRep.Backend != BackendNFS {
		t.Fatalf("status reply = %+v, want backend=nfs", stRep)
	}
	chgRep := w.Handle(ControlRequest{Op: "changes", Since: seqBefore})
	if chgRep.Error != "" || len(chgRep.Events) == 0 {
		t.Fatalf("changes reply after NFS write = %+v, want non-empty events", chgRep)
	}
	foundWrite := false
	for _, ev := range chgRep.Events {
		if (ev.Op == "create" || ev.Op == "write") && ev.Path == "/local.txt" {
			foundWrite = true
			break
		}
	}
	if !foundWrite {
		t.Fatalf("expected /local.txt create/write in changes, got %+v", chgRep.Events)
	}
}

func TestDefaultNFSAvailableCachesOnceAndNFSAdapterInodePruner(t *testing.T) {
	origProbe := nfsAvailableProbe
	origCached := nfsAvailableCached
	nfsAvailableOnce = sync.Once{}
	t.Cleanup(func() {
		nfsAvailableProbe = origProbe
		nfsAvailableCached = origCached
		nfsAvailableOnce = sync.Once{}
	})

	var calls atomic.Int32
	nfsAvailableProbe = func() bool {
		calls.Add(1)
		return true
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !defaultNFSAvailable() {
				t.Errorf("defaultNFSAvailable() = false, want true")
			}
		}()
	}
	wg.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("nfsAvailableProbe called %d times, want 1", got)
	}

	var nilAdapter *nfsMountedAdapter
	if nilAdapter.ActiveInodes() != 0 || nilAdapter.PruneInodes(10) != 0 {
		t.Fatalf("nil nfsMountedAdapter inodePruner methods returned non-zero")
	}
	emptyAdapter := &nfsMountedAdapter{}
	var pruner inodePruner = emptyAdapter
	if pruner.ActiveInodes() != 0 || pruner.PruneInodes(10) != 0 {
		t.Fatalf("empty nfsMountedAdapter inodePruner methods returned non-zero")
	}
}

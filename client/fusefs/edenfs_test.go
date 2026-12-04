//go:build linux || darwin

package fusefs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"gitslice.io/gitslice/client/lazyfs"
)

type spyFetcher struct {
	mu      sync.Mutex
	dir     string
	content map[string][]byte
	calls   int
	pids    []uint32
	fail    map[string]error
	blockCh chan struct{}
	entered chan struct{}
}

func (f *spyFetcher) Fetch(ctx context.Context, p string, attr lazyfs.Attr) (string, bool, error) {
	if f.entered != nil {
		select {
		case f.entered <- struct{}{}:
		default:
		}
	}
	if f.blockCh != nil {
		select {
		case <-f.blockCh:
		case <-ctx.Done():
			return "", false, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.pids = append(f.pids, CallerPID(ctx))
	if err := f.fail[p]; err != nil {
		return "", false, err
	}
	name := strings.NewReplacer(":", "_", "/", "_").Replace(attr.ContentHash)
	if name == "" {
		name = "empty"
	}
	local := filepath.Join(f.dir, name)
	if _, err := os.Stat(local); err == nil {
		return local, false, nil
	}
	data := f.content[attr.ContentHash]
	if err := os.WriteFile(local, data, 0o600); err != nil {
		return "", false, err
	}
	return local, true, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func makeUnitMount(t *testing.T, entries []lazyfs.BaseEntry, fetcher Fetcher, opts Options) (*Mounted, *lazyfs.FS, fuse.RawFileSystem) {
	t.Helper()
	base, err := lazyfs.NewManifest("c1", entries)
	if err != nil {
		t.Fatal(err)
	}
	layer, err := lazyfs.Open(t.TempDir(), base, unitMemContent{}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = layer.Close() })

	m, err := newMountState(layer, fetcher, opts)
	if err != nil {
		t.Fatal(err)
	}
	root := &node{m: m}
	rawFS := gofs.NewNodeFS(root, buildGoFSOptions(opts))
	mounted := &Mounted{m: m, root: root}
	mounted.bindLifecycle()
	t.Cleanup(func() { mounted.stopBackground() })
	return mounted, layer, rawFS
}

func TestAsyncInvalidationNonBlockingCoalescingAndFlushCancel(t *testing.T) {
	ctx := context.Background()
	m, err := newMountState(nil, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	rootNode := &node{m: m}
	_ = gofs.NewNodeFS(rootNode, &gofs.Options{})

	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		ch := rootNode.NewPersistentInode(ctx, &node{m: m}, gofs.StableAttr{Mode: syscall.S_IFREG, Ino: inodeFor("/" + name)})
		rootNode.AddChild(name, ch, false)
	}

	firstEntered := make(chan struct{}, 1)
	release := make(chan struct{})
	var (
		mu      sync.Mutex
		entries []string
	)
	mounted := &Mounted{
		m:    m,
		root: rootNode,
		onNotifyEntry: func(parent *gofs.Inode, name string) {
			select {
			case firstEntered <- struct{}{}:
			default:
			}
			<-release
			mu.Lock()
			entries = append(entries, "/"+name)
			mu.Unlock()
		},
		onNotifyContent: func(child *gofs.Inode) {},
	}
	mounted.bindLifecycle()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		mounted.stopBackground()
	})

	// Enqueue first item and wait for the worker to block inside onNotifyEntry.
	mounted.Invalidate("/a.txt")
	select {
	case <-firstEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not start invalidation")
	}

	// Subsequent invalidations must return immediately without blocking on the
	// stalled kernel callback, and duplicate paths must coalesce.
	start := time.Now()
	mounted.InvalidatePaths([]string{"/b.txt", "/b.txt", "/c.txt", "/b.txt"})
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("InvalidatePaths blocked for %s", elapsed)
	}

	// FlushInvalidations must respect context cancellation while blocked.
	shortCtx, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancel()
	if err := mounted.FlushInvalidations(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("FlushInvalidations(shortCtx) = %v, want DeadlineExceeded", err)
	}

	// Unblock worker and flush cleanly.
	close(release)
	if err := mounted.FlushInvalidations(ctx); err != nil {
		t.Fatalf("FlushInvalidations: %v", err)
	}

	mu.Lock()
	got := append([]string(nil), entries...)
	mu.Unlock()
	if len(got) != 3 || !slices.Contains(got, "/a.txt") || !slices.Contains(got, "/b.txt") || !slices.Contains(got, "/c.txt") {
		t.Fatalf("coalesced entries = %v, want [/a.txt /b.txt /c.txt] once each", got)
	}
}

func TestAsyncInvalidationQueueOverflowFallsBackToRoot(t *testing.T) {
	ctx := context.Background()
	m, err := newMountState(nil, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	rootNode := &node{m: m}
	_ = gofs.NewNodeFS(rootNode, &gofs.Options{})

	for _, name := range []string{"f1", "f2", "f3", "f4", "untouched"} {
		ch := rootNode.NewPersistentInode(ctx, &node{m: m}, gofs.StableAttr{Mode: syscall.S_IFREG, Ino: inodeFor("/" + name)})
		rootNode.AddChild(name, ch, false)
	}
	gsNode := rootNode.NewPersistentInode(ctx, &node{m: m}, gofs.StableAttr{Mode: syscall.S_IFDIR, Ino: 999999})
	rootNode.AddChild(gsName, gsNode, false)

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var (
		mu      sync.Mutex
		entries []string
	)
	mounted := &Mounted{
		m:          m,
		root:       rootNode,
		invalLimit: 2,
		onNotifyEntry: func(parent *gofs.Inode, name string) {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			mu.Lock()
			entries = append(entries, "/"+name)
			mu.Unlock()
		},
		onNotifyContent: func(child *gofs.Inode) {},
	}
	mounted.bindLifecycle()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		mounted.stopBackground()
	})

	// Block worker on first path, then enqueue more than invalLimit (2) distinct paths.
	mounted.Invalidate("/f1")
	<-entered
	mounted.InvalidatePaths([]string{"/f2", "/f3", "/f4"})
	close(release)

	if err := mounted.FlushInvalidations(ctx); err != nil {
		t.Fatalf("FlushInvalidations: %v", err)
	}

	mu.Lock()
	got := append([]string(nil), entries...)
	mu.Unlock()
	// Overflow must trigger full root invalidation (hitting "untouched" too),
	// while still skipping "/.gs".
	if !slices.Contains(got, "/untouched") {
		t.Fatalf("overflow did not fall back to full root invalidation: got %v", got)
	}
	if slices.Contains(got, "/.gs") {
		t.Fatalf("full root invalidation unexpectedly invalidated /.gs: %v", got)
	}
}

func TestAsyncInvalidationNegativeAncestorAndCleanShutdown(t *testing.T) {
	ctx := context.Background()
	m, err := newMountState(nil, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	rootNode := &node{m: m}
	_ = gofs.NewNodeFS(rootNode, &gofs.Options{})

	var (
		mu      sync.Mutex
		entries []string
	)
	mounted := &Mounted{
		m:    m,
		root: rootNode,
		onNotifyEntry: func(parent *gofs.Inode, name string) {
			mu.Lock()
			entries = append(entries, "/"+name)
			mu.Unlock()
		},
		onNotifyContent: func(child *gofs.Inode) {},
	}
	mounted.bindLifecycle()

	mounted.Invalidate("/newdir/sub/file.txt")
	if err := mounted.FlushInvalidations(ctx); err != nil {
		t.Fatalf("FlushInvalidations: %v", err)
	}
	mu.Lock()
	got := append([]string(nil), entries...)
	mu.Unlock()
	if !slices.Contains(got, "/newdir") {
		t.Fatalf("missing negative ancestor eviction for /newdir: got %v", got)
	}

	// Simulating root OnForget (unmount) must shut down the worker cleanly and
	// leave subsequent calls non-blocking.
	rootNode.OnForget()
	mounted.Invalidate("/after-shutdown")
	if err := mounted.FlushInvalidations(ctx); err != nil {
		t.Fatalf("FlushInvalidations after shutdown: %v", err)
	}
}

func TestBuildGoFSOptionsDefaultsAndOverrides(t *testing.T) {
	def := buildGoFSOptions(Options{FsName: "gitslice:a/b"})
	if def.EntryTimeout == nil || *def.EntryTimeout != DefaultEntryTimeout {
		t.Fatalf("EntryTimeout = %v, want %v", def.EntryTimeout, DefaultEntryTimeout)
	}
	if def.AttrTimeout == nil || *def.AttrTimeout != DefaultAttrTimeout {
		t.Fatalf("AttrTimeout = %v, want %v", def.AttrTimeout, DefaultAttrTimeout)
	}
	if def.NegativeTimeout == nil || *def.NegativeTimeout != DefaultNegativeTimeout {
		t.Fatalf("NegativeTimeout = %v, want %v", def.NegativeTimeout, DefaultNegativeTimeout)
	}
	if def.MaxBackground != DefaultMaxBackground || def.CongestionThreshold != DefaultCongestionThreshold {
		t.Fatalf("queue tuning = (%d, %d), want (%d, %d)", def.MaxBackground, def.CongestionThreshold, DefaultMaxBackground, DefaultCongestionThreshold)
	}
	if def.MaxWrite != DefaultMaxWrite {
		t.Fatalf("MaxWrite = %d, want %d", def.MaxWrite, DefaultMaxWrite)
	}
	if !def.ExplicitDataCacheControl || !def.EnableSymlinkCaching {
		t.Fatalf("flags: ExplicitDataCacheControl=%v EnableSymlinkCaching=%v, want both true", def.ExplicitDataCacheControl, def.EnableSymlinkCaching)
	}

	custom := buildGoFSOptions(Options{
		EntryTimeout:        5 * time.Second,
		AttrTimeout:         -1, // explicitly disabled -> 0s
		NegativeTimeout:     10 * time.Second,
		MaxBackground:       128,
		MaxWrite:            256 * 1024,
		ReadOnly:            true,
		DisableSymlinkCache: true,
	})
	if *custom.EntryTimeout != 5*time.Second || *custom.AttrTimeout != 0 || *custom.NegativeTimeout != 10*time.Second {
		t.Fatalf("custom TTLs = (%v, %v, %v)", *custom.EntryTimeout, *custom.AttrTimeout, *custom.NegativeTimeout)
	}
	if custom.MaxBackground != 128 || custom.CongestionThreshold != 96 {
		t.Fatalf("custom queue tuning = (%d, %d), want (128, 96)", custom.MaxBackground, custom.CongestionThreshold)
	}
	if custom.MaxWrite != 256*1024 || custom.EnableSymlinkCaching {
		t.Fatalf("custom MaxWrite=%d EnableSymlinkCaching=%v", custom.MaxWrite, custom.EnableSymlinkCaching)
	}
	if !slices.Contains(custom.Options, "ro") {
		t.Fatalf("ReadOnly did not add ro mount option: %v", custom.Options)
	}

	// CongestionThreshold higher than MaxBackground clamps cleanly.
	clamped := buildGoFSOptions(Options{MaxBackground: 16, CongestionThreshold: 100})
	if clamped.CongestionThreshold != 16 {
		t.Fatalf("clamped CongestionThreshold = %d, want 16", clamped.CongestionThreshold)
	}

	// Verify platformDirOpenFlags gating.
	if runtime.GOOS == "linux" {
		if got := platformDirOpenFlags(Options{}); got&fuse.FOPEN_CACHE_DIR == 0 {
			t.Fatalf("linux platformDirOpenFlags = %#x, want FOPEN_CACHE_DIR", got)
		}
		if got := platformDirOpenFlags(Options{DisableDirCache: true}); got != 0 {
			t.Fatalf("linux DisableDirCache flags = %#x, want 0", got)
		}
	} else {
		if got := platformDirOpenFlags(Options{}); got != 0 {
			t.Fatalf("darwin platformDirOpenFlags = %#x, want 0", got)
		}
	}
}

func TestGenerationTrackingAcrossMutationsAndInvalidate(t *testing.T) {
	ctx := context.Background()
	mounted, _, rawFS := makeUnitMount(t, []lazyfs.BaseEntry{
		{Path: "/a.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 5, ContentHash: "sha256:" + sha256Hex([]byte("hello"))},
		{Path: "/sub/child.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 3, ContentHash: "sha256:" + sha256Hex([]byte("abc"))},
	}, nil, Options{})

	var out1 fuse.EntryOut
	if st := rawFS.Lookup(nil, &fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, "a.txt", &out1); st != fuse.OK {
		t.Fatalf("Lookup(a.txt) = %v", st)
	}
	if out1.Generation == 0 {
		t.Fatalf("initial Generation = 0, want >= 1")
	}

	// Unlink + Create must bump generation so kernel cache cannot alias old inode.
	if st := rawFS.Unlink(nil, &fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, "a.txt"); st != fuse.OK {
		t.Fatalf("Unlink(a.txt) = %v", st)
	}
	var createOut fuse.CreateOut
	if st := rawFS.Create(nil, &fuse.CreateIn{
		InHeader: fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID},
		Flags:    syscall.O_RDWR | syscall.O_CREAT | syscall.O_EXCL,
		Mode:     0o644,
	}, "a.txt", &createOut); st != fuse.OK {
		t.Fatalf("Create(a.txt) = %v", st)
	}
	if createOut.Generation <= out1.Generation {
		t.Fatalf("Create Generation = %d, want > %d", createOut.Generation, out1.Generation)
	}
	rawFS.Release(nil, &fuse.ReleaseIn{InHeader: fuse.InHeader{NodeId: createOut.NodeId}, Fh: createOut.Fh})

	// Mkdir -> Rmdir -> Mkdir must bump generation.
	var mk1, mk2 fuse.EntryOut
	if st := rawFS.Mkdir(nil, &fuse.MkdirIn{InHeader: fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, Mode: 0o755}, "d", &mk1); st != fuse.OK {
		t.Fatalf("Mkdir(d) = %v", st)
	}
	if st := rawFS.Rmdir(nil, &fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, "d"); st != fuse.OK {
		t.Fatalf("Rmdir(d) = %v", st)
	}
	if st := rawFS.Mkdir(nil, &fuse.MkdirIn{InHeader: fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, Mode: 0o755}, "d", &mk2); st != fuse.OK {
		t.Fatalf("second Mkdir(d) = %v", st)
	}
	if mk2.Generation <= mk1.Generation {
		t.Fatalf("second Mkdir Generation = %d, want > %d", mk2.Generation, mk1.Generation)
	}

	// Rename must bump subtree generations for both old and new paths.
	genBeforeRename := mounted.m.genFor("/sub/child.txt", lazyfs.Attr{})
	if st := rawFS.Rename(nil, &fuse.RenameIn{InHeader: fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, Newdir: fuse.FUSE_ROOT_ID}, "sub", "sub2"); st != fuse.OK {
		t.Fatalf("Rename(sub->sub2) = %v", st)
	}
	if g := mounted.m.genFor("/sub2/child.txt", lazyfs.Attr{}); g <= genBeforeRename {
		t.Fatalf("post-rename child gen = %d, want > %d", g, genBeforeRename)
	}

	// Symlink generation populated and bumped on Unlink.
	var ln1, ln2 fuse.EntryOut
	if st := rawFS.Symlink(nil, &fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, "a.txt", "ln", &ln1); st != fuse.OK {
		t.Fatalf("Symlink = %v", st)
	}
	if st := rawFS.Unlink(nil, &fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, "ln"); st != fuse.OK {
		t.Fatalf("Unlink(ln) = %v", st)
	}
	if st := rawFS.Symlink(nil, &fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, "a.txt", "ln", &ln2); st != fuse.OK {
		t.Fatalf("second Symlink = %v", st)
	}
	if ln2.Generation <= ln1.Generation {
		t.Fatalf("second Symlink Generation = %d, want > %d", ln2.Generation, ln1.Generation)
	}

	// Invalidate must bump generation synchronously before flush, and
	// dirHandle.Lookup must return the bumped generation (not reuse stale child).
	aAttr, err := mounted.m.layer.Stat("/a.txt")
	if err != nil {
		t.Fatalf("Stat(/a.txt) = %v", err)
	}
	genBeforeInval := mounted.m.genFor("/a.txt", aAttr)
	mounted.Invalidate("/a.txt")
	genAfterInval := mounted.m.genFor("/a.txt", aAttr)
	if genAfterInval <= genBeforeInval {
		t.Fatalf("Invalidate did not bump gen: before=%d after=%d", genBeforeInval, genAfterInval)
	}
	fh, _, e := mounted.root.OpendirHandle(ctx, 0)
	if e != 0 {
		t.Fatalf("OpendirHandle = %v", e)
	}
	dh := fh.(*dirHandle)
	defer dh.Releasedir(ctx, 0)
	var dhOut fuse.EntryOut
	child, e := dh.Lookup(ctx, "a.txt", &dhOut)
	if e != 0 || child == nil {
		t.Fatalf("dirHandle.Lookup(a.txt) = %v, %v", child, e)
	}
	if child.StableAttr().Gen != genAfterInval || dhOut.Generation != genAfterInval {
		t.Fatalf("dirHandle.Lookup Gen = (%d, %d), want %d", child.StableAttr().Gen, dhOut.Generation, genAfterInval)
	}
	_ = mounted.FlushInvalidations(ctx)
}

func TestContentHashXAttrsZeroFetch(t *testing.T) {
	ctx := context.Background()
	hexDigest := sha256Hex([]byte("base-file-body"))
	rawHexDigest := sha256Hex([]byte("raw-hex-body"))
	fetcher := &spyFetcher{dir: t.TempDir(), content: map[string][]byte{}}

	mounted, layer, rawFS := makeUnitMount(t, []lazyfs.BaseEntry{
		{Path: "/prefixed.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 14, ContentHash: "sha256:" + hexDigest},
		{Path: "/rawhex.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 12, ContentHash: rawHexDigest},
		{Path: "/other.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 5, ContentHash: "blake3:123456"},
		{Path: "/dir/sub.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 3, ContentHash: "sha256:" + hexDigest},
	}, fetcher, Options{})

	if err := layer.WriteFile("/local.txt", []byte("unhashed-local"), lazyfs.ModeFile); err != nil {
		t.Fatal(err)
	}

	lookupID := func(name string) uint64 {
		var out fuse.EntryOut
		if st := rawFS.Lookup(nil, &fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, name, &out); st != fuse.OK {
			t.Fatalf("Lookup(%q) = %v", name, st)
		}
		return out.NodeId
	}

	// 1. Prefixed sha256 base file: exposes both user.gitslice.hash and user.sha256.
	prefID := lookupID("prefixed.txt")
	wantList := XAttrContentHash + "\x00" + XAttrSHA256 + "\x00"
	sz, st := rawFS.ListXAttr(nil, &fuse.InHeader{NodeId: prefID}, nil)
	if st != fuse.OK || int(sz) != len(wantList) {
		t.Fatalf("ListXAttr size = (%d, %v), want (%d, OK)", sz, st, len(wantList))
	}
	if _, st := rawFS.ListXAttr(nil, &fuse.InHeader{NodeId: prefID}, make([]byte, 4)); st != fuse.ERANGE {
		t.Fatalf("ListXAttr small buf = %v, want ERANGE", st)
	}
	buf := make([]byte, sz)
	sz, st = rawFS.ListXAttr(nil, &fuse.InHeader{NodeId: prefID}, buf)
	if st != fuse.OK || string(buf[:sz]) != wantList {
		t.Fatalf("ListXAttr = %q (%v), want %q", string(buf[:sz]), st, wantList)
	}

	// Getxattr user.gitslice.hash: size query, ERANGE, exact read.
	wantHash := "sha256:" + hexDigest
	sz, st = rawFS.GetXAttr(nil, &fuse.InHeader{NodeId: prefID}, XAttrContentHash, nil)
	if st != fuse.OK || int(sz) != len(wantHash) {
		t.Fatalf("GetXAttr(hash) size = (%d, %v)", sz, st)
	}
	if _, st := rawFS.GetXAttr(nil, &fuse.InHeader{NodeId: prefID}, XAttrContentHash, make([]byte, 2)); st != fuse.ERANGE {
		t.Fatalf("GetXAttr(hash) small buf = %v, want ERANGE", st)
	}
	vbuf := make([]byte, sz)
	sz, st = rawFS.GetXAttr(nil, &fuse.InHeader{NodeId: prefID}, XAttrContentHash, vbuf)
	if st != fuse.OK || string(vbuf[:sz]) != wantHash {
		t.Fatalf("GetXAttr(hash) = %q (%v), want %q", string(vbuf[:sz]), st, wantHash)
	}

	// Getxattr user.sha256 returns raw hex without prefix.
	vbuf = make([]byte, len(hexDigest))
	sz, st = rawFS.GetXAttr(nil, &fuse.InHeader{NodeId: prefID}, XAttrSHA256, vbuf)
	if st != fuse.OK || string(vbuf[:sz]) != hexDigest {
		t.Fatalf("GetXAttr(sha256) = %q (%v), want %q", string(vbuf[:sz]), st, hexDigest)
	}

	// Unknown xattr returns platform ENODATA/ENOATTR.
	if _, st := rawFS.GetXAttr(nil, &fuse.InHeader{NodeId: prefID}, "user.nonexistent", make([]byte, 64)); st != fuse.Status(errnoNoAttr) {
		t.Fatalf("GetXAttr(unknown) = %v, want %v", st, fuse.Status(errnoNoAttr))
	}

	// 2. Raw 64-char hex sha256 file also exposes user.sha256.
	rawID := lookupID("rawhex.txt")
	vbuf = make([]byte, len(rawHexDigest))
	sz, st = rawFS.GetXAttr(nil, &fuse.InHeader{NodeId: rawID}, XAttrSHA256, vbuf)
	if st != fuse.OK || string(vbuf[:sz]) != rawHexDigest {
		t.Fatalf("GetXAttr(rawhex sha256) = %q (%v), want %q", string(vbuf[:sz]), st, rawHexDigest)
	}

	// 3. Non-sha256 hash exposes only user.gitslice.hash.
	otherID := lookupID("other.txt")
	sz, st = rawFS.ListXAttr(nil, &fuse.InHeader{NodeId: otherID}, make([]byte, 128))
	if st != fuse.OK || int(sz) != len(XAttrContentHash)+1 {
		t.Fatalf("ListXAttr(other) = (%d, %v), want %d", sz, st, len(XAttrContentHash)+1)
	}
	if _, st := rawFS.GetXAttr(nil, &fuse.InHeader{NodeId: otherID}, XAttrSHA256, make([]byte, 64)); st != fuse.Status(errnoNoAttr) {
		t.Fatalf("GetXAttr(other sha256) = %v, want %v", st, fuse.Status(errnoNoAttr))
	}

	// 4. Directory and unhashed local file return empty list and ENODATA/ENOATTR.
	for _, id := range []uint64{fuse.FUSE_ROOT_ID, lookupID("dir"), lookupID("local.txt")} {
		if sz, st := rawFS.ListXAttr(nil, &fuse.InHeader{NodeId: id}, make([]byte, 64)); st != fuse.OK || sz != 0 {
			t.Fatalf("ListXAttr(node %d) = (%d, %v), want (0, OK)", id, sz, st)
		}
		if _, st := rawFS.GetXAttr(nil, &fuse.InHeader{NodeId: id}, XAttrContentHash, make([]byte, 64)); st != fuse.Status(errnoNoAttr) {
			t.Fatalf("GetXAttr(node %d) = %v, want %v", id, st, fuse.Status(errnoNoAttr))
		}
	}

	// 5. Setxattr and Removexattr must return ENOTSUP.
	if st := rawFS.SetXAttr(nil, &fuse.SetXAttrIn{InHeader: fuse.InHeader{NodeId: prefID}}, XAttrContentHash, []byte("x")); st != fuse.ENOTSUP {
		t.Fatalf("SetXAttr = %v, want ENOTSUP", st)
	}
	if st := rawFS.RemoveXAttr(nil, &fuse.InHeader{NodeId: prefID}, XAttrContentHash); st != fuse.ENOTSUP {
		t.Fatalf("RemoveXAttr = %v, want ENOTSUP", st)
	}

	// CRITICAL: None of these xattr calls may trigger Fetcher.Fetch!
	fetcher.mu.Lock()
	calls := fetcher.calls
	fetcher.mu.Unlock()
	if calls != 0 {
		t.Fatalf("xattr queries triggered %d Fetch calls, want 0", calls)
	}
	_ = ctx
	_ = mounted
}

func TestCallerPIDAttributionAccessTrackerAndWatchdog(t *testing.T) {
	// Context helper tests.
	if got := CallerPID(nil); got != 0 {
		t.Fatalf("CallerPID(nil) = %d, want 0", got)
	}
	if got := CallerPID(context.Background()); got != 0 {
		t.Fatalf("CallerPID(bg) = %d, want 0", got)
	}
	if got := CallerPID(WithCallerPID(context.Background(), 4242)); got != 4242 {
		t.Fatalf("CallerPID(WithCallerPID) = %d, want 4242", got)
	}
	fuseCtx := fuse.NewContext(context.Background(), &fuse.Caller{Pid: 9876})
	if got := CallerPID(fuseCtx); got != 9876 {
		t.Fatalf("CallerPID(fuse.NewContext) = %d, want 9876", got)
	}

	// Bounded LRU AccessTracker test with concurrent updates under -race.
	tracker := NewAccessTracker(8)
	for pid := uint32(1); pid <= 20; pid++ {
		tracker.RecordLookup(pid, "/p")
		time.Sleep(time.Millisecond)
	}
	snap := tracker.Snapshot()
	if len(snap) != 8 {
		t.Fatalf("bounded AccessTracker len = %d, want 8", len(snap))
	}
	// PIDs 13..20 should survive, PID 1 should be evicted.
	for _, st := range snap {
		if st.PID < 13 {
			t.Fatalf("expected PID < 13 to be evicted, found %+v", st)
		}
	}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id uint32) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				tracker.RecordRead(100+id, "/concurrent")
				tracker.RecordWrite(100+id, "/concurrent")
				_ = tracker.Snapshot()
			}
		}(uint32(g))
	}
	wg.Wait()

	// End-to-end FUSE handler PID attribution + Fetcher propagation + Stall Watchdog.
	body := []byte("hello from base")
	hash := "sha256:" + sha256Hex(body)
	slowEntered := make(chan struct{}, 1)
	slowRelease := make(chan struct{})
	fetcher := &spyFetcher{
		dir:     t.TempDir(),
		content: map[string][]byte{hash: body},
		fail:    map[string]error{"/broken.txt": errors.New("boom")},
		entered: slowEntered,
		blockCh: slowRelease,
	}

	var slowCount atomic.Int32
	slowCh := make(chan InFlightRequest, 4)
	mounted, _, rawFS := makeUnitMount(t, []lazyfs.BaseEntry{
		{Path: "/slow.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(body)), ContentHash: hash},
		{Path: "/broken.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 1, ContentHash: hash},
	}, fetcher, Options{
		SlowRequestThreshold: 25 * time.Millisecond,
		OnSlowRequest: func(req InFlightRequest) {
			slowCount.Add(1)
			slowCh <- req
		},
	})

	var slowOut fuse.EntryOut
	if st := rawFS.Lookup(nil, &fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID, Caller: fuse.Caller{Pid: 5555}}, "slow.txt", &slowOut); st != fuse.OK {
		t.Fatalf("Lookup(slow.txt) = %v", st)
	}

	openDone := make(chan fuse.OpenOut, 1)
	go func() {
		var openOut fuse.OpenOut
		st := rawFS.Open(nil, &fuse.OpenIn{
			InHeader: fuse.InHeader{NodeId: slowOut.NodeId, Caller: fuse.Caller{Pid: 5555}},
			Flags:    syscall.O_RDONLY,
		}, &openOut)
		if st != fuse.OK {
			t.Errorf("Open(slow.txt) = %v", st)
		}
		openDone <- openOut
	}()

	<-slowEntered

	// While Open is blocked inside Fetch, InFlightRequests must report it.
	inflight := mounted.InFlightRequests()
	if len(inflight) != 1 || inflight[0].Op != "open" || inflight[0].Path != "/slow.txt" || inflight[0].PID != 5555 {
		t.Fatalf("InFlightRequests = %+v, want open /slow.txt pid=5555", inflight)
	}

	// Watchdog must report the stalled request BEFORE Fetch unblocks.
	select {
	case req := <-slowCh:
		if req.Op != "open" || req.Path != "/slow.txt" || req.PID != 5555 {
			t.Fatalf("OnSlowRequest = %+v", req)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnSlowRequest did not fire for stalled request")
	}

	close(slowRelease)
	openOut := <-openDone

	// Read from the open handle under PID 5555.
	res, st := rawFS.Read(nil, &fuse.ReadIn{
		InHeader: fuse.InHeader{NodeId: slowOut.NodeId, Caller: fuse.Caller{Pid: 5555}},
		Fh:       openOut.Fh,
		Offset:   0,
		Size:     64,
	}, make([]byte, 64))
	if st != fuse.OK {
		t.Fatalf("Read = %v", st)
	}
	data, rst := res.Bytes(make([]byte, 64))
	if rst != fuse.OK || string(data) != string(body) {
		t.Fatalf("Read bytes = %q (%v)", data, rst)
	}
	rawFS.Release(nil, &fuse.ReleaseIn{InHeader: fuse.InHeader{NodeId: slowOut.NodeId}, Fh: openOut.Fh})

	// Create + Write under PID 6666.
	var createOut fuse.CreateOut
	if st := rawFS.Create(nil, &fuse.CreateIn{
		InHeader: fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID, Caller: fuse.Caller{Pid: 6666}},
		Flags:    syscall.O_RDWR | syscall.O_CREAT,
		Mode:     0o644,
	}, "written.txt", &createOut); st != fuse.OK {
		t.Fatalf("Create = %v", st)
	}
	if _, st := rawFS.Write(nil, &fuse.WriteIn{
		InHeader: fuse.InHeader{NodeId: createOut.NodeId, Caller: fuse.Caller{Pid: 6666}},
		Fh:       createOut.Fh,
	}, []byte("abc")); st != fuse.OK {
		t.Fatalf("Write = %v", st)
	}
	rawFS.Release(nil, &fuse.ReleaseIn{InHeader: fuse.InHeader{NodeId: createOut.NodeId}, Fh: createOut.Fh})

	// Failing fetch under PID 7777 must attribute error to PID 7777.
	var brokenOut fuse.EntryOut
	if st := rawFS.Lookup(nil, &fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID, Caller: fuse.Caller{Pid: 7777}}, "broken.txt", &brokenOut); st != fuse.OK {
		t.Fatalf("Lookup(broken.txt) = %v", st)
	}
	var brokenOpen fuse.OpenOut
	if st := rawFS.Open(nil, &fuse.OpenIn{
		InHeader: fuse.InHeader{NodeId: brokenOut.NodeId, Caller: fuse.Caller{Pid: 7777}},
		Flags:    syscall.O_RDONLY,
	}, &brokenOpen); st != fuse.EIO {
		t.Fatalf("Open(broken.txt) = %v, want EIO", st)
	}

	if got := slowCount.Load(); got != 1 {
		t.Fatalf("OnSlowRequest fired %d times, want 1", got)
	}
	if rem := mounted.InFlightRequests(); len(rem) != 0 {
		t.Fatalf("InFlightRequests after completion = %+v, want empty", rem)
	}

	fetcher.mu.Lock()
	gotPIDs := append([]uint32(nil), fetcher.pids...)
	fetcher.mu.Unlock()
	if !slices.Contains(gotPIDs, 5555) || !slices.Contains(gotPIDs, 7777) {
		t.Fatalf("Fetcher received PIDs = %v, want 5555 and 7777", gotPIDs)
	}

	byPID := map[uint32]ProcessStat{}
	for _, ps := range mounted.ProcessStats() {
		byPID[ps.PID] = ps
	}
	if p := byPID[5555]; p.Lookups != 1 || p.Opens != 1 || p.Fetches != 1 || p.Reads != 1 || p.LastPath != "/slow.txt" {
		t.Fatalf("PID 5555 stats = %+v", p)
	}
	if p := byPID[6666]; p.Opens != 1 || p.Writes != 1 || p.LastPath != "/written.txt" {
		t.Fatalf("PID 6666 stats = %+v", p)
	}
	if p := byPID[7777]; p.Lookups != 1 || p.Opens != 1 || p.Errors != 1 {
		t.Fatalf("PID 7777 stats = %+v", p)
	}
}

func TestForgetInodeAccountingAndPruneInodes(t *testing.T) {
	ctx := context.Background()
	gsDir := t.TempDir()
	mounted, _, rawFS := makeUnitMount(t, []lazyfs.BaseEntry{
		{Path: "/f1", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 1, ContentHash: "sha256:1"},
		{Path: "/f2", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 1, ContentHash: "sha256:2"},
		{Path: "/f3", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 1, ContentHash: "sha256:3"},
		{Path: "/f4", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 1, ContentHash: "sha256:4"},
		{Path: "/dir/deep", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 1, ContentHash: "sha256:5"},
	}, nil, Options{GsDir: gsDir})

	var (
		mu      sync.Mutex
		evicted []string
	)
	mounted.onNotifyEntry = func(parent *gofs.Inode, name string) {
		mu.Lock()
		p := parent.Path(nil)
		if p == "" {
			evicted = append(evicted, "/"+name)
		} else {
			evicted = append(evicted, "/"+p+"/"+name)
		}
		mu.Unlock()
	}
	mounted.onNotifyContent = func(child *gofs.Inode) {}

	if got := mounted.ActiveInodes(); got != 1 {
		t.Fatalf("initial ActiveInodes = %d, want 1 (root)", got)
	}

	nodeIDs := map[string]uint64{}
	for _, name := range []string{"f1", "f2", "f3", "f4", "dir"} {
		var out fuse.EntryOut
		if st := rawFS.Lookup(nil, &fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, name, &out); st != fuse.OK {
			t.Fatalf("Lookup(%q) = %v", name, st)
		}
		nodeIDs[name] = out.NodeId
		time.Sleep(2 * time.Millisecond)
	}
	var deepOut fuse.EntryOut
	if st := rawFS.Lookup(nil, &fuse.InHeader{NodeId: nodeIDs["dir"]}, "deep", &deepOut); st != fuse.OK {
		t.Fatalf("Lookup(dir/deep) = %v", st)
	}
	nodeIDs["dir/deep"] = deepOut.NodeId

	// root + f1 + f2 + f3 + f4 + dir + dir/deep = 7 live *node inodes (.gs is LoopbackNode).
	if got := mounted.ActiveInodes(); got != 7 {
		t.Fatalf("ActiveInodes after lookups = %d, want 7", got)
	}

	// Make f1 hot so f2 and f3 are the coldest leaves.
	time.Sleep(5 * time.Millisecond)
	var attrOut fuse.AttrOut
	if st := rawFS.GetAttr(nil, &fuse.GetAttrIn{InHeader: fuse.InHeader{NodeId: nodeIDs["f1"]}}, &attrOut); st != fuse.OK {
		t.Fatalf("GetAttr(f1) = %v", st)
	}

	// Non-positive or above-current limits must enqueue nothing.
	if n := mounted.PruneInodes(0); n != 0 {
		t.Fatalf("PruneInodes(0) = %d, want 0", n)
	}
	if n := mounted.PruneInodes(100); n != 0 {
		t.Fatalf("PruneInodes(100) = %d, want 0", n)
	}

	// Request pruning down to 5 active inodes (excess = 2 -> coldest leaves f2, f3).
	enqueued := mounted.PruneInodes(5)
	if enqueued != 2 {
		t.Fatalf("PruneInodes(5) = %d, want 2", enqueued)
	}
	if err := mounted.FlushInvalidations(ctx); err != nil {
		t.Fatalf("FlushInvalidations: %v", err)
	}
	mu.Lock()
	gotEvicted := append([]string(nil), evicted...)
	mu.Unlock()
	if !slices.Equal(gotEvicted, []string{"/f2", "/f3"}) {
		t.Fatalf("evicted = %v, want [/f2 /f3]", gotEvicted)
	}
	if slices.Contains(gotEvicted, "/.gs") || slices.Contains(gotEvicted, "/") {
		t.Fatalf("PruneInodes must never evict root or /.gs: %v", gotEvicted)
	}

	// Simulate kernel FORGET for f2 and f3 -> ActiveInodes drops from 7 to 5.
	rawFS.Forget(nodeIDs["f2"], 1)
	rawFS.Forget(nodeIDs["f3"], 1)
	if got := mounted.ActiveInodes(); got != 5 {
		t.Fatalf("ActiveInodes after FORGET = %d, want 5", got)
	}
}

func TestFuseFSUsesLazyFSInoGenAndRecordWrite(t *testing.T) {
	mounted, layer, rawFS := makeUnitMount(t, []lazyfs.BaseEntry{
		{Path: "/base.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 4, ContentHash: "sha256:" + sha256Hex([]byte("base"))},
	}, nil, Options{})

	// Base lookup must use lazyfs.Attr.Ino rather than FNV path hash.
	baseAttr, err := layer.Stat("/base.txt")
	if err != nil || baseAttr.Ino == 0 {
		t.Fatalf("Stat(/base.txt) = %+v, err=%v", baseAttr, err)
	}
	var baseOut fuse.EntryOut
	if st := rawFS.Lookup(nil, &fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, "base.txt", &baseOut); st != fuse.OK {
		t.Fatalf("Lookup(base.txt) = %v", st)
	}
	if baseOut.Attr.Ino != baseAttr.Ino {
		t.Fatalf("Lookup Ino = %d, want lazyfs Attr.Ino %d", baseOut.Attr.Ino, baseAttr.Ino)
	}

	// Rename preserves lazyfs.Attr.Ino across old -> new path.
	if st := rawFS.Rename(nil, &fuse.RenameIn{InHeader: fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, Newdir: fuse.FUSE_ROOT_ID}, "base.txt", "moved.txt"); st != fuse.OK {
		t.Fatalf("Rename = %v", st)
	}
	var movedOut fuse.EntryOut
	if st := rawFS.Lookup(nil, &fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, "moved.txt", &movedOut); st != fuse.OK {
		t.Fatalf("Lookup(moved.txt) = %v", st)
	}
	if movedOut.Attr.Ino != baseAttr.Ino {
		t.Fatalf("post-rename Ino = %d, want preserved %d", movedOut.Attr.Ino, baseAttr.Ino)
	}

	// Mkdir & Symlink must adopt lazyfs.Attr.Ino immediately.
	var dirOut fuse.EntryOut
	if st := rawFS.Mkdir(nil, &fuse.MkdirIn{InHeader: fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, Mode: 0o755}, "newdir", &dirOut); st != fuse.OK {
		t.Fatalf("Mkdir = %v", st)
	}
	dirAttr, err := layer.Stat("/newdir")
	if err != nil || dirOut.Attr.Ino != dirAttr.Ino {
		t.Fatalf("Mkdir Ino = %d, want lazyfs %d (err=%v)", dirOut.Attr.Ino, dirAttr.Ino, err)
	}

	var symOut fuse.EntryOut
	if st := rawFS.Symlink(nil, &fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, "moved.txt", "link.txt", &symOut); st != fuse.OK {
		t.Fatalf("Symlink = %v", st)
	}
	symAttr, err := layer.Stat("/link.txt")
	if err != nil || symOut.Attr.Ino != symAttr.Ino {
		t.Fatalf("Symlink Ino = %d, want lazyfs %d (err=%v)", symOut.Attr.Ino, symAttr.Ino, err)
	}

	// Create + Write must invoke lazyfs.FS.RecordWrite so ChangesSince records "write".
	var createOut fuse.CreateOut
	if st := rawFS.Create(nil, &fuse.CreateIn{
		InHeader: fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID},
		Flags:    syscall.O_RDWR | syscall.O_CREAT | syscall.O_EXCL,
		Mode:     0o644,
	}, "written.txt", &createOut); st != fuse.OK {
		t.Fatalf("Create = %v", st)
	}
	seqBeforeWrite := layer.JournalSeq()
	n, st := rawFS.Write(nil, &fuse.WriteIn{
		InHeader: fuse.InHeader{NodeId: createOut.NodeId},
		Fh:       createOut.Fh,
		Offset:   0,
		Size:     5,
	}, []byte("hello"))
	if st != fuse.OK || n != 5 {
		t.Fatalf("Write = (%d, %v)", n, st)
	}
	rawFS.Release(nil, &fuse.ReleaseIn{InHeader: fuse.InHeader{NodeId: createOut.NodeId}, Fh: createOut.Fh})

	log := layer.ChangesSince(seqBeforeWrite)
	foundWrite := false
	for _, ev := range log.Events {
		if ev.Op == "write" && ev.Path == "/written.txt" {
			foundWrite = true
			break
		}
	}
	if !foundWrite {
		t.Fatalf("expected RecordWrite event in ChangesSince, got %+v", log.Events)
	}

	// Verify generation combines lazyfs.Attr.Gen bumps monotonically.
	beforeGen := mounted.m.genFor("/written.txt", lazyfs.Attr{Gen: 1})
	afterGen := mounted.m.genFor("/written.txt", lazyfs.Attr{Gen: 3})
	if afterGen <= beforeGen {
		t.Fatalf("genFor did not reflect lazyfs.Attr.Gen bump: before=%d after=%d", beforeGen, afterGen)
	}

	// Unlinking an open file and writing/truncating through the stale handle must
	// NOT emit spurious "write" events in lazyfs.ChangesSince (even if a new file
	// is created at the same path).
	var unlinkedOut fuse.CreateOut
	if st := rawFS.Create(nil, &fuse.CreateIn{
		InHeader: fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID},
		Flags:    syscall.O_RDWR | syscall.O_CREAT | syscall.O_EXCL,
		Mode:     0o644,
	}, "ephemeral.txt", &unlinkedOut); st != fuse.OK {
		t.Fatalf("Create(ephemeral.txt) = %v", st)
	}
	if st := rawFS.Unlink(nil, &fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, "ephemeral.txt"); st != fuse.OK {
		t.Fatalf("Unlink(ephemeral.txt) = %v", st)
	}
	// Recreate a distinct file at the same path to confirm no aliasing.
	var replacementOut fuse.CreateOut
	if st := rawFS.Create(nil, &fuse.CreateIn{
		InHeader: fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID},
		Flags:    syscall.O_RDWR | syscall.O_CREAT | syscall.O_EXCL,
		Mode:     0o644,
	}, "ephemeral.txt", &replacementOut); st != fuse.OK {
		t.Fatalf("recreate Create(ephemeral.txt) = %v", st)
	}
	rawFS.Release(nil, &fuse.ReleaseIn{InHeader: fuse.InHeader{NodeId: replacementOut.NodeId}, Fh: replacementOut.Fh})

	seqAfterRecreate := layer.JournalSeq()
	if n, st := rawFS.Write(nil, &fuse.WriteIn{
		InHeader: fuse.InHeader{NodeId: unlinkedOut.NodeId},
		Fh:       unlinkedOut.Fh,
		Offset:   0,
		Size:     4,
	}, []byte("dead")); st != fuse.OK || n != 4 {
		t.Fatalf("Write on unlinked handle = (%d, %v)", n, st)
	}
	var setOut fuse.AttrOut
	if st := rawFS.SetAttr(nil, &fuse.SetAttrIn{
		SetAttrInCommon: fuse.SetAttrInCommon{
			InHeader: fuse.InHeader{NodeId: unlinkedOut.NodeId},
			Valid:    fuse.FATTR_SIZE | fuse.FATTR_FH,
			Size:     2,
			Fh:       unlinkedOut.Fh,
		},
	}, &setOut); st != fuse.OK {
		t.Fatalf("SetAttr truncate on unlinked handle = %v", st)
	}
	rawFS.Release(nil, &fuse.ReleaseIn{InHeader: fuse.InHeader{NodeId: unlinkedOut.NodeId}, Fh: unlinkedOut.Fh})

	afterUnlinkedLog := layer.ChangesSince(seqAfterRecreate)
	if len(afterUnlinkedLog.Events) != 0 {
		t.Fatalf("writes/truncates on unlinked open handle emitted spurious change events: %+v", afterUnlinkedLog.Events)
	}
}

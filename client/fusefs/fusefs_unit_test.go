//go:build linux || darwin

package fusefs

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"gitslice.io/gitslice/client/lazyfs"
)

func TestFuseHelpersSecurity(t *testing.T) {
	if got := errno(context.Canceled); got != syscall.EINTR {
		t.Fatalf("errno(context.Canceled) = %v, want EINTR", got)
	}

	// openLocal must refuse to follow symlinks.
	dir := t.TempDir()
	outside := filepath.Join(dir, "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	n := &node{m: &mount{}}
	if fh, _, e := n.openLocal(link, syscall.O_RDONLY); e == 0 || fh != nil {
		t.Fatalf("openLocal(symlink) succeeded: fh=%v errno=%v", fh, e)
	}
}

func TestGetattrAndSetattrOnUnlinkedOpenFile(t *testing.T) {
	dir := t.TempDir()
	backing := filepath.Join(dir, "open.bin")
	payload := []byte("hello unlinked file")
	if err := os.WriteFile(backing, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(backing, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// Unlink the backing path as well, mimicking an open-but-unlinked file.
	if err := os.Remove(backing); err != nil {
		t.Fatal(err)
	}

	wantIno := inodeFor("/sub/open.bin")
	h := newHandle(f, true, lazyfs.ModeExecutable, wantIno)

	// Detached inode (not attached to a parent): n.IsRoot() is false and n.Path(nil) == "".
	// Previously n.fullPath() returned "/" and Getattr aliased the root directory (S_IFDIR, size 0).
	root := &node{m: &mount{}}
	_ = gofs.NewNodeFS(root, &gofs.Options{})
	detached := &node{m: &mount{}}
	// Create an inode via root without adding it as a child, so IsRoot() is false and Path(nil) == "".
	_ = root.NewPersistentInode(context.Background(), detached, gofs.StableAttr{Mode: syscall.S_IFREG, Ino: wantIno})

	var out fuse.AttrOut
	if e := detached.Getattr(context.Background(), h, &out); e != 0 {
		t.Fatalf("Getattr on unlinked open file failed: errno=%v", e)
	}
	if out.Attr.Mode&syscall.S_IFMT != syscall.S_IFREG {
		t.Fatalf("Getattr mode = %#o, want S_IFREG", out.Attr.Mode)
	}
	if out.Attr.Mode&0o777 != 0o755 {
		t.Fatalf("Getattr perm = %#o, want 0755", out.Attr.Mode&0o777)
	}
	if out.Attr.Size != uint64(len(payload)) {
		t.Fatalf("Getattr size = %d, want %d", out.Attr.Size, len(payload))
	}
	if out.Attr.Ino != wantIno {
		t.Fatalf("Getattr ino = %d, want %d", out.Attr.Ino, wantIno)
	}

	// Setattr truncating the open unlinked file must update size and preserve S_IFREG + ino.
	var setIn fuse.SetAttrIn
	setIn.Valid = fuse.FATTR_SIZE | fuse.FATTR_MODE
	setIn.Size = 5
	setIn.Mode = 0o644
	var setOut fuse.AttrOut
	if e := detached.Setattr(context.Background(), h, &setIn, &setOut); e != 0 {
		t.Fatalf("Setattr on unlinked open file failed: errno=%v", e)
	}
	if setOut.Attr.Mode&syscall.S_IFMT != syscall.S_IFREG || setOut.Attr.Mode&0o777 != 0o644 {
		t.Fatalf("Setattr mode = %#o, want S_IFREG|0644", setOut.Attr.Mode)
	}
	if setOut.Attr.Size != 5 {
		t.Fatalf("Setattr size = %d, want 5", setOut.Attr.Size)
	}
	if setOut.Attr.Ino != wantIno {
		t.Fatalf("Setattr ino = %d, want %d", setOut.Attr.Ino, wantIno)
	}

	// Without a file handle, an unlinked node must return ENOENT rather than aliasing "/".
	var nilFHOut fuse.AttrOut
	if e := detached.Getattr(context.Background(), nil, &nilFHOut); e != syscall.ENOENT {
		t.Fatalf("Getattr(nil fh) on unlinked node = %v, want ENOENT", e)
	}
}

func TestMountedInvalidateWalksRecursively(t *testing.T) {
	ctx := context.Background()
	m := &mount{}
	rootNode := &node{m: m}
	// Initialize rootNode as a proper root inode via gofs.NewNodeFS.
	_ = gofs.NewNodeFS(rootNode, &gofs.Options{})

	dirNode := rootNode.NewPersistentInode(ctx, &node{m: m}, gofs.StableAttr{Mode: syscall.S_IFDIR, Ino: inodeFor("/dir")})
	rootNode.AddChild("dir", dirNode, false)

	subNode := rootNode.NewPersistentInode(ctx, &node{m: m}, gofs.StableAttr{Mode: syscall.S_IFDIR, Ino: inodeFor("/dir/sub")})
	dirNode.AddChild("sub", subNode, false)

	fileNode := rootNode.NewPersistentInode(ctx, &node{m: m}, gofs.StableAttr{Mode: syscall.S_IFREG, Ino: inodeFor("/dir/sub/file.txt")})
	subNode.AddChild("file.txt", fileNode, false)

	topNode := rootNode.NewPersistentInode(ctx, &node{m: m}, gofs.StableAttr{Mode: syscall.S_IFREG, Ino: inodeFor("/top.txt")})
	rootNode.AddChild("top.txt", topNode, false)

	gsNode := rootNode.NewPersistentInode(ctx, &node{m: m}, gofs.StableAttr{Mode: syscall.S_IFDIR, Ino: 999999})
	rootNode.AddChild(gsName, gsNode, false)

	var entries []string
	var contents []uint64
	mounted := &Mounted{
		m:    m,
		root: rootNode,
		onNotifyEntry: func(parent *gofs.Inode, name string) {
			p := parent.Path(nil)
			if p == "" {
				entries = append(entries, "/"+name)
			} else {
				entries = append(entries, "/"+p+"/"+name)
			}
		},
		onNotifyContent: func(child *gofs.Inode) {
			contents = append(contents, child.StableAttr().Ino)
		},
	}
	t.Cleanup(func() { mounted.stopBackground() })

	// Non-root directory invalidation must walk recursively into /dir/sub/file.txt.
	mounted.Invalidate("/dir")
	if err := mounted.FlushInvalidations(ctx); err != nil {
		t.Fatalf("FlushInvalidations(/dir): %v", err)
	}
	for _, want := range []string{"/dir", "/dir/sub", "/dir/sub/file.txt"} {
		if !slices.Contains(entries, want) {
			t.Fatalf("Invalidate(/dir) entries = %v, missing %s", entries, want)
		}
	}
	if slices.Contains(entries, "/top.txt") || slices.Contains(entries, "/.gs") {
		t.Fatalf("Invalidate(/dir) unexpectedly invalidated %v", entries)
	}
	for _, wantIno := range []uint64{inodeFor("/dir"), inodeFor("/dir/sub"), inodeFor("/dir/sub/file.txt")} {
		if !slices.Contains(contents, wantIno) {
			t.Fatalf("Invalidate(/dir) content notifications missing ino %d (got %v)", wantIno, contents)
		}
	}

	// Root invalidation must walk recursively and skip .gs.
	entries = nil
	contents = nil
	mounted.Invalidate("/")
	if err := mounted.FlushInvalidations(ctx); err != nil {
		t.Fatalf("FlushInvalidations(/): %v", err)
	}
	for _, want := range []string{"/top.txt", "/dir", "/dir/sub", "/dir/sub/file.txt"} {
		if !slices.Contains(entries, want) {
			t.Fatalf("Invalidate(/) entries = %v, missing %s", entries, want)
		}
	}
	if slices.Contains(entries, "/.gs") {
		t.Fatalf("Invalidate(/) should not invalidate /.gs, got %v", entries)
	}
	for _, wantIno := range []uint64{inodeFor("/top.txt"), inodeFor("/dir"), inodeFor("/dir/sub"), inodeFor("/dir/sub/file.txt")} {
		if !slices.Contains(contents, wantIno) {
			t.Fatalf("Invalidate(/) content notifications missing ino %d (got %v)", wantIno, contents)
		}
	}
}

type unitMemContent struct{}

func (unitMemContent) Open(ctx context.Context, hash string) (io.ReadCloser, error) {
	return nil, os.ErrNotExist
}
func (unitMemContent) HashFile(p string) (string, error)     { return "sha256:local", nil }
func (unitMemContent) HashBytes(data []byte) (string, error) { return "sha256:bytes", nil }

func TestDirHandleReaddirplusAndSeekdir(t *testing.T) {
	ctx := context.Background()
	base, err := lazyfs.NewManifest("c1", []lazyfs.BaseEntry{
		{Path: "/a.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 11, ContentHash: "sha256:a"},
		{Path: "/run.sh", Kind: lazyfs.KindFile, Mode: lazyfs.ModeExecutable, Size: 22, ContentHash: "sha256:r"},
		{Path: "/ln", Kind: lazyfs.KindSymlink, Mode: lazyfs.ModeSymlink, Size: 5, Target: "a.txt"},
		{Path: "/sub/child.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 7, ContentHash: "sha256:c"},
	})
	if err != nil {
		t.Fatal(err)
	}
	layer, err := lazyfs.Open(t.TempDir(), base, unitMemContent{}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer layer.Close()
	if err := layer.WriteFile("/local.txt", []byte("local-data"), lazyfs.ModeFile); err != nil {
		t.Fatal(err)
	}

	m := &mount{layer: layer}
	root := &node{m: m}
	_ = gofs.NewNodeFS(root, &gofs.Options{})

	fh, _, errno := root.OpendirHandle(ctx, 0)
	if errno != 0 {
		t.Fatalf("OpendirHandle = %v", errno)
	}
	dh, ok := fh.(*dirHandle)
	if !ok {
		t.Fatalf("OpendirHandle returned %T, want *dirHandle", fh)
	}
	defer dh.Releasedir(ctx, 0)

	got := map[string]fuse.Attr{}
	var order []string
	for {
		de, e := dh.Readdirent(ctx)
		if e != 0 {
			t.Fatalf("Readdirent = %v", e)
		}
		if de == nil {
			break
		}
		order = append(order, de.Name)
		var out fuse.EntryOut
		child, le := dh.Lookup(ctx, de.Name, &out)
		if le != 0 || child == nil {
			t.Fatalf("dirHandle.Lookup(%q) = %v, %v", de.Name, child, le)
		}
		got[de.Name] = out.Attr
	}
	wantOrder := []string{"a.txt", "ln", "local.txt", "run.sh", "sub"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("order = %v, want %v", order, wantOrder)
	}
	if got["a.txt"].Size != 11 || got["a.txt"].Mode != syscall.S_IFREG|0o644 {
		t.Fatalf("a.txt attr = %+v", got["a.txt"])
	}
	if got["run.sh"].Size != 22 || got["run.sh"].Mode != syscall.S_IFREG|0o755 {
		t.Fatalf("run.sh attr = %+v", got["run.sh"])
	}
	if got["local.txt"].Size != 10 || got["local.txt"].Mode != syscall.S_IFREG|0o644 {
		t.Fatalf("local.txt attr = %+v", got["local.txt"])
	}
	if got["ln"].Mode&syscall.S_IFMT != syscall.S_IFLNK || got["ln"].Size != 5 {
		t.Fatalf("ln attr = %+v", got["ln"])
	}
	if got["sub"].Mode&syscall.S_IFMT != syscall.S_IFDIR {
		t.Fatalf("sub attr = %+v", got["sub"])
	}

	// Out-of-order Lookup (simulating interrupted READDIRPLUS replay) must also succeed.
	var replayOut fuse.EntryOut
	if child, e := dh.Lookup(ctx, "run.sh", &replayOut); e != 0 || child == nil || replayOut.Attr.Size != 22 {
		t.Fatalf("replay Lookup(run.sh) = %v, %v, %+v", child, e, replayOut.Attr)
	}

	// Seekdir back to index 2 should resume at "local.txt".
	if e := dh.Seekdir(ctx, 2); e != 0 {
		t.Fatalf("Seekdir(2) = %v", e)
	}
	de, e := dh.Readdirent(ctx)
	if e != 0 || de == nil || de.Name != "local.txt" {
		t.Fatalf("Readdirent after Seekdir(2) = %+v, %v", de, e)
	}
}

func TestHandleReadZeroCopyAndKeepCache(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	p := filepath.Join(dir, "data.bin")
	payload := []byte("0123456789abcdef")
	if err := os.WriteFile(p, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	n := &node{m: &mount{}}
	fh, flags, errno := n.openLocalWithAttr(p, syscall.O_RDONLY, lazyfs.ModeFile, inodeFor("/data.bin"))
	if errno != 0 {
		t.Fatalf("openLocalWithAttr = %v", errno)
	}
	if flags&fuse.FOPEN_KEEP_CACHE == 0 {
		t.Fatalf("openLocalWithAttr flags = %#x, want FOPEN_KEEP_CACHE", flags)
	}
	h := fh.(*handle)
	defer h.Release(ctx)

	// Read from offset 0.
	res, e := h.Read(ctx, make([]byte, 6), 0)
	if e != 0 {
		t.Fatalf("Read(0) = %v", e)
	}
	got, st := res.Bytes(make([]byte, 6))
	if st != fuse.OK || string(got) != "012345" {
		t.Fatalf("Read(0).Bytes = %q, %v", got, st)
	}

	// Read across EOF.
	res, e = h.Read(ctx, make([]byte, 16), 12)
	if e != 0 {
		t.Fatalf("Read(12) = %v", e)
	}
	got, st = res.Bytes(make([]byte, 16))
	if st != fuse.OK || string(got) != "cdef" {
		t.Fatalf("Read(12).Bytes = %q, %v", got, st)
	}

	// Read at/past EOF.
	res, e = h.Read(ctx, make([]byte, 8), 64)
	if e != 0 {
		t.Fatalf("Read(64) = %v", e)
	}
	got, st = res.Bytes(make([]byte, 8))
	if st != fuse.OK || len(got) != 0 {
		t.Fatalf("Read(64).Bytes = %q, %v; want empty OK", got, st)
	}
}

func TestNodeUnlinkRmdirMkdirSymlinkAndFileModeGetattr(t *testing.T) {
	ctx := context.Background()
	base, err := lazyfs.NewManifest("c1", []lazyfs.BaseEntry{
		{Path: "/a.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 5, ContentHash: "sha256:a"},
	})
	if err != nil {
		t.Fatal(err)
	}
	layer, err := lazyfs.Open(t.TempDir(), base, unitMemContent{}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer layer.Close()

	m := &mount{layer: layer}
	root := &node{m: m}
	_ = gofs.NewNodeFS(root, &gofs.Options{})

	var dirOut fuse.EntryOut
	if child, e := root.Mkdir(ctx, "d", 0o755, &dirOut); e != 0 || child == nil || dirOut.Attr.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		t.Fatalf("Mkdir = %v, %v, %+v", child, e, dirOut.Attr)
	}
	var linkOut fuse.EntryOut
	if child, e := root.Symlink(ctx, "a.txt", "ln", &linkOut); e != 0 || child == nil || linkOut.Attr.Mode&syscall.S_IFMT != syscall.S_IFLNK || linkOut.Attr.Size != 5 {
		t.Fatalf("Symlink = %v, %v, %+v", child, e, linkOut.Attr)
	}
	if e := root.Unlink(ctx, "d"); e != syscall.EISDIR {
		t.Fatalf("Unlink(dir) = %v, want EISDIR", e)
	}
	if e := root.Rmdir(ctx, "ln"); e != syscall.ENOTDIR {
		t.Fatalf("Rmdir(symlink) = %v, want ENOTDIR", e)
	}
	if e := root.Unlink(ctx, "ln"); e != 0 {
		t.Fatalf("Unlink(ln) = %v", e)
	}
	if e := root.Rmdir(ctx, "d"); e != 0 {
		t.Fatalf("Rmdir(d) = %v", e)
	}

	// Open handle Getattr must reflect Chmod via in-memory FileMode.
	if err := layer.WriteFile("/local.txt", []byte("hi"), lazyfs.ModeFile); err != nil {
		t.Fatal(err)
	}
	attr, err := layer.Stat("/local.txt")
	if err != nil {
		t.Fatal(err)
	}
	childInode := root.NewPersistentInode(ctx, &node{m: m}, gofs.StableAttr{Mode: syscall.S_IFREG, Ino: inodeFor("/local.txt")})
	root.AddChild("local.txt", childInode, false)
	fh, _, e := childInode.Operations().(*node).openLocalWithAttr(attr.LocalPath, syscall.O_RDONLY, attr.Mode, inodeFor("/local.txt"))
	if e != 0 {
		t.Fatalf("openLocalWithAttr = %v", e)
	}
	defer fh.(*handle).Release(ctx)

	if err := layer.Chmod("/local.txt", lazyfs.ModeExecutable); err != nil {
		t.Fatal(err)
	}
	var attrOut fuse.AttrOut
	if e := childInode.Operations().(*node).Getattr(ctx, fh, &attrOut); e != 0 {
		t.Fatalf("Getattr = %v", e)
	}
	if attrOut.Attr.Mode&0o777 != 0o755 {
		t.Fatalf("Getattr mode after Chmod = %#o, want 0755", attrOut.Attr.Mode&0o777)
	}
}

//go:build linux || darwin

package fusefs

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"gitslice.io/gitslice/internal/lazyfs"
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

	// Non-root directory invalidation must walk recursively into /dir/sub/file.txt.
	mounted.Invalidate("/dir")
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

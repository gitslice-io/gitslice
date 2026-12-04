//go:build linux || darwin

package fusefs

import (
	"context"
	"os"
	"sync/atomic"
	"syscall"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"gitslice.io/gitslice/client/lazyfs"
)

func (n *node) writable() syscall.Errno {
	if n.m.opts.ReadOnly {
		return syscall.EROFS
	}
	return 0
}

func (n *node) Create(ctx context.Context, name string, flags uint32, mode uint32, out *fuse.EntryOut) (*gofs.Inode, gofs.FileHandle, uint32, syscall.Errno) {
	n.touch()
	if e := n.writable(); e != 0 {
		return nil, nil, 0, e
	}
	if n.isGs(name) {
		return nil, nil, 0, syscall.EEXIST
	}
	p := childPath(n.fullPath(), name)
	done := n.m.beginRequest(ctx, "create", p)
	defer done()

	pid := CallerPID(ctx)
	opCtx := WithCallerPID(ctx, pid)
	n.m.recordOpen(pid, p)

	attr, err := n.m.layer.CreateEmptyWritable(opCtx, p, createMode(mode), flags&syscall.O_EXCL != 0, flags&syscall.O_TRUNC != 0)
	if err != nil {
		return nil, nil, 0, errno(err)
	}
	ino := n.m.inoFor(p, attr)
	gen := n.m.genFor(p, attr)
	childNode := &node{m: n.m}
	fh, fuseFlags, e := n.openLocalForNode(attr.LocalPath, flags, attr.Mode, ino, childNode, p)
	if e != 0 {
		return nil, nil, 0, e
	}
	n.m.fillWithIno(attr, ino, &out.Attr)
	out.Generation = gen
	child := n.NewInode(ctx, childNode, gofs.StableAttr{Mode: typeBits(attr.Kind), Ino: ino, Gen: gen})
	return child, fh, fuseFlags, 0
}

// createMode is the native mode of a file created with the given permissions.
func createMode(perm uint32) uint32 {
	if perm&0o111 != 0 {
		return lazyfs.ModeExecutable
	}
	return lazyfs.ModeFile
}

func (n *node) Mkdir(ctx context.Context, name string, mode uint32, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	n.touch()
	if e := n.writable(); e != 0 {
		return nil, e
	}
	if n.isGs(name) {
		return nil, syscall.EEXIST
	}
	p := childPath(n.fullPath(), name)
	done := n.m.beginRequest(ctx, "mkdir", p)
	defer done()

	if err := n.m.layer.Mkdir(p); err != nil {
		return nil, errno(err)
	}
	attr, err := n.m.layer.Stat(p)
	if err != nil {
		attr = lazyfs.Attr{Kind: lazyfs.KindDir, Mode: lazyfs.ModeDir}
	}
	ino := n.m.inoFor(p, attr)
	gen := n.m.genFor(p, attr)
	n.m.fillWithIno(attr, ino, &out.Attr)
	out.Generation = gen
	return n.NewInode(ctx, &node{m: n.m}, gofs.StableAttr{Mode: syscall.S_IFDIR, Ino: ino, Gen: gen}), 0
}

func (n *node) Symlink(ctx context.Context, target, name string, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	n.touch()
	if e := n.writable(); e != 0 {
		return nil, e
	}
	if n.isGs(name) {
		return nil, syscall.EEXIST
	}
	p := childPath(n.fullPath(), name)
	done := n.m.beginRequest(ctx, "symlink", p)
	defer done()

	if err := n.m.layer.Symlink(target, p); err != nil {
		return nil, errno(err)
	}
	attr, err := n.m.layer.Stat(p)
	if err != nil {
		attr = lazyfs.Attr{
			Kind:   lazyfs.KindSymlink,
			Mode:   lazyfs.ModeSymlink,
			Size:   int64(len(target)),
			Target: target,
		}
	}
	ino := n.m.inoFor(p, attr)
	gen := n.m.genFor(p, attr)
	n.m.fillWithIno(attr, ino, &out.Attr)
	out.Generation = gen
	return n.NewInode(ctx, &node{m: n.m}, gofs.StableAttr{Mode: syscall.S_IFLNK, Ino: ino, Gen: gen}), 0
}

func (n *node) Unlink(ctx context.Context, name string) syscall.Errno {
	n.touch()
	if e := n.writable(); e != 0 {
		return e
	}
	if n.isGs(name) {
		return syscall.EPERM
	}
	p := childPath(n.fullPath(), name)
	done := n.m.beginRequest(ctx, "unlink", p)
	defer done()

	if err := n.m.layer.Unlink(p); err != nil {
		return errno(err)
	}
	n.m.bumpGen(p)
	return 0
}

func (n *node) Rmdir(ctx context.Context, name string) syscall.Errno {
	n.touch()
	if e := n.writable(); e != 0 {
		return e
	}
	if n.isGs(name) {
		return syscall.EPERM
	}
	p := childPath(n.fullPath(), name)
	done := n.m.beginRequest(ctx, "rmdir", p)
	defer done()

	if err := n.m.layer.Rmdir(p); err != nil {
		return errno(err)
	}
	n.m.bumpGen(p)
	return 0
}

// renameNoReplace and renameExchange are rename(2)'s RENAME_NOREPLACE and
// RENAME_EXCHANGE flags.
const (
	renameNoReplace = 0x1
	renameExchange  = 0x2
)

func (n *node) Rename(ctx context.Context, name string, newParent gofs.InodeEmbedder, newName string, flags uint32) syscall.Errno {
	n.touch()
	if e := n.writable(); e != 0 {
		return e
	}
	target, ok := newParent.(*node)
	if !ok || n.isGs(name) || target.isGs(newName) {
		return syscall.EXDEV // .gs is another file system
	}
	target.touch()
	if flags&renameExchange != 0 {
		return syscall.EINVAL
	}
	oldPath, newPath := childPath(n.fullPath(), name), childPath(target.fullPath(), newName)
	done := n.m.beginRequest(ctx, "rename", oldPath)
	defer done()

	if flags&renameNoReplace != 0 {
		if _, err := n.m.layer.Stat(newPath); err == nil {
			return syscall.EEXIST
		}
	}
	if err := n.m.layer.Rename(oldPath, newPath); err != nil {
		return errno(err)
	}
	n.m.bumpSubtreeGen(oldPath)
	n.m.bumpSubtreeGen(newPath)
	return 0
}

func (n *node) Link(ctx context.Context, target gofs.InodeEmbedder, name string, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	// The native model has no hard links.
	return nil, syscall.EPERM
}

func (n *node) Setattr(ctx context.Context, fh gofs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	n.touch()
	p := n.fullPath()
	if h, ok := fh.(*handle); ok {
		p = h.currentPath()
	}
	done := n.m.beginRequest(ctx, "setattr", p)
	defer done()

	opCtx := WithCallerPID(ctx, CallerPID(ctx))
	if size, ok := in.GetSize(); ok {
		if e := n.writable(); e != 0 {
			return e
		}
		if h, ok := fh.(*handle); ok && h.local && h.file != nil {
			if err := h.file.Truncate(int64(size)); err != nil {
				return gofs.ToErrno(err)
			}
			if lp := h.livePath(); lp != "" && n.m.layer != nil {
				n.m.layer.RecordWrite(lp)
			}
		} else if err := n.m.layer.Truncate(opCtx, n.fullPath(), int64(size)); err != nil {
			return errno(err)
		}
	}
	if mode, ok := in.GetMode(); ok {
		if e := n.writable(); e != 0 {
			return e
		}
		if h, ok := fh.(*handle); ok && h.file != nil && !n.IsRoot() && n.Path(nil) == "" {
			h.mode.Store(createMode(mode))
		} else {
			if err := n.m.layer.Chmod(n.fullPath(), mode); err != nil {
				return errno(err)
			}
			if h, ok := fh.(*handle); ok {
				h.mode.Store(createMode(mode))
			}
		}
	}
	// Owners and times are not part of the native model: accepted, not kept
	// (an editor touching a file must not fail).
	return n.Getattr(ctx, fh, out)
}

type handle struct {
	file  *os.File
	local bool // a local layer file, which may be written
	mode  atomic.Uint32
	ino   uint64
	node  *node
	path  string
}

func newHandle(file *os.File, local bool, mode uint32, ino uint64) *handle {
	return newHandleWithNode(file, local, mode, ino, nil, "")
}

func newHandleWithNode(file *os.File, local bool, mode uint32, ino uint64, owner *node, p string) *handle {
	h := &handle{file: file, local: local, ino: ino, node: owner, path: p}
	h.mode.Store(mode)
	return h
}

func (h *handle) currentPath() string {
	if lp := h.livePath(); lp != "" {
		return lp
	}
	return h.path
}

// livePath returns the handle's current mounted repository path, or "" if the
// backing inode is unlinked, detached, or uninitialized. (Path(nil) returns ""
// for root, unlinked, and unattached nodes without dereferencing a nil root.)
func (h *handle) livePath() string {
	if h.node != nil {
		if rel := h.node.Path(nil); rel != "" {
			return "/" + rel
		}
	}
	return ""
}

var (
	_ gofs.FilePassthroughFder = (*handle)(nil)
	_ gofs.FileReader          = (*handle)(nil)
	_ gofs.FileWriter          = (*handle)(nil)
	_ gofs.FileFsyncer         = (*handle)(nil)
	_ gofs.FileFlusher         = (*handle)(nil)
	_ gofs.FileReleaser        = (*handle)(nil)
)

// PassthroughFd lets the kernel read and write a local layer file directly,
// at disk speed, where it supports FUSE passthrough (Linux 6.9 and later, for
// a privileged mount); go-fuse falls back to serving reads and writes itself
// when it cannot. Base content is never passed through: its file is in the
// cache all workspaces share, and the kernel keeps one backing file per inode,
// so a later open for writing would write to it.
func (h *handle) PassthroughFd() (int, bool) {
	if !h.local {
		return 0, false
	}
	sc, err := h.file.SyscallConn()
	if err != nil {
		return 0, false
	}
	var fd int
	if err := sc.Control(func(d uintptr) {
		fd = int(d)
	}); err != nil {
		return 0, false
	}
	return fd, true
}

func (h *handle) Write(ctx context.Context, data []byte, off int64) (uint32, syscall.Errno) {
	if !h.local {
		return 0, syscall.EBADF
	}
	p := h.currentPath()
	if h.node != nil {
		h.node.touch()
		if h.node.m != nil {
			done := h.node.m.beginRequest(ctx, "write", p)
			defer done()
			h.node.m.recordWrite(CallerPID(ctx), p)
		}
	}
	n, err := h.file.WriteAt(data, off)
	if err != nil {
		return uint32(n), gofs.ToErrno(err)
	}
	if n > 0 && h.node != nil && h.node.m != nil && h.node.m.layer != nil {
		if lp := h.livePath(); lp != "" {
			h.node.m.layer.RecordWrite(lp)
		}
	}
	return uint32(n), 0
}

func (h *handle) Fsync(ctx context.Context, flags uint32) syscall.Errno {
	if h.node != nil && h.node.m != nil {
		done := h.node.m.beginRequest(ctx, "fsync", h.currentPath())
		defer done()
	}
	return gofs.ToErrno(h.file.Sync())
}

func (h *handle) Flush(ctx context.Context) syscall.Errno { return 0 }

func (h *handle) Read(ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	p := h.currentPath()
	if h.node != nil {
		h.node.touch()
		if h.node.m != nil {
			done := h.node.m.beginRequest(ctx, "read", p)
			defer done()
			h.node.m.recordRead(CallerPID(ctx), p)
		}
	}
	sc, err := h.file.SyscallConn()
	if err != nil {
		return nil, syscall.EBADF
	}
	var res fuse.ReadResult
	if err := sc.Control(func(fd uintptr) {
		res = fuse.ReadResultFd(fd, off, len(dest))
	}); err != nil {
		return nil, syscall.EBADF
	}
	return res, 0
}

func (h *handle) Release(ctx context.Context) syscall.Errno {
	if err := h.file.Close(); err != nil {
		return syscall.EIO
	}
	return 0
}

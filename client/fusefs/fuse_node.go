//go:build linux || darwin

package fusefs

import (
	"context"
	"errors"
	"hash/fnv"
	"io/fs"
	"os"
	"sort"
	"sync/atomic"
	"syscall"
	"time"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"gitslice.io/gitslice/client/lazyfs"
)

type node struct {
	gofs.Inode
	m *mount

	addedAt    atomic.Int64
	lastAccess atomic.Int64
}

func (n *node) touch() {
	if n != nil {
		n.lastAccess.Store(time.Now().UnixNano())
	}
}

// fullPath is the node's repository path, from the inode tree, which go-fuse
// keeps up to date through renames.
func (n *node) fullPath() string {
	return "/" + n.Path(nil)
}

var (
	_ gofs.NodeLookuper       = (*node)(nil)
	_ gofs.NodeGetattrer      = (*node)(nil)
	_ gofs.NodeReaddirer      = (*node)(nil)
	_ gofs.NodeOpendirHandler = (*node)(nil)
	_ gofs.NodeOpener         = (*node)(nil)
	_ gofs.NodeReadlinker     = (*node)(nil)
	_ gofs.NodeStatfser       = (*node)(nil)
	_ gofs.NodeOnAdder        = (*node)(nil)
	_ gofs.NodeOnForgetter    = (*node)(nil)
	_ gofs.NodeGetxattrer     = (*node)(nil)
	_ gofs.NodeListxattrer    = (*node)(nil)
	_ gofs.NodeSetxattrer     = (*node)(nil)
	_ gofs.NodeRemovexattrer  = (*node)(nil)
	_ gofs.NodeCreater        = (*node)(nil)
	_ gofs.NodeMkdirer        = (*node)(nil)
	_ gofs.NodeUnlinker       = (*node)(nil)
	_ gofs.NodeRmdirer        = (*node)(nil)
	_ gofs.NodeRenamer        = (*node)(nil)
	_ gofs.NodeSymlinker      = (*node)(nil)
	_ gofs.NodeSetattrer      = (*node)(nil)
	_ gofs.NodeLinker         = (*node)(nil)
)

const gsName = ".gs"

// OnAdd registers the node with the live inode tracker and, for the root node,
// attaches the workspace state directory at /.gs.
func (n *node) OnAdd(ctx context.Context) {
	if n.m != nil && n.m.inodes != nil {
		n.m.inodes.add(n)
	} else {
		n.touch()
	}
	if !n.IsRoot() || n.m == nil || n.m.gs == nil {
		return
	}
	n.AddChild(gsName, n.NewPersistentInode(ctx, n.m.gs, gofs.StableAttr{Mode: syscall.S_IFDIR}), false)
}

// OnForget removes the node from the live inode tracker when the kernel drops
// its last reference. When the root node is forgotten on unmount, background
// invalidation and stall-watchdog goroutines are stopped cleanly.
func (n *node) OnForget() {
	if n.m == nil {
		return
	}
	if n.m.inodes != nil {
		n.m.inodes.forget(n)
	}
	if n.IsRoot() {
		n.m.mu.Lock()
		n.m.rootForgotten = true
		fn := n.m.onRootForget
		n.m.onRootForget = nil
		n.m.mu.Unlock()
		if fn != nil {
			fn()
		}
	}
}

func (n *node) isGs(name string) bool {
	return name == gsName && n.m != nil && n.m.gs != nil && n.IsRoot()
}

func childPath(dir, name string) string {
	if dir == "/" {
		return "/" + name
	}
	return dir + "/" + name
}

// inode numbers are stable per path, so a tool that remembers them across
// lookups (find, tar) sees the same file.
func inodeFor(p string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(p))
	ino := h.Sum64()
	if ino < 2 { // 1 is the root
		ino += 2
	}
	return ino
}

func typeBits(kind lazyfs.Kind) uint32 {
	switch kind {
	case lazyfs.KindDir:
		return syscall.S_IFDIR
	case lazyfs.KindSymlink:
		return syscall.S_IFLNK
	}
	return syscall.S_IFREG
}

func (m *mount) fill(attr lazyfs.Attr, p string, out *fuse.Attr) {
	m.fillWithIno(attr, m.inoFor(p, attr), out)
}

func (m *mount) fillWithIno(attr lazyfs.Attr, ino uint64, out *fuse.Attr) {
	out.Ino = ino
	switch attr.Kind {
	case lazyfs.KindDir:
		out.Mode = syscall.S_IFDIR | 0o755
		out.Nlink = 2
	case lazyfs.KindSymlink:
		out.Mode = syscall.S_IFLNK | 0o777
		out.Nlink = 1
	default:
		out.Mode = syscall.S_IFREG | 0o644
		if attr.Mode&0o111 != 0 {
			out.Mode = syscall.S_IFREG | 0o755
		}
		out.Nlink = 1
	}
	out.Size = uint64(attr.Size)
	out.Blocks = (out.Size + 511) / 512
	out.Blksize = 4096
	out.Uid, out.Gid = m.opts.UID, m.opts.GID
	t := m.started
	if !attr.ModTime.IsZero() {
		t = attr.ModTime
	}
	out.SetTimes(&t, &t, &t)
}

// errno maps lazyfs and fetch errors to the codes a program expects.
func errno(err error) syscall.Errno {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, context.Canceled):
		return syscall.EINTR
	case errors.Is(err, fs.ErrNotExist):
		return syscall.ENOENT
	case errors.Is(err, lazyfs.ErrNotDir):
		return syscall.ENOTDIR
	case errors.Is(err, lazyfs.ErrIsDir):
		return syscall.EISDIR
	case errors.Is(err, lazyfs.ErrNotEmpty):
		return syscall.ENOTEMPTY
	case errors.Is(err, fs.ErrExist):
		return syscall.EEXIST
	case errors.Is(err, fs.ErrInvalid):
		return syscall.EINVAL
	case errors.Is(err, fs.ErrPermission):
		return syscall.EACCES
	}
	return syscall.EIO
}

func (n *node) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	n.touch()
	if n.isGs(name) {
		var st syscall.Stat_t
		if err := syscall.Lstat(n.m.opts.GsDir, &st); err != nil {
			return nil, gofs.ToErrno(err)
		}
		out.Attr.FromStat(&st)
		return n.GetChild(gsName), 0
	}
	p := childPath(n.fullPath(), name)
	done := n.m.beginRequest(ctx, "lookup", p)
	defer done()
	n.m.recordLookup(CallerPID(ctx), p)

	attr, err := n.m.layer.Stat(p)
	if err != nil {
		return nil, errno(err)
	}
	ino := n.m.inoFor(p, attr)
	gen := n.m.genFor(p, attr)
	modeBits := typeBits(attr.Kind)
	n.m.fillWithIno(attr, ino, &out.Attr)
	out.Generation = gen
	if existing := n.GetChild(name); existing != nil {
		sa := existing.StableAttr()
		if sa.Mode == modeBits && sa.Ino == ino && sa.Gen == gen {
			if cn, ok := existing.Operations().(*node); ok {
				cn.touch()
			}
			return existing, 0
		}
	}
	child := n.NewInode(ctx, &node{m: n.m}, gofs.StableAttr{Mode: modeBits, Ino: ino, Gen: gen})
	return child, 0
}

func (n *node) Getattr(ctx context.Context, fh gofs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	n.touch()
	if h, ok := fh.(*handle); ok && h.file != nil {
		p := h.currentPath()
		done := n.m.beginRequest(ctx, "getattr", p)
		defer done()

		info, err := h.file.Stat()
		if err != nil {
			return gofs.ToErrno(err)
		}
		mode := h.mode.Load()
		if !n.IsRoot() && n.Path(nil) != "" && n.m != nil && n.m.layer != nil {
			if m, ok := n.m.layer.FileMode(n.fullPath()); ok {
				mode = m
			}
		}
		if mode == 0 {
			mode = lazyfs.ModeFile
			if info.Mode()&0o111 != 0 {
				mode = lazyfs.ModeExecutable
			}
		}
		ino := n.StableAttr().Ino
		if ino == 0 {
			ino = h.ino
		}
		if ino == 0 {
			ino = inodeFor(n.fullPath())
		}
		n.m.fillWithIno(lazyfs.Attr{
			Kind:    lazyfs.KindFile,
			Mode:    mode,
			Size:    info.Size(),
			ModTime: info.ModTime(),
		}, ino, &out.Attr)
		return 0
	}
	if !n.IsRoot() && n.Path(nil) == "" {
		return syscall.ENOENT
	}
	p := n.fullPath()
	done := n.m.beginRequest(ctx, "getattr", p)
	defer done()

	attr, err := n.m.layer.Stat(p)
	if err != nil {
		return errno(err)
	}
	n.m.fill(attr, p, &out.Attr)
	return 0
}

type dirEntryWithAttr struct {
	de   fuse.DirEntry
	attr lazyfs.Attr
	isGs bool
}

// dirHandle serves both READDIR and READDIRPLUS directly from a single
// lazyfs.ReadDir snapshot, implementing FileLookuper so READDIRPLUS fills
// EntryOut without issuing per-child Stat/Lookup calls back into lazyfs.
type dirHandle struct {
	node    *node
	entries []dirEntryWithAttr
	hasGs   bool
	idx     int
	last    int
}

var (
	_ gofs.FileReaddirenter = (*dirHandle)(nil)
	_ gofs.FileLookuper     = (*dirHandle)(nil)
	_ gofs.FileSeekdirer    = (*dirHandle)(nil)
	_ gofs.FileReleasedirer = (*dirHandle)(nil)
)

func (n *node) OpendirHandle(ctx context.Context, flags uint32) (gofs.FileHandle, uint32, syscall.Errno) {
	n.touch()
	dirPath := n.fullPath()
	done := n.m.beginRequest(ctx, "opendir", dirPath)
	defer done()

	entries, err := n.m.layer.ReadDir(dirPath)
	if err != nil {
		return nil, 0, errno(err)
	}
	hasGs := n.IsRoot() && n.m.gs != nil
	list := make([]dirEntryWithAttr, 0, len(entries)+1)
	if hasGs {
		list = append(list, dirEntryWithAttr{
			de:   fuse.DirEntry{Name: gsName, Mode: syscall.S_IFDIR},
			isGs: true,
		})
	}
	for _, entry := range entries {
		ino := n.m.inoFor(childPath(dirPath, entry.Name), entry.Attr)
		list = append(list, dirEntryWithAttr{
			de:   fuse.DirEntry{Name: entry.Name, Mode: typeBits(entry.Kind), Ino: ino},
			attr: entry.Attr,
		})
	}
	return &dirHandle{node: n, entries: list, hasGs: hasGs, last: -1}, platformDirOpenFlags(n.m.opts), 0
}

func (h *dirHandle) Readdirent(ctx context.Context) (*fuse.DirEntry, syscall.Errno) {
	if h.idx >= len(h.entries) {
		return nil, 0
	}
	h.last = h.idx
	de := h.entries[h.idx].de
	h.idx++
	de.Off = uint64(h.idx)
	return &de, 0
}

func (h *dirHandle) Seekdir(ctx context.Context, off uint64) syscall.Errno {
	idx := int(off)
	if idx < 0 || idx > len(h.entries) {
		return syscall.EINVAL
	}
	h.idx = idx
	h.last = -1
	return 0
}

func (h *dirHandle) Releasedir(ctx context.Context, releaseFlags uint32) {}

func (h *dirHandle) findEntry(name string) *dirEntryWithAttr {
	if h.last >= 0 && h.last < len(h.entries) && h.entries[h.last].de.Name == name {
		return &h.entries[h.last]
	}
	start := 0
	if h.hasGs {
		if len(h.entries) > 0 && h.entries[0].de.Name == name {
			return &h.entries[0]
		}
		start = 1
	}
	rest := h.entries[start:]
	i := sort.Search(len(rest), func(i int) bool { return rest[i].de.Name >= name })
	if i < len(rest) && rest[i].de.Name == name {
		return &rest[i]
	}
	return nil
}

func (h *dirHandle) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	h.node.touch()
	entry := h.findEntry(name)
	if entry == nil || entry.isGs {
		return h.node.Lookup(ctx, name, out)
	}
	p := childPath(h.node.fullPath(), name)
	h.node.m.recordLookup(CallerPID(ctx), p)

	ino := entry.de.Ino
	gen := h.node.m.genFor(p, entry.attr)
	modeBits := typeBits(entry.attr.Kind)
	h.node.m.fillWithIno(entry.attr, ino, &out.Attr)
	out.Generation = gen
	if child := h.node.GetChild(name); child != nil {
		sa := child.StableAttr()
		if sa.Mode == modeBits && sa.Ino == ino && sa.Gen == gen {
			if cn, ok := child.Operations().(*node); ok {
				cn.touch()
			}
			return child, 0
		}
	}
	return h.node.NewInode(ctx, &node{m: h.node.m}, gofs.StableAttr{Mode: modeBits, Ino: ino, Gen: gen}), 0
}

func (n *node) Readdir(ctx context.Context) (gofs.DirStream, syscall.Errno) {
	n.touch()
	dirPath := n.fullPath()
	done := n.m.beginRequest(ctx, "readdir", dirPath)
	defer done()

	entries, err := n.m.layer.ReadDir(dirPath)
	if err != nil {
		return nil, errno(err)
	}
	list := make([]fuse.DirEntry, 0, len(entries)+1)
	if n.IsRoot() && n.m.gs != nil {
		list = append(list, fuse.DirEntry{Name: gsName, Mode: syscall.S_IFDIR})
	}
	for _, entry := range entries {
		list = append(list, fuse.DirEntry{Name: entry.Name, Mode: typeBits(entry.Kind), Ino: n.m.inoFor(childPath(dirPath, entry.Name), entry.Attr)})
	}
	return gofs.NewListDirStream(list), 0
}

func (n *node) Readlink(ctx context.Context) ([]byte, syscall.Errno) {
	n.touch()
	p := n.fullPath()
	done := n.m.beginRequest(ctx, "readlink", p)
	defer done()

	target, err := n.m.layer.Readlink(p)
	if err != nil {
		return nil, errno(err)
	}
	return []byte(target), 0
}

func (n *node) Statfs(ctx context.Context, out *fuse.StatfsOut) syscall.Errno {
	out.Bsize = 4096
	out.NameLen = 255
	return 0
}

func (n *node) Open(ctx context.Context, flags uint32) (gofs.FileHandle, uint32, syscall.Errno) {
	n.touch()
	p := n.fullPath()
	done := n.m.beginRequest(ctx, "open", p)
	defer done()

	pid := CallerPID(ctx)
	opCtx := WithCallerPID(ctx, pid)
	n.m.opens.Add(1)
	n.m.recordOpen(pid, p)

	attr, err := n.m.layer.Stat(p)
	if err != nil {
		return nil, 0, errno(err)
	}
	if attr.Kind != lazyfs.KindFile {
		return nil, 0, syscall.EINVAL
	}
	ino := n.StableAttr().Ino
	if ino == 0 {
		ino = n.m.inoFor(p, attr)
	}
	writing := flags&(syscall.O_WRONLY|syscall.O_RDWR) != 0
	if writing {
		if n.m.opts.ReadOnly {
			return nil, 0, syscall.EROFS
		}
		// The first write copies the base content up; with O_TRUNC there is
		// nothing to copy.
		local, err := n.m.layer.OpenWritable(opCtx, p, flags&syscall.O_TRUNC != 0)
		if err != nil {
			n.m.recordError(pid, p, err)
			return nil, 0, errno(err)
		}
		return n.openLocalForNode(local, flags, attr.Mode, ino, n, p)
	}
	if attr.Local {
		return n.openLocalForNode(attr.LocalPath, flags, attr.Mode, ino, n, p)
	}
	if n.m.fetcher == nil {
		return nil, 0, syscall.EIO
	}
	local, fetched, err := n.m.fetcher.Fetch(opCtx, p, attr)
	if err != nil {
		n.m.recordError(pid, p, err)
		return nil, 0, errno(err)
	}
	if fetched {
		n.m.fetches.Add(1)
		n.m.recordFetch(pid, p)
	}
	file, err := os.Open(local)
	if err != nil {
		n.m.recordError(pid, p, err)
		return nil, 0, syscall.EIO
	}
	// Base content changes only when gs restore or a sync swaps it, and both
	// tell the kernel; until then it may keep the pages.
	return newHandleWithNode(file, false, attr.Mode, ino, n, p), fuse.FOPEN_KEEP_CACHE, 0
}

// openLocal opens a local layer file for reading or writing without following
// symlinks.
func (n *node) openLocal(local string, flags uint32) (gofs.FileHandle, uint32, syscall.Errno) {
	return n.openLocalWithAttr(local, flags, 0, 0)
}

func (n *node) openLocalWithAttr(local string, flags uint32, fileMode uint32, ino uint64) (gofs.FileHandle, uint32, syscall.Errno) {
	return n.openLocalForNode(local, flags, fileMode, ino, n, "")
}

func (n *node) openLocalForNode(local string, flags uint32, fileMode uint32, ino uint64, owner *node, p string) (gofs.FileHandle, uint32, syscall.Errno) {
	mode := os.O_RDONLY
	switch flags & syscall.O_ACCMODE {
	case syscall.O_WRONLY:
		mode = os.O_WRONLY
	case syscall.O_RDWR:
		mode = os.O_RDWR
	}
	file, err := os.OpenFile(local, mode|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, 0, gofs.ToErrno(err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, 0, gofs.ToErrno(err)
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, 0, syscall.EINVAL
	}
	// Edits through FUSE update the kernel page cache directly, and external
	// layer changes (Rebase/Switch/Restore) call Invalidate/InvalidatePaths
	// which send NotifyContent(0, 0); keep cached pages across opens.
	return newHandleWithNode(file, true, fileMode, ino, owner, p), fuse.FOPEN_KEEP_CACHE, 0
}

//go:build linux || darwin

package fusefs

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"gitslice.io/gitslice/client/lazyfs"
	"golang.org/x/sys/unix"
)

// ErrTakeoverUnsupported is returned when FUSE /dev/fuse takeover is not
// supported on the current platform or mount driver (for example, macFUSE on
// Darwin).
var ErrTakeoverUnsupported = errors.New("fusefs: takeover is not supported on this platform")

const takeoverStateVersion = 1

// TakeoverState holds the serializable JSON metadata needed to hand off a live
// /dev/fuse connection to a new process without unmounting the mountpoint.
type TakeoverState struct {
	Version    int                   `json:"version"`
	MountPoint string                `json:"mount_point"`
	FsName     string                `json:"fs_name,omitempty"`
	ReadOnly   bool                  `json:"read_only,omitempty"`
	UID        uint32                `json:"uid,omitempty"`
	GID        uint32                `json:"gid,omitempty"`
	MaxWrite   int                   `json:"max_write,omitempty"`
	InitInRaw  []byte                `json:"init_in_raw,omitempty"`
	RootGen    uint64                `json:"root_gen,omitempty"`
	GenSeq     uint64                `json:"gen_seq,omitempty"`
	PathGen    map[string]uint64     `json:"path_gen,omitempty"`
	SubtreeGen map[string]uint64     `json:"subtree_gen,omitempty"`
	Inodes     []TakeoverInodeRecord `json:"inodes,omitempty"`
	OpenFiles  []TakeoverFileRecord  `json:"open_files,omitempty"`
}

// TakeoverInodeRecord captures a single kernel-referenced FUSE node across a
// daemon takeover.
type TakeoverInodeRecord struct {
	NodeID      uint64 `json:"node_id"`
	Path        string `json:"path"`
	Ino         uint64 `json:"ino"`
	Gen         uint64 `json:"gen"`
	Mode        uint32 `json:"mode"`
	LookupCount uint64 `json:"lookup_count"`
}

// TakeoverFileRecord captures an open FUSE file or directory handle across a
// daemon takeover.
type TakeoverFileRecord struct {
	Fh     uint64 `json:"fh"`
	NodeID uint64 `json:"node_id"`
	Path   string `json:"path"`
	Flags  uint32 `json:"flags"`
	IsDir  bool   `json:"is_dir,omitempty"`
}

const (
	fuseOpReadlink    = uint32(5)
	fuseOpRead        = uint32(15)
	fuseOpGetXAttr    = uint32(22)
	fuseOpListXAttr   = uint32(23)
	fuseOpInit        = uint32(26)
	fuseOpReadDir     = uint32(28)
	fuseOpIoctl       = uint32(39)
	fuseOpReadDirPlus = uint32(44)

	fuseNotifyInvalInode = int32(2)
	fuseNotifyInvalEntry = int32(3)
	fuseNotifyDelete     = int32(6)

	fuseOutHeaderSize = int(unsafe.Sizeof(fuse.OutHeader{}))
	fuseEntryOutSize  = int(unsafe.Sizeof(fuse.EntryOut{}))
	fuseDirentSize    = 24 // uint64 Ino + uint64 Off + uint32 NameLen + uint32 Typ

	minOutBufSize = 128*1024 + 4096
	maxOutBufSize = 16*1024*1024 + 4096
)

// callbackProxy forwards gofs.ServerCallbacks to a session attached after
// gofs.NewNodeFS constructs the rawBridge.
type callbackProxy struct {
	mu sync.RWMutex
	cb gofs.ServerCallbacks
}

func (p *callbackProxy) set(cb gofs.ServerCallbacks) {
	p.mu.Lock()
	p.cb = cb
	p.mu.Unlock()
}

func (p *callbackProxy) get() gofs.ServerCallbacks {
	p.mu.RLock()
	cb := p.cb
	p.mu.RUnlock()
	return cb
}

func (p *callbackProxy) DeleteNotify(parent, child uint64, name string) fuse.Status {
	if cb := p.get(); cb != nil {
		return cb.DeleteNotify(parent, child, name)
	}
	return fuse.ENOSYS
}

func (p *callbackProxy) EntryNotify(parent uint64, name string) fuse.Status {
	if cb := p.get(); cb != nil {
		return cb.EntryNotify(parent, name)
	}
	return fuse.ENOSYS
}

func (p *callbackProxy) InodeNotify(node uint64, off, length int64) fuse.Status {
	if cb := p.get(); cb != nil {
		return cb.InodeNotify(node, off, length)
	}
	return fuse.ENOSYS
}

func (p *callbackProxy) InodeRetrieveCache(node uint64, offset int64, dest []byte) (int, fuse.Status) {
	if cb := p.get(); cb != nil {
		return cb.InodeRetrieveCache(node, offset, dest)
	}
	return 0, fuse.ENOSYS
}

func (p *callbackProxy) InodeNotifyStoreCache(node uint64, offset int64, data []byte) fuse.Status {
	if cb := p.get(); cb != nil {
		return cb.InodeNotifyStoreCache(node, offset, data)
	}
	return fuse.ENOSYS
}

type trackedNode struct {
	extID        uint64
	localID      uint64
	path         string
	ino          uint64
	gen          uint64
	mode         uint32
	extLookups   uint64
	localLookups uint64
}

type trackedFile struct {
	extFh     uint64
	localFh   uint64
	extNodeID uint64
	path      string
	flags     uint32
	isDir     bool
}

// takeoverRawFS wraps gofs.NewNodeFS (a fuse.RawFileSystem) to track live
// kernel-referenced NodeIDs, lookup counts, and open file handles, and to remap
// external (kernel) IDs to fresh internal rawBridge IDs after a takeover.
type takeoverRawFS struct {
	inner fuse.RawFileSystem

	mu        sync.RWMutex
	byExt     map[uint64]*trackedNode
	byLocal   map[uint64]*trackedNode
	fhByExt   map[uint64]*trackedFile
	fhByLocal map[uint64]*trackedFile
	nextExtID uint64
	nextExtFh uint64
	remapping bool // true after adopting TakeoverState so fresh local IDs allocate disjoint external IDs
}

func newTakeoverRawFS(inner fuse.RawFileSystem) *takeoverRawFS {
	root := &trackedNode{
		extID:        fuse.FUSE_ROOT_ID,
		localID:      fuse.FUSE_ROOT_ID,
		path:         "/",
		ino:          fuse.FUSE_ROOT_ID,
		mode:         syscall.S_IFDIR,
		extLookups:   1,
		localLookups: 1,
	}
	return &takeoverRawFS{
		inner:     inner,
		byExt:     map[uint64]*trackedNode{fuse.FUSE_ROOT_ID: root},
		byLocal:   map[uint64]*trackedNode{fuse.FUSE_ROOT_ID: root},
		fhByExt:   make(map[uint64]*trackedFile),
		fhByLocal: make(map[uint64]*trackedFile),
		nextExtID: 2,
		nextExtFh: 1,
	}
}

func (t *takeoverRawFS) toLocalNode(extID uint64) (uint64, string, bool) {
	if extID == fuse.FUSE_ROOT_ID {
		return fuse.FUSE_ROOT_ID, "/", true
	}
	t.mu.RLock()
	rec := t.byExt[extID]
	t.mu.RUnlock()
	if rec == nil {
		return 0, "", false
	}
	return rec.localID, rec.path, true
}

func (t *takeoverRawFS) toExternalNode(localID uint64) (uint64, bool) {
	if localID == fuse.FUSE_ROOT_ID {
		return fuse.FUSE_ROOT_ID, true
	}
	t.mu.RLock()
	rec := t.byLocal[localID]
	t.mu.RUnlock()
	if rec == nil {
		return 0, false
	}
	return rec.extID, true
}

func (t *takeoverRawFS) toLocalFh(extFh uint64) (uint64, bool) {
	if extFh == 0 {
		return 0, true
	}
	t.mu.RLock()
	rec := t.fhByExt[extFh]
	t.mu.RUnlock()
	if rec == nil {
		return 0, false
	}
	return rec.localFh, true
}

func (t *takeoverRawFS) onLookupOut(localID uint64, p string, ino, gen uint64, mode uint32) uint64 {
	if localID == 0 {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if rec, ok := t.byLocal[localID]; ok {
		rec.extLookups++
		rec.localLookups++
		if p != "" {
			rec.path = p
		}
		if ino != 0 {
			rec.ino = ino
		}
		rec.gen = gen
		if mode != 0 {
			rec.mode = mode & syscall.S_IFMT
		}
		return rec.extID
	}
	var extID uint64
	if !t.remapping {
		extID = localID
		if extID >= t.nextExtID {
			t.nextExtID = extID + 1
		}
	} else {
		extID = t.nextExtID
		t.nextExtID++
		for t.byExt[extID] != nil {
			extID = t.nextExtID
			t.nextExtID++
		}
	}
	rec := &trackedNode{
		extID:        extID,
		localID:      localID,
		path:         p,
		ino:          ino,
		gen:          gen,
		mode:         mode & syscall.S_IFMT,
		extLookups:   1,
		localLookups: 1,
	}
	t.byExt[extID] = rec
	t.byLocal[localID] = rec
	return extID
}

func (t *takeoverRawFS) onOpenOut(localFh, extNodeID uint64, p string, flags uint32, isDir bool) uint64 {
	if localFh == 0 {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var extFh uint64
	if !t.remapping {
		extFh = localFh
		if extFh >= t.nextExtFh {
			t.nextExtFh = extFh + 1
		}
	} else {
		extFh = t.nextExtFh
		t.nextExtFh++
		for t.fhByExt[extFh] != nil {
			extFh = t.nextExtFh
			t.nextExtFh++
		}
	}
	rec := &trackedFile{
		extFh:     extFh,
		localFh:   localFh,
		extNodeID: extNodeID,
		path:      p,
		flags:     flags,
		isDir:     isDir,
	}
	t.fhByExt[extFh] = rec
	t.fhByLocal[localFh] = rec
	return extFh
}

func (t *takeoverRawFS) onReleaseFh(extFh uint64) (uint64, bool) {
	if extFh == 0 {
		return 0, true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	rec, ok := t.fhByExt[extFh]
	if !ok {
		return 0, false
	}
	delete(t.fhByExt, extFh)
	delete(t.fhByLocal, rec.localFh)
	return rec.localFh, true
}

func (t *takeoverRawFS) onUnlink(p string) {
	norm := normalizeInvalPath(p)
	t.mu.Lock()
	for _, rec := range t.byExt {
		if rec.extID != fuse.FUSE_ROOT_ID && rec.path == norm {
			rec.path = ""
		}
	}
	t.mu.Unlock()
}

func (t *takeoverRawFS) onRename(oldPath, newPath string) {
	oldNorm := normalizeInvalPath(oldPath)
	newNorm := normalizeInvalPath(newPath)
	if oldNorm == newNorm {
		return
	}
	oldPrefix := oldNorm + "/"
	newPrefix := newNorm + "/"

	t.mu.Lock()
	defer t.mu.Unlock()
	// Clear any tracked node(s) overwritten at newPath before relocating oldPath,
	// so snapshot/restore never emits duplicate paths aliasing an unlinked inode
	// onto the live target.
	for _, rec := range t.byExt {
		if rec.extID == fuse.FUSE_ROOT_ID {
			continue
		}
		if rec.path == newNorm || strings.HasPrefix(rec.path, newPrefix) {
			rec.path = ""
		}
	}
	for _, f := range t.fhByExt {
		if f.path == newNorm || strings.HasPrefix(f.path, newPrefix) {
			f.path = ""
		}
	}
	for _, rec := range t.byExt {
		if rec.extID == fuse.FUSE_ROOT_ID {
			continue
		}
		if rec.path == oldNorm {
			rec.path = newNorm
		} else if strings.HasPrefix(rec.path, oldPrefix) {
			rec.path = newNorm + strings.TrimPrefix(rec.path, oldNorm)
		}
	}
	for _, f := range t.fhByExt {
		if f.path == oldNorm {
			f.path = newNorm
		} else if strings.HasPrefix(f.path, oldPrefix) {
			f.path = newNorm + strings.TrimPrefix(f.path, oldNorm)
		}
	}
}

func (t *takeoverRawFS) snapshot() ([]TakeoverInodeRecord, []TakeoverFileRecord) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	inodes := make([]TakeoverInodeRecord, 0, len(t.byExt))
	for _, rec := range t.byExt {
		if rec.extID == fuse.FUSE_ROOT_ID || rec.extLookups == 0 || rec.path == "" {
			continue
		}
		inodes = append(inodes, TakeoverInodeRecord{
			NodeID:      rec.extID,
			Path:        rec.path,
			Ino:         rec.ino,
			Gen:         rec.gen,
			Mode:        rec.mode,
			LookupCount: rec.extLookups,
		})
	}
	sort.Slice(inodes, func(i, j int) bool {
		di, dj := strings.Count(inodes[i].Path, "/"), strings.Count(inodes[j].Path, "/")
		if di != dj {
			return di < dj
		}
		if inodes[i].Path != inodes[j].Path {
			return inodes[i].Path < inodes[j].Path
		}
		return inodes[i].NodeID < inodes[j].NodeID
	})

	files := make([]TakeoverFileRecord, 0, len(t.fhByExt))
	for _, f := range t.fhByExt {
		files = append(files, TakeoverFileRecord{
			Fh:     f.extFh,
			NodeID: f.extNodeID,
			Path:   f.path,
			Flags:  f.flags,
			IsDir:  f.isDir,
		})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Fh < files[j].Fh })
	return inodes, files
}

// restore replays saved inode paths and open file handles into the fresh inner
// rawBridge and installs external-to-local ID mappings.
func (t *takeoverRawFS) restore(inodes []TakeoverInodeRecord, files []TakeoverFileRecord) {
	t.mu.Lock()
	t.remapping = true
	t.mu.Unlock()

	sorted := make([]TakeoverInodeRecord, len(inodes))
	copy(sorted, inodes)
	sort.Slice(sorted, func(i, j int) bool {
		pi, pj := normalizeInvalPath(sorted[i].Path), normalizeInvalPath(sorted[j].Path)
		di, dj := strings.Count(pi, "/"), strings.Count(pj, "/")
		if di != dj {
			return di < dj
		}
		if pi != pj {
			return pi < pj
		}
		return sorted[i].NodeID < sorted[j].NodeID
	})

	pathToLocal := map[string]uint64{"/": fuse.FUSE_ROOT_ID}
	tempDirs := make(map[uint64]string)
	cancel := make(chan struct{})

	// Ensure every intermediate directory along a saved path is looked up into
	// the new rawBridge so Lookup finds the parent inode. Temporary lookups not
	// adopted into t.byLocal are forgotten once restore finishes.
	var ensureDir func(dir string) (uint64, bool)
	ensureDir = func(dir string) (uint64, bool) {
		norm := normalizeInvalPath(dir)
		if id, ok := pathToLocal[norm]; ok {
			return id, true
		}
		parentDir := path.Dir(norm)
		parentLocal, ok := ensureDir(parentDir)
		if !ok {
			return 0, false
		}
		var out fuse.EntryOut
		hdr := fuse.InHeader{NodeId: parentLocal}
		if st := t.inner.Lookup(cancel, &hdr, path.Base(norm), &out); st != fuse.OK || out.NodeId == 0 {
			return 0, false
		}
		pathToLocal[norm] = out.NodeId
		tempDirs[out.NodeId] = norm
		return out.NodeId, true
	}

	var maxExtID uint64 = fuse.FUSE_ROOT_ID
	for _, rec := range sorted {
		if rec.NodeID > maxExtID {
			maxExtID = rec.NodeID
		}
		if rec.NodeID <= fuse.FUSE_ROOT_ID || rec.Path == "" || rec.Path == "/" {
			continue
		}
		norm := normalizeInvalPath(rec.Path)
		parentLocal, ok := ensureDir(path.Dir(norm))
		if !ok {
			continue
		}
		var out fuse.EntryOut
		hdr := fuse.InHeader{NodeId: parentLocal}
		st := t.inner.Lookup(cancel, &hdr, path.Base(norm), &out)
		if st != fuse.OK || out.NodeId == 0 {
			continue
		}
		t.mu.Lock()
		if t.byLocal[out.NodeId] != nil || t.byExt[rec.NodeID] != nil {
			t.mu.Unlock()
			t.inner.Forget(out.NodeId, 1)
			continue
		}
		if _, wasTemp := tempDirs[out.NodeId]; wasTemp {
			delete(tempDirs, out.NodeId)
			t.inner.Forget(out.NodeId, 1)
		}
		pathToLocal[norm] = out.NodeId
		lookups := rec.LookupCount
		if lookups == 0 {
			lookups = 1
		}
		tr := &trackedNode{
			extID:        rec.NodeID,
			localID:      out.NodeId,
			path:         norm,
			ino:          out.Attr.Ino,
			gen:          out.Generation,
			mode:         out.Attr.Mode & syscall.S_IFMT,
			extLookups:   lookups,
			localLookups: 1,
		}
		t.byExt[rec.NodeID] = tr
		t.byLocal[out.NodeId] = tr
		t.mu.Unlock()
	}

	// Release temporary lookup references taken by ensureDir for intermediate
	// directories that were not themselves present in TakeoverState.Inodes
	// (deepest-first so childless branches clean up cleanly).
	if len(tempDirs) > 0 {
		type tempDir struct {
			id   uint64
			path string
		}
		toForget := make([]tempDir, 0, len(tempDirs))
		t.mu.RLock()
		for id, p := range tempDirs {
			if t.byLocal[id] == nil {
				toForget = append(toForget, tempDir{id: id, path: p})
			}
		}
		t.mu.RUnlock()
		sort.Slice(toForget, func(i, j int) bool {
			return strings.Count(toForget[i].path, "/") > strings.Count(toForget[j].path, "/")
		})
		for _, td := range toForget {
			t.inner.Forget(td.id, 1)
		}
	}

	var maxExtFh uint64
	for _, f := range files {
		if f.Fh > maxExtFh {
			maxExtFh = f.Fh
		}
		localNodeID, _, ok := t.toLocalNode(f.NodeID)
		if !ok {
			continue
		}
		// Never truncate or re-create an already-open file during takeover.
		reopenFlags := f.Flags &^ uint32(syscall.O_TRUNC|syscall.O_CREAT|syscall.O_EXCL)
		in := fuse.OpenIn{
			InHeader: fuse.InHeader{NodeId: localNodeID},
			Flags:    reopenFlags,
		}
		var out fuse.OpenOut
		var st fuse.Status
		if f.IsDir {
			st = t.inner.OpenDir(cancel, &in, &out)
		} else {
			st = t.inner.Open(cancel, &in, &out)
		}
		if st != fuse.OK || out.Fh == 0 {
			continue
		}
		t.mu.Lock()
		tf := &trackedFile{
			extFh:     f.Fh,
			localFh:   out.Fh,
			extNodeID: f.NodeID,
			path:      f.Path,
			flags:     reopenFlags,
			isDir:     f.IsDir,
		}
		t.fhByExt[f.Fh] = tf
		t.fhByLocal[out.Fh] = tf
		t.mu.Unlock()
	}

	t.mu.Lock()
	if maxExtID+1 > t.nextExtID {
		t.nextExtID = maxExtID + 1
	}
	if maxExtFh+1 > t.nextExtFh {
		t.nextExtFh = maxExtFh + 1
	}
	t.mu.Unlock()
}

// releaseAllOpenFiles closes every restored open file/directory handle in the
// inner rawBridge (used to avoid leaking backing FDs when MountFromTakeover
// fails after restore).
func (t *takeoverRawFS) releaseAllOpenFiles() {
	t.mu.Lock()
	files := make([]*trackedFile, 0, len(t.fhByExt))
	for _, f := range t.fhByExt {
		files = append(files, f)
	}
	clear(t.fhByExt)
	clear(t.fhByLocal)
	t.mu.Unlock()

	cancel := make(chan struct{})
	for _, f := range files {
		localNodeID, _, ok := t.toLocalNode(f.extNodeID)
		if !ok {
			continue
		}
		in := fuse.ReleaseIn{
			InHeader: fuse.InHeader{NodeId: localNodeID},
			Fh:       f.localFh,
		}
		if f.isDir {
			t.inner.ReleaseDir(&in)
		} else {
			t.inner.Release(cancel, &in)
		}
	}
}

func (t *takeoverRawFS) String() string      { return t.inner.String() }
func (t *takeoverRawFS) SetDebug(debug bool) { t.inner.SetDebug(debug) }
func (t *takeoverRawFS) Init(s *fuse.Server) { t.inner.Init(s) }
func (t *takeoverRawFS) OnUnmount()          { t.inner.OnUnmount() }

func (t *takeoverRawFS) Lookup(cancel <-chan struct{}, header *fuse.InHeader, name string, out *fuse.EntryOut) fuse.Status {
	localParent, parentPath, ok := t.toLocalNode(header.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	hdr := *header
	hdr.NodeId = localParent
	st := t.inner.Lookup(cancel, &hdr, name, out)
	if st == fuse.OK && out.NodeId != 0 {
		var p string
		switch name {
		case ".":
			p = parentPath
		case "..":
			p = path.Dir(parentPath)
		default:
			p = childPath(parentPath, name)
		}
		out.NodeId = t.onLookupOut(out.NodeId, p, out.Attr.Ino, out.Generation, out.Attr.Mode)
	}
	return st
}

func (t *takeoverRawFS) Forget(nodeid, nlookup uint64) {
	if nodeid == fuse.FUSE_ROOT_ID {
		return
	}
	t.mu.Lock()
	rec := t.byExt[nodeid]
	if rec == nil {
		t.mu.Unlock()
		return
	}
	if nlookup >= rec.extLookups {
		rec.extLookups = 0
	} else {
		rec.extLookups -= nlookup
	}
	if rec.extLookups > 0 {
		t.mu.Unlock()
		return
	}
	localID := rec.localID
	localLookups := rec.localLookups
	delete(t.byExt, nodeid)
	delete(t.byLocal, localID)
	t.mu.Unlock()

	if localLookups > 0 {
		t.inner.Forget(localID, localLookups)
	}
}

func (t *takeoverRawFS) GetAttr(cancel <-chan struct{}, input *fuse.GetAttrIn, out *fuse.AttrOut) fuse.Status {
	localID, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	in := *input
	in.NodeId = localID
	if in.Flags()&fuse.FUSE_GETATTR_FH != 0 && in.Fh_ != 0 {
		localFh, ok := t.toLocalFh(in.Fh_)
		if !ok {
			return fuse.EBADF
		}
		in.Fh_ = localFh
	}
	return t.inner.GetAttr(cancel, &in, out)
}

func (t *takeoverRawFS) SetAttr(cancel <-chan struct{}, input *fuse.SetAttrIn, out *fuse.AttrOut) fuse.Status {
	localID, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	in := *input
	in.NodeId = localID
	if in.Valid&fuse.FATTR_FH != 0 && in.Fh != 0 {
		localFh, ok := t.toLocalFh(in.Fh)
		if !ok {
			return fuse.EBADF
		}
		in.Fh = localFh
	}
	return t.inner.SetAttr(cancel, &in, out)
}

func (t *takeoverRawFS) Mknod(cancel <-chan struct{}, input *fuse.MknodIn, name string, out *fuse.EntryOut) fuse.Status {
	localParent, parentPath, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	in := *input
	in.NodeId = localParent
	st := t.inner.Mknod(cancel, &in, name, out)
	if st == fuse.OK && out.NodeId != 0 {
		out.NodeId = t.onLookupOut(out.NodeId, childPath(parentPath, name), out.Attr.Ino, out.Generation, out.Attr.Mode)
	}
	return st
}

func (t *takeoverRawFS) Mkdir(cancel <-chan struct{}, input *fuse.MkdirIn, name string, out *fuse.EntryOut) fuse.Status {
	localParent, parentPath, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	in := *input
	in.NodeId = localParent
	st := t.inner.Mkdir(cancel, &in, name, out)
	if st == fuse.OK && out.NodeId != 0 {
		out.NodeId = t.onLookupOut(out.NodeId, childPath(parentPath, name), out.Attr.Ino, out.Generation, out.Attr.Mode)
	}
	return st
}

func (t *takeoverRawFS) Unlink(cancel <-chan struct{}, header *fuse.InHeader, name string) fuse.Status {
	localParent, parentPath, ok := t.toLocalNode(header.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	hdr := *header
	hdr.NodeId = localParent
	st := t.inner.Unlink(cancel, &hdr, name)
	if st == fuse.OK {
		t.onUnlink(childPath(parentPath, name))
	}
	return st
}

func (t *takeoverRawFS) Rmdir(cancel <-chan struct{}, header *fuse.InHeader, name string) fuse.Status {
	localParent, parentPath, ok := t.toLocalNode(header.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	hdr := *header
	hdr.NodeId = localParent
	st := t.inner.Rmdir(cancel, &hdr, name)
	if st == fuse.OK {
		t.onUnlink(childPath(parentPath, name))
	}
	return st
}

func (t *takeoverRawFS) Rename(cancel <-chan struct{}, input *fuse.RenameIn, oldName, newName string) fuse.Status {
	localOldDir, oldDirPath, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	localNewDir, newDirPath, ok := t.toLocalNode(input.Newdir)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	in := *input
	in.NodeId = localOldDir
	in.Newdir = localNewDir
	st := t.inner.Rename(cancel, &in, oldName, newName)
	if st == fuse.OK {
		t.onRename(childPath(oldDirPath, oldName), childPath(newDirPath, newName))
	}
	return st
}

func (t *takeoverRawFS) Link(cancel <-chan struct{}, input *fuse.LinkIn, filename string, out *fuse.EntryOut) fuse.Status {
	localParent, parentPath, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	localOld, _, ok := t.toLocalNode(input.Oldnodeid)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	in := *input
	in.NodeId = localParent
	in.Oldnodeid = localOld
	st := t.inner.Link(cancel, &in, filename, out)
	if st == fuse.OK && out.NodeId != 0 {
		out.NodeId = t.onLookupOut(out.NodeId, childPath(parentPath, filename), out.Attr.Ino, out.Generation, out.Attr.Mode)
	}
	return st
}

func (t *takeoverRawFS) Symlink(cancel <-chan struct{}, header *fuse.InHeader, pointedTo, linkName string, out *fuse.EntryOut) fuse.Status {
	localParent, parentPath, ok := t.toLocalNode(header.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	hdr := *header
	hdr.NodeId = localParent
	st := t.inner.Symlink(cancel, &hdr, pointedTo, linkName, out)
	if st == fuse.OK && out.NodeId != 0 {
		out.NodeId = t.onLookupOut(out.NodeId, childPath(parentPath, linkName), out.Attr.Ino, out.Generation, out.Attr.Mode)
	}
	return st
}

func (t *takeoverRawFS) Readlink(cancel <-chan struct{}, header *fuse.InHeader) ([]byte, fuse.Status) {
	localID, _, ok := t.toLocalNode(header.NodeId)
	if !ok {
		return nil, fuse.Status(syscall.ESTALE)
	}
	hdr := *header
	hdr.NodeId = localID
	return t.inner.Readlink(cancel, &hdr)
}

func (t *takeoverRawFS) Access(cancel <-chan struct{}, input *fuse.AccessIn) fuse.Status {
	localID, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	in := *input
	in.NodeId = localID
	return t.inner.Access(cancel, &in)
}

func (t *takeoverRawFS) GetXAttr(cancel <-chan struct{}, header *fuse.InHeader, attr string, dest []byte) (uint32, fuse.Status) {
	localID, _, ok := t.toLocalNode(header.NodeId)
	if !ok {
		return 0, fuse.Status(syscall.ESTALE)
	}
	hdr := *header
	hdr.NodeId = localID
	return t.inner.GetXAttr(cancel, &hdr, attr, dest)
}

func (t *takeoverRawFS) ListXAttr(cancel <-chan struct{}, header *fuse.InHeader, dest []byte) (uint32, fuse.Status) {
	localID, _, ok := t.toLocalNode(header.NodeId)
	if !ok {
		return 0, fuse.Status(syscall.ESTALE)
	}
	hdr := *header
	hdr.NodeId = localID
	return t.inner.ListXAttr(cancel, &hdr, dest)
}

func (t *takeoverRawFS) SetXAttr(cancel <-chan struct{}, input *fuse.SetXAttrIn, attr string, data []byte) fuse.Status {
	localID, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	in := *input
	in.NodeId = localID
	return t.inner.SetXAttr(cancel, &in, attr, data)
}

func (t *takeoverRawFS) RemoveXAttr(cancel <-chan struct{}, header *fuse.InHeader, attr string) fuse.Status {
	localID, _, ok := t.toLocalNode(header.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	hdr := *header
	hdr.NodeId = localID
	return t.inner.RemoveXAttr(cancel, &hdr, attr)
}

func (t *takeoverRawFS) Create(cancel <-chan struct{}, input *fuse.CreateIn, name string, out *fuse.CreateOut) fuse.Status {
	localParent, parentPath, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	in := *input
	in.NodeId = localParent
	st := t.inner.Create(cancel, &in, name, out)
	if st == fuse.OK {
		p := childPath(parentPath, name)
		extID := t.onLookupOut(out.EntryOut.NodeId, p, out.Attr.Ino, out.Generation, out.Attr.Mode)
		out.EntryOut.NodeId = extID
		if out.OpenOut.Fh != 0 {
			out.OpenOut.Fh = t.onOpenOut(out.OpenOut.Fh, extID, p, input.Flags, false)
		}
	}
	return st
}

func (t *takeoverRawFS) Tmpfile(cancel <-chan struct{}, input *fuse.CreateIn, out *fuse.CreateOut) fuse.Status {
	localParent, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	in := *input
	in.NodeId = localParent
	st := t.inner.Tmpfile(cancel, &in, out)
	if st == fuse.OK {
		extID := t.onLookupOut(out.EntryOut.NodeId, "", out.Attr.Ino, out.Generation, out.Attr.Mode)
		out.EntryOut.NodeId = extID
		if out.OpenOut.Fh != 0 {
			out.OpenOut.Fh = t.onOpenOut(out.OpenOut.Fh, extID, "", input.Flags, false)
		}
	}
	return st
}

func (t *takeoverRawFS) Open(cancel <-chan struct{}, input *fuse.OpenIn, out *fuse.OpenOut) fuse.Status {
	localID, p, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	in := *input
	in.NodeId = localID
	st := t.inner.Open(cancel, &in, out)
	if st == fuse.OK && out.Fh != 0 {
		out.Fh = t.onOpenOut(out.Fh, input.NodeId, p, input.Flags, false)
	}
	return st
}

func (t *takeoverRawFS) Read(cancel <-chan struct{}, input *fuse.ReadIn, buf []byte) (fuse.ReadResult, fuse.Status) {
	localID, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return nil, fuse.Status(syscall.ESTALE)
	}
	localFh, ok := t.toLocalFh(input.Fh)
	if !ok {
		return nil, fuse.EBADF
	}
	in := *input
	in.NodeId = localID
	in.Fh = localFh
	return t.inner.Read(cancel, &in, buf)
}

func (t *takeoverRawFS) Lseek(cancel <-chan struct{}, input *fuse.LseekIn, out *fuse.LseekOut) fuse.Status {
	localID, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	localFh, ok := t.toLocalFh(input.Fh)
	if !ok {
		return fuse.EBADF
	}
	in := *input
	in.NodeId = localID
	in.Fh = localFh
	return t.inner.Lseek(cancel, &in, out)
}

func (t *takeoverRawFS) GetLk(cancel <-chan struct{}, input *fuse.LkIn, out *fuse.LkOut) fuse.Status {
	localID, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	localFh, ok := t.toLocalFh(input.Fh)
	if !ok {
		return fuse.EBADF
	}
	in := *input
	in.NodeId = localID
	in.Fh = localFh
	return t.inner.GetLk(cancel, &in, out)
}

func (t *takeoverRawFS) SetLk(cancel <-chan struct{}, input *fuse.LkIn) fuse.Status {
	localID, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	localFh, ok := t.toLocalFh(input.Fh)
	if !ok {
		return fuse.EBADF
	}
	in := *input
	in.NodeId = localID
	in.Fh = localFh
	return t.inner.SetLk(cancel, &in)
}

func (t *takeoverRawFS) SetLkw(cancel <-chan struct{}, input *fuse.LkIn) fuse.Status {
	localID, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	localFh, ok := t.toLocalFh(input.Fh)
	if !ok {
		return fuse.EBADF
	}
	in := *input
	in.NodeId = localID
	in.Fh = localFh
	return t.inner.SetLkw(cancel, &in)
}

func (t *takeoverRawFS) Release(cancel <-chan struct{}, input *fuse.ReleaseIn) {
	localID, _, ok := t.toLocalNode(input.NodeId)
	localFh, fhOK := t.onReleaseFh(input.Fh)
	if !ok || !fhOK {
		return
	}
	in := *input
	in.NodeId = localID
	in.Fh = localFh
	t.inner.Release(cancel, &in)
}

func (t *takeoverRawFS) Write(cancel <-chan struct{}, input *fuse.WriteIn, data []byte) (uint32, fuse.Status) {
	localID, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return 0, fuse.Status(syscall.ESTALE)
	}
	localFh, ok := t.toLocalFh(input.Fh)
	if !ok {
		return 0, fuse.EBADF
	}
	in := *input
	in.NodeId = localID
	in.Fh = localFh
	return t.inner.Write(cancel, &in, data)
}

func (t *takeoverRawFS) Writev(cancel <-chan struct{}, input *fuse.WriteIn, data [][]byte) (uint32, fuse.Status) {
	localID, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return 0, fuse.Status(syscall.ESTALE)
	}
	localFh, ok := t.toLocalFh(input.Fh)
	if !ok {
		return 0, fuse.EBADF
	}
	in := *input
	in.NodeId = localID
	in.Fh = localFh
	return t.inner.Writev(cancel, &in, data)
}

func (t *takeoverRawFS) CopyFileRange(cancel <-chan struct{}, input *fuse.CopyFileRangeIn) (uint32, fuse.Status) {
	localIn, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return 0, fuse.Status(syscall.ESTALE)
	}
	localOut, _, ok := t.toLocalNode(input.NodeIdOut)
	if !ok {
		return 0, fuse.Status(syscall.ESTALE)
	}
	fhIn, ok := t.toLocalFh(input.FhIn)
	if !ok {
		return 0, fuse.EBADF
	}
	fhOut, ok := t.toLocalFh(input.FhOut)
	if !ok {
		return 0, fuse.EBADF
	}
	in := *input
	in.NodeId = localIn
	in.NodeIdOut = localOut
	in.FhIn = fhIn
	in.FhOut = fhOut
	return t.inner.CopyFileRange(cancel, &in)
}

func (t *takeoverRawFS) Ioctl(cancel <-chan struct{}, input *fuse.IoctlIn, inbuf []byte, output *fuse.IoctlOut, outbuf []byte) fuse.Status {
	localID, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	localFh, ok := t.toLocalFh(input.Fh)
	if !ok {
		return fuse.EBADF
	}
	in := *input
	in.NodeId = localID
	in.Fh = localFh
	return t.inner.Ioctl(cancel, &in, inbuf, output, outbuf)
}

func (t *takeoverRawFS) Flush(cancel <-chan struct{}, input *fuse.FlushIn) fuse.Status {
	localID, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	localFh, ok := t.toLocalFh(input.Fh)
	if !ok {
		return fuse.EBADF
	}
	in := *input
	in.NodeId = localID
	in.Fh = localFh
	return t.inner.Flush(cancel, &in)
}

func (t *takeoverRawFS) Fsync(cancel <-chan struct{}, input *fuse.FsyncIn) fuse.Status {
	localID, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	localFh, ok := t.toLocalFh(input.Fh)
	if !ok {
		return fuse.EBADF
	}
	in := *input
	in.NodeId = localID
	in.Fh = localFh
	return t.inner.Fsync(cancel, &in)
}

func (t *takeoverRawFS) Fallocate(cancel <-chan struct{}, input *fuse.FallocateIn) fuse.Status {
	localID, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	localFh, ok := t.toLocalFh(input.Fh)
	if !ok {
		return fuse.EBADF
	}
	in := *input
	in.NodeId = localID
	in.Fh = localFh
	return t.inner.Fallocate(cancel, &in)
}

func (t *takeoverRawFS) OpenDir(cancel <-chan struct{}, input *fuse.OpenIn, out *fuse.OpenOut) fuse.Status {
	localID, p, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	in := *input
	in.NodeId = localID
	st := t.inner.OpenDir(cancel, &in, out)
	if st == fuse.OK && out.Fh != 0 {
		out.Fh = t.onOpenOut(out.Fh, input.NodeId, p, input.Flags, true)
	}
	return st
}

func (t *takeoverRawFS) ReadDir(cancel <-chan struct{}, input *fuse.ReadIn, out *fuse.DirEntryList) fuse.Status {
	localID, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	localFh, ok := t.toLocalFh(input.Fh)
	if !ok {
		return fuse.EBADF
	}
	in := *input
	in.NodeId = localID
	in.Fh = localFh
	return t.inner.ReadDir(cancel, &in, out)
}

func (t *takeoverRawFS) ReadDirPlus(cancel <-chan struct{}, input *fuse.ReadIn, out *fuse.DirEntryList) fuse.Status {
	localID, dirPath, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	localFh, ok := t.toLocalFh(input.Fh)
	if !ok {
		return fuse.EBADF
	}
	in := *input
	in.NodeId = localID
	in.Fh = localFh
	st := t.inner.ReadDirPlus(cancel, &in, out)
	if st == fuse.OK {
		t.remapReadDirPlus(dirPath, out.Bytes())
	}
	return st
}

// remapReadDirPlus walks serialized READDIRPLUS entries in place, registering
// lookup counts and rewriting each EntryOut.NodeId to its external NodeId.
func (t *takeoverRawFS) remapReadDirPlus(dirPath string, buf []byte) {
	pos := 0
	for pos+fuseEntryOutSize+fuseDirentSize <= len(buf) {
		entryBuf := buf[pos : pos+fuseEntryOutSize]
		direntBuf := buf[pos+fuseEntryOutSize : pos+fuseEntryOutSize+fuseDirentSize]
		nameLen := int(binary.LittleEndian.Uint32(direntBuf[16:20]))
		nameStart := pos + fuseEntryOutSize + fuseDirentSize
		nameEnd := nameStart + nameLen
		if nameEnd > len(buf) {
			break
		}
		name := string(buf[nameStart:nameEnd])
		localNodeID := binary.LittleEndian.Uint64(entryBuf[0:8])
		if name != "." && name != ".." && localNodeID != 0 {
			gen := binary.LittleEndian.Uint64(entryBuf[8:16])
			ino := binary.LittleEndian.Uint64(direntBuf[0:8])
			typ := binary.LittleEndian.Uint32(direntBuf[20:24])
			extID := t.onLookupOut(localNodeID, childPath(dirPath, name), ino, gen, typ<<12)
			binary.LittleEndian.PutUint64(entryBuf[0:8], extID)
		}
		paddedDirent := (fuseDirentSize + nameLen + 7) &^ 7
		pos += fuseEntryOutSize + paddedDirent
	}
}

func (t *takeoverRawFS) ReleaseDir(input *fuse.ReleaseIn) {
	localID, _, ok := t.toLocalNode(input.NodeId)
	localFh, fhOK := t.onReleaseFh(input.Fh)
	if !ok || !fhOK {
		return
	}
	in := *input
	in.NodeId = localID
	in.Fh = localFh
	t.inner.ReleaseDir(&in)
}

func (t *takeoverRawFS) FsyncDir(cancel <-chan struct{}, input *fuse.FsyncIn) fuse.Status {
	localID, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	localFh, ok := t.toLocalFh(input.Fh)
	if !ok {
		return fuse.EBADF
	}
	in := *input
	in.NodeId = localID
	in.Fh = localFh
	return t.inner.FsyncDir(cancel, &in)
}

func (t *takeoverRawFS) StatFs(cancel <-chan struct{}, input *fuse.InHeader, out *fuse.StatfsOut) fuse.Status {
	localID, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	hdr := *input
	hdr.NodeId = localID
	return t.inner.StatFs(cancel, &hdr, out)
}

func (t *takeoverRawFS) Statx(cancel <-chan struct{}, input *fuse.StatxIn, out *fuse.StatxOut) fuse.Status {
	localID, _, ok := t.toLocalNode(input.NodeId)
	if !ok {
		return fuse.Status(syscall.ESTALE)
	}
	in := *input
	in.NodeId = localID
	if in.Fh != 0 {
		localFh, ok := t.toLocalFh(in.Fh)
		if !ok {
			return fuse.EBADF
		}
		in.Fh = localFh
	}
	return t.inner.Statx(cancel, &in, out)
}

type sessionState int

const (
	sessionRunning sessionState = iota
	sessionPausing
	sessionPaused
	sessionStopped
)

// devFuseSession drives a fuse.ProtocolServer directly over a pollable,
// non-blocking /dev/fuse file descriptor (or packet socketpair in tests).
// Because reads are gated on unix.Poll(fuseFD, pausePipe), ExportTakeover can
// stop reading cleanly with zero stolen requests and without unmounting.
type devFuseSession struct {
	mountPoint string
	opts       Options
	maxWrite   int
	unmountFn  func(dir string) error

	raw *takeoverRawFS
	ps  *fuse.ProtocolServer

	fdMu   sync.RWMutex
	fuseFD int

	mu         sync.Mutex
	state      sessionState
	running    atomic.Bool
	pauseR     *os.File
	pauseW     *os.File
	readerDone chan struct{}
	initInRaw  []byte

	inflightWG sync.WaitGroup
	initOnce   sync.Once
	initDoneCh chan struct{}
	doneOnce   sync.Once
	doneCh     chan struct{}
	unmountEnd sync.Once

	readPool sync.Pool
	outPool  sync.Pool
}

// Compile-time check that devFuseSession satisfies gofs.ServerCallbacks so
// Inode.NotifyEntry / NotifyContent / NotifyDelete write directly to fuseFD.
var _ gofs.ServerCallbacks = (*devFuseSession)(nil)

func newDevFuseSession(dir string, fuseFD int, opts Options, maxWrite int, unmountFn func(string) error) (*devFuseSession, error) {
	if err := unix.SetNonblock(fuseFD, true); err != nil {
		return nil, fmt.Errorf("fusefs: set nonblock on fuse fd: %w", err)
	}
	syscall.CloseOnExec(fuseFD)

	if maxWrite <= 0 {
		maxWrite = DefaultMaxWrite
	}
	readBufSize := maxWrite + 4096
	if readBufSize < 16384 {
		readBufSize = 16384
	}
	outBufSize := maxWrite + 4096
	if outBufSize < minOutBufSize {
		outBufSize = minOutBufSize
	}

	s := &devFuseSession{
		mountPoint: dir,
		opts:       opts,
		maxWrite:   maxWrite,
		unmountFn:  unmountFn,
		fuseFD:     fuseFD,
		state:      sessionPaused,
		initDoneCh: make(chan struct{}),
		doneCh:     make(chan struct{}),
	}
	s.readPool.New = func() any { return make([]byte, readBufSize) }
	s.outPool.New = func() any { return make([]byte, outBufSize) }
	return s, nil
}

func (s *devFuseSession) bind(raw *takeoverRawFS, ps *fuse.ProtocolServer) {
	s.raw = raw
	s.ps = ps
}

func (s *devFuseSession) start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == sessionStopped {
		return errors.New("fusefs: session already stopped")
	}
	if s.state == sessionRunning {
		return nil
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return err
	}
	rd := make(chan struct{})
	s.pauseR = pr
	s.pauseW = pw
	s.readerDone = rd
	s.state = sessionRunning
	s.running.Store(true)
	go s.readLoop(pr, rd)
	return nil
}

// replayInit feeds saved FUSE_INIT bytes locally into ProtocolServer without
// writing to fuseFD, restoring kernelSettings and negotiatedFlags on takeover.
func (s *devFuseSession) replayInit(initInRaw []byte) error {
	if len(initInRaw) == 0 {
		s.initOnce.Do(func() { close(s.initDoneCh) })
		return nil
	}
	s.mu.Lock()
	s.initInRaw = append([]byte(nil), initInRaw...)
	s.mu.Unlock()

	outBuf := s.outPool.Get().([]byte)
	defer s.outPool.Put(outBuf)
	n, st := s.ps.HandleRequest([][]byte{initInRaw}, [][]byte{outBuf})
	if st != fuse.OK {
		return fmt.Errorf("fusefs: replay FUSE_INIT failed: %v", st)
	}
	if n >= fuseOutHeaderSize {
		if replyStatus := int32(binary.LittleEndian.Uint32(outBuf[4:8])); replyStatus != 0 {
			return fmt.Errorf("fusefs: replay FUSE_INIT rejected: %v", fuse.Status(-replyStatus))
		}
	}
	s.initOnce.Do(func() { close(s.initDoneCh) })
	return nil
}

func (s *devFuseSession) waitInit(ctx context.Context) error {
	select {
	case <-s.initDoneCh:
		return nil
	case <-s.doneCh:
		return errors.New("fusefs: FUSE session exited before INIT")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *devFuseSession) readLoop(pauseR *os.File, readerDone chan struct{}) {
	defer close(readerDone)
	pauseFD := int32(pauseR.Fd())

	for {
		s.fdMu.RLock()
		fd := s.fuseFD
		s.fdMu.RUnlock()
		if fd < 0 {
			return
		}

		fds := []unix.PollFd{
			{Fd: int32(fd), Events: unix.POLLIN},
			{Fd: pauseFD, Events: unix.POLLIN},
		}
		_, err := unix.Poll(fds, -1)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			s.markExited()
			return
		}
		// Always check the pause pipe first so ExportTakeover / Detach never
		// steal a pending request from fuseFD.
		if fds[1].Revents != 0 {
			return
		}
		if fds[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 && fds[0].Revents&unix.POLLIN == 0 {
			s.markExited()
			return
		}
		if fds[0].Revents&unix.POLLIN == 0 {
			continue
		}

		buf := s.readPool.Get().([]byte)
		n, rerr := s.readOnce(buf)
		if rerr != nil {
			s.readPool.Put(buf)
			if rerr == syscall.EAGAIN || rerr == syscall.EINTR || rerr == syscall.ENOENT {
				continue
			}
			s.markExited()
			return
		}
		if n == 0 {
			s.readPool.Put(buf)
			s.markExited()
			return
		}
		if n >= 8 && binary.LittleEndian.Uint32(buf[4:8]) == fuseOpInit {
			s.mu.Lock()
			s.initInRaw = append([]byte(nil), buf[:n]...)
			s.mu.Unlock()
			s.handlePacket(buf[:n])
			s.readPool.Put(buf)
			s.initOnce.Do(func() { close(s.initDoneCh) })
			continue
		}
		s.inflightWG.Add(1)
		go func(b []byte, size int) {
			defer s.inflightWG.Done()
			defer s.readPool.Put(b)
			s.handlePacket(b[:size])
		}(buf, n)
	}
}

func (s *devFuseSession) readOnce(buf []byte) (int, error) {
	s.fdMu.RLock()
	defer s.fdMu.RUnlock()
	if s.fuseFD < 0 {
		return 0, syscall.EBADF
	}
	return syscall.Read(s.fuseFD, buf)
}

func (s *devFuseSession) writeReply(pkt []byte) syscall.Errno {
	for {
		s.fdMu.RLock()
		fd := s.fuseFD
		if fd < 0 {
			s.fdMu.RUnlock()
			return syscall.EBADF
		}
		_, err := syscall.Write(fd, pkt)
		s.fdMu.RUnlock()
		if err == nil {
			return 0
		}
		if err == syscall.EINTR {
			continue
		}
		if err == syscall.EAGAIN {
			time.Sleep(time.Millisecond)
			continue
		}
		if errno, ok := err.(syscall.Errno); ok {
			return errno
		}
		return syscall.EIO
	}
}

// requiredOutBufSize returns the minimum output buffer size needed for
// ProtocolServer.HandleRequest to serialize the reply to pkt.
func requiredOutBufSize(pkt []byte) int {
	const headerAndStruct = 4096
	if len(pkt) < int(unsafe.Sizeof(fuse.InHeader{})) {
		return headerAndStruct
	}
	opcode := binary.LittleEndian.Uint32(pkt[4:8])
	var payload uint32
	switch opcode {
	case fuseOpRead, fuseOpReadDir, fuseOpReadDirPlus:
		off := int(unsafe.Offsetof(fuse.ReadIn{}.Size))
		if len(pkt) >= off+4 {
			payload = binary.LittleEndian.Uint32(pkt[off : off+4])
		}
	case fuseOpGetXAttr, fuseOpListXAttr:
		off := int(unsafe.Offsetof(fuse.GetXAttrIn{}.Size))
		if len(pkt) >= off+4 {
			payload = binary.LittleEndian.Uint32(pkt[off : off+4])
		}
	case fuseOpIoctl:
		off := int(unsafe.Offsetof(fuse.IoctlIn{}.OutSize))
		if len(pkt) >= off+4 {
			payload = binary.LittleEndian.Uint32(pkt[off : off+4])
		}
	case fuseOpReadlink:
		payload = 4096
	}
	need := headerAndStruct + int(payload)
	if need > maxOutBufSize {
		need = maxOutBufSize
	}
	return need
}

func (s *devFuseSession) handlePacket(pkt []byte) {
	need := requiredOutBufSize(pkt)
	pooled := s.outPool.Get().([]byte)
	outBuf := pooled
	if len(outBuf) < need {
		outBuf = make([]byte, need)
	}
	defer s.outPool.Put(pooled)

	n, st := s.ps.HandleRequest([][]byte{pkt}, [][]byte{outBuf})
	if st != fuse.OK {
		if len(pkt) >= 16 {
			// Synthesize an error OutHeader when HandleRequest itself returns
			// a transport-level error before writing OutHeader.
			unique := binary.LittleEndian.Uint64(pkt[8:16])
			var hdr [16]byte
			binary.LittleEndian.PutUint32(hdr[0:4], 16)
			binary.LittleEndian.PutUint32(hdr[4:8], uint32(-int32(st)))
			binary.LittleEndian.PutUint64(hdr[8:16], unique)
			_ = s.writeReply(hdr[:])
		}
		return
	}
	if n == 0 {
		return
	}
	_ = s.writeReply(outBuf[:n])
}

func (s *devFuseSession) markExited() {
	s.mu.Lock()
	if s.state == sessionStopped {
		s.mu.Unlock()
		return
	}
	s.state = sessionStopped
	s.running.Store(false)
	pr, pw := s.pauseR, s.pauseW
	s.pauseR, s.pauseW = nil, nil
	s.mu.Unlock()

	if pw != nil {
		_ = pw.Close()
	}
	if pr != nil {
		_ = pr.Close()
	}

	s.inflightWG.Wait()
	s.closeFuseFD()
	s.unmountEnd.Do(func() {
		if s.raw != nil {
			s.raw.OnUnmount()
		}
	})
	s.doneOnce.Do(func() { close(s.doneCh) })
}

func (s *devFuseSession) closeFuseFD() {
	s.fdMu.Lock()
	fd := s.fuseFD
	s.fuseFD = -1
	s.fdMu.Unlock()
	if fd >= 0 {
		_ = syscall.Close(fd)
	}
}

func (s *devFuseSession) pause() error {
	s.mu.Lock()
	if s.state != sessionRunning {
		st := s.state
		s.mu.Unlock()
		if st == sessionPaused {
			return nil
		}
		return errors.New("fusefs: session is not running")
	}
	s.state = sessionPausing
	s.running.Store(false)
	pr, pw, rd := s.pauseR, s.pauseW, s.readerDone
	s.pauseR, s.pauseW, s.readerDone = nil, nil, nil
	s.mu.Unlock()

	if pw != nil {
		_ = pw.Close()
	}
	if rd != nil {
		<-rd
	}
	if pr != nil {
		_ = pr.Close()
	}
	s.inflightWG.Wait()

	s.mu.Lock()
	if s.state == sessionPausing {
		s.state = sessionPaused
	}
	stopped := s.state == sessionStopped
	s.mu.Unlock()
	if stopped {
		return syscall.ENODEV
	}
	return nil
}

func (s *devFuseSession) resume() error {
	s.mu.Lock()
	if s.state != sessionPaused {
		s.mu.Unlock()
		return errors.New("fusefs: session is not paused for takeover")
	}
	s.mu.Unlock()
	return s.start()
}

func (s *devFuseSession) detach() error {
	_ = s.pause()
	s.mu.Lock()
	if s.state == sessionStopped {
		s.mu.Unlock()
		return nil
	}
	s.state = sessionStopped
	s.running.Store(false)
	s.mu.Unlock()

	s.closeFuseFD()
	s.unmountEnd.Do(func() {
		if s.raw != nil {
			s.raw.OnUnmount()
		}
	})
	s.doneOnce.Do(func() { close(s.doneCh) })
	return nil
}

func (s *devFuseSession) unmount() error {
	if s.unmountFn != nil && s.mountPoint != "" {
		var err error
		delay := time.Duration(0)
		for try := 0; try < 5; try++ {
			err = s.unmountFn(s.mountPoint)
			if err == nil {
				break
			}
			delay = 2*delay + 5*time.Millisecond
			time.Sleep(delay)
		}
		if err != nil {
			return err
		}
	}
	return s.detach()
}

func (s *devFuseSession) wait() {
	<-s.doneCh
}

func dupFDCloexec(fd int) (int, error) {
	if fd < 0 {
		return -1, syscall.EBADF
	}
	dupFD, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
	if err == nil {
		return dupFD, nil
	}
	dupFD, err = syscall.Dup(fd)
	if err != nil {
		return -1, err
	}
	syscall.CloseOnExec(dupFD)
	return dupFD, nil
}

func (s *devFuseSession) export(m *mount) (int, []byte, error) {
	if err := s.pause(); err != nil {
		return -1, nil, err
	}

	s.fdMu.RLock()
	fd := s.fuseFD
	s.fdMu.RUnlock()
	if fd < 0 {
		return -1, nil, syscall.EBADF
	}

	dupFD, err := dupFDCloexec(fd)
	if err != nil {
		_ = s.resume()
		return -1, nil, err
	}

	s.mu.Lock()
	initRaw := append([]byte(nil), s.initInRaw...)
	s.mu.Unlock()

	rootGen, genSeq, pathGen, subtreeGen := m.snapshotGen()
	inodes, openFiles := s.raw.snapshot()
	st := TakeoverState{
		Version:    takeoverStateVersion,
		MountPoint: s.mountPoint,
		FsName:     s.opts.FsName,
		ReadOnly:   s.opts.ReadOnly,
		UID:        s.opts.UID,
		GID:        s.opts.GID,
		MaxWrite:   s.maxWrite,
		InitInRaw:  initRaw,
		RootGen:    rootGen,
		GenSeq:     genSeq,
		PathGen:    pathGen,
		SubtreeGen: subtreeGen,
		Inodes:     inodes,
		OpenFiles:  openFiles,
	}
	rawJSON, err := json.Marshal(st)
	if err != nil {
		_ = syscall.Close(dupFD)
		_ = s.resume()
		return -1, nil, err
	}
	return dupFD, rawJSON, nil
}

// --- gofs.ServerCallbacks (kernel reverse notifications over fuseFD) ---

func (s *devFuseSession) EntryNotify(parent uint64, name string) fuse.Status {
	if !s.running.Load() {
		return fuse.ENODEV
	}
	extParent, ok := s.raw.toExternalNode(parent)
	if !ok {
		return fuse.ENOENT
	}
	const bodySize = 16 // uint64 Parent + uint32 NameLen + uint32 Flags
	total := fuseOutHeaderSize + bodySize + len(name) + 1
	pkt := make([]byte, total)
	binary.LittleEndian.PutUint32(pkt[0:4], uint32(total))
	binary.LittleEndian.PutUint32(pkt[4:8], uint32(fuseNotifyInvalEntry))
	binary.LittleEndian.PutUint64(pkt[8:16], 0)
	binary.LittleEndian.PutUint64(pkt[16:24], extParent)
	binary.LittleEndian.PutUint32(pkt[24:28], uint32(len(name)))
	binary.LittleEndian.PutUint32(pkt[28:32], 0)
	copy(pkt[32:], name)
	pkt[total-1] = 0
	return s.notifyErrnoToStatus(s.writeReply(pkt))
}

func (s *devFuseSession) InodeNotify(node uint64, off int64, length int64) fuse.Status {
	if !s.running.Load() {
		return fuse.ENODEV
	}
	extNode, ok := s.raw.toExternalNode(node)
	if !ok {
		return fuse.ENOENT
	}
	const bodySize = 24 // uint64 Ino + int64 Off + int64 Length
	total := fuseOutHeaderSize + bodySize
	var pkt [fuseOutHeaderSize + bodySize]byte
	binary.LittleEndian.PutUint32(pkt[0:4], uint32(total))
	binary.LittleEndian.PutUint32(pkt[4:8], uint32(fuseNotifyInvalInode))
	binary.LittleEndian.PutUint64(pkt[8:16], 0)
	binary.LittleEndian.PutUint64(pkt[16:24], extNode)
	binary.LittleEndian.PutUint64(pkt[24:32], uint64(off))
	binary.LittleEndian.PutUint64(pkt[32:40], uint64(length))
	return s.notifyErrnoToStatus(s.writeReply(pkt[:]))
}

func (s *devFuseSession) DeleteNotify(parent uint64, child uint64, name string) fuse.Status {
	if !s.running.Load() {
		return fuse.ENODEV
	}
	extParent, ok := s.raw.toExternalNode(parent)
	if !ok {
		return fuse.ENOENT
	}
	extChild, ok := s.raw.toExternalNode(child)
	if !ok {
		return fuse.ENOENT
	}
	const bodySize = 24 // uint64 Parent + uint64 Child + uint32 NameLen + uint32 Padding
	total := fuseOutHeaderSize + bodySize + len(name) + 1
	pkt := make([]byte, total)
	binary.LittleEndian.PutUint32(pkt[0:4], uint32(total))
	binary.LittleEndian.PutUint32(pkt[4:8], uint32(fuseNotifyDelete))
	binary.LittleEndian.PutUint64(pkt[8:16], 0)
	binary.LittleEndian.PutUint64(pkt[16:24], extParent)
	binary.LittleEndian.PutUint64(pkt[24:32], extChild)
	binary.LittleEndian.PutUint32(pkt[32:36], uint32(len(name)))
	binary.LittleEndian.PutUint32(pkt[36:40], 0)
	copy(pkt[40:], name)
	pkt[total-1] = 0
	return s.notifyErrnoToStatus(s.writeReply(pkt))
}

func (s *devFuseSession) InodeRetrieveCache(node uint64, offset int64, dest []byte) (int, fuse.Status) {
	return 0, fuse.ENOSYS
}

func (s *devFuseSession) InodeNotifyStoreCache(node uint64, offset int64, data []byte) fuse.Status {
	return fuse.ENOSYS
}

func (s *devFuseSession) notifyErrnoToStatus(errno syscall.Errno) fuse.Status {
	if errno == syscall.EINVAL {
		return fuse.ENOSYS
	}
	return fuse.Status(errno)
}

// mountFromTakeoverSession adopts an already-open /dev/fuse (or test packet
// socket) FD and serialized TakeoverState without remounting or waiting for
// FUSE_INIT. On error, fuseFD is left open for the caller to close.
func mountFromTakeoverSession(
	dir string,
	fuseFD int,
	state []byte,
	layer *lazyfs.FS,
	fetcher Fetcher,
	opts Options,
	unmountFn func(string) error,
) (*Mounted, error) {
	if fuseFD < 0 {
		return nil, fmt.Errorf("fusefs: invalid takeover fd %d", fuseFD)
	}
	var st TakeoverState
	if len(state) > 0 {
		if err := json.Unmarshal(state, &st); err != nil {
			return nil, fmt.Errorf("fusefs: decode takeover state: %w", err)
		}
		if st.Version != 0 && st.Version != takeoverStateVersion {
			return nil, fmt.Errorf("fusefs: unsupported takeover state version %d", st.Version)
		}
	}
	if opts.FsName == "" {
		opts.FsName = st.FsName
	}
	if opts.MaxWrite <= 0 && st.MaxWrite > 0 {
		opts.MaxWrite = st.MaxWrite
	}
	if opts.UID == 0 && st.UID != 0 {
		opts.UID = st.UID
	}
	if opts.GID == 0 && st.GID != 0 {
		opts.GID = st.GID
	}
	if !opts.ReadOnly && st.ReadOnly {
		opts.ReadOnly = true
	}

	m, err := newMountState(layer, fetcher, opts)
	if err != nil {
		return nil, err
	}
	if st.RootGen > 0 || st.GenSeq > 0 || len(st.PathGen) > 0 || len(st.SubtreeGen) > 0 {
		m.restoreGen(st.RootGen, st.GenSeq, st.PathGen, st.SubtreeGen)
	}

	gofsOpts := buildGoFSOptions(opts)
	session, err := newDevFuseSession(dir, fuseFD, opts, gofsOpts.MaxWrite, unmountFn)
	if err != nil {
		m.stopBackground()
		return nil, err
	}
	gofsOpts.ServerCallbacks = session

	root := &node{m: m}
	rawFS := gofs.NewNodeFS(root, gofsOpts)
	wrapped := newTakeoverRawFS(rawFS)
	wrapped.restore(st.Inodes, st.OpenFiles)

	ps := fuse.NewProtocolServer(wrapped, &gofsOpts.MountOptions)
	session.bind(wrapped, ps)

	mounted := &Mounted{
		m:       m,
		root:    root,
		session: session,
	}
	mounted.bindLifecycle()

	if err := session.replayInit(st.InitInRaw); err != nil {
		wrapped.releaseAllOpenFiles()
		mounted.stopBackground()
		return nil, err
	}
	if err := session.start(); err != nil {
		wrapped.releaseAllOpenFiles()
		mounted.stopBackground()
		return nil, err
	}

	return mounted, nil
}

// ExportTakeover pauses request serving without unmounting the mountpoint,
// drains in-flight requests and pending invalidations, duplicates the
// underlying /dev/fuse file descriptor (caller owns the returned FD), and
// returns the serialized JSON TakeoverState.
//
// On rollback before ACK, the caller should close the returned fuseFD and call
// ResumeTakeover(). After the new process ACKs adoption, the caller should call
// Detach() to close this instance's FD without unmounting.
func (m *Mounted) ExportTakeover() (fuseFD int, state []byte, err error) {
	if m == nil || m.session == nil {
		return -1, nil, ErrTakeoverUnsupported
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = m.FlushInvalidations(ctx)
	cancel()
	return m.session.export(m.m)
}

// ResumeTakeover restarts FUSE request serving on the kept /dev/fuse FD after
// an aborted ExportTakeover() rollback.
func (m *Mounted) ResumeTakeover() error {
	if m == nil || m.session == nil {
		return ErrTakeoverUnsupported
	}
	return m.session.resume()
}

// Detach stops serving, closes this mount's own /dev/fuse FD without
// unmounting the mountpoint, stops background workers, and unblocks Wait().
func (m *Mounted) Detach() error {
	if m == nil {
		return nil
	}
	if m.session == nil {
		return ErrTakeoverUnsupported
	}
	// Close fuseFD first so any concurrent notification fails immediately
	// rather than blocking stopBackground()/invalQueue.stop().
	err := m.session.detach()
	m.stopBackground()
	return err
}

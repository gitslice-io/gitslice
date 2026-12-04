package nfsfs

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"sort"
	"syscall"
	"time"

	"gitslice.io/gitslice/client/lazyfs"
)

// writeRecorder is optionally implemented by lazyfs.FS to record in-place
// writes to already-materialized local files in its change journal.
type writeRecorder interface {
	RecordWrite(p string)
}

func (s *Server) dispatchNFS(ctx context.Context, call rpcCall) []byte {
	switch call.Proc {
	case nfsProcNull:
		return encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 0).bytes()
	case nfsProcGetAttr:
		return s.handleGetAttr(call)
	case nfsProcSetAttr:
		return s.handleSetAttr(ctx, call)
	case nfsProcLookup:
		return s.handleLookup(call)
	case nfsProcAccess:
		return s.handleAccess(call)
	case nfsProcReadlink:
		return s.handleReadlink(call)
	case nfsProcRead:
		return s.handleRead(ctx, call)
	case nfsProcWrite:
		return s.handleWrite(ctx, call)
	case nfsProcCreate:
		return s.handleCreate(ctx, call)
	case nfsProcMkdir:
		return s.handleMkdir(call)
	case nfsProcSymlink:
		return s.handleSymlink(call)
	case nfsProcMknod:
		return s.handleMknod(call)
	case nfsProcRemove:
		return s.handleRemove(call)
	case nfsProcRmdir:
		return s.handleRmdir(call)
	case nfsProcRename:
		return s.handleRename(call)
	case nfsProcLink:
		return s.handleLink(call)
	case nfsProcReaddir:
		return s.handleReaddir(call)
	case nfsProcReaddirPlus:
		return s.handleReaddirPlus(call)
	case nfsProcFSStat:
		return s.handleFSStat(call)
	case nfsProcFSInfo:
		return s.handleFSInfo(call)
	case nfsProcPathConf:
		return s.handlePathConf(call)
	case nfsProcCommit:
		return s.handleCommit(call)
	default:
		return encodeRPCAcceptHeader(call.XID, rpcAcceptProcUnavail, 0).bytes()
	}
}

func mapError(err error) uint32 {
	switch {
	case err == nil:
		return nfs3OK
	case errors.Is(err, fs.ErrNotExist):
		return nfs3ErrNoent
	case errors.Is(err, lazyfs.ErrNotDir), errors.Is(err, syscall.ENOTDIR):
		return nfs3ErrNotDir
	case errors.Is(err, lazyfs.ErrIsDir), errors.Is(err, syscall.EISDIR):
		return nfs3ErrIsDir
	case errors.Is(err, lazyfs.ErrNotEmpty), errors.Is(err, syscall.ENOTEMPTY):
		return nfs3ErrNotEmpty
	case errors.Is(err, fs.ErrExist), errors.Is(err, syscall.EEXIST):
		return nfs3ErrExist
	case errors.Is(err, fs.ErrInvalid), errors.Is(err, syscall.EINVAL), errors.Is(err, syscall.ELOOP):
		return nfs3ErrInval
	case errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.EACCES):
		return nfs3ErrAcces
	case errors.Is(err, syscall.EPERM):
		return nfs3ErrPerm
	case errors.Is(err, syscall.EROFS):
		return nfs3ErrROFS
	case errors.Is(err, syscall.ENAMETOOLONG):
		return nfs3ErrNameTooLong
	case errors.Is(err, syscall.ENOSPC):
		return nfs3ErrNoSpc
	case errors.Is(err, syscall.EXDEV):
		return nfs3ErrXDev
	default:
		return nfs3ErrIO
	}
}

func createModeFromNFS(perm uint32) uint32 {
	if perm&0o111 != 0 {
		return lazyfs.ModeExecutable
	}
	return lazyfs.ModeFile
}

func (s *Server) repoFattr3(attr lazyfs.Attr, snap fhSnapshot) fattr3 {
	var ftype, mode, nlink uint32
	var size uint64

	switch attr.Kind {
	case lazyfs.KindDir:
		ftype = nf3Dir
		mode = 0o755
		nlink = 2
		if attr.Size > 0 {
			size = uint64(attr.Size)
		} else {
			size = 4096
		}
	case lazyfs.KindSymlink:
		ftype = nf3Lnk
		mode = 0o777
		nlink = 1
		if attr.Size > 0 {
			size = uint64(attr.Size)
		} else {
			size = uint64(len(attr.Target))
		}
	default:
		ftype = nf3Reg
		mode = 0o644
		if attr.Mode&0o111 != 0 {
			mode = 0o755
		}
		nlink = 1
		if attr.Size > 0 {
			size = uint64(attr.Size)
		}
	}

	used := ((size + 511) / 512) * 512
	mtime := s.started
	if !attr.ModTime.IsZero() {
		mtime = attr.ModTime.UTC()
	}
	if snap.hasMtime {
		mtime = snap.mtimeSet
	} else if snap.bumpTime.After(mtime) {
		mtime = snap.bumpTime
	}
	ctime := mtime
	if snap.bumpTime.After(ctime) {
		ctime = snap.bumpTime
	}

	return fattr3{
		Type:   ftype,
		Mode:   mode,
		Nlink:  nlink,
		UID:    s.opts.UID,
		GID:    s.opts.GID,
		Size:   size,
		Used:   used,
		FSID:   s.fsid,
		FileID: snap.id,
		Atime:  timeToNFS(mtime),
		Mtime:  timeToNFS(mtime),
		Ctime:  timeToNFS(ctime),
	}
}

func (s *Server) statSnapshot(snap fhSnapshot) (fattr3, lazyfs.Attr, uint32) {
	if snap.kind == handleGs {
		if s.gsRoot == nil {
			return fattr3{}, lazyfs.Attr{}, nfs3ErrStale
		}
		fa, st := s.gsStatFattr(snap)
		return fa, lazyfs.Attr{}, st
	}
	attr, err := s.layer.Stat(snap.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			s.handles.evictByID(snap.id)
			return fattr3{}, lazyfs.Attr{}, nfs3ErrStale
		}
		return fattr3{}, lazyfs.Attr{}, mapError(err)
	}
	if snap.id != rootHandleID && attr.Kind != snap.entryKind {
		s.handles.evictByID(snap.id)
		return fattr3{}, lazyfs.Attr{}, nfs3ErrStale
	}
	return s.repoFattr3(attr, snap), attr, nfs3OK
}

func (s *Server) resolveAndStat(fh []byte) (fhSnapshot, *fattr3, lazyfs.Attr, uint32) {
	snap, ok := s.handles.resolve(fh)
	if !ok {
		return fhSnapshot{}, nil, lazyfs.Attr{}, nfs3ErrStale
	}
	fa, attr, st := s.statSnapshot(snap)
	if st != nfs3OK {
		return snap, nil, lazyfs.Attr{}, st
	}
	return snap, &fa, attr, nfs3OK
}

// freshPostOpAttr re-reads the current handle snapshot (capturing any bumpTime
// or mtime updates applied during a mutation) and returns its post_op_attr.
func (s *Server) freshPostOpAttr(id uint64) *fattr3 {
	snap, ok := s.handles.getByID(id)
	if !ok {
		return nil
	}
	fa, _, st := s.statSnapshot(snap)
	if st != nfs3OK {
		return nil
	}
	return &fa
}

func (s *Server) handleGetAttr(call rpcCall) []byte {
	fh, err := call.Args.getOpaqueSlice(nfs3FHSize)
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	_, fa, _, st := s.resolveAndStat(fh)
	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 4+fattr3WireSize)
	enc.putUint32(st)
	if st == nfs3OK {
		enc.putFattr3(*fa)
	}
	return enc.bytes()
}

func (s *Server) handleSetAttr(ctx context.Context, call rpcCall) []byte {
	fh, err := call.Args.getOpaqueSlice(nfs3FHSize)
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	sa, err := call.Args.getSattr3()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	guardCheck, err := call.Args.getBool()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	var guardCtime nfstime3
	if guardCheck {
		if guardCtime, err = call.Args.getTime(); err != nil {
			return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
		}
	}

	snap, preFA, attr, st := s.resolveAndStat(fh)
	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
	if st != nfs3OK {
		enc.putUint32(st)
		enc.putWccData(nil, nil)
		return enc.bytes()
	}
	pre := preFA.wcc()

	if s.opts.ReadOnly {
		enc.putUint32(nfs3ErrROFS)
		enc.putWccData(pre, preFA)
		return enc.bytes()
	}
	if guardCheck && preFA.Ctime != guardCtime {
		enc.putUint32(nfs3ErrNotSync)
		enc.putWccData(pre, preFA)
		return enc.bytes()
	}

	if snap.kind == handleGs {
		var explicitMtime *time.Time
		if sa.SizeSet {
			if sa.Size > math.MaxInt64 {
				enc.putUint32(nfs3ErrFBig)
				enc.putWccData(pre, s.freshPostOpAttr(snap.id))
				return enc.bytes()
			}
			if err := s.gsTruncate(snap.path, int64(sa.Size)); err != nil {
				enc.putUint32(mapError(err))
				enc.putWccData(pre, s.freshPostOpAttr(snap.id))
				return enc.bytes()
			}
		}
		if sa.ModeSet {
			if err := s.gsChmod(snap.path, os.FileMode(sa.Mode&0o7777)); err != nil {
				enc.putUint32(mapError(err))
				enc.putWccData(pre, s.freshPostOpAttr(snap.id))
				return enc.bytes()
			}
		}
		if sa.AtimeHow != timeDontChange || sa.MtimeHow != timeDontChange {
			var serverNow time.Time
			if sa.AtimeHow == timeSetToServerTime || sa.MtimeHow == timeSetToServerTime {
				serverNow = s.handles.touchServerTime(snap.id)
			}
			atime := nfsToTime(preFA.Atime)
			mtime := nfsToTime(preFA.Mtime)
			if sa.AtimeHow == timeSetToServerTime {
				atime = serverNow
			} else if sa.AtimeHow == timeSetToClientTime {
				atime = nfsToTime(sa.Atime)
			}
			if sa.MtimeHow == timeSetToServerTime {
				mtime = serverNow
				explicitMtime = &mtime
			} else if sa.MtimeHow == timeSetToClientTime {
				mtime = nfsToTime(sa.Mtime)
				explicitMtime = &mtime
			}
			if err := s.gsChtimes(snap.path, atime, mtime); err != nil {
				enc.putUint32(mapError(err))
				enc.putWccData(pre, s.freshPostOpAttr(snap.id))
				return enc.bytes()
			}
		}
		if explicitMtime != nil {
			if sa.MtimeHow == timeSetToClientTime {
				s.handles.setMtime(snap.id, *explicitMtime)
			}
		} else {
			s.handles.touchEntry(snap.id, sa.SizeSet)
		}
		enc.putUint32(nfs3OK)
		enc.putWccData(pre, s.freshPostOpAttr(snap.id))
		return enc.bytes()
	}

	// Repository object SETATTR.
	if sa.SizeSet {
		if attr.Kind == lazyfs.KindDir {
			enc.putUint32(nfs3ErrIsDir)
			enc.putWccData(pre, preFA)
			return enc.bytes()
		}
		if attr.Kind != lazyfs.KindFile {
			enc.putUint32(nfs3ErrInval)
			enc.putWccData(pre, preFA)
			return enc.bytes()
		}
		if sa.Size > math.MaxInt64 {
			enc.putUint32(nfs3ErrFBig)
			enc.putWccData(pre, preFA)
			return enc.bytes()
		}
		if err := s.layer.Truncate(ctx, snap.path, int64(sa.Size)); err != nil {
			s.recordError(snap.path, err)
			enc.putUint32(mapError(err))
			enc.putWccData(pre, s.freshPostOpAttr(snap.id))
			return enc.bytes()
		}
	}
	if sa.ModeSet && snap.path != "/" {
		if err := s.layer.Chmod(snap.path, sa.Mode); err != nil {
			enc.putUint32(mapError(err))
			enc.putWccData(pre, s.freshPostOpAttr(snap.id))
			return enc.bytes()
		}
	}
	switch sa.MtimeHow {
	case timeSetToClientTime:
		s.handles.setMtime(snap.id, nfsToTime(sa.Mtime))
	case timeSetToServerTime:
		s.handles.touchServerTime(snap.id)
	default:
		if sa.SizeSet || sa.ModeSet || sa.UIDSet || sa.GIDSet || sa.AtimeHow != timeDontChange {
			s.handles.touchEntry(snap.id, sa.SizeSet)
		}
	}

	enc.putUint32(nfs3OK)
	enc.putWccData(pre, s.freshPostOpAttr(snap.id))
	return enc.bytes()
}

func (s *Server) handleLookup(call rpcCall) []byte {
	args, err := call.Args.getDiropArgs3()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}

	s.nsMu.RLock()
	defer s.nsMu.RUnlock()

	dirSnap, dirFA, _, st := s.resolveAndStat(args.DirFH)
	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 256)
	if st != nfs3OK {
		enc.putUint32(st)
		enc.putPostOpAttr(nil)
		return enc.bytes()
	}
	if dirFA.Type != nf3Dir {
		enc.putUint32(nfs3ErrNotDir)
		enc.putPostOpAttr(dirFA)
		return enc.bytes()
	}
	if nst := validateName(args.Name, true, 0); nst != nfs3OK {
		enc.putUint32(nst)
		enc.putPostOpAttr(dirFA)
		return enc.bytes()
	}

	// "." resolves to the directory itself.
	if args.Name == "." {
		enc.putUint32(nfs3OK)
		enc.putOpaque(s.handles.encode(dirSnap))
		enc.putPostOpAttr(dirFA)
		enc.putPostOpAttr(dirFA)
		return enc.bytes()
	}

	// ".." climbs safely and clamps at the export root.
	if args.Name == ".." {
		parentSnap, parentFA, pst := s.parentOf(dirSnap)
		if pst != nfs3OK {
			enc.putUint32(pst)
			enc.putPostOpAttr(dirFA)
			return enc.bytes()
		}
		enc.putUint32(nfs3OK)
		enc.putOpaque(s.handles.encode(parentSnap))
		enc.putPostOpAttr(&parentFA)
		enc.putPostOpAttr(dirFA)
		return enc.bytes()
	}

	// Root "/.gs" passthrough mount point.
	if dirSnap.id == rootHandleID && args.Name == gsName && s.gsRoot != nil {
		gsSnap := s.handles.ensureGs("", lazyfs.KindDir)
		gsFA, gst := s.gsStatFattr(gsSnap)
		if gst != nfs3OK {
			enc.putUint32(gst)
			enc.putPostOpAttr(dirFA)
			return enc.bytes()
		}
		enc.putUint32(nfs3OK)
		enc.putOpaque(s.handles.encode(gsSnap))
		enc.putPostOpAttr(&gsFA)
		enc.putPostOpAttr(dirFA)
		return enc.bytes()
	}

	if dirSnap.kind == handleGs {
		rel := gsJoin(dirSnap.path, args.Name)
		info, err := s.gsLstat(rel)
		if err != nil {
			enc.putUint32(mapError(err))
			enc.putPostOpAttr(dirFA)
			return enc.bytes()
		}
		childSnap := s.handles.ensureGs(rel, fileInfoToLazyKind(info))
		childFA := s.gsFattr3(info, childSnap)
		enc.putUint32(nfs3OK)
		enc.putOpaque(s.handles.encode(childSnap))
		enc.putPostOpAttr(&childFA)
		enc.putPostOpAttr(dirFA)
		return enc.bytes()
	}

	p := childRepoPath(dirSnap.path, args.Name)
	attr, err := s.layer.Stat(p)
	if err != nil {
		enc.putUint32(mapError(err))
		enc.putPostOpAttr(dirFA)
		return enc.bytes()
	}
	childSnap := s.handles.ensureRepo(p, attr.Kind)
	childFA := s.repoFattr3(attr, childSnap)
	enc.putUint32(nfs3OK)
	enc.putOpaque(s.handles.encode(childSnap))
	enc.putPostOpAttr(&childFA)
	enc.putPostOpAttr(dirFA)
	return enc.bytes()
}

func (s *Server) parentOf(dirSnap fhSnapshot) (fhSnapshot, fattr3, uint32) {
	if dirSnap.id == rootHandleID {
		fa, _, st := s.statSnapshot(dirSnap)
		return dirSnap, fa, st
	}
	if dirSnap.kind == handleGs {
		if dirSnap.path == "" {
			// Parent of /.gs is /.
			rootSnap, _ := s.handles.getByID(rootHandleID)
			fa, _, st := s.statSnapshot(rootSnap)
			return rootSnap, fa, st
		}
		pRel := gsParent(dirSnap.path)
		pSnap := s.handles.ensureGs(pRel, lazyfs.KindDir)
		fa, st := s.gsStatFattr(pSnap)
		return pSnap, fa, st
	}
	parentPath := parentRepoPath(dirSnap.path)
	pSnap := s.handles.ensureRepo(parentPath, lazyfs.KindDir)
	fa, _, st := s.statSnapshot(pSnap)
	return pSnap, fa, st
}

func (s *Server) handleAccess(call rpcCall) []byte {
	fh, err := call.Args.getOpaqueSlice(nfs3FHSize)
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	reqAccess, err := call.Args.getUint32()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}

	_, fa, _, st := s.resolveAndStat(fh)
	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
	if st != nfs3OK {
		enc.putUint32(st)
		enc.putPostOpAttr(nil)
		return enc.bytes()
	}

	var allowed uint32
	switch fa.Type {
	case nf3Dir:
		allowed = access3Read | access3Lookup
		if !s.opts.ReadOnly {
			allowed |= access3Modify | access3Extend | access3Delete
		}
	case nf3Lnk:
		allowed = access3Read
		if !s.opts.ReadOnly {
			allowed |= access3Modify | access3Extend
		}
	default:
		allowed = access3Read
		if fa.Mode&0o111 != 0 {
			allowed |= access3Execute
		}
		if !s.opts.ReadOnly {
			allowed |= access3Modify | access3Extend
		}
	}

	enc.putUint32(nfs3OK)
	enc.putPostOpAttr(fa)
	enc.putUint32(reqAccess & allowed)
	return enc.bytes()
}

func (s *Server) handleReadlink(call rpcCall) []byte {
	fh, err := call.Args.getOpaqueSlice(nfs3FHSize)
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}

	snap, fa, _, st := s.resolveAndStat(fh)
	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 192)
	if st != nfs3OK {
		enc.putUint32(st)
		enc.putPostOpAttr(nil)
		return enc.bytes()
	}
	if fa.Type != nf3Lnk {
		enc.putUint32(nfs3ErrInval)
		enc.putPostOpAttr(fa)
		return enc.bytes()
	}

	var target string
	if snap.kind == handleGs {
		full, err := s.gsSafeAbsPath(snap.path)
		if err != nil {
			enc.putUint32(mapError(err))
			enc.putPostOpAttr(fa)
			return enc.bytes()
		}
		target, err = os.Readlink(full)
		if err != nil {
			enc.putUint32(mapError(err))
			enc.putPostOpAttr(fa)
			return enc.bytes()
		}
	} else {
		var err error
		target, err = s.layer.Readlink(snap.path)
		if err != nil {
			enc.putUint32(mapError(err))
			enc.putPostOpAttr(fa)
			return enc.bytes()
		}
	}

	enc.putUint32(nfs3OK)
	enc.putPostOpAttr(fa)
	enc.putString(target)
	return enc.bytes()
}

func (s *Server) handleRead(ctx context.Context, call rpcCall) []byte {
	fh, err := call.Args.getOpaqueSlice(nfs3FHSize)
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	offset, err := call.Args.getUint64()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	count, err := call.Args.getUint32()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}

	snap, fa, attr, st := s.resolveAndStat(fh)
	if st != nfs3OK {
		enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 16)
		enc.putUint32(st)
		enc.putPostOpAttr(nil)
		return enc.bytes()
	}
	if fa.Type == nf3Dir {
		enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
		enc.putUint32(nfs3ErrIsDir)
		enc.putPostOpAttr(fa)
		return enc.bytes()
	}
	if fa.Type != nf3Reg {
		enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
		enc.putUint32(nfs3ErrInval)
		enc.putPostOpAttr(fa)
		return enc.bytes()
	}
	if offset > math.MaxInt64 {
		enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
		enc.putUint32(nfs3ErrInval)
		enc.putPostOpAttr(fa)
		return enc.bytes()
	}
	if count > nfs3MaxReadSize {
		count = nfs3MaxReadSize
	}

	s.opens.Add(1)

	var file *os.File
	if snap.kind == handleGs {
		f, err := s.gsRoot.OpenFile(snap.path, os.O_RDONLY|noFollowFlag, 0)
		if err != nil {
			s.recordError(snap.path, err)
			enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
			enc.putUint32(mapError(err))
			enc.putPostOpAttr(fa)
			return enc.bytes()
		}
		file = f
	} else {
		var localPath string
		if attr.Local {
			localPath = attr.LocalPath
		} else {
			if s.fetcher == nil {
				err := errors.New("nfsfs: no fetcher configured for base file")
				s.recordError(snap.path, err)
				enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
				enc.putUint32(nfs3ErrIO)
				enc.putPostOpAttr(fa)
				return enc.bytes()
			}
			local, fetched, err := s.fetcher.Fetch(ctx, snap.path, attr)
			if err != nil {
				s.recordError(snap.path, err)
				enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
				enc.putUint32(mapError(err))
				enc.putPostOpAttr(fa)
				return enc.bytes()
			}
			if fetched {
				s.fetches.Add(1)
			}
			localPath = local
		}
		flags := os.O_RDONLY
		if attr.Local {
			flags |= noFollowFlag
		}
		f, err := os.OpenFile(localPath, flags, 0)
		if err != nil {
			s.recordError(snap.path, err)
			enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
			enc.putUint32(nfs3ErrIO)
			enc.putPostOpAttr(fa)
			return enc.bytes()
		}
		file = f
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		s.recordError(snap.path, err)
		enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
		enc.putUint32(mapError(err))
		enc.putPostOpAttr(fa)
		return enc.bytes()
	}
	if !info.Mode().IsRegular() {
		enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
		enc.putUint32(nfs3ErrInval)
		enc.putPostOpAttr(fa)
		return enc.bytes()
	}

	fileSize := uint64(0)
	if info.Size() > 0 {
		fileSize = uint64(info.Size())
	}
	fa.Size = fileSize
	fa.Used = ((fileSize + 511) / 512) * 512

	var data []byte
	eof := false
	if count == 0 || offset >= fileSize {
		eof = offset >= fileSize
	} else {
		toRead := count
		if rem := fileSize - offset; uint64(toRead) > rem {
			toRead = uint32(rem)
		}
		buf := make([]byte, toRead)
		n, rerr := file.ReadAt(buf, int64(offset))
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			s.recordError(snap.path, rerr)
			enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
			enc.putUint32(mapError(rerr))
			enc.putPostOpAttr(fa)
			return enc.bytes()
		}
		data = buf[:n]
		if errors.Is(rerr, io.EOF) || offset+uint64(n) >= fileSize {
			eof = true
		}
	}

	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128+len(data))
	enc.putUint32(nfs3OK)
	enc.putPostOpAttr(fa)
	enc.putUint32(uint32(len(data)))
	enc.putBool(eof)
	enc.putOpaque(data)
	return enc.bytes()
}

func (s *Server) handleWrite(ctx context.Context, call rpcCall) []byte {
	fh, err := call.Args.getOpaqueSlice(nfs3FHSize)
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	offset, err := call.Args.getUint64()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	count, err := call.Args.getUint32()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	stable, err := call.Args.getUint32()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	if stable > stableFileSync {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	data, err := call.Args.getOpaqueSlice(nfs3MaxWriteSize)
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}

	snap, preFA, _, st := s.resolveAndStat(fh)
	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 160)
	if st != nfs3OK {
		enc.putUint32(st)
		enc.putWccData(nil, nil)
		return enc.bytes()
	}
	pre := preFA.wcc()

	if s.opts.ReadOnly {
		enc.putUint32(nfs3ErrROFS)
		enc.putWccData(pre, preFA)
		return enc.bytes()
	}
	if preFA.Type == nf3Dir {
		enc.putUint32(nfs3ErrIsDir)
		enc.putWccData(pre, preFA)
		return enc.bytes()
	}
	if preFA.Type != nf3Reg {
		enc.putUint32(nfs3ErrInval)
		enc.putWccData(pre, preFA)
		return enc.bytes()
	}
	if offset > math.MaxInt64 {
		enc.putUint32(nfs3ErrFBig)
		enc.putWccData(pre, preFA)
		return enc.bytes()
	}
	if count > uint32(len(data)) {
		enc.putUint32(nfs3ErrInval)
		enc.putWccData(pre, preFA)
		return enc.bytes()
	}
	data = data[:count]

	s.opens.Add(1)

	var file *os.File
	if snap.kind == handleGs {
		f, err := s.gsRoot.OpenFile(snap.path, os.O_WRONLY|noFollowFlag, 0)
		if err != nil {
			s.recordError(snap.path, err)
			enc.putUint32(mapError(err))
			enc.putWccData(pre, s.freshPostOpAttr(snap.id))
			return enc.bytes()
		}
		file = f
	} else {
		local, err := s.layer.OpenWritable(ctx, snap.path, false)
		if err != nil {
			s.recordError(snap.path, err)
			enc.putUint32(mapError(err))
			enc.putWccData(pre, s.freshPostOpAttr(snap.id))
			return enc.bytes()
		}
		f, err := os.OpenFile(local, os.O_WRONLY|noFollowFlag, 0)
		if err != nil {
			s.recordError(snap.path, err)
			enc.putUint32(mapError(err))
			enc.putWccData(pre, s.freshPostOpAttr(snap.id))
			return enc.bytes()
		}
		file = f
	}

	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		enc.putUint32(nfs3ErrInval)
		enc.putWccData(pre, s.freshPostOpAttr(snap.id))
		return enc.bytes()
	}

	written := 0
	if len(data) > 0 {
		n, werr := file.WriteAt(data, int64(offset))
		written = n
		if werr != nil {
			_ = file.Close()
			s.recordError(snap.path, werr)
			enc.putUint32(mapError(werr))
			enc.putWccData(pre, s.freshPostOpAttr(snap.id))
			return enc.bytes()
		}
	}

	committed := stableUnstable
	if stable != stableUnstable {
		if s.opts.SyncWrites {
			if serr := file.Sync(); serr != nil {
				_ = file.Close()
				s.recordError(snap.path, serr)
				enc.putUint32(mapError(serr))
				enc.putWccData(pre, s.freshPostOpAttr(snap.id))
				return enc.bytes()
			}
		}
		committed = stableFileSync
	}
	if cerr := file.Close(); cerr != nil {
		s.recordError(snap.path, cerr)
		enc.putUint32(mapError(cerr))
		enc.putWccData(pre, s.freshPostOpAttr(snap.id))
		return enc.bytes()
	}

	s.handles.touchEntry(snap.id, true)
	if snap.kind == handleRepo {
		if wr, ok := any(s.layer).(writeRecorder); ok {
			wr.RecordWrite(snap.path)
		}
	}

	enc.putUint32(nfs3OK)
	enc.putWccData(pre, s.freshPostOpAttr(snap.id))
	enc.putUint32(uint32(written))
	enc.putUint32(committed)
	enc.putFixedOpaque(s.writeVerf[:])
	return enc.bytes()
}

func (s *Server) handleCreate(ctx context.Context, call rpcCall) []byte {
	where, err := call.Args.getDiropArgs3()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	howMode, err := call.Args.getUint32()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	var sa sattr3
	var exclVerf [nfs3CreateVerfSize]byte
	switch howMode {
	case createUnchecked, createGuarded:
		if sa, err = call.Args.getSattr3(); err != nil {
			return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
		}
	case createExclusive:
		v, err := call.Args.getFixedOpaque(nfs3CreateVerfSize)
		if err != nil {
			return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
		}
		copy(exclVerf[:], v)
	default:
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}

	// For UNCHECKED create without size=0 on an existing untouched base file,
	// copy up outside s.nsMu so Fetcher.Fetch never runs while holding nsMu.
	if !s.opts.ReadOnly && howMode == createUnchecked && !(sa.SizeSet && sa.Size == 0) &&
		!(sa.SizeSet && sa.Size > math.MaxInt64) && validateName(where.Name, false, nfs3ErrExist) == nfs3OK {
		s.nsMu.RLock()
		dirSnap, ok := s.handles.resolve(where.DirFH)
		s.nsMu.RUnlock()
		if ok && dirSnap.kind == handleRepo && !(dirSnap.id == rootHandleID && where.Name == gsName && s.gsRoot != nil) {
			p := childRepoPath(dirSnap.path, where.Name)
			if existing, err := s.layer.Stat(p); err == nil && existing.Kind == lazyfs.KindFile && !existing.Local {
				_, _ = s.layer.OpenWritable(ctx, p, false)
			}
		}
	}

	s.nsMu.Lock()
	defer s.nsMu.Unlock()

	dirSnap, dirFA, _, st := s.resolveAndStat(where.DirFH)
	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 256)
	if st != nfs3OK {
		enc.putUint32(st)
		enc.putWccData(nil, nil)
		return enc.bytes()
	}
	pre := dirFA.wcc()

	if s.opts.ReadOnly {
		enc.putUint32(nfs3ErrROFS)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}
	if dirFA.Type != nf3Dir {
		enc.putUint32(nfs3ErrNotDir)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}
	if nst := validateName(where.Name, false, nfs3ErrExist); nst != nfs3OK {
		enc.putUint32(nst)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}
	if s.noAppleDouble && isAppleDoubleName(where.Name) {
		enc.putUint32(nfs3ErrAcces)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}
	if dirSnap.id == rootHandleID && where.Name == gsName && s.gsRoot != nil {
		enc.putUint32(nfs3ErrExist)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}
	if howMode == createUnchecked && sa.SizeSet && sa.Size > math.MaxInt64 {
		enc.putUint32(nfs3ErrFBig)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}

	if dirSnap.kind == handleGs {
		rel := gsJoin(dirSnap.path, where.Name)
		if howMode == createExclusive {
			if existing, ok := s.handles.matchesExclVerf(handleGs, rel, exclVerf); ok {
				if fa, gst := s.gsStatFattr(existing); gst == nfs3OK {
					enc.putUint32(nfs3OK)
					enc.putPostOpFH(s.handles.encode(existing))
					enc.putPostOpAttr(&fa)
					enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
					return enc.bytes()
				}
			}
		}
		// Reject existing directories or non-regular files (including symlinks)
		// before opening so CREATE(UNCHECKED) never follows or truncates through
		// a symlink inside .gs.
		if existingInfo, lerr := s.gsLstat(rel); lerr == nil {
			if howMode == createGuarded || howMode == createExclusive {
				enc.putUint32(nfs3ErrExist)
				enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
				return enc.bytes()
			}
			if existingInfo.IsDir() {
				enc.putUint32(nfs3ErrIsDir)
				enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
				return enc.bytes()
			}
			if !existingInfo.Mode().IsRegular() {
				enc.putUint32(nfs3ErrInval)
				enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
				return enc.bytes()
			}
		}
		perm := os.FileMode(0o644)
		if sa.ModeSet {
			perm = os.FileMode(sa.Mode & 0o777)
			if perm == 0 {
				perm = 0o600
			}
		}
		flags := os.O_CREATE | os.O_WRONLY | noFollowFlag
		if howMode == createGuarded || howMode == createExclusive {
			flags |= os.O_EXCL
		} else if sa.SizeSet && sa.Size == 0 {
			flags |= os.O_TRUNC
		}
		f, err := s.gsRoot.OpenFile(rel, flags, perm)
		if err != nil {
			enc.putUint32(mapError(err))
			enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
			return enc.bytes()
		}
		finfo, serr := f.Stat()
		if serr != nil || !finfo.Mode().IsRegular() {
			_ = f.Close()
			if serr != nil {
				enc.putUint32(mapError(serr))
			} else {
				enc.putUint32(nfs3ErrInval)
			}
			enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
			return enc.bytes()
		}
		if howMode == createUnchecked && sa.SizeSet && sa.Size > 0 {
			if terr := f.Truncate(int64(sa.Size)); terr != nil {
				_ = f.Close()
				enc.putUint32(mapError(terr))
				enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
				return enc.bytes()
			}
		}
		_ = f.Close()

		info, err := s.gsLstat(rel)
		if err != nil {
			enc.putUint32(mapError(err))
			enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
			return enc.bytes()
		}
		childSnap := s.handles.ensureGs(rel, lazyfs.KindFile)
		if howMode == createExclusive {
			s.handles.setExclVerf(childSnap.id, exclVerf)
			s.handles.touchEntry(childSnap.id, true)
		} else if sa.MtimeHow == timeSetToClientTime {
			mt := nfsToTime(sa.Mtime)
			_ = s.gsChtimes(rel, mt, mt)
			s.handles.setMtime(childSnap.id, mt)
			if refreshed, lerr := s.gsLstat(rel); lerr == nil {
				info = refreshed
			}
		} else if sa.MtimeHow == timeSetToServerTime {
			mt := s.handles.touchServerTime(childSnap.id)
			_ = s.gsChtimes(rel, mt, mt)
			if refreshed, lerr := s.gsLstat(rel); lerr == nil {
				info = refreshed
			}
		} else {
			s.handles.touchEntry(childSnap.id, true)
		}
		childSnap, _ = s.handles.getByID(childSnap.id)
		s.handles.touchDir(handleGs, dirSnap.path)
		childFA := s.gsFattr3(info, childSnap)
		enc.putUint32(nfs3OK)
		enc.putPostOpFH(s.handles.encode(childSnap))
		enc.putPostOpAttr(&childFA)
		enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
		return enc.bytes()
	}

	// Repository CREATE.
	p := childRepoPath(dirSnap.path, where.Name)
	if howMode == createExclusive {
		if existing, ok := s.handles.matchesExclVerf(handleRepo, p, exclVerf); ok {
			if fa, _, est := s.statSnapshot(existing); est == nfs3OK {
				enc.putUint32(nfs3OK)
				enc.putPostOpFH(s.handles.encode(existing))
				enc.putPostOpAttr(&fa)
				enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
				return enc.bytes()
			}
		}
	}

	fileMode := lazyfs.ModeFile
	if sa.ModeSet {
		fileMode = createModeFromNFS(sa.Mode)
	}
	excl := howMode == createGuarded || howMode == createExclusive
	truncZero := howMode == createUnchecked && sa.SizeSet && sa.Size == 0

	attr, err := s.layer.CreateEmptyWritable(ctx, p, fileMode, excl, truncZero)
	if err != nil {
		enc.putUint32(mapError(err))
		enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
		return enc.bytes()
	}
	if howMode == createUnchecked && sa.SizeSet && sa.Size > 0 {
		if err := s.layer.Truncate(ctx, p, int64(sa.Size)); err != nil {
			enc.putUint32(mapError(err))
			enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
			return enc.bytes()
		}
		if updated, serr := s.layer.Stat(p); serr == nil {
			attr = updated
		}
	}

	childSnap := s.handles.ensureRepo(p, lazyfs.KindFile)
	if howMode == createExclusive {
		s.handles.setExclVerf(childSnap.id, exclVerf)
		s.handles.touchEntry(childSnap.id, true)
	} else if sa.MtimeHow == timeSetToClientTime {
		s.handles.setMtime(childSnap.id, nfsToTime(sa.Mtime))
	} else if sa.MtimeHow == timeSetToServerTime {
		s.handles.touchServerTime(childSnap.id)
	} else {
		s.handles.touchEntry(childSnap.id, true)
	}
	childSnap, _ = s.handles.getByID(childSnap.id)
	s.handles.touchDir(handleRepo, dirSnap.path)

	childFA := s.repoFattr3(attr, childSnap)
	enc.putUint32(nfs3OK)
	enc.putPostOpFH(s.handles.encode(childSnap))
	enc.putPostOpAttr(&childFA)
	enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
	return enc.bytes()
}

func (s *Server) handleMkdir(call rpcCall) []byte {
	where, err := call.Args.getDiropArgs3()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	sa, err := call.Args.getSattr3()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}

	s.nsMu.Lock()
	defer s.nsMu.Unlock()

	dirSnap, dirFA, _, st := s.resolveAndStat(where.DirFH)
	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 256)
	if st != nfs3OK {
		enc.putUint32(st)
		enc.putWccData(nil, nil)
		return enc.bytes()
	}
	pre := dirFA.wcc()

	if s.opts.ReadOnly {
		enc.putUint32(nfs3ErrROFS)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}
	if dirFA.Type != nf3Dir {
		enc.putUint32(nfs3ErrNotDir)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}
	if nst := validateName(where.Name, false, nfs3ErrExist); nst != nfs3OK {
		enc.putUint32(nst)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}
	if dirSnap.id == rootHandleID && where.Name == gsName && s.gsRoot != nil {
		enc.putUint32(nfs3ErrExist)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}

	if dirSnap.kind == handleGs {
		rel := gsJoin(dirSnap.path, where.Name)
		perm := os.FileMode(0o755)
		if sa.ModeSet {
			perm = os.FileMode(sa.Mode & 0o777)
			if perm == 0 {
				perm = 0o700
			}
		}
		if err := s.gsRoot.Mkdir(rel, perm); err != nil {
			enc.putUint32(mapError(err))
			enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
			return enc.bytes()
		}
		info, err := s.gsLstat(rel)
		if err != nil {
			enc.putUint32(mapError(err))
			enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
			return enc.bytes()
		}
		childSnap := s.handles.ensureGs(rel, lazyfs.KindDir)
		s.handles.touchDir(handleGs, dirSnap.path)
		childFA := s.gsFattr3(info, childSnap)
		enc.putUint32(nfs3OK)
		enc.putPostOpFH(s.handles.encode(childSnap))
		enc.putPostOpAttr(&childFA)
		enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
		return enc.bytes()
	}

	p := childRepoPath(dirSnap.path, where.Name)
	if err := s.layer.Mkdir(p); err != nil {
		enc.putUint32(mapError(err))
		enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
		return enc.bytes()
	}
	childSnap := s.handles.ensureRepo(p, lazyfs.KindDir)
	s.handles.touchEntry(childSnap.id, true)
	childSnap, _ = s.handles.getByID(childSnap.id)
	s.handles.touchDir(handleRepo, dirSnap.path)

	childFA := s.repoFattr3(lazyfs.Attr{Kind: lazyfs.KindDir, Mode: lazyfs.ModeDir}, childSnap)
	enc.putUint32(nfs3OK)
	enc.putPostOpFH(s.handles.encode(childSnap))
	enc.putPostOpAttr(&childFA)
	enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
	return enc.bytes()
}

func (s *Server) handleSymlink(call rpcCall) []byte {
	where, err := call.Args.getDiropArgs3()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	if _, err := call.Args.getSattr3(); err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	target, err := call.Args.getString(nfs3MaxPathLen)
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}

	s.nsMu.Lock()
	defer s.nsMu.Unlock()

	dirSnap, dirFA, _, st := s.resolveAndStat(where.DirFH)
	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 256)
	if st != nfs3OK {
		enc.putUint32(st)
		enc.putWccData(nil, nil)
		return enc.bytes()
	}
	pre := dirFA.wcc()

	if s.opts.ReadOnly {
		enc.putUint32(nfs3ErrROFS)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}
	if dirFA.Type != nf3Dir {
		enc.putUint32(nfs3ErrNotDir)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}
	if nst := validateName(where.Name, false, nfs3ErrExist); nst != nfs3OK {
		enc.putUint32(nst)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}
	if target == "" || containsNul(target) {
		enc.putUint32(nfs3ErrInval)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}
	if dirSnap.id == rootHandleID && where.Name == gsName && s.gsRoot != nil {
		enc.putUint32(nfs3ErrExist)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}

	if dirSnap.kind == handleGs {
		rel := gsJoin(dirSnap.path, where.Name)
		full, err := s.gsSafeAbsPath(rel)
		if err != nil {
			enc.putUint32(mapError(err))
			enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
			return enc.bytes()
		}
		if err := os.Symlink(target, full); err != nil {
			enc.putUint32(mapError(err))
			enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
			return enc.bytes()
		}
		info, err := s.gsLstat(rel)
		if err != nil {
			enc.putUint32(mapError(err))
			enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
			return enc.bytes()
		}
		childSnap := s.handles.ensureGs(rel, lazyfs.KindSymlink)
		s.handles.touchDir(handleGs, dirSnap.path)
		childFA := s.gsFattr3(info, childSnap)
		enc.putUint32(nfs3OK)
		enc.putPostOpFH(s.handles.encode(childSnap))
		enc.putPostOpAttr(&childFA)
		enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
		return enc.bytes()
	}

	p := childRepoPath(dirSnap.path, where.Name)
	if err := s.layer.Symlink(target, p); err != nil {
		enc.putUint32(mapError(err))
		enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
		return enc.bytes()
	}
	childSnap := s.handles.ensureRepo(p, lazyfs.KindSymlink)
	s.handles.touchEntry(childSnap.id, true)
	childSnap, _ = s.handles.getByID(childSnap.id)
	s.handles.touchDir(handleRepo, dirSnap.path)

	childFA := s.repoFattr3(lazyfs.Attr{
		Kind:   lazyfs.KindSymlink,
		Mode:   lazyfs.ModeSymlink,
		Size:   int64(len(target)),
		Target: target,
	}, childSnap)
	enc.putUint32(nfs3OK)
	enc.putPostOpFH(s.handles.encode(childSnap))
	enc.putPostOpAttr(&childFA)
	enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
	return enc.bytes()
}

func (s *Server) handleMknod(call rpcCall) []byte {
	where, err := call.Args.getDiropArgs3()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	ftype, err := call.Args.getUint32()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	switch ftype {
	case nf3Chr, nf3Blk:
		if _, err := call.Args.getSattr3(); err != nil {
			return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
		}
		if _, err := call.Args.getUint32(); err != nil { // specdata1
			return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
		}
		if _, err := call.Args.getUint32(); err != nil { // specdata2
			return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
		}
	case nf3Sock, nf3FIFO:
		if _, err := call.Args.getSattr3(); err != nil {
			return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
		}
	}

	_, dirFA, _, _ := s.resolveAndStat(where.DirFH)
	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
	enc.putUint32(nfs3ErrNotSupp)
	if dirFA != nil {
		enc.putWccData(dirFA.wcc(), dirFA)
	} else {
		enc.putWccData(nil, nil)
	}
	return enc.bytes()
}

func (s *Server) handleRemove(call rpcCall) []byte {
	obj, err := call.Args.getDiropArgs3()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}

	s.nsMu.Lock()
	defer s.nsMu.Unlock()

	dirSnap, dirFA, _, st := s.resolveAndStat(obj.DirFH)
	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
	if st != nfs3OK {
		enc.putUint32(st)
		enc.putWccData(nil, nil)
		return enc.bytes()
	}
	pre := dirFA.wcc()

	if s.opts.ReadOnly {
		enc.putUint32(nfs3ErrROFS)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}
	if dirFA.Type != nf3Dir {
		enc.putUint32(nfs3ErrNotDir)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}
	if nst := validateName(obj.Name, false, nfs3ErrInval); nst != nfs3OK {
		enc.putUint32(nst)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}
	if dirSnap.id == rootHandleID && obj.Name == gsName && s.gsRoot != nil {
		enc.putUint32(nfs3ErrPerm)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}

	if dirSnap.kind == handleGs {
		rel := gsJoin(dirSnap.path, obj.Name)
		info, err := s.gsLstat(rel)
		if err != nil {
			enc.putUint32(mapError(err))
			enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
			return enc.bytes()
		}
		if info.IsDir() {
			enc.putUint32(nfs3ErrIsDir)
			enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
			return enc.bytes()
		}
		if err := s.gsRoot.Remove(rel); err != nil {
			enc.putUint32(mapError(err))
			enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
			return enc.bytes()
		}
		s.handles.evictGs(rel)
		s.handles.touchDir(handleGs, dirSnap.path)
		enc.putUint32(nfs3OK)
		enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
		return enc.bytes()
	}

	p := childRepoPath(dirSnap.path, obj.Name)
	if err := s.layer.Unlink(p); err != nil {
		enc.putUint32(mapError(err))
		enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
		return enc.bytes()
	}
	s.handles.evictRepo(p)
	s.handles.touchDir(handleRepo, dirSnap.path)
	enc.putUint32(nfs3OK)
	enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
	return enc.bytes()
}

func (s *Server) handleRmdir(call rpcCall) []byte {
	obj, err := call.Args.getDiropArgs3()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}

	s.nsMu.Lock()
	defer s.nsMu.Unlock()

	dirSnap, dirFA, _, st := s.resolveAndStat(obj.DirFH)
	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
	if st != nfs3OK {
		enc.putUint32(st)
		enc.putWccData(nil, nil)
		return enc.bytes()
	}
	pre := dirFA.wcc()

	if s.opts.ReadOnly {
		enc.putUint32(nfs3ErrROFS)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}
	if dirFA.Type != nf3Dir {
		enc.putUint32(nfs3ErrNotDir)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}
	if nst := validateName(obj.Name, false, nfs3ErrInval); nst != nfs3OK {
		enc.putUint32(nst)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}
	if dirSnap.id == rootHandleID && obj.Name == gsName && s.gsRoot != nil {
		enc.putUint32(nfs3ErrPerm)
		enc.putWccData(pre, dirFA)
		return enc.bytes()
	}

	if dirSnap.kind == handleGs {
		rel := gsJoin(dirSnap.path, obj.Name)
		info, err := s.gsLstat(rel)
		if err != nil {
			enc.putUint32(mapError(err))
			enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
			return enc.bytes()
		}
		if !info.IsDir() {
			enc.putUint32(nfs3ErrNotDir)
			enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
			return enc.bytes()
		}
		if err := s.gsRoot.Remove(rel); err != nil {
			enc.putUint32(mapError(err))
			enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
			return enc.bytes()
		}
		s.handles.evictGs(rel)
		s.handles.touchDir(handleGs, dirSnap.path)
		enc.putUint32(nfs3OK)
		enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
		return enc.bytes()
	}

	p := childRepoPath(dirSnap.path, obj.Name)
	if err := s.layer.Rmdir(p); err != nil {
		enc.putUint32(mapError(err))
		enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
		return enc.bytes()
	}
	s.handles.evictRepo(p)
	s.handles.touchDir(handleRepo, dirSnap.path)
	enc.putUint32(nfs3OK)
	enc.putWccData(pre, s.freshPostOpAttr(dirSnap.id))
	return enc.bytes()
}

func (s *Server) handleRename(call rpcCall) []byte {
	from, err := call.Args.getDiropArgs3()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	to, err := call.Args.getDiropArgs3()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}

	s.nsMu.Lock()
	defer s.nsMu.Unlock()

	fromSnap, fromFA, _, fst := s.resolveAndStat(from.DirFH)
	toSnap, toFA, _, tst := s.resolveAndStat(to.DirFH)
	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 256)

	var fromPre, toPre *wccAttr
	if fromFA != nil {
		fromPre = fromFA.wcc()
	}
	if toFA != nil {
		toPre = toFA.wcc()
	}

	if fst != nfs3OK {
		enc.putUint32(fst)
		enc.putWccData(nil, nil)
		enc.putWccData(toPre, toFA)
		return enc.bytes()
	}
	if tst != nfs3OK {
		enc.putUint32(tst)
		enc.putWccData(fromPre, fromFA)
		enc.putWccData(nil, nil)
		return enc.bytes()
	}
	if s.opts.ReadOnly {
		enc.putUint32(nfs3ErrROFS)
		enc.putWccData(fromPre, fromFA)
		enc.putWccData(toPre, toFA)
		return enc.bytes()
	}
	if fromFA.Type != nf3Dir || toFA.Type != nf3Dir {
		enc.putUint32(nfs3ErrNotDir)
		enc.putWccData(fromPre, fromFA)
		enc.putWccData(toPre, toFA)
		return enc.bytes()
	}
	if nst := validateName(from.Name, false, nfs3ErrInval); nst != nfs3OK {
		enc.putUint32(nst)
		enc.putWccData(fromPre, fromFA)
		enc.putWccData(toPre, toFA)
		return enc.bytes()
	}
	if nst := validateName(to.Name, false, nfs3ErrInval); nst != nfs3OK {
		enc.putUint32(nst)
		enc.putWccData(fromPre, fromFA)
		enc.putWccData(toPre, toFA)
		return enc.bytes()
	}

	// Cross-filesystem boundary between repo and /.gs (or renaming /.gs itself).
	if fromSnap.kind != toSnap.kind ||
		(s.gsRoot != nil && ((fromSnap.id == rootHandleID && from.Name == gsName) || (toSnap.id == rootHandleID && to.Name == gsName))) {
		enc.putUint32(nfs3ErrXDev)
		enc.putWccData(fromPre, fromFA)
		enc.putWccData(toPre, toFA)
		return enc.bytes()
	}

	if fromSnap.kind == handleGs {
		oldRel := gsJoin(fromSnap.path, from.Name)
		newRel := gsJoin(toSnap.path, to.Name)
		oldFull, err := s.gsSafeAbsPath(oldRel)
		if err != nil {
			enc.putUint32(mapError(err))
			enc.putWccData(fromPre, s.freshPostOpAttr(fromSnap.id))
			enc.putWccData(toPre, s.freshPostOpAttr(toSnap.id))
			return enc.bytes()
		}
		newFull, err := s.gsSafeAbsPath(newRel)
		if err != nil {
			enc.putUint32(mapError(err))
			enc.putWccData(fromPre, s.freshPostOpAttr(fromSnap.id))
			enc.putWccData(toPre, s.freshPostOpAttr(toSnap.id))
			return enc.bytes()
		}
		if err := os.Rename(oldFull, newFull); err != nil {
			enc.putUint32(mapError(err))
			enc.putWccData(fromPre, s.freshPostOpAttr(fromSnap.id))
			enc.putWccData(toPre, s.freshPostOpAttr(toSnap.id))
			return enc.bytes()
		}
		s.handles.renameGs(oldRel, newRel)
		enc.putUint32(nfs3OK)
		enc.putWccData(fromPre, s.freshPostOpAttr(fromSnap.id))
		enc.putWccData(toPre, s.freshPostOpAttr(toSnap.id))
		return enc.bytes()
	}

	oldPath := childRepoPath(fromSnap.path, from.Name)
	newPath := childRepoPath(toSnap.path, to.Name)
	if err := s.layer.Rename(oldPath, newPath); err != nil {
		enc.putUint32(mapError(err))
		enc.putWccData(fromPre, s.freshPostOpAttr(fromSnap.id))
		enc.putWccData(toPre, s.freshPostOpAttr(toSnap.id))
		return enc.bytes()
	}
	s.handles.renameRepo(oldPath, newPath)
	enc.putUint32(nfs3OK)
	enc.putWccData(fromPre, s.freshPostOpAttr(fromSnap.id))
	enc.putWccData(toPre, s.freshPostOpAttr(toSnap.id))
	return enc.bytes()
}

func (s *Server) handleLink(call rpcCall) []byte {
	fileFH, err := call.Args.getOpaqueSlice(nfs3FHSize)
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	linkDir, err := call.Args.getDiropArgs3()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	_, fileFA, _, _ := s.resolveAndStat(fileFH)
	_, dirFA, _, _ := s.resolveAndStat(linkDir.DirFH)

	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 224)
	enc.putUint32(nfs3ErrNotSupp)
	enc.putPostOpAttr(fileFA)
	if dirFA != nil {
		enc.putWccData(dirFA.wcc(), dirFA)
	} else {
		enc.putWccData(nil, nil)
	}
	return enc.bytes()
}

type dirListEntry struct {
	name   string
	cookie uint64
	snap   fhSnapshot
	fattr  fattr3
}

func (s *Server) listDirectoryEntries(dirSnap fhSnapshot, dirFA fattr3) ([]dirListEntry, uint32) {
	parentSnap, parentFA, pst := s.parentOf(dirSnap)
	if pst != nfs3OK {
		return nil, pst
	}

	if dirSnap.kind == handleGs {
		target := dirSnap.path
		if target == "" {
			target = "."
		}
		f, err := s.gsRoot.OpenFile(target, os.O_RDONLY|noFollowFlag, 0)
		if err != nil {
			return nil, mapError(err)
		}
		rawEntries, err := f.ReadDir(-1)
		_ = f.Close()
		if err != nil {
			return nil, mapError(err)
		}
		sort.Slice(rawEntries, func(i, j int) bool { return rawEntries[i].Name() < rawEntries[j].Name() })

		entries := make([]dirListEntry, 0, len(rawEntries)+2)
		entries = append(entries,
			dirListEntry{name: ".", snap: dirSnap, fattr: dirFA},
			dirListEntry{name: "..", snap: parentSnap, fattr: parentFA},
		)
		for _, de := range rawEntries {
			name := de.Name()
			rel := gsJoin(dirSnap.path, name)
			info, err := s.gsLstat(rel)
			if err != nil {
				continue
			}
			childSnap := s.handles.ensureGs(rel, fileInfoToLazyKind(info))
			entries = append(entries, dirListEntry{
				name:  name,
				snap:  childSnap,
				fattr: s.gsFattr3(info, childSnap),
			})
		}
		for i := range entries {
			entries[i].cookie = uint64(i + 1)
		}
		return entries, nfs3OK
	}

	repoEntries, err := s.layer.ReadDir(dirSnap.path)
	if err != nil {
		return nil, mapError(err)
	}
	return s.buildRepoDirEntries(dirSnap, dirFA, parentSnap, parentFA, repoEntries), nfs3OK
}

func (s *Server) buildRepoDirEntries(dirSnap fhSnapshot, dirFA fattr3, parentSnap fhSnapshot, parentFA fattr3, repoEntries []lazyfs.DirEntry) []dirListEntry {
	hasGs := dirSnap.id == rootHandleID && s.gsRoot != nil
	extra := 2
	if hasGs {
		extra++
	}
	entries := make([]dirListEntry, 0, len(repoEntries)+extra)
	entries = append(entries,
		dirListEntry{name: ".", snap: dirSnap, fattr: dirFA},
		dirListEntry{name: "..", snap: parentSnap, fattr: parentFA},
	)
	if hasGs {
		gsSnap := s.handles.ensureGs("", lazyfs.KindDir)
		if gsFA, gst := s.gsStatFattr(gsSnap); gst == nfs3OK {
			entries = append(entries, dirListEntry{
				name:  gsName,
				snap:  gsSnap,
				fattr: gsFA,
			})
		}
	}
	for _, re := range repoEntries {
		if hasGs && re.Name == gsName {
			continue
		}
		p := childRepoPath(dirSnap.path, re.Name)
		childSnap := s.handles.ensureRepo(p, re.Kind)
		entries = append(entries, dirListEntry{
			name:  re.Name,
			snap:  childSnap,
			fattr: s.repoFattr3(re.Attr, childSnap),
		})
	}
	for i := range entries {
		entries[i].cookie = uint64(i + 1)
	}
	return entries
}

const readdirResBaseSize = 4 + (4 + fattr3WireSize) + nfs3CookieVerfSize + 4 + 4 // 108 bytes

func (s *Server) handleReaddir(call rpcCall) []byte {
	fh, err := call.Args.getOpaqueSlice(nfs3FHSize)
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	cookie, err := call.Args.getUint64()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	verfBytes, err := call.Args.getFixedOpaque(nfs3CookieVerfSize)
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	count, err := call.Args.getUint32()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}

	s.nsMu.RLock()
	dirSnap, dirFA, _, st := s.resolveAndStat(fh)
	if st != nfs3OK {
		s.nsMu.RUnlock()
		enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 16)
		enc.putUint32(st)
		enc.putPostOpAttr(nil)
		return enc.bytes()
	}
	if dirFA.Type != nf3Dir {
		s.nsMu.RUnlock()
		enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
		enc.putUint32(nfs3ErrNotDir)
		enc.putPostOpAttr(dirFA)
		return enc.bytes()
	}

	curVerf := dirSnap.cookieVerfBytes()
	if cookie != 0 && string(verfBytes) != string(curVerf[:]) {
		s.nsMu.RUnlock()
		enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
		enc.putUint32(nfs3ErrBadCookie)
		enc.putPostOpAttr(dirFA)
		return enc.bytes()
	}

	entries, lst := s.listDirectoryEntries(dirSnap, *dirFA)
	s.nsMu.RUnlock()
	if lst != nfs3OK {
		enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
		enc.putUint32(lst)
		enc.putPostOpAttr(dirFA)
		return enc.bytes()
	}

	if cookie >= uint64(len(entries)) {
		enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, readdirResBaseSize)
		enc.putUint32(nfs3OK)
		enc.putPostOpAttr(dirFA)
		enc.putFixedOpaque(curVerf[:])
		enc.putBool(false) // no entries
		enc.putBool(true)  // eof
		return enc.bytes()
	}

	used := uint32(readdirResBaseSize)
	start := int(cookie)
	end := start
	for i := start; i < len(entries); i++ {
		// value_follows(4) + fileid(8) + name_len(4) + padded(name) + cookie(8)
		entryBytes := uint32(24 + xdrPadLen(len(entries[i].name)))
		if used+entryBytes > count {
			break
		}
		used += entryBytes
		end = i + 1
	}
	if end == start {
		enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
		enc.putUint32(nfs3ErrTooSmall)
		enc.putPostOpAttr(dirFA)
		return enc.bytes()
	}

	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, int(used))
	enc.putUint32(nfs3OK)
	enc.putPostOpAttr(dirFA)
	enc.putFixedOpaque(curVerf[:])
	for i := start; i < end; i++ {
		e := entries[i]
		enc.putBool(true)
		enc.putUint64(e.snap.id)
		enc.putString(e.name)
		enc.putUint64(e.cookie)
	}
	enc.putBool(false)
	enc.putBool(end >= len(entries))
	return enc.bytes()
}

func (s *Server) handleReaddirPlus(call rpcCall) []byte {
	fh, err := call.Args.getOpaqueSlice(nfs3FHSize)
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	cookie, err := call.Args.getUint64()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	verfBytes, err := call.Args.getFixedOpaque(nfs3CookieVerfSize)
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	dircount, err := call.Args.getUint32()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	maxcount, err := call.Args.getUint32()
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	if dircount == 0 {
		dircount = maxcount
	}

	s.nsMu.RLock()
	dirSnap, dirFA, _, st := s.resolveAndStat(fh)
	if st != nfs3OK {
		s.nsMu.RUnlock()
		enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 16)
		enc.putUint32(st)
		enc.putPostOpAttr(nil)
		return enc.bytes()
	}
	if dirFA.Type != nf3Dir {
		s.nsMu.RUnlock()
		enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
		enc.putUint32(nfs3ErrNotDir)
		enc.putPostOpAttr(dirFA)
		return enc.bytes()
	}

	curVerf := dirSnap.cookieVerfBytes()
	if cookie != 0 && string(verfBytes) != string(curVerf[:]) {
		s.nsMu.RUnlock()
		enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
		enc.putUint32(nfs3ErrBadCookie)
		enc.putPostOpAttr(dirFA)
		return enc.bytes()
	}

	entries, lst := s.listDirectoryEntries(dirSnap, *dirFA)
	s.nsMu.RUnlock()
	if lst != nfs3OK {
		enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
		enc.putUint32(lst)
		enc.putPostOpAttr(dirFA)
		return enc.bytes()
	}

	if cookie >= uint64(len(entries)) {
		enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, readdirResBaseSize)
		enc.putUint32(nfs3OK)
		enc.putPostOpAttr(dirFA)
		enc.putFixedOpaque(curVerf[:])
		enc.putBool(false)
		enc.putBool(true)
		return enc.bytes()
	}

	const plusExtraPerEntry = (4 + fattr3WireSize) + (4 + 4 + fhWireLen) // 88 + 32 = 120 bytes
	usedTotal := uint32(readdirResBaseSize)
	usedDir := uint32(0)
	start := int(cookie)
	end := start
	for i := start; i < len(entries); i++ {
		dirPart := uint32(24 + xdrPadLen(len(entries[i].name)))
		fullPart := dirPart + plusExtraPerEntry
		// Per RFC 1813 §3.3.17, dircount is a hint and must not prevent
		// returning at least one entry that fits in maxcount.
		if usedTotal+fullPart > maxcount || (end > start && usedDir+dirPart > dircount) {
			break
		}
		usedTotal += fullPart
		usedDir += dirPart
		end = i + 1
	}
	if end == start {
		enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 128)
		enc.putUint32(nfs3ErrTooSmall)
		enc.putPostOpAttr(dirFA)
		return enc.bytes()
	}

	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, int(usedTotal))
	enc.putUint32(nfs3OK)
	enc.putPostOpAttr(dirFA)
	enc.putFixedOpaque(curVerf[:])
	for i := start; i < end; i++ {
		e := entries[i]
		enc.putBool(true)
		enc.putUint64(e.snap.id)
		enc.putString(e.name)
		enc.putUint64(e.cookie)
		enc.putPostOpAttr(&e.fattr)
		enc.putPostOpFH(s.handles.encode(e.snap))
	}
	enc.putBool(false)
	enc.putBool(end >= len(entries))
	return enc.bytes()
}

func (s *Server) handleFSStat(call rpcCall) []byte {
	fh, err := call.Args.getOpaqueSlice(nfs3FHSize)
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	_, fa, _, st := s.resolveAndStat(fh)
	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 160)
	if st != nfs3OK {
		enc.putUint32(st)
		enc.putPostOpAttr(nil)
		return enc.bytes()
	}

	statPath := s.gsDir
	tbytes, fbytes, abytes, tfiles, ffiles, afiles, ok := localFSStat(statPath)
	if !ok {
		tbytes = 1 << 40 // 1 TiB fallback
		fbytes = 512 << 30
		abytes = 512 << 30
		tfiles = 10_000_000
		ffiles = 9_000_000
		afiles = 9_000_000
	}

	enc.putUint32(nfs3OK)
	enc.putPostOpAttr(fa)
	enc.putUint64(tbytes)
	enc.putUint64(fbytes)
	enc.putUint64(abytes)
	enc.putUint64(tfiles)
	enc.putUint64(ffiles)
	enc.putUint64(afiles)
	enc.putUint32(0) // invarsec
	return enc.bytes()
}

func (s *Server) handleFSInfo(call rpcCall) []byte {
	fh, err := call.Args.getOpaqueSlice(nfs3FHSize)
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	_, fa, _, st := s.resolveAndStat(fh)
	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 160)
	if st != nfs3OK {
		enc.putUint32(st)
		enc.putPostOpAttr(nil)
		return enc.bytes()
	}

	enc.putUint32(nfs3OK)
	enc.putPostOpAttr(fa)
	enc.putUint32(nfs3MaxReadSize)   // rtmax
	enc.putUint32(nfs3PrefReadSize)  // rtpref
	enc.putUint32(4096)              // rtmult
	enc.putUint32(nfs3MaxWriteSize)  // wtmax
	enc.putUint32(nfs3PrefWriteSize) // wtpref
	enc.putUint32(4096)              // wtmult
	enc.putUint32(nfs3PrefDirSize)   // dtpref
	enc.putUint64(math.MaxInt64)     // maxfilesize
	enc.putTime(nfstime3{Seconds: 0, Nseconds: 1})
	enc.putUint32(fsf3Symlink | fsf3Homogeneous | fsf3CanSetTime)
	return enc.bytes()
}

func (s *Server) handlePathConf(call rpcCall) []byte {
	fh, err := call.Args.getOpaqueSlice(nfs3FHSize)
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	_, fa, _, st := s.resolveAndStat(fh)
	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 160)
	if st != nfs3OK {
		enc.putUint32(st)
		enc.putPostOpAttr(nil)
		return enc.bytes()
	}

	enc.putUint32(nfs3OK)
	enc.putPostOpAttr(fa)
	enc.putUint32(1)              // linkmax (hard links unsupported)
	enc.putUint32(nfs3MaxNameLen) // name_max
	enc.putBool(true)             // no_trunc
	enc.putBool(true)             // chown_restricted
	enc.putBool(false)            // case_insensitive (repo paths are case-sensitive)
	enc.putBool(true)             // case_preserving
	return enc.bytes()
}

func (s *Server) handleCommit(call rpcCall) []byte {
	fh, err := call.Args.getOpaqueSlice(nfs3FHSize)
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	if _, err := call.Args.getUint64(); err != nil { // offset
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	if _, err := call.Args.getUint32(); err != nil { // count
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}

	snap, preFA, attr, st := s.resolveAndStat(fh)
	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 160)
	if st != nfs3OK {
		enc.putUint32(st)
		enc.putWccData(nil, nil)
		return enc.bytes()
	}
	pre := preFA.wcc()

	if s.opts.ReadOnly {
		enc.putUint32(nfs3ErrROFS)
		enc.putWccData(pre, preFA)
		return enc.bytes()
	}
	if preFA.Type == nf3Dir {
		enc.putUint32(nfs3ErrIsDir)
		enc.putWccData(pre, preFA)
		return enc.bytes()
	}
	if preFA.Type != nf3Reg {
		enc.putUint32(nfs3ErrInval)
		enc.putWccData(pre, preFA)
		return enc.bytes()
	}

	if s.opts.SyncWrites {
		if snap.kind == handleGs {
			f, err := s.gsRoot.OpenFile(snap.path, os.O_RDONLY|noFollowFlag, 0)
			if err != nil {
				s.recordError(snap.path, err)
				enc.putUint32(mapError(err))
				enc.putWccData(pre, s.freshPostOpAttr(snap.id))
				return enc.bytes()
			}
			serr := f.Sync()
			_ = f.Close()
			if serr != nil {
				s.recordError(snap.path, serr)
				enc.putUint32(mapError(serr))
				enc.putWccData(pre, s.freshPostOpAttr(snap.id))
				return enc.bytes()
			}
		} else if attr.Local && attr.LocalPath != "" {
			f, err := os.OpenFile(attr.LocalPath, os.O_RDONLY|noFollowFlag, 0)
			if err != nil {
				s.recordError(snap.path, err)
				enc.putUint32(mapError(err))
				enc.putWccData(pre, s.freshPostOpAttr(snap.id))
				return enc.bytes()
			}
			serr := f.Sync()
			_ = f.Close()
			if serr != nil {
				s.recordError(snap.path, serr)
				enc.putUint32(mapError(serr))
				enc.putWccData(pre, s.freshPostOpAttr(snap.id))
				return enc.bytes()
			}
		}
	}

	enc.putUint32(nfs3OK)
	enc.putWccData(pre, s.freshPostOpAttr(snap.id))
	enc.putFixedOpaque(s.writeVerf[:])
	return enc.bytes()
}

func containsNul(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == 0 {
			return true
		}
	}
	return false
}

// isAppleDoubleName reports whether name is a macOS AppleDouble xattr sidecar
// file (._*). Suppressing these on macOS mounts mirrors fusefs's noappledouble
// option so Finder and Gatekeeper provenance xattrs do not pollute local edits.
func isAppleDoubleName(name string) bool {
	return len(name) > 2 && name[0] == '.' && name[1] == '_'
}

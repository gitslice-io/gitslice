package nfsfs

import (
	"fmt"
	"time"
)

// ONC RPC v2 constants (RFC 5531).
const (
	rpcMsgCall  uint32 = 0
	rpcMsgReply uint32 = 1
	rpcVersion  uint32 = 2

	rpcReplyAccepted uint32 = 0
	rpcReplyDenied   uint32 = 1

	rpcAcceptSuccess      uint32 = 0
	rpcAcceptProgUnavail  uint32 = 1
	rpcAcceptProgMismatch uint32 = 2
	rpcAcceptProcUnavail  uint32 = 3
	rpcAcceptGarbageArgs  uint32 = 4
	rpcAcceptSystemErr    uint32 = 5

	rpcRejectMismatch  uint32 = 0
	rpcRejectAuthError uint32 = 1

	authNone uint32 = 0
	authSys  uint32 = 1

	maxAuthBodyLen = 400
)

// Program & version numbers (RFC 1813).
const (
	nfsProgram   uint32 = 100003
	nfsVersion   uint32 = 3
	mountProgram uint32 = 100005
	mountVersion uint32 = 3
)

// MOUNTv3 procedure numbers (RFC 1813 Appendix I).
const (
	mountProcNull    uint32 = 0
	mountProcMnt     uint32 = 1
	mountProcDump    uint32 = 2
	mountProcUmnt    uint32 = 3
	mountProcUmntAll uint32 = 4
	mountProcExport  uint32 = 5
)

// MOUNTv3 status codes (mountstat3).
const (
	mnt3OK             uint32 = 0
	mnt3ErrPerm        uint32 = 1
	mnt3ErrNoent       uint32 = 2
	mnt3ErrIO          uint32 = 5
	mnt3ErrAcces       uint32 = 13
	mnt3ErrNotDir      uint32 = 20
	mnt3ErrInval       uint32 = 22
	mnt3ErrNameTooLong uint32 = 63
	mnt3ErrNotSupp     uint32 = 10004
	mnt3ErrServerFault uint32 = 10006
)

// NFSv3 procedure numbers (RFC 1813 Section 3).
const (
	nfsProcNull        uint32 = 0
	nfsProcGetAttr     uint32 = 1
	nfsProcSetAttr     uint32 = 2
	nfsProcLookup      uint32 = 3
	nfsProcAccess      uint32 = 4
	nfsProcReadlink    uint32 = 5
	nfsProcRead        uint32 = 6
	nfsProcWrite       uint32 = 7
	nfsProcCreate      uint32 = 8
	nfsProcMkdir       uint32 = 9
	nfsProcSymlink     uint32 = 10
	nfsProcMknod       uint32 = 11
	nfsProcRemove      uint32 = 12
	nfsProcRmdir       uint32 = 13
	nfsProcRename      uint32 = 14
	nfsProcLink        uint32 = 15
	nfsProcReaddir     uint32 = 16
	nfsProcReaddirPlus uint32 = 17
	nfsProcFSStat      uint32 = 18
	nfsProcFSInfo      uint32 = 19
	nfsProcPathConf    uint32 = 20
	nfsProcCommit      uint32 = 21
)

// NFSv3 status codes (nfsstat3).
const (
	nfs3OK             uint32 = 0
	nfs3ErrPerm        uint32 = 1
	nfs3ErrNoent       uint32 = 2
	nfs3ErrIO          uint32 = 5
	nfs3ErrNXIO        uint32 = 6
	nfs3ErrAcces       uint32 = 13
	nfs3ErrExist       uint32 = 17
	nfs3ErrXDev        uint32 = 18
	nfs3ErrNoDev       uint32 = 19
	nfs3ErrNotDir      uint32 = 20
	nfs3ErrIsDir       uint32 = 21
	nfs3ErrInval       uint32 = 22
	nfs3ErrFBig        uint32 = 27
	nfs3ErrNoSpc       uint32 = 28
	nfs3ErrROFS        uint32 = 30
	nfs3ErrMLink       uint32 = 31
	nfs3ErrNameTooLong uint32 = 63
	nfs3ErrNotEmpty    uint32 = 66
	nfs3ErrDQuot       uint32 = 69
	nfs3ErrStale       uint32 = 70
	nfs3ErrRemote      uint32 = 71
	nfs3ErrBadHandle   uint32 = 10001
	nfs3ErrNotSync     uint32 = 10002
	nfs3ErrBadCookie   uint32 = 10003
	nfs3ErrNotSupp     uint32 = 10004
	nfs3ErrTooSmall    uint32 = 10005
	nfs3ErrServerFault uint32 = 10006
	nfs3ErrBadType     uint32 = 10007
	nfs3ErrJukebox     uint32 = 10008
)

// NFSv3 file types (ftype3).
const (
	nf3Reg  uint32 = 1
	nf3Dir  uint32 = 2
	nf3Blk  uint32 = 3
	nf3Chr  uint32 = 4
	nf3Lnk  uint32 = 5
	nf3Sock uint32 = 6
	nf3FIFO uint32 = 7
)

// NFSv3 ACCESS permission bits.
const (
	access3Read    uint32 = 0x0001
	access3Lookup  uint32 = 0x0002
	access3Modify  uint32 = 0x0004
	access3Extend  uint32 = 0x0008
	access3Delete  uint32 = 0x0010
	access3Execute uint32 = 0x0020
)

// NFSv3 WRITE stable_how values.
const (
	stableUnstable uint32 = 0
	stableDataSync uint32 = 1
	stableFileSync uint32 = 2
)

// NFSv3 CREATE modes.
const (
	createUnchecked uint32 = 0
	createGuarded   uint32 = 1
	createExclusive uint32 = 2
)

// NFSv3 SETATTR time_how values.
const (
	timeDontChange      uint32 = 0
	timeSetToServerTime uint32 = 1
	timeSetToClientTime uint32 = 2
)

// NFSv3 FSINFO properties bits.
const (
	fsf3Link        uint32 = 0x0001
	fsf3Symlink     uint32 = 0x0002
	fsf3Homogeneous uint32 = 0x0008
	fsf3CanSetTime  uint32 = 0x0010
)

// NFSv3 & MOUNTv3 wire limits.
const (
	nfs3FHSize         = 64
	nfs3CookieVerfSize = 8
	nfs3CreateVerfSize = 8
	nfs3WriteVerfSize  = 8
	mntPathMaxLen      = 1024
	nfs3MaxNameLen     = 255
	nfs3MaxPathLen     = 4096
	nfs3MaxReadSize    = 1 << 20 // 1 MiB
	nfs3MaxWriteSize   = 1 << 20 // 1 MiB
	nfs3PrefReadSize   = 65536
	nfs3PrefWriteSize  = 65536
	nfs3PrefDirSize    = 32768
)

// nfstime3 represents NFSv3 time (seconds and nanoseconds since Unix epoch).
type nfstime3 struct {
	Seconds  uint32
	Nseconds uint32
}

func timeToNFS(t time.Time) nfstime3 {
	if t.IsZero() {
		return nfstime3{}
	}
	sec := t.Unix()
	if sec < 0 {
		return nfstime3{}
	}
	nsec := t.Nanosecond()
	if nsec < 0 {
		nsec = 0
	}
	return nfstime3{
		Seconds:  uint32(sec),
		Nseconds: uint32(nsec),
	}
}

func nfsToTime(t nfstime3) time.Time {
	return time.Unix(int64(t.Seconds), int64(t.Nseconds)).UTC()
}

func (e *xdrEncoder) putTime(t nfstime3) {
	e.putUint32(t.Seconds)
	e.putUint32(t.Nseconds)
}

func (d *xdrDecoder) getTime() (nfstime3, error) {
	sec, err := d.getUint32()
	if err != nil {
		return nfstime3{}, err
	}
	nsec, err := d.getUint32()
	if err != nil {
		return nfstime3{}, err
	}
	if nsec >= 1_000_000_000 {
		return nfstime3{}, fmt.Errorf("%w: invalid nseconds %d", errGarbageArgs, nsec)
	}
	return nfstime3{Seconds: sec, Nseconds: nsec}, nil
}

// fattr3 is the RFC 1813 file attribute structure (84 bytes on wire).
type fattr3 struct {
	Type   uint32
	Mode   uint32
	Nlink  uint32
	UID    uint32
	GID    uint32
	Size   uint64
	Used   uint64
	Rdev1  uint32
	Rdev2  uint32
	FSID   uint64
	FileID uint64
	Atime  nfstime3
	Mtime  nfstime3
	Ctime  nfstime3
}

const fattr3WireSize = 84

func (e *xdrEncoder) putFattr3(a fattr3) {
	e.putUint32(a.Type)
	e.putUint32(a.Mode & 0o7777)
	e.putUint32(a.Nlink)
	e.putUint32(a.UID)
	e.putUint32(a.GID)
	e.putUint64(a.Size)
	e.putUint64(a.Used)
	e.putUint32(a.Rdev1)
	e.putUint32(a.Rdev2)
	e.putUint64(a.FSID)
	e.putUint64(a.FileID)
	e.putTime(a.Atime)
	e.putTime(a.Mtime)
	e.putTime(a.Ctime)
}

func (e *xdrEncoder) putPostOpAttr(a *fattr3) {
	if a == nil {
		e.putBool(false)
		return
	}
	e.putBool(true)
	e.putFattr3(*a)
}

// wccAttr is the RFC 1813 pre-operation attribute subset (24 bytes on wire).
type wccAttr struct {
	Size  uint64
	Mtime nfstime3
	Ctime nfstime3
}

func (a fattr3) wcc() *wccAttr {
	return &wccAttr{
		Size:  a.Size,
		Mtime: a.Mtime,
		Ctime: a.Ctime,
	}
}

func (e *xdrEncoder) putPreOpAttr(a *wccAttr) {
	if a == nil {
		e.putBool(false)
		return
	}
	e.putBool(true)
	e.putUint64(a.Size)
	e.putTime(a.Mtime)
	e.putTime(a.Ctime)
}

func (e *xdrEncoder) putWccData(before *wccAttr, after *fattr3) {
	e.putPreOpAttr(before)
	e.putPostOpAttr(after)
}

func (e *xdrEncoder) putPostOpFH(fh []byte) {
	if len(fh) == 0 {
		e.putBool(false)
		return
	}
	e.putBool(true)
	e.putOpaque(fh)
}

// sattr3 is the RFC 1813 set-attributes payload.
type sattr3 struct {
	ModeSet  bool
	Mode     uint32
	UIDSet   bool
	UID      uint32
	GIDSet   bool
	GID      uint32
	SizeSet  bool
	Size     uint64
	AtimeHow uint32
	Atime    nfstime3
	MtimeHow uint32
	Mtime    nfstime3
}

func (d *xdrDecoder) getSattr3() (sattr3, error) {
	var s sattr3
	var err error
	if s.ModeSet, err = d.getBool(); err != nil {
		return s, err
	}
	if s.ModeSet {
		if s.Mode, err = d.getUint32(); err != nil {
			return s, err
		}
	}
	if s.UIDSet, err = d.getBool(); err != nil {
		return s, err
	}
	if s.UIDSet {
		if s.UID, err = d.getUint32(); err != nil {
			return s, err
		}
	}
	if s.GIDSet, err = d.getBool(); err != nil {
		return s, err
	}
	if s.GIDSet {
		if s.GID, err = d.getUint32(); err != nil {
			return s, err
		}
	}
	if s.SizeSet, err = d.getBool(); err != nil {
		return s, err
	}
	if s.SizeSet {
		if s.Size, err = d.getUint64(); err != nil {
			return s, err
		}
	}
	if s.AtimeHow, err = d.getUint32(); err != nil {
		return s, err
	}
	switch s.AtimeHow {
	case timeDontChange, timeSetToServerTime:
	case timeSetToClientTime:
		if s.Atime, err = d.getTime(); err != nil {
			return s, err
		}
	default:
		return s, fmt.Errorf("%w: invalid atime how %d", errGarbageArgs, s.AtimeHow)
	}
	if s.MtimeHow, err = d.getUint32(); err != nil {
		return s, err
	}
	switch s.MtimeHow {
	case timeDontChange, timeSetToServerTime:
	case timeSetToClientTime:
		if s.Mtime, err = d.getTime(); err != nil {
			return s, err
		}
	default:
		return s, fmt.Errorf("%w: invalid mtime how %d", errGarbageArgs, s.MtimeHow)
	}
	return s, nil
}

type diropArgs3 struct {
	DirFH []byte
	Name  string
}

func (d *xdrDecoder) getDiropArgs3() (diropArgs3, error) {
	fh, err := d.getOpaqueSlice(nfs3FHSize)
	if err != nil {
		return diropArgs3{}, err
	}
	// Accept up to mntPathMaxLen on decode so we can return NFS3ERR_NAMETOOLONG
	// when len(name) > nfs3MaxNameLen instead of GARBAGE_ARGS.
	name, err := d.getString(nfs3MaxPathLen)
	if err != nil {
		return diropArgs3{}, err
	}
	return diropArgs3{DirFH: fh, Name: name}, nil
}

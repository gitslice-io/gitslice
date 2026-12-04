package nfsfs

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"gitslice.io/gitslice/client/lazyfs"
)

// testContent implements lazyfs.Content and Fetcher backed by an in-memory map
// plus a temporary cache directory.
type testContent struct {
	mu       sync.Mutex
	blobs    map[string][]byte
	cacheDir string
	fetched  map[string]int
	failFor  map[string]error
}

func newTestContent(t *testing.T) *testContent {
	t.Helper()
	return &testContent{
		blobs:    make(map[string][]byte),
		cacheDir: t.TempDir(),
		fetched:  make(map[string]int),
		failFor:  make(map[string]error),
	}
}

func (c *testContent) put(data []byte) string {
	sum := sha256.Sum256(data)
	h := "sha256:" + hex.EncodeToString(sum[:])
	c.mu.Lock()
	cp := make([]byte, len(data))
	copy(cp, data)
	c.blobs[h] = cp
	c.mu.Unlock()
	return h
}

func (c *testContent) ensureCached(hash string) (string, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	data, ok := c.blobs[hash]
	if !ok {
		return "", false, os.ErrNotExist
	}
	local := filepath.Join(c.cacheDir, sanitizeHash(hash))
	if _, err := os.Stat(local); err == nil {
		return local, false, nil
	}
	tmp, err := os.CreateTemp(c.cacheDir, "blob-*")
	if err != nil {
		return "", false, err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", false, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", false, err
	}
	if err := os.Rename(tmpName, local); err != nil {
		_ = os.Remove(tmpName)
		return "", false, err
	}
	return local, true, nil
}

func (c *testContent) Open(_ context.Context, hash string) (io.ReadCloser, error) {
	local, _, err := c.ensureCached(hash)
	if err != nil {
		return nil, err
	}
	return os.Open(local)
}

func (c *testContent) HashFile(p string) (string, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	return c.HashBytes(data)
}

func (c *testContent) HashBytes(data []byte) (string, error) {
	return c.put(data), nil
}

func (c *testContent) Fetch(_ context.Context, p string, attr lazyfs.Attr) (string, bool, error) {
	c.mu.Lock()
	if err, ok := c.failFor[p]; ok {
		c.mu.Unlock()
		return "", false, err
	}
	c.mu.Unlock()
	local, fetched, err := c.ensureCached(attr.ContentHash)
	if err != nil {
		return "", false, err
	}
	if fetched {
		c.mu.Lock()
		c.fetched[p]++
		c.mu.Unlock()
	}
	return local, fetched, nil
}

func sanitizeHash(h string) string {
	out := make([]byte, len(h))
	for i := 0; i < len(h); i++ {
		if h[i] == ':' || h[i] == '/' {
			out[i] = '_'
		} else {
			out[i] = h[i]
		}
	}
	return string(out)
}

// testRPCClient is a lightweight RFC 5531 + RFC 1813 client over TCP for tests.
type testRPCClient struct {
	conn net.Conn
	xid  atomic.Uint32
	mu   sync.Mutex
}

func dialTestRPC(t *testing.T, addr string) *testRPCClient {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &testRPCClient{conn: conn}
}

func (c *testRPCClient) callRaw(prog, vers, proc uint32, args []byte) (*xdrDecoder, uint32, uint32, error) {
	return c.callCustom(rpcVersion, prog, vers, proc, authSys, args, 0)
}

// callCustom sends an ONC RPC call, optionally splitting the record across
// multiple RFC 5531 record-marking fragments when maxFrag > 0.
func (c *testRPCClient) callCustom(rpcv, prog, vers, proc, credFlavor uint32, args []byte, maxFrag int) (*xdrDecoder, uint32, uint32, error) {
	xid := c.xid.Add(1)
	enc := newXDREncoder(64 + len(args))
	enc.putUint32(xid)
	enc.putUint32(rpcMsgCall)
	enc.putUint32(rpcv)
	enc.putUint32(prog)
	enc.putUint32(vers)
	enc.putUint32(proc)
	enc.putUint32(credFlavor)
	if credFlavor == authSys {
		authEnc := newXDREncoder(32)
		authEnc.putUint32(1)           // stamp
		authEnc.putString("localhost") // machinename
		authEnc.putUint32(1000)        // uid
		authEnc.putUint32(1000)        // gid
		authEnc.putUint32(1)           // gids len
		authEnc.putUint32(1000)
		enc.putOpaque(authEnc.bytes())
	} else {
		enc.putOpaque(nil)
	}
	enc.putUint32(authNone)
	enc.putOpaque(nil)
	enc.buf = append(enc.buf, args...)

	c.mu.Lock()
	defer c.mu.Unlock()

	if maxFrag <= 0 || len(enc.bytes()) <= maxFrag {
		if err := writeRPCMessage(c.conn, enc.bytes()); err != nil {
			return nil, 0, 0, err
		}
	} else {
		raw := enc.bytes()
		for off := 0; off < len(raw); {
			end := off + maxFrag
			last := false
			if end >= len(raw) {
				end = len(raw)
				last = true
			}
			var hdr [4]byte
			word := uint32(end - off)
			if last {
				word |= rmLastFragment
			}
			binary.BigEndian.PutUint32(hdr[:], word)
			if _, err := c.conn.Write(hdr[:]); err != nil {
				return nil, 0, 0, err
			}
			if _, err := c.conn.Write(raw[off:end]); err != nil {
				return nil, 0, 0, err
			}
			off = end
		}
	}

	reply, err := readRPCMessage(c.conn)
	if err != nil {
		return nil, 0, 0, err
	}
	dec := newXDRDecoder(reply)
	rxid, err := dec.getUint32()
	if err != nil {
		return nil, 0, 0, err
	}
	if rxid != xid {
		return nil, 0, 0, fmt.Errorf("xid mismatch: got %d want %d", rxid, xid)
	}
	mtype, err := dec.getUint32()
	if err != nil || mtype != rpcMsgReply {
		return nil, 0, 0, fmt.Errorf("unexpected mtype=%d err=%v", mtype, err)
	}
	replyStat, err := dec.getUint32()
	if err != nil {
		return nil, 0, 0, err
	}
	if replyStat == rpcReplyDenied {
		rejectStat, err := dec.getUint32()
		return dec, replyStat, rejectStat, err
	}
	// Accepted: verf flavor + opaque + accept_stat
	if _, err := dec.getUint32(); err != nil {
		return nil, 0, 0, err
	}
	if _, err := dec.getOpaqueSlice(maxAuthBodyLen); err != nil {
		return nil, 0, 0, err
	}
	acceptStat, err := dec.getUint32()
	return dec, replyStat, acceptStat, err
}

func (c *testRPCClient) mustCall(t *testing.T, prog, vers, proc uint32, args []byte) *xdrDecoder {
	t.Helper()
	dec, rstat, astat, err := c.callRaw(prog, vers, proc, args)
	if err != nil {
		t.Fatalf("rpc call (%d,%d,%d) error: %v", prog, vers, proc, err)
	}
	if rstat != rpcReplyAccepted || astat != rpcAcceptSuccess {
		t.Fatalf("rpc call (%d,%d,%d) rejected/failed: replyStat=%d acceptStat=%d", prog, vers, proc, rstat, astat)
	}
	return dec
}

// Decoders for test assertions.
func decodeFattr3(t *testing.T, d *xdrDecoder) fattr3 {
	t.Helper()
	var a fattr3
	var err error
	if a.Type, err = d.getUint32(); err != nil {
		t.Fatalf("fattr3.type: %v", err)
	}
	if a.Mode, err = d.getUint32(); err != nil {
		t.Fatalf("fattr3.mode: %v", err)
	}
	if a.Nlink, err = d.getUint32(); err != nil {
		t.Fatalf("fattr3.nlink: %v", err)
	}
	if a.UID, err = d.getUint32(); err != nil {
		t.Fatalf("fattr3.uid: %v", err)
	}
	if a.GID, err = d.getUint32(); err != nil {
		t.Fatalf("fattr3.gid: %v", err)
	}
	if a.Size, err = d.getUint64(); err != nil {
		t.Fatalf("fattr3.size: %v", err)
	}
	if a.Used, err = d.getUint64(); err != nil {
		t.Fatalf("fattr3.used: %v", err)
	}
	if a.Rdev1, err = d.getUint32(); err != nil {
		t.Fatalf("fattr3.rdev1: %v", err)
	}
	if a.Rdev2, err = d.getUint32(); err != nil {
		t.Fatalf("fattr3.rdev2: %v", err)
	}
	if a.FSID, err = d.getUint64(); err != nil {
		t.Fatalf("fattr3.fsid: %v", err)
	}
	if a.FileID, err = d.getUint64(); err != nil {
		t.Fatalf("fattr3.fileid: %v", err)
	}
	if a.Atime, err = d.getTime(); err != nil {
		t.Fatalf("fattr3.atime: %v", err)
	}
	if a.Mtime, err = d.getTime(); err != nil {
		t.Fatalf("fattr3.mtime: %v", err)
	}
	if a.Ctime, err = d.getTime(); err != nil {
		t.Fatalf("fattr3.ctime: %v", err)
	}
	return a
}

func decodePostOpAttr(t *testing.T, d *xdrDecoder) *fattr3 {
	t.Helper()
	ok, err := d.getBool()
	if err != nil {
		t.Fatalf("post_op_attr bool: %v", err)
	}
	if !ok {
		return nil
	}
	a := decodeFattr3(t, d)
	return &a
}

func decodePreOpAttr(t *testing.T, d *xdrDecoder) *wccAttr {
	t.Helper()
	ok, err := d.getBool()
	if err != nil {
		t.Fatalf("pre_op_attr bool: %v", err)
	}
	if !ok {
		return nil
	}
	var w wccAttr
	var err2 error
	if w.Size, err2 = d.getUint64(); err2 != nil {
		t.Fatalf("wcc.size: %v", err2)
	}
	if w.Mtime, err2 = d.getTime(); err2 != nil {
		t.Fatalf("wcc.mtime: %v", err2)
	}
	if w.Ctime, err2 = d.getTime(); err2 != nil {
		t.Fatalf("wcc.ctime: %v", err2)
	}
	return &w
}

func decodeWccData(t *testing.T, d *xdrDecoder) (*wccAttr, *fattr3) {
	t.Helper()
	return decodePreOpAttr(t, d), decodePostOpAttr(t, d)
}

func decodePostOpFH(t *testing.T, d *xdrDecoder) []byte {
	t.Helper()
	ok, err := d.getBool()
	if err != nil {
		t.Fatalf("post_op_fh bool: %v", err)
	}
	if !ok {
		return nil
	}
	fh, err := d.getOpaque(nfs3FHSize)
	if err != nil {
		t.Fatalf("post_op_fh opaque: %v", err)
	}
	return fh
}

func encodeSattr3(enc *xdrEncoder, s sattr3) {
	enc.putBool(s.ModeSet)
	if s.ModeSet {
		enc.putUint32(s.Mode)
	}
	enc.putBool(s.UIDSet)
	if s.UIDSet {
		enc.putUint32(s.UID)
	}
	enc.putBool(s.GIDSet)
	if s.GIDSet {
		enc.putUint32(s.GID)
	}
	enc.putBool(s.SizeSet)
	if s.SizeSet {
		enc.putUint64(s.Size)
	}
	enc.putUint32(s.AtimeHow)
	if s.AtimeHow == timeSetToClientTime {
		enc.putTime(s.Atime)
	}
	enc.putUint32(s.MtimeHow)
	if s.MtimeHow == timeSetToClientTime {
		enc.putTime(s.Mtime)
	}
}

func (c *testRPCClient) mountMnt(t *testing.T, dirpath string) (uint32, []byte, []uint32) {
	t.Helper()
	enc := newXDREncoder(32)
	enc.putString(dirpath)
	dec := c.mustCall(t, mountProgram, mountVersion, mountProcMnt, enc.bytes())
	st, err := dec.getUint32()
	if err != nil {
		t.Fatalf("mnt status: %v", err)
	}
	if st != mnt3OK {
		return st, nil, nil
	}
	fh, err := dec.getOpaque(nfs3FHSize)
	if err != nil {
		t.Fatalf("mnt fh: %v", err)
	}
	n, err := dec.getUint32()
	if err != nil {
		t.Fatalf("mnt auth count: %v", err)
	}
	flavors := make([]uint32, n)
	for i := range flavors {
		if flavors[i], err = dec.getUint32(); err != nil {
			t.Fatalf("mnt flavor[%d]: %v", i, err)
		}
	}
	return st, fh, flavors
}

func (c *testRPCClient) nfsGetAttr(t *testing.T, fh []byte) (uint32, fattr3) {
	t.Helper()
	enc := newXDREncoder(32)
	enc.putOpaque(fh)
	dec := c.mustCall(t, nfsProgram, nfsVersion, nfsProcGetAttr, enc.bytes())
	st, err := dec.getUint32()
	if err != nil {
		t.Fatalf("getattr status: %v", err)
	}
	if st != nfs3OK {
		return st, fattr3{}
	}
	return st, decodeFattr3(t, dec)
}

func (c *testRPCClient) nfsLookup(t *testing.T, dirFH []byte, name string) (uint32, []byte, *fattr3, *fattr3) {
	t.Helper()
	enc := newXDREncoder(64)
	enc.putOpaque(dirFH)
	enc.putString(name)
	dec := c.mustCall(t, nfsProgram, nfsVersion, nfsProcLookup, enc.bytes())
	st, err := dec.getUint32()
	if err != nil {
		t.Fatalf("lookup status: %v", err)
	}
	if st != nfs3OK {
		dirAttr := decodePostOpAttr(t, dec)
		return st, nil, nil, dirAttr
	}
	fh, err := dec.getOpaque(nfs3FHSize)
	if err != nil {
		t.Fatalf("lookup fh: %v", err)
	}
	objAttr := decodePostOpAttr(t, dec)
	dirAttr := decodePostOpAttr(t, dec)
	return st, fh, objAttr, dirAttr
}

func (c *testRPCClient) nfsRead(t *testing.T, fh []byte, offset uint64, count uint32) (uint32, []byte, bool, *fattr3) {
	t.Helper()
	enc := newXDREncoder(48)
	enc.putOpaque(fh)
	enc.putUint64(offset)
	enc.putUint32(count)
	dec := c.mustCall(t, nfsProgram, nfsVersion, nfsProcRead, enc.bytes())
	st, err := dec.getUint32()
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	fa := decodePostOpAttr(t, dec)
	if st != nfs3OK {
		return st, nil, false, fa
	}
	gotCount, err := dec.getUint32()
	if err != nil {
		t.Fatalf("read count: %v", err)
	}
	eof, err := dec.getBool()
	if err != nil {
		t.Fatalf("read eof: %v", err)
	}
	data, err := dec.getOpaque(nfs3MaxReadSize)
	if err != nil {
		t.Fatalf("read data: %v", err)
	}
	if uint32(len(data)) != gotCount {
		t.Fatalf("read count mismatch: %d != len(%d)", gotCount, len(data))
	}
	return st, data, eof, fa
}

func (c *testRPCClient) nfsWrite(t *testing.T, fh []byte, offset uint64, stable uint32, data []byte) (uint32, uint32, uint32, [8]byte, *wccAttr, *fattr3) {
	t.Helper()
	enc := newXDREncoder(64 + len(data))
	enc.putOpaque(fh)
	enc.putUint64(offset)
	enc.putUint32(uint32(len(data)))
	enc.putUint32(stable)
	enc.putOpaque(data)
	dec := c.mustCall(t, nfsProgram, nfsVersion, nfsProcWrite, enc.bytes())
	st, err := dec.getUint32()
	if err != nil {
		t.Fatalf("write status: %v", err)
	}
	pre, post := decodeWccData(t, dec)
	if st != nfs3OK {
		return st, 0, 0, [8]byte{}, pre, post
	}
	count, err := dec.getUint32()
	if err != nil {
		t.Fatalf("write count: %v", err)
	}
	committed, err := dec.getUint32()
	if err != nil {
		t.Fatalf("write committed: %v", err)
	}
	verfBytes, err := dec.getFixedOpaque(nfs3WriteVerfSize)
	if err != nil {
		t.Fatalf("write verf: %v", err)
	}
	var verf [8]byte
	copy(verf[:], verfBytes)
	return st, count, committed, verf, pre, post
}

func (c *testRPCClient) nfsCreate(t *testing.T, dirFH []byte, name string, mode uint32, sa sattr3, exclVerf [8]byte) (uint32, []byte, *fattr3, *wccAttr, *fattr3) {
	t.Helper()
	enc := newXDREncoder(128)
	enc.putOpaque(dirFH)
	enc.putString(name)
	enc.putUint32(mode)
	if mode == createExclusive {
		enc.putFixedOpaque(exclVerf[:])
	} else {
		encodeSattr3(enc, sa)
	}
	dec := c.mustCall(t, nfsProgram, nfsVersion, nfsProcCreate, enc.bytes())
	st, err := dec.getUint32()
	if err != nil {
		t.Fatalf("create status: %v", err)
	}
	if st != nfs3OK {
		pre, post := decodeWccData(t, dec)
		return st, nil, nil, pre, post
	}
	fh := decodePostOpFH(t, dec)
	objAttr := decodePostOpAttr(t, dec)
	pre, post := decodeWccData(t, dec)
	return st, fh, objAttr, pre, post
}

func (c *testRPCClient) nfsMkdir(t *testing.T, dirFH []byte, name string, sa sattr3) (uint32, []byte, *fattr3, *wccAttr, *fattr3) {
	t.Helper()
	enc := newXDREncoder(128)
	enc.putOpaque(dirFH)
	enc.putString(name)
	encodeSattr3(enc, sa)
	dec := c.mustCall(t, nfsProgram, nfsVersion, nfsProcMkdir, enc.bytes())
	st, err := dec.getUint32()
	if err != nil {
		t.Fatalf("mkdir status: %v", err)
	}
	if st != nfs3OK {
		pre, post := decodeWccData(t, dec)
		return st, nil, nil, pre, post
	}
	fh := decodePostOpFH(t, dec)
	objAttr := decodePostOpAttr(t, dec)
	pre, post := decodeWccData(t, dec)
	return st, fh, objAttr, pre, post
}

func (c *testRPCClient) nfsSymlink(t *testing.T, dirFH []byte, name, target string) (uint32, []byte, *fattr3, *wccAttr, *fattr3) {
	t.Helper()
	enc := newXDREncoder(128)
	enc.putOpaque(dirFH)
	enc.putString(name)
	encodeSattr3(enc, sattr3{})
	enc.putString(target)
	dec := c.mustCall(t, nfsProgram, nfsVersion, nfsProcSymlink, enc.bytes())
	st, err := dec.getUint32()
	if err != nil {
		t.Fatalf("symlink status: %v", err)
	}
	if st != nfs3OK {
		pre, post := decodeWccData(t, dec)
		return st, nil, nil, pre, post
	}
	fh := decodePostOpFH(t, dec)
	objAttr := decodePostOpAttr(t, dec)
	pre, post := decodeWccData(t, dec)
	return st, fh, objAttr, pre, post
}

func (c *testRPCClient) nfsReadlink(t *testing.T, fh []byte) (uint32, string, *fattr3) {
	t.Helper()
	enc := newXDREncoder(48)
	enc.putOpaque(fh)
	dec := c.mustCall(t, nfsProgram, nfsVersion, nfsProcReadlink, enc.bytes())
	st, err := dec.getUint32()
	if err != nil {
		t.Fatalf("readlink status: %v", err)
	}
	fa := decodePostOpAttr(t, dec)
	if st != nfs3OK {
		return st, "", fa
	}
	target, err := dec.getString(nfs3MaxPathLen)
	if err != nil {
		t.Fatalf("readlink data: %v", err)
	}
	return st, target, fa
}

func (c *testRPCClient) nfsRemove(t *testing.T, dirFH []byte, name string) (uint32, *wccAttr, *fattr3) {
	t.Helper()
	enc := newXDREncoder(64)
	enc.putOpaque(dirFH)
	enc.putString(name)
	dec := c.mustCall(t, nfsProgram, nfsVersion, nfsProcRemove, enc.bytes())
	st, err := dec.getUint32()
	if err != nil {
		t.Fatalf("remove status: %v", err)
	}
	pre, post := decodeWccData(t, dec)
	return st, pre, post
}

func (c *testRPCClient) nfsRmdir(t *testing.T, dirFH []byte, name string) (uint32, *wccAttr, *fattr3) {
	t.Helper()
	enc := newXDREncoder(64)
	enc.putOpaque(dirFH)
	enc.putString(name)
	dec := c.mustCall(t, nfsProgram, nfsVersion, nfsProcRmdir, enc.bytes())
	st, err := dec.getUint32()
	if err != nil {
		t.Fatalf("rmdir status: %v", err)
	}
	pre, post := decodeWccData(t, dec)
	return st, pre, post
}

func (c *testRPCClient) nfsRename(t *testing.T, fromDirFH []byte, fromName string, toDirFH []byte, toName string) (uint32, *wccAttr, *fattr3, *wccAttr, *fattr3) {
	t.Helper()
	enc := newXDREncoder(128)
	enc.putOpaque(fromDirFH)
	enc.putString(fromName)
	enc.putOpaque(toDirFH)
	enc.putString(toName)
	dec := c.mustCall(t, nfsProgram, nfsVersion, nfsProcRename, enc.bytes())
	st, err := dec.getUint32()
	if err != nil {
		t.Fatalf("rename status: %v", err)
	}
	fPre, fPost := decodeWccData(t, dec)
	tPre, tPost := decodeWccData(t, dec)
	return st, fPre, fPost, tPre, tPost
}

func (c *testRPCClient) nfsSetAttr(t *testing.T, fh []byte, sa sattr3, guard *nfstime3) (uint32, *wccAttr, *fattr3) {
	t.Helper()
	enc := newXDREncoder(128)
	enc.putOpaque(fh)
	encodeSattr3(enc, sa)
	if guard != nil {
		enc.putBool(true)
		enc.putTime(*guard)
	} else {
		enc.putBool(false)
	}
	dec := c.mustCall(t, nfsProgram, nfsVersion, nfsProcSetAttr, enc.bytes())
	st, err := dec.getUint32()
	if err != nil {
		t.Fatalf("setattr status: %v", err)
	}
	pre, post := decodeWccData(t, dec)
	return st, pre, post
}

func (c *testRPCClient) nfsCommit(t *testing.T, fh []byte, offset uint64, count uint32) (uint32, [8]byte, *wccAttr, *fattr3) {
	t.Helper()
	enc := newXDREncoder(48)
	enc.putOpaque(fh)
	enc.putUint64(offset)
	enc.putUint32(count)
	dec := c.mustCall(t, nfsProgram, nfsVersion, nfsProcCommit, enc.bytes())
	st, err := dec.getUint32()
	if err != nil {
		t.Fatalf("commit status: %v", err)
	}
	pre, post := decodeWccData(t, dec)
	if st != nfs3OK {
		return st, [8]byte{}, pre, post
	}
	verfBytes, err := dec.getFixedOpaque(nfs3WriteVerfSize)
	if err != nil {
		t.Fatalf("commit verf: %v", err)
	}
	var verf [8]byte
	copy(verf[:], verfBytes)
	return st, verf, pre, post
}

func (c *testRPCClient) nfsAccess(t *testing.T, fh []byte, req uint32) (uint32, uint32, *fattr3) {
	t.Helper()
	enc := newXDREncoder(48)
	enc.putOpaque(fh)
	enc.putUint32(req)
	dec := c.mustCall(t, nfsProgram, nfsVersion, nfsProcAccess, enc.bytes())
	st, err := dec.getUint32()
	if err != nil {
		t.Fatalf("access status: %v", err)
	}
	fa := decodePostOpAttr(t, dec)
	if st != nfs3OK {
		return st, 0, fa
	}
	granted, err := dec.getUint32()
	if err != nil {
		t.Fatalf("access granted: %v", err)
	}
	return st, granted, fa
}

type testDirEntry struct {
	FileID uint64
	Name   string
	Cookie uint64
	Attr   *fattr3
	FH     []byte
}

func (c *testRPCClient) nfsReaddir(t *testing.T, fh []byte, cookie uint64, verf [8]byte, count uint32) (uint32, [8]byte, []testDirEntry, bool, *fattr3) {
	t.Helper()
	enc := newXDREncoder(64)
	enc.putOpaque(fh)
	enc.putUint64(cookie)
	enc.putFixedOpaque(verf[:])
	enc.putUint32(count)
	dec := c.mustCall(t, nfsProgram, nfsVersion, nfsProcReaddir, enc.bytes())
	st, err := dec.getUint32()
	if err != nil {
		t.Fatalf("readdir status: %v", err)
	}
	dirFA := decodePostOpAttr(t, dec)
	if st != nfs3OK {
		return st, [8]byte{}, nil, false, dirFA
	}
	vBytes, err := dec.getFixedOpaque(nfs3CookieVerfSize)
	if err != nil {
		t.Fatalf("readdir verf: %v", err)
	}
	var outVerf [8]byte
	copy(outVerf[:], vBytes)
	var list []testDirEntry
	for {
		follows, err := dec.getBool()
		if err != nil {
			t.Fatalf("readdir follows: %v", err)
		}
		if !follows {
			break
		}
		fid, err := dec.getUint64()
		if err != nil {
			t.Fatalf("readdir fileid: %v", err)
		}
		name, err := dec.getString(nfs3MaxNameLen)
		if err != nil {
			t.Fatalf("readdir name: %v", err)
		}
		ck, err := dec.getUint64()
		if err != nil {
			t.Fatalf("readdir cookie: %v", err)
		}
		list = append(list, testDirEntry{FileID: fid, Name: name, Cookie: ck})
	}
	eof, err := dec.getBool()
	if err != nil {
		t.Fatalf("readdir eof: %v", err)
	}
	return st, outVerf, list, eof, dirFA
}

func (c *testRPCClient) nfsReaddirPlus(t *testing.T, fh []byte, cookie uint64, verf [8]byte, dircount, maxcount uint32) (uint32, [8]byte, []testDirEntry, bool, *fattr3) {
	t.Helper()
	enc := newXDREncoder(64)
	enc.putOpaque(fh)
	enc.putUint64(cookie)
	enc.putFixedOpaque(verf[:])
	enc.putUint32(dircount)
	enc.putUint32(maxcount)
	dec := c.mustCall(t, nfsProgram, nfsVersion, nfsProcReaddirPlus, enc.bytes())
	st, err := dec.getUint32()
	if err != nil {
		t.Fatalf("readdirplus status: %v", err)
	}
	dirFA := decodePostOpAttr(t, dec)
	if st != nfs3OK {
		return st, [8]byte{}, nil, false, dirFA
	}
	vBytes, err := dec.getFixedOpaque(nfs3CookieVerfSize)
	if err != nil {
		t.Fatalf("readdirplus verf: %v", err)
	}
	var outVerf [8]byte
	copy(outVerf[:], vBytes)
	var list []testDirEntry
	for {
		follows, err := dec.getBool()
		if err != nil {
			t.Fatalf("readdirplus follows: %v", err)
		}
		if !follows {
			break
		}
		fid, err := dec.getUint64()
		if err != nil {
			t.Fatalf("readdirplus fileid: %v", err)
		}
		name, err := dec.getString(nfs3MaxNameLen)
		if err != nil {
			t.Fatalf("readdirplus name: %v", err)
		}
		ck, err := dec.getUint64()
		if err != nil {
			t.Fatalf("readdirplus cookie: %v", err)
		}
		attr := decodePostOpAttr(t, dec)
		efh := decodePostOpFH(t, dec)
		list = append(list, testDirEntry{FileID: fid, Name: name, Cookie: ck, Attr: attr, FH: efh})
	}
	eof, err := dec.getBool()
	if err != nil {
		t.Fatalf("readdirplus eof: %v", err)
	}
	return st, outVerf, list, eof, dirFA
}

// assertErrIs checks errors.Is for helper readability.
func assertErrIs(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("got error %v, want %v", got, want)
	}
}

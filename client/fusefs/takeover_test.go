//go:build linux || darwin

package fusefs

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"runtime"
	"syscall"
	"testing"
	"time"
	"unsafe"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"gitslice.io/gitslice/client/lazyfs"
	"golang.org/x/sys/unix"
)

const (
	testOpLookup   = uint32(1)
	testOpForget   = uint32(2)
	testOpGetattr  = uint32(3)
	testOpOpen     = uint32(14)
	testOpRead     = uint32(15)
	testOpRelease  = uint32(18)
	testOpGetxattr = uint32(22)
	testOpInit     = uint32(26)
)

func buildFuseReq(opcode uint32, unique, nodeID uint64, pid uint32, body, payload []byte) []byte {
	hdrSize := int(unsafe.Sizeof(fuse.InHeader{}))
	total := hdrSize + len(body) + len(payload)
	pkt := make([]byte, total)
	hdr := (*fuse.InHeader)(unsafe.Pointer(&pkt[0]))
	hdr.Length = uint32(total)
	hdr.Opcode = opcode
	hdr.Unique = unique
	hdr.NodeId = nodeID
	hdr.Caller.Pid = pid
	copy(pkt[hdrSize:], body)
	copy(pkt[hdrSize+len(body):], payload)
	return pkt
}

func sendFuseReq(t *testing.T, kernelFD int, pkt []byte) (int32, []byte) {
	t.Helper()
	if _, err := syscall.Write(kernelFD, pkt); err != nil {
		t.Fatalf("write fuse req: %v", err)
	}
	return readFuseMsg(t, kernelFD, 2*time.Second)
}

func readFuseMsg(t *testing.T, kernelFD int, timeout time.Duration) (int32, []byte) {
	t.Helper()
	fds := []unix.PollFd{{Fd: int32(kernelFD), Events: unix.POLLIN}}
	n, err := unix.Poll(fds, int(timeout.Milliseconds()))
	if err != nil {
		t.Fatalf("poll kernelFD: %v", err)
	}
	if n == 0 {
		t.Fatalf("timed out waiting for FUSE reply/notify on kernelFD")
	}
	buf := make([]byte, 64*1024)
	rn, err := syscall.Read(kernelFD, buf)
	if err != nil {
		t.Fatalf("read kernelFD: %v", err)
	}
	if rn < fuseOutHeaderSize {
		t.Fatalf("short FUSE reply: %d bytes", rn)
	}
	status := int32(binary.LittleEndian.Uint32(buf[4:8]))
	return status, buf[:rn]
}

func startTestSession(t *testing.T, dir string, daemonFD int, layer *lazyfs.FS, fetcher Fetcher, opts Options) *Mounted {
	return startTestSessionWithUnmount(t, dir, daemonFD, layer, fetcher, opts, nil)
}

func startTestSessionWithUnmount(t *testing.T, dir string, daemonFD int, layer *lazyfs.FS, fetcher Fetcher, opts Options, unmountFn func(string) error) *Mounted {
	t.Helper()
	m, err := newMountState(layer, fetcher, opts)
	if err != nil {
		t.Fatal(err)
	}
	gofsOpts := buildGoFSOptions(opts)
	session, err := newDevFuseSession(dir, daemonFD, opts, gofsOpts.MaxWrite, unmountFn)
	if err != nil {
		m.stopBackground()
		t.Fatal(err)
	}
	gofsOpts.ServerCallbacks = session
	root := &node{m: m}
	rawFS := gofs.NewNodeFS(root, gofsOpts)
	wrapped := newTakeoverRawFS(rawFS)
	ps := fuse.NewProtocolServer(wrapped, &gofsOpts.MountOptions)
	session.bind(wrapped, ps)
	mounted := &Mounted{m: m, root: root, session: session}
	mounted.bindLifecycle()
	if err := session.start(); err != nil {
		mounted.stopBackground()
		t.Fatal(err)
	}
	return mounted
}

func TestTakeoverStateJSONRoundTrip(t *testing.T) {
	orig := TakeoverState{
		Version:    takeoverStateVersion,
		MountPoint: "/tmp/mnt",
		FsName:     "gitslice:acme/app",
		ReadOnly:   false,
		UID:        1000,
		GID:        1000,
		MaxWrite:   DefaultMaxWrite,
		InitInRaw:  []byte{1, 2, 3, 4},
		RootGen:    3,
		GenSeq:     7,
		PathGen:    map[string]uint64{"/a.txt": 5},
		SubtreeGen: map[string]uint64{"/dir": 6},
		Inodes: []TakeoverInodeRecord{
			{NodeID: 2, Path: "/dir", Ino: inodeFor("/dir"), Gen: 6, Mode: syscall.S_IFDIR, LookupCount: 2},
		},
		OpenFiles: []TakeoverFileRecord{
			{Fh: 1, NodeID: 3, Path: "/a.txt", Flags: syscall.O_RDONLY},
		},
	}
	raw, err := json.Marshal(orig)
	if err != nil {
		t.Fatal(err)
	}
	var decoded TakeoverState
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Version != orig.Version || decoded.MountPoint != orig.MountPoint || decoded.GenSeq != 7 || len(decoded.Inodes) != 1 || len(decoded.OpenFiles) != 1 {
		t.Fatalf("round-trip mismatch: %+v", decoded)
	}
}

func TestTakeoverBinaryProtocolEndToEnd(t *testing.T) {
	body := []byte("hello across takeover\n")
	hash := "sha256:" + sha256Hex(body)
	fetcher := &spyFetcher{
		dir:     t.TempDir(),
		content: map[string][]byte{hash: body},
	}
	base, err := lazyfs.NewManifest("c1", []lazyfs.BaseEntry{
		{Path: "/dir/hello.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(body)), ContentHash: hash},
	})
	if err != nil {
		t.Fatal(err)
	}
	layer, err := lazyfs.Open(t.TempDir(), base, unitMemContent{}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = layer.Close() })

	// SOCK_DGRAM Unix socketpair mirrors /dev/fuse packet boundaries on both
	// macOS and Linux, allowing full binary protocol takeover testing under -race.
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	kernelFD, daemonFD := fds[0], fds[1]
	t.Cleanup(func() { _ = syscall.Close(kernelFD) })

	opts := Options{
		FsName: "gitslice:test/takeover",
		UID:    1000,
		GID:    1000,
	}
	dir := t.TempDir()
	mounted1 := startTestSession(t, dir, daemonFD, layer, fetcher, opts)

	var unique uint64 = 1
	nextUnique := func() uint64 {
		u := unique
		unique++
		return u
	}

	// 1. Send FUSE_INIT and verify negotiated tuning flags.
	initBody := make([]byte, int(unsafe.Sizeof(fuse.InitIn{}))-int(unsafe.Sizeof(fuse.InHeader{})))
	binary.LittleEndian.PutUint32(initBody[0:4], 7)         // Major
	binary.LittleEndian.PutUint32(initBody[4:8], 38)        // Minor
	binary.LittleEndian.PutUint32(initBody[8:12], 128*1024) // MaxReadAhead
	binary.LittleEndian.PutUint32(initBody[12:16], uint32(fuse.CAP_CACHE_SYMLINKS|fuse.CAP_ASYNC_READ|fuse.CAP_READDIRPLUS))
	st, reply := sendFuseReq(t, kernelFD, buildFuseReq(testOpInit, nextUnique(), 0, 100, initBody, nil))
	if st != 0 {
		t.Fatalf("FUSE_INIT status = %d", st)
	}
	initOut := (*fuse.InitOut)(unsafe.Pointer(&reply[fuseOutHeaderSize]))
	if initOut.MaxBackground != DefaultMaxBackground || initOut.CongestionThreshold != DefaultCongestionThreshold {
		t.Fatalf("InitOut queue tuning = (%d, %d), want (%d, %d)", initOut.MaxBackground, initOut.CongestionThreshold, DefaultMaxBackground, DefaultCongestionThreshold)
	}
	if initOut.Flags64()&fuse.CAP_CACHE_SYMLINKS == 0 {
		t.Fatalf("InitOut did not negotiate CAP_CACHE_SYMLINKS: flags=%#x", initOut.Flags64())
	}

	// 2. Lookup /dir and /dir/hello.txt.
	st, reply = sendFuseReq(t, kernelFD, buildFuseReq(testOpLookup, nextUnique(), fuse.FUSE_ROOT_ID, 2001, nil, []byte("dir\x00")))
	if st != 0 {
		t.Fatalf("LOOKUP(dir) status = %d", st)
	}
	dirOut := (*fuse.EntryOut)(unsafe.Pointer(&reply[fuseOutHeaderSize]))
	dirNodeID := dirOut.NodeId

	st, reply = sendFuseReq(t, kernelFD, buildFuseReq(testOpLookup, nextUnique(), dirNodeID, 2001, nil, []byte("hello.txt\x00")))
	if st != 0 {
		t.Fatalf("LOOKUP(hello.txt) status = %d", st)
	}
	fileOut := (*fuse.EntryOut)(unsafe.Pointer(&reply[fuseOutHeaderSize]))
	fileNodeID := fileOut.NodeId

	// 3. GETXATTR user.gitslice.hash on fileNodeID must work with 0 fetches.
	getxattrBody := make([]byte, int(unsafe.Sizeof(fuse.GetXAttrIn{}))-int(unsafe.Sizeof(fuse.InHeader{})))
	binary.LittleEndian.PutUint32(getxattrBody[0:4], 128) // Size
	st, reply = sendFuseReq(t, kernelFD, buildFuseReq(testOpGetxattr, nextUnique(), fileNodeID, 2001, getxattrBody, []byte(XAttrContentHash+"\x00")))
	if st != 0 || string(reply[fuseOutHeaderSize:]) != hash {
		t.Fatalf("GETXATTR = (%d, %q), want (0, %q)", st, string(reply[fuseOutHeaderSize:]), hash)
	}
	fetcher.mu.Lock()
	if fetcher.calls != 0 {
		t.Fatalf("GETXATTR triggered fetch: %d", fetcher.calls)
	}
	fetcher.mu.Unlock()

	// 4. OPEN and READ fileNodeID.
	openBody := make([]byte, 8) // Flags + Mode
	binary.LittleEndian.PutUint32(openBody[0:4], syscall.O_RDONLY)
	st, reply = sendFuseReq(t, kernelFD, buildFuseReq(testOpOpen, nextUnique(), fileNodeID, 2001, openBody, nil))
	if st != 0 {
		t.Fatalf("OPEN status = %d", st)
	}
	openOut := (*fuse.OpenOut)(unsafe.Pointer(&reply[fuseOutHeaderSize]))
	fileFh := openOut.Fh

	readBody := make([]byte, int(unsafe.Sizeof(fuse.ReadIn{}))-int(unsafe.Sizeof(fuse.InHeader{})))
	binary.LittleEndian.PutUint64(readBody[0:8], fileFh)
	binary.LittleEndian.PutUint64(readBody[8:16], 0)
	binary.LittleEndian.PutUint32(readBody[16:20], 64)
	st, reply = sendFuseReq(t, kernelFD, buildFuseReq(testOpRead, nextUnique(), fileNodeID, 2001, readBody, nil))
	if st != 0 || string(reply[fuseOutHeaderSize:]) != string(body) {
		t.Fatalf("READ before takeover = (%d, %q)", st, string(reply[fuseOutHeaderSize:]))
	}

	// 5. ExportTakeover + rollback test (close dupFD, ResumeTakeover, verify serving resumes!).
	rollbackFD, _, err := mounted1.ExportTakeover()
	if err != nil {
		t.Fatalf("ExportTakeover (rollback test): %v", err)
	}
	_ = syscall.Close(rollbackFD)
	if err := mounted1.ResumeTakeover(); err != nil {
		t.Fatalf("ResumeTakeover: %v", err)
	}
	getattrBody := make([]byte, int(unsafe.Sizeof(fuse.GetAttrIn{}))-int(unsafe.Sizeof(fuse.InHeader{})))
	st, _ = sendFuseReq(t, kernelFD, buildFuseReq(testOpGetattr, nextUnique(), fileNodeID, 2001, getattrBody, nil))
	if st != 0 {
		t.Fatalf("GETATTR after rollback ResumeTakeover status = %d", st)
	}

	// 6. Real ExportTakeover -> MountFromTakeover (NO second FUSE_INIT!) -> Detach old mount.
	takeoverFD, stateBytes, err := mounted1.ExportTakeover()
	if err != nil {
		t.Fatalf("ExportTakeover: %v", err)
	}
	mounted2, err := mountFromTakeoverSession(dir, takeoverFD, stateBytes, layer, fetcher, opts, nil)
	if err != nil {
		_ = syscall.Close(takeoverFD)
		t.Fatalf("mountFromTakeoverSession: %v", err)
	}
	if err := mounted1.Detach(); err != nil {
		t.Fatalf("mounted1.Detach: %v", err)
	}
	// mounted1.Wait() must return immediately after Detach.
	waitDone := make(chan struct{})
	go func() {
		mounted1.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("mounted1.Wait() did not return after Detach")
	}

	// 7. Existing NodeID AND already-open fileFh must keep serving on mounted2!
	st, reply = sendFuseReq(t, kernelFD, buildFuseReq(testOpGetattr, nextUnique(), fileNodeID, 3001, getattrBody, nil))
	if st != 0 {
		t.Fatalf("GETATTR on mounted2 status = %d", st)
	}
	attrOut := (*fuse.AttrOut)(unsafe.Pointer(&reply[fuseOutHeaderSize]))
	if attrOut.Size != uint64(len(body)) {
		t.Fatalf("GETATTR on mounted2 size = %d, want %d", attrOut.Size, len(body))
	}

	st, reply = sendFuseReq(t, kernelFD, buildFuseReq(testOpRead, nextUnique(), fileNodeID, 3001, readBody, nil))
	if st != 0 || string(reply[fuseOutHeaderSize:]) != string(body) {
		t.Fatalf("READ existing fh on mounted2 = (%d, %q), want %q", st, string(reply[fuseOutHeaderSize:]), string(body))
	}

	// Release existing fh cleanly.
	relBody := make([]byte, int(unsafe.Sizeof(fuse.ReleaseIn{}))-int(unsafe.Sizeof(fuse.InHeader{})))
	binary.LittleEndian.PutUint64(relBody[0:8], fileFh)
	st, _ = sendFuseReq(t, kernelFD, buildFuseReq(testOpRelease, nextUnique(), fileNodeID, 3001, relBody, nil))
	if st != 0 {
		t.Fatalf("RELEASE on mounted2 status = %d", st)
	}

	// 8. Reverse invalidation on mounted2 must write wire notifications with external NodeIDs!
	mounted2.Invalidate("/dir/hello.txt")
	if err := mounted2.FlushInvalidations(context.Background()); err != nil {
		t.Fatalf("mounted2.FlushInvalidations: %v", err)
	}
	// Read the emitted notify packets (NotifyEntry(dir, "hello.txt"), NotifyContent(file), NotifyContent(dir)).
	sawEntryNotify := false
	sawInodeNotify := false
	for i := 0; i < 3; i++ {
		code, pkt := readFuseMsg(t, kernelFD, 2*time.Second)
		switch code {
		case fuseNotifyInvalEntry:
			parent := binary.LittleEndian.Uint64(pkt[16:24])
			nameLen := binary.LittleEndian.Uint32(pkt[24:28])
			name := string(pkt[32 : 32+nameLen])
			if parent == dirNodeID && name == "hello.txt" {
				sawEntryNotify = true
			}
		case fuseNotifyInvalInode:
			ino := binary.LittleEndian.Uint64(pkt[16:24])
			if ino == fileNodeID {
				sawInodeNotify = true
			}
		}
	}
	if !sawEntryNotify || !sawInodeNotify {
		t.Fatalf("notifications after takeover: sawEntryNotify=%v sawInodeNotify=%v", sawEntryNotify, sawInodeNotify)
	}

	// 9. FORGET on fileNodeID must decrement ActiveInodes cleanly without panic.
	beforeForget := mounted2.ActiveInodes()
	forgetBody := make([]byte, 8)
	binary.LittleEndian.PutUint64(forgetBody[0:8], 1)
	if _, err := syscall.Write(kernelFD, buildFuseReq(testOpForget, nextUnique(), fileNodeID, 0, forgetBody, nil)); err != nil {
		t.Fatalf("write FORGET: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && mounted2.ActiveInodes() >= beforeForget {
		time.Sleep(10 * time.Millisecond)
	}
	if got := mounted2.ActiveInodes(); got >= beforeForget {
		t.Fatalf("ActiveInodes after FORGET = %d, want < %d", got, beforeForget)
	}

	// 10. Chained second takeover (mounted2 -> mounted3) must keep serving dirNodeID!
	takeoverFD2, stateBytes2, err := mounted2.ExportTakeover()
	if err != nil {
		t.Fatalf("second ExportTakeover: %v", err)
	}
	mounted3, err := mountFromTakeoverSession(dir, takeoverFD2, stateBytes2, layer, fetcher, opts, nil)
	if err != nil {
		_ = syscall.Close(takeoverFD2)
		t.Fatalf("second mountFromTakeoverSession: %v", err)
	}
	if err := mounted2.Detach(); err != nil {
		t.Fatalf("mounted2.Detach: %v", err)
	}

	st, _ = sendFuseReq(t, kernelFD, buildFuseReq(testOpGetattr, nextUnique(), dirNodeID, 4001, getattrBody, nil))
	if st != 0 {
		t.Fatalf("GETATTR(dir) on mounted3 status = %d", st)
	}
	if err := mounted3.Detach(); err != nil {
		t.Fatalf("mounted3.Detach: %v", err)
	}
}

func TestTakeoverPlatformBehaviorAndValidation(t *testing.T) {
	// A Mounted without a takeover session must return ErrTakeoverUnsupported.
	bare := &Mounted{}
	if fd, st, err := bare.ExportTakeover(); !errors.Is(err, ErrTakeoverUnsupported) || fd != -1 || st != nil {
		t.Fatalf("bare.ExportTakeover() = (%d, %v, %v), want (-1, nil, ErrTakeoverUnsupported)", fd, st, err)
	}
	if err := bare.ResumeTakeover(); !errors.Is(err, ErrTakeoverUnsupported) {
		t.Fatalf("bare.ResumeTakeover() = %v, want ErrTakeoverUnsupported", err)
	}

	if runtime.GOOS == "darwin" {
		if _, err := MountFromTakeover(t.TempDir(), -1, nil, nil, nil, Options{}); !errors.Is(err, ErrTakeoverUnsupported) {
			t.Fatalf("darwin MountFromTakeover = %v, want ErrTakeoverUnsupported", err)
		}
	} else {
		if _, err := MountFromTakeover(t.TempDir(), -1, nil, nil, nil, Options{}); err == nil {
			t.Fatal("linux MountFromTakeover(fd=-1) succeeded, want error")
		}
		if _, err := mountFromTakeoverSession(t.TempDir(), 999999, []byte("{bad json"), nil, nil, Options{}, nil); err == nil {
			t.Fatal("mountFromTakeoverSession(bad json) succeeded, want error")
		}
	}
}

func TestTakeoverRawFSRenameAndReadDirPlusRemapping(t *testing.T) {
	_, _, inner1 := makeUnitMount(t, []lazyfs.BaseEntry{
		{Path: "/old/file.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 4, ContentHash: "sha256:" + sha256Hex([]byte("data"))},
	}, nil, Options{})
	raw1 := newTakeoverRawFS(inner1)

	var dirOut, fileOut fuse.EntryOut
	if st := raw1.Lookup(nil, &fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, "old", &dirOut); st != fuse.OK {
		t.Fatalf("Lookup(old) = %v", st)
	}
	if st := raw1.Lookup(nil, &fuse.InHeader{NodeId: dirOut.NodeId}, "file.txt", &fileOut); st != fuse.OK {
		t.Fatalf("Lookup(old/file.txt) = %v", st)
	}
	// Rename /old -> /moved before takeover; TakeoverState must carry /moved/file.txt.
	if st := raw1.Rename(nil, &fuse.RenameIn{InHeader: fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, Newdir: fuse.FUSE_ROOT_ID}, "old", "moved"); st != fuse.OK {
		t.Fatalf("Rename = %v", st)
	}
	inodes, files := raw1.snapshot()
	var sawMovedDir, sawMovedFile bool
	for _, rec := range inodes {
		if rec.NodeID == dirOut.NodeId && rec.Path == "/moved" {
			sawMovedDir = true
		}
		if rec.NodeID == fileOut.NodeId && rec.Path == "/moved/file.txt" {
			sawMovedFile = true
		}
	}
	if !sawMovedDir || !sawMovedFile {
		t.Fatalf("renamed paths missing from snapshot: %+v", inodes)
	}

	// Restore into a second rawFS where /moved/file.txt exists in the same layer,
	// and verify ReadDirPlus remaps the EntryOut.NodeId back to fileOut.NodeId.
	_, layer2, inner2 := makeUnitMount(t, []lazyfs.BaseEntry{
		{Path: "/moved/file.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 4, ContentHash: "sha256:" + sha256Hex([]byte("data"))},
		{Path: "/moved/extra.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 5, ContentHash: "sha256:" + sha256Hex([]byte("extra"))},
	}, nil, Options{})
	_ = layer2
	raw2 := newTakeoverRawFS(inner2)
	raw2.restore(inodes, files)

	var odOut fuse.OpenOut
	if st := raw2.OpenDir(nil, &fuse.OpenIn{InHeader: fuse.InHeader{NodeId: dirOut.NodeId}}, &odOut); st != fuse.OK {
		t.Fatalf("OpenDir(moved) = %v", st)
	}
	dirList := fuse.NewDirEntryList(make([]byte, 8192), 0)
	if st := raw2.ReadDirPlus(nil, &fuse.ReadIn{InHeader: fuse.InHeader{NodeId: dirOut.NodeId}, Fh: odOut.Fh, Size: 8192}, dirList); st != fuse.OK {
		t.Fatalf("ReadDirPlus(moved) = %v", st)
	}
	raw2.ReleaseDir(&fuse.ReleaseIn{InHeader: fuse.InHeader{NodeId: dirOut.NodeId}, Fh: odOut.Fh})

	entries, outs, err := fuse.ParseDirLookupEntries(dirList.Bytes())
	if err != nil {
		t.Fatalf("ParseDirLookupEntries: %v", err)
	}
	gotIDs := map[string]uint64{}
	for i, e := range entries {
		gotIDs[e.Name] = outs[i].NodeId
	}
	if gotIDs["file.txt"] != fileOut.NodeId {
		t.Fatalf("ReadDirPlus file.txt NodeId = %d, want preserved ext NodeId %d", gotIDs["file.txt"], fileOut.NodeId)
	}
	if gotIDs["extra.txt"] == 0 || gotIDs["extra.txt"] == fileOut.NodeId || gotIDs["extra.txt"] == dirOut.NodeId {
		t.Fatalf("ReadDirPlus extra.txt allocated colliding NodeId %d (dir=%d, file=%d)", gotIDs["extra.txt"], dirOut.NodeId, fileOut.NodeId)
	}

	// Verify GETATTR on the newly discovered extra.txt works via its remapped external NodeId.
	var extraAttr fuse.AttrOut
	if st := raw2.GetAttr(nil, &fuse.GetAttrIn{InHeader: fuse.InHeader{NodeId: gotIDs["extra.txt"]}}, &extraAttr); st != fuse.OK || extraAttr.Size != 5 {
		t.Fatalf("GetAttr(extra.txt) = (%v, size=%d), want (OK, 5)", st, extraAttr.Size)
	}

	// Verify Forget with lookupCount > localLookups (file.txt had 1 before takeover + 1 from ReadDirPlus = 2)
	// decrements cleanly and never panics.
	raw2.Forget(fileOut.NodeId, 2)
	raw2.Forget(gotIDs["extra.txt"], 1)
}

func TestUnmountFailureKeepsInvalidatorAndWatchdogAlive(t *testing.T) {
	base, err := lazyfs.NewManifest("c1", []lazyfs.BaseEntry{
		{Path: "/a.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 5, ContentHash: "sha256:" + sha256Hex([]byte("hello"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	layer, err := lazyfs.Open(t.TempDir(), base, unitMemContent{}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = layer.Close() })

	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	kernelFD, daemonFD := fds[0], fds[1]
	t.Cleanup(func() { _ = syscall.Close(kernelFD) })

	var allowUnmount bool
	slowCh := make(chan InFlightRequest, 4)
	mounted := startTestSessionWithUnmount(t, t.TempDir(), daemonFD, layer, nil, Options{
		SlowRequestThreshold: 20 * time.Millisecond,
		OnSlowRequest: func(req InFlightRequest) {
			slowCh <- req
		},
	}, func(dir string) error {
		if !allowUnmount {
			return syscall.EBUSY
		}
		return nil
	})
	t.Cleanup(func() {
		allowUnmount = true
		_ = mounted.Unmount()
	})

	var notified int
	mounted.onNotifyEntry = func(parent *gofs.Inode, name string) {
		if name == "a.txt" {
			notified++
		}
	}
	mounted.onNotifyContent = func(child *gofs.Inode) {}

	// Failing Unmount (EBUSY) must leave the invalidation worker and stall watchdog alive.
	if err := mounted.Unmount(); !errors.Is(err, syscall.EBUSY) {
		t.Fatalf("Unmount(busy) = %v, want EBUSY", err)
	}

	mounted.Invalidate("/a.txt")
	if err := mounted.FlushInvalidations(context.Background()); err != nil {
		t.Fatalf("FlushInvalidations after EBUSY Unmount: %v", err)
	}
	if notified != 1 {
		t.Fatalf("notified after EBUSY Unmount = %d, want 1", notified)
	}

	// Verify watchdog goroutine is still actively running.
	done := mounted.m.beginRequest(context.Background(), "open", "/a.txt")
	select {
	case req := <-slowCh:
		if req.Op != "open" || req.Path != "/a.txt" {
			t.Fatalf("OnSlowRequest = %+v", req)
		}
	case <-time.After(2 * time.Second):
		done()
		t.Fatal("stall watchdog died after failed EBUSY Unmount")
	}
	done()

	// Succeeding Unmount shuts everything down cleanly.
	allowUnmount = true
	if err := mounted.Unmount(); err != nil {
		t.Fatalf("Unmount(ok) = %v", err)
	}
	// Further invalidations must not revive a stopped invalidator.
	mounted.Invalidate("/a.txt")
	if err := mounted.FlushInvalidations(context.Background()); err != nil {
		t.Fatalf("FlushInvalidations after final Unmount: %v", err)
	}
}

func TestTakeoverOverwriteRenameAndEnsureDirCleanup(t *testing.T) {
	_, _, inner1 := makeUnitMount(t, []lazyfs.BaseEntry{
		{Path: "/src.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 3, ContentHash: "sha256:" + sha256Hex([]byte("src"))},
		{Path: "/dst.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 3, ContentHash: "sha256:" + sha256Hex([]byte("dst"))},
		{Path: "/deep/sub/leaf.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 4, ContentHash: "sha256:" + sha256Hex([]byte("leaf"))},
	}, nil, Options{})
	raw1 := newTakeoverRawFS(inner1)

	var srcOut, dstOut fuse.EntryOut
	if st := raw1.Lookup(nil, &fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, "src.txt", &srcOut); st != fuse.OK {
		t.Fatalf("Lookup(src.txt) = %v", st)
	}
	if st := raw1.Lookup(nil, &fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, "dst.txt", &dstOut); st != fuse.OK {
		t.Fatalf("Lookup(dst.txt) = %v", st)
	}

	// Overwrite /dst.txt via Rename("/src.txt" -> "/dst.txt").
	if st := raw1.Rename(nil, &fuse.RenameIn{InHeader: fuse.InHeader{NodeId: fuse.FUSE_ROOT_ID}, Newdir: fuse.FUSE_ROOT_ID}, "src.txt", "dst.txt"); st != fuse.OK {
		t.Fatalf("Rename(src->dst) = %v", st)
	}

	inodes, files := raw1.snapshot()
	dstCount := 0
	var dstOwner uint64
	for _, rec := range inodes {
		if rec.Path == "/dst.txt" {
			dstCount++
			dstOwner = rec.NodeID
		}
	}
	if dstCount != 1 || dstOwner != srcOut.NodeId {
		t.Fatalf("snapshot after overwrite rename: dstCount=%d owner=%d (want 1, srcID=%d; dstID=%d); inodes=%+v",
			dstCount, dstOwner, srcOut.NodeId, dstOut.NodeId, inodes)
	}

	// Also inject a duplicate path entry AND a deep leaf whose intermediate
	// directories (/deep, /deep/sub) are NOT in TakeoverState.Inodes to verify
	// both duplicate-path protection and ensureDir temp lookup cleanup.
	inodesWithExtras := append(append([]TakeoverInodeRecord(nil), inodes...),
		TakeoverInodeRecord{NodeID: dstOut.NodeId, Path: "/dst.txt", LookupCount: 1},
		TakeoverInodeRecord{NodeID: 500, Path: "/deep/sub/leaf.txt", LookupCount: 1},
	)

	mounted2, _, inner2 := makeUnitMount(t, []lazyfs.BaseEntry{
		{Path: "/dst.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 3, ContentHash: "sha256:" + sha256Hex([]byte("src"))},
		{Path: "/deep/sub/leaf.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 4, ContentHash: "sha256:" + sha256Hex([]byte("leaf"))},
	}, nil, Options{})
	raw2 := newTakeoverRawFS(inner2)
	raw2.restore(inodesWithExtras, files)

	// srcOut.NodeId (sorted first or live owner) must serve /dst.txt; the
	// duplicate entry must NOT alias it.
	if _, _, ok := raw2.toLocalNode(srcOut.NodeId); !ok {
		t.Fatalf("expected live srcOut.NodeId %d mapped after restore", srcOut.NodeId)
	}
	if _, _, ok := raw2.toLocalNode(dstOut.NodeId); ok {
		t.Fatalf("duplicate path entry dstOut.NodeId %d must not overwrite live mapping", dstOut.NodeId)
	}

	// Verify /deep/sub/leaf.txt (NodeID 500) works and that forgetting it
	// cascades cleanup through temporary ensureDir parents (/deep/sub, /deep)
	// with zero leaked lookup refs!
	var leafAttr fuse.AttrOut
	if st := raw2.GetAttr(nil, &fuse.GetAttrIn{InHeader: fuse.InHeader{NodeId: 500}}, &leafAttr); st != fuse.OK || leafAttr.Size != 4 {
		t.Fatalf("GetAttr(500) = (%v, size=%d), want (OK, 4)", st, leafAttr.Size)
	}
	raw2.Forget(500, 1)
	raw2.Forget(srcOut.NodeId, 1)
	if got := mounted2.ActiveInodes(); got != 1 {
		t.Fatalf("ActiveInodes after forgetting restored leaf & file = %d, want 1 (root only; leaked ensureDir refs!)", got)
	}
}

func TestTakeoverSmallMaxWriteHandlesLargeReadAndGetxattr(t *testing.T) {
	body := []byte("small-maxwrite-test-body")
	hash := "sha256:" + sha256Hex(body)
	fetcher := &spyFetcher{
		dir:     t.TempDir(),
		content: map[string][]byte{hash: body},
	}
	base, err := lazyfs.NewManifest("c1", []lazyfs.BaseEntry{
		{Path: "/file.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(body)), ContentHash: hash},
	})
	if err != nil {
		t.Fatal(err)
	}
	layer, err := lazyfs.Open(t.TempDir(), base, unitMemContent{}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = layer.Close() })

	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	kernelFD, daemonFD := fds[0], fds[1]
	t.Cleanup(func() { _ = syscall.Close(kernelFD) })

	// Configure a very small MaxWrite (4 KiB); replies for requests advertising
	// 64 KiB and 200 KiB output sizes must NOT fail with EIO.
	mounted := startTestSession(t, t.TempDir(), daemonFD, layer, fetcher, Options{
		FsName:   "gitslice:test/small-maxwrite",
		MaxWrite: 4096,
	})
	t.Cleanup(func() { _ = mounted.Detach() })

	var unique uint64 = 1
	nextUnique := func() uint64 { u := unique; unique++; return u }

	initBody := make([]byte, int(unsafe.Sizeof(fuse.InitIn{}))-int(unsafe.Sizeof(fuse.InHeader{})))
	binary.LittleEndian.PutUint32(initBody[0:4], 7)
	binary.LittleEndian.PutUint32(initBody[4:8], 38)
	binary.LittleEndian.PutUint32(initBody[8:12], 128*1024)
	if st, _ := sendFuseReq(t, kernelFD, buildFuseReq(testOpInit, nextUnique(), 0, 100, initBody, nil)); st != 0 {
		t.Fatalf("INIT = %d", st)
	}

	st, reply := sendFuseReq(t, kernelFD, buildFuseReq(testOpLookup, nextUnique(), fuse.FUSE_ROOT_ID, 100, nil, []byte("file.txt\x00")))
	if st != 0 {
		t.Fatalf("LOOKUP = %d", st)
	}
	fileNodeID := (*fuse.EntryOut)(unsafe.Pointer(&reply[fuseOutHeaderSize])).NodeId

	// GETXATTR with 64 KiB buffer (larger than 4 KiB MaxWrite) AND 200 KiB buffer
	// (larger than minOutBufSize, exercising dynamic on-demand allocation).
	for _, reqSize := range []uint32{65536, 200 * 1024} {
		gxBody := make([]byte, int(unsafe.Sizeof(fuse.GetXAttrIn{}))-int(unsafe.Sizeof(fuse.InHeader{})))
		binary.LittleEndian.PutUint32(gxBody[0:4], reqSize)
		st, reply = sendFuseReq(t, kernelFD, buildFuseReq(testOpGetxattr, nextUnique(), fileNodeID, 100, gxBody, []byte(XAttrContentHash+"\x00")))
		if st != 0 || string(reply[fuseOutHeaderSize:]) != hash {
			t.Fatalf("GETXATTR(size=%d) = (%d, %q), want (0, %q)", reqSize, st, string(reply[fuseOutHeaderSize:]), hash)
		}
	}

	// OPEN + READ requesting 200 KiB (larger than both MaxWrite and minOutBufSize).
	openBody := make([]byte, 8)
	binary.LittleEndian.PutUint32(openBody[0:4], syscall.O_RDONLY)
	st, reply = sendFuseReq(t, kernelFD, buildFuseReq(testOpOpen, nextUnique(), fileNodeID, 100, openBody, nil))
	if st != 0 {
		t.Fatalf("OPEN = %d", st)
	}
	fh := (*fuse.OpenOut)(unsafe.Pointer(&reply[fuseOutHeaderSize])).Fh

	readBody := make([]byte, int(unsafe.Sizeof(fuse.ReadIn{}))-int(unsafe.Sizeof(fuse.InHeader{})))
	binary.LittleEndian.PutUint64(readBody[0:8], fh)
	binary.LittleEndian.PutUint64(readBody[8:16], 0)
	binary.LittleEndian.PutUint32(readBody[16:20], 200*1024)
	st, reply = sendFuseReq(t, kernelFD, buildFuseReq(testOpRead, nextUnique(), fileNodeID, 100, readBody, nil))
	if st != 0 || string(reply[fuseOutHeaderSize:]) != string(body) {
		t.Fatalf("READ(size=200KiB) = (%d, %q), want (0, %q)", st, string(reply[fuseOutHeaderSize:]), string(body))
	}
}

func TestTakeoverNotificationsSkippedWhilePausedAndErrorCleanup(t *testing.T) {
	body := []byte("paused-notify-test")
	hash := "sha256:" + sha256Hex(body)
	fetcher := &spyFetcher{
		dir:     t.TempDir(),
		content: map[string][]byte{hash: body},
	}
	base, err := lazyfs.NewManifest("c1", []lazyfs.BaseEntry{
		{Path: "/dir/a.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(body)), ContentHash: hash},
	})
	if err != nil {
		t.Fatal(err)
	}
	layer, err := lazyfs.Open(t.TempDir(), base, unitMemContent{}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = layer.Close() })

	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	kernelFD, daemonFD := fds[0], fds[1]
	t.Cleanup(func() { _ = syscall.Close(kernelFD) })

	mounted := startTestSession(t, t.TempDir(), daemonFD, layer, fetcher, Options{FsName: "gitslice:test/paused"})

	var unique uint64 = 1
	nextUnique := func() uint64 { u := unique; unique++; return u }

	initBody := make([]byte, int(unsafe.Sizeof(fuse.InitIn{}))-int(unsafe.Sizeof(fuse.InHeader{})))
	binary.LittleEndian.PutUint32(initBody[0:4], 7)
	binary.LittleEndian.PutUint32(initBody[4:8], 38)
	binary.LittleEndian.PutUint32(initBody[8:12], 128*1024)
	if st, _ := sendFuseReq(t, kernelFD, buildFuseReq(testOpInit, nextUnique(), 0, 100, initBody, nil)); st != 0 {
		t.Fatalf("INIT = %d", st)
	}

	st, reply := sendFuseReq(t, kernelFD, buildFuseReq(testOpLookup, nextUnique(), fuse.FUSE_ROOT_ID, 100, nil, []byte("dir\x00")))
	if st != 0 {
		t.Fatalf("LOOKUP(dir) = %d", st)
	}
	dirID := (*fuse.EntryOut)(unsafe.Pointer(&reply[fuseOutHeaderSize])).NodeId
	st, reply = sendFuseReq(t, kernelFD, buildFuseReq(testOpLookup, nextUnique(), dirID, 100, nil, []byte("a.txt\x00")))
	if st != 0 {
		t.Fatalf("LOOKUP(a.txt) = %d", st)
	}
	fileID := (*fuse.EntryOut)(unsafe.Pointer(&reply[fuseOutHeaderSize])).NodeId
	openBody := make([]byte, 8)
	binary.LittleEndian.PutUint32(openBody[0:4], syscall.O_RDONLY)
	if st, _ := sendFuseReq(t, kernelFD, buildFuseReq(testOpOpen, nextUnique(), fileID, 100, openBody, nil)); st != 0 {
		t.Fatalf("OPEN = %d", st)
	}

	dupFD, stateBytes, err := mounted.ExportTakeover()
	if err != nil {
		t.Fatalf("ExportTakeover: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Close(dupFD) })

	// Direct notifications while paused must return ENODEV without writing to fuseFD.
	if st := mounted.session.EntryNotify(fuse.FUSE_ROOT_ID, "dir"); st != fuse.ENODEV {
		t.Fatalf("EntryNotify while paused = %v, want ENODEV", st)
	}
	if st := mounted.session.InodeNotify(fuse.FUSE_ROOT_ID, 0, 0); st != fuse.ENODEV {
		t.Fatalf("InodeNotify while paused = %v, want ENODEV", st)
	}
	if st := mounted.session.DeleteNotify(fuse.FUSE_ROOT_ID, dirID, "dir"); st != fuse.ENODEV {
		t.Fatalf("DeleteNotify while paused = %v, want ENODEV", st)
	}

	// Async invalidation arriving between ExportTakeover and Detach must not write
	// to fuseFD and must not hang FlushInvalidations or Detach.
	mounted.Invalidate("/dir/a.txt")
	if err := mounted.FlushInvalidations(context.Background()); err != nil {
		t.Fatalf("FlushInvalidations while paused: %v", err)
	}
	pollFds := []unix.PollFd{{Fd: int32(kernelFD), Events: unix.POLLIN}}
	n, err := unix.Poll(pollFds, 50)
	if err != nil {
		t.Fatalf("poll kernelFD: %v", err)
	}
	if n != 0 {
		t.Fatalf("expected 0 notifications written to fuseFD while paused, poll returned %d", n)
	}

	detachDone := make(chan error, 1)
	go func() { detachDone <- mounted.Detach() }()
	select {
	case err := <-detachDone:
		if err != nil {
			t.Fatalf("Detach: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Detach hung after paused invalidation")
	}

	// Verify failed mountFromTakeoverSession (bad FUSE_INIT major version after
	// restoring open file handles) releases restored handles and keeps caller's
	// dupFD open.
	var badState TakeoverState
	if err := json.Unmarshal(stateBytes, &badState); err != nil {
		t.Fatal(err)
	}
	badInit := append([]byte(nil), badState.InitInRaw...)
	hdrSize := int(unsafe.Sizeof(fuse.InHeader{}))
	binary.LittleEndian.PutUint32(badInit[hdrSize:hdrSize+4], 99) // invalid FUSE major version
	badState.InitInRaw = badInit
	badJSON, err := json.Marshal(badState)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mountFromTakeoverSession(t.TempDir(), dupFD, badJSON, layer, fetcher, Options{}, nil); err == nil {
		t.Fatal("mountFromTakeoverSession with invalid FUSE_INIT version succeeded, want error")
	}
	// Caller's dupFD must still be open (valid fcntl) after error!
	if _, err := unix.FcntlInt(uintptr(dupFD), unix.F_GETFD, 0); err != nil {
		t.Fatalf("caller dupFD was closed on mountFromTakeoverSession error: %v", err)
	}
}

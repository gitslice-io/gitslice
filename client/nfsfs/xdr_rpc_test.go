package nfsfs

import (
	"bytes"
	"net"
	"testing"
	"time"

	"gitslice.io/gitslice/client/lazyfs"
)

func TestXDRRoundTripAndBounds(t *testing.T) {
	enc := newXDREncoder(64)
	enc.putUint32(0x12345678)
	enc.putInt32(-42)
	enc.putUint64(0x0102030405060708)
	enc.putInt64(-9999999999)
	enc.putBool(true)
	enc.putBool(false)
	enc.putFixedOpaque([]byte("a"))
	enc.putFixedOpaque([]byte("ab"))
	enc.putFixedOpaque([]byte("abc"))
	enc.putFixedOpaque([]byte("abcd"))
	enc.putOpaque([]byte("hello"))
	enc.putString("gitslice-nfs")

	if len(enc.bytes())%4 != 0 {
		t.Fatalf("encoded length %d is not 4-byte aligned", len(enc.bytes()))
	}

	dec := newXDRDecoder(enc.bytes())
	if v, err := dec.getUint32(); err != nil || v != 0x12345678 {
		t.Fatalf("uint32: got %x, %v", v, err)
	}
	if v, err := dec.getInt32(); err != nil || v != -42 {
		t.Fatalf("int32: got %d, %v", v, err)
	}
	if v, err := dec.getUint64(); err != nil || v != 0x0102030405060708 {
		t.Fatalf("uint64: got %x, %v", v, err)
	}
	if v, err := dec.getInt64(); err != nil || v != -9999999999 {
		t.Fatalf("int64: got %d, %v", v, err)
	}
	if v, err := dec.getBool(); err != nil || !v {
		t.Fatalf("bool true: got %v, %v", v, err)
	}
	if v, err := dec.getBool(); err != nil || v {
		t.Fatalf("bool false: got %v, %v", v, err)
	}
	for _, want := range []string{"a", "ab", "abc", "abcd"} {
		b, err := dec.getFixedOpaque(len(want))
		if err != nil || string(b) != want {
			t.Fatalf("fixed opaque %q: got %q, %v", want, string(b), err)
		}
	}
	if b, err := dec.getOpaque(16); err != nil || string(b) != "hello" {
		t.Fatalf("opaque: got %q, %v", string(b), err)
	}
	if s, err := dec.getString(32); err != nil || s != "gitslice-nfs" {
		t.Fatalf("string: got %q, %v", s, err)
	}
	if dec.remaining() != 0 {
		t.Fatalf("trailing bytes: %d", dec.remaining())
	}

	// Reject malformed / oversized opaque length without panic or OOM.
	bad := newXDREncoder(8)
	bad.putUint32(0xffffffff)
	badDec := newXDRDecoder(bad.bytes())
	if _, err := badDec.getOpaque(1024); err == nil {
		t.Fatal("expected error for oversized opaque")
	}

	// Reject invalid boolean value (2).
	badBool := newXDREncoder(4)
	badBool.putUint32(2)
	if _, err := newXDRDecoder(badBool.bytes()).getBool(); err == nil {
		t.Fatal("expected error for invalid bool")
	}
}

func TestONCRPCFramingAndErrors(t *testing.T) {
	manifest, err := lazyfs.NewManifest("c1", nil)
	if err != nil {
		t.Fatal(err)
	}
	layer, err := lazyfs.Open(t.TempDir(), manifest, newTestContent(t), lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer layer.Close()

	srv, err := Serve(layer, nil, Options{FsName: "gitslice:acme/app"})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// Verify strict 127.0.0.1 loopback binding.
	host, _, err := net.SplitHostPort(srv.Addr())
	if err != nil || host != "127.0.0.1" {
		t.Fatalf("expected 127.0.0.1 listener, got %q (%v)", srv.Addr(), err)
	}
	if srv.ExportPath() != "/gitslice/acme/app" {
		t.Fatalf("unexpected export path: %q", srv.ExportPath())
	}

	client := dialTestRPC(t, srv.Addr())

	// Multi-fragment RFC 5531 record marking test (fragment size = 7 bytes!).
	enc := newXDREncoder(32)
	enc.putString(srv.ExportPath())
	dec, rstat, astat, err := client.callCustom(rpcVersion, mountProgram, mountVersion, mountProcMnt, authNone, enc.bytes(), 7)
	if err != nil || rstat != rpcReplyAccepted || astat != rpcAcceptSuccess {
		t.Fatalf("multi-fragment MNT failed: rstat=%d astat=%d err=%v", rstat, astat, err)
	}
	st, _ := dec.getUint32()
	if st != mnt3OK {
		t.Fatalf("multi-fragment MNT status=%d", st)
	}

	// Wrong RPC version -> MSG_DENIED / RPC_MISMATCH (2, 2).
	dec, rstat, rejectStat, err := client.callCustom(1, nfsProgram, nfsVersion, nfsProcNull, authNone, nil, 0)
	if err != nil || rstat != rpcReplyDenied || rejectStat != rpcRejectMismatch {
		t.Fatalf("expected RPC_MISMATCH, got rstat=%d reject=%d err=%v", rstat, rejectStat, err)
	}
	lo, _ := dec.getUint32()
	hi, _ := dec.getUint32()
	if lo != 2 || hi != 2 {
		t.Fatalf("expected mismatch bounds (2,2), got (%d,%d)", lo, hi)
	}

	// Unknown program -> PROG_UNAVAIL.
	_, rstat, astat, err = client.callRaw(999999, 1, 0, nil)
	if err != nil || rstat != rpcReplyAccepted || astat != rpcAcceptProgUnavail {
		t.Fatalf("expected PROG_UNAVAIL, got rstat=%d astat=%d err=%v", rstat, astat, err)
	}

	// Wrong NFS version -> PROG_MISMATCH (3, 3).
	dec, rstat, astat, err = client.callRaw(nfsProgram, 2, nfsProcNull, nil)
	if err != nil || rstat != rpcReplyAccepted || astat != rpcAcceptProgMismatch {
		t.Fatalf("expected PROG_MISMATCH for NFSv2, got rstat=%d astat=%d err=%v", rstat, astat, err)
	}
	lo, _ = dec.getUint32()
	hi, _ = dec.getUint32()
	if lo != 3 || hi != 3 {
		t.Fatalf("expected NFS mismatch (3,3), got (%d,%d)", lo, hi)
	}

	// Wrong MOUNT version -> PROG_MISMATCH (3, 3).
	dec, rstat, astat, err = client.callRaw(mountProgram, 1, mountProcNull, nil)
	if err != nil || rstat != rpcReplyAccepted || astat != rpcAcceptProgMismatch {
		t.Fatalf("expected PROG_MISMATCH for MOUNTv1, got rstat=%d astat=%d err=%v", rstat, astat, err)
	}
	lo, _ = dec.getUint32()
	hi, _ = dec.getUint32()
	if lo != 3 || hi != 3 {
		t.Fatalf("expected MOUNT mismatch (3,3), got (%d,%d)", lo, hi)
	}

	// Unknown procedure -> PROC_UNAVAIL.
	_, rstat, astat, err = client.callRaw(nfsProgram, nfsVersion, 99, nil)
	if err != nil || rstat != rpcReplyAccepted || astat != rpcAcceptProcUnavail {
		t.Fatalf("expected PROC_UNAVAIL, got rstat=%d astat=%d err=%v", rstat, astat, err)
	}

	// Truncated args -> GARBAGE_ARGS.
	_, rstat, astat, err = client.callRaw(nfsProgram, nfsVersion, nfsProcLookup, []byte{0, 0})
	if err != nil || rstat != rpcReplyAccepted || astat != rpcAcceptGarbageArgs {
		t.Fatalf("expected GARBAGE_ARGS, got rstat=%d astat=%d err=%v", rstat, astat, err)
	}

	// Close & Wait complete promptly.
	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	done := make(chan struct{})
	go func() {
		srv.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Wait did not return after Close")
	}
}

func TestExportPathSanitization(t *testing.T) {
	cases := map[string]string{
		"":                  "/",
		"gitslice:acme/app": "/gitslice/acme/app",
		"gitslice-probe":    "/gitslice-probe",
		"acme:my repo/v1":   "/acme/my_repo/v1",
		"..":                "/",
		"../secret":         "/secret",
	}
	for in, want := range cases {
		if got := exportPathFor(in); got != want {
			t.Errorf("exportPathFor(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestReadRPCMessageOversizedRejected(t *testing.T) {
	var buf bytes.Buffer
	// Single fragment claiming 16 MiB > maxRPCMessageSize (8 MiB).
	var hdr [4]byte
	hdr[0] = 0x81 // last=1, len=0x01000000 (16 MiB)
	buf.Write(hdr[:])
	if _, err := readRPCMessage(&buf); err == nil {
		t.Fatal("expected oversized RPC message to fail")
	}
}

func TestReadRPCMessageEmptyAndExcessiveFragmentsRejected(t *testing.T) {
	// Empty non-last fragment (0x00000000) must be rejected immediately.
	var emptyBuf bytes.Buffer
	emptyBuf.Write([]byte{0, 0, 0, 0, 0x80, 0, 0, 0})
	if _, err := readRPCMessage(&emptyBuf); err == nil {
		t.Fatal("expected empty non-last fragment to fail")
	}

	// More than maxRPCFragments 1-byte fragments must fail cleanly.
	var floodBuf bytes.Buffer
	for i := 0; i < maxRPCFragments+5; i++ {
		floodBuf.Write([]byte{0, 0, 0, 1, 'x'})
	}
	floodBuf.Write([]byte{0x80, 0, 0, 1, 'y'})
	if _, err := readRPCMessage(&floodBuf); err == nil {
		t.Fatal("expected excessive fragment count to fail")
	}
}

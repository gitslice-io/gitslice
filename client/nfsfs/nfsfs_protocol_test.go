package nfsfs

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"gitslice.io/gitslice/client/lazyfs"
)

func setupTestServer(t *testing.T, opts Options) (*Server, *lazyfs.FS, *testContent) {
	t.Helper()
	content := newTestContent(t)
	helloBytes := []byte("hello from base layer\n")
	scriptBytes := []byte("#!/bin/sh\necho hi\n")
	nestedBytes := []byte("nested file content 0123456789abcdef")

	manifest, err := lazyfs.NewManifest("commit-1", []lazyfs.BaseEntry{
		{Path: "/hello.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(helloBytes)), ContentHash: content.put(helloBytes)},
		{Path: "/run.sh", Kind: lazyfs.KindFile, Mode: lazyfs.ModeExecutable, Size: int64(len(scriptBytes)), ContentHash: content.put(scriptBytes)},
		{Path: "/dir/nested.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(nestedBytes)), ContentHash: content.put(nestedBytes)},
		{Path: "/link.txt", Kind: lazyfs.KindSymlink, Mode: lazyfs.ModeSymlink, Size: int64(len("hello.txt")), Target: "hello.txt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	layer, err := lazyfs.Open(t.TempDir(), manifest, content, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = layer.Close() })

	if opts.UID == 0 {
		opts.UID = 501
	}
	if opts.GID == 0 {
		opts.GID = 20
	}
	srv, err := Serve(layer, content, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv, layer, content
}

func TestMountV3Procedures(t *testing.T) {
	srv, _, _ := setupTestServer(t, Options{FsName: "gitslice:demo/repo"})
	c := dialTestRPC(t, srv.Addr())

	// NULL
	c.mustCall(t, mountProgram, mountVersion, mountProcNull, nil)

	// EXPORT
	dec := c.mustCall(t, mountProgram, mountVersion, mountProcExport, nil)
	follows, _ := dec.getBool()
	if !follows {
		t.Fatal("expected export entry")
	}
	expDir, _ := dec.getString(mntPathMaxLen)
	if expDir != "/gitslice/demo/repo" {
		t.Fatalf("export dir=%q", expDir)
	}
	gFollows, _ := dec.getBool()
	if !gFollows {
		t.Fatal("expected export group")
	}
	grp, _ := dec.getString(255)
	if grp != "127.0.0.1" {
		t.Fatalf("export group=%q, want 127.0.0.1", grp)
	}

	// MNT rejected for wrong path and traversal attempts.
	for _, bad := range []string{"/", "/other", "/gitslice/demo/repo/../secret", "relative"} {
		st, _, _ := c.mountMnt(t, bad)
		if st != mnt3ErrAcces {
			t.Fatalf("MNT(%q): got %d, want MNT3ERR_ACCES(%d)", bad, st, mnt3ErrAcces)
		}
	}

	// MNT succeeds for exact export path.
	st, rootFH, flavors := c.mountMnt(t, srv.ExportPath())
	if st != mnt3OK || len(rootFH) != fhWireLen {
		t.Fatalf("MNT failed: st=%d fhLen=%d", st, len(rootFH))
	}
	if len(flavors) < 2 || flavors[0] != authSys || flavors[1] != authNone {
		t.Fatalf("unexpected auth flavors: %v", flavors)
	}

	// DUMP lists the active mount.
	dec = c.mustCall(t, mountProgram, mountVersion, mountProcDump, nil)
	f, _ := dec.getBool()
	if !f {
		t.Fatal("expected active mount in DUMP")
	}
	host, _ := dec.getString(255)
	dir, _ := dec.getString(mntPathMaxLen)
	if host == "" || dir != srv.ExportPath() {
		t.Fatalf("DUMP entry host=%q dir=%q", host, dir)
	}
	f2, _ := dec.getBool()
	if f2 {
		t.Fatal("expected single DUMP entry")
	}

	// UMNT removes it.
	enc := newXDREncoder(32)
	enc.putString(srv.ExportPath())
	c.mustCall(t, mountProgram, mountVersion, mountProcUmnt, enc.bytes())

	dec = c.mustCall(t, mountProgram, mountVersion, mountProcDump, nil)
	if f, _ := dec.getBool(); f {
		t.Fatal("expected empty DUMP after UMNT")
	}

	// MNT again then UMNTALL clears it.
	st, _, _ = c.mountMnt(t, srv.ExportPath())
	if st != mnt3OK {
		t.Fatalf("second MNT failed: %d", st)
	}
	c.mustCall(t, mountProgram, mountVersion, mountProcUmntAll, nil)
	dec = c.mustCall(t, mountProgram, mountVersion, mountProcDump, nil)
	if f, _ := dec.getBool(); f {
		t.Fatal("expected empty DUMP after UMNTALL")
	}
}

func TestNFSv3ReadLookupAccessFSInfoAndLazyFetch(t *testing.T) {
	srv, _, content := setupTestServer(t, Options{})
	c := dialTestRPC(t, srv.Addr())

	// NFS NULL
	c.mustCall(t, nfsProgram, nfsVersion, nfsProcNull, nil)

	st, rootFH, _ := c.mountMnt(t, "/")
	if st != mnt3OK {
		t.Fatalf("MNT failed: %d", st)
	}

	// GETATTR root
	st, rootAttr := c.nfsGetAttr(t, rootFH)
	if st != nfs3OK || rootAttr.Type != nf3Dir || rootAttr.FileID != rootHandleID || rootAttr.UID != 501 || rootAttr.GID != 20 {
		t.Fatalf("root getattr: st=%d attr=%+v", st, rootAttr)
	}

	// LOOKUP "." and ".." at root stay at root.
	st, dotFH, _, _ := c.nfsLookup(t, rootFH, ".")
	if st != nfs3OK || !bytes.Equal(dotFH, rootFH) {
		t.Fatalf("lookup . at root failed: st=%d", st)
	}
	st, dotdotFH, _, _ := c.nfsLookup(t, rootFH, "..")
	if st != nfs3OK || !bytes.Equal(dotdotFH, rootFH) {
		t.Fatalf("lookup .. at root failed: st=%d", st)
	}

	// LOOKUP missing / invalid names.
	st, _, _, _ = c.nfsLookup(t, rootFH, "missing.txt")
	if st != nfs3ErrNoent {
		t.Fatalf("expected NOENT, got %d", st)
	}
	st, _, _, _ = c.nfsLookup(t, rootFH, strings.Repeat("a", 256))
	if st != nfs3ErrNameTooLong {
		t.Fatalf("expected NAMETOOLONG, got %d", st)
	}
	st, _, _, _ = c.nfsLookup(t, rootFH, "bad/name")
	if st != nfs3ErrAcces {
		t.Fatalf("expected ACCES for slash in name, got %d", st)
	}

	// LOOKUP hello.txt & run.sh -> check mode bits (0644 vs 0755) without fetching!
	st, helloFH, helloAttr, _ := c.nfsLookup(t, rootFH, "hello.txt")
	if st != nfs3OK || helloAttr.Type != nf3Reg || helloAttr.Mode != 0o644 {
		t.Fatalf("lookup hello.txt: st=%d attr=%+v", st, helloAttr)
	}
	st, runFH, runAttr, _ := c.nfsLookup(t, rootFH, "run.sh")
	if st != nfs3OK || runAttr.Mode != 0o755 {
		t.Fatalf("lookup run.sh: st=%d attr=%+v", st, runAttr)
	}
	if srv.Stats().Fetches != 0 {
		t.Fatalf("LOOKUP must not fetch content, got fetches=%d", srv.Stats().Fetches)
	}

	// ACCESS checks.
	allBits := access3Read | access3Lookup | access3Modify | access3Extend | access3Delete | access3Execute
	st, granted, _ := c.nfsAccess(t, rootFH, allBits)
	if st != nfs3OK || granted != (access3Read|access3Lookup|access3Modify|access3Extend|access3Delete) {
		t.Fatalf("root access: st=%d granted=0x%x", st, granted)
	}
	st, granted, _ = c.nfsAccess(t, helloFH, allBits)
	if st != nfs3OK || granted != (access3Read|access3Modify|access3Extend) {
		t.Fatalf("hello.txt access: st=%d granted=0x%x", st, granted)
	}
	st, granted, _ = c.nfsAccess(t, runFH, allBits)
	if st != nfs3OK || granted != (access3Read|access3Modify|access3Extend|access3Execute) {
		t.Fatalf("run.sh access: st=%d granted=0x%x", st, granted)
	}

	// READ base file triggers lazy fetch once, then serves from cache.
	st, part1, eof1, _ := c.nfsRead(t, helloFH, 0, 5)
	if st != nfs3OK || string(part1) != "hello" || eof1 {
		t.Fatalf("read part1: st=%d data=%q eof=%v", st, string(part1), eof1)
	}
	st, part2, eof2, _ := c.nfsRead(t, helloFH, 5, 100)
	if st != nfs3OK || string(part2) != " from base layer\n" || !eof2 {
		t.Fatalf("read part2: st=%d data=%q eof=%v", st, string(part2), eof2)
	}
	// Read past EOF returns 0 bytes + eof=true + NFS3_OK.
	st, part3, eof3, _ := c.nfsRead(t, helloFH, 999, 10)
	if st != nfs3OK || len(part3) != 0 || !eof3 {
		t.Fatalf("read past EOF: st=%d len=%d eof=%v", st, len(part3), eof3)
	}
	stats := srv.Stats()
	if stats.Fetches != 1 || stats.Opens != 3 {
		t.Fatalf("unexpected stats after reads: %+v", stats)
	}

	// Fetch error increments Stats.Errors and sets LastError.
	st, dirFH, _, _ := c.nfsLookup(t, rootFH, "dir")
	if st != nfs3OK {
		t.Fatalf("lookup dir: %d", st)
	}
	st, nestedFH, _, _ := c.nfsLookup(t, dirFH, "nested.txt")
	if st != nfs3OK {
		t.Fatalf("lookup nested.txt: %d", st)
	}
	content.mu.Lock()
	content.failFor["/dir/nested.txt"] = errors.New("boom fetch")
	content.mu.Unlock()
	st, _, _, _ = c.nfsRead(t, nestedFH, 0, 10)
	if st != nfs3ErrIO {
		t.Fatalf("expected IO error on fetch failure, got %d", st)
	}
	stats = srv.Stats()
	if stats.Errors != 1 || !strings.Contains(stats.LastError, "boom fetch") {
		t.Fatalf("expected error recorded in stats: %+v", stats)
	}

	// READLINK on base symlink, and error on regular file.
	st, linkFH, linkAttr, _ := c.nfsLookup(t, rootFH, "link.txt")
	if st != nfs3OK || linkAttr.Type != nf3Lnk {
		t.Fatalf("lookup symlink: st=%d attr=%+v", st, linkAttr)
	}
	st, target, _ := c.nfsReadlink(t, linkFH)
	if st != nfs3OK || target != "hello.txt" {
		t.Fatalf("readlink: st=%d target=%q", st, target)
	}
	st, _, _ = c.nfsReadlink(t, helloFH)
	if st != nfs3ErrInval {
		t.Fatalf("readlink on regular file: got %d, want INVAL", st)
	}

	// LOOKUP ".." from /dir returns root.
	st, parentFH, _, _ := c.nfsLookup(t, dirFH, "..")
	if st != nfs3OK || !bytes.Equal(parentFH, rootFH) {
		t.Fatalf("lookup .. from /dir did not return root")
	}

	// FSSTAT
	enc := newXDREncoder(32)
	enc.putOpaque(rootFH)
	dec := c.mustCall(t, nfsProgram, nfsVersion, nfsProcFSStat, enc.bytes())
	st, _ = dec.getUint32()
	if st != nfs3OK {
		t.Fatalf("fsstat status=%d", st)
	}
	if decodePostOpAttr(t, dec) == nil {
		t.Fatal("fsstat missing post_op_attr")
	}
	tbytes, _ := dec.getUint64()
	if tbytes == 0 {
		t.Fatal("fsstat tbytes == 0")
	}

	// FSINFO
	enc = newXDREncoder(32)
	enc.putOpaque(rootFH)
	dec = c.mustCall(t, nfsProgram, nfsVersion, nfsProcFSInfo, enc.bytes())
	st, _ = dec.getUint32()
	if st != nfs3OK {
		t.Fatalf("fsinfo status=%d", st)
	}
	_ = decodePostOpAttr(t, dec)
	rtmax, _ := dec.getUint32()
	rtpref, _ := dec.getUint32()
	_, _ = dec.getUint32() // rtmult
	wtmax, _ := dec.getUint32()
	_, _ = dec.getUint32() // wtpref
	_, _ = dec.getUint32() // wtmult
	_, _ = dec.getUint32() // dtpref
	_, _ = dec.getUint64() // maxfilesize
	_, _ = dec.getTime()   // time_delta
	props, _ := dec.getUint32()
	if rtmax != nfs3MaxReadSize || rtpref != nfs3PrefReadSize || wtmax != nfs3MaxWriteSize {
		t.Fatalf("unexpected fsinfo sizes: rtmax=%d rtpref=%d wtmax=%d", rtmax, rtpref, wtmax)
	}
	if props&fsf3Link != 0 || props&(fsf3Symlink|fsf3Homogeneous|fsf3CanSetTime) != (fsf3Symlink|fsf3Homogeneous|fsf3CanSetTime) {
		t.Fatalf("unexpected fsinfo props: 0x%x", props)
	}

	// PATHCONF
	enc = newXDREncoder(32)
	enc.putOpaque(rootFH)
	dec = c.mustCall(t, nfsProgram, nfsVersion, nfsProcPathConf, enc.bytes())
	st, _ = dec.getUint32()
	if st != nfs3OK {
		t.Fatalf("pathconf status=%d", st)
	}
	_ = decodePostOpAttr(t, dec)
	linkmax, _ := dec.getUint32()
	namemax, _ := dec.getUint32()
	noTrunc, _ := dec.getBool()
	chownRestr, _ := dec.getBool()
	caseInsens, _ := dec.getBool()
	casePres, _ := dec.getBool()
	if linkmax != 1 || namemax != 255 || !noTrunc || !chownRestr || caseInsens || !casePres {
		t.Fatalf("unexpected pathconf: linkmax=%d namemax=%d noTrunc=%v chown=%v ci=%v cp=%v", linkmax, namemax, noTrunc, chownRestr, caseInsens, casePres)
	}
}

func TestNFSv3MutationsWriteCopyUpRenameSetattrAndUnsupported(t *testing.T) {
	srv, layer, _ := setupTestServer(t, Options{})
	c := dialTestRPC(t, srv.Addr())

	st, rootFH, _ := c.mountMnt(t, "/")
	if st != mnt3OK {
		t.Fatalf("MNT: %d", st)
	}

	// WRITE to untouched base file triggers copy-up and updates wcc_data.
	st, helloFH, _, _ := c.nfsLookup(t, rootFH, "hello.txt")
	if st != nfs3OK {
		t.Fatalf("lookup hello.txt: %d", st)
	}
	st, n, comm, wverf, pre, post := c.nfsWrite(t, helloFH, 0, stableUnstable, []byte("HELLO"))
	if st != nfs3OK || n != 5 || comm != stableUnstable || pre == nil || post == nil {
		t.Fatalf("write unstable failed: st=%d n=%d comm=%d", st, n, comm)
	}
	if !nfsToTime(post.Ctime).After(nfsToTime(pre.Ctime)) {
		t.Fatalf("expected post ctime > pre ctime: pre=%+v post=%+v", pre.Ctime, post.Ctime)
	}
	// COMMIT returns same write verifier.
	st, cverf, _, _ := c.nfsCommit(t, helloFH, 0, 0)
	if st != nfs3OK || cverf != wverf {
		t.Fatalf("commit: st=%d verf match=%v", st, cverf == wverf)
	}
	// Verify content was copied up and modified in place.
	st, got, _, _ := c.nfsRead(t, helloFH, 0, 100)
	if st != nfs3OK || string(got) != "HELLO from base layer\n" {
		t.Fatalf("unexpected content after write: %q", string(got))
	}

	// CREATE: UNCHECKED, GUARDED, EXCLUSIVE.
	st, newFH, newAttr, dPre, dPost := c.nfsCreate(t, rootFH, "created.sh", createUnchecked, sattr3{ModeSet: true, Mode: 0o755}, [8]byte{})
	if st != nfs3OK || len(newFH) == 0 || newAttr.Mode != 0o755 {
		t.Fatalf("create unchecked: st=%d attr=%+v", st, newAttr)
	}
	if dPre == nil || dPost == nil || !nfsToTime(dPost.Mtime).After(nfsToTime(dPre.Mtime)) {
		t.Fatalf("create did not advance dir wcc_data: pre=%+v post=%+v", dPre, dPost)
	}
	// Write into created file, then UNCHECKED create without size preserves content.
	st, _, comm, _, _, _ = c.nfsWrite(t, newFH, 0, stableFileSync, []byte("keep-me"))
	if st != nfs3OK || comm != stableFileSync {
		t.Fatalf("write sync failed: st=%d comm=%d", st, comm)
	}
	st, _, _, _, _ = c.nfsCreate(t, rootFH, "created.sh", createUnchecked, sattr3{}, [8]byte{})
	if st != nfs3OK {
		t.Fatalf("unchecked create existing without size failed: %d", st)
	}
	st, got, _, _ = c.nfsRead(t, newFH, 0, 32)
	if st != nfs3OK || string(got) != "keep-me" {
		t.Fatalf("unchecked create without size truncated file: %q", string(got))
	}
	// UNCHECKED create with size=0 truncates.
	st, _, _, _, _ = c.nfsCreate(t, rootFH, "created.sh", createUnchecked, sattr3{SizeSet: true, Size: 0}, [8]byte{})
	if st != nfs3OK {
		t.Fatalf("unchecked create with size=0 failed: %d", st)
	}
	st, got, eof, _ := c.nfsRead(t, newFH, 0, 32)
	if st != nfs3OK || len(got) != 0 || !eof {
		t.Fatalf("expected truncated file, got %q eof=%v", string(got), eof)
	}
	// GUARDED on existing -> EXIST.
	st, _, _, _, _ = c.nfsCreate(t, rootFH, "created.sh", createGuarded, sattr3{}, [8]byte{})
	if st != nfs3ErrExist {
		t.Fatalf("guarded create existing: got %d, want EXIST", st)
	}
	// EXCLUSIVE create + idempotent retry with same verifier + conflict with different verifier.
	verf1 := [8]byte{1, 2, 3, 4, 5, 6, 7, 8}
	verf2 := [8]byte{9, 9, 9, 9, 9, 9, 9, 9}
	st, exclFH, _, _, _ := c.nfsCreate(t, rootFH, "excl.txt", createExclusive, sattr3{}, verf1)
	if st != nfs3OK || len(exclFH) == 0 {
		t.Fatalf("exclusive create failed: %d", st)
	}
	st, exclFH2, _, _, _ := c.nfsCreate(t, rootFH, "excl.txt", createExclusive, sattr3{}, verf1)
	if st != nfs3OK || !bytes.Equal(exclFH, exclFH2) {
		t.Fatalf("exclusive create idempotent retry failed: st=%d", st)
	}
	st, _, _, _, _ = c.nfsCreate(t, rootFH, "excl.txt", createExclusive, sattr3{}, verf2)
	if st != nfs3ErrExist {
		t.Fatalf("exclusive create with different verifier: got %d, want EXIST", st)
	}

	// SETATTR: chmod, truncate, client mtime, and guard ctime check.
	st, _, _, _, _, _ = c.nfsWrite(t, exclFH, 0, stableFileSync, []byte("0123456789"))
	if st != nfs3OK {
		t.Fatalf("write excl: %d", st)
	}
	customTime := time.Unix(1700000000, 123456000).UTC()
	st, _, postFA := c.nfsSetAttr(t, exclFH, sattr3{
		ModeSet:  true,
		Mode:     0o755,
		SizeSet:  true,
		Size:     4,
		MtimeHow: timeSetToClientTime,
		Mtime:    timeToNFS(customTime),
	}, nil)
	if st != nfs3OK || postFA.Mode != 0o755 || postFA.Size != 4 || postFA.Mtime != timeToNFS(customTime) {
		t.Fatalf("setattr failed: st=%d attr=%+v", st, postFA)
	}
	// Stale guard ctime -> NFS3ERR_NOT_SYNC.
	wrongCtime := nfstime3{Seconds: 1, Nseconds: 0}
	st, _, _ = c.nfsSetAttr(t, exclFH, sattr3{ModeSet: true, Mode: 0o644}, &wrongCtime)
	if st != nfs3ErrNotSync {
		t.Fatalf("expected NOT_SYNC, got %d", st)
	}
	// Exact guard ctime -> succeeds.
	st, _, postFA = c.nfsSetAttr(t, exclFH, sattr3{ModeSet: true, Mode: 0o644}, &postFA.Ctime)
	if st != nfs3OK || postFA.Mode != 0o644 {
		t.Fatalf("guarded setattr failed: st=%d mode=%o", st, postFA.Mode)
	}

	// MKDIR + SYMLINK + READLINK.
	st, subFH, subAttr, _, _ := c.nfsMkdir(t, rootFH, "sub", sattr3{ModeSet: true, Mode: 0o755})
	if st != nfs3OK || subAttr.Type != nf3Dir {
		t.Fatalf("mkdir: st=%d attr=%+v", st, subAttr)
	}
	st, symFH, symAttr, _, _ := c.nfsSymlink(t, subFH, "slink", "../hello.txt")
	if st != nfs3OK || symAttr.Type != nf3Lnk {
		t.Fatalf("symlink: st=%d attr=%+v", st, symAttr)
	}
	st, target, _ := c.nfsReadlink(t, symFH)
	if st != nfs3OK || target != "../hello.txt" {
		t.Fatalf("readlink: st=%d target=%q", st, target)
	}

	// RENAME file across directories: handle identity preserved, overwritten destination becomes STALE!
	st, _, _, _, _ = c.nfsCreate(t, subFH, "victim.txt", createGuarded, sattr3{}, [8]byte{})
	if st != nfs3OK {
		t.Fatalf("create victim: %d", st)
	}
	st, victimFH, _, _ := c.nfsLookup(t, subFH, "victim.txt")
	if st != nfs3OK {
		t.Fatalf("lookup victim: %d", st)
	}
	st, fPre, fPost, tPre, tPost := c.nfsRename(t, rootFH, "excl.txt", subFH, "victim.txt")
	if st != nfs3OK {
		t.Fatalf("rename file: %d", st)
	}
	if fPre == nil || fPost == nil || tPre == nil || tPost == nil {
		t.Fatal("rename missing wcc_data")
	}
	// Old victim handle must now be STALE.
	if st, _ = c.nfsGetAttr(t, victimFH); st != nfs3ErrStale {
		t.Fatalf("overwritten handle expected STALE, got %d", st)
	}
	// Moved file handle exclFH must still work and read "0123"!
	st, got, _, _ = c.nfsRead(t, exclFH, 0, 16)
	if st != nfs3OK || string(got) != "0123" {
		t.Fatalf("renamed file handle broken: st=%d data=%q", st, string(got))
	}

	// RENAME directory: both dir handle and descendant file handle survive!
	st, _, _, _, _ = c.nfsRename(t, rootFH, "sub", rootFH, "sub-moved")
	if st != nfs3OK {
		t.Fatalf("rename dir: %d", st)
	}
	st, got, _, _ = c.nfsRead(t, exclFH, 0, 16)
	if st != nfs3OK || string(got) != "0123" {
		t.Fatalf("descendant handle broken after parent dir rename: st=%d data=%q", st, string(got))
	}
	st, subMovedAttr := c.nfsGetAttr(t, subFH)
	if st != nfs3OK || subMovedAttr.Type != nf3Dir {
		t.Fatalf("renamed dir handle broken: st=%d", st)
	}

	// RMDIR on non-empty dir -> NOTEMPTY; REMOVE on dir -> ISDIR.
	st, _, _ = c.nfsRmdir(t, rootFH, "sub-moved")
	if st != nfs3ErrNotEmpty {
		t.Fatalf("rmdir non-empty: got %d, want NOTEMPTY", st)
	}
	st, _, _ = c.nfsRemove(t, rootFH, "sub-moved")
	if st != nfs3ErrIsDir {
		t.Fatalf("remove dir: got %d, want ISDIR", st)
	}

	// Clean out sub-moved, then RMDIR; old handles become STALE.
	if st, _, _ = c.nfsRemove(t, subFH, "victim.txt"); st != nfs3OK {
		t.Fatalf("remove victim: %d", st)
	}
	if st, _ = c.nfsGetAttr(t, exclFH); st != nfs3ErrStale {
		t.Fatalf("removed file handle expected STALE, got %d", st)
	}
	if st, _, _ = c.nfsRemove(t, subFH, "slink"); st != nfs3OK {
		t.Fatalf("remove slink: %d", st)
	}
	if st, _, _ = c.nfsRmdir(t, rootFH, "sub-moved"); st != nfs3OK {
		t.Fatalf("rmdir empty dir: %d", st)
	}
	if st, _ = c.nfsGetAttr(t, subFH); st != nfs3ErrStale {
		t.Fatalf("removed dir handle expected STALE, got %d", st)
	}

	// LINK and MKNOD return NFS3ERR_NOTSUPP.
	linkEnc := newXDREncoder(64)
	linkEnc.putOpaque(helloFH)
	linkEnc.putOpaque(rootFH)
	linkEnc.putString("hardlink")
	dec := c.mustCall(t, nfsProgram, nfsVersion, nfsProcLink, linkEnc.bytes())
	if st, _ = dec.getUint32(); st != nfs3ErrNotSupp {
		t.Fatalf("LINK: got %d, want NOTSUPP", st)
	}
	mknodEnc := newXDREncoder(64)
	mknodEnc.putOpaque(rootFH)
	mknodEnc.putString("fifo")
	mknodEnc.putUint32(nf3FIFO)
	encodeSattr3(mknodEnc, sattr3{})
	dec = c.mustCall(t, nfsProgram, nfsVersion, nfsProcMknod, mknodEnc.bytes())
	if st, _ = dec.getUint32(); st != nfs3ErrNotSupp {
		t.Fatalf("MKNOD: got %d, want NOTSUPP", st)
	}

	// Confirm lazyfs recorded edits cleanly.
	edits, err := layer.Edits()
	if err != nil {
		t.Fatalf("layer.Edits: %v", err)
	}
	if len(edits) == 0 {
		t.Fatal("expected local edits recorded in lazyfs")
	}
}

func TestNFSv3ReaddirAndReaddirPlusPaginationAndCookieVerf(t *testing.T) {
	srv, layer, _ := setupTestServer(t, Options{})
	for i := 0; i < 15; i++ {
		if err := layer.WriteFile(fmt.Sprintf("/f-%02d.txt", i), []byte("x"), lazyfs.ModeFile); err != nil {
			t.Fatal(err)
		}
	}
	c := dialTestRPC(t, srv.Addr())
	st, rootFH, _ := c.mountMnt(t, "/")
	if st != mnt3OK {
		t.Fatalf("MNT: %d", st)
	}

	// Too-small count returns NFS3ERR_TOOSMALL.
	st, _, _, _, _ = c.nfsReaddir(t, rootFH, 0, [8]byte{}, 100)
	if st != nfs3ErrTooSmall {
		t.Fatalf("expected TOOSMALL, got %d", st)
	}

	// Paginate READDIR with small count (220 bytes -> 2-3 entries per page).
	var names []string
	var cookie uint64
	var verf [8]byte
	pages := 0
	for {
		var page []testDirEntry
		var eof bool
		st, verf, page, eof, _ = c.nfsReaddir(t, rootFH, cookie, verf, 220)
		if st != nfs3OK {
			t.Fatalf("readdir page %d failed: %d", pages, st)
		}
		pages++
		for _, e := range page {
			names = append(names, e.Name)
			cookie = e.Cookie
		}
		if eof {
			break
		}
	}
	if pages < 3 {
		t.Fatalf("expected multi-page readdir, got %d page(s)", pages)
	}
	if len(names) < 2 || names[0] != "." || names[1] != ".." {
		t.Fatalf("expected . and .. first, got %v", names)
	}

	// Mutating root bumps cookieverf -> stale cookie returns BAD_COOKIE.
	st, _, _, _, _ = c.nfsCreate(t, rootFH, "bump.txt", createGuarded, sattr3{}, [8]byte{})
	if st != nfs3OK {
		t.Fatalf("create bump: %d", st)
	}
	st, _, _, _, _ = c.nfsReaddir(t, rootFH, 1, verf, 4096)
	if st != nfs3ErrBadCookie {
		t.Fatalf("expected BAD_COOKIE after dir mutation, got %d", st)
	}

	// Paginate READDIRPLUS with tight maxcount (420 bytes -> 1-2 entries/page)
	// and verify every returned FH & attr is usable.
	var plusNames []string
	cookie = 0
	verf = [8]byte{}
	plusPages := 0
	for {
		var page []testDirEntry
		var eof bool
		st, verf, page, eof, _ = c.nfsReaddirPlus(t, rootFH, cookie, verf, 4096, 420)
		if st != nfs3OK {
			t.Fatalf("readdirplus page %d failed: %d", plusPages, st)
		}
		plusPages++
		for _, e := range page {
			if e.Attr == nil || len(e.FH) != fhWireLen {
				t.Fatalf("readdirplus entry %q missing attr/fh", e.Name)
			}
			if e.Attr.FileID != e.FileID {
				t.Fatalf("fileid mismatch for %q: %d vs %d", e.Name, e.FileID, e.Attr.FileID)
			}
			if e.Name == "hello.txt" {
				gst, ga := c.nfsGetAttr(t, e.FH)
				if gst != nfs3OK || ga.FileID != e.FileID {
					t.Fatalf("getattr on readdirplus FH failed: st=%d", gst)
				}
			}
			plusNames = append(plusNames, e.Name)
			cookie = e.Cookie
		}
		if eof {
			break
		}
	}
	if plusPages < 5 {
		t.Fatalf("expected multi-page readdirplus, got %d pages", plusPages)
	}
	// Verify bump.txt is present.
	foundBump := false
	for _, n := range plusNames {
		if n == "bump.txt" {
			foundBump = true
		}
	}
	if !foundBump {
		t.Fatalf("bump.txt missing from readdirplus: %v", plusNames)
	}
}

func TestGsPassthroughAndSecurity(t *testing.T) {
	gsDir := t.TempDir()
	outsideDir := t.TempDir()
	secretPath := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(secretPath, []byte("TOP-SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gsDir, "workspace.json"), []byte(`{"id":"ws1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Plant an escaping symlink inside gsDir to verify passthrough cannot escape!
	if err := os.Symlink(secretPath, filepath.Join(gsDir, "escape-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(gsDir, "escape-dir")); err != nil {
		t.Fatal(err)
	}

	// Reject a symlink as Options.GsDir itself.
	symGsDir := filepath.Join(t.TempDir(), "gs-sym")
	if err := os.Symlink(gsDir, symGsDir); err != nil {
		t.Fatal(err)
	}
	manifest, _ := lazyfs.NewManifest("c1", nil)
	tmpLayer, _ := lazyfs.Open(t.TempDir(), manifest, newTestContent(t), lazyfs.Options{NoSync: true})
	defer tmpLayer.Close()
	if _, err := Serve(tmpLayer, nil, Options{GsDir: symGsDir}); err == nil {
		t.Fatal("expected Serve to reject symlink GsDir")
	}

	srv, _, _ := setupTestServer(t, Options{GsDir: gsDir})
	c := dialTestRPC(t, srv.Addr())
	st, rootFH, _ := c.mountMnt(t, "/")
	if st != mnt3OK {
		t.Fatalf("MNT: %d", st)
	}

	// Root listing includes ".gs".
	st, _, list, eof, _ := c.nfsReaddirPlus(t, rootFH, 0, [8]byte{}, 8192, 32768)
	if st != nfs3OK || !eof {
		t.Fatalf("root readdirplus: st=%d eof=%v", st, eof)
	}
	var gsFH []byte
	for _, e := range list {
		if e.Name == ".gs" {
			gsFH = e.FH
		}
	}
	if len(gsFH) == 0 {
		t.Fatal(".gs missing from root listing")
	}

	// ".." from /.gs returns root.
	st, upFH, _, _ := c.nfsLookup(t, gsFH, "..")
	if st != nfs3OK || !bytes.Equal(upFH, rootFH) {
		t.Fatalf("lookup .. from /.gs did not return root: st=%d", st)
	}

	// Read workspace.json inside /.gs.
	st, wsFH, _, _ := c.nfsLookup(t, gsFH, "workspace.json")
	if st != nfs3OK {
		t.Fatalf("lookup .gs/workspace.json: %d", st)
	}
	st, data, eof, _ := c.nfsRead(t, wsFH, 0, 1024)
	if st != nfs3OK || !eof || string(data) != `{"id":"ws1"}` {
		t.Fatalf("read .gs/workspace.json: st=%d data=%q", st, string(data))
	}

	// Atomic temp file create + write + commit + rename over workspace.json (just like gs CLI).
	st, tmpFH, _, _, _ := c.nfsCreate(t, gsFH, "workspace.json.tmp", createGuarded, sattr3{ModeSet: true, Mode: 0o600}, [8]byte{})
	if st != nfs3OK {
		t.Fatalf("create .gs temp: %d", st)
	}
	st, _, _, _, _, _ = c.nfsWrite(t, tmpFH, 0, stableFileSync, []byte(`{"id":"ws1","v":2}`))
	if st != nfs3OK {
		t.Fatalf("write .gs temp: %d", st)
	}
	st, _, _, _ = c.nfsCommit(t, tmpFH, 0, 0)
	if st != nfs3OK {
		t.Fatalf("commit .gs temp: %d", st)
	}
	st, _, _, _, _ = c.nfsRename(t, gsFH, "workspace.json.tmp", gsFH, "workspace.json")
	if st != nfs3OK {
		t.Fatalf("rename inside .gs: %d", st)
	}
	diskBytes, err := os.ReadFile(filepath.Join(gsDir, "workspace.json"))
	if err != nil || string(diskBytes) != `{"id":"ws1","v":2}` {
		t.Fatalf("backing gsDir not updated: %q err=%v", string(diskBytes), err)
	}

	// Mkdir, setattr, symlink, readlink, remove, rmdir inside /.gs.
	st, subGsFH, _, _, _ := c.nfsMkdir(t, gsFH, "cache", sattr3{ModeSet: true, Mode: 0o700})
	if st != nfs3OK {
		t.Fatalf("mkdir .gs/cache: %d", st)
	}
	st, _, _, _, _ = c.nfsCreate(t, subGsFH, "a.dat", createGuarded, sattr3{ModeSet: true, Mode: 0o600}, [8]byte{})
	if st != nfs3OK {
		t.Fatalf("create .gs/cache/a.dat: %d", st)
	}
	st, aDatFH, _, _ := c.nfsLookup(t, subGsFH, "a.dat")
	if st != nfs3OK {
		t.Fatalf("lookup .gs/cache/a.dat: %d", st)
	}
	st, _, _ = c.nfsSetAttr(t, aDatFH, sattr3{ModeSet: true, Mode: 0o644, SizeSet: true, Size: 3}, nil)
	if st != nfs3OK {
		t.Fatalf("setattr .gs/cache/a.dat: %d", st)
	}
	if st, _, _ = c.nfsRemove(t, subGsFH, "a.dat"); st != nfs3OK {
		t.Fatalf("remove .gs/cache/a.dat: %d", st)
	}
	if st, _, _ = c.nfsRmdir(t, gsFH, "cache"); st != nfs3OK {
		t.Fatalf("rmdir .gs/cache: %d", st)
	}

	// Security: cannot create, remove, rmdir, or rename /.gs itself or cross-boundary.
	if st, _, _, _, _ = c.nfsCreate(t, rootFH, ".gs", createUnchecked, sattr3{}, [8]byte{}); st != nfs3ErrExist {
		t.Fatalf("create .gs: got %d, want EXIST", st)
	}
	if st, _, _, _, _ = c.nfsMkdir(t, rootFH, ".gs", sattr3{}); st != nfs3ErrExist {
		t.Fatalf("mkdir .gs: got %d, want EXIST", st)
	}
	if st, _, _ = c.nfsRemove(t, rootFH, ".gs"); st != nfs3ErrPerm {
		t.Fatalf("remove .gs: got %d, want PERM", st)
	}
	if st, _, _ = c.nfsRmdir(t, rootFH, ".gs"); st != nfs3ErrPerm {
		t.Fatalf("rmdir .gs: got %d, want PERM", st)
	}
	if st, _, _, _, _ = c.nfsRename(t, rootFH, ".gs", rootFH, "gs-moved"); st != nfs3ErrXDev {
		t.Fatalf("rename .gs: got %d, want XDEV", st)
	}
	if st, _, _, _, _ = c.nfsRename(t, gsFH, "workspace.json", rootFH, "stolen.json"); st != nfs3ErrXDev {
		t.Fatalf("cross-boundary rename .gs->repo: got %d, want XDEV", st)
	}
	if st, _, _, _, _ = c.nfsRename(t, rootFH, "hello.txt", gsFH, "injected.txt"); st != nfs3ErrXDev {
		t.Fatalf("cross-boundary rename repo->.gs: got %d, want XDEV", st)
	}

	// Security: path traversal names rejected inside /.gs.
	for _, bad := range []string{"../secret.txt", "a/../../secret.txt", "/etc/passwd", "foo\x00bar"} {
		st, _, _, _ = c.nfsLookup(t, gsFH, bad)
		if st == nfs3OK {
			t.Fatalf("path traversal lookup %q succeeded!", bad)
		}
		st, _, _, _, _ = c.nfsCreate(t, gsFH, bad, createUnchecked, sattr3{}, [8]byte{})
		if st == nfs3OK {
			t.Fatalf("path traversal create %q succeeded!", bad)
		}
	}

	// Security: escaping symlink inside GsDir is seen as a symlink (not followed
	// into secret file), cannot be read as a file or traversed as a directory!
	st, escFileFH, escAttr, _ := c.nfsLookup(t, gsFH, "escape-link")
	if st != nfs3OK || escAttr.Type != nf3Lnk {
		t.Fatalf("lookup escape-link: st=%d attr=%+v", st, escAttr)
	}
	if st, _, _, _ = c.nfsRead(t, escFileFH, 0, 64); st == nfs3OK {
		t.Fatal("READ on symlink escape-link succeeded!")
	}
	st, escDirFH, escDirAttr, _ := c.nfsLookup(t, gsFH, "escape-dir")
	if st != nfs3OK || escDirAttr.Type != nf3Lnk {
		t.Fatalf("lookup escape-dir: st=%d attr=%+v", st, escDirAttr)
	}
	if st, _, _, _ = c.nfsLookup(t, escDirFH, "secret.txt"); st != nfs3ErrNotDir {
		t.Fatalf("lookup through symlink escape-dir: got %d, want NOTDIR", st)
	}

	// Invalidate("/") must NOT evict /.gs handles.
	srv.Invalidate("/")
	if st, _ = c.nfsGetAttr(t, tmpFH); st != nfs3OK {
		t.Fatalf("expected /.gs handle to survive root Invalidate, got %d", st)
	}
}

func TestInvalidationBumpsAttributesVerifiersAndEvictsStale(t *testing.T) {
	srv, layer, _ := setupTestServer(t, Options{})
	c := dialTestRPC(t, srv.Addr())
	st, rootFH, _ := c.mountMnt(t, "/")
	if st != mnt3OK {
		t.Fatalf("MNT: %d", st)
	}

	st, helloFH, helloBefore, _ := c.nfsLookup(t, rootFH, "hello.txt")
	if st != nfs3OK {
		t.Fatalf("lookup hello.txt: %d", st)
	}
	st, verfBefore, _, _, rootBefore := c.nfsReaddir(t, rootFH, 0, [8]byte{}, 4096)
	if st != nfs3OK {
		t.Fatalf("readdir root: %d", st)
	}

	// External modification behind NFS's back + Invalidate.
	if err := layer.WriteFile("/hello.txt", []byte("externally replaced content"), lazyfs.ModeFile); err != nil {
		t.Fatal(err)
	}
	srv.Invalidate("/hello.txt")

	st, helloAfter := c.nfsGetAttr(t, helloFH)
	if st != nfs3OK {
		t.Fatalf("getattr after invalidate: %d", st)
	}
	if !nfsToTime(helloAfter.Ctime).After(nfsToTime(helloBefore.Ctime)) {
		t.Fatalf("expected ctime bump after Invalidate: before=%+v after=%+v", helloBefore.Ctime, helloAfter.Ctime)
	}
	if !nfsToTime(helloAfter.Mtime).After(nfsToTime(helloBefore.Mtime)) {
		t.Fatalf("expected mtime bump after Invalidate: before=%+v after=%+v", helloBefore.Mtime, helloAfter.Mtime)
	}

	// Root directory mtime/ctime and cookieverf also bumped.
	st, rootAfter := c.nfsGetAttr(t, rootFH)
	if st != nfs3OK || !nfsToTime(rootAfter.Ctime).After(nfsToTime(rootBefore.Ctime)) {
		t.Fatalf("expected parent dir ctime bump: before=%+v after=%+v", rootBefore.Ctime, rootAfter.Ctime)
	}
	st, _, _, _, _ = c.nfsReaddir(t, rootFH, 1, verfBefore, 4096)
	if st != nfs3ErrBadCookie {
		t.Fatalf("expected BAD_COOKIE for stale dir verifier after Invalidate, got %d", st)
	}

	// External deletion + InvalidatePaths evicts handle -> NFS3ERR_STALE.
	if err := layer.Unlink("/hello.txt"); err != nil {
		t.Fatal(err)
	}
	srv.InvalidatePaths([]string{"/hello.txt"})
	if st, _ = c.nfsGetAttr(t, helloFH); st != nfs3ErrStale {
		t.Fatalf("expected STALE for deleted handle after InvalidatePaths, got %d", st)
	}

	// External kind replacement (file -> dir) + Invalidate evicts old handle.
	st, runFH, _, _ := c.nfsLookup(t, rootFH, "run.sh")
	if st != nfs3OK {
		t.Fatalf("lookup run.sh: %d", st)
	}
	if err := layer.Unlink("/run.sh"); err != nil {
		t.Fatal(err)
	}
	if err := layer.Mkdir("/run.sh"); err != nil {
		t.Fatal(err)
	}
	srv.Invalidate("/")
	if st, _ = c.nfsGetAttr(t, runFH); st != nfs3ErrStale {
		t.Fatalf("expected STALE after kind change file->dir, got %d", st)
	}
}

func TestReadOnlyEnforcement(t *testing.T) {
	gsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(gsDir, "info"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, _, _ := setupTestServer(t, Options{ReadOnly: true, GsDir: gsDir})
	c := dialTestRPC(t, srv.Addr())
	st, rootFH, _ := c.mountMnt(t, "/")
	if st != mnt3OK {
		t.Fatalf("MNT: %d", st)
	}
	st, helloFH, _, _ := c.nfsLookup(t, rootFH, "hello.txt")
	if st != nfs3OK {
		t.Fatalf("lookup hello.txt: %d", st)
	}
	st, gsFH, _, _ := c.nfsLookup(t, rootFH, ".gs")
	if st != nfs3OK {
		t.Fatalf("lookup .gs: %d", st)
	}

	// ACCESS must not grant write bits.
	allBits := access3Read | access3Lookup | access3Modify | access3Extend | access3Delete | access3Execute
	st, granted, _ := c.nfsAccess(t, rootFH, allBits)
	if st != nfs3OK || granted&(access3Modify|access3Extend|access3Delete) != 0 {
		t.Fatalf("ReadOnly root access granted write bits: 0x%x", granted)
	}
	st, granted, _ = c.nfsAccess(t, helloFH, allBits)
	if st != nfs3OK || granted&(access3Modify|access3Extend|access3Delete) != 0 {
		t.Fatalf("ReadOnly file access granted write bits: 0x%x", granted)
	}

	// Every mutating op returns NFS3ERR_ROFS.
	if st, _, _ = c.nfsSetAttr(t, helloFH, sattr3{ModeSet: true, Mode: 0o755}, nil); st != nfs3ErrROFS {
		t.Fatalf("SETATTR RO: got %d, want ROFS", st)
	}
	if st, _, _, _, _, _ = c.nfsWrite(t, helloFH, 0, stableFileSync, []byte("x")); st != nfs3ErrROFS {
		t.Fatalf("WRITE RO: got %d, want ROFS", st)
	}
	if st, _, _, _, _ = c.nfsCreate(t, rootFH, "new.txt", createGuarded, sattr3{}, [8]byte{}); st != nfs3ErrROFS {
		t.Fatalf("CREATE RO: got %d, want ROFS", st)
	}
	if st, _, _, _, _ = c.nfsMkdir(t, rootFH, "newdir", sattr3{}); st != nfs3ErrROFS {
		t.Fatalf("MKDIR RO: got %d, want ROFS", st)
	}
	if st, _, _, _, _ = c.nfsSymlink(t, rootFH, "newsym", "hello.txt"); st != nfs3ErrROFS {
		t.Fatalf("SYMLINK RO: got %d, want ROFS", st)
	}
	if st, _, _ = c.nfsRemove(t, rootFH, "hello.txt"); st != nfs3ErrROFS {
		t.Fatalf("REMOVE RO: got %d, want ROFS", st)
	}
	if st, _, _ = c.nfsRmdir(t, rootFH, "dir"); st != nfs3ErrROFS {
		t.Fatalf("RMDIR RO: got %d, want ROFS", st)
	}
	if st, _, _, _, _ = c.nfsRename(t, rootFH, "hello.txt", rootFH, "hello2.txt"); st != nfs3ErrROFS {
		t.Fatalf("RENAME RO: got %d, want ROFS", st)
	}
	if st, _, _, _ = c.nfsCommit(t, helloFH, 0, 0); st != nfs3ErrROFS {
		t.Fatalf("COMMIT RO: got %d, want ROFS", st)
	}
	if st, _, _, _, _ = c.nfsCreate(t, gsFH, "blocked", createGuarded, sattr3{}, [8]byte{}); st != nfs3ErrROFS {
		t.Fatalf("CREATE inside .gs RO: got %d, want ROFS", st)
	}
}

func TestConcurrentClientsAndOperations(t *testing.T) {
	gsDir := t.TempDir()
	srv, _, _ := setupTestServer(t, Options{GsDir: gsDir})

	const workers = 8
	const iters = 20

	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			c := dialTestRPC(t, srv.Addr())
			st, rootFH, _ := c.mountMnt(t, "/")
			if st != mnt3OK {
				errCh <- fmt.Errorf("worker %d MNT=%d", id, st)
				return
			}
			for i := 0; i < iters; i++ {
				// Read base file concurrently.
				st, hfh, _, _ := c.nfsLookup(t, rootFH, "hello.txt")
				if st != nfs3OK {
					errCh <- fmt.Errorf("worker %d lookup hello=%d", id, st)
					return
				}
				st, data, _, _ := c.nfsRead(t, hfh, 0, 64)
				if st != nfs3OK || len(data) == 0 {
					errCh <- fmt.Errorf("worker %d read hello=%d len=%d", id, st, len(data))
					return
				}

				// Create, write, read, rename, remove own file.
				fname := fmt.Sprintf("w%d-%d.txt", id, i)
				rname := fmt.Sprintf("w%d-%d-moved.txt", id, i)
				st, fh, _, _, _ := c.nfsCreate(t, rootFH, fname, createGuarded, sattr3{}, [8]byte{})
				if st != nfs3OK {
					errCh <- fmt.Errorf("worker %d create %s=%d", id, fname, st)
					return
				}
				payload := []byte(fmt.Sprintf("payload-%d-%d", id, i))
				st, _, _, _, _, _ = c.nfsWrite(t, fh, 0, stableFileSync, payload)
				if st != nfs3OK {
					errCh <- fmt.Errorf("worker %d write %s=%d", id, fname, st)
					return
				}
				st, got, _, _ := c.nfsRead(t, fh, 0, 64)
				if st != nfs3OK || !bytes.Equal(got, payload) {
					errCh <- fmt.Errorf("worker %d readback %s=%d got=%q", id, fname, st, string(got))
					return
				}
				st, _, _, _, _ = c.nfsRename(t, rootFH, fname, rootFH, rname)
				if st != nfs3OK {
					errCh <- fmt.Errorf("worker %d rename=%d", id, st)
					return
				}
				if i%5 == 0 {
					srv.Invalidate("/" + rname)
				}
				st, _, _ = c.nfsRemove(t, rootFH, rname)
				if st != nfs3OK {
					errCh <- fmt.Errorf("worker %d remove=%d", id, st)
					return
				}
			}
		}(w)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestLiveOSMountIfAvailable(t *testing.T) {
	if err := ProbeTimeout(5 * time.Second); err != nil {
		t.Skipf("unprivileged loopback NFS mount not permitted in this environment: %v", err)
	}

	content := newTestContent(t)
	baseText := []byte("hello over real kernel NFSv3!\n")
	manifest, err := lazyfs.NewManifest("c-live", []lazyfs.BaseEntry{
		{Path: "/readme.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: int64(len(baseText)), ContentHash: content.put(baseText)},
		{Path: "/sub/info.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 4, ContentHash: content.put([]byte("info"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	layer, err := lazyfs.Open(t.TempDir(), manifest, content, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer layer.Close()

	gsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(gsDir, "workspace.json"), []byte(`{"mounted":"nfs"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mntDir := t.TempDir()

	mounted, err := Mount(mntDir, layer, content, Options{
		FsName:           "gitslice:test/live",
		UID:              uint32(os.Getuid()),
		GID:              uint32(os.Getgid()),
		GsDir:            gsDir,
		MountTimeout:     10 * time.Second,
		AttrCacheTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("Mount failed after Probe succeeded: %v", err)
	}
	defer func() {
		if err := mounted.Unmount(); err != nil {
			t.Errorf("Unmount: %v", err)
		}
		mounted.Wait()
	}()

	// Read lazy base file through the OS kernel NFSv3 client.
	got, err := os.ReadFile(filepath.Join(mntDir, "readme.txt"))
	if err != nil || !bytes.Equal(got, baseText) {
		t.Fatalf("kernel read readme.txt: got %q err=%v", string(got), err)
	}
	if mounted.Stats().Fetches != 1 {
		t.Fatalf("expected 1 fetch, got %+v", mounted.Stats())
	}

	// Verify /.gs passthrough through kernel VFS.
	gsBytes, err := os.ReadFile(filepath.Join(mntDir, ".gs", "workspace.json"))
	if err != nil || string(gsBytes) != `{"mounted":"nfs"}` {
		t.Fatalf("kernel read .gs/workspace.json: got %q err=%v", string(gsBytes), err)
	}

	// Create, write, mkdir, symlink, rename, list, delete via standard os calls.
	if err := os.WriteFile(filepath.Join(mntDir, "local.txt"), []byte("written-via-nfs"), 0o644); err != nil {
		t.Fatalf("kernel write: %v", err)
	}
	if err := os.Mkdir(filepath.Join(mntDir, "newdir"), 0o755); err != nil {
		t.Fatalf("kernel mkdir: %v", err)
	}
	if err := os.Rename(filepath.Join(mntDir, "local.txt"), filepath.Join(mntDir, "newdir", "moved.txt")); err != nil {
		t.Fatalf("kernel rename: %v", err)
	}
	if err := os.Symlink("moved.txt", filepath.Join(mntDir, "newdir", "link.txt")); err != nil {
		t.Fatalf("kernel symlink: %v", err)
	}
	linkTarget, err := os.Readlink(filepath.Join(mntDir, "newdir", "link.txt"))
	if err != nil || linkTarget != "moved.txt" {
		t.Fatalf("kernel readlink: got %q err=%v", linkTarget, err)
	}
	entries, err := os.ReadDir(filepath.Join(mntDir, "newdir"))
	if err != nil {
		t.Fatalf("kernel readdir: %v", err)
	}
	var entryNames []string
	for _, e := range entries {
		entryNames = append(entryNames, e.Name())
	}
	sort.Strings(entryNames)
	if strings.Join(entryNames, ",") != "link.txt,moved.txt" {
		t.Fatalf("unexpected newdir entries: %v", entryNames)
	}
	gotMoved, err := os.ReadFile(filepath.Join(mntDir, "newdir", "moved.txt"))
	if err != nil || string(gotMoved) != "written-via-nfs" {
		t.Fatalf("kernel read moved.txt: got %q err=%v", string(gotMoved), err)
	}

	// Verify local file locking (flock) works cleanly via locallocks.
	lockFile, err := os.OpenFile(filepath.Join(mntDir, ".gs", "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open .gs/lock: %v", err)
	}
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lockFile.Close()
		t.Fatalf("flock on NFS mount failed (locallocks should enable local locking): %v", err)
	}
	_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
	_ = lockFile.Close()

	// Chmod + Truncate + RemoveAll through kernel NFSv3 client.
	movedPath := filepath.Join(mntDir, "newdir", "moved.txt")
	if err := os.Chmod(movedPath, 0o755); err != nil {
		t.Fatalf("kernel chmod: %v", err)
	}
	if info, err := os.Stat(movedPath); err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("kernel stat after chmod +x: mode=%o err=%v", info.Mode(), err)
	}
	if err := os.Truncate(movedPath, 7); err != nil {
		t.Fatalf("kernel truncate: %v", err)
	}
	if got, err := os.ReadFile(movedPath); err != nil || string(got) != "written" {
		t.Fatalf("kernel read after truncate: got %q err=%v", string(got), err)
	}
	if err := os.RemoveAll(filepath.Join(mntDir, "newdir")); err != nil {
		t.Fatalf("kernel RemoveAll: %v", err)
	}

	// Verify external layer edit + Invalidate is picked up once actimeo expires
	// (test uses AttrCacheTimeout=1s, wait briefly and verify fresh content).
	if err := layer.WriteFile("/readme.txt", []byte("updated-externally"), lazyfs.ModeFile); err != nil {
		t.Fatal(err)
	}
	mounted.Invalidate("/readme.txt")
	time.Sleep(1100 * time.Millisecond)
	gotAfterInval, err := os.ReadFile(filepath.Join(mntDir, "readme.txt"))
	if err != nil || string(gotAfterInval) != "updated-externally" {
		t.Fatalf("kernel read after Invalidate: got %q err=%v", string(gotAfterInval), err)
	}
}

func TestSingleConnectionPipelinedRPCsAndBadHandles(t *testing.T) {
	gsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(gsDir, "meta"), []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, _, _ := setupTestServer(t, Options{GsDir: gsDir})
	c := dialTestRPC(t, srv.Addr())

	st, rootFH, _ := c.mountMnt(t, "/")
	if st != mnt3OK {
		t.Fatalf("MNT: %d", st)
	}

	// Foreign/corrupt filehandles return NFS3ERR_STALE cleanly.
	for _, badFH := range [][]byte{{}, {1, 2, 3}, make([]byte, fhWireLen)} {
		if st, _ = c.nfsGetAttr(t, badFH); st != nfs3ErrStale {
			t.Fatalf("bad FH len=%d: got %d, want STALE", len(badFH), st)
		}
	}

	// .gs SETATTR setting an explicit past mtime preserves that mtime while advancing ctime.
	st, gsFH, _, _ := c.nfsLookup(t, rootFH, ".gs")
	if st != nfs3OK {
		t.Fatalf("lookup .gs: %d", st)
	}
	st, metaFH, _, _ := c.nfsLookup(t, gsFH, "meta")
	if st != nfs3OK {
		t.Fatalf("lookup .gs/meta: %d", st)
	}
	past := time.Unix(1600000000, 0).UTC()
	st, pre, post := c.nfsSetAttr(t, metaFH, sattr3{
		MtimeHow: timeSetToClientTime,
		Mtime:    timeToNFS(past),
	}, nil)
	if st != nfs3OK || pre == nil || post == nil {
		t.Fatalf("gs setattr mtime: st=%d", st)
	}
	if post.Mtime != timeToNFS(past) {
		t.Fatalf("gs setattr past mtime overwritten: got %+v want %+v", post.Mtime, timeToNFS(past))
	}

	// Pipeline 24 RPC calls over the same TCP socket before reading any reply.
	const nPipe = 24
	expectedXIDs := make(map[uint32]bool, nPipe)
	for i := 0; i < nPipe; i++ {
		xid := uint32(5000 + i)
		expectedXIDs[xid] = true
		enc := newXDREncoder(96)
		enc.putUint32(xid)
		enc.putUint32(rpcMsgCall)
		enc.putUint32(rpcVersion)
		enc.putUint32(nfsProgram)
		enc.putUint32(nfsVersion)
		enc.putUint32(nfsProcLookup)
		enc.putUint32(authNone)
		enc.putOpaque(nil)
		enc.putUint32(authNone)
		enc.putOpaque(nil)
		enc.putOpaque(rootFH)
		enc.putString("hello.txt")
		if err := writeRPCMessage(c.conn, enc.bytes()); err != nil {
			t.Fatalf("pipeline write %d: %v", i, err)
		}
	}

	for i := 0; i < nPipe; i++ {
		raw, err := readRPCMessage(c.conn)
		if err != nil {
			t.Fatalf("pipeline read %d: %v", i, err)
		}
		dec := newXDRDecoder(raw)
		rxid, err := dec.getUint32()
		if err != nil {
			t.Fatalf("pipeline xid: %v", err)
		}
		if !expectedXIDs[rxid] {
			t.Fatalf("unexpected/duplicate pipelined xid %d", rxid)
		}
		delete(expectedXIDs, rxid)
		mtype, _ := dec.getUint32()
		rstat, _ := dec.getUint32()
		_, _ = dec.getUint32()
		_, _ = dec.getOpaqueSlice(maxAuthBodyLen)
		astat, _ := dec.getUint32()
		nfsSt, _ := dec.getUint32()
		if mtype != rpcMsgReply || rstat != rpcReplyAccepted || astat != rpcAcceptSuccess || nfsSt != nfs3OK {
			t.Fatalf("pipelined reply xid=%d failed: mtype=%d rstat=%d astat=%d nfsSt=%d", rxid, mtype, rstat, astat, nfsSt)
		}
	}
	if len(expectedXIDs) != 0 {
		t.Fatalf("missing pipelined replies: %v", expectedXIDs)
	}
}

func TestVerifierRegressions(t *testing.T) {
	t.Run("GsCreateUncheckedOverSymlinkRejected", func(t *testing.T) {
		gsDir := t.TempDir()
		targetFile := filepath.Join(gsDir, "real.json")
		if err := os.WriteFile(targetFile, []byte("precious-data"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real.json", filepath.Join(gsDir, "sym.json")); err != nil {
			t.Fatal(err)
		}

		srv, _, _ := setupTestServer(t, Options{GsDir: gsDir})
		c := dialTestRPC(t, srv.Addr())
		st, rootFH, _ := c.mountMnt(t, "/")
		if st != mnt3OK {
			t.Fatalf("MNT: %d", st)
		}
		st, gsFH, _, _ := c.nfsLookup(t, rootFH, ".gs")
		if st != nfs3OK {
			t.Fatalf("lookup .gs: %d", st)
		}
		st, symFH, symAttr, _ := c.nfsLookup(t, gsFH, "sym.json")
		if st != nfs3OK || symAttr.Type != nf3Lnk {
			t.Fatalf("lookup .gs/sym.json: st=%d attr=%+v", st, symAttr)
		}

		// CREATE(UNCHECKED, size=0) over an existing symlink inside .gs must
		// return NFS3ERR_INVAL and must NOT follow or truncate real.json!
		st, _, _, _, _ = c.nfsCreate(t, gsFH, "sym.json", createUnchecked, sattr3{SizeSet: true, Size: 0}, [8]byte{})
		if st != nfs3ErrInval {
			t.Fatalf("CREATE(UNCHECKED, size=0) over .gs symlink: got %d, want INVAL(%d)", st, nfs3ErrInval)
		}
		// CREATE(UNCHECKED, no size) over symlink must also return INVAL.
		st, _, _, _, _ = c.nfsCreate(t, gsFH, "sym.json", createUnchecked, sattr3{}, [8]byte{})
		if st != nfs3ErrInval {
			t.Fatalf("CREATE(UNCHECKED) over .gs symlink: got %d, want INVAL(%d)", st, nfs3ErrInval)
		}
		// Target file must remain completely untouched.
		got, err := os.ReadFile(targetFile)
		if err != nil || string(got) != "precious-data" {
			t.Fatalf("symlink target was modified/truncated: got %q err=%v", string(got), err)
		}
		// Original symlink handle must remain valid and still be a symlink.
		st, afterSym := c.nfsGetAttr(t, symFH)
		if st != nfs3OK || afterSym.Type != nf3Lnk {
			t.Fatalf("symlink handle corrupted after rejected CREATE: st=%d attr=%+v", st, afterSym)
		}

		// CREATE(UNCHECKED) with Size > MaxInt64 returns FBIG without creating any file.
		st, _, _, _, _ = c.nfsCreate(t, gsFH, "too-big.bin", createUnchecked, sattr3{SizeSet: true, Size: math.MaxInt64 + 1}, [8]byte{})
		if st != nfs3ErrFBig {
			t.Fatalf("gs CREATE > MaxInt64: got %d, want FBIG", st)
		}
		if _, err := os.Lstat(filepath.Join(gsDir, "too-big.bin")); !os.IsNotExist(err) {
			t.Fatalf("gs CREATE FBIG left file on disk: err=%v", err)
		}
		st, _, _, _, _ = c.nfsCreate(t, rootFH, "too-big-repo.bin", createUnchecked, sattr3{SizeSet: true, Size: math.MaxInt64 + 1}, [8]byte{})
		if st != nfs3ErrFBig {
			t.Fatalf("repo CREATE > MaxInt64: got %d, want FBIG", st)
		}
		if st, _, _, _ = c.nfsLookup(t, rootFH, "too-big-repo.bin"); st != nfs3ErrNoent {
			t.Fatalf("repo CREATE FBIG left file behind: lookup=%d", st)
		}

		// Truncating an existing .gs file via CREATE(UNCHECKED, size=0) clears past mtimeSet and bumps ctime.
		st, realFH, _, _ := c.nfsLookup(t, gsFH, "real.json")
		if st != nfs3OK {
			t.Fatalf("lookup .gs/real.json: %d", st)
		}
		past := time.Unix(1600000000, 0).UTC()
		st, _, pastFA := c.nfsSetAttr(t, realFH, sattr3{MtimeHow: timeSetToClientTime, Mtime: timeToNFS(past)}, nil)
		if st != nfs3OK || pastFA.Mtime != timeToNFS(past) {
			t.Fatalf("setattr past mtime on .gs/real.json: st=%d attr=%+v", st, pastFA)
		}
		st, _, truncFA, _, _ := c.nfsCreate(t, gsFH, "real.json", createUnchecked, sattr3{SizeSet: true, Size: 0}, [8]byte{})
		if st != nfs3OK || truncFA.Size != 0 {
			t.Fatalf("truncate .gs/real.json via CREATE: st=%d attr=%+v", st, truncFA)
		}
		if !nfsToTime(truncFA.Ctime).After(nfsToTime(pastFA.Ctime)) {
			t.Fatalf("expected ctime bump on .gs CREATE truncate: before=%+v after=%+v", pastFA.Ctime, truncFA.Ctime)
		}
		if truncFA.Mtime == timeToNFS(past) {
			t.Fatalf("expected past mtimeSet to be cleared on .gs CREATE truncate, still %+v", truncFA.Mtime)
		}
	})

	t.Run("InvalidateRepoNoABAEviction", func(t *testing.T) {
		ht := newHandleTable(false, time.Now().UTC())
		h1 := ht.ensureRepo("/race.txt", lazyfs.KindFile)
		h1Bytes := ht.encode(h1)

		var h2 fhSnapshot
		var h2Bytes []byte
		ht.invalidateRepo([]string{"/race.txt"}, func(p string) (lazyfs.Kind, bool) {
			// Simulate concurrent unlink + recreate while invalidateRepo's
			// statFn runs outside ht.mu: old handle H1 is evicted and brand-new
			// handle H2 is created at the same path before statFn returns !exists.
			ht.evictRepo(p)
			h2 = ht.ensureRepo(p, lazyfs.KindFile)
			h2Bytes = ht.encode(h2)
			return 0, false
		})

		if h1.id == h2.id && h1.gen == h2.gen {
			t.Fatalf("expected distinct handle for recreated path: h1=%+v h2=%+v", h1, h2)
		}
		if _, ok := ht.resolve(h1Bytes); ok {
			t.Fatal("stale H1 should remain evicted")
		}
		resolved, ok := ht.resolve(h2Bytes)
		if !ok || resolved.id != h2.id || resolved.gen != h2.gen {
			t.Fatalf("ABA bug: newly recreated handle H2 was erroneously evicted (ok=%v resolved=%+v)", ok, resolved)
		}
	})

	t.Run("ReaddirPlusSmallDircountHint", func(t *testing.T) {
		srv, _, _ := setupTestServer(t, Options{})
		c := dialTestRPC(t, srv.Addr())
		st, rootFH, _ := c.mountMnt(t, "/")
		if st != mnt3OK {
			t.Fatalf("MNT: %d", st)
		}

		// Tiny dircount (8 bytes, smaller than any single dir entry's 28+ bytes)
		// with ample maxcount (512 bytes) MUST return at least 1 entry per RFC 1813 §3.3.17.
		st, _, page, _, _ := c.nfsReaddirPlus(t, rootFH, 0, [8]byte{}, 8, 512)
		if st != nfs3OK {
			t.Fatalf("READDIRPLUS with small dircount=8 maxcount=512: got %d, want NFS3_OK", st)
		}
		if len(page) != 1 {
			t.Fatalf("expected exactly 1 entry with tiny dircount hint, got %d", len(page))
		}
		// maxcount too small for even 1 entry still returns NFS3ERR_TOOSMALL.
		st, _, _, _, _ = c.nfsReaddirPlus(t, rootFH, 0, [8]byte{}, 4096, 120)
		if st != nfs3ErrTooSmall {
			t.Fatalf("READDIRPLUS with tiny maxcount=120: got %d, want TOOSMALL", st)
		}
	})

	t.Run("RootListingDeduplicatesGs", func(t *testing.T) {
		gsDir := t.TempDir()
		srv, _, _ := setupTestServer(t, Options{GsDir: gsDir})
		rootSnap, _ := srv.handles.getByID(rootHandleID)
		rootFA, _, st := srv.statSnapshot(rootSnap)
		if st != nfs3OK {
			t.Fatalf("stat root: %d", st)
		}

		// Simulate a repoEntries list that contains a ".gs" entry alongside normal files.
		synthetic := []lazyfs.DirEntry{
			{Name: ".gs", Attr: lazyfs.Attr{Kind: lazyfs.KindDir, Mode: lazyfs.ModeDir}},
			{Name: "a.txt", Attr: lazyfs.Attr{Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 5}},
		}
		entries := srv.buildRepoDirEntries(rootSnap, rootFA, rootSnap, rootFA, synthetic)
		gsCount := 0
		for _, e := range entries {
			if e.name == gsName {
				gsCount++
				if e.snap.kind != handleGs || e.snap.id != gsHandleID {
					t.Fatalf("expected passthrough .gs handle, got %+v", e.snap)
				}
			}
		}
		if gsCount != 1 {
			t.Fatalf("expected exactly 1 .gs entry in root listing, got %d (%+v)", gsCount, entries)
		}
	})

	t.Run("SetAttrServerTimeMonotonic", func(t *testing.T) {
		srv, _, _ := setupTestServer(t, Options{})
		c := dialTestRPC(t, srv.Addr())
		st, rootFH, _ := c.mountMnt(t, "/")
		if st != mnt3OK {
			t.Fatalf("MNT: %d", st)
		}
		st, helloFH, _, _ := c.nfsLookup(t, rootFH, "hello.txt")
		if st != nfs3OK {
			t.Fatalf("lookup hello.txt: %d", st)
		}
		// Advance handleTable lastBump slightly ahead of wall clock.
		srv.handles.mu.Lock()
		srv.handles.lastBump = time.Now().UTC().Add(5 * time.Second)
		srv.handles.mu.Unlock()

		srv.Invalidate("/hello.txt")
		st, before := c.nfsGetAttr(t, helloFH)
		if st != nfs3OK {
			t.Fatalf("getattr before: %d", st)
		}
		st, _, after := c.nfsSetAttr(t, helloFH, sattr3{MtimeHow: timeSetToServerTime}, nil)
		if st != nfs3OK {
			t.Fatalf("setattr server time: %d", st)
		}
		if !nfsToTime(after.Mtime).After(nfsToTime(before.Mtime)) {
			t.Fatalf("SET_TO_SERVER_TIME stepped backward/stalled: before=%+v after=%+v", before.Mtime, after.Mtime)
		}
	})
}

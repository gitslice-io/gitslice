//go:build linux || darwin

package mountd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// countOpenFDs returns the number of currently open file descriptors in this
// process by reading directory names from /dev/fd (macOS) or /proc/self/fd
// (Linux) without calling lstat on transiently closing descriptors.
func countOpenFDs(t *testing.T) int {
	t.Helper()
	dir := "/proc/self/fd"
	if runtime.GOOS == "darwin" {
		dir = "/dev/fd"
	}
	f, err := os.Open(dir)
	if err != nil {
		t.Fatalf("cannot open %s: %v", dir, err)
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	if err != nil {
		t.Fatalf("cannot read %s: %v", dir, err)
	}
	// Subtract 1 for the directory handle f itself.
	return len(names) - 1
}

func waitForFDCount(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := countOpenFDs(t)
		if got <= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("leaked file descriptors: open FDs = %d, baseline = %d", got, want)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

type exportedFD struct {
	fd    int
	dev   uint64
	ino   uint64
	valid bool
}

func snapshotFD(fd int) exportedFD {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return exportedFD{fd: fd}
	}
	return exportedFD{fd: fd, dev: uint64(st.Dev), ino: uint64(st.Ino), valid: true}
}

func assertExportedFDClosed(t *testing.T, orig exportedFD) {
	t.Helper()
	_, err := unix.FcntlInt(uintptr(orig.fd), unix.F_GETFD, 0)
	if errors.Is(err, syscall.EBADF) {
		return
	}
	if err != nil {
		t.Fatalf("F_GETFD(%d): unexpected err=%v", orig.fd, err)
	}
	// In single-process tests, the kernel may immediately reuse a closed FD
	// number for another goroutine's socket/file. Compare (dev, ino) to verify
	// the original exported FD is not still open.
	if orig.valid {
		var st unix.Stat_t
		if statErr := unix.Fstat(orig.fd, &st); errors.Is(statErr, syscall.EBADF) {
			return
		} else if statErr == nil && (uint64(st.Dev) != orig.dev || uint64(st.Ino) != orig.ino) {
			return
		}
	}
	t.Fatalf("expected exported fd %d to be closed (EBADF), got still open on same file", orig.fd)
}

func assertFDCloseOnExec(t *testing.T, fd int) {
	t.Helper()
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	if err != nil {
		t.Fatalf("F_GETFD(%d): %v", fd, err)
	}
	if flags&unix.FD_CLOEXEC == 0 {
		t.Fatalf("fd %d does not have FD_CLOEXEC set (flags=%#x)", fd, flags)
	}
}

// mockMountHandle simulates a live mount backed by a real OS pipe read-end FD.
type mockMountHandle struct {
	id         string
	mu         sync.Mutex
	readFD     int
	paused     bool
	unmounted  bool
	detached   bool
	rolledBack int
	done       chan struct{}
	closeOnce  sync.Once
	state      []byte
}

func newMockMountHandle(id string, readFD int, state []byte) *mockMountHandle {
	return &mockMountHandle{
		id:     id,
		readFD: readFD,
		done:   make(chan struct{}),
		state:  state,
	}
}

func (h *mockMountHandle) unmount() {
	h.mu.Lock()
	h.unmounted = true
	fd := h.readFD
	h.readFD = -1
	h.mu.Unlock()
	if fd >= 0 {
		_ = syscall.Close(fd)
	}
	h.closeOnce.Do(func() { close(h.done) })
}

func (h *mockMountHandle) detach() {
	h.mu.Lock()
	h.detached = true
	fd := h.readFD
	h.readFD = -1
	h.mu.Unlock()
	if fd >= 0 {
		_ = syscall.Close(fd)
	}
	h.closeOnce.Do(func() { close(h.done) })
}

func (h *mockMountHandle) wait() {
	<-h.done
}

func (h *mockMountHandle) readBytes(n int) ([]byte, error) {
	h.mu.Lock()
	fd := h.readFD
	h.mu.Unlock()
	if fd < 0 {
		return nil, syscall.EBADF
	}
	buf := make([]byte, n)
	got := 0
	for got < n {
		k, err := syscall.Read(fd, buf[got:])
		if err != nil {
			return nil, err
		}
		if k == 0 {
			return buf[:got], io.EOF
		}
		got += k
	}
	return buf, nil
}

type mockTakeoverProvider struct {
	mu              sync.Mutex
	handles         map[*AttachedWorkspace]*mockMountHandle
	adoptedByID     map[string]*mockMountHandle
	adoptedMetaByID map[string]TakeoverWorkspaceMeta
	failExportID    string
	failExportErr   error
	failAdoptID     string
	failAdoptErr    error
	onExport        func(id string)
	onRollback      func(id string)
	onRelease       func(id string)
	exportedFDs     []exportedFD
	releasedCount   atomic.Int32
	rollbackCount   atomic.Int32
	unmountedCount  atomic.Int32
}

func newMockTakeoverProvider() *mockTakeoverProvider {
	return &mockTakeoverProvider{
		handles:         map[*AttachedWorkspace]*mockMountHandle{},
		adoptedByID:     map[string]*mockMountHandle{},
		adoptedMetaByID: map[string]TakeoverWorkspaceMeta{},
	}
}

func (p *mockTakeoverProvider) attachWithPipe(t *testing.T, id string, state []byte) (attach func(context.Context, Record, bool, func(string, ...any)) (*AttachedWorkspace, error), writeEnd *os.File, getHandle func() *mockMountHandle) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	readFD, err := DupFDCloseOnExec(int(r.Fd()))
	_ = r.Close()
	if err != nil {
		_ = w.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })

	var created *mockMountHandle
	attach = func(ctx context.Context, rec Record, debug bool, logf func(string, ...any)) (*AttachedWorkspace, error) {
		h := newMockMountHandle(rec.ID, readFD, state)
		created = h
		ws := &AttachedWorkspace{
			rec:       rec,
			mountedAt: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
			onUnmount: func() {
				p.unmountedCount.Add(1)
				h.unmount()
			},
			onWait: h.wait,
		}
		p.mu.Lock()
		p.handles[ws] = h
		p.mu.Unlock()
		return ws, nil
	}
	return attach, w, func() *mockMountHandle { return created }
}

func (p *mockTakeoverProvider) Export(w *AttachedWorkspace) (TakeoverExport, error) {
	if p.onExport != nil {
		p.onExport(w.rec.ID)
	}
	if p.failExportID != "" && w.rec.ID == p.failExportID {
		err := p.failExportErr
		if err == nil {
			err = ErrTakeoverUnsupported
		}
		return TakeoverExport{FD: -1}, err
	}
	p.mu.Lock()
	h := p.handles[w]
	p.mu.Unlock()
	if h == nil {
		return TakeoverExport{FD: -1}, fmt.Errorf("missing mock handle for %s", w.rec.ID)
	}
	h.mu.Lock()
	h.paused = true
	fd := h.readFD
	state := append([]byte(nil), h.state...)
	h.mu.Unlock()
	dupFD, err := DupFDCloseOnExec(fd)
	if err != nil {
		return TakeoverExport{FD: -1}, err
	}
	p.mu.Lock()
	p.exportedFDs = append(p.exportedFDs, snapshotFD(dupFD))
	p.mu.Unlock()
	return TakeoverExport{
		FD:      dupFD,
		HasFD:   true,
		Backend: "fuse",
		State:   state,
	}, nil
}

func (p *mockTakeoverProvider) RollbackExport(w *AttachedWorkspace) error {
	p.rollbackCount.Add(1)
	if p.onRollback != nil {
		p.onRollback(w.rec.ID)
	}
	p.mu.Lock()
	h := p.handles[w]
	p.mu.Unlock()
	if h != nil {
		h.mu.Lock()
		h.paused = false
		h.rolledBack++
		h.mu.Unlock()
	}
	return nil
}

func (p *mockTakeoverProvider) ReleaseAfterTakeover(w *AttachedWorkspace) {
	p.releasedCount.Add(1)
	if p.onRelease != nil {
		p.onRelease(w.rec.ID)
	}
	p.mu.Lock()
	h := p.handles[w]
	p.mu.Unlock()
	if h != nil {
		h.detach()
	}
}

func (p *mockTakeoverProvider) Adopt(ctx context.Context, env Env, meta TakeoverWorkspaceMeta, fd int, logf func(string, ...any)) (*AttachedWorkspace, error) {
	if p.failAdoptID != "" && meta.Record.ID == p.failAdoptID {
		err := p.failAdoptErr
		if err == nil {
			err = errors.New("simulated adopt failure")
		}
		return nil, err
	}
	dupFD, err := DupFDCloseOnExec(fd)
	if err != nil {
		return nil, err
	}
	h := newMockMountHandle(meta.Record.ID, dupFD, meta.BackendState)
	ws := &AttachedWorkspace{
		env:       env,
		ctx:       ctx,
		rec:       meta.Record,
		mountedAt: meta.MountedAt,
		logf:      logf,
		onUnmount: func() {
			p.unmountedCount.Add(1)
			h.unmount()
		},
		onWait: h.wait,
	}
	p.mu.Lock()
	p.handles[ws] = h
	p.adoptedByID[meta.Record.ID] = h
	p.adoptedMetaByID[meta.Record.ID] = meta
	p.mu.Unlock()
	return ws, nil
}

func waitForSupervisorReady(t *testing.T, socket string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := CallSupervisor(socket, SupervisorRequest{Op: "ping"}); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("supervisor at %s did not become reachable", socket)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTakeoverFramingSocketpairAndFDPassing(t *testing.T) {
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	fA := os.NewFile(uintptr(pair[0]), "sockpair-a")
	fB := os.NewFile(uintptr(pair[1]), "sockpair-b")
	connA, err := net.FileConn(fA)
	_ = fA.Close()
	if err != nil {
		_ = fB.Close()
		t.Fatal(err)
	}
	defer connA.Close()
	connB, err := net.FileConn(fB)
	_ = fB.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer connB.Close()
	uA := connA.(*net.UnixConn)
	uB := connB.(*net.UnixConn)

	p1r, p1w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer p1r.Close()
	defer p1w.Close()
	p2r, p2w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer p2r.Close()
	defer p2w.Close()

	largePayload := bytes.Repeat([]byte("takeover-state-"), 20000) // ~300 KiB
	errCh := make(chan error, 1)
	go func() {
		if err := writeTakeoverFrame(uA, []byte(`{"header":true}`), nil); err != nil {
			errCh <- err
			return
		}
		if err := writeTakeoverFrame(uA, []byte(`{"ws":1}`), []int{int(p1r.Fd())}); err != nil {
			errCh <- err
			return
		}
		if err := writeTakeoverFrame(uA, largePayload, []int{int(p2r.Fd())}); err != nil {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	// Frame 0: 0 FDs
	p0, fds0, err := readTakeoverFrame(uB)
	if err != nil || string(p0) != `{"header":true}` || len(fds0) != 0 {
		t.Fatalf("frame 0 = %q fds=%v err=%v", p0, fds0, err)
	}

	// Frame 1: small payload + pipe 1 read end
	p1, fds1, err := readTakeoverFrame(uB)
	if err != nil || string(p1) != `{"ws":1}` || len(fds1) != 1 {
		closeFDs(fds1)
		t.Fatalf("frame 1 = %q fds=%v err=%v", p1, fds1, err)
	}
	defer closeFDs(fds1)
	assertFDCloseOnExec(t, fds1[0])

	// Frame 2: large payload + pipe 2 read end
	p2, fds2, err := readTakeoverFrame(uB)
	if err != nil || !bytes.Equal(p2, largePayload) || len(fds2) != 1 {
		closeFDs(fds2)
		t.Fatalf("frame 2 len=%d fds=%v err=%v", len(p2), fds2, err)
	}
	defer closeFDs(fds2)
	assertFDCloseOnExec(t, fds2[0])

	if err := <-errCh; err != nil {
		t.Fatalf("sender error: %v", err)
	}

	// Verify transferred FDs are live kernel handles to p1w and p2w.
	if _, err := p1w.Write([]byte("alpha")); err != nil {
		t.Fatal(err)
	}
	if _, err := p2w.Write([]byte("bravo")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if n, err := syscall.Read(fds1[0], buf); err != nil || string(buf[:n]) != "alpha" {
		t.Fatalf("read from transferred fd1 = %q err=%v", buf[:n], err)
	}
	if n, err := syscall.Read(fds2[0], buf); err != nil || string(buf[:n]) != "bravo" {
		t.Fatalf("read from transferred fd2 = %q err=%v", buf[:n], err)
	}

	// Verify truncated payload after FD arrival closes received FD (no leak).
	baseFDs := countOpenFDs(t)
	var badHdr [4]byte
	badHdr[3] = 32 // promise 32 bytes, then close after sending 4 bytes + FD
	if _, _, err := uA.WriteMsgUnix(badHdr[:], syscall.UnixRights(int(p1r.Fd())), nil); err != nil {
		t.Fatal(err)
	}
	_, _ = uA.Write([]byte("short"))
	_ = uA.Close()
	if _, leakFDs, err := readTakeoverFrame(uB); err == nil || len(leakFDs) != 0 {
		closeFDs(leakFDs)
		t.Fatalf("expected error on truncated payload, got fds=%v err=%v", leakFDs, err)
	}
	waitForFDCount(t, baseFDs)
}

func TestSupervisorTakeoverHappyPathMultiWorkspace(t *testing.T) {
	mountsRoot := t.TempDir()
	runDir := shortTempDir(t, "gsrun-")
	env := Env{MountsRoot: mountsRoot, RuntimeDir: runDir}
	socket := SupervisorSocket(runDir, mountsRoot)

	ids := []string{"0000000000000001", "0000000000000002", "0000000000000003"}
	oldProv := newMockTakeoverProvider()
	newProv := newMockTakeoverProvider()

	pipes := map[string]*os.File{}
	attaches := map[string]func(context.Context, Record, bool, func(string, ...any)) (*AttachedWorkspace, error){}
	for i, id := range ids {
		rec := Record{
			ID:         id,
			Account:    "acme",
			Slice:      fmt.Sprintf("app-%d", i+1),
			MountPath:  filepath.Join(t.TempDir(), fmt.Sprintf("mnt-%d", i+1)),
			BaseCommit: fmt.Sprintf("commit-%d", i+1),
			Files:      10 + i,
		}
		if err := WriteRecord(mountsRoot, rec); err != nil {
			t.Fatal(err)
		}
		stateJSON := []byte(fmt.Sprintf(`{"next_ino":%d,"gen":%d}`, 100+i, i+1))
		fn, wEnd, _ := oldProv.attachWithPipe(t, id, stateJSON)
		pipes[id] = wEnd
		attaches[id] = fn
	}

	ctxOld, cancelOld := context.WithCancel(context.Background())
	defer cancelOld()
	oldErrCh := make(chan error, 1)
	go func() {
		oldErrCh <- env.RunSupervisorWithOptions(ctxOld, SupervisorOptions{
			TakeoverProvider: oldProv,
			AttachFunc: func(ctx context.Context, rec Record, debug bool, logf func(string, ...any)) (*AttachedWorkspace, error) {
				return attaches[rec.ID](ctx, rec, debug, logf)
			},
			LogOut: io.Discard,
		})
	}()
	waitForSupervisorReady(t, socket)

	for _, id := range ids {
		if _, err := CallSupervisor(socket, SupervisorRequest{Op: "attach", ID: id}); err != nil {
			t.Fatalf("attach %s failed: %v", id, err)
		}
	}
	listBefore, err := CallSupervisor(socket, SupervisorRequest{Op: "list"})
	if err != nil || len(listBefore.Workspaces) != 3 {
		t.Fatalf("list before takeover = %+v err=%v", listBefore, err)
	}
	for _, id := range ids {
		if _, err := CallDaemon(runDir, id, ControlRequest{Op: "status"}); err != nil {
			t.Fatalf("status before takeover for %s: %v", id, err)
		}
	}

	// Capture open FD count before takeover (after old supervisor + 3 workspaces are steady).
	baselineFDs := countOpenFDs(t)

	// Start replacement supervisor in takeover mode.
	ctxNew, cancelNew := context.WithCancel(context.Background())
	defer cancelNew()
	newReady := make(chan *Supervisor, 1)
	newErrCh := make(chan error, 1)
	go func() {
		newErrCh <- env.RunSupervisorWithOptions(ctxNew, SupervisorOptions{
			Takeover:         true,
			TakeoverProvider: newProv,
			LogOut:           io.Discard,
			OnReady: func(s *Supervisor) {
				newReady <- s
			},
		})
	}()

	select {
	case <-newReady:
	case err := <-newErrCh:
		t.Fatalf("new supervisor exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for replacement supervisor")
	}

	// Old supervisor must exit cleanly without unmounting any workspace.
	select {
	case err := <-oldErrCh:
		if err != nil {
			t.Fatalf("old supervisor returned error after takeover: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("old supervisor did not exit after takeover")
	}

	if got := oldProv.unmountedCount.Load(); got != 0 {
		t.Fatalf("old supervisor called Unmount %d times during takeover, want 0", got)
	}
	if got := oldProv.releasedCount.Load(); got != 3 {
		t.Fatalf("old supervisor released %d workspaces, want 3", got)
	}
	for _, fd := range oldProv.exportedFDs {
		assertExportedFDClosed(t, fd)
	}

	// New supervisor serves all 3 workspaces on the same supervisor & control sockets.
	listAfter, err := CallSupervisor(socket, SupervisorRequest{Op: "list"})
	if err != nil || strings.Join(listAfter.Workspaces, ",") != strings.Join(ids, ",") {
		t.Fatalf("list after takeover = %+v err=%v, want %v", listAfter, err, ids)
	}

	// Verify metadata, control socket responsiveness, and live FD data path for all 3 workspaces.
	for i, id := range ids {
		rep, err := CallDaemon(runDir, id, ControlRequest{Op: "status"})
		if err != nil {
			t.Fatalf("status after takeover for %s: %v", id, err)
		}
		if rep.MountedAt != "2026-12-03T10:00:00Z" {
			t.Fatalf("workspace %s MountedAt = %q, want 2026-12-03T10:00:00Z", id, rep.MountedAt)
		}

		newProv.mu.Lock()
		h := newProv.adoptedByID[id]
		meta := newProv.adoptedMetaByID[id]
		newProv.mu.Unlock()
		if h == nil {
			t.Fatalf("new supervisor did not adopt workspace %s", id)
		}
		wantCommit := fmt.Sprintf("commit-%d", i+1)
		if meta.BaseCommit != wantCommit || meta.Backend != "fuse" || !meta.HasFD {
			t.Fatalf("workspace %s meta = %+v, want commit=%s backend=fuse hasFD=true", id, meta, wantCommit)
		}
		wantState := fmt.Sprintf(`{"next_ino":%d,"gen":%d}`, 100+i, i+1)
		if string(meta.BackendState) != wantState {
			t.Fatalf("workspace %s state = %q, want %q", id, string(meta.BackendState), wantState)
		}

		msg := fmt.Sprintf("live-fuse-frame-%d", i+1)
		if _, err := pipes[id].Write([]byte(msg)); err != nil {
			t.Fatalf("write to pipe %s: %v", id, err)
		}
		got, err := h.readBytes(len(msg))
		if err != nil || string(got) != msg {
			t.Fatalf("adopted FD read for %s = %q err=%v, want %q", id, string(got), err, msg)
		}
	}

	// Verify zero FD leaks while new supervisor holds the exact same 3 mounts.
	waitForFDCount(t, baselineFDs)

	// Shut down new supervisor cleanly; all 3 mounts should now be unmounted.
	cancelNew()
	select {
	case err := <-newErrCh:
		if err != nil {
			t.Fatalf("new supervisor shutdown error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("new supervisor did not exit on cancel")
	}
	if got := newProv.unmountedCount.Load(); got != 3 {
		t.Fatalf("new supervisor unmounted %d workspaces on shutdown, want 3", got)
	}
	// Verify no leftover temp socket files in runDir.
	entries, err := os.ReadDir(runDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "gs-t-") {
			t.Fatalf("leftover temp socket %q in runtime dir", e.Name())
		}
	}
}

func TestSupervisorTakeoverChainedThreeSupervisors(t *testing.T) {
	mountsRoot := t.TempDir()
	runDir := shortTempDir(t, "gsrun-")
	env := Env{MountsRoot: mountsRoot, RuntimeDir: runDir}
	socket := SupervisorSocket(runDir, mountsRoot)

	id := "aaaaaaaaaaaaaaaa"
	if err := WriteRecord(mountsRoot, Record{
		ID:         id,
		Account:    "acme",
		Slice:      "chain",
		MountPath:  filepath.Join(t.TempDir(), "mnt"),
		BaseCommit: "commit-chain",
	}); err != nil {
		t.Fatal(err)
	}

	p1 := newMockTakeoverProvider()
	p2 := newMockTakeoverProvider()
	p3 := newMockTakeoverProvider()
	attachFn, writeEnd, _ := p1.attachWithPipe(t, id, []byte(`{"gen":7}`))

	// Supervisor 1
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	err1 := make(chan error, 1)
	go func() {
		err1 <- env.RunSupervisorWithOptions(ctx1, SupervisorOptions{
			TakeoverProvider: p1,
			AttachFunc:       attachFn,
			LogOut:           io.Discard,
		})
	}()
	waitForSupervisorReady(t, socket)
	if _, err := CallSupervisor(socket, SupervisorRequest{Op: "attach", ID: id}); err != nil {
		t.Fatalf("attach on sup1: %v", err)
	}

	// Supervisor 2 takes over from Supervisor 1
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	ready2 := make(chan *Supervisor, 1)
	err2 := make(chan error, 1)
	go func() {
		err2 <- env.RunSupervisorWithOptions(ctx2, SupervisorOptions{
			Takeover:         true,
			TakeoverProvider: p2,
			LogOut:           io.Discard,
			OnReady:          func(s *Supervisor) { ready2 <- s },
		})
	}()
	select {
	case <-ready2:
	case e := <-err2:
		t.Fatalf("sup2 failed: %v", e)
	case <-time.After(5 * time.Second):
		t.Fatal("sup2 timed out")
	}
	if e := <-err1; e != nil {
		t.Fatalf("sup1 exit error: %v", e)
	}

	// Supervisor 3 takes over from Supervisor 2
	ctx3, cancel3 := context.WithCancel(context.Background())
	defer cancel3()
	ready3 := make(chan *Supervisor, 1)
	err3 := make(chan error, 1)
	go func() {
		err3 <- env.RunSupervisorWithOptions(ctx3, SupervisorOptions{
			Takeover:         true,
			TakeoverProvider: p3,
			LogOut:           io.Discard,
			OnReady:          func(s *Supervisor) { ready3 <- s },
		})
	}()
	select {
	case <-ready3:
	case e := <-err3:
		t.Fatalf("sup3 failed: %v", e)
	case <-time.After(5 * time.Second):
		t.Fatal("sup3 timed out")
	}
	if e := <-err2; e != nil {
		t.Fatalf("sup2 exit error: %v", e)
	}

	if p1.unmountedCount.Load() != 0 || p2.unmountedCount.Load() != 0 {
		t.Fatalf("unexpected unmounts during chained takeover: p1=%d p2=%d", p1.unmountedCount.Load(), p2.unmountedCount.Load())
	}
	if _, err := CallDaemon(runDir, id, ControlRequest{Op: "status"}); err != nil {
		t.Fatalf("control socket broken after chained takeover: %v", err)
	}
	if _, err := writeEnd.Write([]byte("hop-3-ok")); err != nil {
		t.Fatal(err)
	}
	p3.mu.Lock()
	h3 := p3.adoptedByID[id]
	p3.mu.Unlock()
	if got, err := h3.readBytes(8); err != nil || string(got) != "hop-3-ok" {
		t.Fatalf("sup3 FD read = %q err=%v, want hop-3-ok", got, err)
	}

	cancel3()
	if e := <-err3; e != nil {
		t.Fatalf("sup3 shutdown error: %v", e)
	}
}

func TestSupervisorTakeoverZeroWorkspaces(t *testing.T) {
	mountsRoot := t.TempDir()
	runDir := shortTempDir(t, "gsrun-")
	env := Env{MountsRoot: mountsRoot, RuntimeDir: runDir}
	socket := SupervisorSocket(runDir, mountsRoot)

	ctxOld, cancelOld := context.WithCancel(context.Background())
	defer cancelOld()
	oldErrCh := make(chan error, 1)
	go func() {
		oldErrCh <- env.RunSupervisorWithOptions(ctxOld, SupervisorOptions{LogOut: io.Discard})
	}()
	waitForSupervisorReady(t, socket)

	ctxNew, cancelNew := context.WithCancel(context.Background())
	defer cancelNew()
	ready := make(chan *Supervisor, 1)
	newErrCh := make(chan error, 1)
	go func() {
		newErrCh <- env.RunSupervisorWithOptions(ctxNew, SupervisorOptions{
			Takeover: true,
			LogOut:   io.Discard,
			OnReady:  func(s *Supervisor) { ready <- s },
		})
	}()
	select {
	case <-ready:
	case err := <-newErrCh:
		t.Fatalf("new supervisor failed on 0-workspace takeover: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for 0-workspace takeover")
	}
	if err := <-oldErrCh; err != nil {
		t.Fatalf("old supervisor error: %v", err)
	}
	rep, err := CallSupervisor(socket, SupervisorRequest{Op: "list"})
	if err != nil || len(rep.Workspaces) != 0 {
		t.Fatalf("list after 0-workspace takeover = %+v err=%v", rep, err)
	}
	cancelNew()
	if err := <-newErrCh; err != nil {
		t.Fatalf("new supervisor shutdown error: %v", err)
	}
}

func TestSupervisorTakeoverRollbackWhenExportFails(t *testing.T) {
	mountsRoot := t.TempDir()
	runDir := shortTempDir(t, "gsrun-")
	env := Env{MountsRoot: mountsRoot, RuntimeDir: runDir}
	socket := SupervisorSocket(runDir, mountsRoot)

	id1, id2 := "1111111111111111", "2222222222222222"
	for _, id := range []string{id1, id2} {
		if err := WriteRecord(mountsRoot, Record{ID: id, Account: "acme", Slice: "s", MountPath: filepath.Join(t.TempDir(), id)}); err != nil {
			t.Fatal(err)
		}
	}

	oldProv := newMockTakeoverProvider()
	oldProv.failExportID = id2
	oldProv.failExportErr = ErrTakeoverUnsupported
	a1, w1, getH1 := oldProv.attachWithPipe(t, id1, []byte(`{}`))
	a2, w2, getH2 := oldProv.attachWithPipe(t, id2, []byte(`{}`))

	ctxOld, cancelOld := context.WithCancel(context.Background())
	defer cancelOld()
	oldErrCh := make(chan error, 1)
	go func() {
		oldErrCh <- env.RunSupervisorWithOptions(ctxOld, SupervisorOptions{
			TakeoverProvider: oldProv,
			AttachFunc: func(ctx context.Context, rec Record, debug bool, logf func(string, ...any)) (*AttachedWorkspace, error) {
				if rec.ID == id1 {
					return a1(ctx, rec, debug, logf)
				}
				return a2(ctx, rec, debug, logf)
			},
			LogOut: io.Discard,
		})
	}()
	waitForSupervisorReady(t, socket)
	for _, id := range []string{id1, id2} {
		if _, err := CallSupervisor(socket, SupervisorRequest{Op: "attach", ID: id}); err != nil {
			t.Fatalf("attach %s: %v", id, err)
		}
	}

	baselineFDs := countOpenFDs(t)

	err := env.RunSupervisorWithOptions(context.Background(), SupervisorOptions{
		Takeover:         true,
		TakeoverProvider: newMockTakeoverProvider(),
		LogOut:           io.Discard,
	})
	if err == nil {
		t.Fatal("expected takeover to fail when export of id2 fails")
	}
	var mErr *Error
	if !errors.As(err, &mErr) || mErr.Code != "takeover_unsupported" {
		t.Fatalf("expected takeover_unsupported error, got %v", err)
	}

	// id1 must have been rolled back, no workspace unmounted, and exported dup FD closed.
	if oldProv.rollbackCount.Load() != 1 {
		t.Fatalf("rollback count = %d, want 1", oldProv.rollbackCount.Load())
	}
	if oldProv.unmountedCount.Load() != 0 {
		t.Fatalf("unmounted count = %d, want 0", oldProv.unmountedCount.Load())
	}
	for _, fd := range oldProv.exportedFDs {
		assertExportedFDClosed(t, fd)
	}
	waitForFDCount(t, baselineFDs)

	// Old supervisor must still be alive and serving both workspaces & their FDs.
	listRep, err := CallSupervisor(socket, SupervisorRequest{Op: "list"})
	if err != nil || len(listRep.Workspaces) != 2 {
		t.Fatalf("old supervisor list after rollback = %+v err=%v", listRep, err)
	}
	for _, id := range []string{id1, id2} {
		if _, err := CallDaemon(runDir, id, ControlRequest{Op: "status"}); err != nil {
			t.Fatalf("control socket for %s broken after export rollback: %v", id, err)
		}
	}
	_, _ = w1.Write([]byte("still-1"))
	_, _ = w2.Write([]byte("still-2"))
	if got, err := getH1().readBytes(7); err != nil || string(got) != "still-1" {
		t.Fatalf("h1 read after rollback = %q err=%v", got, err)
	}
	if got, err := getH2().readBytes(7); err != nil || string(got) != "still-2" {
		t.Fatalf("h2 read after rollback = %q err=%v", got, err)
	}

	cancelOld()
	if err := <-oldErrCh; err != nil {
		t.Fatalf("old supervisor shutdown error: %v", err)
	}
}

func TestSupervisorTakeoverRollbackWhenAdoptFails(t *testing.T) {
	mountsRoot := t.TempDir()
	runDir := shortTempDir(t, "gsrun-")
	env := Env{MountsRoot: mountsRoot, RuntimeDir: runDir}
	socket := SupervisorSocket(runDir, mountsRoot)

	id1, id2 := "3333333333333333", "4444444444444444"
	for _, id := range []string{id1, id2} {
		if err := WriteRecord(mountsRoot, Record{ID: id, Account: "acme", Slice: "s", MountPath: filepath.Join(t.TempDir(), id)}); err != nil {
			t.Fatal(err)
		}
	}

	oldProv := newMockTakeoverProvider()
	newProv := newMockTakeoverProvider()
	newProv.failAdoptID = id2
	newProv.failAdoptErr = errors.New("simulated adopt boom")

	a1, w1, getH1 := oldProv.attachWithPipe(t, id1, []byte(`{}`))
	a2, w2, getH2 := oldProv.attachWithPipe(t, id2, []byte(`{}`))

	ctxOld, cancelOld := context.WithCancel(context.Background())
	defer cancelOld()
	oldErrCh := make(chan error, 1)
	go func() {
		oldErrCh <- env.RunSupervisorWithOptions(ctxOld, SupervisorOptions{
			TakeoverProvider: oldProv,
			AttachFunc: func(ctx context.Context, rec Record, debug bool, logf func(string, ...any)) (*AttachedWorkspace, error) {
				if rec.ID == id1 {
					return a1(ctx, rec, debug, logf)
				}
				return a2(ctx, rec, debug, logf)
			},
			LogOut: io.Discard,
		})
	}()
	waitForSupervisorReady(t, socket)
	for _, id := range []string{id1, id2} {
		if _, err := CallSupervisor(socket, SupervisorRequest{Op: "attach", ID: id}); err != nil {
			t.Fatalf("attach %s: %v", id, err)
		}
	}

	baselineFDs := countOpenFDs(t)

	err := env.RunSupervisorWithOptions(context.Background(), SupervisorOptions{
		Takeover:         true,
		TakeoverProvider: newProv,
		LogOut:           io.Discard,
	})
	if err == nil || !strings.Contains(err.Error(), "simulated adopt boom") {
		t.Fatalf("expected adopt failure, got %v", err)
	}

	// Wait briefly for old supervisor to finish processing NACK & rolling back.
	deadline := time.Now().Add(2 * time.Second)
	for oldProv.rollbackCount.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if oldProv.rollbackCount.Load() != 2 {
		t.Fatalf("old supervisor rollback count = %d, want 2", oldProv.rollbackCount.Load())
	}
	if oldProv.unmountedCount.Load() != 0 || newProv.unmountedCount.Load() != 0 {
		t.Fatalf("adopt failure must NEVER unmount: old=%d new=%d", oldProv.unmountedCount.Load(), newProv.unmountedCount.Load())
	}
	if newProv.releasedCount.Load() != 1 {
		t.Fatalf("new supervisor should detach adopted id1 without unmounting; released=%d, want 1", newProv.releasedCount.Load())
	}
	waitForFDCount(t, baselineFDs)

	// Old supervisor must still serve both workspaces and their original sockets & pipes.
	listRep, err := CallSupervisor(socket, SupervisorRequest{Op: "list"})
	if err != nil || len(listRep.Workspaces) != 2 {
		t.Fatalf("old supervisor list after adopt rollback = %+v err=%v", listRep, err)
	}
	for _, id := range []string{id1, id2} {
		if _, err := CallDaemon(runDir, id, ControlRequest{Op: "status"}); err != nil {
			t.Fatalf("control socket for %s broken after adopt rollback: %v", id, err)
		}
	}
	_, _ = w1.Write([]byte("ok-1"))
	_, _ = w2.Write([]byte("ok-2"))
	if got, err := getH1().readBytes(4); err != nil || string(got) != "ok-1" {
		t.Fatalf("h1 read = %q err=%v", got, err)
	}
	if got, err := getH2().readBytes(4); err != nil || string(got) != "ok-2" {
		t.Fatalf("h2 read = %q err=%v", got, err)
	}

	// No temp socket files left behind.
	entries, err := os.ReadDir(runDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "gs-t-") {
			t.Fatalf("leftover temp socket %q after adopt abort", e.Name())
		}
	}

	cancelOld()
	if err := <-oldErrCh; err != nil {
		t.Fatalf("old supervisor shutdown error: %v", err)
	}
}

func TestSupervisorTakeoverRollbackOnClientAbortBeforeACK(t *testing.T) {
	mountsRoot := t.TempDir()
	runDir := shortTempDir(t, "gsrun-")
	env := Env{MountsRoot: mountsRoot, RuntimeDir: runDir}
	socket := SupervisorSocket(runDir, mountsRoot)

	id := "5555555555555555"
	if err := WriteRecord(mountsRoot, Record{ID: id, Account: "acme", Slice: "s", MountPath: filepath.Join(t.TempDir(), id)}); err != nil {
		t.Fatal(err)
	}
	oldProv := newMockTakeoverProvider()
	attachFn, writeEnd, getH := oldProv.attachWithPipe(t, id, []byte(`{"state":"ok"}`))

	ctxOld, cancelOld := context.WithCancel(context.Background())
	defer cancelOld()
	oldErrCh := make(chan error, 1)
	go func() {
		oldErrCh <- env.RunSupervisorWithOptions(ctxOld, SupervisorOptions{
			TakeoverProvider: oldProv,
			AttachFunc:       attachFn,
			LogOut:           io.Discard,
		})
	}()
	waitForSupervisorReady(t, socket)
	if _, err := CallSupervisor(socket, SupervisorRequest{Op: "attach", ID: id}); err != nil {
		t.Fatal(err)
	}

	baselineFDs := countOpenFDs(t)

	// Connect as a peer that initiates takeover, reads header+frame+FD, then dies before ACK.
	rawConn, err := net.DialTimeout("unix", socket, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	uconn := rawConn.(*net.UnixConn)
	if _, err := uconn.Write([]byte(`{"op":"takeover"}` + "\n")); err != nil {
		_ = uconn.Close()
		t.Fatal(err)
	}
	hdrBytes, hdrFDs, err := readTakeoverFrame(uconn)
	closeFDs(hdrFDs)
	if err != nil {
		_ = uconn.Close()
		t.Fatalf("read header: %v", err)
	}
	var hdr takeoverHeader
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil || hdr.WorkspaceCount != 1 {
		_ = uconn.Close()
		t.Fatalf("unexpected header %+v err=%v", hdr, err)
	}
	_, fds, err := readTakeoverFrame(uconn)
	closeFDs(fds)
	if err != nil || len(fds) != 1 {
		_ = uconn.Close()
		t.Fatalf("read frame: fds=%v err=%v", fds, err)
	}
	// Simulate sudden crash before sending ACK.
	_ = uconn.Close()

	deadline := time.Now().Add(2 * time.Second)
	for oldProv.rollbackCount.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if oldProv.rollbackCount.Load() != 1 {
		t.Fatalf("expected rollback on disconnect before ACK, count=%d", oldProv.rollbackCount.Load())
	}
	if oldProv.unmountedCount.Load() != 0 {
		t.Fatalf("disconnect before ACK must not unmount, got %d", oldProv.unmountedCount.Load())
	}
	waitForFDCount(t, baselineFDs)

	// Old supervisor must resume serving normally (including subsequent takeover or status).
	if _, err := CallDaemon(runDir, id, ControlRequest{Op: "status"}); err != nil {
		t.Fatalf("status after client abort: %v", err)
	}
	_, _ = writeEnd.Write([]byte("alive"))
	if got, err := getH().readBytes(5); err != nil || string(got) != "alive" {
		t.Fatalf("handle read after abort = %q err=%v", got, err)
	}

	cancelOld()
	if err := <-oldErrCh; err != nil {
		t.Fatalf("old supervisor shutdown: %v", err)
	}
}

func TestSupervisorTakeoverPeerUIDSecurity(t *testing.T) {
	t.Run("RealPeerUIDPassesOnUnixSocket", func(t *testing.T) {
		runDir := shortTempDir(t, "gsrun-")
		sock := filepath.Join(runDir, "peer.sock")
		l, err := ListenControlSocket(sock)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close(); _ = os.Remove(sock) }()

		srvErr := make(chan error, 1)
		go func() {
			c, err := l.Accept()
			if err != nil {
				srvErr <- err
				return
			}
			defer c.Close()
			srvErr <- VerifyPeerUID(c)
		}()

		c, err := net.DialTimeout("unix", sock, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if err := VerifyPeerUID(c); err != nil {
			t.Fatalf("client VerifyPeerUID failed on real Unix socket: %v", err)
		}
		if err := <-srvErr; err != nil {
			t.Fatalf("server VerifyPeerUID failed on real Unix socket: %v", err)
		}
	})

	t.Run("ServerRejectsMismatchedPeerUID", func(t *testing.T) {
		mountsRoot := t.TempDir()
		runDir := shortTempDir(t, "gsrun-")
		env := Env{MountsRoot: mountsRoot, RuntimeDir: runDir}
		socket := SupervisorSocket(runDir, mountsRoot)

		id := "6666666666666666"
		if err := WriteRecord(mountsRoot, Record{ID: id, Account: "acme", Slice: "s", MountPath: filepath.Join(t.TempDir(), id)}); err != nil {
			t.Fatal(err)
		}
		oldProv := newMockTakeoverProvider()
		var exportCalled atomic.Bool
		oldProv.onExport = func(string) { exportCalled.Store(true) }
		attachFn, _, _ := oldProv.attachWithPipe(t, id, nil)

		var rejectPeer atomic.Bool
		ctxOld, cancelOld := context.WithCancel(context.Background())
		defer cancelOld()
		oldErrCh := make(chan error, 1)
		go func() {
			oldErrCh <- env.RunSupervisorWithOptions(ctxOld, SupervisorOptions{
				TakeoverProvider: oldProv,
				AttachFunc:       attachFn,
				VerifyPeerUID: func(c net.Conn) error {
					if rejectPeer.Load() {
						return errors.New("rejected unix socket peer uid 9999")
					}
					return VerifyPeerUID(c)
				},
				LogOut: io.Discard,
			})
		}()
		waitForSupervisorReady(t, socket)
		if _, err := CallSupervisor(socket, SupervisorRequest{Op: "attach", ID: id}); err != nil {
			t.Fatal(err)
		}

		rejectPeer.Store(true)
		err := env.RunSupervisorWithOptions(context.Background(), SupervisorOptions{
			Takeover:         true,
			TakeoverProvider: newMockTakeoverProvider(),
			LogOut:           io.Discard,
		})
		if err == nil {
			t.Fatal("expected takeover to fail when server rejects peer UID")
		}
		if exportCalled.Load() {
			t.Fatal("server must NOT export workspaces for rejected peer UID")
		}

		// Re-enable peer check and confirm old supervisor is completely undisturbed.
		rejectPeer.Store(false)
		if rep, err := CallSupervisor(socket, SupervisorRequest{Op: "list"}); err != nil || len(rep.Workspaces) != 1 {
			t.Fatalf("old supervisor disturbed after rejected peer: rep=%+v err=%v", rep, err)
		}
		cancelOld()
		if err := <-oldErrCh; err != nil {
			t.Fatal(err)
		}
	})

	t.Run("ClientRejectsMismatchedPeerUIDWithoutOverwritingSocket", func(t *testing.T) {
		mountsRoot := t.TempDir()
		runDir := shortTempDir(t, "gsrun-")
		env := Env{MountsRoot: mountsRoot, RuntimeDir: runDir}
		socket := SupervisorSocket(runDir, mountsRoot)

		ctxOld, cancelOld := context.WithCancel(context.Background())
		defer cancelOld()
		oldErrCh := make(chan error, 1)
		go func() {
			oldErrCh <- env.RunSupervisorWithOptions(ctxOld, SupervisorOptions{LogOut: io.Discard})
		}()
		waitForSupervisorReady(t, socket)

		err := env.RunSupervisorWithOptions(context.Background(), SupervisorOptions{
			Takeover: true,
			VerifyPeerUID: func(net.Conn) error {
				return errors.New("rejected unix socket peer uid 9999")
			},
			LogOut: io.Discard,
		})
		var mErr *Error
		if !errors.As(err, &mErr) || mErr.Code != "peer_uid_mismatch" {
			t.Fatalf("expected peer_uid_mismatch error, got %v", err)
		}
		// Old supervisor socket must remain live and untouched.
		if _, err := CallSupervisor(socket, SupervisorRequest{Op: "ping"}); err != nil {
			t.Fatalf("old supervisor socket broken after client peer-UID rejection: %v", err)
		}
		cancelOld()
		if err := <-oldErrCh; err != nil {
			t.Fatal(err)
		}
	})

	t.Run("UnsafeRuntimeDirRejected", func(t *testing.T) {
		mountsRoot := t.TempDir()
		runDir := shortTempDir(t, "gsrun-")
		if err := os.Chmod(runDir, 0o755); err != nil {
			t.Fatal(err)
		}
		env := Env{MountsRoot: mountsRoot, RuntimeDir: runDir}
		err := env.RunSupervisorWithOptions(context.Background(), SupervisorOptions{
			Takeover: true,
			LogOut:   io.Discard,
		})
		if err == nil || !strings.Contains(err.Error(), "unsafe mode") {
			t.Fatalf("expected unsafe runtime dir error, got %v", err)
		}
	})
}

func TestSupervisorTakeoverRejectsConcurrentAttachAndDrainsInflight(t *testing.T) {
	mountsRoot := t.TempDir()
	runDir := shortTempDir(t, "gsrun-")
	env := Env{MountsRoot: mountsRoot, RuntimeDir: runDir}
	socket := SupervisorSocket(runDir, mountsRoot)

	idLive := "7777777777777777"
	idInflight := "8888888888888888"
	idNew := "9999999999999999"
	for _, id := range []string{idLive, idInflight, idNew} {
		if err := WriteRecord(mountsRoot, Record{ID: id, Account: "acme", Slice: "s", MountPath: filepath.Join(t.TempDir(), id)}); err != nil {
			t.Fatal(err)
		}
	}

	oldProv := newMockTakeoverProvider()
	newProv := newMockTakeoverProvider()
	attachLive, _, _ := oldProv.attachWithPipe(t, idLive, []byte(`{"ok":true}`))

	inflightEntered := make(chan struct{})
	inflightRelease := make(chan struct{})
	var inflightUnmounted atomic.Bool
	exportStarted := make(chan struct{})
	exportRelease := make(chan struct{})
	oldProv.onExport = func(id string) {
		if id == idLive {
			close(exportStarted)
			<-exportRelease
		}
	}

	ctxOld, cancelOld := context.WithCancel(context.Background())
	defer cancelOld()
	oldReady := make(chan *Supervisor, 1)
	oldErrCh := make(chan error, 1)
	go func() {
		oldErrCh <- env.RunSupervisorWithOptions(ctxOld, SupervisorOptions{
			TakeoverProvider: oldProv,
			AttachFunc: func(ctx context.Context, rec Record, debug bool, logf func(string, ...any)) (*AttachedWorkspace, error) {
				if rec.ID == idLive {
					return attachLive(ctx, rec, debug, logf)
				}
				close(inflightEntered)
				<-inflightRelease
				return &AttachedWorkspace{
					rec:       rec,
					onUnmount: func() { inflightUnmounted.Store(true) },
					onWait:    func() {},
				}, nil
			},
			LogOut:  io.Discard,
			OnReady: func(s *Supervisor) { oldReady <- s },
		})
	}()
	waitForSupervisorReady(t, socket)
	oldSup := <-oldReady
	if _, err := CallSupervisor(socket, SupervisorRequest{Op: "attach", ID: idLive}); err != nil {
		t.Fatal(err)
	}

	// Start an in-flight attach that pauses mid-attach.
	inflightErrCh := make(chan error, 1)
	go func() {
		_, err := CallSupervisor(socket, SupervisorRequest{Op: "attach", ID: idInflight})
		inflightErrCh <- err
	}()
	<-inflightEntered

	// Start takeover concurrently; it must wait for the in-flight attach to drain before exporting.
	ctxNew, cancelNew := context.WithCancel(context.Background())
	defer cancelNew()
	newReady := make(chan *Supervisor, 1)
	newErrCh := make(chan error, 1)
	go func() {
		newErrCh <- env.RunSupervisorWithOptions(ctxNew, SupervisorOptions{
			Takeover:         true,
			TakeoverProvider: newProv,
			LogOut:           io.Discard,
			OnReady:          func(s *Supervisor) { newReady <- s },
		})
	}()

	// Wait deterministically until oldSup has entered takeover and is waiting on attachingWG.
	takeoverDeadline := time.Now().Add(2 * time.Second)
	for {
		oldSup.mu.Lock()
		taking := oldSup.takingOver
		oldSup.mu.Unlock()
		if taking {
			break
		}
		if time.Now().After(takeoverDeadline) {
			t.Fatal("timed out waiting for old supervisor to enter takeover")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Export must NOT start while inflight attach is still blocked.
	select {
	case <-exportStarted:
		t.Fatal("Export started before in-flight Attach drained")
	default:
	}

	// New Attach during takeover must be rejected immediately with supervisor_taking_over.
	_, err := CallSupervisor(socket, SupervisorRequest{Op: "attach", ID: idNew})
	var mErr *Error
	if !errors.As(err, &mErr) || mErr.Code != "supervisor_taking_over" {
		t.Fatalf("Attach during takeover = %v, want supervisor_taking_over", err)
	}

	// Workspace control requests during takeover must be rejected cleanly.
	if _, err := CallDaemon(runDir, idLive, ControlRequest{Op: "status"}); err == nil || !strings.Contains(err.Error(), "restarting") {
		t.Fatalf("control call during takeover = %v, want restarting error", err)
	}

	// Release the in-flight attach; it must abort with supervisor_taking_over and unmount itself.
	close(inflightRelease)
	select {
	case err := <-inflightErrCh:
		var mErr *Error
		if !errors.As(err, &mErr) || mErr.Code != "supervisor_taking_over" {
			t.Fatalf("in-flight attach err = %v, want supervisor_taking_over", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight attach did not return")
	}
	if !inflightUnmounted.Load() {
		t.Fatal("aborted in-flight attach was not unmounted")
	}

	// Now Export should begin for idLive only.
	select {
	case <-exportStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("Export did not start after in-flight attach drained")
	}
	close(exportRelease)

	select {
	case <-newReady:
	case err := <-newErrCh:
		t.Fatalf("new supervisor failed: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("new supervisor timed out")
	}
	if err := <-oldErrCh; err != nil {
		t.Fatalf("old supervisor exit error: %v", err)
	}

	listRep, err := CallSupervisor(socket, SupervisorRequest{Op: "list"})
	if err != nil || len(listRep.Workspaces) != 1 || listRep.Workspaces[0] != idLive {
		t.Fatalf("workspaces after takeover = %+v err=%v, want [%s]", listRep, err, idLive)
	}

	cancelNew()
	if err := <-newErrCh; err != nil {
		t.Fatal(err)
	}
}

func TestSupervisorTakeoverStartsFreshAndRestartWhenNoneRunning(t *testing.T) {
	mountsRoot := t.TempDir()
	runDir := shortTempDir(t, "gsrun-")
	env := Env{MountsRoot: mountsRoot, RuntimeDir: runDir}
	socket := SupervisorSocket(runDir, mountsRoot)

	// RestartSupervisor with no running daemon is a clean no-op.
	res, err := env.RestartSupervisor(context.Background())
	if err != nil {
		t.Fatalf("RestartSupervisor when none running: %v", err)
	}
	if res.TookOver {
		t.Fatalf("expected TookOver=false when no supervisor running, got %+v", res)
	}

	// RunSupervisorWithTakeover with no running daemon starts fresh cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- env.RunSupervisorWithOptions(ctx, SupervisorOptions{Takeover: true, LogOut: io.Discard})
	}()
	waitForSupervisorReady(t, socket)
	if rep, err := CallSupervisor(socket, SupervisorRequest{Op: "ping"}); err != nil || rep.PID != os.Getpid() {
		t.Fatalf("fresh takeover-mode supervisor ping = %+v err=%v", rep, err)
	}
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("fresh supervisor exit error: %v", err)
	}
}

func TestSupervisorTakeoverConcurrentRestartsSerialized(t *testing.T) {
	mountsRoot := t.TempDir()
	runDir := shortTempDir(t, "gsrun-")
	env := Env{MountsRoot: mountsRoot, RuntimeDir: runDir}
	socket := SupervisorSocket(runDir, mountsRoot)

	id := "bbbbbbbbbbbbbbbb"
	if err := WriteRecord(mountsRoot, Record{
		ID:         id,
		Account:    "acme",
		Slice:      "race",
		MountPath:  filepath.Join(t.TempDir(), "mnt"),
		BaseCommit: "commit-race",
	}); err != nil {
		t.Fatal(err)
	}

	p1 := newMockTakeoverProvider()
	p2 := newMockTakeoverProvider()
	p3 := newMockTakeoverProvider()
	attachFn, writeEnd, _ := p1.attachWithPipe(t, id, []byte(`{"gen":1}`))

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	err1 := make(chan error, 1)
	go func() {
		err1 <- env.RunSupervisorWithOptions(ctx1, SupervisorOptions{
			TakeoverProvider: p1,
			AttachFunc:       attachFn,
			LogOut:           io.Discard,
		})
	}()
	waitForSupervisorReady(t, socket)
	if _, err := CallSupervisor(socket, SupervisorRequest{Op: "attach", ID: id}); err != nil {
		t.Fatal(err)
	}

	// Launch two concurrent takeover supervisors racing on lockPath.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	ctx3, cancel3 := context.WithCancel(context.Background())
	defer cancel3()
	ready := make(chan string, 2)
	err2 := make(chan error, 1)
	err3 := make(chan error, 1)
	go func() {
		err2 <- env.RunSupervisorWithOptions(ctx2, SupervisorOptions{
			Takeover:         true,
			TakeoverProvider: p2,
			LogOut:           io.Discard,
			OnReady:          func(*Supervisor) { ready <- "sup2" },
		})
	}()
	go func() {
		err3 <- env.RunSupervisorWithOptions(ctx3, SupervisorOptions{
			Takeover:         true,
			TakeoverProvider: p3,
			LogOut:           io.Discard,
			OnReady:          func(*Supervisor) { ready <- "sup3" },
		})
	}()

	// Both replacements must complete takeover in serial order without error.
	// Determine the survivor by which replacement exits cleanly after being
	// taken over by the other, rather than OnReady arrival order (OnReady runs
	// after releasing the takeover lock, so goroutines can send in either order).
	readyCount := 0
	var exited string
	for readyCount < 2 || exited == "" {
		select {
		case <-ready:
			readyCount++
		case e := <-err2:
			if e != nil {
				t.Fatalf("sup2 failed: %v", e)
			}
			if exited != "" {
				t.Fatalf("both replacements exited (first=%s, second=sup2)", exited)
			}
			exited = "sup2"
		case e := <-err3:
			if e != nil {
				t.Fatalf("sup3 failed: %v", e)
			}
			if exited != "" {
				t.Fatalf("both replacements exited (first=%s, second=sup3)", exited)
			}
			exited = "sup3"
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for concurrent takeovers (ready=%d exited=%q)", readyCount, exited)
		}
	}

	// Original supervisor must also exit cleanly with zero unmounts.
	select {
	case e := <-err1:
		if e != nil {
			t.Fatalf("sup1 exit error: %v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for sup1 to exit")
	}
	var survivorCancel context.CancelFunc
	var survivorErr chan error
	var survivorProv *mockTakeoverProvider
	if exited == "sup2" {
		survivorCancel, survivorErr, survivorProv = cancel3, err3, p3
	} else {
		survivorCancel, survivorErr, survivorProv = cancel2, err2, p2
	}

	if p1.unmountedCount.Load() != 0 {
		t.Fatalf("sup1 unmounted %d times, want 0", p1.unmountedCount.Load())
	}
	if rep, err := CallSupervisor(socket, SupervisorRequest{Op: "list"}); err != nil || len(rep.Workspaces) != 1 || rep.Workspaces[0] != id {
		t.Fatalf("survivor list = %+v err=%v", rep, err)
	}
	if _, err := CallDaemon(runDir, id, ControlRequest{Op: "status"}); err != nil {
		t.Fatalf("survivor control socket failed: %v", err)
	}
	if _, err := writeEnd.Write([]byte("final-ok")); err != nil {
		t.Fatal(err)
	}
	survivorProv.mu.Lock()
	h := survivorProv.adoptedByID[id]
	survivorProv.mu.Unlock()
	if got, err := h.readBytes(8); err != nil || string(got) != "final-ok" {
		t.Fatalf("survivor FD read = %q err=%v, want final-ok", got, err)
	}

	survivorCancel()
	if e := <-survivorErr; e != nil {
		t.Fatalf("survivor shutdown error: %v", e)
	}
}

func TestSupervisorTakeoverAdoptFailureDetachesBeforeOldRollback(t *testing.T) {
	mountsRoot := t.TempDir()
	runDir := shortTempDir(t, "gsrun-")
	env := Env{MountsRoot: mountsRoot, RuntimeDir: runDir}
	socket := SupervisorSocket(runDir, mountsRoot)

	id1, id2 := "cccccccccccccccc", "dddddddddddddddd"
	for _, id := range []string{id1, id2} {
		if err := WriteRecord(mountsRoot, Record{ID: id, Account: "acme", Slice: "order", MountPath: filepath.Join(t.TempDir(), id)}); err != nil {
			t.Fatal(err)
		}
	}

	var mu sync.Mutex
	var events []string
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	oldProv := newMockTakeoverProvider()
	oldProv.onRollback = func(id string) { record("old:rollback:" + id) }
	newProv := newMockTakeoverProvider()
	newProv.failAdoptID = id2
	newProv.failAdoptErr = errors.New("adopt failed on second workspace")
	newProv.onRelease = func(id string) {
		// Small delay proves old supervisor does NOT race ahead of new release.
		time.Sleep(25 * time.Millisecond)
		record("new:release:" + id)
	}

	a1, _, _ := oldProv.attachWithPipe(t, id1, []byte(`{}`))
	a2, _, _ := oldProv.attachWithPipe(t, id2, []byte(`{}`))

	ctxOld, cancelOld := context.WithCancel(context.Background())
	defer cancelOld()
	oldErrCh := make(chan error, 1)
	go func() {
		oldErrCh <- env.RunSupervisorWithOptions(ctxOld, SupervisorOptions{
			TakeoverProvider: oldProv,
			AttachFunc: func(ctx context.Context, rec Record, debug bool, logf func(string, ...any)) (*AttachedWorkspace, error) {
				if rec.ID == id1 {
					return a1(ctx, rec, debug, logf)
				}
				return a2(ctx, rec, debug, logf)
			},
			LogOut: io.Discard,
		})
	}()
	waitForSupervisorReady(t, socket)
	for _, id := range []string{id1, id2} {
		if _, err := CallSupervisor(socket, SupervisorRequest{Op: "attach", ID: id}); err != nil {
			t.Fatal(err)
		}
	}

	err := env.RunSupervisorWithOptions(context.Background(), SupervisorOptions{
		Takeover:         true,
		TakeoverProvider: newProv,
		LogOut:           io.Discard,
	})
	if err == nil {
		t.Fatal("expected adopt failure")
	}

	deadline := time.Now().Add(2 * time.Second)
	for oldProv.rollbackCount.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	gotEvents := append([]string(nil), events...)
	mu.Unlock()
	if len(gotEvents) != 3 || gotEvents[0] != "new:release:"+id1 || !strings.HasPrefix(gotEvents[1], "old:rollback:") || !strings.HasPrefix(gotEvents[2], "old:rollback:") {
		t.Fatalf("expected new:release:%s strictly before old rollbacks, got %v", id1, gotEvents)
	}

	cancelOld()
	if err := <-oldErrCh; err != nil {
		t.Fatal(err)
	}
}

func TestSupervisorTakeoverOldDisconnectBeforeDoneAbortsCleanly(t *testing.T) {
	mountsRoot := t.TempDir()
	runDir := shortTempDir(t, "gsrun-")
	env := Env{MountsRoot: mountsRoot, RuntimeDir: runDir}
	socket := SupervisorSocket(runDir, mountsRoot)
	id := "eeeeeeeeeeeeeeee"

	// Set up an existing workspace control socket to verify it is NOT overwritten on abort.
	wsListener, wsCleanup := ListenMountControl(runDir, id)
	if wsListener == nil {
		t.Fatal("ListenMountControl returned nil")
	}
	defer wsCleanup()
	go ServeMountControl(wsListener, func(ControlRequest) ControlReply {
		return ControlReply{PID: os.Getpid(), BaseCommit: "old-live-commit"}
	})
	origWSInfo, err := os.Lstat(ControlPath(runDir, id))
	if err != nil {
		t.Fatal(err)
	}

	// Fake old supervisor socket that sends header+workspace+FD, reads ACK, then
	// disconnects WITHOUT sending takeoverDone{OK:true} (simulating old timeout/rollback).
	supListener, err := ListenControlSocket(socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = supListener.Close(); _ = os.Remove(socket) }()
	origSupInfo, err := os.Lstat(socket)
	if err != nil {
		t.Fatal(err)
	}

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()

	ackSeen := make(chan bool, 1)
	go func() {
		conn, err := supListener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		uconn := conn.(*net.UnixConn)
		var req SupervisorRequest
		if err := json.NewDecoder(uconn).Decode(&req); err != nil || req.Op != "takeover" {
			return
		}
		hdrBytes, _ := json.Marshal(takeoverHeader{Version: TakeoverProtocolVersion, PID: os.Getpid(), WorkspaceCount: 1})
		if err := writeTakeoverFrame(uconn, hdrBytes, nil); err != nil {
			return
		}
		metaBytes, _ := json.Marshal(TakeoverWorkspaceMeta{
			Record:     Record{ID: id, Account: "acme", Slice: "s", MountPath: filepath.Join(mountsRoot, "mnt")},
			BaseCommit: "old-live-commit",
			Backend:    "fuse",
			HasFD:      true,
		})
		if err := writeTakeoverFrame(uconn, metaBytes, []int{int(pr.Fd())}); err != nil {
			return
		}
		ackBytes, stray, err := readTakeoverFrame(uconn)
		closeFDs(stray)
		if err != nil {
			return
		}
		var ack takeoverAck
		_ = json.Unmarshal(ackBytes, &ack)
		ackSeen <- ack.OK
		// Disconnect immediately without writing takeoverDone!
	}()

	baselineFDs := countOpenFDs(t)
	newProv := newMockTakeoverProvider()
	err = env.RunSupervisorWithOptions(context.Background(), SupervisorOptions{
		Takeover:         true,
		TakeoverProvider: newProv,
		LogOut:           io.Discard,
	})
	if err == nil || !strings.Contains(err.Error(), "confirm takeover") {
		t.Fatalf("expected missing takeoverDone confirmation error, got %v", err)
	}
	select {
	case ok := <-ackSeen:
		if !ok {
			t.Fatal("expected ACK{OK:true} to have been sent before old disconnect")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("fake old supervisor never received ACK")
	}

	if newProv.releasedCount.Load() != 1 {
		t.Fatalf("new supervisor must detach adopted workspace on missing takeoverDone; released=%d", newProv.releasedCount.Load())
	}
	if newProv.unmountedCount.Load() != 0 {
		t.Fatalf("new supervisor must NOT unmount on missing takeoverDone; unmounted=%d", newProv.unmountedCount.Load())
	}
	waitForFDCount(t, baselineFDs)

	// Both existing sockets on disk must be untouched (same inode) and still live.
	afterSupInfo, err := os.Lstat(socket)
	if err != nil || !os.SameFile(origSupInfo, afterSupInfo) {
		t.Fatalf("supervisor socket was replaced or removed on aborted takeover (err=%v)", err)
	}
	afterWSInfo, err := os.Lstat(ControlPath(runDir, id))
	if err != nil || !os.SameFile(origWSInfo, afterWSInfo) {
		t.Fatalf("workspace control socket was replaced or removed on aborted takeover (err=%v)", err)
	}
	if rep, err := CallDaemon(runDir, id, ControlRequest{Op: "status"}); err != nil || rep.BaseCommit != "old-live-commit" {
		t.Fatalf("existing workspace control socket disrupted: rep=%+v err=%v", rep, err)
	}
	entries, err := os.ReadDir(runDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "gs-t-") {
			t.Fatalf("leftover temp socket %q after aborted takeover", e.Name())
		}
	}
}

func TestReadTakeoverFrameRejectsHighBitLength(t *testing.T) {
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	fA := os.NewFile(uintptr(pair[0]), "sockpair-a")
	fB := os.NewFile(uintptr(pair[1]), "sockpair-b")
	connA, err := net.FileConn(fA)
	_ = fA.Close()
	if err != nil {
		_ = fB.Close()
		t.Fatal(err)
	}
	defer connA.Close()
	connB, err := net.FileConn(fB)
	_ = fB.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer connB.Close()
	uA := connA.(*net.UnixConn)
	uB := connB.(*net.UnixConn)

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()

	baselineFDs := countOpenFDs(t)
	badHdr := [4]byte{0x80, 0x00, 0x00, 0x01} // 2147483649 (negative if cast directly to int32)
	if _, _, err := uA.WriteMsgUnix(badHdr[:], syscall.UnixRights(int(pr.Fd())), nil); err != nil {
		t.Fatal(err)
	}
	_, fds, err := readTakeoverFrame(uB)
	if err == nil || !strings.Contains(err.Error(), "too large") {
		closeFDs(fds)
		t.Fatalf("expected payload too large error, got fds=%v err=%v", fds, err)
	}
	if len(fds) != 0 {
		closeFDs(fds)
		t.Fatalf("expected no leaked fds returned, got %v", fds)
	}
	waitForFDCount(t, baselineFDs)
}

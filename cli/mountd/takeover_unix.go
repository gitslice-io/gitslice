//go:build linux || darwin

package mountd

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"gitslice.io/gitslice/client/fusefs"
	"golang.org/x/sys/unix"
)

const (
	// TakeoverProtocolVersion is the wire version for mountd SCM_RIGHTS handoff.
	TakeoverProtocolVersion = 1

	maxTakeoverFrameBytes  = 64 << 20 // 64 MiB safety cap per frame
	maxTakeoverWorkspaces  = 4096
	defaultTakeoverTimeout = 30 * time.Second
)

// ErrTakeoverUnsupported reports that the current platform or mount backend
// cannot transfer live mount file descriptors without unmounting.
var ErrTakeoverUnsupported = errors.New("mount takeover is not supported")

// TakeoverWorkspaceStats carries workspace counters across a graceful restart.
type TakeoverWorkspaceStats struct {
	Opens        int64  `json:"opens,omitempty"`
	Fetches      int64  `json:"fetches,omitempty"`
	FetchedFiles int64  `json:"fetched_files,omitempty"`
	FetchedBytes int64  `json:"fetched_bytes,omitempty"`
	Errors       int64  `json:"errors,omitempty"`
	LastError    string `json:"last_error,omitempty"`
}

// TakeoverWorkspaceMeta is the metadata transferred over the takeover control
// socket for one live workspace.
type TakeoverWorkspaceMeta struct {
	Record       Record                 `json:"record"`
	BaseCommit   string                 `json:"base_commit"`
	MountedAt    time.Time              `json:"mounted_at"`
	Backend      string                 `json:"backend"`
	Stats        TakeoverWorkspaceStats `json:"stats"`
	HasFD        bool                   `json:"has_fd"`
	BackendState []byte                 `json:"backend_state,omitempty"`
}

// TakeoverExport holds the live mount FD and serialized backend state returned
// by TakeoverProvider.Export.
type TakeoverExport struct {
	// FD is a duplicated live mount descriptor (e.g. /dev/fuse), or -1 when
	// HasFD is false. Ownership transfers to the takeover orchestrator, which
	// always closes it after the handshake finishes or aborts.
	FD int
	// HasFD indicates whether FD should be passed via SCM_RIGHTS.
	HasFD bool
	// Backend names the mount backend (e.g. "fuse", "nfs").
	Backend string
	// State is opaque JSON backend state (e.g. fusefs.TakeoverState).
	State []byte
}

// TakeoverProvider connects the mount supervisor takeover protocol to a mount
// backend implementation (such as fusefs.Mounted.ExportTakeover /
// ResumeTakeover / Detach / MountFromTakeover).
type TakeoverProvider interface {
	// Export pauses w without unmounting and returns a duplicated mount FD and
	// serialized state. On error, w must remain running undisturbed and no FD
	// may be leaked.
	Export(w *AttachedWorkspace) (TakeoverExport, error)

	// RollbackExport resumes w after Export succeeded if takeover fails or is
	// aborted before ACK.
	RollbackExport(w *AttachedWorkspace) error

	// ReleaseAfterTakeover detaches w's backend handles without unmounting its
	// mountpoint and unblocks w.Wait(). Used on the old supervisor after ACK
	// and on the new supervisor if a partial adoption must be aborted.
	ReleaseAfterTakeover(w *AttachedWorkspace)

	// Adopt reconstructs a live AttachedWorkspace in the new supervisor from
	// meta and fd (fd == -1 when !meta.HasFD). The caller retains ownership of
	// the raw wire fd and closes it after the handshake; Adopt must duplicate
	// fd (e.g. via DupFDCloseOnExec) if the adopted workspace keeps it open.
	Adopt(ctx context.Context, env Env, meta TakeoverWorkspaceMeta, fd int, logf func(format string, args ...any)) (*AttachedWorkspace, error)
}

// TakeoverResult summarizes a completed or skipped supervisor restart.
type TakeoverResult struct {
	OldPID     int      `json:"old_pid,omitempty"`
	NewPID     int      `json:"new_pid,omitempty"`
	Workspaces []string `json:"workspaces,omitempty"`
	TookOver   bool     `json:"took_over"`
}

// SupervisorOptions customizes RunSupervisorWithOptions (takeover mode and
// test dependency injection).
type SupervisorOptions struct {
	Takeover         bool
	TakeoverProvider TakeoverProvider
	AttachFunc       func(ctx context.Context, rec Record, debug bool, logf func(format string, args ...any)) (*AttachedWorkspace, error)
	VerifyPeerUID    func(net.Conn) error
	LogOut           io.Writer
	OnReady          func(s *Supervisor)
}

type takeoverHeader struct {
	Version        int    `json:"version"`
	PID            int    `json:"pid"`
	WorkspaceCount int    `json:"workspace_count"`
	ErrorCode      string `json:"error_code,omitempty"`
	Error          string `json:"error,omitempty"`
	Hint           string `json:"hint,omitempty"`
}

type takeoverAck struct {
	OK    bool   `json:"ok"`
	PID   int    `json:"pid,omitempty"`
	Error string `json:"error,omitempty"`
}

type takeoverDone struct {
	OK bool `json:"ok"`
}

// fuseTakeoverMount is the optional interface satisfied by fusefs.Mounted when
// FUSE takeover hooks are wired in.
type fuseTakeoverMount interface {
	ExportTakeover() (fuseFD int, state []byte, err error)
	ResumeTakeover() error
	Detach() error
}

type defaultTakeoverProvider struct{}

func (defaultTakeoverProvider) Export(w *AttachedWorkspace) (TakeoverExport, error) {
	if w == nil || w.mounted == nil {
		return TakeoverExport{FD: -1}, ErrTakeoverUnsupported
	}
	tm, ok := any(w.mounted).(fuseTakeoverMount)
	if !ok {
		return TakeoverExport{FD: -1}, ErrTakeoverUnsupported
	}
	fd, state, err := tm.ExportTakeover()
	if err != nil {
		return TakeoverExport{FD: -1}, err
	}
	return TakeoverExport{
		FD:      fd,
		HasFD:   fd >= 0,
		Backend: "fuse",
		State:   state,
	}, nil
}

func (defaultTakeoverProvider) RollbackExport(w *AttachedWorkspace) error {
	if w == nil || w.mounted == nil {
		return nil
	}
	if tm, ok := any(w.mounted).(fuseTakeoverMount); ok {
		return tm.ResumeTakeover()
	}
	return nil
}

func (defaultTakeoverProvider) ReleaseAfterTakeover(w *AttachedWorkspace) {
	if w == nil || w.mounted == nil {
		return
	}
	if tm, ok := any(w.mounted).(fuseTakeoverMount); ok {
		_ = tm.Detach()
	}
}

func (defaultTakeoverProvider) Adopt(ctx context.Context, env Env, meta TakeoverWorkspaceMeta, fd int, logf func(format string, args ...any)) (*AttachedWorkspace, error) {
	if meta.Backend != "" && meta.Backend != BackendFUSE {
		return nil, fmt.Errorf("%w: backend %q does not support live FD takeover", ErrTakeoverUnsupported, meta.Backend)
	}
	if !meta.HasFD || fd < 0 {
		return nil, ErrTakeoverUnsupported
	}
	rec := meta.Record
	if meta.BaseCommit != "" {
		rec.BaseCommit = meta.BaseCommit
	}
	w, _, gsDir, err := env.openWorkspaceLayers(ctx, rec, logf)
	if err != nil {
		return nil, err
	}
	dupFD, err := DupFDCloseOnExec(fd)
	if err != nil {
		w.Close()
		return nil, err
	}
	mounted, err := fusefs.MountFromTakeover(
		w.rec.MountPath,
		dupFD,
		meta.BackendState,
		w.layer,
		w.fetcher,
		fuseOptionsForRecord(w.rec, gsDir, false),
	)
	if err != nil {
		_ = unix.Close(dupFD)
		w.Close()
		if errors.Is(err, fusefs.ErrTakeoverUnsupported) {
			return nil, ErrTakeoverUnsupported
		}
		return nil, err
	}
	w.mounted = &fuseMountedAdapter{m: mounted}
	if !meta.MountedAt.IsZero() {
		w.mountedAt = meta.MountedAt
	} else {
		w.mountedAt = time.Now().UTC()
	}
	return w, nil
}

func (s *Supervisor) provider() TakeoverProvider {
	if s.takeoverProvider != nil {
		return s.takeoverProvider
	}
	return defaultTakeoverProvider{}
}

// DupFDCloseOnExec duplicates fd with FD_CLOEXEC set atomically.
func DupFDCloseOnExec(fd int) (int, error) {
	if fd < 0 {
		return -1, fmt.Errorf("invalid file descriptor %d", fd)
	}
	return unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
}

func closeFDs(fds []int) {
	for _, fd := range fds {
		if fd >= 0 {
			_ = syscall.Close(fd)
		}
	}
}

func parseReceivedFDs(oob []byte) ([]int, error) {
	scms, err := syscall.ParseSocketControlMessage(oob)
	if err != nil {
		return nil, err
	}
	var fds []int
	for _, scm := range scms {
		got, err := syscall.ParseUnixRights(&scm)
		if err != nil {
			closeFDs(fds)
			return nil, err
		}
		for _, fd := range got {
			syscall.CloseOnExec(fd)
			fds = append(fds, fd)
		}
	}
	return fds, nil
}

// writeTakeoverFrame writes a 4-byte length prefix (carrying any SCM_RIGHTS FDs)
// followed by payload bytes over a Unix stream socket.
func writeTakeoverFrame(conn *net.UnixConn, payload []byte, fds []int) error {
	if len(payload) > maxTakeoverFrameBytes {
		return fmt.Errorf("takeover frame payload too large (%d bytes)", len(payload))
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
	var oob []byte
	if len(fds) > 0 {
		oob = syscall.UnixRights(fds...)
	}
	for written := 0; written < len(hdr); {
		n, oobn, err := conn.WriteMsgUnix(hdr[written:], oob, nil)
		if len(oob) > 0 && oobn != len(oob) {
			if err != nil {
				return err
			}
			return io.ErrShortWrite
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		written += n
		oob = nil
	}
	for written := 0; written < len(payload); {
		n, err := conn.Write(payload[written:])
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		written += n
	}
	return nil
}

// readTakeoverFrame reads one length-prefixed takeover frame and any attached
// SCM_RIGHTS FDs from conn. On any error, all received FDs are closed before
// returning.
func readTakeoverFrame(conn *net.UnixConn) ([]byte, []int, error) {
	var hdr [4]byte
	oobBuf := make([]byte, syscall.CmsgSpace(4*8))
	var fds []int
	for got := 0; got < len(hdr); {
		n, oobn, flags, _, err := conn.ReadMsgUnix(hdr[got:], oobBuf)
		if oobn > 0 {
			parsed, parseErr := parseReceivedFDs(oobBuf[:oobn])
			fds = append(fds, parsed...)
			if parseErr != nil {
				closeFDs(fds)
				return nil, nil, parseErr
			}
		}
		if flags&syscall.MSG_CTRUNC != 0 {
			closeFDs(fds)
			return nil, nil, errors.New("takeover control message truncated")
		}
		if err != nil {
			closeFDs(fds)
			if got > 0 && errors.Is(err, io.EOF) {
				return nil, nil, io.ErrUnexpectedEOF
			}
			return nil, nil, err
		}
		if n == 0 {
			closeFDs(fds)
			return nil, nil, io.ErrUnexpectedEOF
		}
		got += n
	}

	rawLen := binary.BigEndian.Uint32(hdr[:])
	if rawLen > maxTakeoverFrameBytes {
		closeFDs(fds)
		return nil, nil, fmt.Errorf("takeover frame payload too large (%d bytes)", rawLen)
	}
	length := int(rawLen)
	if length == 0 {
		return nil, fds, nil
	}

	payload := make([]byte, length)
	strayOOB := make([]byte, syscall.CmsgSpace(4*8))
	for got := 0; got < length; {
		n, oobn, flags, _, err := conn.ReadMsgUnix(payload[got:], strayOOB)
		if oobn > 0 {
			stray, _ := parseReceivedFDs(strayOOB[:oobn])
			closeFDs(stray)
			closeFDs(fds)
			return nil, nil, errors.New("unexpected control message in takeover payload")
		}
		if flags&syscall.MSG_CTRUNC != 0 {
			closeFDs(fds)
			return nil, nil, errors.New("unexpected truncated control message in takeover payload")
		}
		if err != nil {
			closeFDs(fds)
			if errors.Is(err, io.EOF) {
				return nil, nil, io.ErrUnexpectedEOF
			}
			return nil, nil, err
		}
		if n == 0 {
			closeFDs(fds)
			return nil, nil, io.ErrUnexpectedEOF
		}
		got += n
	}
	return payload, fds, nil
}

func listenTempControlSocket(runtimeDir string) (net.Listener, string, error) {
	if err := EnsureRuntimeDir(runtimeDir); err != nil {
		return nil, "", err
	}
	id, err := NewID()
	if err != nil {
		return nil, "", err
	}
	// Keep filename short ("gs-t-<16hex>.sock" = 26 bytes) so it always fits
	// inside macOS's 104-byte sun_path limit when len(runtimeDir) <= MaxRuntimeDirLen.
	tmpPath := filepath.Join(runtimeDir, "gs-t-"+id+".sock")
	listener, err := net.Listen("unix", tmpPath)
	if err != nil {
		return nil, "", err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		_ = listener.Close()
		_ = os.Remove(tmpPath)
		return nil, "", err
	}
	disableListenerUnlink(listener)
	return listener, tmpPath, nil
}

func verifySocketReplaceTarget(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("refusing to overwrite non-socket %s", path)
	}
	return nil
}

func buildTakeoverWorkspaceMeta(w *AttachedWorkspace, exp TakeoverExport) TakeoverWorkspaceMeta {
	backend := exp.Backend
	if backend == "" && w.mounted != nil {
		backend = w.mounted.Backend()
	}
	if backend == "" {
		backend = BackendFUSE
	}
	meta := TakeoverWorkspaceMeta{
		Record:       w.rec,
		BaseCommit:   w.rec.BaseCommit,
		MountedAt:    w.mountedAt,
		Backend:      backend,
		HasFD:        exp.HasFD,
		BackendState: exp.State,
	}
	if w.layer != nil && w.layer.Base() != nil {
		meta.BaseCommit = w.layer.Base().CommitID()
	}
	if w.mounted != nil {
		st := w.mounted.Stats()
		meta.Stats.Opens = st.Opens
		meta.Stats.Fetches = st.Fetches
		meta.Stats.Errors = st.Errors
		meta.Stats.LastError = st.LastError
	}
	if w.fetcher != nil {
		files, bytes := w.fetcher.Stats()
		meta.Stats.FetchedFiles = files
		meta.Stats.FetchedBytes = bytes
	}
	return meta
}

func takeoverHeaderError(err error) takeoverHeader {
	hdr := takeoverHeader{
		Version: TakeoverProtocolVersion,
		PID:     os.Getpid(),
		Error:   err.Error(),
	}
	var mErr *Error
	if errors.As(err, &mErr) {
		hdr.ErrorCode, hdr.Error, hdr.Hint = mErr.Code, mErr.Message, mErr.Hint
		return hdr
	}
	if errors.Is(err, ErrTakeoverUnsupported) {
		hdr.ErrorCode = "takeover_unsupported"
		hdr.Hint = "Unmount and remount workspaces, or run on a platform whose mount backend supports FD takeover."
		return hdr
	}
	hdr.ErrorCode = "takeover_failed"
	return hdr
}

func (s *Supervisor) waitInFlightDrain(timeout time.Duration) error {
	done := make(chan struct{})
	go func() {
		s.attachingWG.Wait()
		s.ctrlWG.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		return NewError("takeover_timeout", "timed out waiting for in-flight mount operations to drain", "Retry gs mount restart once active mount operations finish.")
	}
}

// serveTakeover handles Op:"takeover" on the old supervisor's control socket.
func (s *Supervisor) serveTakeover(conn net.Conn) {
	uconn, ok := conn.(*net.UnixConn)
	if !ok {
		s.logger.Printf("takeover rejected: connection is not a Unix domain socket")
		return
	}
	_ = uconn.SetDeadline(time.Now().Add(defaultTakeoverTimeout))

	sendErrHeader := func(err error) {
		raw, mErr := json.Marshal(takeoverHeaderError(err))
		if mErr != nil {
			return
		}
		_ = writeTakeoverFrame(uconn, raw, nil)
	}

	s.mu.Lock()
	if s.shuttingDown {
		s.mu.Unlock()
		sendErrHeader(NewError("supervisor_shutting_down", "mount supervisor is shutting down", "Retry the command in a moment."))
		return
	}
	if s.takingOver || s.takenOver {
		s.mu.Unlock()
		sendErrHeader(NewError("takeover_in_progress", "mount supervisor takeover is already in progress", "Wait for the active restart to finish."))
		return
	}
	s.takingOver = true
	s.takeoverDone = make(chan struct{})
	s.mu.Unlock()

	type exportedWS struct {
		id   string
		w    *AttachedWorkspace
		exp  TakeoverExport
		meta TakeoverWorkspaceMeta
	}

	var ownedFDs []int
	defer func() {
		closeFDs(ownedFDs)
	}()

	provider := s.provider()
	var exported []exportedWS

	rollback := func() {
		closeFDs(ownedFDs)
		ownedFDs = nil
		for i := len(exported) - 1; i >= 0; i-- {
			if err := provider.RollbackExport(exported[i].w); err != nil {
				s.logger.Printf("takeover rollback failed for %s: %v", exported[i].id, err)
			}
		}
		s.mu.Lock()
		s.takingOver = false
		ch := s.takeoverDone
		s.takeoverDone = nil
		s.mu.Unlock()
		if ch != nil {
			close(ch)
		}
	}

	if err := s.waitInFlightDrain(defaultTakeoverTimeout / 2); err != nil {
		rollback()
		sendErrHeader(err)
		return
	}

	// Snapshot active workspaces (skipping any already tearing down via normal unmount).
	s.mu.Lock()
	ids := make([]string, 0, len(s.workspaces))
	for id := range s.workspaces {
		if s.unmounting[id] {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	snapshot := make([]struct {
		id string
		w  *AttachedWorkspace
	}, 0, len(ids))
	for _, id := range ids {
		snapshot = append(snapshot, struct {
			id string
			w  *AttachedWorkspace
		}{id: id, w: s.workspaces[id]})
	}
	s.mu.Unlock()

	for _, item := range snapshot {
		exp, err := provider.Export(item.w)
		if err != nil {
			s.logger.Printf("takeover export failed for %s: %v", item.id, err)
			rollback()
			sendErrHeader(err)
			return
		}
		if exp.HasFD {
			ownedFDs = append(ownedFDs, exp.FD)
		}
		exported = append(exported, exportedWS{
			id:   item.id,
			w:    item.w,
			exp:  exp,
			meta: buildTakeoverWorkspaceMeta(item.w, exp),
		})
	}

	hdrBytes, err := json.Marshal(takeoverHeader{
		Version:        TakeoverProtocolVersion,
		PID:            os.Getpid(),
		WorkspaceCount: len(exported),
	})
	if err != nil {
		rollback()
		sendErrHeader(err)
		return
	}
	if err := writeTakeoverFrame(uconn, hdrBytes, nil); err != nil {
		s.logger.Printf("takeover header write failed: %v", err)
		rollback()
		return
	}

	for _, item := range exported {
		metaBytes, err := json.Marshal(item.meta)
		if err != nil {
			s.logger.Printf("takeover metadata marshal failed for %s: %v", item.id, err)
			rollback()
			return
		}
		var fds []int
		if item.exp.HasFD {
			fds = []int{item.exp.FD}
		}
		if err := writeTakeoverFrame(uconn, metaBytes, fds); err != nil {
			s.logger.Printf("takeover frame write failed for %s: %v", item.id, err)
			rollback()
			return
		}
	}

	ackBytes, strayFDs, err := readTakeoverFrame(uconn)
	closeFDs(strayFDs)
	if err != nil {
		s.logger.Printf("takeover aborted before ACK: %v", err)
		rollback()
		return
	}
	var ack takeoverAck
	if err := json.Unmarshal(ackBytes, &ack); err != nil || !ack.OK {
		reason := ack.Error
		if err != nil {
			reason = err.Error()
		}
		s.logger.Printf("takeover rejected by new supervisor: %s", reason)
		rollback()
		return
	}

	// ACK received: commit handoff without unmounting any workspace and without
	// unlinking any socket now owned by the new supervisor.
	s.mu.Lock()
	s.takenOver = true
	s.shuttingDown = true
	s.takingOver = false
	doneCh := s.takeoverDone
	s.takeoverDone = nil
	oldControls := make([]*wsControl, 0, len(exported))
	for _, item := range exported {
		if ctrl := s.controls[item.id]; ctrl != nil {
			oldControls = append(oldControls, ctrl)
			delete(s.controls, item.id)
		}
		if s.workspaces[item.id] == item.w {
			delete(s.workspaces, item.id)
		}
	}
	listener := s.listener
	s.mu.Unlock()

	if doneCh != nil {
		close(doneCh)
	}
	for _, ctrl := range oldControls {
		ctrl.close(false)
	}
	for _, item := range exported {
		provider.ReleaseAfterTakeover(item.w)
		item.w.Close()
	}
	closeFDs(ownedFDs)
	ownedFDs = nil

	// Wait for all exported and concurrently unmounting workspace watchers to
	// finish cleanup before confirming takeoverDone so no old goroutine can
	// unlink a socket after the new supervisor renames/re-attaches.
	s.waitTakeoverCleanup()

	if listener != nil {
		disableListenerUnlink(listener)
		_ = listener.Close()
	}

	if doneBytes, err := json.Marshal(takeoverDone{OK: true}); err == nil {
		_ = writeTakeoverFrame(uconn, doneBytes, nil)
	}
	s.logger.Printf("takeover ACK from pid %d: handed off %d workspace(s)", ack.PID, len(exported))
	s.signalTakeoverExit()
}

func newSupervisorWithOptions(ctx context.Context, env Env, opts SupervisorOptions) *Supervisor {
	s := NewSupervisor(ctx, env, opts.LogOut)
	s.takeoverProvider = opts.TakeoverProvider
	s.attachFunc = opts.AttachFunc
	s.verifyPeerUID = opts.VerifyPeerUID
	return s
}

// RunSupervisorWithTakeover starts a replacement mount supervisor that takes
// over live mounts from an already-running supervisor via SCM_RIGHTS FD passing.
// If no supervisor is currently running, it starts a fresh supervisor.
func (e Env) RunSupervisorWithTakeover(ctx context.Context) error {
	return e.RunSupervisorWithOptions(ctx, SupervisorOptions{Takeover: true})
}

// RunSupervisorWithOptions runs the mount supervisor with explicit options
// (takeover mode, custom provider/hooks for tests).
func (e Env) RunSupervisorWithOptions(ctx context.Context, opts SupervisorOptions) error {
	socket := SupervisorSocket(e.RuntimeDir, e.MountsRoot)
	if err := EnsureRuntimeDir(filepath.Dir(socket)); err != nil {
		return fmt.Errorf("mount supervisor runtime dir %s: %w", filepath.Dir(socket), err)
	}
	lockPath := socket + ".lock"
	unlock, err := acquireFileLock(lockPath)
	if err != nil {
		return fmt.Errorf("mount supervisor cannot lock %s: %w", lockPath, err)
	}
	unlocked := false
	releaseLock := func() {
		if !unlocked {
			unlocked = true
			unlock()
		}
	}
	defer releaseLock()

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if opts.Takeover {
		s := newSupervisorWithOptions(ctx, e, opts)
		listener, oldPID, wsIDs, err := s.performTakeover(socket)
		if err == nil {
			s.logger.Printf("took over %d workspace(s) from pid %d (pid %d), serving %s", len(wsIDs), oldPID, os.Getpid(), socket)
			releaseLock()
			if opts.OnReady != nil {
				opts.OnReady(s)
			}
			return s.runLoop(ctx, listener, socket, lockPath)
		}
		if !errors.Is(err, ErrUnreachable) {
			return err
		}
		// No existing supervisor is listening; proceed with normal fresh startup.
	} else {
		if _, err := CallSupervisor(socket, SupervisorRequest{Op: "ping"}); err == nil {
			return nil
		}
	}

	listener, err := ListenControlSocket(socket)
	if err != nil {
		return fmt.Errorf("mount supervisor cannot listen on %s: %w", socket, err)
	}
	disableListenerUnlink(listener)
	s := newSupervisorWithOptions(ctx, e, opts)
	s.mu.Lock()
	s.listener = listener
	s.mu.Unlock()
	s.logger.Printf("started (pid %d), serving %s", os.Getpid(), socket)

	go s.acceptLoop(listener)
	releaseLock()
	if opts.OnReady != nil {
		opts.OnReady(s)
	}
	return s.runLoop(ctx, listener, socket, lockPath)
}

func (s *Supervisor) performTakeover(socket string) (net.Listener, int, []string, error) {
	if err := VerifyRuntimeDir(filepath.Dir(socket)); err != nil {
		return nil, 0, nil, NewError("unsafe_runtime_dir", err.Error(), "Check runtime directory ownership and permissions (must be 0700).")
	}
	rawConn, err := net.DialTimeout("unix", socket, 2*time.Second)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	uconn, ok := rawConn.(*net.UnixConn)
	if !ok {
		_ = rawConn.Close()
		return nil, 0, nil, errors.New("takeover socket is not a Unix domain connection")
	}
	defer uconn.Close()

	if err := s.checkPeerUID(uconn); err != nil {
		return nil, 0, nil, NewError("peer_uid_mismatch", err.Error(), "Refusing takeover with a supervisor owned by a different user.")
	}
	_ = uconn.SetDeadline(time.Now().Add(defaultTakeoverTimeout))

	reqBytes, err := json.Marshal(SupervisorRequest{Op: "takeover"})
	if err != nil {
		return nil, 0, nil, err
	}
	reqBytes = append(reqBytes, '\n')
	if _, err := uconn.Write(reqBytes); err != nil {
		return nil, 0, nil, fmt.Errorf("send takeover request: %w", err)
	}

	var receivedFDs []int
	defer func() {
		closeFDs(receivedFDs)
	}()

	hdrBytes, hdrFDs, err := readTakeoverFrame(uconn)
	if len(hdrFDs) > 0 {
		closeFDs(hdrFDs)
		return nil, 0, nil, errors.New("unexpected file descriptors in takeover header")
	}
	if err != nil {
		return nil, 0, nil, fmt.Errorf("read takeover header: %w", err)
	}
	var hdr takeoverHeader
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return nil, 0, nil, fmt.Errorf("decode takeover header: %w", err)
	}
	if hdr.Error != "" {
		code := hdr.ErrorCode
		if code == "" {
			code = "takeover_failed"
		}
		return nil, 0, nil, NewError(code, hdr.Error, hdr.Hint)
	}
	if hdr.Version != TakeoverProtocolVersion {
		return nil, 0, nil, fmt.Errorf("unsupported takeover protocol version %d (want %d)", hdr.Version, TakeoverProtocolVersion)
	}
	if hdr.WorkspaceCount < 0 || hdr.WorkspaceCount > maxTakeoverWorkspaces {
		return nil, 0, nil, fmt.Errorf("invalid takeover workspace count %d", hdr.WorkspaceCount)
	}

	type receivedWS struct {
		meta TakeoverWorkspaceMeta
		fd   int
	}
	received := make([]receivedWS, 0, hdr.WorkspaceCount)
	seenIDs := make(map[string]bool, hdr.WorkspaceCount)

	sendNack := func(reason string) {
		closeFDs(receivedFDs)
		receivedFDs = nil
		if raw, err := json.Marshal(takeoverAck{OK: false, PID: os.Getpid(), Error: reason}); err == nil {
			_ = writeTakeoverFrame(uconn, raw, nil)
		}
	}

	for i := 0; i < hdr.WorkspaceCount; i++ {
		payload, fds, err := readTakeoverFrame(uconn)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("read takeover workspace %d: %w", i, err)
		}
		receivedFDs = append(receivedFDs, fds...)

		var meta TakeoverWorkspaceMeta
		if err := json.Unmarshal(payload, &meta); err != nil {
			sendNack("invalid workspace metadata: " + err.Error())
			return nil, 0, nil, fmt.Errorf("decode takeover workspace %d: %w", i, err)
		}
		if err := ValidateID(meta.Record.ID); err != nil {
			sendNack("invalid workspace id: " + meta.Record.ID)
			return nil, 0, nil, err
		}
		if seenIDs[meta.Record.ID] {
			sendNack("duplicate workspace id: " + meta.Record.ID)
			return nil, 0, nil, fmt.Errorf("duplicate workspace id %q in takeover", meta.Record.ID)
		}
		seenIDs[meta.Record.ID] = true

		fd := -1
		if meta.HasFD {
			if len(fds) != 1 {
				sendNack(fmt.Sprintf("workspace %s expected 1 fd, got %d", meta.Record.ID, len(fds)))
				return nil, 0, nil, fmt.Errorf("workspace %s expected 1 fd, got %d", meta.Record.ID, len(fds))
			}
			fd = fds[0]
		} else if len(fds) != 0 {
			sendNack(fmt.Sprintf("workspace %s expected 0 fds, got %d", meta.Record.ID, len(fds)))
			return nil, 0, nil, fmt.Errorf("workspace %s expected 0 fds, got %d", meta.Record.ID, len(fds))
		}
		received = append(received, receivedWS{meta: meta, fd: fd})
	}

	provider := s.provider()
	pooledEnv := s.pooledEnv()

	type adoptedWS struct {
		meta      TakeoverWorkspaceMeta
		w         *AttachedWorkspace
		listener  net.Listener
		tmpPath   string
		finalPath string
		ctrl      *wsControl
		renamed   bool
	}
	adopted := make([]*adoptedWS, 0, len(received))

	var supListener net.Listener
	var supTmpPath string
	committed := false
	cleanedUp := false
	cleanupAdopted := func() {
		if cleanedUp {
			return
		}
		cleanedUp = true
		s.mu.Lock()
		for _, a := range adopted {
			if s.workspaces[a.meta.Record.ID] == a.w {
				delete(s.workspaces, a.meta.Record.ID)
			}
			delete(s.controls, a.meta.Record.ID)
		}
		if s.listener == supListener {
			s.listener = nil
		}
		s.mu.Unlock()
		for _, a := range adopted {
			if a.listener != nil {
				_ = a.listener.Close()
			}
			if !a.renamed && a.tmpPath != "" {
				_ = os.Remove(a.tmpPath)
			}
			// Detach without unmounting so the old supervisor can roll back cleanly.
			provider.ReleaseAfterTakeover(a.w)
			a.w.Close()
		}
		if !committed && supListener != nil {
			_ = supListener.Close()
			if supTmpPath != "" {
				_ = os.Remove(supTmpPath)
			}
		}
		closeFDs(receivedFDs)
		receivedFDs = nil
	}
	defer func() {
		if !committed {
			cleanupAdopted()
		}
	}()

	abortAndNack := func(reason string) {
		// Always detach/close all adopted handles and received FDs BEFORE
		// sending NACK so the old supervisor never resumes while the new
		// supervisor still reads from the same mount FD.
		cleanupAdopted()
		sendNack(reason)
	}

	// Pre-validate every target socket path before adopting or committing.
	if err := verifySocketReplaceTarget(socket); err != nil {
		abortAndNack("invalid supervisor socket target: " + err.Error())
		return nil, 0, nil, err
	}
	for _, item := range received {
		finalPath := ControlPath(s.env.RuntimeDir, item.meta.Record.ID)
		if err := verifySocketReplaceTarget(finalPath); err != nil {
			abortAndNack("invalid workspace control socket target " + item.meta.Record.ID + ": " + err.Error())
			return nil, 0, nil, err
		}
	}

	supListener, supTmpPath, err = listenTempControlSocket(filepath.Dir(socket))
	if err != nil {
		abortAndNack("bind replacement supervisor socket: " + err.Error())
		return nil, 0, nil, fmt.Errorf("bind replacement supervisor socket: %w", err)
	}

	for _, item := range received {
		w, err := provider.Adopt(s.ctx, pooledEnv, item.meta, item.fd, s.logf)
		if err != nil {
			abortAndNack("adopt " + item.meta.Record.ID + ": " + err.Error())
			return nil, 0, nil, fmt.Errorf("adopt workspace %s: %w", item.meta.Record.ID, err)
		}
		wsListener, wsTmpPath, err := listenTempControlSocket(s.env.RuntimeDir)
		if err != nil {
			provider.ReleaseAfterTakeover(w)
			w.Close()
			abortAndNack("bind workspace control socket " + item.meta.Record.ID + ": " + err.Error())
			return nil, 0, nil, fmt.Errorf("bind workspace control socket %s: %w", item.meta.Record.ID, err)
		}
		finalPath := ControlPath(s.env.RuntimeDir, item.meta.Record.ID)
		adopted = append(adopted, &adoptedWS{
			meta:      item.meta,
			w:         w,
			listener:  wsListener,
			tmpPath:   wsTmpPath,
			finalPath: finalPath,
			ctrl:      &wsControl{listener: wsListener, socketPath: wsTmpPath},
		})
	}

	// Register workspaces and start accept loops on temp sockets BEFORE sending
	// ACK, without touching any live socket paths on disk yet.
	s.mu.Lock()
	s.listener = supListener
	wsIDs := make([]string, 0, len(adopted))
	for _, a := range adopted {
		s.workspaces[a.meta.Record.ID] = a.w
		s.controls[a.meta.Record.ID] = a.ctrl
		wsIDs = append(wsIDs, a.meta.Record.ID)
	}
	if len(adopted) == 0 {
		s.idleSince = time.Now()
	}
	s.mu.Unlock()

	for _, a := range adopted {
		go ServeMountControl(a.listener, s.wrapWorkspaceHandle(a.w))
	}
	go s.acceptLoop(supListener)

	// Two-phase commit: send ACK and require explicit takeoverDone{OK: true}
	// from the old supervisor BEFORE replacing any live socket paths on disk.
	// If the old supervisor timed out or disconnected before committing, we
	// abort cleanly without split-brain or touching existing sockets.
	ackBytes, err := json.Marshal(takeoverAck{OK: true, PID: os.Getpid()})
	if err != nil {
		cleanupAdopted()
		return nil, 0, nil, fmt.Errorf("marshal takeover ACK: %w", err)
	}
	if err := writeTakeoverFrame(uconn, ackBytes, nil); err != nil {
		cleanupAdopted()
		return nil, 0, nil, fmt.Errorf("send takeover ACK: %w", err)
	}

	_ = uconn.SetReadDeadline(time.Now().Add(defaultTakeoverTimeout))
	doneBytes, doneFDs, err := readTakeoverFrame(uconn)
	closeFDs(doneFDs)
	if err != nil {
		cleanupAdopted()
		return nil, 0, nil, fmt.Errorf("old supervisor did not confirm takeover: %w", err)
	}
	var done takeoverDone
	if err := json.Unmarshal(doneBytes, &done); err != nil || !done.OK {
		cleanupAdopted()
		if err != nil {
			return nil, 0, nil, fmt.Errorf("decode takeover confirmation: %w", err)
		}
		return nil, 0, nil, errors.New("old supervisor rejected takeover confirmation")
	}

	// Old supervisor is now detached, drained, and closed without unlinking.
	// Atomically swap per-workspace control sockets and the supervisor socket.
	for _, a := range adopted {
		if err := os.Rename(a.tmpPath, a.finalPath); err != nil {
			return nil, 0, nil, fmt.Errorf("replace control socket %s: %w", a.meta.Record.ID, err)
		}
		a.renamed = true
		s.mu.Lock()
		a.ctrl.socketPath = a.finalPath
		s.mu.Unlock()
	}
	if err := os.Rename(supTmpPath, socket); err != nil {
		return nil, 0, nil, fmt.Errorf("replace supervisor socket: %w", err)
	}

	committed = true
	s.mu.Lock()
	s.done.Add(len(adopted))
	s.mu.Unlock()
	for _, a := range adopted {
		go s.watchWorkspace(a.meta.Record.ID, a.meta.Record.MountPath, a.w)
	}

	return supListener, hdr.PID, wsIDs, nil
}

// RestartSupervisor gracefully restarts a running mount supervisor by spawning
// a replacement `gs mountd --takeover` process and waiting for the handoff.
// If no supervisor is currently running, it returns TakeoverResult{TookOver: false}, nil.
func (e Env) RestartSupervisor(ctx context.Context) (TakeoverResult, error) {
	socket := SupervisorSocket(e.RuntimeDir, e.MountsRoot)
	ping, err := CallSupervisor(socket, SupervisorRequest{Op: "ping"})
	if errors.Is(err, ErrUnreachable) {
		return TakeoverResult{TookOver: false}, nil
	}
	if err != nil {
		return TakeoverResult{}, err
	}
	oldPID := ping.PID

	exe, err := os.Executable()
	if err != nil {
		return TakeoverResult{}, err
	}
	logPath := e.supervisorLog()
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return TakeoverResult{}, err
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return TakeoverResult{}, err
	}
	defer logFile.Close()

	cmd := exec.Command(exe, "mountd", "--takeover")
	cmd.Env = os.Environ()
	if e.Home != "" {
		cmd.Env = append(cmd.Env, "HOME="+e.Home)
		cmd.Env = append(cmd.Env, "XDG_RUNTIME_DIR="+filepath.Dir(socket))
	}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return TakeoverResult{}, err
	}

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	deadline := time.NewTimer(defaultTakeoverTimeout)
	defer deadline.Stop()
	backoff := 10 * time.Millisecond
	const maxBackoff = 100 * time.Millisecond
	poll := time.NewTimer(backoff)
	defer poll.Stop()

	for {
		if rep, pingErr := CallSupervisor(socket, SupervisorRequest{Op: "ping"}); pingErr == nil && rep.PID != oldPID {
			_ = cmd.Process.Release()
			listRep, _ := CallSupervisor(socket, SupervisorRequest{Op: "list"})
			return TakeoverResult{
				OldPID:     oldPID,
				NewPID:     rep.PID,
				Workspaces: listRep.Workspaces,
				TookOver:   true,
			}, nil
		}
		select {
		case <-ctx.Done():
			return TakeoverResult{}, ctx.Err()
		case waitErr := <-exited:
			if rep, pingErr := CallSupervisor(socket, SupervisorRequest{Op: "ping"}); pingErr == nil && rep.PID != oldPID {
				listRep, _ := CallSupervisor(socket, SupervisorRequest{Op: "list"})
				return TakeoverResult{
					OldPID:     oldPID,
					NewPID:     rep.PID,
					Workspaces: listRep.Workspaces,
					TookOver:   true,
				}, nil
			}
			return TakeoverResult{}, NewError(
				"takeover_failed",
				fmt.Sprintf("replacement mount supervisor exited (%v): %s", waitErr, daemonLogTail(logPath, 5)),
				"See "+logPath+".",
			)
		case <-deadline.C:
			return TakeoverResult{}, NewError(
				"takeover_timeout",
				"replacement mount supervisor did not complete takeover within "+defaultTakeoverTimeout.String()+": "+daemonLogTail(logPath, 5),
				"See "+logPath+".",
			)
		case <-poll.C:
			backoff = min(backoff*2, maxBackoff)
			poll.Reset(backoff)
		}
	}
}

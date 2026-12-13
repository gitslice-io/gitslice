//go:build linux || darwin

package mountd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"gitslice.io/gitslice/client/fusefs"
	"golang.org/x/sys/unix"
)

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

//go:build linux || darwin

package mountd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"google.golang.org/grpc"
)

const (
	defaultIdleTimeout = time.Minute
	defaultMaxInodes   = 100000
)

var (
	defaultPruneInterval   = 5 * time.Minute
	defaultInodeGCInterval = 2 * time.Minute
)

func configuredMaxInodes() int {
	raw := strings.TrimSpace(os.Getenv("GS_MOUNT_MAX_INODES"))
	if raw == "" {
		return defaultMaxInodes
	}
	if strings.EqualFold(raw, "off") || strings.EqualFold(raw, "none") {
		return 0
	}
	if n, err := strconv.Atoi(raw); err == nil {
		if n <= 0 {
			return 0
		}
		return n
	}
	return defaultMaxInodes
}

func idleTimeout() time.Duration {
	if value := os.Getenv("GS_MOUNTD_IDLE"); value != "" {
		if d, err := time.ParseDuration(value); err == nil && d > 0 {
			return d
		}
	}
	return defaultIdleTimeout
}

// ListenMountControl listens on workspace id's control socket under runtimeDir.
func ListenMountControl(runtimeDir, id string) (net.Listener, func()) {
	if err := ValidateID(id); err != nil {
		return nil, func() {}
	}
	socket := ControlPath(runtimeDir, id)
	listener, err := ListenControlSocket(socket)
	if err != nil {
		return nil, func() {}
	}
	return listener, func() {
		_ = listener.Close()
		_ = os.Remove(socket)
	}
}

// ServeMountControl accepts peer-verified JSON control requests on listener.
func ServeMountControl(listener net.Listener, handle func(ControlRequest) ControlReply) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		go func(conn net.Conn) {
			defer conn.Close()
			if err := VerifyPeerUID(conn); err != nil {
				return
			}
			_ = conn.SetDeadline(time.Now().Add(5 * time.Minute))
			var req ControlRequest
			if err := json.NewDecoder(conn).Decode(&req); err != nil {
				return
			}
			_ = json.NewEncoder(conn).Encode(handle(req))
		}(conn)
	}
}

// ServeMount serves one lazy workspace in the foreground until unmounted.
func (e Env) ServeMount(ctx context.Context, rec Record, debug bool, ready func()) error {
	if _, err := CallDaemon(e.RuntimeDir, rec.ID, ControlRequest{Op: "status"}); err == nil {
		return NewError("already_mounted", "lazy workspace "+rec.ID+" is already mounted", "Run gs mount list, or gs unmount it first.")
	}
	w, err := e.AttachWorkspace(ctx, rec, debug, func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, format+"\n", args...)
	})
	if err != nil {
		return err
	}
	defer w.Close()
	listener, closeListener := ListenMountControl(e.RuntimeDir, rec.ID)
	defer closeListener()
	if listener != nil {
		go ServeMountControl(listener, w.Handle)
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-signals:
			w.Unmount()
		case <-ctx.Done():
			w.Unmount()
		case <-stop:
		}
	}()
	if ready != nil {
		ready()
	}
	w.Wait()
	return nil
}

// AttachViaSupervisor attaches rec through the background mount supervisor,
// starting it if none is running.
func (e Env) AttachViaSupervisor(rec Record) error {
	socket := SupervisorSocket(e.RuntimeDir, e.MountsRoot)
	_, err := CallSupervisor(socket, SupervisorRequest{Op: "attach", ID: rec.ID})
	if errors.Is(err, ErrUnreachable) {
		if err := e.startSupervisor(socket); err != nil {
			return err
		}
		_, err = CallSupervisor(socket, SupervisorRequest{Op: "attach", ID: rec.ID})
	}
	if err != nil {
		return err
	}
	if !IsMounted(rec.MountPath) {
		return NewError("mount_failed", "the mount supervisor attached "+rec.MountPath+" but it is not mounted", "See "+e.supervisorLog()+".")
	}
	return nil
}

func (e Env) supervisorLog() string { return filepath.Join(e.MountsRoot, "mountd.log") }

func (e Env) startSupervisor(socket string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	logPath := e.supervisorLog()
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return err
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	cmd := exec.Command(exe, "mountd")
	cmd.Env = os.Environ()
	if e.Home != "" {
		cmd.Env = append(cmd.Env, "HOME="+e.Home)
		cmd.Env = append(cmd.Env, "XDG_RUNTIME_DIR="+filepath.Dir(socket))
	}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	backoff := 10 * time.Millisecond
	const maxBackoff = 100 * time.Millisecond
	poll := time.NewTimer(backoff)
	defer poll.Stop()
	for {
		if _, err := CallSupervisor(socket, SupervisorRequest{Op: "ping"}); err == nil {
			_ = cmd.Process.Release()
			return nil
		}
		select {
		case err := <-exited:
			if _, pingErr := CallSupervisor(socket, SupervisorRequest{Op: "ping"}); pingErr == nil {
				return nil
			}
			return NewError("mount_failed", fmt.Sprintf("the mount supervisor exited (%v): %s", err, daemonLogTail(logPath, 5)), "See "+logPath+".")
		case <-deadline.C:
			return NewError("mount_failed", "the mount supervisor did not start within 15 s: "+daemonLogTail(logPath, 5), "See "+logPath+".")
		case <-poll.C:
			backoff = min(backoff*2, maxBackoff)
			poll.Reset(backoff)
		}
	}
}

func daemonLogTail(path string, n int) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}

// ForceUnmount unmounts dir when its FUSE daemon is gone.
func ForceUnmount(dir string) error {
	var cmd *exec.Cmd
	if runtime.GOOS == "darwin" {
		if err := exec.Command("umount", dir).Run(); err == nil {
			return nil
		}
		cmd = exec.Command("diskutil", "unmount", "force", dir)
	} else if path, err := exec.LookPath("fusermount3"); err == nil {
		cmd = exec.Command(path, "-u", dir)
	} else {
		cmd = exec.Command("fusermount", "-u", dir)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return errors.New(strings.TrimSpace(string(out)))
	}
	return nil
}

type connPoolKey struct {
	serverAddr string
	insecure   bool
}

type pooledConn struct {
	conn *grpc.ClientConn
	refs int
}

type connPool struct {
	mu    sync.Mutex
	conns map[connPoolKey]*pooledConn
}

func (p *connPool) acquire(dial func(string, bool) (*grpc.ClientConn, error), serverAddr string, insecure bool) (*grpc.ClientConn, error) {
	key := connPoolKey{serverAddr: serverAddr, insecure: insecure}
	p.mu.Lock()
	if entry := p.conns[key]; entry != nil {
		entry.refs++
		conn := entry.conn
		p.mu.Unlock()
		return conn, nil
	}
	p.mu.Unlock()

	conn, err := dial(serverAddr, insecure)
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	if existing := p.conns[key]; existing != nil {
		existing.refs++
		shared := existing.conn
		p.mu.Unlock()
		if conn != nil {
			_ = conn.Close()
		}
		return shared, nil
	}
	if p.conns == nil {
		p.conns = map[connPoolKey]*pooledConn{}
	}
	p.conns[key] = &pooledConn{conn: conn, refs: 1}
	p.mu.Unlock()
	return conn, nil
}

func (p *connPool) release(serverAddr string, insecure bool, conn *grpc.ClientConn) {
	key := connPoolKey{serverAddr: serverAddr, insecure: insecure}
	p.mu.Lock()
	entry := p.conns[key]
	var toClose *grpc.ClientConn
	if entry != nil && entry.conn == conn {
		entry.refs--
		if entry.refs <= 0 {
			delete(p.conns, key)
			toClose = entry.conn
		}
	} else {
		toClose = conn
	}
	p.mu.Unlock()
	if toClose != nil {
		_ = toClose.Close()
	}
}

// Supervisor serves multiple mounted lazy workspaces in one background process.
type Supervisor struct {
	env              Env
	ctx              context.Context
	logger           *log.Logger
	attachFunc       func(ctx context.Context, rec Record, debug bool, logf func(format string, args ...any)) (*AttachedWorkspace, error)
	takeoverProvider TakeoverProvider
	verifyPeerUID    func(net.Conn) error
	pruneInterval    time.Duration
	gcInterval       time.Duration
	maxInodes        int
	pool             connPool

	mu           sync.Mutex
	listener     net.Listener
	workspaces   map[string]*AttachedWorkspace
	controls     map[string]*wsControl
	attaching    map[string]bool
	unmounting   map[string]bool
	shuttingDown bool
	takingOver   bool
	takenOver    bool
	takeoverDone chan struct{}
	takeoverExit chan struct{}
	exitOnce     sync.Once
	idleSince    time.Time
	done         sync.WaitGroup
	attachingWG  sync.WaitGroup
	ctrlWG       sync.WaitGroup
}

type wsControl struct {
	listener   net.Listener
	socketPath string
	closeOnce  sync.Once
}

func (c *wsControl) close(unlink bool) {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		if c.listener != nil {
			if !unlink {
				disableListenerUnlink(c.listener)
			}
			_ = c.listener.Close()
		}
		if unlink && c.socketPath != "" {
			_ = os.Remove(c.socketPath)
		}
	})
}

func disableListenerUnlink(l net.Listener) {
	if ul, ok := l.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
}

// NewSupervisor creates a Supervisor for unit tests or in-process runs.
func NewSupervisor(ctx context.Context, env Env, logOut io.Writer) *Supervisor {
	if logOut == nil {
		logOut = os.Stderr
	}
	return &Supervisor{
		env:          env,
		ctx:          ctx,
		logger:       log.New(logOut, "mountd: ", log.LstdFlags),
		maxInodes:    configuredMaxInodes(),
		workspaces:   map[string]*AttachedWorkspace{},
		controls:     map[string]*wsControl{},
		attaching:    map[string]bool{},
		unmounting:   map[string]bool{},
		takeoverExit: make(chan struct{}),
		idleSince:    time.Now(),
	}
}

func (s *Supervisor) pooledEnv() Env {
	env := s.env
	if env.DialLazy != nil {
		baseDial := env.DialLazy
		env.DialLazy = func(serverAddr string, insecure bool) (*grpc.ClientConn, error) {
			return s.pool.acquire(baseDial, serverAddr, insecure)
		}
		env.releaseConn = func(serverAddr string, insecure bool, conn *grpc.ClientConn) {
			s.pool.release(serverAddr, insecure, conn)
		}
	}
	return env
}

func (s *Supervisor) startPruneLoop(ctx context.Context, stop <-chan struct{}) {
	interval := s.pruneInterval
	if interval <= 0 {
		interval = defaultPruneInterval
	}
	var running atomic.Bool
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			case <-ticker.C:
				if !running.CompareAndSwap(false, true) {
					continue
				}
				go func() {
					defer running.Store(false)
					s.env.PruneObjectCache()
				}()
			}
		}
	}()
}

func (s *Supervisor) pruneInodesOnce(maxInodes int) int {
	if maxInodes <= 0 {
		return 0
	}
	s.mu.Lock()
	if s.shuttingDown || s.takingOver || s.takenOver || len(s.workspaces) == 0 {
		s.mu.Unlock()
		return 0
	}
	type wsItem struct {
		id string
		w  *AttachedWorkspace
	}
	items := make([]wsItem, 0, len(s.workspaces))
	for id, w := range s.workspaces {
		if w != nil && !s.unmounting[id] {
			items = append(items, wsItem{id: id, w: w})
		}
	}
	s.mu.Unlock()

	total := 0
	for _, item := range items {
		pruner, ok := item.w.mounted.(inodePruner)
		if !ok || pruner == nil {
			continue
		}
		active := pruner.ActiveInodes()
		if active <= maxInodes {
			continue
		}
		evicted := pruner.PruneInodes(maxInodes)
		if evicted > 0 {
			total += evicted
			s.logger.Printf("inode GC for %s: active=%d limit=%d enqueued_evictions=%d", item.id, active, maxInodes, evicted)
		}
	}
	return total
}

func (s *Supervisor) startInodeGCLoop(ctx context.Context, stop <-chan struct{}) {
	maxInodes := s.maxInodes
	if maxInodes <= 0 {
		return
	}
	interval := s.gcInterval
	if interval <= 0 {
		interval = envDuration("GS_MOUNT_GC_INTERVAL", defaultInodeGCInterval)
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			case <-ticker.C:
				s.pruneInodesOnce(maxInodes)
			}
		}
	}()
}

// RunSupervisor runs the mount supervisor until ctx ends, a signal arrives, or
// it has been idle for idleTimeout.
func (e Env) RunSupervisor(ctx context.Context) error {
	return e.RunSupervisorWithOptions(ctx, SupervisorOptions{})
}

func (s *Supervisor) acceptLoop(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		go s.serve(conn)
	}
}

func (s *Supervisor) runLoop(ctx context.Context, listener net.Listener, socket, lockPath string) error {
	pruneStop := make(chan struct{})
	defer close(pruneStop)
	if s.env.PruneObjectCache != nil {
		s.startPruneLoop(ctx, pruneStop)
	}
	s.startInodeGCLoop(ctx, pruneStop)

	idle := idleTimeout()
	tick := time.NewTicker(min(idle/4, time.Second))
	defer tick.Stop()
loop:
	for {
		select {
		case <-s.takeoverExit:
			break loop
		case <-ctx.Done():
			waitDeadline := time.Now().Add(defaultTakeoverTimeout)
			s.mu.Lock()
			for s.takingOver {
				ch := s.takeoverDone
				s.mu.Unlock()
				remaining := time.Until(waitDeadline)
				if ch == nil || remaining <= 0 {
					s.mu.Lock()
					break
				}
				timer := time.NewTimer(remaining)
				select {
				case <-ch:
					timer.Stop()
				case <-timer.C:
					s.mu.Lock()
					goto shutdownAfterCtx
				}
				s.mu.Lock()
			}
		shutdownAfterCtx:
			if s.takenOver {
				s.mu.Unlock()
				break loop
			}
			s.shuttingDown = true
			s.mu.Unlock()
			break loop
		case <-tick.C:
			s.mu.Lock()
			quiet := !s.takingOver && !s.takenOver && len(s.workspaces) == 0 && len(s.attaching) == 0 && time.Since(s.idleSince) >= idle
			if quiet {
				s.shuttingDown = true
			}
			s.mu.Unlock()
			if quiet {
				s.logger.Printf("nothing mounted for %s, exiting", idle)
				break loop
			}
		}
	}

	s.mu.Lock()
	wasTakenOver := s.takenOver
	s.mu.Unlock()
	if wasTakenOver {
		// The new supervisor holds lockPath and owns socket and every live mount.
		// Never acquire lockPath, never unlink socket, and never unmount!
		disableListenerUnlink(listener)
		_ = listener.Close()
		s.waitTakeoverCleanup()
		s.logger.Printf("handed off mounts to replacement supervisor, exiting")
		return nil
	}

	if shutdownUnlock, lockErr := acquireFileLock(lockPath); lockErr == nil {
		disableListenerUnlink(listener)
		_ = listener.Close()
		_ = os.Remove(socket)
		shutdownUnlock()
	} else {
		disableListenerUnlink(listener)
		_ = listener.Close()
		_ = os.Remove(socket)
	}
	s.unmountAll()
	return nil
}

func (s *Supervisor) signalTakeoverExit() {
	s.exitOnce.Do(func() {
		if s.takeoverExit != nil {
			close(s.takeoverExit)
		}
	})
}

func (s *Supervisor) waitTakeoverCleanup() {
	finished := make(chan struct{})
	go func() {
		s.attachingWG.Wait()
		s.ctrlWG.Wait()
		s.done.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(15 * time.Second):
		s.logger.Printf("some takeover cleanup goroutines were still finishing on exit")
	}
}

func (s *Supervisor) logf(format string, args ...any) { s.logger.Printf(format, args...) }

func (s *Supervisor) checkPeerUID(conn net.Conn) error {
	if s.verifyPeerUID != nil {
		return s.verifyPeerUID(conn)
	}
	return VerifyPeerUID(conn)
}

func (s *Supervisor) serve(conn net.Conn) {
	defer conn.Close()
	if err := s.checkPeerUID(conn); err != nil {
		s.logger.Printf("rejected control connection: %v", err)
		return
	}
	_ = conn.SetDeadline(time.Now().Add(time.Minute))
	var req SupervisorRequest
	if err := json.NewDecoder(conn).Decode(&req); err != nil {
		return
	}
	if req.Op == "takeover" {
		s.serveTakeover(conn)
		return
	}
	_ = json.NewEncoder(conn).Encode(s.Handle(req))
}

func (s *Supervisor) Handle(req SupervisorRequest) (reply SupervisorReply) {
	defer func() {
		if p := recover(); p != nil {
			s.logger.Printf("panic handling %s: %v", req.Op, p)
			reply = SupervisorReply{PID: os.Getpid(), Error: fmt.Sprintf("internal error: %v", p)}
		}
	}()
	switch req.Op {
	case "ping":
		return SupervisorReply{PID: os.Getpid()}
	case "list":
		s.mu.Lock()
		defer s.mu.Unlock()
		ids := make([]string, 0, len(s.workspaces))
		for id := range s.workspaces {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		return SupervisorReply{PID: os.Getpid(), Workspaces: ids}
	case "attach":
		return s.Attach(req.ID)
	}
	return SupervisorReply{PID: os.Getpid(), Error: "unknown request " + req.Op}
}

func supervisorError(err error) SupervisorReply {
	reply := SupervisorReply{PID: os.Getpid(), Error: err.Error()}
	var mErr *Error
	if errors.As(err, &mErr) {
		reply.ErrorCode, reply.Error, reply.Hint = mErr.Code, mErr.Message, mErr.Hint
	}
	return reply
}

func (s *Supervisor) wrapWorkspaceHandle(w *AttachedWorkspace) func(ControlRequest) ControlReply {
	return func(req ControlRequest) ControlReply {
		s.mu.Lock()
		if s.takingOver || s.takenOver {
			s.mu.Unlock()
			return ControlReply{PID: os.Getpid(), Error: "mount supervisor is restarting; retry"}
		}
		s.ctrlWG.Add(1)
		s.mu.Unlock()
		defer s.ctrlWG.Done()
		return w.Handle(req)
	}
}

// Attach mounts the workspace named by id and serves it until unmounted.
func (s *Supervisor) Attach(id string) SupervisorReply {
	if err := ValidateID(id); err != nil {
		return supervisorError(NewError("invalid_workspace_id", "invalid lazy workspace id", "Run gs mount list."))
	}
	s.mu.Lock()
	if s.shuttingDown {
		s.mu.Unlock()
		return supervisorError(NewError("supervisor_shutting_down", "mount supervisor is shutting down", "Retry the command to start a new mount supervisor."))
	}
	if s.takingOver || s.takenOver {
		s.mu.Unlock()
		return supervisorError(NewError("supervisor_taking_over", "mount supervisor is restarting", "Retry the command in a moment."))
	}
	if s.workspaces[id] != nil || s.attaching[id] {
		s.mu.Unlock()
		return SupervisorReply{PID: os.Getpid(), ErrorCode: "already_mounted", Error: "lazy workspace " + id + " is already mounted", Hint: "Run gs mount list, or gs unmount it first."}
	}
	s.attaching[id] = true
	s.attachingWG.Add(1)
	s.mu.Unlock()
	finish := func() {
		s.mu.Lock()
		delete(s.attaching, id)
		s.mu.Unlock()
		s.attachingWG.Done()
	}

	rec, err := ReadRecord(s.env.MountsRoot, id)
	if err != nil {
		finish()
		return supervisorError(NewError("not_a_lazy_workspace", "no lazy workspace "+id, "Run gs mount list."))
	}
	s.mu.Lock()
	if s.shuttingDown {
		s.mu.Unlock()
		finish()
		return supervisorError(NewError("supervisor_shutting_down", "mount supervisor is shutting down", "Retry the command to start a new mount supervisor."))
	}
	if s.takingOver || s.takenOver {
		s.mu.Unlock()
		finish()
		return supervisorError(NewError("supervisor_taking_over", "mount supervisor is restarting", "Retry the command in a moment."))
	}
	s.mu.Unlock()

	if _, err := CallDaemon(s.env.RuntimeDir, id, ControlRequest{Op: "status"}); err == nil {
		finish()
		return SupervisorReply{PID: os.Getpid(), ErrorCode: "already_mounted", Error: "lazy workspace " + id + " is already mounted", Hint: "Run gs mount list, or gs unmount it first."}
	}

	attachFn := s.attachFunc
	if attachFn == nil {
		pooledEnv := s.pooledEnv()
		attachFn = pooledEnv.AttachWorkspace
	}
	w, err := attachFn(s.ctx, rec, false, s.logf)
	if err != nil {
		finish()
		s.logger.Printf("cannot mount %s at %s: %v", id, rec.MountPath, err)
		return supervisorError(err)
	}
	listener, _ := ListenMountControl(s.env.RuntimeDir, id)
	var ctrl *wsControl
	if listener != nil {
		disableListenerUnlink(listener)
		ctrl = &wsControl{listener: listener, socketPath: ControlPath(s.env.RuntimeDir, id)}
	}
	s.mu.Lock()
	if s.shuttingDown || s.takingOver || s.takenOver {
		code, msg, hint := "supervisor_shutting_down", "mount supervisor is shutting down", "Retry the command to start a new mount supervisor."
		if s.takingOver || s.takenOver {
			code, msg, hint = "supervisor_taking_over", "mount supervisor is restarting", "Retry the command in a moment."
		}
		delete(s.attaching, id)
		s.mu.Unlock()
		ctrl.close(true)
		w.Unmount()
		w.Wait()
		w.Close()
		s.attachingWG.Done()
		s.logger.Printf("aborted mount of %s at %s during %s", id, rec.MountPath, code)
		return supervisorError(NewError(code, msg, hint))
	}
	s.workspaces[id] = w
	if ctrl != nil {
		s.controls[id] = ctrl
	}
	delete(s.attaching, id)
	s.done.Add(1)
	s.mu.Unlock()
	s.attachingWG.Done()
	if listener != nil {
		go ServeMountControl(listener, s.wrapWorkspaceHandle(w))
	}
	s.logger.Printf("mounted %s:%s (%s) at %s", rec.Account, rec.Slice, id, rec.MountPath)
	go s.watchWorkspace(id, rec.MountPath, w)
	return SupervisorReply{PID: os.Getpid()}
}

func (s *Supervisor) watchWorkspace(id, mountPath string, w *AttachedWorkspace) {
	defer s.done.Done()
	for {
		w.Wait()
		s.mu.Lock()
		if s.takingOver {
			ch := s.takeoverDone
			s.mu.Unlock()
			if ch != nil {
				<-ch
			}
			s.mu.Lock()
			if s.takenOver || s.workspaces[id] != w {
				ctrl := s.controls[id]
				delete(s.controls, id)
				if s.workspaces[id] == w {
					delete(s.workspaces, id)
				}
				s.mu.Unlock()
				ctrl.close(false)
				return
			}
			// Takeover aborted/rolled back; resume waiting on the restored workspace.
			s.mu.Unlock()
			continue
		}
		if s.takenOver || s.workspaces[id] != w {
			ctrl := s.controls[id]
			delete(s.controls, id)
			if s.workspaces[id] == w {
				delete(s.workspaces, id)
			}
			s.mu.Unlock()
			ctrl.close(false)
			return
		}
		s.unmounting[id] = true
		s.mu.Unlock()

		w.Close()

		s.mu.Lock()
		delete(s.unmounting, id)
		ctrl := s.controls[id]
		delete(s.controls, id)
		if s.workspaces[id] == w {
			delete(s.workspaces, id)
		}
		if len(s.workspaces) == 0 {
			s.idleSince = time.Now()
		}
		s.mu.Unlock()

		ctrl.close(true)
		s.logger.Printf("unmounted %s from %s", id, mountPath)
		return
	}
}

func (s *Supervisor) unmountAll() {
	s.mu.Lock()
	s.shuttingDown = true
	if s.takenOver {
		s.mu.Unlock()
		s.waitTakeoverCleanup()
		return
	}
	all := make([]*AttachedWorkspace, 0, len(s.workspaces))
	for _, w := range s.workspaces {
		all = append(all, w)
	}
	s.mu.Unlock()
	for _, w := range all {
		w.Unmount()
	}
	finished := make(chan struct{})
	go func() {
		s.attachingWG.Wait()
		s.done.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(15 * time.Second):
		s.logger.Printf("some workspaces were still busy when the supervisor stopped")
	}
}

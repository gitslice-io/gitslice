package runnerd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/cli/internal/transfer"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/checks"
	"gitslice.io/gitslice/contracts/edgeclient"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// HostCallbacks wires CLI-owned operations (dialing, TransferManager batch
// fetch, and confined file writes) into Daemon.
type HostCallbacks struct {
	ServerAddr string
	Token      string
	Home       string
	Insecure   bool
	Version    string
	Stdout     io.Writer
	Stderr     io.Writer

	Dial                func(ctx context.Context, addr string) (*grpc.ClientConn, error)
	DialStream          func(ctx context.Context, addr string) (*grpc.ClientConn, error)
	DialLazy            func(addr string, insecure bool) (*grpc.ClientConn, error)
	AuthContext         func(ctx context.Context) context.Context
	UsesNonLoopbackTLS  func(addr string) bool
	InsecureFromContext func(ctx context.Context) bool
	EnvServerAddr       func() string

	ObjectCache     func() (*clientcache.ObjectCache, error)
	FetchCheckBatch BatchFetcherFunc
	CheckTreeWriter CheckTreeWriter
	ReportOnline    func(daemonID string) error
}

// Host is an alias for HostCallbacks.
type Host = HostCallbacks

func (h HostCallbacks) stderr() io.Writer {
	if h.Stderr != nil {
		return h.Stderr
	}
	return io.Discard
}

func (h HostCallbacks) stdout() io.Writer {
	if h.Stdout != nil {
		return h.Stdout
	}
	return io.Discard
}

func (h HostCallbacks) dial(ctx context.Context, addr string) (*grpc.ClientConn, error) {
	if h.Dial != nil {
		return h.Dial(ctx, addr)
	}
	if IsLoopbackDialAddr(addr) {
		return grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}
	return nil, fmt.Errorf("runner dial callback is not configured")
}

func (h HostCallbacks) dialStream(ctx context.Context, addr string) (*grpc.ClientConn, error) {
	if h.DialStream != nil {
		return h.DialStream(ctx, addr)
	}
	return h.dial(ctx, addr)
}

func (h HostCallbacks) dialLazy(addr string) (*grpc.ClientConn, error) {
	if h.DialLazy != nil {
		return h.DialLazy(addr, h.Insecure)
	}
	return h.dial(context.Background(), addr)
}

func (h HostCallbacks) authContext(ctx context.Context) context.Context {
	if h.AuthContext != nil {
		return h.AuthContext(ctx)
	}
	if tok := strings.TrimSpace(h.Token); tok != "" {
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+tok)
	}
	return ctx
}

func (h HostCallbacks) usesNonLoopbackTLS(addr string) bool {
	if h.UsesNonLoopbackTLS != nil {
		return h.UsesNonLoopbackTLS(addr)
	}
	return strings.TrimSpace(addr) != "" && !IsLoopbackDialAddr(addr) && !h.Insecure
}

func (h HostCallbacks) insecureFromContext(ctx context.Context) bool {
	if h.InsecureFromContext != nil {
		return h.InsecureFromContext(ctx)
	}
	return h.Insecure
}

func (h HostCallbacks) objectCache() (*clientcache.ObjectCache, error) {
	if h.ObjectCache != nil {
		return h.ObjectCache()
	}
	return clientcache.New(clientcache.DefaultRoot(h.Home, os.Getenv))
}

// Daemon supervises standby polling and CI/automation check runs.
type Daemon struct {
	Host                 HostCallbacks
	BaseCtx              context.Context
	WorkingDir           string
	SendQueue            *SendQueue
	Name                 string   // registered daemon name, as given
	Runtime              string   // registered runtime ("automation" or "events")
	EventsOnly           bool     // listen for push events only; never execute CI checks
	Labels               []string // optional runner labels (--label / GITSLICE_RUNNER_LABELS)
	AgentHarnesses       []string // local coding agent CLIs opted in via --agent-harness
	AgentSandbox         string   // "host" (default) or "container"
	AgentRuntime         string   // container runtime preference for --agent-sandbox container
	AgentImage           string   // default container image for --agent-sandbox container
	AgentPassEnv         []string // extra host env keys allowed for sandboxed agents
	AgentEgressAllow     []string // extra allowed egress hosts for the sandbox proxy
	AgentProxy           bool     // enables host-side credential-injecting & egress-allowlist proxy
	AgentMemory          string   // memory limit for sandboxed container agents (default "4g")
	AgentCPUs            string   // CPU limit for sandboxed container agents (default "2")
	AgentSkipPermissions bool     // bypass interactive harness permission prompts on headless host runs
	// OnRunnerJobReady wakes the runner's runs_on claim loop immediately when
	// the server pushes a RunnerJobReady notice over the Connect stream.
	OnRunnerJobReady func(*corev1.RunnerJobReady)
	// OnCancelAutomationRun cancels an active local automation run immediately
	// when the server pushes a CancelAutomationRun notice.
	OnCancelAutomationRun func(*corev1.CancelAutomationRun)
	// OnStandbyChange notifies the runner's runs_on claim loop when the daemon
	// detaches into standby or wakes from the doorbell so it never sleeps on a
	// stale push-connected interval.
	OnStandbyChange func()
	// ExternalBusy reports whether out-of-band runner work (such as active
	// runs_on bash/agent automation jobs) is currently executing so the daemon
	// never detaches into standby or auto-upgrades mid-job.
	ExternalBusy func() bool
	DaemonID     string // registered daemon id from server ack; guarded by mu
	// InstanceID names this process to the server, which sends each check
	// run to one process of a daemon (design/32 layer 3).
	InstanceID string

	// Detaching (daemon_standby.go): a daemon with nothing to run closes its
	// stream and polls instead.
	DetachAfter         time.Duration
	Detaching           atomic.Bool  // a detach was sent; the stream is about to end
	StandbyUnsupported  atomic.Bool  // the server cannot take a detached daemon
	DoorbellOpen        atomic.Bool  // its next standby poll says the doorbell socket is open
	activeCheckHandlers atomic.Int32 // in-flight HandleRunChecks calls (including dial before startCheckRun)
	StandbyPollFn       func(context.Context) (*corev1.StandbyPollResponse, error)
	pollMu              sync.Mutex
	pollConn            *grpc.ClientConn
	Quiet               bool

	idleMu          sync.Mutex
	lastActivity    time.Time
	activeWork      int
	activeWorkCount atomic.Int32
	idleShutdown    bool

	// CheckSlots bounds how many checks run at once
	// (GITSLICE_CHECK_CONCURRENCY); nil runs every dispatched check at once.
	CheckSlots chan struct{}

	// EventsSocket, when non-empty on Unix, exposes a local user-private Unix
	// domain socket so local CLI watchers can reuse this daemon's live
	// RunnerService.Connect stream for push notifications (design/44) and `gs ci`
	// can delegate local containerized checks through the runner's CheckSlots.
	EventsSocket     string
	LocalCheckRunner func(ctx context.Context, workspaceRoot string, spec checks.CheckSpec) (checkexec.Result, error)
	eventRelay       *eventRelayHub
	subSyncMu        sync.Mutex
	wakeStandby      chan struct{}
	connectedCh      chan struct{} // closed whenever SendQueue becomes non-nil; recreated under mu

	// AutoUpgrade, when configured and enabled, checks for newer gs releases
	// while the runner is idle, installs atomically, and returns
	// ErrUpgradeRestart from Run so the process restarts cleanly.
	AutoUpgrade    *AutoUpgrader
	upgradeDrain   atomic.Bool
	upgradedBinary atomic.Value // string
	upgradeWake    chan struct{}

	// Once enables ephemeral mode: handle a single dispatched check batch,
	// wait for terminal check updates to be acknowledged by the server, and
	// exit cleanly. Designed for disposable VMs and autoscaled containers.
	Once           bool
	OnceAckTimeout time.Duration
	onceClaimed    atomic.Bool
	onceDone       atomic.Bool
	onceCancelMu   sync.Mutex
	onceCancel     context.CancelFunc

	mu                  sync.Mutex
	checkRuns           map[string]context.CancelFunc
	checkRunOutboxes    map[string]*CheckRunOutbox
	checkRunOutboxOrder []string
	recentCheckRuns     map[string]struct{}
	recentCheckRunOrder []string

	maintenanceMu          sync.Mutex
	maintenanceRunning     bool
	lastDiskMaintenanceAt  time.Time
	diskMaintenanceEnabled atomic.Bool

	// treeFetchFlight coalesces concurrent commit tree/blob fetches across
	// sibling checks on the same ResultTreeId.
	treeFetchFlight singleflight.Group

	// warmWritebackMu guards deduplication of concurrent warm-cache writebacks
	// for the same (slice, mount, scope) key and lazy initialization of
	// warmWritebackSlots.
	warmWritebackMu       sync.Mutex
	warmWritebackInFlight map[string]struct{}
	warmWritebackSlots    chan struct{}
}

// NewDaemon constructs a Daemon with initialized state maps and instance ID.
func NewDaemon(baseCtx context.Context, host HostCallbacks) *Daemon {
	return &Daemon{
		Host:                  host,
		BaseCtx:               baseCtx,
		checkRuns:             map[string]context.CancelFunc{},
		recentCheckRuns:       map[string]struct{}{},
		CheckSlots:            CheckSlotsFromEnv(),
		InstanceID:            NewInstanceID(),
		eventRelay:            newEventRelayHub(),
		wakeStandby:           make(chan struct{}, 1),
		upgradeWake:           make(chan struct{}, 1),
		connectedCh:           make(chan struct{}),
		warmWritebackInFlight: map[string]struct{}{},
		warmWritebackSlots:    make(chan struct{}, defaultWarmCacheWritebackWorkers),
	}
}

// Run supervises the daemon connection, reconnects, standby polling, and idle shutdown.
func (d *Daemon) Run(ctx context.Context, runtimeName string, idleTimeout time.Duration, _ bool) error {
	agentCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	d.BaseCtx = agentCtx
	if runtimeName != "" {
		d.Runtime = runtimeName
	} else if d.EventsOnly {
		d.Runtime = EventsRuntimeName
	} else if d.Runtime == "" {
		d.Runtime = AutomationRuntimeName
	}
	if d.EventsOnly {
		d.DetachAfter = 0
	}
	if d.Once {
		d.DetachAfter = 0
		d.AutoUpgrade = nil
		d.onceCancelMu.Lock()
		d.onceCancel = cancel
		d.onceCancelMu.Unlock()
		defer func() {
			d.onceCancelMu.Lock()
			d.onceCancel = nil
			d.onceCancelMu.Unlock()
		}()
	}
	defer d.ClosePollConnection()
	stopEventsSocket := d.startEventsSocketServer(agentCtx)
	defer stopEventsSocket()

	d.lastActivity = time.Now()
	if idleTimeout > 0 {
		go d.runIdleMonitor(agentCtx, cancel, idleTimeout)
	}
	// Best-effort startup cleanup of leaked containers, networks, anonymous
	// volumes, excess built images, BuildKit cache, check-cache files, and
	// orphaned check temp directories left behind by prior runs.
	if !d.EventsOnly {
		d.diskMaintenanceEnabled.Store(true)
		go d.runDiskMaintenance(agentCtx, true)
	}
	defer func() {
		d.CancelAll()
		cancel()
	}()
	reportIdleExit := func() {
		if d.onceDone.Load() {
			if !d.Quiet {
				fmt.Fprintln(d.Host.stderr(), "runner completed single job (--once); exiting")
			}
			return
		}
		if d.IdleShutdownRequested() && !d.Quiet {
			fmt.Fprintln(d.Host.stderr(), "runner exited after idle timeout")
		}
	}

	reportedOnline := false
	for {
		err := d.ServeConnection(agentCtx, d.Name, runtimeName, !reportedOnline)
		if errors.Is(err, ErrAgentDetached) {
			reportedOnline = true
			// Work that arrived as the stream closed stays here to be done:
			// reconnect instead of waiting.
			if d.ChecksIdle() {
				if d.tryAutoUpgrade(agentCtx) {
					return ErrUpgradeRestart
				}
				if standbyErr := d.Standby(agentCtx); standbyErr != nil {
					if errors.Is(standbyErr, ErrUpgradeRestart) {
						return ErrUpgradeRestart
					}
					reportIdleExit()
					return nil
				}
			}
			continue
		}
		if d.upgradeDrain.Swap(false) {
			reportedOnline = true
			if agentCtx.Err() != nil {
				reportIdleExit()
				return nil
			}
			if d.tryAutoUpgrade(agentCtx) {
				return ErrUpgradeRestart
			}
			continue
		}
		if err == nil {
			if agentCtx.Err() != nil {
				reportIdleExit()
			}
			return nil
		}
		if agentCtx.Err() != nil {
			reportIdleExit()
			return nil
		}
		reportedOnline = true
		if !d.Quiet {
			fmt.Fprintf(d.Host.stderr(), "runner stream disconnected: %v; reconnecting...\n", err)
		}
		select {
		case <-agentCtx.Done():
			reportIdleExit()
			return nil
		case <-time.After(2 * time.Second):
		}
	}
}

// ServeConnection opens one bidirectional Connect stream to the server and processes messages.
func (d *Daemon) ServeConnection(ctx context.Context, name, runtimeName string, reportOnline bool) error {
	conn, err := d.Host.dialStream(ctx, d.Host.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()

	connCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	openConnect := func(streamCtx context.Context, legacy bool) (DaemonConnectStream, error) {
		authCtx := d.Host.authContext(streamCtx)
		if legacy {
			return corev1.NewAgentServiceClient(conn).Connect(authCtx)
		}
		return corev1.NewRunnerServiceClient(conn).Connect(authCtx)
	}
	stream, err := openConnect(connCtx, false)
	if err != nil {
		return err
	}
	registerMsg := d.registerDaemonMessage(name, runtimeName, d.InstanceID, cap(d.CheckSlots))
	if err := stream.Send(registerMsg); err != nil {
		return err
	}
	registered, err := stream.Recv()
	if status.Code(err) == codes.Unimplemented {
		// Transparently fall back to legacy AgentService on older servers.
		cancel()
		connCtx, cancel = context.WithCancel(ctx)
		defer cancel()
		stream, err = openConnect(connCtx, true)
		if err != nil {
			return err
		}
		if err := stream.Send(registerMsg); err != nil {
			return err
		}
		registered, err = stream.Recv()
	}
	if err != nil {
		return err
	}
	ack := registered.GetRegistered()
	if ack == nil || strings.TrimSpace(ack.GetDaemonId()) == "" {
		return NewError("runner_protocol_error", "server did not acknowledge runner registration", "Try restarting the runner.")
	}

	sendQueue := NewSendQueueWithCancel(connCtx, cancel, stream, SendBuffer)
	d.mu.Lock()
	d.SendQueue = sendQueue
	if d.connectedCh != nil {
		close(d.connectedCh)
		d.connectedCh = nil
	}
	d.mu.Unlock()
	// Signal listeners (such as the runs_on poller) now that d.Connected() is
	// true, closing the race where Standby() notified before Connect() finished.
	d.notifyStandbyChange()
	defer func() {
		cancel()
		_ = sendQueue.Wait()
		d.mu.Lock()
		if d.SendQueue == sendQueue {
			d.SendQueue = nil
			if d.connectedCh == nil {
				d.connectedCh = make(chan struct{})
			}
		}
		d.mu.Unlock()
		if d.eventRelay != nil {
			d.eventRelay.disconnectAll()
		}
	}()

	d.SetDaemonID(ack.GetDaemonId())
	d.notifyCLIUpdate(ack.GetLatestCliVersion())
	lastInbound := NewInboundState(time.Now())
	if reportOnline {
		if d.Host.ReportOnline != nil {
			if err := d.Host.ReportOnline(ack.GetDaemonId()); err != nil {
				return err
			}
		} else if !d.Quiet {
			fmt.Fprintf(d.Host.stdout(), "runner %s online\n", ack.GetDaemonId())
		}
	}

	go d.resendPendingAll()
	if d.HasEventSubscribers() {
		go func() {
			_ = d.syncEventSubscriptions(connCtx)
		}()
	}
	go d.runHeartbeat(connCtx, cancel)
	if d.DetachAfter > 0 && !d.StandbyUnsupported.Load() {
		go d.runDetachWatch(connCtx)
	}
	if d.AutoUpgrade != nil && d.AutoUpgrade.Enabled() {
		go d.runAutoUpgradeWatch(connCtx, cancel)
	}
	go d.runInboundWatchdog(connCtx, cancel, lastInbound)

	for {
		msg, err := stream.Recv()
		if err != nil {
			cancel()
			if d.Detaching.Swap(false) && errors.Is(err, io.EOF) {
				return ErrAgentDetached
			}
			if streamEndedCleanly(ctx, err) {
				return nil
			}
			if queueErr := sendQueue.Err(); queueErr != nil && !errors.Is(queueErr, context.Canceled) {
				return queueErr
			}
			return err
		}
		lastInbound.Mark(time.Now())
		d.HandleServerMessage(connCtx, cancel, msg)
	}
}

func (d *Daemon) CancelAll() {
	d.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(d.checkRuns))
	for _, cancel := range d.checkRuns {
		if cancel != nil {
			cancels = append(cancels, cancel)
		}
	}
	d.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (d *Daemon) SetDaemonID(id string) {
	id = strings.TrimSpace(id)
	d.mu.Lock()
	d.DaemonID = id
	d.mu.Unlock()
}

func (d *Daemon) CurrentDaemonID() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.DaemonID
}

// Connected reports whether the daemon currently holds an active gRPC Connect
// push stream (as opposed to detached standby or reconnecting).
func (d *Daemon) Connected() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	connected := d.SendQueue != nil
	d.mu.Unlock()
	return connected
}

// UpgradedBinaryPath returns the binary path installed when Run returned
// ErrUpgradeRestart.
func (d *Daemon) UpgradedBinaryPath() string {
	if v, ok := d.upgradedBinary.Load().(string); ok {
		return v
	}
	return ""
}

func (d *Daemon) tryAutoUpgrade(ctx context.Context) bool {
	if d.AutoUpgrade == nil || !d.AutoUpgrade.Enabled() || !d.ChecksIdle() {
		return false
	}
	_, binPath, ok := d.AutoUpgrade.MaybeUpgrade(ctx)
	if !ok {
		return false
	}
	d.upgradedBinary.Store(binPath)
	return true
}

// notifyCLIUpdate latches a server-pushed CLI release tag and immediately
// triggers an upgrade drain if the runner is currently idle.
func (d *Daemon) notifyCLIUpdate(tag string) {
	if d == nil || d.AutoUpgrade == nil || strings.TrimSpace(tag) == "" {
		return
	}
	if d.AutoUpgrade.NotifyAvailable(tag) {
		d.triggerUpgradeIfIdle()
	}
}

// NotifyIdle signals that in-flight runner work (checks, automation jobs, or
// event watchers) may have reached zero so any latched CLI update upgrades
// immediately without waiting for the next periodic check interval.
func (d *Daemon) NotifyIdle() {
	if d == nil {
		return
	}
	d.triggerUpgradeIfIdle()
}

func (d *Daemon) triggerUpgradeIfIdle() {
	if d == nil || d.AutoUpgrade == nil || !d.AutoUpgrade.HasPending() || !d.ChecksIdle() {
		return
	}
	if d.upgradeWake != nil {
		select {
		case d.upgradeWake <- struct{}{}:
		default:
		}
	}
}

func (d *Daemon) runAutoUpgradeWatch(ctx context.Context, cancelConn context.CancelFunc) {
	tryDrain := func() bool {
		if !d.AutoUpgrade.Due() || !d.ChecksIdle() {
			return false
		}
		// Close the Connect stream cleanly first so the server cannot
		// dispatch a new check while the binary is being replaced.
		d.upgradeDrain.Store(true)
		cancelConn()
		return true
	}
	// If the server already advertised a newer release at registration time
	// (or a pending update was latched before reconnect), upgrade immediately
	// when idle without waiting for a ticker.
	if d.AutoUpgrade.HasPending() && tryDrain() {
		return
	}
	every := min(max(d.AutoUpgrade.Interval()/4, 5*time.Second), 5*time.Minute)
	if d.AutoUpgrade.Interval() < every {
		every = max(d.AutoUpgrade.Interval(), 10*time.Millisecond)
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.upgradeWake:
			if tryDrain() {
				return
			}
		case <-ticker.C:
			if tryDrain() {
				return
			}
		}
	}
}

func streamEndedCleanly(ctx context.Context, _ error) bool {
	return ctx.Err() != nil
}

const defaultOnceAckTimeout = 10 * time.Second

func (d *Daemon) maybeFinishOnce() {
	if !d.Once || !d.onceClaimed.Load() || !d.ChecksIdle() {
		return
	}
	d.finishOnce()
}

func (d *Daemon) scheduleOnceAckFallback() {
	if !d.Once || !d.onceClaimed.Load() {
		return
	}
	if d.ChecksIdle() {
		d.finishOnce()
		return
	}
	timeout := d.OnceAckTimeout
	if timeout <= 0 {
		timeout = defaultOnceAckTimeout
	}
	baseCtx := d.checkBaseContext()
	go func() {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-baseCtx.Done():
			return
		case <-timer.C:
			d.finishOnce()
		}
	}()
}

func (d *Daemon) finishOnce() {
	if !d.onceDone.CompareAndSwap(false, true) {
		return
	}
	d.onceCancelMu.Lock()
	cancel := d.onceCancel
	d.onceCancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (d *Daemon) newEdgeClient(ctx context.Context, serverAddr string, sliceRef *corev1.SliceRef, commitID string) *edgeclient.Client {
	if d == nil || sliceRef == nil {
		return nil
	}
	addr := strings.TrimSpace(serverAddr)
	if addr == "" {
		addr = strings.TrimSpace(d.Host.ServerAddr)
	}
	if addr == "" || strings.TrimSpace(d.Host.Token) == "" {
		return nil
	}
	edge, err := transfer.NewEdgeClient(transfer.EdgeConfig{
		ServerAddr: addr,
		Token:      d.Host.Token,
		Insecure:   d.Host.Insecure || d.Host.insecureFromContext(ctx),
		SliceRef:   sliceRef,
		CommitID:   commitID,
	})
	if err != nil {
		return nil
	}
	return edge
}

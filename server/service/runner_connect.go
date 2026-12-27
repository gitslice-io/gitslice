package service

import (
	"context"
	"errors"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/runnerhub"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// agentDaemonPingInterval is how often the server pushes a keepalive Ping on
// each daemon Connect stream. The daemon's long-lived Connect stream produces
// no server->daemon frames between turns, so a proxy in front of the server
// (nginx grpc_read_timeout, the Cloudflare edge) resets the streamed response
// once its idle window elapses — observed at ~125s in staging — tearing the
// stream down. Pinging well inside that window keeps it warm; the daemon answers
// each Ping with a heartbeat, keeping the daemon->server direction alive too.
// Must stay comfortably below the shortest read/idle timeout of any proxy.
const agentDaemonPingInterval = 20 * time.Second

// idleDaemonStatusEvery is how often a connected daemon's heartbeats touch
// the database while the server is idle (internal/activity) and the daemon
// runs no checks. Each write keeps the daemon online until the next one is
// due (standby_until), so the database can scale to zero in between instead
// of taking a write every heartbeat. Cloud Run ends a stream within an hour,
// and the reconnect registers the daemon again anyway.
const (
	idleDaemonStatusEvery    = time.Hour
	daemonConnLeaseTTL       = idleDaemonStatusEvery + storage.DaemonStaleAfter
	daemonConnBusyRenewEvery = 15 * time.Minute
)

func (s *RunnerService) daemonConnLeaseOwner() string {
	return storage.FormatLeaseOwner(s.nodeID, "conn")
}

// Connect is the daemon's long-lived bidirectional channel. The first message
// must be RegisterDaemon; the server replies DaemonRegistered and dispatches
// queued CI/automation checks while recording check updates and heartbeats.
type runnerConnectStream interface {
	Context() context.Context
	Send(*corev1.ServerMessage) error
	Recv() (*corev1.DaemonMessage, error)
}

func (s *RunnerService) Connect(stream corev1.RunnerService_ConnectServer) error {
	return s.connectStream(stream)
}

func (s *RunnerService) connectStream(stream runnerConnectStream) error {
	ctx := stream.Context()
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return err
	}
	first, err := stream.Recv()
	if errors.Is(err, io.EOF) {
		return status.Error(codes.InvalidArgument, "register message is required")
	}
	if err != nil {
		return grpcError(err)
	}
	reg := first.GetRegister()
	if reg == nil {
		return status.Error(codes.InvalidArgument, "first message must be register")
	}

	account, err := s.daemonAccountForSubject(ctx, subjectID)
	if err != nil {
		return err
	}
	daemon, err := s.Agents.RegisterDaemon(ctx, storage.AgentDaemonInput{
		SubjectID: subjectID,
		Account:   account,
		Name:      reg.Name,
		Runtime:   reg.Runtime,
		Version:   reg.Version,
		Metadata:  mergeRunnerMetadata(reg.GetMetadata(), reg.GetContainerRuntimes(), reg.GetAllowHostExec(), reg.GetCheckConcurrency()),
	})
	if err != nil {
		return grpcError(err)
	}
	s.notifyRunnerUpdated(ctx, account, daemon.Id)

	eventsOnly := isEventsOnlyDaemonRuntime(reg.Runtime)
	capacity := int(max(reg.GetCheckConcurrency(), 0))
	var conn *runnerhub.DaemonConn
	if eventsOnly {
		// Events-only daemons are not registered in the CI dispatch hub so they
		// never receive RunChecks; they hold a private send channel for push events.
		conn = &runnerhub.DaemonConn{
			DaemonID: daemon.Id,
			Instance: storage.InstanceKey(daemon.Id, reg.GetInstanceId()),
			Send:     make(chan *corev1.ServerMessage, 64),
			Done:     make(chan struct{}),
		}
		s.registerEventsConn(conn)
	} else {
		conn = s.hub.RegisterDaemon(daemon.Id, storage.InstanceKey(daemon.Id, reg.GetInstanceId()), capacity)
		s.untrackStandbyDaemon(daemon.Id)
	}
	var lastConnLeaseAt time.Time
	if s.leases != nil && !eventsOnly {
		_, _ = s.leases.TryAcquireLease(ctx, storage.DaemonConnLeaseName(daemon.Id), s.daemonConnLeaseOwner(), daemonConnLeaseTTL)
		lastConnLeaseAt = time.Now()
	}
	// A daemon that detaches on purpose stays online (it polls with
	// StandbyPoll); any other end of the stream marks it offline, unless
	// another of its processes is still connected (here or on another replica).
	detached := false
	lastSeenByThisConn := daemon.GetLastSeenAt()
	defer func() {
		unregistered := true
		if eventsOnly {
			s.unregisterEventsConn(conn)
			close(conn.Done)
		} else {
			unregistered = s.hub.UnregisterDaemon(conn)
		}
		background := context.WithoutCancel(ctx)
		// Queued runs this process was sent but never started go back to
		// the daemon's other processes (design/32 layer 3). Only release claims
		// if this connection was not already superseded by a reconnect of the
		// same instance, so we never wipe out the live replacement's claims.
		if !eventsOnly && unregistered && s.Checks != nil {
			_ = s.Checks.ReleaseCheckRunClaims(background, conn.Instance)
		}
		if !eventsOnly && len(s.hub.Conns(daemon.Id)) == 0 && s.leases != nil {
			relCtx, cancel := context.WithTimeout(background, 3*time.Second)
			_ = s.leases.ReleaseLease(relCtx, storage.DaemonConnLeaseName(daemon.Id), s.daemonConnLeaseOwner())
			cancel()
		}
		if !detached && (eventsOnly || len(s.hub.Conns(daemon.Id)) == 0) {
			shouldMarkOffline := true
			if current, err := s.Agents.GetDaemon(background, daemon.Id); err == nil && daemonSeenAfter(current.GetLastSeenAt(), lastSeenByThisConn) {
				// Another server replica or a newer StandbyPoll/RegisterDaemon
				// refreshed this daemon after our last write; do not clobber it.
				shouldMarkOffline = false
			}
			if shouldMarkOffline {
				if err := s.Agents.SetDaemonStatus(background, daemon.Id, "offline"); err == nil {
					s.notifyRunnerUpdated(background, account, daemon.Id)
				}
			}
		}
		if !eventsOnly && unregistered && s.dispatcher != nil {
			s.dispatcher.dispatchQueued(background, daemon.Id)
		}
	}()

	if err := stream.Send(&corev1.ServerMessage{
		Payload: &corev1.ServerMessage_Registered{Registered: &corev1.DaemonRegistered{
			DaemonId:         daemon.Id,
			LatestCliVersion: s.LatestCLIVersion(ctx),
		}},
	}); err != nil {
		return grpcError(err)
	}

	// Writer goroutine: gRPC allows one concurrent Send alongside the Recv loop,
	// so every server->daemon write (queued messages and keepalive pings) is
	// funneled through here. The ping ticker keeps the stream from idling out at
	// a proxy in front of the server; see agentDaemonPingInterval.
	go func() {
		ping := time.NewTicker(agentDaemonPingInterval)
		defer ping.Stop()
		for {
			select {
			case msg := <-conn.Send:
				if err := stream.Send(msg); err != nil {
					return
				}
			case <-ping.C:
				if err := stream.Send(&corev1.ServerMessage{
					Payload: &corev1.ServerMessage_Ping{Ping: &corev1.Ping{}},
				}); err != nil {
					return
				}
			case <-conn.Done:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	if !eventsOnly {
		go func() {
			s.replayDaemonCheckRuns(ctx, daemon.Id, conn)
		}()
	}

	var eventSubCancel context.CancelFunc
	var eventSubDone chan struct{}
	var eventCursorMu sync.Mutex
	var lastEventCursor string
	var inboxSubActive bool
	getLastCursor := func() string {
		eventCursorMu.Lock()
		c := lastEventCursor
		eventCursorMu.Unlock()
		return c
	}
	setLastCursor := func(c string) {
		if c == "" {
			return
		}
		eventCursorMu.Lock()
		lastEventCursor = c
		eventCursorMu.Unlock()
	}
	stopEventSub := func() {
		if eventSubCancel != nil {
			eventSubCancel()
			eventSubCancel = nil
		}
		if eventSubDone != nil {
			<-eventSubDone
			eventSubDone = nil
		}
	}
	defer stopEventSub()

	var idleStatusAt time.Time
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return grpcError(err)
		}
		if msg.GetHeartbeat() == nil {
			// The open stream is not activity (activity.DaemonConnectPath),
			// but the work it carries is.
			s.activityGate().Begin()()
		}
		switch p := msg.Payload.(type) {
		case *corev1.DaemonMessage_Heartbeat:
			if !conn.HasRuns() && s.gate != nil && !s.gate.Awake() {
				// Scale-to-zero idle mode: defer SQL heartbeats until real
				// traffic wakes the gate so an idle runner never wakes SQL.
				continue
			}
			now := time.Now()
			nextIdleAt := s.daemonHeartbeat(ctx, daemon.Id, conn, idleStatusAt, now)
			if nextIdleAt.IsZero() {
				if s.leases != nil && (lastConnLeaseAt.IsZero() || now.Sub(lastConnLeaseAt) >= daemonConnBusyRenewEvery) {
					_, _ = s.leases.TryAcquireLease(ctx, storage.DaemonConnLeaseName(daemon.Id), s.daemonConnLeaseOwner(), daemonConnLeaseTTL)
					lastConnLeaseAt = now
				}
			} else if !nextIdleAt.Equal(idleStatusAt) {
				lastConnLeaseAt = now
			}
			if nextIdleAt.IsZero() || !nextIdleAt.Equal(idleStatusAt) {
				if latest, err := s.Agents.GetDaemon(ctx, daemon.Id); err == nil && latest.GetLastSeenAt() != "" {
					lastSeenByThisConn = latest.GetLastSeenAt()
				}
				s.notifyRunnerUpdated(ctx, account, daemon.Id)
			}
			idleStatusAt = nextIdleAt
		case *corev1.DaemonMessage_Detach:
			if !isAutomationDaemonRuntime(reg.Runtime) {
				return status.Error(codes.FailedPrecondition, "only a runner daemon (gs runner start) can detach")
			}
			// The daemon has nothing running and polls from here on. Count
			// this as a sign of life, so it stays online until its first poll.
			if err := s.Agents.SetDaemonStatus(ctx, daemon.Id, "online"); err == nil {
				s.notifyRunnerUpdated(ctx, account, daemon.Id)
			}
			detached = true
			return nil
		case *corev1.DaemonMessage_CheckUpdate:
			s.handleCheckRunUpdate(ctx, daemon.Id, conn, p.CheckUpdate)
		case *corev1.DaemonMessage_SubscribeEvents:
			wasInboxActive := inboxSubActive
			stopEventSub()
			prevCursor := getLastCursor()
			sub := p.SubscribeEvents
			if s.watch == nil || sub == nil ||
				(len(sub.GetChangesetIds()) == 0 &&
					len(sub.GetAutomationRunIds()) == 0 &&
					!sub.GetIncludeInbox() &&
					len(sub.GetSliceRefs()) == 0 &&
					len(sub.GetAccountRunners()) == 0 &&
					len(sub.GetAccountAutomations()) == 0 &&
					len(sub.GetLogRunIds()) == 0) {
				inboxSubActive = false
				continue
			}
			sinceCursor := strings.TrimSpace(sub.GetSinceCursor())
			if sinceCursor == "" && wasInboxActive && sub.GetIncludeInbox() && prevCursor != "" {
				// Seed the replacement watch session from the last cursor emitted
				// before teardown so zero inbox notifications are lost across the gap.
				sinceCursor = prevCursor
			}
			inboxSubActive = sub.GetIncludeInbox()
			subCtx, cancelSub := context.WithCancel(ctx)
			done := make(chan struct{})
			eventSubCancel = cancelSub
			eventSubDone = done
			var authFolderRead notification.AutomationFolderReadAuthorizer
			if s.automationSvc != nil {
				authFolderRead = s.automationSvc.ensureAutomationFolderRunReadAccess
			}
			deps := notification.WatchDeps{
				Auth:                          s.Auth,
				Changesets:                    s.Changesets,
				Slices:                        s.Slices,
				Checks:                        s.Checks,
				Automations:                   s.Automations,
				Notifications:                 s.Notifications,
				Agents:                        s.Agents,
				DomainEvents:                  s.watch.DomainEvents(),
				AuthorizeAutomationFolderRead: authFolderRead,
				ListAccountRunners:            s.listAuthorizedAccountRunners,
				AutomationRunProto:            automationRunProto,
				Watch:                         s.watch,
			}
			logAfterSeq := make(map[string]int64, len(sub.GetLogAfterSeq()))
			for k, v := range sub.GetLogAfterSeq() {
				logAfterSeq[k] = v
			}
			opts := notification.WatchSessionOptions{
				SubjectID:            subjectID,
				ChangesetIDs:         append([]string(nil), sub.GetChangesetIds()...),
				AutomationRunIDs:     append([]string(nil), sub.GetAutomationRunIds()...),
				SliceRefs:            append([]*corev1.SliceRef(nil), sub.GetSliceRefs()...),
				AccountRunners:       append([]string(nil), sub.GetAccountRunners()...),
				AccountAutomations:   append([]string(nil), sub.GetAccountAutomations()...),
				LogRunIDs:            append([]string(nil), sub.GetLogRunIds()...),
				LogAfterSeq:          logAfterSeq,
				SinceCursor:          sinceCursor,
				IncludeInbox:         sub.GetIncludeInbox(),
				IncludeSnapshot:      true,
				IncludeInboxSnapshot: false,
				EmitHeartbeats:       false,
				SkipUnauthorized:     true,
			}
			logTracker := newDaemonLogCursorTracker(logAfterSeq)
			go func() {
				defer close(done)
				sink := daemonEventSink{
					ctx:       subCtx,
					conn:      conn,
					onSent:    setLastCursor,
					onLogSent: logTracker.Record,
				}
				for {
					err := notification.RunWatchSession(subCtx, deps, opts, sink)
					if err == nil || subCtx.Err() != nil {
						return
					}
					select {
					case <-conn.Done:
						return
					default:
					}
					// Only retry on transient send-buffer backpressure; exit immediately
					// on closed pipes, invalid arguments, permission errors, or other
					// non-retryable failures.
					if status.Code(err) != codes.ResourceExhausted {
						return
					}
					// Delivery failed (send buffer backpressure): wait briefly,
					// emit a resync hint, and resume from the last confirmed cursor
					// without having advanced seen* state.
					timer := time.NewTimer(250 * time.Millisecond)
					select {
					case <-subCtx.Done():
						timer.Stop()
						return
					case <-conn.Done:
						timer.Stop()
						return
					case <-timer.C:
					}
					if c := getLastCursor(); c != "" {
						opts.SinceCursor = c
					}
					if lo := logTracker.Snapshot(); len(lo) > 0 {
						opts.LogAfterSeq = lo
					}
					_ = sink.Send(&corev1.WatchEvent{
						Kind:      "resync",
						Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
						Cursor:    getLastCursor(),
						Summary:   "event delivery backpressure; resync required",
					})
				}
			}()
		}
	}
}

var daemonEventSendTimeout = 500 * time.Millisecond

type daemonLogCursor struct {
	sourceRunID   string
	sourceKind    string
	sourceAttempt int32
	offset        int64
}

type daemonLogCursorTracker struct {
	mu      sync.Mutex
	cursors map[string]daemonLogCursor
}

func newDaemonLogCursorTracker(initial map[string]int64) *daemonLogCursorTracker {
	cursors := make(map[string]daemonLogCursor, len(initial))
	for k, v := range initial {
		id := strings.TrimSpace(k)
		if id == "" {
			continue
		}
		if v < 0 {
			v = 0
		}
		cursors[id] = daemonLogCursor{offset: v}
	}
	return &daemonLogCursorTracker{cursors: cursors}
}

func (t *daemonLogCursorTracker) Record(ev *corev1.WatchEvent) {
	if t == nil || ev == nil || ev.GetKind() != "run.log" {
		return
	}
	runID := strings.TrimSpace(ev.GetRunId())
	offset := ev.GetLogOffset()
	if runID == "" || offset <= 0 {
		return
	}
	srcRunID := strings.TrimSpace(ev.GetLogSourceRunId())
	srcKind := strings.TrimSpace(ev.GetLogSourceKind())
	srcAttempt := ev.GetLogSourceAttempt()
	hasNewSource := srcRunID != "" || srcKind != "" || srcAttempt > 0

	t.mu.Lock()
	defer t.mu.Unlock()
	prev, exists := t.cursors[runID]
	if !exists {
		t.cursors[runID] = daemonLogCursor{
			sourceRunID:   srcRunID,
			sourceKind:    srcKind,
			sourceAttempt: srcAttempt,
			offset:        offset,
		}
		return
	}
	hasPrevSource := prev.sourceRunID != "" || prev.sourceKind != "" || prev.sourceAttempt > 0
	if hasNewSource && !hasPrevSource {
		// Replace untagged initial seed with authoritative delivered source cursor.
		t.cursors[runID] = daemonLogCursor{
			sourceRunID:   srcRunID,
			sourceKind:    srcKind,
			sourceAttempt: srcAttempt,
			offset:        offset,
		}
		return
	}
	if hasNewSource && hasPrevSource &&
		(prev.sourceRunID != srcRunID || prev.sourceKind != srcKind || prev.sourceAttempt != srcAttempt) {
		// Never let a stale lower attempt clobber a newer attempt of the same source kind.
		if srcKind == prev.sourceKind && prev.sourceAttempt > 0 && srcAttempt > 0 && srcAttempt < prev.sourceAttempt {
			return
		}
		t.cursors[runID] = daemonLogCursor{
			sourceRunID:   srcRunID,
			sourceKind:    srcKind,
			sourceAttempt: srcAttempt,
			offset:        offset,
		}
		return
	}
	if offset > prev.offset {
		prev.offset = offset
		t.cursors[runID] = prev
	}
}

func (t *daemonLogCursorTracker) Snapshot() map[string]int64 {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.cursors) == 0 {
		return nil
	}
	cp := make(map[string]int64, len(t.cursors))
	for k, c := range t.cursors {
		cp[k] = c.offset
	}
	return cp
}

type daemonEventSink struct {
	ctx       context.Context
	conn      *runnerhub.DaemonConn
	onSent    func(cursor string)
	onLogSent func(ev *corev1.WatchEvent)
}

func (s daemonEventSink) Send(ev *corev1.WatchEvent) error {
	if s.conn == nil {
		return io.ErrClosedPipe
	}
	select {
	case <-s.conn.Done:
		return io.ErrClosedPipe
	default:
	}
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	msg := &corev1.ServerMessage{
		Payload: &corev1.ServerMessage_EventNotice{EventNotice: ev},
	}
	timeout := daemonEventSendTimeout
	if timeout <= 0 {
		timeout = 500 * time.Millisecond
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-s.conn.Done:
		return io.ErrClosedPipe
	case <-ctx.Done():
		return ctx.Err()
	case s.conn.Send <- msg:
		if ev != nil {
			if s.onSent != nil && ev.GetCursor() != "" && ev.GetKind() != "heartbeat" {
				s.onSent(ev.GetCursor())
			}
			if s.onLogSent != nil && ev.GetKind() == "run.log" && ev.GetRunId() != "" && ev.GetLogOffset() > 0 {
				s.onLogSent(ev)
			}
		}
		return nil
	case <-timer.C:
		return status.Error(codes.ResourceExhausted, "daemon event send queue full")
	}
}

// daemonHeartbeat records a heartbeat on a daemon's Connect stream. While the
// server is busy, or the process runs checks, it marks the daemon online and
// renews the process's claims on its check runs. When an explicit ActivityGate
// is configured and asleep with no active runs, SQL heartbeats are deferred
// entirely until the gate wakes. Otherwise it leaves the database alone except
// every idleDaemonStatusEvery, when it marks the daemon online until the next
// such write is due. It returns when it last made that idle write (zero after
// a busy heartbeat).
func (s *RunnerService) daemonHeartbeat(ctx context.Context, daemonID string, conn *runnerhub.DaemonConn, idleStatusAt, now time.Time) time.Time {
	if !conn.HasRuns() && s.gate != nil && !s.gate.Awake() {
		return idleStatusAt
	}
	if s.activityGate().Awake() || conn.HasRuns() {
		if !idleStatusAt.IsZero() {
			// Clear the long idle standby horizon now that this stream is busy
			// again so a hard crash expires in DaemonStaleAfter, not >1h.
			_ = s.Agents.SetDaemonStandby(ctx, daemonID, time.Time{})
		}
		_ = s.Agents.SetDaemonStatus(ctx, daemonID, "online")
		if s.Checks != nil {
			_ = s.Checks.RenewCheckRunClaims(ctx, conn.Instance, storage.CheckRunLease)
		}
		return time.Time{}
	}
	if !idleStatusAt.IsZero() && now.Sub(idleStatusAt) < idleDaemonStatusEvery {
		return idleStatusAt
	}
	if err := s.Agents.SetDaemonStatus(ctx, daemonID, "online"); err != nil {
		return idleStatusAt
	}
	if err := s.Agents.SetDaemonStandby(ctx, daemonID, now.Add(idleDaemonStatusEvery+storage.DaemonStaleAfter)); err != nil {
		return idleStatusAt
	}
	if s.leases != nil {
		_, _ = s.leases.TryAcquireLease(ctx, storage.DaemonConnLeaseName(daemonID), s.daemonConnLeaseOwner(), daemonConnLeaseTTL)
	}
	return now
}

func daemonSeenAfter(currentRFC, observedRFC string) bool {
	if currentRFC == "" || observedRFC == "" || currentRFC == observedRFC {
		return false
	}
	cur, err1 := time.Parse(time.RFC3339Nano, currentRFC)
	obs, err2 := time.Parse(time.RFC3339Nano, observedRFC)
	if err1 != nil || err2 != nil {
		return false
	}
	return cur.After(obs)
}

// listAuthorizedAccountRunners returns enriched runner records visible to
// subjectID for account so WatchEvents can populate WatchEvent.runner directly.
func (s *RunnerService) listAuthorizedAccountRunners(ctx context.Context, subjectID, account string) ([]*corev1.AgentDaemon, error) {
	if s == nil || s.Agents == nil {
		return nil, nil
	}
	account = strings.ToLower(strings.TrimSpace(account))
	if account == "" {
		return nil, nil
	}
	if err := authorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionRead); err != nil {
		return nil, err
	}
	isAdmin, err := canAuthorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionAdmin)
	if err != nil {
		return nil, err
	}
	manageable := !hasRestrictedKey(ctx, subjectID)
	accountDaemons, err := s.Agents.ListDaemonsForAccounts(ctx, []string{account})
	if err != nil {
		return nil, grpcError(err)
	}
	seen := make(map[string]bool, len(accountDaemons))
	daemons := make([]*corev1.AgentDaemon, 0, len(accountDaemons))
	for _, d := range accountDaemons {
		if d == nil || seen[d.GetId()] {
			continue
		}
		seen[d.GetId()] = true
		if isAdmin {
			d.Manageable = manageable
		}
		daemons = append(daemons, d)
	}
	if isAdmin && s.Slices != nil {
		for _, d := range accountAssociatedDaemons(ctx, account, s.Agents, s.Slices) {
			if d == nil || seen[d.GetId()] {
				continue
			}
			seen[d.GetId()] = true
			daemons = append(daemons, d)
		}
	}
	if len(daemons) == 0 {
		return nil, nil
	}
	ids := make([]string, len(daemons))
	for i, d := range daemons {
		ids[i] = d.GetId()
	}
	if owners, oerr := s.Agents.DaemonSubjects(ctx, ids); oerr == nil {
		for _, d := range daemons {
			if owners[d.GetId()] == subjectID {
				d.Mine = true
				if manageable {
					d.Manageable = true
				}
			}
		}
	}
	sort.SliceStable(daemons, func(i, j int) bool { return daemons[i].CreatedAt < daemons[j].CreatedAt })
	if err := s.attachCISlices(ctx, subjectID, daemons); err != nil {
		return nil, err
	}
	if s.Slices != nil {
		if err := s.attachExposures(ctx, subjectID, daemons); err != nil {
			return nil, err
		}
	}
	s.attachGroups(ctx, subjectID, daemons)
	s.attachStats24h(ctx, daemons)
	return daemons, nil
}

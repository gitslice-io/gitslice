package service

import (
	"context"
	"errors"
	"io"
	"time"

	"gitslice.io/gitslice/internal/agenthub"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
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
const idleDaemonStatusEvery = time.Hour

// Connect is the daemon's long-lived bidirectional channel. The first message
// must be RegisterDaemon; the server replies DaemonRegistered and then relays
// StartConversation / DeliverUserMessage commands while persisting and fanning
// out the daemon's AgentEvents.
func (s *AgentService) Connect(stream corev1.AgentService_ConnectServer) error {
	ctx := stream.Context()
	subjectID, err := requireSubject(ctx)
	if err != nil {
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
	})
	if err != nil {
		return grpcError(err)
	}

	conn := s.hub.RegisterDaemon(daemon.Id, storage.InstanceKey(daemon.Id, reg.GetInstanceId()), int(max(reg.GetCheckConcurrency(), 0)))
	// A daemon that detaches on purpose stays online (it polls with
	// StandbyPoll); any other end of the stream marks it offline, unless
	// another of its processes is still connected (here or on another replica).
	detached := false
	lastSeenByThisConn := daemon.GetLastSeenAt()
	defer func() {
		s.hub.UnregisterDaemon(conn)
		background := context.WithoutCancel(ctx)
		// Queued runs this process was sent but never started go back to
		// the daemon's other processes (design/32 layer 3). Running ones keep
		// their claim until it lapses, so a reconnect carries on with them.
		if s.Checks != nil {
			_ = s.Checks.ReleaseCheckRunClaims(background, conn.Instance)
		}
		if !detached && len(s.hub.Conns(daemon.Id)) == 0 {
			shouldMarkOffline := true
			if current, err := s.Agents.GetDaemon(background, daemon.Id); err == nil && daemonSeenAfter(current.GetLastSeenAt(), lastSeenByThisConn) {
				// Another server replica or a newer StandbyPoll/RegisterDaemon
				// refreshed this daemon after our last write; do not clobber it.
				shouldMarkOffline = false
			}
			if shouldMarkOffline {
				_ = s.Agents.SetDaemonStatus(background, daemon.Id, "offline")
			}
		}
		if s.dispatcher != nil {
			s.dispatcher.dispatchQueued(background, daemon.Id)
		}
	}()

	if err := stream.Send(&corev1.ServerMessage{
		Payload: &corev1.ServerMessage_Registered{Registered: &corev1.DaemonRegistered{DaemonId: daemon.Id}},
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
	go func() {
		s.replayDaemonConversations(ctx, daemon.Id, conn)
		s.replayDaemonCheckRuns(ctx, daemon.Id, conn)
	}()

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
			nextIdleAt := s.daemonHeartbeat(ctx, daemon.Id, conn, idleStatusAt, time.Now())
			if nextIdleAt.IsZero() || !nextIdleAt.Equal(idleStatusAt) {
				if latest, err := s.Agents.GetDaemon(ctx, daemon.Id); err == nil && latest.GetLastSeenAt() != "" {
					lastSeenByThisConn = latest.GetLastSeenAt()
				}
			}
			idleStatusAt = nextIdleAt
		case *corev1.DaemonMessage_Detach:
			if !isAutomationDaemonRuntime(reg.Runtime) {
				return status.Error(codes.FailedPrecondition, "only an automation agent (gs agent start --automation) can detach")
			}
			// The daemon has nothing running and polls from here on. Count
			// this as a sign of life, so it stays online until its first poll.
			_ = s.Agents.SetDaemonStatus(ctx, daemon.Id, "online")
			detached = true
			return nil
		case *corev1.DaemonMessage_Started:
			s.redeliverUnansweredUserMessages(ctx, daemon.Id, conn, p.Started.GetConversationId())
		case *corev1.DaemonMessage_Event:
			ev := p.Event
			if ev.ConversationId == "" {
				continue
			}
			conv, err := s.Agents.GetConversation(ctx, ev.ConversationId)
			if err != nil || conv.GetDaemonId() != daemon.Id {
				continue
			}
			if conv.GetStatus() != "active" {
				// Conversation was closed; drop late daemon events instead of
				// appending to a closed transcript, and still ack so the daemon
				// stops retrying them from its resend buffer.
				if ev.ClientSeq > 0 {
					conn.TrySend(&corev1.ServerMessage{Payload: &corev1.ServerMessage_Ack{Ack: &corev1.EventAck{
						ConversationId: ev.ConversationId,
						AckedClientSeq: ev.ClientSeq,
					}}})
				}
				continue
			}
			role := ev.Role
			if role == "" {
				role = "agent"
			}
			eventType := ev.Type
			if eventType == "" {
				eventType = "message"
			}
			stored, inserted, err := s.Agents.AppendEvent(ctx, ev.ConversationId, role, eventType, ev.Text, ev.DataJson, ev.ItemId, ev.ClientSeq)
			if err != nil {
				continue
			}
			// Only fan out a genuinely new event; a resent duplicate (deduped by
			// client_seq) was already published when first stored.
			if inserted {
				s.hub.Publish(ev.ConversationId, stored)
			}
			// Ack sequenced events so the daemon can drop them from its resend
			// buffer. Ack duplicates too: a dup means it is already durable.
			if ev.ClientSeq > 0 {
				conn.TrySend(&corev1.ServerMessage{Payload: &corev1.ServerMessage_Ack{Ack: &corev1.EventAck{
					ConversationId: ev.ConversationId,
					AckedClientSeq: ev.ClientSeq,
				}}})
			}
		case *corev1.DaemonMessage_CheckUpdate:
			s.handleCheckRunUpdate(ctx, daemon.Id, conn, p.CheckUpdate)
		}
	}
}

// daemonHeartbeat records a heartbeat on a daemon's Connect stream. While the
// server is busy, or the process runs checks, it marks the daemon online and
// renews the process's claims on its check runs. Otherwise it leaves the
// database alone except every idleDaemonStatusEvery, when it marks the daemon
// online until the next such write is due. It returns when it last made that
// idle write (zero after a busy heartbeat).
func (s *AgentService) daemonHeartbeat(ctx context.Context, daemonID string, conn *agenthub.DaemonConn, idleStatusAt, now time.Time) time.Time {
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

// redeliverUnansweredUserMessages pushes the conversation's trailing
// unanswered user messages to the daemon. Called when the daemon reports a
// conversation's workspace ready (ConversationStarted): any user message sent
// while the daemon was offline/half-open was lost (SendAgentMessage's push is
// best-effort), and the register-time StartConversation replay guarantees a
// Started follows for every active conversation, so this is the redelivery
// point. The daemon dedups on seq, so redelivering a message that actually
// arrived (e.g. a turn still running with no durable output yet) is safe.
func (s *AgentService) redeliverUnansweredUserMessages(ctx context.Context, daemonID string, conn *agenthub.DaemonConn, conversationID string) {
	conv, err := s.Agents.GetConversation(ctx, conversationID)
	if err != nil || conv.DaemonId != daemonID {
		return
	}
	events, err := s.Agents.UnansweredUserEvents(ctx, conversationID)
	if err != nil {
		return
	}
	for _, ev := range events {
		if !conn.TrySend(&corev1.ServerMessage{Payload: &corev1.ServerMessage_UserMessage{UserMessage: &corev1.DeliverUserMessage{
			ConversationId: conversationID,
			Text:           ev.Text,
			Seq:            ev.Seq,
		}}}) {
			return
		}
	}
}

func (s *AgentService) replayDaemonConversations(ctx context.Context, daemonID string, conn *agenthub.DaemonConn) {
	convs, err := s.Agents.ListConversations(ctx, storage.ConversationFilter{DaemonID: daemonID})
	if err != nil {
		return
	}
	activeIDs := make([]string, 0, len(convs))
	for _, conv := range convs {
		if conv == nil || (conv.Status != "" && conv.Status != "active") {
			continue
		}
		select {
		case <-ctx.Done():
			return
		default:
		}
		if !conn.TrySend(&corev1.ServerMessage{Payload: &corev1.ServerMessage_Start{Start: &corev1.StartConversation{
			ConversationId: conv.Id,
			Slice:          conv.Slice,
			SliceId:        conv.SliceId,
			ServerAddr:     s.serverAddr,
			Title:          conv.Title,
			Role:           conv.Role,
		}}}) {
			return
		}
		activeIDs = append(activeIDs, conv.Id)
	}
	// After replaying the active set, tell the daemon exactly which conversations
	// are still active so it can reap the on-disk workspaces of any it holds that
	// were closed while it was offline (the live CloseWorkspace push was missed).
	conn.TrySend(&corev1.ServerMessage{Payload: &corev1.ServerMessage_Reconcile{Reconcile: &corev1.ReconcileWorkspaces{
		ActiveConversationIds: activeIDs,
	}}})
}

package runnerd

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

const (
	// EventsSocketEnv overrides the local Unix domain socket path where a
	// running runner daemon multiplexes push events over its RunnerService.Connect
	// stream. Set to "none" or "off" to disable.
	EventsSocketEnv = "GITSLICE_RUNNER_EVENTS_SOCK"

	eventsSocketDialTimeout    = 250 * time.Millisecond
	eventsSocketWakeWait       = 2 * time.Second
	eventsSocketMaxHandshake   = 64 << 10
	eventsSocketMaxClientReads = 64 << 10
)

// DefaultEventsSocketPath returns the default per-user Unix socket path for
// sharing the runner's Connect stream with local CLI watchers. Returns "" on
// Windows or when home is empty.
func DefaultEventsSocketPath(home string) string {
	if runtime.GOOS == "windows" {
		return ""
	}
	home = strings.TrimSpace(home)
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".gitslice", "runner-events.sock")
}

// ResolveEventsSocketPath resolves an explicit CLI flag or env override against
// the default socket path. "none", "off", or "false" disables the socket.
func ResolveEventsSocketPath(explicit, home string, getenv func(string) string) string {
	raw := strings.TrimSpace(explicit)
	if raw == "" && getenv != nil {
		raw = strings.TrimSpace(getenv(EventsSocketEnv))
	}
	switch strings.ToLower(raw) {
	case "none", "off", "false", "0":
		return ""
	case "":
		return DefaultEventsSocketPath(home)
	default:
		return raw
	}
}

// TokenFingerprint returns a non-reversible short hex hash of an auth token so
// local CLI clients only reuse a runner socket authenticated as the same
// principal.
func TokenFingerprint(token string) string {
	token = strings.TrimSpace(token)
	if token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:16])
}

func normalizeEventServerAddr(addr string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(addr), "/"))
}

// LocalEventSubscribeRequest is the single-line JSON handshake sent by a local
// CLI watcher to the runner's Unix domain socket.
type LocalEventSubscribeRequest struct {
	ServerAddr       string   `json:"server_addr"`
	TokenHash        string   `json:"token_hash"`
	ChangesetIDs     []string `json:"changeset_ids,omitempty"`
	AutomationRunIDs []string `json:"automation_run_ids,omitempty"`
	IncludeInbox     bool     `json:"include_inbox,omitempty"`
	IncludeSnapshot  bool     `json:"include_snapshot,omitempty"`
}

// LocalEventHandshakeResponse is the single-line JSON response returned by the
// runner before streaming newline-delimited protojson WatchEvent frames.
type LocalEventHandshakeResponse struct {
	OK       bool   `json:"ok"`
	DaemonID string `json:"daemon_id,omitempty"`
	Error    string `json:"error,omitempty"`
}

type localEventSubscriber struct {
	id               int64
	changesetIDs     map[string]struct{}
	automationRunIDs map[string]struct{}
	includeInbox     bool
	includeSnapshot  bool
	snapshotSent     bool
	events           chan []byte
	done             chan struct{}
	closeOnce        sync.Once
}

func (s *localEventSubscriber) closeDone() {
	s.closeOnce.Do(func() {
		close(s.done)
	})
}

func (s *localEventSubscriber) matchesLocked(ev *corev1.WatchEvent) bool {
	if ev == nil {
		return false
	}
	switch ev.GetKind() {
	case "snapshot":
		if !s.includeSnapshot || s.snapshotSent {
			return false
		}
		s.snapshotSent = true
		return true
	case "notification.created":
		return s.includeInbox
	case "automation.updated":
		if _, ok := s.automationRunIDs[ev.GetRunId()]; ok {
			return true
		}
		if ar := ev.GetAutomationRun(); ar != nil {
			if _, ok := s.automationRunIDs[ar.GetParentRunId()]; ok {
				return true
			}
			if _, ok := s.changesetIDs[ar.GetChangesetId()]; ok {
				return true
			}
		}
		if _, ok := s.changesetIDs[ev.GetChangesetId()]; ok {
			return true
		}
		return false
	default:
		if _, ok := s.changesetIDs[ev.GetChangesetId()]; ok {
			return true
		}
		return false
	}
}

type eventRelayHub struct {
	mu     sync.Mutex
	nextID int64
	subs   map[int64]*localEventSubscriber
}

func newEventRelayHub() *eventRelayHub {
	return &eventRelayHub{
		subs: map[int64]*localEventSubscriber{},
	}
}

func (h *eventRelayHub) add(req LocalEventSubscribeRequest) *localEventSubscriber {
	csSet := make(map[string]struct{}, len(req.ChangesetIDs))
	for _, id := range req.ChangesetIDs {
		if id = strings.TrimSpace(id); id != "" {
			csSet[id] = struct{}{}
		}
	}
	runSet := make(map[string]struct{}, len(req.AutomationRunIDs))
	for _, id := range req.AutomationRunIDs {
		if id = strings.TrimSpace(id); id != "" {
			runSet[id] = struct{}{}
		}
	}
	h.mu.Lock()
	h.nextID++
	sub := &localEventSubscriber{
		id:               h.nextID,
		changesetIDs:     csSet,
		automationRunIDs: runSet,
		includeInbox:     req.IncludeInbox,
		includeSnapshot:  req.IncludeSnapshot,
		events:           make(chan []byte, 64),
		done:             make(chan struct{}),
	}
	h.subs[sub.id] = sub
	h.mu.Unlock()
	return sub
}

func (h *eventRelayHub) remove(id int64) {
	h.mu.Lock()
	sub := h.subs[id]
	delete(h.subs, id)
	h.mu.Unlock()
	if sub != nil {
		sub.closeDone()
	}
}

// disconnectAll closes every active local subscriber when the upstream
// RunnerService.Connect stream drops, so local CLI watchers immediately fall
// back to direct NotificationService.WatchEvents instead of hanging.
func (h *eventRelayHub) disconnectAll() {
	if h == nil {
		return
	}
	h.mu.Lock()
	subs := make([]*localEventSubscriber, 0, len(h.subs))
	for id, sub := range h.subs {
		subs = append(subs, sub)
		delete(h.subs, id)
	}
	h.mu.Unlock()
	for _, sub := range subs {
		sub.closeDone()
	}
}

func (h *eventRelayHub) count() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

func (h *eventRelayHub) aggregate() *corev1.SubscribeEvents {
	h.mu.Lock()
	defer h.mu.Unlock()
	csSet := map[string]struct{}{}
	runSet := map[string]struct{}{}
	includeInbox := false
	for _, sub := range h.subs {
		for id := range sub.changesetIDs {
			csSet[id] = struct{}{}
		}
		for id := range sub.automationRunIDs {
			runSet[id] = struct{}{}
		}
		if sub.includeInbox {
			includeInbox = true
		}
	}
	csIDs := make([]string, 0, len(csSet))
	for id := range csSet {
		csIDs = append(csIDs, id)
	}
	sort.Strings(csIDs)
	runIDs := make([]string, 0, len(runSet))
	for id := range runSet {
		runIDs = append(runIDs, id)
	}
	sort.Strings(runIDs)
	return &corev1.SubscribeEvents{
		ChangesetIds:     csIDs,
		AutomationRunIds: runIDs,
		IncludeInbox:     includeInbox,
	}
}

func (h *eventRelayHub) fanOut(ev *corev1.WatchEvent) {
	if h == nil || ev == nil {
		return
	}
	raw, err := protojson.Marshal(ev)
	if err != nil {
		return
	}
	line := append(raw, '\n')
	h.mu.Lock()
	subs := make([]*localEventSubscriber, 0, len(h.subs))
	for _, sub := range h.subs {
		if sub.matchesLocked(ev) {
			subs = append(subs, sub)
		}
	}
	h.mu.Unlock()
	for _, sub := range subs {
		select {
		case <-sub.done:
		case sub.events <- line:
		default:
		}
	}
}

// HasEventSubscribers reports whether local CLI watchers are currently
// multiplexing through this daemon's Connect stream.
func (d *Daemon) HasEventSubscribers() bool {
	return d != nil && d.eventRelay != nil && d.eventRelay.count() > 0
}

// HandleEventNotice forwards a WatchEvent pushed over RunnerService.Connect to
// any matching local Unix socket subscribers.
func (d *Daemon) HandleEventNotice(ev *corev1.WatchEvent) {
	if d == nil || d.eventRelay == nil {
		return
	}
	d.eventRelay.fanOut(ev)
}

func (d *Daemon) syncEventSubscriptions(ctx context.Context) {
	if d == nil || d.eventRelay == nil {
		return
	}
	d.subSyncMu.Lock()
	defer d.subSyncMu.Unlock()
	sub := d.eventRelay.aggregate()
	if ctx == nil {
		ctx = context.Background()
	}
	sendCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_ = d.sendDaemonMessage(sendCtx, SubscribeEventsDaemonMessage(sub))
}

func (d *Daemon) startEventsSocketServer(ctx context.Context) func() {
	sockPath := strings.TrimSpace(d.EventsSocket)
	if sockPath == "" || runtime.GOOS == "windows" {
		return func() {}
	}
	dir := filepath.Dir(sockPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return func() {}
	}
	// Tighten existing ~/.gitslice directory permissions when it is our private dir.
	if filepath.Base(dir) == ".gitslice" {
		_ = os.Chmod(dir, 0o700)
	}
	// Only remove an existing socket file if no live process is listening on it.
	if info, err := os.Lstat(sockPath); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return func() {}
		}
		if probe, derr := net.DialTimeout("unix", sockPath, 150*time.Millisecond); derr == nil {
			_ = probe.Close()
			return func() {}
		}
		_ = os.Remove(sockPath)
	}
	lis, err := net.Listen("unix", sockPath)
	if err != nil {
		return func() {}
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = lis.Close()
		_ = os.Remove(sockPath)
		return func() {}
	}
	sockInfo, _ := os.Lstat(sockPath)

	go func() {
		<-ctx.Done()
		_ = lis.Close()
	}()
	go func() {
		for {
			conn, aerr := lis.Accept()
			if aerr != nil {
				return
			}
			go d.serveLocalEventConn(ctx, conn)
		}
	}()
	return func() {
		_ = lis.Close()
		if sockInfo != nil {
			if cur, err := os.Lstat(sockPath); err == nil && os.SameFile(sockInfo, cur) {
				_ = os.Remove(sockPath)
			}
			return
		}
		_ = os.Remove(sockPath)
	}
}

func (d *Daemon) tryAttachSubscriber(req LocalEventSubscribeRequest) (*localEventSubscriber, string, <-chan struct{}, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.SendQueue == nil || d.Detaching.Load() {
		return nil, "", d.connectedCh, false
	}
	sub := d.eventRelay.add(req)
	return sub, d.DaemonID, nil, true
}

func (d *Daemon) serveLocalEventConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	limited := bufio.NewReader(io.LimitReader(conn, localCheckMaxRequestBytes))
	line, err := limited.ReadBytes('\n')
	if err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	var opEnvelope struct {
		Op string `json:"op"`
	}
	if err := json.Unmarshal(line, &opEnvelope); err != nil {
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: "invalid_request"})
		return
	}
	switch strings.TrimSpace(opEnvelope.Op) {
	case LocalSocketOpRunCheck:
		d.serveLocalCheckConn(ctx, conn, line)
		return
	case "", "subscribe":
		// Fall through to event subscription handshake below.
	default:
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: "unsupported_op"})
		return
	}

	var req LocalEventSubscribeRequest
	if err := json.Unmarshal(line, &req); err != nil {
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: "invalid_request"})
		return
	}

	if normalizeEventServerAddr(req.ServerAddr) != normalizeEventServerAddr(d.Host.ServerAddr) {
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: "server_mismatch"})
		return
	}
	expectedHash := TokenFingerprint(d.Host.Token)
	gotHash := strings.TrimSpace(req.TokenHash)
	if expectedHash == "" || len(gotHash) != len(expectedHash) || subtle.ConstantTimeCompare([]byte(gotHash), []byte(expectedHash)) != 1 {
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: "identity_mismatch"})
		return
	}
	if len(req.ChangesetIDs) == 0 && len(req.AutomationRunIDs) == 0 && !req.IncludeInbox {
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: "empty_subscription"})
		return
	}

	sub, daemonID, waitCh, ok := d.tryAttachSubscriber(req)
	if !ok {
		// If the runner is detached in Standby, wake it and wait briefly for it to reconnect.
		d.WakeStandby()
		if waitCh != nil {
			timer := time.NewTimer(eventsSocketWakeWait)
			select {
			case <-waitCh:
				timer.Stop()
				sub, daemonID, _, ok = d.tryAttachSubscriber(req)
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return
			}
		}
	}
	if !ok {
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: "runner_not_connected"})
		return
	}
	defer func() {
		d.eventRelay.remove(sub.id)
		d.syncEventSubscriptions(ctx)
		d.NotifyIdle()
	}()

	if !writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: true, DaemonID: daemonID}) {
		return
	}
	d.syncEventSubscriptions(ctx)

	// Detect client disconnect concurrently so we unsubscribe immediately.
	clientClosed := make(chan struct{})
	go func() {
		defer close(clientClosed)
		var buf [1]byte
		_, _ = conn.Read(buf[:])
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-sub.done:
			return
		case <-clientClosed:
			return
		case payload := <-sub.events:
			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, werr := conn.Write(payload); werr != nil {
				return
			}
		}
	}
}

func writeLocalHandshake(conn net.Conn, resp LocalEventHandshakeResponse) bool {
	raw, err := json.Marshal(resp)
	if err != nil {
		return false
	}
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, err = conn.Write(append(raw, '\n'))
	_ = conn.SetWriteDeadline(time.Time{})
	return err == nil
}

// DialEventsSocket connects to a local running runner's event socket and
// subscribes through its live RunnerService.Connect stream. Returns an error
// when no matching live runner is available so callers fall back seamlessly to
// direct NotificationService.WatchEvents.
func DialEventsSocket(ctx context.Context, socketPath, serverAddr, token string, req LocalEventSubscribeRequest) (<-chan *corev1.WatchEvent, func(), error) {
	socketPath = strings.TrimSpace(socketPath)
	if socketPath == "" || runtime.GOOS == "windows" {
		return nil, nil, errors.New("runner events socket disabled")
	}
	var dialer net.Dialer
	dialCtx, cancelDial := context.WithTimeout(ctx, eventsSocketDialTimeout)
	defer cancelDial()
	conn, err := dialer.DialContext(dialCtx, "unix", socketPath)
	if err != nil {
		return nil, nil, err
	}
	req.ServerAddr = serverAddr
	req.TokenHash = TokenFingerprint(token)
	rawReq, err := json.Marshal(req)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
	if _, err := conn.Write(append(rawReq, '\n')); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	_ = conn.SetWriteDeadline(time.Time{})

	_ = conn.SetReadDeadline(time.Now().Add(eventsSocketWakeWait + time.Second))
	reader := bufio.NewReader(conn)
	respLine, err := bufio.NewReader(io.LimitReader(reader, eventsSocketMaxClientReads)).ReadBytes('\n')
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	_ = conn.SetReadDeadline(time.Time{})

	var hs LocalEventHandshakeResponse
	if err := json.Unmarshal(respLine, &hs); err != nil || !hs.OK {
		_ = conn.Close()
		msg := hs.Error
		if msg == "" {
			msg = "handshake rejected"
		}
		return nil, nil, fmt.Errorf("runner events socket: %s", msg)
	}

	events := make(chan *corev1.WatchEvent, 32)
	var closeOnce sync.Once
	var stopCancel func() bool
	closeFn := func() {
		closeOnce.Do(func() {
			if stopCancel != nil {
				stopCancel()
			}
			_ = conn.Close()
		})
	}
	stopCancel = context.AfterFunc(ctx, closeFn)
	go func() {
		defer close(events)
		defer closeFn()
		for {
			line, rerr := reader.ReadBytes('\n')
			if rerr != nil {
				return
			}
			ev := &corev1.WatchEvent{}
			if uerr := protojson.Unmarshal(line, ev); uerr != nil {
				continue
			}
			select {
			case events <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()
	return events, closeFn, nil
}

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
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	eventsSocketSyncTimeout    = 5 * time.Second
	eventsSocketMaxHandshake   = 64 << 10
	eventsSocketMaxClientReads = 64 << 10
	eventsSocketMaxEventBytes  = 4 << 20
	eventsSocketSubBuffer      = 128

	// MaxEventsSocketLogRunIDs mirrors the server's WatchEvents/SubscribeEvents
	// cap on distinct concurrent log_run_ids per watch session.
	MaxEventsSocketLogRunIDs = 8

	// LocalEventErrorLogCapacityExceeded is returned in
	// LocalEventHandshakeResponse.Error when admitting a local subscriber would
	// push the daemon's shared watch session over MaxEventsSocketLogRunIDs.
	LocalEventErrorLogCapacityExceeded = "log_subscription_capacity_exceeded"
)

var (
	// ErrEventsSocketLogCapacityExceeded is returned by DialEventsSocket when
	// the local runner's shared watch session cannot admit additional log_run_ids
	// without exceeding MaxEventsSocketLogRunIDs. Callers should transparently
	// fall back to a direct NotificationService.WatchEvents gRPC stream.
	ErrEventsSocketLogCapacityExceeded = errors.New("runner events socket: " + LocalEventErrorLogCapacityExceeded)

	// eventsSocketKeepaliveIntervalNanos controls how often the local runner socket
	// writes a lightweight heartbeat frame to detect stalled CLI watchers.
	// Atomic for deterministic race-free tests.
	eventsSocketKeepaliveIntervalNanos atomic.Int64

	// eventsSocketReadTimeoutNanos controls how long DialEventsSocket waits without
	// receiving any event or keepalive frame before closing the local socket so
	// callers fail over to direct WatchEvents. Atomic for deterministic race-free tests.
	eventsSocketReadTimeoutNanos atomic.Int64

	errEventsSocketLineTooLong = errors.New("runner events socket: line exceeds maximum length")
	eventsSocketHeartbeatFrame = []byte("{\"kind\":\"heartbeat\"}\n")
)

func init() {
	eventsSocketKeepaliveIntervalNanos.Store(int64(30 * time.Second))
	eventsSocketReadTimeoutNanos.Store(int64(95 * time.Second))
}

func getEventsSocketKeepaliveInterval() time.Duration {
	return time.Duration(eventsSocketKeepaliveIntervalNanos.Load())
}

func getEventsSocketReadTimeout() time.Duration {
	return time.Duration(eventsSocketReadTimeoutNanos.Load())
}

// readBoundedLine reads one newline-delimited frame from r without exceeding
// maxBytes and without wrapping r in a second bufio.Reader (so bytes already
// buffered after '\n' remain intact for subsequent reads).
func readBoundedLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var out []byte
	for {
		frag, err := r.ReadSlice('\n')
		if maxBytes > 0 && len(out)+len(frag) > maxBytes {
			return nil, errEventsSocketLineTooLong
		}
		if len(frag) > 0 {
			out = append(out, frag...)
		}
		if err == nil {
			return out, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return nil, err
	}
}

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

// LocalSliceRef identifies a slice in a LocalEventSubscribeRequest.
type LocalSliceRef struct {
	Account string `json:"account"`
	Slice   string `json:"slice"`
}

func normalizeLocalSliceKey(account, slice string) (string, LocalSliceRef, bool) {
	acct := strings.ToLower(strings.TrimSpace(account))
	sl := strings.ToLower(strings.TrimSpace(slice))
	if acct == "" || sl == "" {
		return "", LocalSliceRef{}, false
	}
	return acct + "/" + sl, LocalSliceRef{Account: acct, Slice: sl}, true
}

func parseSeqCursor(raw string) (int64, bool) {
	if !strings.HasPrefix(raw, "seq:") {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(raw, "seq:"), 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func parseTimeCursor(raw string) (time.Time, bool) {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

// compareWatchCursors compares two non-empty cursors of the same format
// ("seq:<N>" or RFC3339/RFC3339Nano). Returns (-1/0/1, true) when comparable,
// or (0, false) when the cursor formats differ or are opaque.
func compareWatchCursors(a, b string) (int, bool) {
	if sa, okA := parseSeqCursor(a); okA {
		if sb, okB := parseSeqCursor(b); okB {
			switch {
			case sa < sb:
				return -1, true
			case sa > sb:
				return 1, true
			default:
				return 0, true
			}
		}
		return 0, false
	}
	if ta, okA := parseTimeCursor(a); okA {
		if tb, okB := parseTimeCursor(b); okB {
			switch {
			case ta.Before(tb):
				return -1, true
			case ta.After(tb):
				return 1, true
			default:
				return 0, true
			}
		}
		return 0, false
	}
	return 0, false
}

// LocalEventSubscribeRequest is the single-line JSON handshake sent by a local
// CLI watcher to the runner's Unix domain socket.
type LocalEventSubscribeRequest struct {
	ServerAddr         string           `json:"server_addr"`
	TokenHash          string           `json:"token_hash"`
	ChangesetIDs       []string         `json:"changeset_ids,omitempty"`
	AutomationRunIDs   []string         `json:"automation_run_ids,omitempty"`
	SliceRefs          []LocalSliceRef  `json:"slice_refs,omitempty"`
	AccountRunners     []string         `json:"account_runners,omitempty"`
	AccountAutomations []string         `json:"account_automations,omitempty"`
	LogRunIDs          []string         `json:"log_run_ids,omitempty"`
	LogAfterSeq        map[string]int64 `json:"log_after_seq,omitempty"`
	SinceCursor        string           `json:"since_cursor,omitempty"`
	IncludeInbox       bool             `json:"include_inbox,omitempty"`
	IncludeSnapshot    bool             `json:"include_snapshot,omitempty"`
}

func hasLocalEventTargets(req LocalEventSubscribeRequest) bool {
	if req.IncludeInbox {
		return true
	}
	for _, id := range req.ChangesetIDs {
		if strings.TrimSpace(id) != "" {
			return true
		}
	}
	for _, id := range req.AutomationRunIDs {
		if strings.TrimSpace(id) != "" {
			return true
		}
	}
	for _, ref := range req.SliceRefs {
		if _, _, ok := normalizeLocalSliceKey(ref.Account, ref.Slice); ok {
			return true
		}
	}
	for _, acct := range req.AccountRunners {
		if strings.TrimSpace(acct) != "" {
			return true
		}
	}
	for _, acct := range req.AccountAutomations {
		if strings.TrimSpace(acct) != "" {
			return true
		}
	}
	for _, id := range req.LogRunIDs {
		if strings.TrimSpace(id) != "" {
			return true
		}
	}
	return false
}

// LocalEventHandshakeResponse is the single-line JSON response returned by the
// runner before streaming newline-delimited protojson WatchEvent frames.
type LocalEventHandshakeResponse struct {
	OK       bool   `json:"ok"`
	DaemonID string `json:"daemon_id,omitempty"`
	Error    string `json:"error,omitempty"`
}

type localEventSubscriber struct {
	id                 int64
	changesetIDs       map[string]struct{}
	automationRunIDs   map[string]struct{}
	sliceRefs          map[string]LocalSliceRef
	accountRunners     map[string]struct{}
	accountAutomations map[string]struct{}
	logRunIDs          map[string]struct{}
	pendingLogAfterSeq map[string]int64
	pendingSinceCursor string
	includeInbox       bool
	includeSnapshot    bool
	snapshotSent       bool
	events             chan []byte
	done               chan struct{}
	closeMu            sync.Mutex
	closed             bool
	onClose            func()
}

func (s *localEventSubscriber) setOnClose(fn func()) {
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		if fn != nil {
			fn()
		}
		return
	}
	s.onClose = fn
	s.closeMu.Unlock()
}

func (s *localEventSubscriber) isClosed() bool {
	s.closeMu.Lock()
	closed := s.closed
	s.closeMu.Unlock()
	return closed
}

func (s *localEventSubscriber) closeDone() {
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return
	}
	s.closed = true
	fn := s.onClose
	s.onClose = nil
	close(s.done)
	s.closeMu.Unlock()
	if fn != nil {
		fn()
	}
}

func (s *localEventSubscriber) matchesChangeset(id string) bool {
	if len(s.changesetIDs) == 0 {
		return false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	_, ok := s.changesetIDs[id]
	return ok
}

func (s *localEventSubscriber) matchesAutomationRun(id string) bool {
	if len(s.automationRunIDs) == 0 {
		return false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	_, ok := s.automationRunIDs[id]
	return ok
}

func (s *localEventSubscriber) matchesSlice(ref *corev1.SliceRef) bool {
	if ref == nil || len(s.sliceRefs) == 0 {
		return false
	}
	key, _, ok := normalizeLocalSliceKey(ref.GetAccount(), ref.GetSlice())
	if !ok {
		return false
	}
	_, matched := s.sliceRefs[key]
	return matched
}

func (s *localEventSubscriber) matchesAccountRunner(acct string) bool {
	if len(s.accountRunners) == 0 {
		return false
	}
	acct = strings.ToLower(strings.TrimSpace(acct))
	if acct == "" {
		return false
	}
	_, ok := s.accountRunners[acct]
	return ok
}

func (s *localEventSubscriber) matchesAccountAutomation(acct string) bool {
	if len(s.accountAutomations) == 0 {
		return false
	}
	acct = strings.ToLower(strings.TrimSpace(acct))
	if acct == "" {
		return false
	}
	_, ok := s.accountAutomations[acct]
	return ok
}

func (s *localEventSubscriber) matchesLogRun(id string) bool {
	if len(s.logRunIDs) == 0 {
		return false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	_, ok := s.logRunIDs[id]
	return ok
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
	case "resync":
		return true
	case "heartbeat":
		return false
	case "notification.created", "notification.updated":
		return s.includeInbox
	case "runner.updated":
		return s.matchesAccountRunner(ev.GetAccount()) || s.matchesAccountRunner(ev.GetRunner().GetAccount())
	case "account.automations.updated":
		return s.matchesAccountAutomation(ev.GetAccount()) || s.matchesAccountAutomation(ev.GetAutomationRun().GetAccount())
	case "run.log":
		return s.matchesLogRun(ev.GetRunId()) || s.matchesLogRun(ev.GetEntityId()) || s.matchesLogRun(ev.GetLogSourceRunId())
	case "issue.updated", "release.updated", "mirror.updated", "slice.updated":
		return s.matchesSlice(ev.GetSlice())
	case "review.updated":
		return s.matchesChangeset(ev.GetChangesetId()) ||
			s.matchesChangeset(ev.GetChangeset().GetId()) ||
			s.matchesSlice(ev.GetSlice()) ||
			s.matchesSlice(ev.GetChangeset().GetAuthoringSlice())
	case "automation.updated":
		if s.matchesAutomationRun(ev.GetRunId()) {
			return true
		}
		if s.matchesAccountAutomation(ev.GetAccount()) {
			return true
		}
		if ar := ev.GetAutomationRun(); ar != nil {
			if s.matchesAutomationRun(ar.GetId()) || s.matchesAutomationRun(ar.GetParentRunId()) {
				return true
			}
			if s.matchesChangeset(ar.GetChangesetId()) || s.matchesAccountAutomation(ar.GetAccount()) {
				return true
			}
		}
		return s.matchesChangeset(ev.GetChangesetId()) || s.matchesSlice(ev.GetSlice())
	default:
		return s.matchesChangeset(ev.GetChangesetId()) ||
			s.matchesChangeset(ev.GetChangeset().GetId()) ||
			s.matchesChangeset(ev.GetCheckRun().GetChangesetId()) ||
			s.matchesSlice(ev.GetSlice()) ||
			s.matchesSlice(ev.GetChangeset().GetAuthoringSlice())
	}
}

type hubLogSourceKey struct {
	sourceRunID   string
	sourceKind    string
	sourceAttempt int32
}

type eventRelaySyncPending struct {
	sinceCursors map[int64]string
	logAfterSeqs map[int64]map[string]int64
	rewoundLogs  map[string]int64
}

type eventRelayHub struct {
	mu            sync.Mutex
	nextID        int64
	subs          map[int64]*localEventSubscriber
	lastCursor    string
	lastLogSeq    map[string]int64
	lastLogSource map[string]hubLogSourceKey
}

func newEventRelayHub() *eventRelayHub {
	return &eventRelayHub{
		subs:          map[int64]*localEventSubscriber{},
		lastLogSeq:    map[string]int64{},
		lastLogSource: map[string]hubLogSourceKey{},
	}
}

func (h *eventRelayHub) add(req LocalEventSubscribeRequest) *localEventSubscriber {
	sub, _ := h.tryAdd(req)
	return sub
}

// tryAdd validates admission control (distinct active log_run_ids <= MaxEventsSocketLogRunIDs)
// atomically under h.mu before attaching the subscriber. If admitting req would
// exceed the cap, it returns (nil, LocalEventErrorLogCapacityExceeded) without
// mutating active subscribers so the shared upstream session stays healthy.
func (h *eventRelayHub) tryAdd(req LocalEventSubscribeRequest) (*localEventSubscriber, string) {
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
	sliceSet := make(map[string]LocalSliceRef, len(req.SliceRefs))
	for _, ref := range req.SliceRefs {
		if key, norm, ok := normalizeLocalSliceKey(ref.Account, ref.Slice); ok {
			sliceSet[key] = norm
		}
	}
	acctSet := make(map[string]struct{}, len(req.AccountRunners))
	for _, acct := range req.AccountRunners {
		if acct = strings.ToLower(strings.TrimSpace(acct)); acct != "" {
			acctSet[acct] = struct{}{}
		}
	}
	acctAutoSet := make(map[string]struct{}, len(req.AccountAutomations))
	for _, acct := range req.AccountAutomations {
		if acct = strings.ToLower(strings.TrimSpace(acct)); acct != "" {
			acctAutoSet[acct] = struct{}{}
		}
	}
	logSet := make(map[string]struct{}, len(req.LogRunIDs))
	for _, id := range req.LogRunIDs {
		if id = strings.TrimSpace(id); id != "" {
			logSet[id] = struct{}{}
		}
	}
	var pendingLogAfter map[string]int64
	if len(req.LogAfterSeq) > 0 && len(logSet) > 0 {
		for rawID, seq := range req.LogAfterSeq {
			id := strings.TrimSpace(rawID)
			if id == "" || seq < 0 {
				continue
			}
			if _, ok := logSet[id]; !ok {
				continue
			}
			if pendingLogAfter == nil {
				pendingLogAfter = make(map[string]int64, len(req.LogAfterSeq))
			}
			pendingLogAfter[id] = seq
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if len(logSet) > 0 {
		distinctLogs := make(map[string]struct{}, MaxEventsSocketLogRunIDs+len(logSet))
		for _, existing := range h.subs {
			for id := range existing.logRunIDs {
				distinctLogs[id] = struct{}{}
			}
		}
		for id := range logSet {
			distinctLogs[id] = struct{}{}
		}
		if len(distinctLogs) > MaxEventsSocketLogRunIDs {
			return nil, LocalEventErrorLogCapacityExceeded
		}
	}

	h.nextID++
	sub := &localEventSubscriber{
		id:                 h.nextID,
		changesetIDs:       csSet,
		automationRunIDs:   runSet,
		sliceRefs:          sliceSet,
		accountRunners:     acctSet,
		accountAutomations: acctAutoSet,
		logRunIDs:          logSet,
		pendingLogAfterSeq: pendingLogAfter,
		pendingSinceCursor: strings.TrimSpace(req.SinceCursor),
		includeInbox:       req.IncludeInbox,
		includeSnapshot:    req.IncludeSnapshot,
		events:             make(chan []byte, eventsSocketSubBuffer),
		done:               make(chan struct{}),
	}
	h.subs[sub.id] = sub
	return sub, ""
}

func (h *eventRelayHub) pruneLogStateLocked() {
	if len(h.subs) == 0 {
		clear(h.lastLogSeq)
		clear(h.lastLogSource)
		return
	}
	if len(h.lastLogSeq) == 0 && len(h.lastLogSource) == 0 {
		return
	}
	activeLogs := make(map[string]struct{}, MaxEventsSocketLogRunIDs)
	for _, sub := range h.subs {
		for id := range sub.logRunIDs {
			activeLogs[id] = struct{}{}
		}
	}
	for id := range h.lastLogSeq {
		if _, ok := activeLogs[id]; !ok {
			delete(h.lastLogSeq, id)
		}
	}
	for id := range h.lastLogSource {
		if _, ok := activeLogs[id]; !ok {
			delete(h.lastLogSource, id)
		}
	}
}

func (h *eventRelayHub) remove(id int64) bool {
	h.mu.Lock()
	sub, ok := h.subs[id]
	if ok {
		delete(h.subs, id)
		if len(h.subs) == 0 {
			h.lastCursor = ""
		}
		h.pruneLogStateLocked()
	}
	h.mu.Unlock()
	if sub != nil {
		sub.closeDone()
	}
	return ok
}

// disconnectAll closes every active local subscriber when the upstream
// RunnerService.Connect stream drops, so local CLI watchers immediately fall
// back to direct NotificationService.WatchEvents instead of hanging.
func (h *eventRelayHub) disconnectAll() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.lastCursor = ""
	clear(h.lastLogSeq)
	clear(h.lastLogSource)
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

func (h *eventRelayHub) activeLogRunCount() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	distinct := make(map[string]struct{}, MaxEventsSocketLogRunIDs)
	for _, sub := range h.subs {
		for id := range sub.logRunIDs {
			distinct[id] = struct{}{}
		}
	}
	return len(distinct)
}

func (h *eventRelayHub) aggregate() *corev1.SubscribeEvents {
	sub, _ := h.aggregateWithSync()
	return sub
}

func (h *eventRelayHub) aggregateWithSync() (*corev1.SubscribeEvents, eventRelaySyncPending) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.subs) == 0 {
		return &corev1.SubscribeEvents{}, eventRelaySyncPending{}
	}
	csSet := map[string]struct{}{}
	runSet := map[string]struct{}{}
	sliceSet := map[string]LocalSliceRef{}
	acctSet := map[string]struct{}{}
	acctAutoSet := map[string]struct{}{}
	logSet := map[string]struct{}{}
	includeInbox := false

	// Sort subscriber IDs for deterministic cursor tie-breaking.
	subIDs := make([]int64, 0, len(h.subs))
	for id := range h.subs {
		subIDs = append(subIDs, id)
	}
	sort.Slice(subIDs, func(i, j int) bool { return subIDs[i] < subIDs[j] })

	var pending eventRelaySyncPending
	earliestPending := ""
	minPendingLogSeq := map[string]int64{}
	for _, id := range subIDs {
		sub := h.subs[id]
		for csID := range sub.changesetIDs {
			csSet[csID] = struct{}{}
		}
		for runID := range sub.automationRunIDs {
			runSet[runID] = struct{}{}
		}
		for key, ref := range sub.sliceRefs {
			sliceSet[key] = ref
		}
		for acct := range sub.accountRunners {
			acctSet[acct] = struct{}{}
		}
		for acct := range sub.accountAutomations {
			acctAutoSet[acct] = struct{}{}
		}
		for logID := range sub.logRunIDs {
			logSet[logID] = struct{}{}
		}
		for logID, seq := range sub.pendingLogAfterSeq {
			if pending.logAfterSeqs == nil {
				pending.logAfterSeqs = make(map[int64]map[string]int64)
			}
			if pending.logAfterSeqs[sub.id] == nil {
				pending.logAfterSeqs[sub.id] = make(map[string]int64)
			}
			pending.logAfterSeqs[sub.id][logID] = seq
			if prev, ok := minPendingLogSeq[logID]; !ok || seq < prev {
				minPendingLogSeq[logID] = seq
			}
		}
		if sub.includeInbox {
			includeInbox = true
		}
		if c := sub.pendingSinceCursor; c != "" {
			if pending.sinceCursors == nil {
				pending.sinceCursors = make(map[int64]string)
			}
			pending.sinceCursors[sub.id] = c
			if earliestPending == "" {
				earliestPending = c
			} else if cmp, ok := compareWatchCursors(c, earliestPending); ok {
				if cmp < 0 {
					earliestPending = c
				}
			} else if c < earliestPending {
				earliestPending = c
			}
		}
	}

	sinceCursor := h.lastCursor
	if earliestPending != "" {
		if sinceCursor == "" {
			sinceCursor = earliestPending
		} else if cmp, ok := compareWatchCursors(earliestPending, sinceCursor); ok {
			if cmp < 0 {
				sinceCursor = earliestPending
			}
		} else {
			// When cursor formats differ (e.g. RFC3339 vs seq:N), honor the
			// newly joining subscriber's explicit cursor.
			sinceCursor = earliestPending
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

	sliceKeys := make([]string, 0, len(sliceSet))
	for key := range sliceSet {
		sliceKeys = append(sliceKeys, key)
	}
	sort.Strings(sliceKeys)
	sliceRefs := make([]*corev1.SliceRef, 0, len(sliceKeys))
	for _, key := range sliceKeys {
		ref := sliceSet[key]
		sliceRefs = append(sliceRefs, &corev1.SliceRef{
			Account: ref.Account,
			Slice:   ref.Slice,
		})
	}

	acctRunners := make([]string, 0, len(acctSet))
	for acct := range acctSet {
		acctRunners = append(acctRunners, acct)
	}
	sort.Strings(acctRunners)

	acctAutos := make([]string, 0, len(acctAutoSet))
	for acct := range acctAutoSet {
		acctAutos = append(acctAutos, acct)
	}
	sort.Strings(acctAutos)

	logRunIDs := make([]string, 0, len(logSet))
	for id := range logSet {
		logRunIDs = append(logRunIDs, id)
	}
	sort.Strings(logRunIDs)

	var logAfterSeq map[string]int64
	for _, logID := range logRunIDs {
		lastSeq, hasLast := h.lastLogSeq[logID]
		pendSeq, hasPending := minPendingLogSeq[logID]
		var chosen int64
		hasChosen := false
		switch {
		case hasPending && hasLast:
			chosen = lastSeq
			if pendSeq < chosen {
				chosen = pendSeq
				if pending.rewoundLogs == nil {
					pending.rewoundLogs = make(map[string]int64)
				}
				pending.rewoundLogs[logID] = chosen
			}
			hasChosen = true
		case hasPending:
			chosen = pendSeq
			if chosen > 0 {
				if pending.rewoundLogs == nil {
					pending.rewoundLogs = make(map[string]int64)
				}
				pending.rewoundLogs[logID] = chosen
			}
			hasChosen = true
		case hasLast:
			chosen = lastSeq
			hasChosen = true
		}
		if hasChosen && chosen > 0 {
			if logAfterSeq == nil {
				logAfterSeq = make(map[string]int64, len(logRunIDs))
			}
			logAfterSeq[logID] = chosen
		}
	}

	return &corev1.SubscribeEvents{
		ChangesetIds:       csIDs,
		AutomationRunIds:   runIDs,
		IncludeInbox:       includeInbox,
		SliceRefs:          sliceRefs,
		AccountRunners:     acctRunners,
		AccountAutomations: acctAutos,
		LogRunIds:          logRunIDs,
		LogAfterSeq:        logAfterSeq,
		SinceCursor:        sinceCursor,
	}, pending
}

func (h *eventRelayHub) markSynced(pending eventRelaySyncPending, sentCursor string) {
	if len(pending.sinceCursors) == 0 && len(pending.logAfterSeqs) == 0 && len(pending.rewoundLogs) == 0 && sentCursor == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, cursor := range pending.sinceCursors {
		if sub := h.subs[id]; sub != nil && sub.pendingSinceCursor == cursor {
			sub.pendingSinceCursor = ""
		}
	}
	for id, perLog := range pending.logAfterSeqs {
		if sub := h.subs[id]; sub != nil && len(sub.pendingLogAfterSeq) > 0 {
			for logID, seq := range perLog {
				if cur, ok := sub.pendingLogAfterSeq[logID]; ok && cur == seq {
					delete(sub.pendingLogAfterSeq, logID)
				}
			}
		}
	}
	if len(h.subs) > 0 {
		for logID, seq := range pending.rewoundLogs {
			if cur, ok := h.lastLogSeq[logID]; !ok || seq < cur {
				h.lastLogSeq[logID] = seq
			}
		}
		if sentCursor != "" {
			if h.lastCursor == "" {
				h.lastCursor = sentCursor
			} else if cmp, ok := compareWatchCursors(sentCursor, h.lastCursor); !ok || cmp < 0 {
				// If this sync rewound the upstream stream to an older cursor for a
				// newly attached subscriber, track that position until replay advances.
				h.lastCursor = sentCursor
			}
		}
	}
}

// fanOut delivers ev to matching local subscribers. If a slow subscriber's
// buffer overflows, that subscriber is evicted and closed (returning the
// evicted count) instead of silently dropping events, so its CLI client
// immediately detects EOF and fails over from lastCursor.
func (h *eventRelayHub) fanOut(ev *corev1.WatchEvent) int {
	if h == nil || ev == nil {
		return 0
	}
	raw, err := protojson.Marshal(ev)
	if err != nil {
		return 0
	}
	line := append(raw, '\n')
	h.mu.Lock()
	if ev.GetKind() != "heartbeat" && len(h.subs) > 0 {
		if cursor := strings.TrimSpace(ev.GetCursor()); cursor != "" {
			h.lastCursor = cursor
		}
		if ev.GetKind() == "run.log" {
			logID := strings.TrimSpace(ev.GetRunId())
			if logID == "" {
				logID = strings.TrimSpace(ev.GetEntityId())
			}
			if logID != "" {
				src := hubLogSourceKey{
					sourceRunID:   strings.TrimSpace(ev.GetLogSourceRunId()),
					sourceKind:    strings.TrimSpace(ev.GetLogSourceKind()),
					sourceAttempt: ev.GetLogSourceAttempt(),
				}
				if src != (hubLogSourceKey{}) {
					if prev, hadPrev := h.lastLogSource[logID]; hadPrev && prev != src {
						h.lastLogSeq[logID] = 0
					}
					h.lastLogSource[logID] = src
				}
				if off := ev.GetLogOffset(); off > h.lastLogSeq[logID] {
					h.lastLogSeq[logID] = off
				}
			}
		}
	}
	subs := make([]*localEventSubscriber, 0, len(h.subs))
	for _, sub := range h.subs {
		if sub.matchesLocked(ev) {
			subs = append(subs, sub)
		}
	}
	h.mu.Unlock()

	var evicted []*localEventSubscriber
	for _, sub := range subs {
		select {
		case <-sub.done:
		case sub.events <- line:
		default:
			evicted = append(evicted, sub)
		}
	}
	if len(evicted) == 0 {
		return 0
	}
	removed := 0
	h.mu.Lock()
	for _, sub := range evicted {
		if _, ok := h.subs[sub.id]; ok {
			delete(h.subs, sub.id)
			removed++
		}
	}
	if len(h.subs) == 0 {
		h.lastCursor = ""
	}
	h.pruneLogStateLocked()
	h.mu.Unlock()
	for _, sub := range evicted {
		sub.closeDone()
	}
	return removed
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
	if d.eventRelay.fanOut(ev) > 0 {
		go func() {
			_ = d.syncEventSubscriptions(context.Background())
			d.NotifyIdle()
		}()
	}
}

func (d *Daemon) syncEventSubscriptions(ctx context.Context) error {
	if d == nil || d.eventRelay == nil {
		return nil
	}
	d.subSyncMu.Lock()
	defer d.subSyncMu.Unlock()
	sub, syncedPending := d.eventRelay.aggregateWithSync()
	if ctx == nil {
		ctx = context.Background()
	}
	sendCtx, cancel := context.WithTimeout(ctx, eventsSocketSyncTimeout)
	defer cancel()
	if err := d.sendDaemonMessage(sendCtx, SubscribeEventsDaemonMessage(sub)); err != nil {
		return err
	}
	d.eventRelay.markSynced(syncedPending, sub.GetSinceCursor())
	return nil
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

func (d *Daemon) tryAttachSubscriber(req LocalEventSubscribeRequest) (*localEventSubscriber, string, <-chan struct{}, string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.SendQueue == nil || d.Detaching.Load() {
		return nil, "", d.connectedCh, "runner_not_connected", false
	}
	sub, rejectErr := d.eventRelay.tryAdd(req)
	if rejectErr != "" {
		return nil, "", nil, rejectErr, false
	}
	return sub, d.DaemonID, nil, "", true
}

func (d *Daemon) serveLocalEventConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	reader := bufio.NewReader(conn)
	line, err := readBoundedLine(reader, localCheckMaxRequestBytes)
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
		if len(line) > eventsSocketMaxHandshake {
			writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: "request_too_large"})
			return
		}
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
	if !hasLocalEventTargets(req) {
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: "empty_subscription"})
		return
	}

	sub, daemonID, waitCh, rejectErr, ok := d.tryAttachSubscriber(req)
	if !ok && waitCh != nil {
		// If the runner is detached in Standby, wake it and wait briefly for it to reconnect.
		d.WakeStandby()
		timer := time.NewTimer(eventsSocketWakeWait)
		select {
		case <-waitCh:
			timer.Stop()
			sub, daemonID, _, rejectErr, ok = d.tryAttachSubscriber(req)
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}
	if !ok {
		if rejectErr == "" {
			rejectErr = "runner_not_connected"
		}
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: rejectErr})
		return
	}

	// Sync aggregated subscriptions upstream BEFORE reporting OK to the local
	// watcher. Because sub is already attached, any events emitted during the
	// sync buffer cleanly in sub.events until the write loop starts below.
	if err := d.syncEventSubscriptions(ctx); err != nil {
		removed := d.eventRelay.remove(sub.id)
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: "subscribe_sync_failed"})
		if removed {
			go func() {
				_ = d.syncEventSubscriptions(ctx)
				d.NotifyIdle()
			}()
		} else {
			d.NotifyIdle()
		}
		return
	}

	defer func() {
		if d.eventRelay.remove(sub.id) {
			_ = d.syncEventSubscriptions(ctx)
		}
		d.NotifyIdle()
	}()

	if sub.isClosed() {
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: false, Error: "runner_not_connected"})
		return
	}
	if !writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: true, DaemonID: daemonID}) {
		return
	}
	sub.setOnClose(func() {
		_ = conn.Close()
	})

	// Detect client disconnect concurrently so we unsubscribe immediately.
	clientClosed := make(chan struct{})
	go func() {
		defer close(clientClosed)
		var buf [1]byte
		for {
			if _, rerr := reader.Read(buf[:]); rerr != nil {
				return
			}
		}
	}()

	var keepaliveC <-chan time.Time
	if ka := getEventsSocketKeepaliveInterval(); ka > 0 {
		ticker := time.NewTicker(ka)
		defer ticker.Stop()
		keepaliveC = ticker.C
	}

	writeFrame := func(payload []byte) bool {
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_, werr := conn.Write(payload)
		return werr == nil
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-sub.done:
			return
		case <-clientClosed:
			return
		case payload := <-sub.events:
			if !writeFrame(payload) {
				return
			}
		case <-keepaliveC:
			if !writeFrame(eventsSocketHeartbeatFrame) {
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

	_ = conn.SetReadDeadline(time.Now().Add(eventsSocketWakeWait + eventsSocketSyncTimeout + time.Second))
	reader := bufio.NewReader(conn)
	respLine, err := readBoundedLine(reader, eventsSocketMaxClientReads)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	_ = conn.SetReadDeadline(time.Time{})

	var hs LocalEventHandshakeResponse
	if err := json.Unmarshal(respLine, &hs); err != nil || !hs.OK {
		_ = conn.Close()
		if hs.Error == LocalEventErrorLogCapacityExceeded {
			return nil, nil, ErrEventsSocketLogCapacityExceeded
		}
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
			if rt := getEventsSocketReadTimeout(); rt > 0 {
				_ = conn.SetReadDeadline(time.Now().Add(rt))
			}
			line, rerr := readBoundedLine(reader, eventsSocketMaxEventBytes)
			if rerr != nil {
				return
			}
			ev := &corev1.WatchEvent{}
			if uerr := protojson.Unmarshal(line, ev); uerr != nil {
				continue
			}
			if ev.GetKind() == "heartbeat" {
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

package runnerd

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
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
	ServerAddr       string           `json:"server_addr"`
	TokenHash        string           `json:"token_hash"`
	ChangesetIDs     []string         `json:"changeset_ids,omitempty"`
	RunIDs           []string         `json:"run_ids,omitempty"`
	SliceRefs        []LocalSliceRef  `json:"slice_refs,omitempty"`
	AccountRunners   []string         `json:"account_runners,omitempty"`
	AccountWorkflows []string         `json:"account_workflows,omitempty"`
	LogRunIDs        []string         `json:"log_run_ids,omitempty"`
	LogAfterSeq      map[string]int64 `json:"log_after_seq,omitempty"`
	SinceCursor      string           `json:"since_cursor,omitempty"`
	IncludeInbox     bool             `json:"include_inbox,omitempty"`
	IncludeSnapshot  bool             `json:"include_snapshot,omitempty"`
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
	for _, id := range req.RunIDs {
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
	for _, acct := range req.AccountWorkflows {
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

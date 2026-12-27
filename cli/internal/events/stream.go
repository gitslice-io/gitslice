package events

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/internal/runnerd"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// IsNonRetryableWatchCode reports gRPC status codes that indicate a permanent
// watch failure (auth, invalid args, missing resource) rather than a transient
// transport drop.
func IsNonRetryableWatchCode(code codes.Code) bool {
	switch code {
	case codes.InvalidArgument, codes.Unauthenticated, codes.PermissionDenied, codes.NotFound, codes.Unimplemented, codes.FailedPrecondition:
		return true
	default:
		return false
	}
}

// SleepWithContext sleeps for d or returns ctx.Err() if ctx is canceled first.
func SleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func cloneSliceRefs(refs []*corev1.SliceRef) []*corev1.SliceRef {
	if len(refs) == 0 {
		return nil
	}
	out := make([]*corev1.SliceRef, 0, len(refs))
	for _, ref := range refs {
		if ref == nil {
			continue
		}
		out = append(out, &corev1.SliceRef{
			Account: ref.GetAccount(),
			Slice:   ref.GetSlice(),
		})
	}
	return out
}

func localSliceRefs(refs []*corev1.SliceRef) []runnerd.LocalSliceRef {
	if len(refs) == 0 {
		return nil
	}
	out := make([]runnerd.LocalSliceRef, 0, len(refs))
	for _, ref := range refs {
		if ref == nil {
			continue
		}
		acct := strings.TrimSpace(ref.GetAccount())
		sl := strings.TrimSpace(ref.GetSlice())
		if acct == "" || sl == "" {
			continue
		}
		out = append(out, runnerd.LocalSliceRef{
			Account: acct,
			Slice:   sl,
		})
	}
	return out
}

type logSourceIdentity struct {
	sourceRunID   string
	sourceKind    string
	sourceAttempt int32
}

type logCursorTracker struct {
	seq    map[string]int64
	source map[string]logSourceIdentity
}

func newLogCursorTracker(initial map[string]int64) *logCursorTracker {
	t := &logCursorTracker{
		seq:    make(map[string]int64, len(initial)),
		source: make(map[string]logSourceIdentity),
	}
	for rawID, seq := range initial {
		id := strings.TrimSpace(rawID)
		if id == "" || seq <= 0 {
			continue
		}
		t.seq[id] = seq
	}
	return t
}

func (t *logCursorTracker) observe(ev *corev1.WatchEvent) {
	if t == nil || ev == nil || ev.GetKind() != "run.log" {
		return
	}
	runID := strings.TrimSpace(ev.GetRunId())
	if runID == "" {
		runID = strings.TrimSpace(ev.GetEntityId())
	}
	if runID == "" {
		return
	}
	src := logSourceIdentity{
		sourceRunID:   strings.TrimSpace(ev.GetLogSourceRunId()),
		sourceKind:    strings.TrimSpace(ev.GetLogSourceKind()),
		sourceAttempt: ev.GetLogSourceAttempt(),
	}
	if src != (logSourceIdentity{}) {
		if prev, hadPrev := t.source[runID]; hadPrev && prev != src {
			// Authoritative log source or attempt changed (e.g. linked check retry);
			// reset the per-run sequence high-water mark cleanly.
			delete(t.seq, runID)
		}
		t.source[runID] = src
	}
	if off := ev.GetLogOffset(); off > 0 && off > t.seq[runID] {
		t.seq[runID] = off
	}
}

func (t *logCursorTracker) snapshot() map[string]int64 {
	if t == nil || len(t.seq) == 0 {
		return nil
	}
	out := make(map[string]int64, len(t.seq))
	for id, seq := range t.seq {
		if seq > 0 {
			out[id] = seq
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// OpenPushEventStream opens a resilient push event stream for req. Unless
// direct is true, it first tries multiplexing through a local running runner's
// Unix domain socket (reusing its RunnerService.Connect stream) and falls back
// transparently to NotificationService.WatchEvents with automatic reconnects
// (including when the local runner rejects an overflowing log subscription).
func OpenPushEventStream(
	ctx context.Context,
	conn *grpc.ClientConn,
	authCtx func(context.Context) context.Context,
	serverAddr, token, homeDir string,
	direct bool,
	req *corev1.WatchEventsRequest,
) (<-chan *corev1.WatchEvent, <-chan error) {
	ch := make(chan *corev1.WatchEvent, 64)
	errCh := make(chan error, 1)

	go func() {
		defer close(ch)
		defer close(errCh)

		lastCursor := strings.TrimSpace(req.GetSinceCursor())
		logCursors := newLogCursorTracker(req.GetLogAfterSeq())
		localUsed := false

		// 1. Try local runner socket reuse when permitted.
		if !direct {
			sockPath := runnerd.ResolveEventsSocketPath("", homeDir, os.Getenv)
			if sockPath != "" && strings.TrimSpace(token) != "" {
				localCh, closeLocal, derr := runnerd.DialEventsSocket(ctx, sockPath, serverAddr, token, runnerd.LocalEventSubscribeRequest{
					ChangesetIDs:       append([]string(nil), req.GetChangesetIds()...),
					AutomationRunIDs:   append([]string(nil), req.GetAutomationRunIds()...),
					SliceRefs:          localSliceRefs(req.GetSliceRefs()),
					AccountRunners:     append([]string(nil), req.GetAccountRunners()...),
					AccountAutomations: append([]string(nil), req.GetAccountAutomations()...),
					LogRunIDs:          append([]string(nil), req.GetLogRunIds()...),
					LogAfterSeq:        logCursors.snapshot(),
					SinceCursor:        lastCursor,
					IncludeInbox:       req.GetIncludeInbox(),
					IncludeSnapshot:    req.GetIncludeSnapshot(),
				})
				if derr == nil {
					localUsed = true
					for ev := range localCh {
						if ev.GetKind() == "heartbeat" {
							continue
						}
						if cursor := strings.TrimSpace(ev.GetCursor()); cursor != "" {
							lastCursor = cursor
						}
						logCursors.observe(ev)
						select {
						case ch <- ev:
						case <-ctx.Done():
							closeLocal()
							return
						}
					}
					closeLocal()
					if ctx.Err() != nil {
						return
					}
					// Runner disconnected mid-watch; seamlessly fall through to direct WatchEvents
					// carrying forward lastCursor and per-run log_after_seq so no events are missed.
				} else if errors.Is(derr, runnerd.ErrEventsSocketLogCapacityExceeded) {
					// Local runner shared watch session is at its 8-log admission cap;
					// transparently fall through to a direct WatchEvents gRPC stream.
				}
			}
		}

		// 2. Direct NotificationService.WatchEvents with reconnect + backoff.
		client := corev1.NewNotificationServiceClient(conn)
		backoff := time.Second
		reconnectReq := &corev1.WatchEventsRequest{
			ChangesetIds:       append([]string(nil), req.GetChangesetIds()...),
			AutomationRunIds:   append([]string(nil), req.GetAutomationRunIds()...),
			SliceRefs:          cloneSliceRefs(req.GetSliceRefs()),
			AccountRunners:     append([]string(nil), req.GetAccountRunners()...),
			AccountAutomations: append([]string(nil), req.GetAccountAutomations()...),
			LogRunIds:          append([]string(nil), req.GetLogRunIds()...),
			LogAfterSeq:        logCursors.snapshot(),
			SinceCursor:        lastCursor,
			IncludeInbox:       req.GetIncludeInbox(),
			IncludeSnapshot:    req.GetIncludeSnapshot(),
		}
		if localUsed && lastCursor == "" && (len(reconnectReq.ChangesetIds) > 0 || len(reconnectReq.AutomationRunIds) > 0 || len(reconnectReq.AccountAutomations) > 0) {
			reconnectReq.IncludeSnapshot = true
		}
		for {
			if ctx.Err() != nil {
				return
			}
			reconnectReq.SinceCursor = lastCursor
			reconnectReq.LogAfterSeq = logCursors.snapshot()
			baseCtx := ctx
			if authCtx != nil {
				baseCtx = authCtx(ctx)
			}
			streamCtx, cancel := context.WithCancel(baseCtx)
			stream, err := client.WatchEvents(streamCtx, reconnectReq)
			if err != nil {
				cancel()
				if ctx.Err() != nil {
					return
				}
				if IsNonRetryableWatchCode(grpcstatus.Code(err)) {
					errCh <- err
					return
				}
				if serr := SleepWithContext(ctx, backoff); serr != nil {
					return
				}
				backoff = min(backoff*2, 5*time.Second)
				continue
			}

			receivedAny := false
			var recvErr error
			for {
				ev, rerr := stream.Recv()
				if rerr != nil {
					recvErr = rerr
					break
				}
				receivedAny = true
				backoff = time.Second
				if ev.GetKind() == "heartbeat" {
					continue
				}
				if cursor := strings.TrimSpace(ev.GetCursor()); cursor != "" {
					lastCursor = cursor
				}
				logCursors.observe(ev)
				select {
				case ch <- ev:
				case <-ctx.Done():
					cancel()
					return
				}
			}
			cancel()

			if ctx.Err() != nil {
				return
			}
			if recvErr != nil && !errors.Is(recvErr, io.EOF) && IsNonRetryableWatchCode(grpcstatus.Code(recvErr)) {
				errCh <- recvErr
				return
			}
			// On reconnect, carry forward lastCursor and per-run log_after_seq,
			// and request a snapshot for changeset/run/account-automation watches
			// so transitions during the drop are never missed.
			reconnectReq.SinceCursor = lastCursor
			reconnectReq.LogAfterSeq = logCursors.snapshot()
			if len(reconnectReq.ChangesetIds) > 0 || len(reconnectReq.AutomationRunIds) > 0 || len(reconnectReq.AccountAutomations) > 0 {
				reconnectReq.IncludeSnapshot = true
			}
			wait := backoff
			if !receivedAny {
				backoff = min(backoff*2, 5*time.Second)
			}
			if serr := SleepWithContext(ctx, wait); serr != nil {
				return
			}
		}
	}()

	return ch, errCh
}

// StartChangesetPushWakeup opens a best-effort push listener for changesetID
// and signals the returned channel whenever checks or changeset status update.
func StartChangesetPushWakeup(
	ctx context.Context,
	conn *grpc.ClientConn,
	authCtx func(context.Context) context.Context,
	serverAddr, token, homeDir, changesetID string,
) (<-chan struct{}, func()) {
	subCtx, cancel := context.WithCancel(ctx)
	wake := make(chan struct{}, 1)
	ch, _ := OpenPushEventStream(subCtx, conn, authCtx, serverAddr, token, homeDir, false, &corev1.WatchEventsRequest{
		ChangesetIds:    []string{changesetID},
		IncludeSnapshot: false,
	})
	go func() {
		for ev := range ch {
			switch ev.GetKind() {
			case "check.updated", "changeset.updated", "automation.updated", "resync":
				select {
				case wake <- struct{}{}:
				default:
				}
			}
		}
	}()
	return wake, cancel
}

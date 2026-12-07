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

// OpenPushEventStream opens a resilient push event stream for req. Unless
// direct is true, it first tries multiplexing through a local running runner's
// Unix domain socket (reusing its RunnerService.Connect stream) and falls back
// transparently to NotificationService.WatchEvents with automatic reconnects.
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

		// 1. Try local runner socket reuse when permitted.
		if !direct {
			sockPath := runnerd.ResolveEventsSocketPath("", homeDir, os.Getenv)
			if sockPath != "" && strings.TrimSpace(token) != "" {
				localCh, closeLocal, derr := runnerd.DialEventsSocket(ctx, sockPath, serverAddr, token, runnerd.LocalEventSubscribeRequest{
					ChangesetIDs:     append([]string(nil), req.GetChangesetIds()...),
					AutomationRunIDs: append([]string(nil), req.GetAutomationRunIds()...),
					IncludeInbox:     req.GetIncludeInbox(),
					IncludeSnapshot:  req.GetIncludeSnapshot(),
				})
				if derr == nil {
					for ev := range localCh {
						if ev.GetKind() == "heartbeat" {
							continue
						}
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
					// Runner disconnected mid-watch; seamlessly fall through to direct WatchEvents.
				}
			}
		}

		// 2. Direct NotificationService.WatchEvents with reconnect + backoff.
		client := corev1.NewNotificationServiceClient(conn)
		backoff := time.Second
		reconnectReq := &corev1.WatchEventsRequest{
			ChangesetIds:     append([]string(nil), req.GetChangesetIds()...),
			AutomationRunIds: append([]string(nil), req.GetAutomationRunIds()...),
			IncludeInbox:     req.GetIncludeInbox(),
			IncludeSnapshot:  req.GetIncludeSnapshot(),
		}
		for {
			if ctx.Err() != nil {
				return
			}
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
			// On reconnect, request a snapshot for changeset/run watches so transitions
			// during the drop are never missed.
			if len(reconnectReq.ChangesetIds) > 0 || len(reconnectReq.AutomationRunIds) > 0 {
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
			case "check.updated", "changeset.updated", "automation.updated":
				select {
				case wake <- struct{}{}:
				default:
				}
			}
		}
	}()
	return wake, cancel
}

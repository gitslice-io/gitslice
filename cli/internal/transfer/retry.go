package transfer

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// DefaultRPCMaxAttempts bounds transient gRPC transfer retries.
const DefaultRPCMaxAttempts = 4

// RetryBaseBackoff is the initial backoff delay for RetryTransient (overridable
// in unit tests).
var RetryBaseBackoff = 200 * time.Millisecond

// IsTransientRPCError reports whether err looks like a retryable transient
// transport/server blip rather than a deterministic caller or policy error.
func IsTransientRPCError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	switch grpcstatus.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Aborted, codes.Internal:
		return true
	case codes.InvalidArgument, codes.PermissionDenied, codes.Unauthenticated, codes.NotFound, codes.Unimplemented, codes.ResourceExhausted, codes.FailedPrecondition:
		return false
	case codes.Unknown:
		desc := strings.ToLower(strings.TrimSpace(grpcstatus.Convert(err).Message()))
		if desc == "eof" || strings.Contains(desc, "unexpected eof") || strings.Contains(desc, "connection reset") || strings.Contains(desc, "broken pipe") {
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "goaway") ||
		strings.Contains(msg, "unexpected eof") ||
		strings.Contains(msg, "stream terminated by rst_stream")
}

// RetryTransient runs fn up to maxAttempts times while fn returns a transient
// RPC/transport error and ctx is still active.
func RetryTransient(ctx context.Context, maxAttempts int, fn func() error) error {
	if maxAttempts <= 0 {
		maxAttempts = DefaultRPCMaxAttempts
	}
	backoff := RetryBaseBackoff
	if backoff <= 0 {
		backoff = time.Millisecond
	}
	maxBackoff := max(backoff*10, 2*time.Second)
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fn()
		if err == nil {
			return nil
		}
		lastErr = err
		if attempt == maxAttempts || !IsTransientRPCError(err) {
			return err
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff = min(backoff*2, maxBackoff)
	}
	return lastErr
}

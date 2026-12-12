package warmcache

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

const defaultRPCMaxAttempts = 4

func isTransientRPCError(err error) bool {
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

func retryTransient(ctx context.Context, maxAttempts int, fn func() error) error {
	if maxAttempts <= 0 {
		maxAttempts = defaultRPCMaxAttempts
	}
	backoff := 200 * time.Millisecond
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
		if attempt == maxAttempts || !isTransientRPCError(err) {
			return err
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff = min(backoff*2, 2*time.Second)
	}
	return lastErr
}

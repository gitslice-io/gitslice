package warmcache

import (
	"context"

	"gitslice.io/gitslice/cli/internal/transfer"
)

const defaultRPCMaxAttempts = transfer.DefaultRPCMaxAttempts

func isTransientRPCError(err error) bool {
	return transfer.IsTransientRPCError(err)
}

func retryTransient(ctx context.Context, maxAttempts int, fn func() error) error {
	return transfer.RetryTransient(ctx, maxAttempts, fn)
}

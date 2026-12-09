package service

import (
	"context"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/service/internal/svckit"
)

func resolveSliceTargetRef(ctx context.Context, auth any, slice *corev1.Slice, requestedRef string) (string, error) {
	return svckit.ResolveSliceTargetRef(ctx, auth, slice, requestedRef)
}

func resolveAccountTargetRef(ctx context.Context, auth any, account, requestedRef string) (string, error) {
	return svckit.ResolveAccountTargetRef(ctx, auth, account, requestedRef)
}

func grpcError(err error) error {
	return svckit.GRPCError(err)
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

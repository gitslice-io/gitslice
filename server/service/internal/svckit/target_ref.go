package svckit

import (
	"context"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ResolveSliceTargetRef resolves the canonical target ref for a slice-scoped
// operation. Single-account slices transparently map "" or legacy
// "refs/global/main" to the account's configured default_target_ref, and also
// accept an explicit "refs/accounts/<account>/main". Multi-account slices
// remain on refs/global/main. Unrelated or invalid refs are rejected with
// InvalidArgument.
func ResolveSliceTargetRef(ctx context.Context, auth any, slice *corev1.Slice, requestedRef string) (string, error) {
	requestedRef = strings.TrimSpace(requestedRef)
	account, single := storage.SliceTargetAccount(slice)
	if !single {
		if requestedRef == "" || requestedRef == storage.DefaultTargetRef {
			return storage.DefaultTargetRef, nil
		}
		return "", status.Errorf(codes.InvalidArgument, "target ref %q is not supported; only %s is available for this slice", requestedRef, storage.DefaultTargetRef)
	}
	return ResolveAccountTargetRef(ctx, auth, account, requestedRef)
}

// ResolveAccountTargetRef resolves the canonical target ref for an account-
// scoped operation. Omitting ref or passing legacy "refs/global/main" maps
// transparently to the account's default_target_ref; explicitly passing
// "refs/accounts/<account>/main" is accepted; unrelated or invalid refs fail
// with InvalidArgument.
func ResolveAccountTargetRef(ctx context.Context, auth any, account, requestedRef string) (string, error) {
	requestedRef = strings.TrimSpace(requestedRef)
	slug, slugErr := storage.NormalizeSlug(account, "account")
	if slugErr != nil || slug == "" {
		if requestedRef == "" || requestedRef == storage.DefaultTargetRef {
			return storage.DefaultTargetRef, nil
		}
		return "", status.Errorf(codes.InvalidArgument, "target ref %q is not supported; only %s is available", requestedRef, storage.DefaultTargetRef)
	}
	defaultRef, err := storage.ResolveAccountTargetRef(ctx, auth, slug)
	if err != nil {
		return "", GRPCError(err)
	}
	if requestedRef == "" || requestedRef == storage.DefaultTargetRef {
		return defaultRef, nil
	}
	accountRef := storage.AccountMainRef(slug)
	if requestedRef == accountRef {
		return accountRef, nil
	}
	return "", status.Errorf(codes.InvalidArgument, "target ref %q is not supported for account %s", requestedRef, slug)
}

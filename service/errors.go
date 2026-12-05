package service

import (
	"context"
	"errors"
	"strings"

	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// resolveSliceTargetRef resolves the canonical target ref for a slice-scoped
// operation. Single-account slices transparently map "" or legacy
// "refs/global/main" (for backward compatibility with gs v0.4.38 clients) to
// the account's configured default_target_ref, and also accept an explicit
// "refs/accounts/<account>/main". Multi-account slices remain on
// refs/global/main. Unrelated or invalid refs are rejected with InvalidArgument.
func resolveSliceTargetRef(ctx context.Context, auth any, slice *corev1.Slice, requestedRef string) (string, error) {
	requestedRef = strings.TrimSpace(requestedRef)
	account, single := storage.SliceTargetAccount(slice)
	if !single {
		if requestedRef == "" || requestedRef == storage.DefaultTargetRef {
			return storage.DefaultTargetRef, nil
		}
		return "", status.Errorf(codes.InvalidArgument, "target ref %q is not supported; only %s is available for this slice", requestedRef, storage.DefaultTargetRef)
	}
	return resolveAccountTargetRef(ctx, auth, account, requestedRef)
}

// resolveAccountTargetRef resolves the canonical target ref for an account-
// scoped operation. Omitting ref or passing legacy "refs/global/main" maps
// transparently to the account's default_target_ref; explicitly passing
// "refs/accounts/<account>/main" is accepted; unrelated or invalid refs fail
// with InvalidArgument.
func resolveAccountTargetRef(ctx context.Context, auth any, account, requestedRef string) (string, error) {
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
		return "", grpcError(err)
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

// requireDefaultTargetRef validates callers that only support refs/global/main.
func requireDefaultTargetRef(ref string) error {
	if ref != "" && ref != storage.DefaultTargetRef {
		return status.Errorf(codes.InvalidArgument, "target ref %q is not supported; only %s is available", ref, storage.DefaultTargetRef)
	}
	return nil
}

func grpcError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	switch {
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, err.Error())
	case errors.Is(err, storage.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, storage.ErrAlreadyExists):
		return status.Error(codes.AlreadyExists, err.Error())
	case errors.Is(err, storage.ErrConflict):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, storage.ErrInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, storage.ErrResourceExhausted):
		return status.Error(codes.ResourceExhausted, err.Error())
	case errors.Is(err, storage.ErrUnauthenticated):
		return status.Error(codes.Unauthenticated, err.Error())
	case errors.Is(err, storage.ErrUnauthorized):
		return status.Error(codes.PermissionDenied, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}

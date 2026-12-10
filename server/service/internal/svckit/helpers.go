package svckit

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// NormalizeSliceRef validates and normalizes a SliceRef, mapping errors to gRPC status codes.
func NormalizeSliceRef(ref *corev1.SliceRef) (*corev1.SliceRef, error) {
	normalized, err := storage.NormalizeSliceRef(ref)
	if err != nil {
		return nil, GRPCError(err)
	}
	return normalized, nil
}

// NormalizeSlug validates and normalizes a slug (account or slice name), mapping errors to gRPC status codes.
func NormalizeSlug(value, name string) (string, error) {
	normalized, err := storage.NormalizeSlug(value, name)
	if err != nil {
		return "", GRPCError(err)
	}
	return normalized, nil
}

// AuthorizeSliceOwnerAllowArchived enforces account-admin/owner authority on
// slice's owning account, permitting archived slices.
func AuthorizeSliceOwnerAllowArchived(ctx context.Context, auth storage.RoleLookupStore, subjectID string, slice *corev1.Slice) error {
	if err := authz.New(auth).AuthorizeAccount(ctx, subjectID, slice.GetRef().GetAccount(), authz.ActionAdmin); err != nil {
		return AuthorizeSliceOwnerError(ctx, auth, subjectID, slice, err)
	}
	return nil
}

// AuthorizeSliceOwnerError formats an account-admin authorization failure,
// disclosing the account-level requirement only when the caller already has
// slice-level read access.
func AuthorizeSliceOwnerError(ctx context.Context, auth storage.RoleLookupStore, subjectID string, slice *corev1.Slice, err error) error {
	if errors.Is(err, storage.ErrUnauthorized) {
		if authz.New(auth).AuthorizeAllowArchived(ctx, subjectID, slice, authz.ActionRead) == nil {
			account := slice.GetRef().GetAccount()
			return GRPCError(fmt.Errorf("%w: requires account admin or owner role on %q (slice-level admin is not sufficient)", storage.ErrUnauthorized, account))
		}
	}
	return GRPCError(err)
}

// FormatTime formats a non-zero timestamp in RFC 3339 UTC, or "" when zero.
func FormatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// EnsureRepositoryPathInSlice verifies that canonical path p lies within the
// slice's included path prefixes, returning InvalidArgument or PermissionDenied.
func EnsureRepositoryPathInSlice(slice *corev1.Slice, p string) error {
	if slice == nil || slice.Definition == nil {
		return status.Error(codes.InvalidArgument, "slice definition is required")
	}
	if paths.InAnyPrefix(slice.Definition.IncludedPaths, p) {
		return nil
	}
	return status.Errorf(codes.PermissionDenied, "path %s is outside slice %s/%s", p, slice.Ref.GetAccount(), slice.Ref.GetSlice())
}

// UniqueNonEmptyStrings trims values, drops empty strings, and deduplicates
// while preserving first-seen order.
func UniqueNonEmptyStrings(values ...string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

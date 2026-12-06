package service

import (
	"context"
	"errors"
	"fmt"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
)

func authorize(ctx context.Context, auth storage.RoleLookupStore, subjectID string, slice *corev1.Slice, action authz.Action) error {
	if err := authz.New(auth).Authorize(ctx, subjectID, slice, action); err != nil {
		return grpcError(err)
	}
	return nil
}

func authorizeAllowArchived(ctx context.Context, auth storage.RoleLookupStore, subjectID string, slice *corev1.Slice, action authz.Action) error {
	if err := authz.New(auth).AuthorizeAllowArchived(ctx, subjectID, slice, action); err != nil {
		return grpcError(err)
	}
	return nil
}

func authorizeAccount(ctx context.Context, auth storage.RoleLookupStore, subjectID, account string, action authz.Action) error {
	if err := authz.New(auth).AuthorizeAccount(ctx, subjectID, account, action); err != nil {
		return grpcError(err)
	}
	return nil
}

func canAuthorizeAccount(ctx context.Context, auth storage.RoleLookupStore, subjectID, account string, action authz.Action) (bool, error) {
	err := authz.New(auth).AuthorizeAccount(ctx, subjectID, account, action)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, storage.ErrUnauthorized) || errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	return false, grpcError(err)
}

func resolveAuthorizedSlice(ctx context.Context, auth storage.RoleLookupStore, slices storage.SliceStore, subjectID string, ref *corev1.SliceRef, action authz.Action) (*corev1.Slice, error) {
	slice, err := slices.Resolve(ctx, ref)
	if err != nil {
		return nil, grpcError(err)
	}
	if err := authorize(ctx, auth, subjectID, slice, action); err != nil {
		return nil, err
	}
	return slice, nil
}

func resolveAuthorizedSliceAllowArchived(ctx context.Context, auth storage.RoleLookupStore, slices storage.SliceStore, subjectID string, ref *corev1.SliceRef, action authz.Action) (*corev1.Slice, error) {
	slice, err := slices.Resolve(ctx, ref)
	if err != nil {
		return nil, grpcError(err)
	}
	if err := authorizeAllowArchived(ctx, auth, subjectID, slice, action); err != nil {
		return nil, err
	}
	return slice, nil
}

// authorizeSliceOwner lets the owners and admins of the slice's account change
// what the slice is: its definition (paths, visibility, policy), CI daemon and
// secrets, or delete it. A slice admin from outside the account
// (design/26_slice_members.md) cannot: widening the paths or pointing the
// slice at their own daemon, which receives its secrets, would reach past the
// slice they were given.
func authorizeSliceOwner(ctx context.Context, auth storage.RoleLookupStore, subjectID string, slice *corev1.Slice) error {
	if err := authz.New(auth).AuthorizeAccount(ctx, subjectID, slice.GetRef().GetAccount(), authz.ActionAdmin); err != nil {
		return authorizeSliceOwnerError(ctx, auth, subjectID, slice, err)
	}
	if slice.GetArchived() {
		return grpcError(fmt.Errorf("%w: slice %s/%s is archived and read-only; unarchive it to change it", storage.ErrConflict, slice.GetRef().GetAccount(), slice.GetRef().GetSlice()))
	}
	return nil
}

func authorizeSliceOwnerAllowArchived(ctx context.Context, auth storage.RoleLookupStore, subjectID string, slice *corev1.Slice) error {
	if err := authz.New(auth).AuthorizeAccount(ctx, subjectID, slice.GetRef().GetAccount(), authz.ActionAdmin); err != nil {
		return authorizeSliceOwnerError(ctx, auth, subjectID, slice, err)
	}
	return nil
}

func authorizeSliceOwnerError(ctx context.Context, auth storage.RoleLookupStore, subjectID string, slice *corev1.Slice, err error) error {
	if errors.Is(err, storage.ErrUnauthorized) {
		// Only disclose the account-level requirement if the caller already has
		// slice-level access (e.g. a slice admin trying to edit slice settings).
		if authz.New(auth).AuthorizeAllowArchived(ctx, subjectID, slice, authz.ActionRead) == nil {
			account := slice.GetRef().GetAccount()
			return grpcError(fmt.Errorf("%w: requires account admin or owner role on %q (slice-level admin is not sufficient)", storage.ErrUnauthorized, account))
		}
	}
	return grpcError(err)
}

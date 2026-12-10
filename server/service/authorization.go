package service

import (
	"context"
	"fmt"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
)

func authorize(ctx context.Context, auth storage.RoleLookupStore, subjectID string, slice *corev1.Slice, action authz.Action) error {
	return svckit.Authorize(ctx, auth, subjectID, slice, action)
}

func authorizeAllowArchived(ctx context.Context, auth storage.RoleLookupStore, subjectID string, slice *corev1.Slice, action authz.Action) error {
	return svckit.AuthorizeAllowArchived(ctx, auth, subjectID, slice, action)
}

func authorizeAccount(ctx context.Context, auth storage.RoleLookupStore, subjectID, account string, action authz.Action) error {
	return svckit.AuthorizeAccount(ctx, auth, subjectID, account, action)
}

func canAuthorizeAccount(ctx context.Context, auth storage.RoleLookupStore, subjectID, account string, action authz.Action) (bool, error) {
	return svckit.CanAuthorizeAccount(ctx, auth, subjectID, account, action)
}

func resolveAuthorizedSlice(ctx context.Context, auth storage.RoleLookupStore, slices storage.SliceStore, subjectID string, ref *corev1.SliceRef, action authz.Action) (*corev1.Slice, error) {
	return svckit.ResolveAuthorizedSlice(ctx, auth, slices, subjectID, ref, action)
}

func resolveAuthorizedSliceAllowArchived(ctx context.Context, auth storage.RoleLookupStore, slices storage.SliceStore, subjectID string, ref *corev1.SliceRef, action authz.Action) (*corev1.Slice, error) {
	return svckit.ResolveAuthorizedSliceAllowArchived(ctx, auth, slices, subjectID, ref, action)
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
	return svckit.AuthorizeSliceOwnerAllowArchived(ctx, auth, subjectID, slice)
}

func authorizeSliceOwnerError(ctx context.Context, auth storage.RoleLookupStore, subjectID string, slice *corev1.Slice, err error) error {
	return svckit.AuthorizeSliceOwnerError(ctx, auth, subjectID, slice, err)
}

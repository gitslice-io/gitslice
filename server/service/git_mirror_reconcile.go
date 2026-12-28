package service

import (
	"context"
	"errors"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/gitmirror"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s *SliceService) ReconcileSliceGitMirror(ctx context.Context, req *corev1.ReconcileSliceGitMirrorRequest) (*corev1.ReconcileSliceGitMirrorResponse, error) {
	_, slice, runner, err := s.gitMirrorSlice(ctx, req.GetSlice(), false)
	if err != nil {
		return nil, err
	}
	if req.GetApply() != (req.GetPreviewId() != "") {
		return nil, status.Error(codes.InvalidArgument, "only an explicit apply with a matching preview can update a mirror")
	}
	mode, err := gitmirror.NormalizeReconcileMode(req.GetMode())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if !req.GetApply() && mode == gitmirror.ReconcileModeOverwrite {
		return nil, status.Error(codes.InvalidArgument, "overwrite mode requires apply with a matching preview")
	}
	m, err := runner.Mirrors.GetGitMirror(ctx, slice.GetId())
	if errors.Is(err, storage.ErrNotFound) {
		return nil, status.Error(codes.NotFound, "this slice has no Git mirror")
	}
	if err != nil {
		return nil, grpcError(err)
	}
	if runner.ReconcilePush == nil {
		return nil, status.Error(codes.Unimplemented, "mirror reconciliation is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	result, err := runner.Reconcile(ctx, slice, m, req.GetPreviewId(), mode)
	switch {
	case errors.Is(err, gitmirror.ErrReconcileStale):
		return nil, status.Error(codes.Aborted, gitmirror.ErrReconcileStale.Error())
	case errors.Is(err, gitmirror.ErrReconcileBusy):
		return nil, status.Error(codes.Aborted, gitmirror.ErrReconcileBusy.Error())
	case errors.Is(err, gitmirror.ErrReconcileUnsafe):
		return nil, status.Error(codes.FailedPrecondition, gitmirror.ErrReconcileUnsafe.Error())
	case errors.Is(err, gitmirror.ErrReconcileMismatch):
		return nil, status.Error(codes.FailedPrecondition, gitmirror.ErrReconcileMismatch.Error())
	case errors.Is(err, gitmirror.ErrReconcilePush):
		return nil, status.Error(codes.FailedPrecondition, gitmirror.ErrReconcilePush.Error())
	case err != nil:
		// Never relay Git stderr, credentials or remote-controlled output.
		return nil, status.Error(codes.Unavailable, "could not compare the mirror. Check repository access and try again")
	}
	if result.GetMarkerCommit() != "" {
		// The normal exporter verifies the commit and updates the sync cursor.
		// Never claim success for newer landings or reset draft PR mirrors here.
		refresh, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		if !m.Paused {
			if err := runner.Mirrors.MarkGitMirrorsPending(refresh, []string{slice.GetId()}, true); err != nil {
				return nil, status.Error(codes.Unavailable, "the reconciliation commit was pushed. Use Push now to refresh mirror status")
			}
			runner.Notify()
		}
		s.notifySliceMirrorUpdated(refresh, slice)
	}
	return result, nil
}

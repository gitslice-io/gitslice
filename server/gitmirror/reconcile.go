package gitmirror

import (
	"context"
	"errors"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

const (
	ReconcileModeMarker    = "marker"
	ReconcileModeOverwrite = "overwrite"

	ReconcileStateDiverged         = "diverged"
	ReconcileStateHistoryRewritten = "history_rewritten"
	ReconcileStateNoPriorPush      = "no_prior_push"
	ReconcileStateAlreadySyncable  = "already_syncable"
)

// Reconciliation pins the configured destination and the last successful
// export. Only an explicit request can populate PreviewID.
type Reconciliation struct {
	Slice       *corev1.Slice
	Target      Target
	LastPush    string
	TokenSecret string // name only, so credential configuration changes invalidate a preview
	PreviewID   string
	Mode        string // "" / "marker" (default) or "overwrite"
	BeforePush  func() error
}

var (
	ErrReconcileBusy     = errors.New("a sync is in progress. Compare files again after it finishes")
	ErrReconcileStale    = errors.New("the mirror or slice changed. Compare files again")
	ErrReconcileUnsafe   = errors.New("reconciliation is only available for push mirrors with slice history")
	ErrReconcileMismatch = errors.New("the files differ. Review and land the remote changes in Gitslice first, or overwrite remote files to match Gitslice")
	ErrReconcilePush     = errors.New("could not confirm the remote update. Check the branch and its protection rules before retrying")
)

// NormalizeReconcileMode normalizes and validates a reconciliation mode.
func NormalizeReconcileMode(raw string) (string, error) {
	switch raw {
	case "", ReconcileModeMarker:
		return ReconcileModeMarker, nil
	case ReconcileModeOverwrite:
		return ReconcileModeOverwrite, nil
	default:
		return "", errors.New("reconciliation mode must be marker or overwrite")
	}
}

// Reconcile reuses the normal secret scope and outbound network policy.
// It never changes a follow mirror or releases a background worker's lease.
func (r *Runner) Reconcile(ctx context.Context, slice *corev1.Slice, m *storage.GitMirror, previewID, mode string) (*corev1.ReconcileSliceGitMirrorResponse, error) {
	if m.LeaseUntil.After(r.now()) {
		return nil, ErrReconcileBusy
	}
	if m.IsFollow() || r.ReconcilePush == nil {
		return nil, ErrReconcileUnsafe
	}
	normalizedMode, err := NormalizeReconcileMode(mode)
	if err != nil {
		return nil, ErrReconcileUnsafe
	}
	target, err := r.buildTarget(ctx, slice, m)
	if err != nil {
		return nil, err
	}
	target.Branch, err = ValidateBranch(target.Branch)
	if err != nil {
		return nil, err
	}
	return r.ReconcilePush(ctx, Reconciliation{
		Slice: slice, Target: target, LastPush: m.LastPushedCommit,
		PreviewID: previewID, Mode: normalizedMode, TokenSecret: m.TokenSecret,
		BeforePush: func() error {
			current, err := r.Mirrors.GetGitMirror(ctx, slice.GetId())
			if err != nil {
				return ErrReconcileStale
			}
			if current.IsFollow() || current.URL != m.URL || current.Branch != m.Branch || current.Username != m.Username ||
				current.TokenSecret != m.TokenSecret || current.LastPushedCommit != m.LastPushedCommit ||
				current.PendingSeq != m.PendingSeq || current.LeaseUntil.After(r.now()) {
				return ErrReconcileStale
			}
			return nil
		},
	})
}

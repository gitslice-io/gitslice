package gitmirror

import (
	"context"
	"strings"

	"gitslice.io/gitslice/server/storage"
)

// PushAlertReason classifies the stored, redacted error for both live updates
// and inbox reads, including failures that predate the notification feature.
func PushAlertReason(message string, failures int) string {
	if message == "" {
		return ""
	}
	if strings.Contains(message, ErrDiverged.Error()) {
		return "diverged"
	}
	lower := strings.ToLower(message)
	for _, hint := range []string{
		"authentication failed", "invalid username or token", "could not read username",
		"invalid credentials", "access denied", "permission denied", "returned error: 401",
		"returned error: 403", "is not set for this slice's folders",
	} {
		if strings.Contains(lower, hint) {
			return "authentication"
		}
	}
	// One failed push and three unsuccessful retries.
	if failures >= 4 {
		return "sync_failed"
	}
	return ""
}

// MirrorConfigUpdated refreshes settings and clears old alerts when the
// file-backed mirror configuration changes outside the settings RPCs.
func (r *Runner) MirrorConfigUpdated(ctx context.Context, account, slice string, old *storage.GitMirror) {
	r.notifyMirrorUpdated(ctx, account, slice)
	if old != nil && !old.IsFollow() {
		r.notifyPushAlert(ctx, old, "")
	}
}

func (r *Runner) SetOnPushAlertChanged(fn func(context.Context, string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onPushAlertChanged = fn
}

func (r *Runner) notifyPushAlert(ctx context.Context, before *storage.GitMirror, message string) {
	if PushAlertReason(before.LastError, before.Failures) == PushAlertReason(message, before.Failures+1) {
		return
	}
	r.mu.Lock()
	fn := r.onPushAlertChanged
	r.mu.Unlock()
	if fn != nil {
		fn(ctx, before.Account)
	}
}

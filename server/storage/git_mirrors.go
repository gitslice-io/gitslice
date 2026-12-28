package storage

import (
	"context"
	"time"
)

// DefaultChangesetRefPrefix is the default branch prefix used when mirroring
// draft changesets to a slice's Git mirror.
const DefaultChangesetRefPrefix = "gitslice/cs-"

// Git mirror modes.
const (
	// GitMirrorModePush pushes landings and tags from Gitslice to a remote Git repository (default).
	GitMirrorModePush = "push"
	// GitMirrorModeFollow continuously ingests commits from a remote Git repository into Gitslice.
	GitMirrorModeFollow = "follow"
)

// Follower polling defaults and bounds.
const (
	DefaultFollowPollInterval = 60 * time.Second
	MinFollowPollInterval     = 10 * time.Second
	MaxFollowPollInterval     = 24 * time.Hour
)

// Actions for per-changeset Git mirror queue entries.
const (
	GitMirrorChangesetActionPush   = "push"
	GitMirrorChangesetActionDelete = "delete"
)

// Pull request states tracked on mirrored draft changesets.
const (
	GitMirrorPRStateOpen   = "open"
	GitMirrorPRStateMerged = "merged"
	GitMirrorPRStateClosed = "closed"
)

// PR identity policies for mirrored draft changesets ("Land through GitHub").
const (
	// GitMirrorPRIdentityAuthor uses the human author's linked GitHub token;
	// agent changesets use the slice mirror token and request their human
	// controller as a reviewer so the human can approve the PR.
	GitMirrorPRIdentityAuthor = "author"
	// GitMirrorPRIdentityController uses the human author's token, and for
	// claimed agents uses their claiming controller's linked GitHub token.
	GitMirrorPRIdentityController = "controller"
	// GitMirrorPRIdentityMirror always pushes and opens PRs using the slice's
	// shared mirror token.
	GitMirrorPRIdentityMirror = "mirror"
)

// GitMirror is a slice's Git mirror setting and push/follow sync state
// (design/35_git_mirrors.md).
type GitMirror struct {
	SliceID string
	// Account and Slice name the slice (filled on reads).
	Account string
	Slice   string

	URL                 string
	Branch              string
	Username            string
	TokenSecret         string
	Mode                string // "push" (default) or "follow"
	WebhookSecret       string // slice secret name for GitHub webhook HMAC-SHA256
	PollIntervalSeconds int32  // 0 uses DefaultFollowPollInterval in follow mode
	MirrorChangesets    bool
	ChangesetRefPrefix  string
	OpenPullRequests    bool
	PRIdentity          string // "author" (default), "controller", or "mirror"
	RequireUserIdentity bool
	CreatedBy           string
	CreatedAt           time.Time
	UpdatedAt           time.Time

	// PendingSeq grows whenever something needs syncing; PushedSeq is the
	// PendingSeq the last good sync started from. The mirror is pending while
	// PendingSeq > PushedSeq.
	PendingSeq int64
	PushedSeq  int64
	// NextAttemptAt is when a pending mirror may be synced (retry backoff),
	// and LeaseUntil when a claimed sync lapses.
	NextAttemptAt time.Time
	LeaseUntil    time.Time
	Failures      int

	LastAttemptAt        time.Time
	LastPushedAt         time.Time
	LastPushedCommit     string
	LastPushedNative     string
	LastError            string
	Paused               bool
	AlertDismissedReason string
	AlertDismissedAt     time.Time
}

// Pending says whether the mirror has something to push or pull.
func (m GitMirror) Pending() bool { return m.PendingSeq > m.PushedSeq }

// EffectiveMode returns the normalized mirror mode ("push" when unset).
func (m GitMirror) EffectiveMode() string {
	if m.Mode == GitMirrorModeFollow {
		return GitMirrorModeFollow
	}
	return GitMirrorModePush
}

// IsFollow reports whether this mirror follows an external Git repository.
func (m GitMirror) IsFollow() bool { return m.EffectiveMode() == GitMirrorModeFollow }

// EffectivePollInterval returns the polling interval for a follow-mode mirror.
func (m GitMirror) EffectivePollInterval() time.Duration {
	if m.PollIntervalSeconds <= 0 {
		return DefaultFollowPollInterval
	}
	d := time.Duration(m.PollIntervalSeconds) * time.Second
	if d < MinFollowPollInterval {
		return MinFollowPollInterval
	}
	if d > MaxFollowPollInterval {
		return MaxFollowPollInterval
	}
	return d
}

// EffectiveChangesetRefPrefix returns the configured prefix or
// DefaultChangesetRefPrefix when unset.
func (m GitMirror) EffectiveChangesetRefPrefix() string {
	if m.ChangesetRefPrefix != "" {
		return m.ChangesetRefPrefix
	}
	return DefaultChangesetRefPrefix
}

// EffectivePRIdentity returns the normalized PR identity mode ("author" when unset).
func (m GitMirror) EffectivePRIdentity() string {
	switch m.PRIdentity {
	case GitMirrorPRIdentityController:
		return GitMirrorPRIdentityController
	case GitMirrorPRIdentityMirror:
		return GitMirrorPRIdentityMirror
	default:
		return GitMirrorPRIdentityAuthor
	}
}

// GitMirrorChangesetTask tracks pending push or delete work for a draft
// changeset ref on a slice's Git mirror.
type GitMirrorChangesetTask struct {
	SliceID string
	// Account and Slice name the slice (filled on reads).
	Account string
	Slice   string

	ChangesetID      string
	PatchsetID       string
	Action           string // "push" or "delete"
	Ref              string // e.g. refs/heads/gitslice/cs-<id>
	PendingSeq       int64
	PushedSeq        int64
	NextAttemptAt    time.Time
	LeaseUntil       time.Time
	Failures         int
	LastGitSHA       string
	LastPatchsetID   string
	LastError        string
	PRNumber         int
	PRURL            string
	PRState          string // "", "open", "merged", "closed"
	PRMergeCommitSHA string
	UpdatedAt        time.Time
}

// GitMirrorChangesetPR updates external pull request metadata for a mirrored
// draft changeset task.
type GitMirrorChangesetPR struct {
	Number         int
	URL            string
	State          string
	MergeCommitSHA string
}

// Pending says whether the changeset mirror task has work waiting to run.
func (t GitMirrorChangesetTask) Pending() bool { return t.PendingSeq > t.PushedSeq }

// GitMirrorChangesetStore keeps the durable queue of per-changeset mirror
// push/delete tasks for slices with draft changeset mirroring enabled.
type GitMirrorChangesetStore interface {
	// EnqueueChangesetMirror records or updates pending push/delete work for a
	// draft changeset ref on a slice's Git mirror.
	EnqueueChangesetMirror(ctx context.Context, sliceID, changesetID, patchsetID, action string) error
	// ClaimDueChangesetMirrors leases up to limit pending changeset mirror
	// tasks whose backoff has passed and whose lease is free.
	ClaimDueChangesetMirrors(ctx context.Context, limit int, lease time.Duration) ([]GitMirrorChangesetTask, error)
	// FinishChangesetMirror records the outcome of a changeset mirror push or
	// delete and clears its lease.
	FinishChangesetMirror(ctx context.Context, sliceID, changesetID string, seq int64, ok bool, gitSHA, patchsetID, ref, errMsg string, nextAttemptAt time.Time) error
	// ReleaseChangesetMirrorLease clears an active lease without recording a
	// failure so transient errors can retry immediately.
	ReleaseChangesetMirrorLease(ctx context.Context, sliceID, changesetID string) error
	// RenewChangesetMirrorLease extends an active lease while a push/delete is
	// still running.
	RenewChangesetMirrorLease(ctx context.Context, sliceID, changesetID string, lease time.Duration) error
	// ResetPendingChangesetMirrors clears backoff, failure count, and any stale
	// lease on pending changeset mirror tasks for a slice so a manual push
	// retries them immediately.
	ResetPendingChangesetMirrors(ctx context.Context, sliceID string) error
	// ListChangesetMirrors returns all changeset mirror tasks for a slice.
	ListChangesetMirrors(ctx context.Context, sliceID string) ([]GitMirrorChangesetTask, error)
	// SetChangesetMirrorPR records or updates the linked external PR metadata
	// for a mirrored draft changeset.
	SetChangesetMirrorPR(ctx context.Context, sliceID, changesetID string, pr GitMirrorChangesetPR) error
	// GetChangesetMirrorByChangeset returns the most recently updated mirror
	// task for a changeset, or ErrNotFound.
	GetChangesetMirrorByChangeset(ctx context.Context, changesetID string) (*GitMirrorChangesetTask, error)
	// GetChangesetMirrorsByChangesets returns the most recently updated mirror
	// task for each matching changeset ID.
	GetChangesetMirrorsByChangesets(ctx context.Context, changesetIDs []string) (map[string]GitMirrorChangesetTask, error)
}

// GitMirrorPush is the outcome of one push.
type GitMirrorPush struct {
	// Seq is the PendingSeq read before the push started.
	Seq int64
	OK  bool
	// On success: the mirror head ("" when there was nothing to push yet) and
	// the native commit it reflects.
	Commit string
	Native string
	// On failure: the error and when to try again.
	Error         string
	NextAttemptAt time.Time
	At            time.Time
}

// GitMirrorStore keeps slice Git mirrors.
type GitMirrorStore interface {
	// GetGitMirror returns a slice's mirror, or ErrNotFound.
	GetGitMirror(ctx context.Context, sliceID string) (*GitMirror, error)
	// PutGitMirror creates or replaces a slice's mirror setting (URL, branch,
	// user name, token secret, creator) and marks it pending with no backoff.
	PutGitMirror(ctx context.Context, mirror GitMirror) (*GitMirror, error)
	// DeleteGitMirror removes a slice's mirror; removing none is not an error.
	DeleteGitMirror(ctx context.Context, sliceID string) error
	// ListGitMirrors lists every mirror (there are few).
	ListGitMirrors(ctx context.Context) ([]GitMirror, error)
	// ListFailedPushMirrors returns only active slices in accounts the subject administers.
	ListFailedPushMirrors(ctx context.Context, subjectID string) ([]GitMirror, error)
	// MarkGitMirrorsPending records that the slices have something to push.
	// With now, it also clears their backoff (a person asked).
	MarkGitMirrorsPending(ctx context.Context, sliceIDs []string, now bool) error
	// ClaimDueGitMirrors leases up to limit pending mirrors whose backoff
	// has passed and whose lease is free.
	ClaimDueGitMirrors(ctx context.Context, limit int, lease time.Duration) ([]GitMirror, error)
	// FinishGitMirror records a push and frees the lease.
	FinishGitMirror(ctx context.Context, sliceID string, push GitMirrorPush) error
	// ReleaseGitMirrorLease clears an active lease without recording a push
	// failure, so a transient dispatch or lookup error can retry immediately.
	ReleaseGitMirrorLease(ctx context.Context, sliceID string) error
	// SetGitMirrorPaused pauses or resumes automatic mirroring without removing
	// the mirror configuration. Resuming clears alert dismissal and queues an
	// immediate sync.
	SetGitMirrorPaused(ctx context.Context, sliceID string, paused bool) (*GitMirror, error)
	// DismissGitMirrorAlert records that alerts for reason have been dismissed
	// from the inbox until recovery, manual retry, or a different failure kind.
	DismissGitMirrorAlert(ctx context.Context, sliceID, reason string) (*GitMirror, error)

	GitMirrorChangesetStore
}

package gitmirror

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/outbound"
	"gitslice.io/gitslice/server/storage"
)

const (
	mirrorLease                 = 30 * time.Minute
	changesetMirrorLease        = 2 * time.Minute
	changesetLeaseRenewInterval = 40 * time.Second
	mirrorPushTimeout           = 25 * time.Minute
	mirrorClaimBatch            = 5
	maxMirrorError              = 2000
)

// mirrorBackoff is the wait after the nth failure in a row; the last value
// repeats.
var mirrorBackoff = []time.Duration{
	time.Minute,
	5 * time.Minute,
	30 * time.Minute,
	2 * time.Hour,
	6 * time.Hour,
	12 * time.Hour,
}

var mirrorBranchPattern = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,200}$`)

// Target describes where, and as whom, a slice mirror is pushed.
type Target struct {
	URL        string
	Branch     string
	Username   string
	Token      string
	Resolve    string
	AllowLocal bool
}

// PushResult reports a mirror push.
type PushResult struct {
	Head           string
	NativeCommitID string
	Exported       int
	NewTags        []string
	Subdir         string
}

// PushFunc pushes a slice's projected history to target.
type PushFunc func(ctx context.Context, account, slice string, target Target) (*PushResult, error)

// ChangesetSpec describes a draft changeset patchset to push to a remote ref.
type ChangesetSpec struct {
	ChangesetID    string
	PatchsetID     string
	PatchsetNumber int64
	Title          string
	BaseCommitID   string
	ResultTreeID   string
	Ref            string
	AuthorName     string
	AuthorEmail    string
	CoAuthors      []string
}

// ChangesetPushResult reports a pushed draft changeset commit.
type ChangesetPushResult struct {
	GitSHA string
	Ref    string
	Subdir string
}

// ChangesetPusher pushes and deletes draft changeset refs on a remote mirror.
type ChangesetPusher interface {
	PushChangeset(ctx context.Context, account, slice string, target Target, spec ChangesetSpec) (*ChangesetPushResult, error)
	DeleteChangesetRef(ctx context.Context, account, slice string, target Target, ref string) error
}

// ChangesetPusherFuncs adapts callbacks to ChangesetPusher.
type ChangesetPusherFuncs struct {
	Push   func(ctx context.Context, account, slice string, target Target, spec ChangesetSpec) (*ChangesetPushResult, error)
	Delete func(ctx context.Context, account, slice string, target Target, ref string) error
}

func (f ChangesetPusherFuncs) PushChangeset(ctx context.Context, account, slice string, target Target, spec ChangesetSpec) (*ChangesetPushResult, error) {
	if f.Push == nil {
		return nil, errors.New("changeset mirror pusher is not configured")
	}
	return f.Push(ctx, account, slice, target, spec)
}

func (f ChangesetPusherFuncs) DeleteChangesetRef(ctx context.Context, account, slice string, target Target, ref string) error {
	if f.Delete == nil {
		return errors.New("changeset mirror deleter is not configured")
	}
	return f.Delete(ctx, account, slice, target, ref)
}

// Runner queues and runs slice Git mirror pushes. The event dispatcher calls
// FanOut for each recorded event and Drain on each drain.
type Runner struct {
	// ReconcilePush is wired at startup. Background pushes never invoke it.
	ReconcilePush func(context.Context, Reconciliation) (*corev1.ReconcileSliceGitMirrorResponse, error)
	Mirrors       storage.GitMirrorStore
	Slices        storage.SliceStore
	Changesets    storage.ChangesetStore
	Workflows     storage.WorkflowV2Store
	Events        storage.EventStore
	Auth          storage.AuthStore
	// Push pushes a slice to a target (mode = "push").
	Push PushFunc
	// Pull pulls commits from a target into a follower slice (mode = "follow").
	Pull PullFunc
	// ChangesetPusher pushes and deletes draft changeset refs when
	// MirrorChangesets is enabled on a slice mirror.
	ChangesetPusher ChangesetPusher
	// PRClient optionally overrides the GitHub Pull Request API client (tests).
	// When nil, a default REST client using OutboundPolicy is used.
	PRClient GitHubPRClient
	// GitHubAPIBaseURL optionally overrides the GitHub REST API base URL (tests / GHE).
	GitHubAPIBaseURL string
	// PublicBaseURL is the user-facing Gitslice web URL linked from PR descriptions
	// (defaults to https://gitslice.io).
	PublicBaseURL string
	// Request asks for a sync where it gets CPU (a request the server sends
	// itself); nil runs inside Drain.
	Request func(account, slice string)
	// AllowPrivateTargets permits http URLs, local paths and non-public
	// addresses (tests and local servers).
	AllowPrivateTargets bool
	// OutboundPolicy optionally specifies an explicit host/CIDR allowlist and
	// TLS/proxy settings for self-hosted internal Git mirrors.
	OutboundPolicy outbound.Policy
	// Nudge asks the dispatcher to drain soon.
	Nudge func()
	// OnChangesetSubmitted is invoked after MarkSubmittedFromExternal transitions
	// a draft changeset to submitted (for example, after an external GitHub PR merge).
	OnChangesetSubmitted func(ctx context.Context, changesetID string)
	// OnMirrorUpdated is invoked after FinishGitMirror durably records a push or
	// follow sync status transition (succeeded or failed).
	OnMirrorUpdated    func(ctx context.Context, account, slice string)
	onPushAlertChanged func(context.Context, string)
	// Now replaces the clock (tests).
	Now func() time.Time

	// changesetLease and changesetLeaseRenew override the default lease and
	// push-scoped renewal interval for draft changeset mirror tasks (tests).
	changesetLease      time.Duration
	changesetLeaseRenew time.Duration

	// mu guards Push, Pull, Request, ChangesetPusher, and OnChangesetSubmitted,
	// which the server may set via SetPusher / SetPuller / SetChangesetPusher /
	// SetOnChangesetSubmitted.
	mu sync.Mutex
}

// SetPusher sets Push and Request while drains may be running.
func (r *Runner) SetPusher(push PushFunc, request func(account, slice string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Push, r.Request = push, request
}

// SetPuller sets Pull while drains may be running.
func (r *Runner) SetPuller(pull PullFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Pull = pull
}

// SetChangesetPusher sets ChangesetPusher while drains may be running.
func (r *Runner) SetChangesetPusher(p ChangesetPusher) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ChangesetPusher = p
}

// SetOnChangesetSubmitted sets OnChangesetSubmitted while drains may be running.
func (r *Runner) SetOnChangesetSubmitted(fn func(ctx context.Context, changesetID string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.OnChangesetSubmitted = fn
}

// SetOnMirrorUpdated sets OnMirrorUpdated while drains may be running.
func (r *Runner) SetOnMirrorUpdated(fn func(ctx context.Context, account, slice string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.OnMirrorUpdated = fn
}

func (r *Runner) pusher() (PushFunc, func(account, slice string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Push, r.Request
}

func (r *Runner) puller() PullFunc {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Pull
}

func (r *Runner) changesetPusher() ChangesetPusher {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ChangesetPusher
}

func (r *Runner) onChangesetSubmitted() func(ctx context.Context, changesetID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.OnChangesetSubmitted
}

func (r *Runner) notifyMirrorUpdated(ctx context.Context, account, slice string) {
	r.mu.Lock()
	fn := r.OnMirrorUpdated
	r.mu.Unlock()
	if fn != nil {
		fn(ctx, account, slice)
	}
}

func (r *Runner) prClient() GitHubPRClient {
	r.mu.Lock()
	c := r.PRClient
	base := r.GitHubAPIBaseURL
	r.mu.Unlock()
	if c != nil {
		return c
	}
	return &githubRESTClient{
		policy:     r.outboundPolicy(),
		apiBaseURL: base,
	}
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now().UTC()
}

// Notify asks the event dispatcher to drain queued mirror pushes soon.
func (r *Runner) Notify() {
	if r != nil && r.Nudge != nil {
		r.Nudge()
	}
}

// Drain claims the mirrors and draft changeset mirror tasks that are due and
// pushes, pulls, or deletes them.
func (r *Runner) Drain(ctx context.Context) {
	if r == nil || r.Mirrors == nil {
		return
	}
	push, request := r.pusher()
	pull := r.puller()
	if pull != nil {
		r.enqueueDueFollowPolls(ctx)
	}
	if push != nil || pull != nil {
		due, err := r.Mirrors.ClaimDueGitMirrors(ctx, mirrorClaimBatch, mirrorLease)
		if err != nil {
			slog.WarnContext(ctx, "claim git mirrors", "error", err)
		} else {
			for _, mirror := range due {
				if mirror.IsFollow() && pull == nil {
					_ = r.Mirrors.ReleaseGitMirrorLease(ctx, mirror.SliceID)
					continue
				}
				if !mirror.IsFollow() && push == nil {
					_ = r.Mirrors.ReleaseGitMirrorLease(ctx, mirror.SliceID)
					continue
				}
				if request != nil {
					request(mirror.Account, mirror.Slice)
					continue
				}
				_ = r.Run(ctx, mirror.Account, mirror.Slice)
			}
		}
	}
	r.DrainChangesets(ctx)
}

func (r *Runner) enqueueDueFollowPolls(ctx context.Context) {
	mirrors, err := r.Mirrors.ListGitMirrors(ctx)
	if err != nil || len(mirrors) == 0 {
		return
	}
	now := r.now()
	var dueIDs []string
	for _, m := range mirrors {
		if m.Paused || !m.IsFollow() || m.Pending() || m.LeaseUntil.After(now) {
			continue
		}
		if m.LastAttemptAt.IsZero() || now.Sub(m.LastAttemptAt) >= m.EffectivePollInterval() {
			dueIDs = append(dueIDs, m.SliceID)
		}
	}
	if len(dueIDs) == 0 {
		return
	}
	if err := r.Mirrors.MarkGitMirrorsPending(ctx, dueIDs, false); err != nil {
		slog.WarnContext(ctx, "mark follower git mirrors due for poll", "error", err)
	}
}

// Run pushes a slice's mirror and records how it went. A slice without a
// mirror is not an error (it was removed meanwhile).
func (r *Runner) Run(ctx context.Context, account, sliceSlug string) (retErr error) {
	ctx = context.WithoutCancel(ctx)
	var (
		sliceID  string
		finished bool
	)
	defer func() {
		if recovered := recover(); recovered != nil {
			if !finished && sliceID != "" && r.Mirrors != nil {
				_ = r.Mirrors.ReleaseGitMirrorLease(ctx, sliceID)
			}
			panic(recovered)
		}
		if !finished && sliceID != "" && r.Mirrors != nil {
			_ = r.Mirrors.ReleaseGitMirrorLease(ctx, sliceID)
		}
	}()
	slice, err := r.Slices.Resolve(ctx, &corev1.SliceRef{Account: account, Slice: sliceSlug})
	if err != nil {
		return err
	}
	sliceID = slice.GetId()
	if slice.GetArchived() {
		return nil
	}
	mirror, err := r.Mirrors.GetGitMirror(ctx, slice.GetId())
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if mirror.Paused {
		return nil
	}
	seq := mirror.PendingSeq
	if mirror.IsFollow() {
		res, pullErr := r.pull(ctx, account, sliceSlug, slice, mirror)
		now := r.now()
		if pullErr != nil {
			msg := pullErr.Error()
			if len(msg) > maxMirrorError {
				msg = msg[:maxMirrorError] + "…"
			}
			wait := mirrorBackoff[min(mirror.Failures, len(mirrorBackoff)-1)]
			slog.WarnContext(ctx, "git mirror follow failed", "slice", account+"/"+sliceSlug, "failures", mirror.Failures+1, "retry_in", wait.String(), "error", msg)
			if err := r.Mirrors.FinishGitMirror(ctx, slice.GetId(), storage.GitMirrorPush{Seq: seq, Error: msg, NextAttemptAt: now.Add(wait), At: now}); err != nil {
				return err
			}
			finished = true
			r.notifyMirrorUpdated(ctx, account, sliceSlug)
			return pullErr
		}
		if res == nil {
			res = &PullResult{}
		}
		if err := r.Mirrors.FinishGitMirror(ctx, slice.GetId(), storage.GitMirrorPush{Seq: seq, OK: true, Commit: res.Head, Native: res.NativeCommitID, At: now}); err != nil {
			return err
		}
		finished = true
		r.notifyMirrorUpdated(ctx, account, sliceSlug)
		if res.Imported > 0 || res.ForceReset {
			slog.InfoContext(ctx, "git mirror followed", "slice", account+"/"+sliceSlug, "commits", res.Imported, "force_reset", res.ForceReset, "more_remaining", res.MoreRemaining, "head", res.Head)
		}
		r.reconcileMergedPullRequests(ctx, slice, mirror, res)
		if res.MoreRemaining {
			if err := r.Mirrors.MarkGitMirrorsPending(ctx, []string{slice.GetId()}, true); err != nil {
				slog.WarnContext(ctx, "requeue follower git mirror", "slice", account+"/"+sliceSlug, "error", err)
			}
			r.Notify()
			return nil
		}
		if after, err := r.Mirrors.GetGitMirror(ctx, slice.GetId()); err == nil && after.Pending() {
			r.Notify() // a webhook arrived during the pull
		}
		return nil
	}

	res, pushErr := r.push(ctx, account, sliceSlug, slice, mirror)
	now := r.now()
	if pushErr != nil {
		msg := pushErr.Error()
		if len(msg) > maxMirrorError {
			msg = msg[:maxMirrorError] + "…"
		}
		wait := mirrorBackoff[min(mirror.Failures, len(mirrorBackoff)-1)]
		slog.WarnContext(ctx, "git mirror push failed", "slice", account+"/"+sliceSlug, "failures", mirror.Failures+1, "retry_in", wait.String(), "error", msg)
		if err := r.Mirrors.FinishGitMirror(ctx, slice.GetId(), storage.GitMirrorPush{Seq: seq, Error: msg, NextAttemptAt: now.Add(wait), At: now}); err != nil {
			return err
		}
		finished = true
		r.notifyMirrorUpdated(ctx, account, sliceSlug)
		r.notifyPushAlert(ctx, mirror, msg)
		return pushErr
	}
	if err := r.Mirrors.FinishGitMirror(ctx, slice.GetId(), storage.GitMirrorPush{Seq: seq, OK: true, Commit: res.Head, Native: res.NativeCommitID, At: now}); err != nil {
		return err
	}
	finished = true
	r.notifyMirrorUpdated(ctx, account, sliceSlug)
	r.notifyPushAlert(ctx, mirror, "")
	if res.Exported > 0 || len(res.NewTags) > 0 {
		slog.InfoContext(ctx, "git mirror pushed", "slice", account+"/"+sliceSlug, "commits", res.Exported, "tags", strings.Join(res.NewTags, ","), "head", res.Head)
	}
	if after, err := r.Mirrors.GetGitMirror(ctx, slice.GetId()); err == nil && after.Pending() {
		r.Notify() // something landed during the push
	}
	return nil
}

// ReleaseLeaseByRef releases a leased mirror by account/slice slug (for example
// when an asynchronous HTTP mirror dispatch fails before reaching Run).
func (r *Runner) ReleaseLeaseByRef(ctx context.Context, account, sliceSlug string) {
	if r == nil || r.Slices == nil || r.Mirrors == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	slice, err := r.Slices.Resolve(ctx, &corev1.SliceRef{Account: account, Slice: sliceSlug})
	if err != nil || slice == nil {
		return
	}
	_ = r.Mirrors.ReleaseGitMirrorLease(ctx, slice.GetId())
}

func (r *Runner) outboundPolicy() outbound.Policy {
	p := r.OutboundPolicy
	if r.AllowPrivateTargets {
		p.AllowPrivate = true
	}
	return p
}

func (r *Runner) buildTarget(ctx context.Context, slice *corev1.Slice, mirror *storage.GitMirror) (Target, error) {
	policy := r.outboundPolicy()
	target := Target{URL: mirror.URL, Branch: mirror.Branch, Username: mirror.Username, AllowLocal: policy.AllowPrivate}
	if mirror.TokenSecret != "" {
		token, err := r.SecretAt(ctx, slice, mirror.TokenSecret)
		if err != nil {
			return Target{}, err
		}
		target.Token = token
	}
	if u, err := url.Parse(mirror.URL); err == nil && (u.Scheme == "https" || u.Scheme == "http") {
		if u.Scheme != "https" && !policy.AllowPrivate && !(policy.AllowInsecureHTTP && policy.HostAllowed(u.Hostname())) {
			return Target{}, fmt.Errorf("the mirror URL must start with https://")
		}
		ip, err := policy.Resolve(ctx, u.Hostname())
		if err != nil {
			return Target{}, fmt.Errorf("mirror host %s: %w", u.Hostname(), err)
		}
		port := u.Port()
		if port == "" {
			port = map[string]string{"https": "443", "http": "80"}[u.Scheme]
		}
		addr := ip.String()
		if ip.Is6() {
			addr = "[" + addr + "]"
		}
		target.Resolve = u.Hostname() + ":" + port + ":" + addr
	} else if !policy.AllowPrivate {
		return Target{}, fmt.Errorf("the mirror URL must start with https://")
	}
	return target, nil
}

func (r *Runner) push(ctx context.Context, account, sliceSlug string, slice *corev1.Slice, mirror *storage.GitMirror) (*PushResult, error) {
	target, err := r.buildTarget(ctx, slice, mirror)
	if err != nil {
		return nil, err
	}
	push, _ := r.pusher()
	if push == nil {
		return nil, errors.New("the server is still starting")
	}
	ctx, cancel := context.WithTimeout(ctx, mirrorPushTimeout)
	defer cancel()
	return push(ctx, account, sliceSlug, target)
}

func (r *Runner) pull(ctx context.Context, account, sliceSlug string, slice *corev1.Slice, mirror *storage.GitMirror) (*PullResult, error) {
	target, err := r.buildTarget(ctx, slice, mirror)
	if err != nil {
		return nil, err
	}
	pull := r.puller()
	if pull == nil {
		return nil, errors.New("follower puller is not configured on this server")
	}
	ctx, cancel := context.WithTimeout(ctx, mirrorPushTimeout)
	defer cancel()
	return pull(ctx, account, sliceSlug, target, FollowState{
		LastGitSHA:         mirror.LastPushedCommit,
		LastNativeCommitID: mirror.LastPushedNative,
		AuthorSubjectID:    mirror.CreatedBy,
	})
}

// SecretAt returns the value of the named secret where the slice's folders
// see it.
func (r *Runner) SecretAt(ctx context.Context, slice *corev1.Slice, name string) (string, error) {
	for _, folder := range slice.GetDefinition().GetIncludedPaths() {
		values, err := r.Slices.SecretValuesAt(ctx, folder)
		if err != nil {
			return "", err
		}
		if value, ok := values[name]; ok {
			return value, nil
		}
	}
	return "", fmt.Errorf("secret %s is not set for this slice's folders", name)
}

// ValidateURL checks a mirror URL as outbound URLs are checked; with private
// targets allowed, an absolute local path is accepted too.
func (r *Runner) ValidateURL(raw string) (string, error) {
	policy := r.outboundPolicy()
	raw = strings.TrimSpace(raw)
	if policy.AllowPrivate && filepath.IsAbs(raw) {
		return raw, nil
	}
	return policy.ValidateURL(raw)
}

// ValidateBranch normalizes and validates a mirror Git branch name.
func ValidateBranch(raw string) (string, error) {
	branch := strings.TrimSpace(raw)
	if branch == "" {
		branch = "main"
	}
	if !mirrorBranchPattern.MatchString(branch) || strings.Contains(branch, "..") || strings.HasPrefix(branch, "-") ||
		strings.HasPrefix(branch, "/") || strings.HasSuffix(branch, "/") || strings.HasSuffix(branch, ".lock") {
		return "", fmt.Errorf("branch %q is not a valid Git branch name", branch)
	}
	return branch, nil
}

// ValidateUsername normalizes and validates a mirror HTTPS username.
func ValidateUsername(raw string) (string, error) {
	username := strings.TrimSpace(raw)
	if len(username) > 100 || strings.ContainsAny(username, ":@/ \t\r\n") {
		return "", errors.New("username may not hold ':', '@', '/' or spaces")
	}
	return username, nil
}

// ValidateChangesetRefPrefix normalizes and validates an optional Git branch/ref
// prefix used for mirrored draft changesets. Empty input returns "" (meaning
// storage.DefaultChangesetRefPrefix is used).
func ValidateChangesetRefPrefix(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	prefix := strings.TrimPrefix(trimmed, "refs/heads/")
	if prefix == "" || len(prefix) > 64 {
		return "", fmt.Errorf("changeset_ref_prefix %q must be 1 to 64 characters", trimmed)
	}
	if strings.HasPrefix(prefix, "/") || strings.HasSuffix(prefix, "/") ||
		strings.HasPrefix(prefix, "-") || strings.HasPrefix(prefix, ".") ||
		strings.Contains(prefix, "..") || strings.Contains(prefix, "//") ||
		strings.Contains(prefix, "/.") || strings.Contains(prefix, "@{") ||
		strings.ContainsAny(prefix, "~^:?*[\\") {
		return "", fmt.Errorf("changeset_ref_prefix %q is not a valid Git ref prefix", trimmed)
	}
	for _, r := range prefix {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return "", fmt.Errorf("changeset_ref_prefix %q may not contain spaces or control characters", trimmed)
		}
	}
	return prefix, nil
}

package gitmirror

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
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
	Mirrors    storage.GitMirrorStore
	Slices     storage.SliceStore
	Changesets storage.ChangesetStore
	Checks     storage.CheckStore
	Events     storage.EventStore
	Auth       storage.AuthStore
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
	// Now replaces the clock (tests).
	Now func() time.Time

	// changesetLease and changesetLeaseRenew override the default lease and
	// push-scoped renewal interval for draft changeset mirror tasks (tests).
	changesetLease      time.Duration
	changesetLeaseRenew time.Duration

	// mu guards Push, Pull, Request, and ChangesetPusher, which the server may
	// set via SetPusher / SetPuller / SetChangesetPusher.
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

// FanOut marks the mirrors an event gives something to push: a landing on
// the default target that touches a mirrored slice's paths, a new tag of a
// mirrored slice, or draft changeset lifecycle events when MirrorChangesets is
// enabled on the authoring slice's mirror.
func (r *Runner) FanOut(ctx context.Context, event storage.Event) {
	if r == nil || r.Mirrors == nil {
		return
	}
	var marked []string
	switch event.Kind {
	case storage.EventChangesetCreated, storage.EventChangesetUpdated:
		r.enqueueChangesetMirror(ctx, event, storage.GitMirrorChangesetActionPush)
		return
	case storage.EventChangesetAbandoned:
		r.enqueueChangesetMirror(ctx, event, storage.GitMirrorChangesetActionDelete)
		return
	case storage.EventChangesetSubmitted:
		r.enqueueChangesetMirror(ctx, event, storage.GitMirrorChangesetActionDelete)
		if event.TargetRef != "" && event.TargetRef != storage.DefaultTargetRef {
			return
		}
		mirrors, err := r.Mirrors.ListGitMirrors(ctx)
		if err != nil || len(mirrors) == 0 {
			return
		}
		if len(event.ChangedPaths) == 0 {
			for _, mirror := range mirrors {
				if mirror.IsFollow() {
					continue
				}
				marked = append(marked, mirror.SliceID)
			}
			break
		}
		if r.Slices == nil {
			return
		}
		covering, err := r.Slices.CoveringIDsByPath(ctx, event.ChangedPaths)
		if err != nil {
			slog.WarnContext(ctx, "resolve covering slices for git mirrors", "event", event.ID, "error", err)
			return
		}
		covered := map[string]bool{}
		for _, ids := range covering {
			for _, id := range ids {
				covered[id] = true
			}
		}
		for _, mirror := range mirrors {
			if mirror.IsFollow() {
				continue
			}
			if covered[mirror.SliceID] {
				marked = append(marked, mirror.SliceID)
			}
		}
	case storage.EventTagCreated:
		if event.SliceID == "" {
			return
		}
		mirror, err := r.Mirrors.GetGitMirror(ctx, event.SliceID)
		if err != nil || mirror.IsFollow() {
			return
		}
		marked = append(marked, event.SliceID)
	default:
		return
	}
	if len(marked) == 0 {
		return
	}
	if err := r.Mirrors.MarkGitMirrorsPending(ctx, marked, false); err != nil {
		slog.WarnContext(ctx, "mark git mirrors pending", "event", event.ID, "error", err)
	}
}

func changesetProposerSubject(event storage.Event, cs *corev1.Changeset, patchsetID string) string {
	if actor := strings.TrimSpace(event.ActorSubjectID); actor != "" {
		return actor
	}
	if cs != nil {
		if patchsetID != "" {
			for _, ps := range cs.GetPatchsets() {
				if ps.GetId() == patchsetID {
					if author := strings.TrimSpace(ps.GetAuthor()); author != "" {
						return author
					}
				}
			}
		}
		if author := strings.TrimSpace(cs.GetAuthor()); author != "" {
			return author
		}
	}
	return ""
}

func (r *Runner) enqueueChangesetMirror(ctx context.Context, event storage.Event, action string) {
	if event.ChangesetID == "" {
		return
	}
	sliceID := event.SliceID
	patchsetID := event.PatchsetID
	changedPaths := event.ChangedPaths
	var cs *corev1.Changeset
	needAuthCheck := action == storage.GitMirrorChangesetActionPush && r.Auth != nil
	if (needAuthCheck || sliceID == "" || len(changedPaths) == 0 || (action == storage.GitMirrorChangesetActionPush && patchsetID == "")) && r.Changesets != nil {
		loadedCS, err := r.Changesets.Get(ctx, event.ChangesetID)
		if err == nil && loadedCS != nil {
			cs = loadedCS
			if patchsetID == "" {
				patchsetID = cs.GetCurrentPatchsetId()
			}
			if sliceID == "" && cs.GetAuthoringSlice() != nil && r.Slices != nil {
				if resolved, serr := r.Slices.Resolve(ctx, cs.GetAuthoringSlice()); serr == nil && resolved != nil {
					sliceID = resolved.GetId()
				}
			}
			if len(changedPaths) == 0 {
				if ps := selectChangesetPatchset(cs, patchsetID); ps != nil {
					changedPaths = changedPathsFromPatchset(ps)
				}
				if len(changedPaths) == 0 {
					changedPaths = cs.GetAffectedPaths()
				}
			}
		}
	}

	// Collect candidate slice mirrors: the authoring slice plus any slice whose
	// included paths cover the changeset's edited paths (so changesets authored
	// in narrow or umbrella slices still mirror draft refs on a covering slice
	// that has mirror_changesets enabled, e.g. gitslice:cli -> gitslice:gitslice).
	candidateIDs := make([]string, 0, 4)
	seen := map[string]struct{}{}
	addCandidate := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		candidateIDs = append(candidateIDs, id)
	}
	addCandidate(sliceID)
	if r.Slices != nil && len(changedPaths) > 0 {
		if covering, err := r.Slices.CoveringIDsByPath(ctx, changedPaths); err == nil {
			for _, ids := range covering {
				for _, id := range ids {
					addCandidate(id)
				}
			}
		} else {
			slog.WarnContext(ctx, "resolve covering slices for draft changeset mirrors", "event", event.ID, "changeset", event.ChangesetID, "error", err)
		}
	}
	if action == storage.GitMirrorChangesetActionDelete {
		if existing, err := r.Mirrors.GetChangesetMirrorByChangeset(ctx, event.ChangesetID); err == nil && existing != nil {
			addCandidate(existing.SliceID)
		}
	}
	if len(candidateIDs) == 0 {
		return
	}

	for _, candidateID := range candidateIDs {
		mirror, err := r.Mirrors.GetGitMirror(ctx, candidateID)
		if err != nil || !mirror.MirrorChangesets {
			continue
		}
		if needAuthCheck {
			var targetSlice *corev1.Slice
			if r.Slices != nil {
				if resolved, serr := r.Slices.Get(ctx, candidateID); serr == nil {
					targetSlice = resolved
				}
			}
			if targetSlice == nil || cs == nil {
				continue
			}
			actor := changesetProposerSubject(event, cs, patchsetID)
			allowed, aerr := authz.New(r.Auth).AllowsPublicSliceAutoCompute(ctx, actor, cs.GetAuthor(), targetSlice)
			if (aerr != nil || !allowed) && r.Checks != nil && patchsetID != "" {
				if _, cerr := r.Checks.GetPatchsetCIAllowance(ctx, event.ChangesetID, patchsetID); cerr == nil {
					allowed, aerr = true, nil
				}
			}
			if aerr != nil || !allowed {
				slog.InfoContext(ctx, "skipping draft changeset git mirror push for external public-slice proposer", "event", event.ID, "slice", candidateID, "changeset", event.ChangesetID, "proposer", actor, "error", aerr)
				continue
			}
		}
		if err := r.Mirrors.EnqueueChangesetMirror(ctx, mirror.SliceID, event.ChangesetID, patchsetID, action); err != nil {
			slog.WarnContext(ctx, "enqueue changeset git mirror", "event", event.ID, "slice", candidateID, "changeset", event.ChangesetID, "action", action, "error", err)
		}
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
		if !m.IsFollow() || m.Pending() || m.LeaseUntil.After(now) {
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

func (r *Runner) changesetLeaseDuration() time.Duration {
	if r != nil && r.changesetLease > 0 {
		return r.changesetLease
	}
	return changesetMirrorLease
}

func (r *Runner) changesetLeaseRenewInterval() time.Duration {
	if r != nil && r.changesetLeaseRenew > 0 {
		return r.changesetLeaseRenew
	}
	return changesetLeaseRenewInterval
}

// startChangesetLeaseRenewer extends an active changeset mirror lease only while
// a push/delete is running (zero background timers or DB traffic when idle).
func (r *Runner) startChangesetLeaseRenewer(cleanupCtx context.Context, sliceID, changesetID string) func() {
	lease := r.changesetLeaseDuration()
	interval := r.changesetLeaseRenewInterval()
	if r == nil || r.Mirrors == nil || lease <= 0 || interval <= 0 {
		return func() {}
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				renewCtx, cancel := context.WithTimeout(cleanupCtx, 5*time.Second)
				err := r.Mirrors.RenewChangesetMirrorLease(renewCtx, sliceID, changesetID, lease)
				cancel()
				if err != nil {
					slog.WarnContext(cleanupCtx, "renew changeset git mirror lease", "slice", sliceID, "changeset", changesetID, "error", err)
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stop)
			<-done
		})
	}
}

// DrainChangesets claims due per-changeset mirror push/delete tasks and
// executes them via ChangesetPusher.
func (r *Runner) DrainChangesets(ctx context.Context) {
	if r == nil || r.Mirrors == nil {
		return
	}
	cp := r.changesetPusher()
	if cp == nil {
		return
	}
	due, err := r.Mirrors.ClaimDueChangesetMirrors(ctx, mirrorClaimBatch, r.changesetLeaseDuration())
	if err != nil {
		slog.WarnContext(ctx, "claim changeset git mirrors", "error", err)
		return
	}
	for _, task := range due {
		if ctx.Err() != nil {
			_ = r.Mirrors.ReleaseChangesetMirrorLease(context.WithoutCancel(ctx), task.SliceID, task.ChangesetID)
			continue
		}
		_ = r.runChangesetTask(ctx, task, cp)
	}
	if len(due) >= mirrorClaimBatch && ctx.Err() == nil {
		r.Notify()
	}
}

func (r *Runner) runChangesetTask(ctx context.Context, task storage.GitMirrorChangesetTask, cp ChangesetPusher) error {
	cleanupCtx := context.WithoutCancel(ctx)
	finished := false
	stopRenew := func() {}
	defer func() {
		stopRenew()
		if recovered := recover(); recovered != nil {
			if !finished && r.Mirrors != nil {
				_ = r.Mirrors.ReleaseChangesetMirrorLease(cleanupCtx, task.SliceID, task.ChangesetID)
			}
			panic(recovered)
		}
		if !finished && r.Mirrors != nil {
			_ = r.Mirrors.ReleaseChangesetMirrorLease(cleanupCtx, task.SliceID, task.ChangesetID)
		}
	}()

	if r.Slices == nil {
		return nil
	}
	slice, err := r.Slices.Get(ctx, task.SliceID)
	if errors.Is(err, storage.ErrNotFound) || slice == nil || slice.GetArchived() {
		return nil
	}
	if err != nil {
		return err
	}
	mirror, err := r.Mirrors.GetGitMirror(ctx, task.SliceID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}

	account := slice.GetRef().GetAccount()
	sliceSlug := slice.GetRef().GetSlice()
	if account == "" {
		account = task.Account
	}
	if sliceSlug == "" {
		sliceSlug = task.Slice
	}

	ref := "refs/heads/" + mirror.EffectiveChangesetRefPrefix() + storage.ShortChangesetID(task.ChangesetID)
	if task.Action == storage.GitMirrorChangesetActionDelete && task.Ref != "" {
		ref = task.Ref
	}

	finishOK := func(gitSHA, patchsetID, pushedRef string) error {
		stopRenew()
		if err := r.Mirrors.FinishChangesetMirror(cleanupCtx, task.SliceID, task.ChangesetID, task.PendingSeq, true, gitSHA, patchsetID, pushedRef, "", r.now()); err != nil {
			return err
		}
		finished = true
		if ctx.Err() == nil {
			if after, err := r.Mirrors.GetChangesetMirrorByChangeset(cleanupCtx, task.ChangesetID); err == nil && after != nil && after.Pending() {
				r.Notify() // a newer patchset or delete arrived while this task ran
			}
		}
		return nil
	}

	failTask := func(taskErr error, patchsetID string) error {
		if ctx.Err() != nil {
			slog.InfoContext(cleanupCtx, "changeset git mirror task interrupted by shutdown; releasing lease",
				"slice", account+"/"+sliceSlug,
				"changeset", task.ChangesetID,
				"action", task.Action,
				"error", ctx.Err(),
			)
			return ctx.Err()
		}
		stopRenew()
		msg := taskErr.Error()
		if len(msg) > maxMirrorError {
			msg = msg[:maxMirrorError] + "…"
		}
		wait := mirrorBackoff[min(task.Failures, len(mirrorBackoff)-1)]
		now := r.now()
		slog.WarnContext(cleanupCtx, "changeset git mirror task failed",
			"slice", account+"/"+sliceSlug,
			"changeset", task.ChangesetID,
			"action", task.Action,
			"failures", task.Failures+1,
			"retry_in", wait.String(),
			"error", msg,
		)
		if ferr := r.Mirrors.FinishChangesetMirror(cleanupCtx, task.SliceID, task.ChangesetID, task.PendingSeq, false, "", patchsetID, ref, msg, now.Add(wait)); ferr != nil {
			return ferr
		}
		finished = true
		return taskErr
	}

	target, err := r.buildTarget(ctx, slice, mirror)
	if err != nil {
		return failTask(err, task.PatchsetID)
	}

	action := task.Action
	var cs *corev1.Changeset
	var ps *corev1.Patchset

	if action == storage.GitMirrorChangesetActionPush {
		if !mirror.MirrorChangesets {
			return finishOK("", task.PatchsetID, ref)
		}
		if r.Changesets == nil {
			return failTask(errors.New("changeset store is not configured"), task.PatchsetID)
		}
		cs, err = r.Changesets.Get(ctx, task.ChangesetID)
		if errors.Is(err, storage.ErrNotFound) {
			action = storage.GitMirrorChangesetActionDelete
		} else if err != nil {
			return failTask(err, task.PatchsetID)
		} else if cs.GetStatus() == "submitted" || cs.GetStatus() == "abandoned" {
			action = storage.GitMirrorChangesetActionDelete
		} else {
			ps = selectChangesetPatchset(cs, task.PatchsetID)
			if ps == nil || strings.TrimSpace(ps.GetResultTreeId()) == "" {
				// Changeset has no materialized patchset yet; wait for AddPatchset.
				return finishOK("", task.PatchsetID, ref)
			}
		}
	}

	stopRenew = r.startChangesetLeaseRenewer(cleanupCtx, task.SliceID, task.ChangesetID)

	pushCtx, cancel := context.WithTimeout(ctx, mirrorPushTimeout)
	defer cancel()

	switch action {
	case storage.GitMirrorChangesetActionDelete:
		if mirror.OpenPullRequests && task.PRNumber > 0 && (task.PRState == "" || task.PRState == storage.GitMirrorPRStateOpen) {
			if cs == nil && r.Changesets != nil {
				if loaded, getErr := r.Changesets.Get(ctx, task.ChangesetID); getErr == nil {
					cs = loaded
				}
			}
			// Close the GitHub PR if the changeset was abandoned (or deleted).
			// If it was already submitted (merged via GitHub), leave the merged PR alone.
			if cs == nil || cs.GetStatus() == "abandoned" {
				owner, repo := parseMirrorOwnerRepo(mirror.URL)
				if owner != "" && repo != "" {
					info, closeErr := r.prClient().ClosePullRequest(pushCtx, target, owner, repo, task.PRNumber)
					if closeErr != nil {
						return failTask(closeErr, task.PatchsetID)
					}
					if info != nil {
						_ = r.Mirrors.SetChangesetMirrorPR(cleanupCtx, task.SliceID, task.ChangesetID, storage.GitMirrorChangesetPR{
							Number:         info.Number,
							URL:            info.URL,
							State:          info.State,
							MergeCommitSHA: info.MergeCommitSHA,
						})
					}
				}
			}
		}
		if err := cp.DeleteChangesetRef(pushCtx, account, sliceSlug, target, ref); err != nil {
			return failTask(err, task.PatchsetID)
		}
		return finishOK("", task.PatchsetID, ref)

	case storage.GitMirrorChangesetActionPush:
		identity, err := r.resolveChangesetPRIdentity(ctx, mirror, target, cs, ps)
		if err != nil {
			return failTask(err, ps.GetId())
		}
		// Deduplicate back-to-back events for the same patchset (e.g.
		// changeset.created immediately followed by changeset.updated for ps1):
		// if this exact patchset was already mirrored to the same ref, skip
		// force-pushing the Git ref, while still ensuring/updating the GitHub PR
		// if OpenPullRequests is enabled (e.g. after title/description edits).
		if task.LastPatchsetID != "" && task.LastPatchsetID == ps.GetId() && task.LastGitSHA != "" && task.Ref == ref {
			if mirror.OpenPullRequests && task.PRState != storage.GitMirrorPRStateMerged {
				if _, err := r.syncChangesetPRWithFallback(pushCtx, mirror, &identity, target, task, cs, ps, task.Ref); err != nil {
					return failTask(err, ps.GetId())
				}
			}
			return finishOK(task.LastGitSHA, task.LastPatchsetID, task.Ref)
		}
		baseCommitID := ps.GetBaseCommitId()
		if baseCommitID == "" {
			baseCommitID = cs.GetBaseCommitId()
		}
		pushSpec := ChangesetSpec{
			ChangesetID:    cs.GetId(),
			PatchsetID:     ps.GetId(),
			PatchsetNumber: ps.GetNumber(),
			Title:          cs.GetTitle(),
			BaseCommitID:   baseCommitID,
			ResultTreeID:   ps.GetResultTreeId(),
			Ref:            ref,
			AuthorName:     identity.AuthorName,
			AuthorEmail:    identity.AuthorEmail,
			CoAuthors:      identity.CoAuthors,
		}
		res, err := cp.PushChangeset(pushCtx, account, sliceSlug, identity.Target, pushSpec)
		if err != nil && canFallbackToMirrorToken(mirror, identity, target) && isGitMirrorAuthError(err) {
			slog.WarnContext(cleanupCtx, "draft changeset git push rejected user GitHub token; falling back to slice mirror token",
				"slice", account+"/"+sliceSlug, "changeset", cs.GetId(), "patchset", ps.GetId(), "author", identity.AuthorName, "error", err)
			identity.Target = target
			res, err = cp.PushChangeset(pushCtx, account, sliceSlug, identity.Target, pushSpec)
		}
		if err != nil {
			return failTask(err, ps.GetId())
		}
		pushedRef := ref
		gitSHA := ""
		if res != nil {
			gitSHA = res.GitSHA
			if res.Ref != "" {
				pushedRef = res.Ref
			}
		}
		var prInfo *PullRequestInfo
		if mirror.OpenPullRequests {
			prInfo, err = r.syncChangesetPRWithFallback(pushCtx, mirror, &identity, target, task, cs, ps, pushedRef)
			if err != nil {
				return failTask(err, ps.GetId())
			}
		}
		if err := finishOK(gitSHA, ps.GetId(), pushedRef); err != nil {
			return err
		}
		slog.InfoContext(cleanupCtx, "changeset git mirror pushed", "slice", account+"/"+sliceSlug, "changeset", cs.GetId(), "patchset", ps.GetId(), "ref", pushedRef, "sha", gitSHA)

		if r.Events != nil {
			owner, repo := parseMirrorOwnerRepo(mirror.URL)
			branch := mirror.Branch
			if branch == "" {
				branch = "main"
			}
			payload := map[string]any{
				"git_sha":    gitSHA,
				"ref":        pushedRef,
				"remote_url": mirror.URL,
				"branch":     branch,
				"owner":      owner,
				"repo":       repo,
			}
			if prInfo != nil && prInfo.Number > 0 {
				payload["pr_number"] = prInfo.Number
				payload["pr_url"] = prInfo.URL
				payload["pr_state"] = prInfo.State
			}
			dataBytes, _ := json.Marshal(payload)
			if _, err := r.Events.AppendEvent(cleanupCtx, storage.Event{
				Kind:         storage.EventChangesetMirrored,
				SliceID:      mirror.SliceID,
				ChangesetID:  cs.GetId(),
				PatchsetID:   ps.GetId(),
				CommitID:     baseCommitID,
				TargetRef:    cs.GetTargetRef(),
				ChangedPaths: changedPathsFromPatchset(ps),
				Data:         string(dataBytes),
			}); err != nil {
				slog.WarnContext(cleanupCtx, "append changeset.mirrored event", "slice", account+"/"+sliceSlug, "changeset", cs.GetId(), "error", err)
			} else {
				r.Notify()
			}
		}
		return nil

	default:
		return finishOK("", task.PatchsetID, ref)
	}
}

func selectChangesetPatchset(cs *corev1.Changeset, fallbackID string) *corev1.Patchset {
	if cs == nil {
		return nil
	}
	wantID := cs.GetCurrentPatchsetId()
	if wantID == "" {
		wantID = fallbackID
	}
	if wantID != "" {
		for _, ps := range cs.GetPatchsets() {
			if ps.GetId() == wantID {
				return ps
			}
		}
	}
	patchsets := cs.GetPatchsets()
	if len(patchsets) > 0 {
		return patchsets[len(patchsets)-1]
	}
	return nil
}

func changedPathsFromPatchset(ps *corev1.Patchset) []string {
	if ps == nil {
		return nil
	}
	seen := map[string]struct{}{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p != "" {
			seen[p] = struct{}{}
		}
	}
	for _, p := range ps.GetChangedPaths() {
		add(p)
	}
	for _, edit := range ps.GetFileEdits() {
		add(edit.GetPath())
		add(edit.GetOldPath())
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func (r *Runner) resolveChangesetAuthor(ctx context.Context, cs *corev1.Changeset, ps *corev1.Patchset) (string, string) {
	subject := ps.GetAuthor()
	if subject == "" {
		subject = cs.GetAuthor()
	}
	if subject != "" && r.Auth != nil {
		if names, err := r.Auth.UsernamesForSubjects(ctx, []string{subject}); err == nil {
			if name := strings.TrimSpace(names[subject]); name != "" {
				return name, name + "@users.noreply.gitslice.io"
			}
		}
	}
	if attr := ps.GetAttribution(); attr != nil {
		if name := strings.TrimSpace(attr.GetActingUsername()); name != "" {
			return name, name + "@users.noreply.gitslice.io"
		}
	}
	if attr := cs.GetAttribution(); attr != nil {
		if name := strings.TrimSpace(attr.GetActingUsername()); name != "" {
			return name, name + "@users.noreply.gitslice.io"
		}
	}
	return "Gitslice", "gitslice@users.noreply.gitslice.io"
}

func parseMirrorOwnerRepo(rawURL string) (owner, repo string) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", ""
	}
	trimmed := strings.Trim(u.Path, "/")
	if trimmed == "" {
		return "", ""
	}
	parts := strings.Split(trimmed, "/")
	if len(parts) < 2 {
		return "", ""
	}
	repo = strings.TrimSuffix(parts[len(parts)-1], ".git")
	owner = strings.Join(parts[:len(parts)-1], "/")
	if owner == "" || repo == "" {
		return "", ""
	}
	return owner, repo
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
			return pullErr
		}
		if res == nil {
			res = &PullResult{}
		}
		if err := r.Mirrors.FinishGitMirror(ctx, slice.GetId(), storage.GitMirrorPush{Seq: seq, OK: true, Commit: res.Head, Native: res.NativeCommitID, At: now}); err != nil {
			return err
		}
		finished = true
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
		return pushErr
	}
	if err := r.Mirrors.FinishGitMirror(ctx, slice.GetId(), storage.GitMirrorPush{Seq: seq, OK: true, Commit: res.Head, Native: res.NativeCommitID, At: now}); err != nil {
		return err
	}
	finished = true
	if res.Exported > 0 || len(res.NewTags) > 0 {
		slog.InfoContext(ctx, "git mirror pushed", "slice", account+"/"+sliceSlug, "commits", res.Exported, "tags", strings.Join(res.NewTags, ","), "head", res.Head)
	}
	if after, err := r.Mirrors.GetGitMirror(ctx, slice.GetId()); err == nil && after.Pending() {
		r.Notify() // something landed during the push
	}
	return nil
}

// HandleGitHubWebhook authenticates an incoming GitHub push/ping webhook for a
// follower slice and immediately queues a sync when the followed branch moved.
func (r *Runner) HandleGitHubWebhook(ctx context.Context, account, sliceSlug, eventType, signatureHeader string, body []byte) (WebhookOutcome, error) {
	if r == nil || r.Slices == nil || r.Mirrors == nil {
		return WebhookOutcome{}, storage.ErrNotFound
	}
	slice, err := r.Slices.Resolve(ctx, &corev1.SliceRef{Account: account, Slice: sliceSlug})
	if err != nil {
		return WebhookOutcome{}, err
	}
	if slice == nil || slice.GetArchived() {
		return WebhookOutcome{}, storage.ErrNotFound
	}
	mirror, err := r.Mirrors.GetGitMirror(ctx, slice.GetId())
	if err != nil {
		return WebhookOutcome{}, err
	}
	if !mirror.IsFollow() || strings.TrimSpace(mirror.WebhookSecret) == "" {
		return WebhookOutcome{}, storage.ErrNotFound
	}
	secretVal, err := r.SecretAt(ctx, slice, mirror.WebhookSecret)
	if err != nil || secretVal == "" {
		return WebhookOutcome{}, storage.ErrNotFound
	}
	if !VerifyGitHubWebhookSignature(secretVal, signatureHeader, body) {
		return WebhookOutcome{}, ErrWebhookUnauthorized
	}

	branch := mirror.Branch
	if branch == "" {
		branch = "main"
	}
	switch strings.ToLower(strings.TrimSpace(eventType)) {
	case "ping":
		return WebhookOutcome{Action: "ping", Branch: branch}, nil
	case "push", "":
		ref := parseGitHubPushRef(body)
		wantRef := "refs/heads/" + branch
		if ref != "" && ref != wantRef {
			return WebhookOutcome{
				Action: "ignored",
				Branch: branch,
				Reason: "push targets " + ref + ", not " + wantRef,
			}, nil
		}
		if err := r.Mirrors.MarkGitMirrorsPending(ctx, []string{slice.GetId()}, true); err != nil {
			return WebhookOutcome{}, err
		}
		r.Notify()
		return WebhookOutcome{Action: "queued", Branch: branch}, nil
	case "pull_request":
		return r.handlePullRequestWebhook(ctx, slice, mirror, branch, body)
	default:
		return WebhookOutcome{
			Action: "ignored",
			Branch: branch,
			Reason: "unsupported event " + eventType,
		}, nil
	}
}

type resolvedChangesetIdentity struct {
	Target             Target
	AuthorName         string
	AuthorEmail        string
	CoAuthors          []string
	RequestedReviewers []string
	AuthorNote         string
	ControllerNote     string
}

func mirrorGitHubHost(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return ""
	}
	host, err := storage.NormalizeGitHubHost(u.Host)
	if err != nil {
		return ""
	}
	return host
}

func (r *Runner) resolveChangesetPRIdentity(
	ctx context.Context,
	mirror *storage.GitMirror,
	baseTarget Target,
	cs *corev1.Changeset,
	ps *corev1.Patchset,
) (resolvedChangesetIdentity, error) {
	authorName, authorEmail := r.resolveChangesetAuthor(ctx, cs, ps)
	out := resolvedChangesetIdentity{
		Target:      baseTarget,
		AuthorName:  authorName,
		AuthorEmail: authorEmail,
	}
	authorSubjectID := ps.GetAuthor()
	if authorSubjectID == "" {
		authorSubjectID = cs.GetAuthor()
	}

	var isAgent bool
	var controllerSubjectID string
	var controllerUsername string
	if attr := ps.GetAttribution(); attr != nil {
		if attr.GetControllerSubjectId() != "" {
			controllerSubjectID = attr.GetControllerSubjectId()
		}
		if attr.GetControllerUsername() != "" {
			controllerUsername = attr.GetControllerUsername()
		}
	}
	if attr := cs.GetAttribution(); attr != nil {
		if controllerSubjectID == "" && attr.GetControllerSubjectId() != "" {
			controllerSubjectID = attr.GetControllerSubjectId()
		}
		if controllerUsername == "" && attr.GetControllerUsername() != "" {
			controllerUsername = attr.GetControllerUsername()
		}
	}
	if controllerSubjectID != "" && controllerSubjectID != authorSubjectID {
		isAgent = true
	}

	if r.Auth != nil && authorSubjectID != "" {
		if subjects, err := r.Auth.SubjectsByIDs(ctx, []string{authorSubjectID}); err == nil {
			if subj, ok := subjects[authorSubjectID]; ok {
				if subj.Kind == "agent" {
					isAgent = true
				}
				if controllerSubjectID == "" && subj.ControllerSubjectID != "" {
					controllerSubjectID = subj.ControllerSubjectID
				}
			}
		}
		if controllerSubjectID != "" && controllerUsername == "" {
			if names, err := r.Auth.UsernamesForSubjects(ctx, []string{controllerSubjectID}); err == nil {
				controllerUsername = strings.TrimSpace(names[controllerSubjectID])
			}
		}
	}

	mirrorHost := mirrorGitHubHost(mirror.URL)
	var authorGH *storage.GitHubIdentityWithToken
	var controllerGH *storage.GitHubIdentityWithToken
	if r.Auth != nil && mirrorHost != "" {
		if authorSubjectID != "" {
			if id, err := r.Auth.GetGitHubIdentityWithToken(ctx, authorSubjectID, mirrorHost); err == nil && id != nil {
				authorGH = id
			}
		}
		if controllerSubjectID != "" && controllerSubjectID != authorSubjectID {
			if id, err := r.Auth.GetGitHubIdentityWithToken(ctx, controllerSubjectID, mirrorHost); err == nil && id != nil {
				controllerGH = id
			}
		}
	}

	if authorGH != nil {
		if strings.TrimSpace(authorGH.GitHubEmail) != "" {
			out.AuthorEmail = strings.TrimSpace(authorGH.GitHubEmail)
		}
		if out.AuthorName == "Gitslice" && strings.TrimSpace(authorGH.GitHubLogin) != "" {
			out.AuthorName = strings.TrimSpace(authorGH.GitHubLogin)
		}
	}

	if isAgent && controllerSubjectID != "" {
		coName := controllerUsername
		coEmail := ""
		if controllerGH != nil {
			if coName == "" {
				coName = strings.TrimSpace(controllerGH.GitHubLogin)
			}
			coEmail = strings.TrimSpace(controllerGH.GitHubEmail)
		}
		if coEmail == "" && coName != "" {
			coEmail = coName + "@users.noreply.gitslice.io"
		}
		if coName != "" && coEmail != "" {
			out.CoAuthors = append(out.CoAuthors, fmt.Sprintf("%s <%s>", coName, coEmail))
		}
	}

	policy := mirror.EffectivePRIdentity()
	switch policy {
	case storage.GitMirrorPRIdentityMirror:
		if isAgent {
			out.AuthorNote = authorName
			out.ControllerNote = controllerUsername
		}
		return out, nil

	case storage.GitMirrorPRIdentityController:
		if !isAgent {
			if authorGH != nil && strings.TrimSpace(authorGH.Token) != "" {
				out.Target.Token = authorGH.Token
				out.Target.Username = "x-access-token"
				return out, nil
			}
			if mirror.RequireUserIdentity && mirrorHost != "" {
				return resolvedChangesetIdentity{}, fmt.Errorf("GitHub identity required for %s on %s: run 'gs auth github --from-gh' or link GitHub in Account Settings", authorName, mirrorHost)
			}
			return out, nil
		}
		if controllerGH != nil && strings.TrimSpace(controllerGH.Token) != "" {
			out.Target.Token = controllerGH.Token
			out.Target.Username = "x-access-token"
			out.AuthorNote = authorName
			out.ControllerNote = controllerUsername
			return out, nil
		}
		if mirror.RequireUserIdentity && mirrorHost != "" {
			ownerLabel := controllerUsername
			if ownerLabel == "" {
				ownerLabel = authorName
			}
			return resolvedChangesetIdentity{}, fmt.Errorf("GitHub identity required for controller %s on %s: run 'gs auth github --from-gh' or link GitHub in Account Settings", ownerLabel, mirrorHost)
		}
		out.AuthorNote = authorName
		out.ControllerNote = controllerUsername
		return out, nil

	default: // storage.GitMirrorPRIdentityAuthor
		if !isAgent {
			if authorGH != nil && strings.TrimSpace(authorGH.Token) != "" {
				out.Target.Token = authorGH.Token
				out.Target.Username = "x-access-token"
				return out, nil
			}
			if mirror.RequireUserIdentity && mirrorHost != "" {
				return resolvedChangesetIdentity{}, fmt.Errorf("GitHub identity required for %s on %s: run 'gs auth github --from-gh' or link GitHub in Account Settings", authorName, mirrorHost)
			}
			return out, nil
		}
		// Agent changeset in "author" mode: use the agent's own linked bot
		// identity if configured, otherwise the slice mirror bot token, and
		// request the human controller as reviewer so they can approve the PR.
		if authorGH != nil && strings.TrimSpace(authorGH.Token) != "" {
			out.Target.Token = authorGH.Token
			out.Target.Username = "x-access-token"
		}
		out.AuthorNote = authorName
		out.ControllerNote = controllerUsername
		if controllerGH != nil && strings.TrimSpace(controllerGH.GitHubLogin) != "" {
			out.RequestedReviewers = []string{strings.TrimSpace(controllerGH.GitHubLogin)}
		}
		return out, nil
	}
}

// canFallbackToMirrorToken reports whether a draft push or PR operation that
// selected a user's linked GitHub token may fall back to the slice mirror's
// own token when the remote rejects the user's credentials (for example, an
// external public-slice contributor whose personal token lacks push access on
// the upstream repository). Mirrors with RequireUserIdentity enabled never
// fall back.
func canFallbackToMirrorToken(mirror *storage.GitMirror, identity resolvedChangesetIdentity, baseTarget Target) bool {
	if mirror == nil || mirror.RequireUserIdentity {
		return false
	}
	baseToken := strings.TrimSpace(baseTarget.Token)
	if baseToken == "" {
		return false
	}
	return strings.TrimSpace(identity.Target.Token) != baseToken
}

// isGitMirrorAuthError reports whether err indicates that the remote Git host
// or GitHub REST API rejected the caller's credentials or repository
// permissions (HTTP 401/403, or 404 when a user token cannot see a private
// repository). Transient network or 5xx errors return false.
func isGitMirrorAuthError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"returned error: 401",
		"returned error: 403",
		"github api http 401",
		"github api http 403",
		"github api http 404",
		"github api returned http 401",
		"github api returned http 403",
		"github api returned http 404",
		"write access to repository not granted",
		"authentication failed",
		"invalid username or token",
		"invalid username or password",
		"could not read username",
		"bad credentials",
		"resource not accessible",
		"repository not found",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return strings.Contains(msg, "permission to ") && strings.Contains(msg, " denied")
}

func (r *Runner) syncChangesetPRWithFallback(
	ctx context.Context,
	mirror *storage.GitMirror,
	identity *resolvedChangesetIdentity,
	baseTarget Target,
	task storage.GitMirrorChangesetTask,
	cs *corev1.Changeset,
	ps *corev1.Patchset,
	pushedRef string,
) (*PullRequestInfo, error) {
	info, err := r.syncChangesetPR(ctx, mirror, *identity, task, cs, ps, pushedRef)
	if err != nil && canFallbackToMirrorToken(mirror, *identity, baseTarget) && isGitMirrorAuthError(err) {
		slog.WarnContext(ctx, "draft changeset PR sync rejected user GitHub token; falling back to slice mirror token",
			"slice", mirror.Account+"/"+mirror.Slice, "changeset", cs.GetId(), "patchset", ps.GetId(), "author", identity.AuthorName, "error", err)
		identity.Target = baseTarget
		info, err = r.syncChangesetPR(ctx, mirror, *identity, task, cs, ps, pushedRef)
	}
	return info, err
}

func (r *Runner) syncChangesetPR(
	ctx context.Context,
	mirror *storage.GitMirror,
	identity resolvedChangesetIdentity,
	task storage.GitMirrorChangesetTask,
	cs *corev1.Changeset,
	ps *corev1.Patchset,
	pushedRef string,
) (*PullRequestInfo, error) {
	owner, repo := parseMirrorOwnerRepo(mirror.URL)
	if owner == "" || repo == "" {
		return nil, fmt.Errorf("cannot open GitHub pull request: could not parse owner/repo from %q", mirror.URL)
	}
	baseBranch := strings.TrimSpace(mirror.Branch)
	if baseBranch == "" {
		baseBranch = "main"
	}
	headBranch := strings.TrimPrefix(strings.TrimSpace(pushedRef), "refs/heads/")
	var psNum int64
	if ps != nil {
		psNum = ps.GetNumber()
	}
	info, err := r.prClient().EnsurePullRequest(ctx, identity.Target, owner, repo, EnsurePRRequest{
		ExistingNumber: task.PRNumber,
		HeadBranch:     headBranch,
		BaseBranch:     baseBranch,
		Title:          FormatPullRequestTitle(cs),
		Body:           FormatPullRequestBodyWithAttribution(r.PublicBaseURL, cs, psNum, identity.AuthorNote, identity.ControllerNote),
	})
	if err != nil {
		return nil, err
	}
	if info != nil && info.Number > 0 && task.PRNumber == 0 && len(identity.RequestedReviewers) > 0 {
		if rc, ok := r.prClient().(GitHubPRReviewerClient); ok {
			if reqErr := rc.RequestReviewers(ctx, identity.Target, owner, repo, info.Number, identity.RequestedReviewers); reqErr != nil {
				slog.WarnContext(ctx, "request pull request reviewers failed", "owner", owner, "repo", repo, "pr", info.Number, "reviewers", identity.RequestedReviewers, "error", reqErr)
			}
		}
	}
	if info != nil && (info.Number > 0 || info.URL != "") {
		if setErr := r.Mirrors.SetChangesetMirrorPR(ctx, task.SliceID, task.ChangesetID, storage.GitMirrorChangesetPR{
			Number:         info.Number,
			URL:            info.URL,
			State:          info.State,
			MergeCommitSHA: info.MergeCommitSHA,
		}); setErr != nil {
			return info, setErr
		}
	}
	return info, nil
}

func (r *Runner) handlePullRequestWebhook(ctx context.Context, slice *corev1.Slice, mirror *storage.GitMirror, branch string, body []byte) (WebhookOutcome, error) {
	payload, ok := parseGitHubPullRequestWebhook(body)
	if !ok {
		return WebhookOutcome{
			Action: "ignored",
			Branch: branch,
			Reason: "missing pull_request payload",
		}, nil
	}
	baseRef := strings.TrimPrefix(strings.TrimSpace(payload.PullRequest.Base.Ref), "refs/heads/")
	if baseRef != "" && baseRef != branch {
		return WebhookOutcome{
			Action: "ignored",
			Branch: branch,
			Reason: "pull request targets " + baseRef + ", not " + branch,
		}, nil
	}
	tasks, err := r.Mirrors.ListChangesetMirrors(ctx, slice.GetId())
	if err != nil {
		return WebhookOutcome{}, err
	}
	headRef := strings.TrimSpace(payload.PullRequest.Head.Ref)
	fullHeadRef := ""
	if headRef != "" {
		if strings.HasPrefix(headRef, "refs/heads/") {
			fullHeadRef = headRef
		} else {
			fullHeadRef = "refs/heads/" + headRef
		}
	}
	var matched *storage.GitMirrorChangesetTask
	for i := range tasks {
		t := &tasks[i]
		if payload.PullRequest.Number > 0 && t.PRNumber == payload.PullRequest.Number {
			matched = t
			break
		}
		if fullHeadRef != "" && t.Ref == fullHeadRef {
			matched = t
			break
		}
	}
	if matched == nil {
		return WebhookOutcome{
			Action: "ignored",
			Branch: branch,
			Reason: "pull request does not match a mirrored changeset",
		}, nil
	}

	prAction := strings.ToLower(strings.TrimSpace(payload.Action))
	state := strings.ToLower(strings.TrimSpace(payload.PullRequest.State))
	if payload.PullRequest.Merged {
		state = storage.GitMirrorPRStateMerged
	} else if prAction == "closed" {
		state = storage.GitMirrorPRStateClosed
	} else if prAction == "opened" || prAction == "reopened" || prAction == "synchronize" || prAction == "edited" {
		state = storage.GitMirrorPRStateOpen
	}

	if err := r.Mirrors.SetChangesetMirrorPR(ctx, slice.GetId(), matched.ChangesetID, storage.GitMirrorChangesetPR{
		Number:         payload.PullRequest.Number,
		URL:            payload.PullRequest.HTMLURL,
		State:          state,
		MergeCommitSHA: payload.PullRequest.MergeCommitSHA,
	}); err != nil {
		return WebhookOutcome{}, err
	}

	if prAction == "closed" && payload.PullRequest.Merged {
		if err := r.Mirrors.MarkGitMirrorsPending(ctx, []string{slice.GetId()}, true); err != nil {
			return WebhookOutcome{}, err
		}
		r.Notify()
		return WebhookOutcome{Action: "queued", Branch: branch}, nil
	}
	return WebhookOutcome{Action: "recorded", Branch: branch}, nil
}

// reconcileMergedPullRequests transitions mirrored draft changesets to
// submitted once their GitHub PR merge commit has been ingested into Gitslice.
// It works both with pull_request webhooks and in poll-only setups.
func (r *Runner) reconcileMergedPullRequests(ctx context.Context, slice *corev1.Slice, mirror *storage.GitMirror, res *PullResult) {
	if r == nil || r.Mirrors == nil || r.Changesets == nil || slice == nil || mirror == nil || res == nil {
		return
	}
	tasks, err := r.Mirrors.ListChangesetMirrors(ctx, slice.GetId())
	if err != nil || len(tasks) == 0 {
		return
	}

	importedBySHA := make(map[string]ImportedCommit, len(res.ImportedCommits))
	importedByChangesetID := make(map[string]ImportedCommit)
	for _, ic := range res.ImportedCommits {
		if ic.GitSHA != "" {
			importedBySHA[ic.GitSHA] = ic
		}
		for _, csID := range ExtractChangesetIDsFromMessage(ic.FullMessage) {
			importedByChangesetID[csID] = ic
		}
	}

	var (
		target      Target
		targetReady bool
		owner, repo = parseMirrorOwnerRepo(mirror.URL)
	)
	ensureTarget := func() (Target, bool) {
		if targetReady {
			return target, true
		}
		t, err := r.buildTarget(ctx, slice, mirror)
		if err != nil {
			slog.WarnContext(ctx, "reconcile merged PRs: build target", "slice", mirror.Account+"/"+mirror.Slice, "error", err)
			return Target{}, false
		}
		target = t
		targetReady = true
		return target, true
	}

	for _, task := range tasks {
		cs, err := r.Changesets.Get(ctx, task.ChangesetID)
		if err != nil || cs == nil || cs.GetStatus() != "draft" {
			continue
		}

		var (
			merged         bool
			mergeCommitSHA string
			nativeCommitID string
			prInfo         *PullRequestInfo
		)

		// 1. Direct trailer match on an ingested commit (covers squash/rebase/merge
		//    even without webhooks or --open-prs).
		if ic, ok := importedByChangesetID[task.ChangesetID]; ok && ic.NativeCommitID != "" {
			merged = true
			mergeCommitSHA = ic.GitSHA
			nativeCommitID = ic.NativeCommitID
		}

		// 2. Already recorded as merged via pull_request webhook.
		if !merged && task.PRState == storage.GitMirrorPRStateMerged {
			mergeCommitSHA = task.PRMergeCommitSHA
			if ic, ok := importedBySHA[mergeCommitSHA]; ok && ic.NativeCommitID != "" {
				merged = true
				nativeCommitID = ic.NativeCommitID
			} else if mergeCommitSHA != "" && res.Head == mergeCommitSHA && res.NativeCommitID != "" {
				merged = true
				nativeCommitID = res.NativeCommitID
			} else if res.Imported > 0 && res.NativeCommitID != "" {
				merged = true
				nativeCommitID = res.NativeCommitID
			}
		}

		// 3. Poll-only fallback: when new commits arrived on the followed branch,
		//    check open tracked PRs against GitHub API.
		if !merged && mirror.OpenPullRequests && task.PRNumber > 0 && res.Imported > 0 && owner != "" && repo != "" &&
			(task.PRState == "" || task.PRState == storage.GitMirrorPRStateOpen) {
			if t, ok := ensureTarget(); ok {
				checkCtx, cancel := context.WithTimeout(ctx, githubPRHTTPTimeout)
				info, getErr := r.prClient().GetPullRequest(checkCtx, t, owner, repo, task.PRNumber)
				cancel()
				if getErr != nil {
					slog.WarnContext(ctx, "reconcile PR status check failed", "slice", mirror.Account+"/"+mirror.Slice, "changeset", task.ChangesetID, "pr", task.PRNumber, "error", getErr)
				} else if info != nil {
					prInfo = info
					if info.Merged {
						merged = true
						mergeCommitSHA = info.MergeCommitSHA
						if ic, ok := importedBySHA[info.MergeCommitSHA]; ok && ic.NativeCommitID != "" {
							nativeCommitID = ic.NativeCommitID
						} else {
							nativeCommitID = res.NativeCommitID
						}
					} else if info.State == storage.GitMirrorPRStateClosed {
						_ = r.Mirrors.SetChangesetMirrorPR(ctx, slice.GetId(), task.ChangesetID, storage.GitMirrorChangesetPR{
							Number: info.Number,
							URL:    info.URL,
							State:  storage.GitMirrorPRStateClosed,
						})
					}
				}
			}
		}

		if !merged || nativeCommitID == "" {
			continue
		}

		prUpdate := storage.GitMirrorChangesetPR{
			Number:         task.PRNumber,
			URL:            task.PRURL,
			State:          storage.GitMirrorPRStateMerged,
			MergeCommitSHA: mergeCommitSHA,
		}
		if prInfo != nil {
			if prInfo.Number > 0 {
				prUpdate.Number = prInfo.Number
			}
			if prInfo.URL != "" {
				prUpdate.URL = prInfo.URL
			}
		}
		if err := r.Mirrors.SetChangesetMirrorPR(ctx, slice.GetId(), task.ChangesetID, prUpdate); err != nil {
			slog.WarnContext(ctx, "record merged PR state", "slice", mirror.Account+"/"+mirror.Slice, "changeset", task.ChangesetID, "error", err)
		}

		transitioned, err := r.Changesets.MarkSubmittedFromExternal(ctx, task.ChangesetID, nativeCommitID)
		if err != nil {
			slog.WarnContext(ctx, "mark externally merged changeset submitted", "slice", mirror.Account+"/"+mirror.Slice, "changeset", task.ChangesetID, "commit", nativeCommitID, "error", err)
			continue
		}
		if transitioned {
			slog.InfoContext(ctx, "changeset marked submitted from GitHub PR merge",
				"slice", mirror.Account+"/"+mirror.Slice,
				"changeset", task.ChangesetID,
				"pr", prUpdate.Number,
				"git_sha", mergeCommitSHA,
				"native_commit", nativeCommitID)
			if err := r.Mirrors.EnqueueChangesetMirror(ctx, slice.GetId(), task.ChangesetID, task.PatchsetID, storage.GitMirrorChangesetActionDelete); err != nil {
				slog.WarnContext(ctx, "enqueue merged draft ref cleanup", "slice", mirror.Account+"/"+mirror.Slice, "changeset", task.ChangesetID, "error", err)
			} else {
				r.Notify()
			}
		}
	}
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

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

	"gitslice.io/gitslice/internal/authz"
	"gitslice.io/gitslice/internal/outbound"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	mirrorLease       = 30 * time.Minute
	mirrorPushTimeout = 25 * time.Minute
	mirrorClaimBatch  = 5
	maxMirrorError    = 2000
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
	Events     storage.EventStore
	Auth       storage.AuthStore
	// Push pushes a slice to a target (mode = "push").
	Push PushFunc
	// Pull pulls commits from a target into a follower slice (mode = "follow").
	Pull PullFunc
	// ChangesetPusher pushes and deletes draft changeset refs when
	// MirrorChangesets is enabled on a slice mirror.
	ChangesetPusher ChangesetPusher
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
	var cs *corev1.Changeset
	var slice *corev1.Slice
	needAuthCheck := action == storage.GitMirrorChangesetActionPush && r.Auth != nil
	if (needAuthCheck || sliceID == "" || (action == storage.GitMirrorChangesetActionPush && patchsetID == "")) && r.Changesets != nil {
		loadedCS, err := r.Changesets.Get(ctx, event.ChangesetID)
		if err == nil && loadedCS != nil {
			cs = loadedCS
			if patchsetID == "" {
				patchsetID = cs.GetCurrentPatchsetId()
			}
			if sliceID == "" && cs.GetAuthoringSlice() != nil && r.Slices != nil {
				if resolved, serr := r.Slices.Resolve(ctx, cs.GetAuthoringSlice()); serr == nil && resolved != nil {
					slice = resolved
					sliceID = slice.GetId()
				}
			}
		}
	}
	if sliceID == "" {
		return
	}
	if needAuthCheck {
		if slice == nil && r.Slices != nil {
			if resolved, serr := r.Slices.Get(ctx, sliceID); serr == nil {
				slice = resolved
			}
		}
		if slice == nil || cs == nil {
			return
		}
		actor := changesetProposerSubject(event, cs, patchsetID)
		allowed, err := authz.New(r.Auth).AllowsPublicSliceAutoCompute(ctx, actor, cs.GetAuthor(), slice)
		if err != nil || !allowed {
			slog.InfoContext(ctx, "skipping draft changeset git mirror push for external public-slice proposer", "event", event.ID, "slice", sliceID, "changeset", event.ChangesetID, "proposer", actor, "error", err)
			return
		}
	}
	mirror, err := r.Mirrors.GetGitMirror(ctx, sliceID)
	if err != nil || !mirror.MirrorChangesets {
		return
	}
	if err := r.Mirrors.EnqueueChangesetMirror(ctx, mirror.SliceID, event.ChangesetID, patchsetID, action); err != nil {
		slog.WarnContext(ctx, "enqueue changeset git mirror", "event", event.ID, "slice", sliceID, "changeset", event.ChangesetID, "action", action, "error", err)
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
	due, err := r.Mirrors.ClaimDueChangesetMirrors(ctx, mirrorClaimBatch, mirrorLease)
	if err != nil {
		slog.WarnContext(ctx, "claim changeset git mirrors", "error", err)
		return
	}
	for _, task := range due {
		_ = r.runChangesetTask(ctx, task, cp)
	}
}

func (r *Runner) runChangesetTask(ctx context.Context, task storage.GitMirrorChangesetTask, cp ChangesetPusher) error {
	ctx = context.WithoutCancel(ctx)
	finished := false
	defer func() {
		if recovered := recover(); recovered != nil {
			if !finished && r.Mirrors != nil {
				_ = r.Mirrors.ReleaseChangesetMirrorLease(ctx, task.SliceID, task.ChangesetID)
			}
			panic(recovered)
		}
		if !finished && r.Mirrors != nil {
			_ = r.Mirrors.ReleaseChangesetMirrorLease(ctx, task.SliceID, task.ChangesetID)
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

	failTask := func(taskErr error, patchsetID string) error {
		msg := taskErr.Error()
		if len(msg) > maxMirrorError {
			msg = msg[:maxMirrorError] + "…"
		}
		wait := mirrorBackoff[min(task.Failures, len(mirrorBackoff)-1)]
		now := r.now()
		slog.WarnContext(ctx, "changeset git mirror task failed",
			"slice", account+"/"+sliceSlug,
			"changeset", task.ChangesetID,
			"action", task.Action,
			"failures", task.Failures+1,
			"retry_in", wait.String(),
			"error", msg,
		)
		if ferr := r.Mirrors.FinishChangesetMirror(ctx, task.SliceID, task.ChangesetID, task.PendingSeq, false, "", patchsetID, ref, msg, now.Add(wait)); ferr != nil {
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
			if err := r.Mirrors.FinishChangesetMirror(ctx, task.SliceID, task.ChangesetID, task.PendingSeq, true, "", task.PatchsetID, ref, "", r.now()); err != nil {
				return err
			}
			finished = true
			return nil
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
				if err := r.Mirrors.FinishChangesetMirror(ctx, task.SliceID, task.ChangesetID, task.PendingSeq, true, "", task.PatchsetID, ref, "", r.now()); err != nil {
					return err
				}
				finished = true
				return nil
			}
		}
	}

	pushCtx, cancel := context.WithTimeout(ctx, mirrorPushTimeout)
	defer cancel()

	switch action {
	case storage.GitMirrorChangesetActionDelete:
		if err := cp.DeleteChangesetRef(pushCtx, account, sliceSlug, target, ref); err != nil {
			return failTask(err, task.PatchsetID)
		}
		if err := r.Mirrors.FinishChangesetMirror(ctx, task.SliceID, task.ChangesetID, task.PendingSeq, true, "", task.PatchsetID, ref, "", r.now()); err != nil {
			return err
		}
		finished = true
		return nil

	case storage.GitMirrorChangesetActionPush:
		// Deduplicate back-to-back events for the same patchset (e.g.
		// changeset.created immediately followed by changeset.updated for ps1):
		// if this exact patchset was already mirrored to the same ref, ack
		// PendingSeq without force-pushing or re-emitting changeset.mirrored.
		if task.LastPatchsetID != "" && task.LastPatchsetID == ps.GetId() && task.LastGitSHA != "" && task.Ref == ref {
			if err := r.Mirrors.FinishChangesetMirror(ctx, task.SliceID, task.ChangesetID, task.PendingSeq, true, task.LastGitSHA, task.LastPatchsetID, task.Ref, "", r.now()); err != nil {
				return err
			}
			finished = true
			return nil
		}
		authorName, authorEmail := r.resolveChangesetAuthor(ctx, cs, ps)
		baseCommitID := ps.GetBaseCommitId()
		if baseCommitID == "" {
			baseCommitID = cs.GetBaseCommitId()
		}
		res, err := cp.PushChangeset(pushCtx, account, sliceSlug, target, ChangesetSpec{
			ChangesetID:    cs.GetId(),
			PatchsetID:     ps.GetId(),
			PatchsetNumber: ps.GetNumber(),
			Title:          cs.GetTitle(),
			BaseCommitID:   baseCommitID,
			ResultTreeID:   ps.GetResultTreeId(),
			Ref:            ref,
			AuthorName:     authorName,
			AuthorEmail:    authorEmail,
		})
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
		if err := r.Mirrors.FinishChangesetMirror(ctx, task.SliceID, task.ChangesetID, task.PendingSeq, true, gitSHA, ps.GetId(), pushedRef, "", r.now()); err != nil {
			return err
		}
		finished = true
		slog.InfoContext(ctx, "changeset git mirror pushed", "slice", account+"/"+sliceSlug, "changeset", cs.GetId(), "patchset", ps.GetId(), "ref", pushedRef, "sha", gitSHA)

		if r.Events != nil {
			owner, repo := parseMirrorOwnerRepo(mirror.URL)
			branch := mirror.Branch
			if branch == "" {
				branch = "main"
			}
			dataBytes, _ := json.Marshal(map[string]string{
				"git_sha":    gitSHA,
				"ref":        pushedRef,
				"remote_url": mirror.URL,
				"branch":     branch,
				"owner":      owner,
				"repo":       repo,
			})
			if _, err := r.Events.AppendEvent(ctx, storage.Event{
				Kind:         storage.EventChangesetMirrored,
				SliceID:      mirror.SliceID,
				ChangesetID:  cs.GetId(),
				PatchsetID:   ps.GetId(),
				CommitID:     baseCommitID,
				TargetRef:    cs.GetTargetRef(),
				ChangedPaths: changedPathsFromPatchset(ps),
				Data:         string(dataBytes),
			}); err != nil {
				slog.WarnContext(ctx, "append changeset.mirrored event", "slice", account+"/"+sliceSlug, "changeset", cs.GetId(), "error", err)
			} else {
				r.Notify()
			}
		}
		return nil

	default:
		if err := r.Mirrors.FinishChangesetMirror(ctx, task.SliceID, task.ChangesetID, task.PendingSeq, true, "", task.PatchsetID, ref, "", r.now()); err != nil {
			return err
		}
		finished = true
		return nil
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
	default:
		return WebhookOutcome{
			Action: "ignored",
			Branch: branch,
			Reason: "unsupported event " + eventType,
		}, nil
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

package gitmirror

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
)

// FanOut marks the mirrors an event gives something to push: a landing on
// the default target that touches a mirrored slice's paths, a new tag of a
// mirrored slice, or draft changeset lifecycle events when MirrorChangesets is
// enabled on the authoring slice's mirror. Returns a non-nil error on transient
// storage failures so the event dispatcher can retry via lease.
func (r *Runner) FanOut(ctx context.Context, event storage.Event) error {
	if r == nil || r.Mirrors == nil {
		return nil
	}
	var marked []string
	var firstErr error
	switch event.Kind {
	case storage.EventChangesetCreated, storage.EventChangesetUpdated:
		return r.enqueueChangesetMirror(ctx, event, storage.GitMirrorChangesetActionPush)
	case storage.EventChangesetAbandoned:
		return r.enqueueChangesetMirror(ctx, event, storage.GitMirrorChangesetActionDelete)
	case storage.EventChangesetSubmitted:
		if err := r.enqueueChangesetMirror(ctx, event, storage.GitMirrorChangesetActionDelete); err != nil {
			firstErr = err
		}
		eventRef := strings.TrimSpace(event.TargetRef)
		eventAccount := ""
		if eventRef != "" && eventRef != storage.DefaultTargetRef {
			acct, ok := storage.ParseAccountMainRef(eventRef)
			if !ok {
				return firstErr
			}
			eventAccount = acct
		}
		mirrors, err := r.Mirrors.ListGitMirrors(ctx)
		if err != nil {
			return err
		}
		if len(mirrors) == 0 {
			return firstErr
		}
		sliceMatchesEventRef := func(sliceID string) bool {
			if eventAccount == "" && (eventRef == "" || r.Auth == nil) {
				return true
			}
			if r.Slices == nil {
				return eventAccount == ""
			}
			slice, err := r.Slices.Get(ctx, sliceID)
			if err != nil || slice == nil {
				return false
			}
			if eventAccount != "" {
				sliceAcct, ok := storage.SliceTargetAccount(slice)
				if !ok || sliceAcct != eventAccount {
					return false
				}
			}
			if eventRef != "" && r.Auth != nil {
				authoritative, err := storage.ResolveSliceDefaultTargetRef(ctx, r.Auth, slice)
				if err == nil && authoritative != "" && authoritative != eventRef {
					return false
				}
			}
			return true
		}
		if len(event.ChangedPaths) == 0 {
			for _, mirror := range mirrors {
				if mirror.IsFollow() {
					continue
				}
				if !sliceMatchesEventRef(mirror.SliceID) {
					continue
				}
				marked = append(marked, mirror.SliceID)
			}
			break
		}
		if r.Slices == nil {
			return firstErr
		}
		paths := event.ChangedPaths
		if eventAccount != "" {
			prefix := "/" + eventAccount
			filtered := make([]string, 0, len(paths))
			for _, p := range paths {
				if p == prefix || strings.HasPrefix(p, prefix+"/") {
					filtered = append(filtered, p)
				}
			}
			if len(filtered) == 0 {
				return firstErr
			}
			paths = filtered
		}
		covering, err := r.Slices.CoveringIDsByPath(ctx, paths)
		if err != nil {
			slog.WarnContext(ctx, "resolve covering slices for git mirrors", "event", event.ID, "error", err)
			return err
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
			if covered[mirror.SliceID] && sliceMatchesEventRef(mirror.SliceID) {
				marked = append(marked, mirror.SliceID)
			}
		}
	case storage.EventTagCreated:
		if event.SliceID == "" {
			return nil
		}
		mirror, err := r.Mirrors.GetGitMirror(ctx, event.SliceID)
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if mirror.IsFollow() {
			return nil
		}
		marked = append(marked, event.SliceID)
	default:
		return nil
	}
	if len(marked) == 0 {
		return firstErr
	}
	if err := r.Mirrors.MarkGitMirrorsPending(ctx, marked, false); err != nil {
		slog.WarnContext(ctx, "mark git mirrors pending", "event", event.ID, "error", err)
		return err
	}
	return firstErr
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

func (r *Runner) enqueueChangesetMirror(ctx context.Context, event storage.Event, action string) error {
	if event.ChangesetID == "" {
		return nil
	}
	sliceID := event.SliceID
	patchsetID := event.PatchsetID
	changedPaths := event.ChangedPaths
	var cs *corev1.Changeset
	needAuthCheck := action == storage.GitMirrorChangesetActionPush && r.Auth != nil
	if (needAuthCheck || sliceID == "" || len(changedPaths) == 0 || (action == storage.GitMirrorChangesetActionPush && patchsetID == "")) && r.Changesets != nil {
		loadedCS, err := r.Changesets.Get(ctx, event.ChangesetID)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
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
	// that has mirror_changesets enabled, e.g. gitslice/cli -> gitslice/gitslice).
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
			return err
		}
	}
	if action == storage.GitMirrorChangesetActionDelete {
		if existing, err := r.Mirrors.GetChangesetMirrorByChangeset(ctx, event.ChangesetID); err == nil && existing != nil {
			addCandidate(existing.SliceID)
		} else if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
	}
	if len(candidateIDs) == 0 {
		return nil
	}

	var firstErr error
	for _, candidateID := range candidateIDs {
		mirror, err := r.Mirrors.GetGitMirror(ctx, candidateID)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if !mirror.MirrorChangesets {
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
			if (aerr != nil || !allowed) && r.Workflows != nil && patchsetID != "" {
				if _, cerr := r.Workflows.GetPatchsetCIAllowance(ctx, event.ChangesetID, patchsetID); cerr == nil {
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
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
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

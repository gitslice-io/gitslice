package gitmirror

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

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
			if onSubmitted := r.onChangesetSubmitted(); onSubmitted != nil {
				onSubmitted(ctx, task.ChangesetID)
			}
			if err := r.Mirrors.EnqueueChangesetMirror(ctx, slice.GetId(), task.ChangesetID, task.PatchsetID, storage.GitMirrorChangesetActionDelete); err != nil {
				slog.WarnContext(ctx, "enqueue merged draft ref cleanup", "slice", mirror.Account+"/"+mirror.Slice, "changeset", task.ChangesetID, "error", err)
			} else {
				r.Notify()
			}
		}
	}
}

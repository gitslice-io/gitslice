package service

import (
	"context"
	"errors"
	"sort"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gitslice.io/gitslice/internal/gitcompat"
	"gitslice.io/gitslice/internal/gitmirror"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// GitMirrorPusher adapts gitcompat.Projector.PushMirror to gitmirror.PushFunc.
func GitMirrorPusher(push func(ctx context.Context, account, slice string, target gitcompat.MirrorTarget) (*gitcompat.MirrorResult, error)) gitmirror.PushFunc {
	if push == nil {
		return nil
	}
	return func(ctx context.Context, account, slice string, target gitmirror.Target) (*gitmirror.PushResult, error) {
		res, err := push(ctx, account, slice, toGitCompatMirrorTarget(target))
		if err != nil || res == nil {
			return nil, err
		}
		return &gitmirror.PushResult{
			Head:           res.Head,
			NativeCommitID: res.NativeCommitID,
			Exported:       res.Exported,
			NewTags:        res.NewTags,
			Subdir:         res.Subdir,
		}, nil
	}
}

// GitMirrorChangesetPusher adapts gitcompat.Projector's draft changeset mirror
// push and delete methods to gitmirror.ChangesetPusher.
func GitMirrorChangesetPusher(
	push func(ctx context.Context, account, slice string, target gitcompat.MirrorTarget, spec gitcompat.ChangesetMirrorSpec) (*gitcompat.ChangesetMirrorResult, error),
	del func(ctx context.Context, account, slice string, target gitcompat.MirrorTarget, ref string) error,
) gitmirror.ChangesetPusher {
	if push == nil && del == nil {
		return nil
	}
	var pushFn func(ctx context.Context, account, slice string, target gitmirror.Target, spec gitmirror.ChangesetSpec) (*gitmirror.ChangesetPushResult, error)
	if push != nil {
		pushFn = func(ctx context.Context, account, slice string, target gitmirror.Target, spec gitmirror.ChangesetSpec) (*gitmirror.ChangesetPushResult, error) {
			res, err := push(ctx, account, slice, toGitCompatMirrorTarget(target), gitcompat.ChangesetMirrorSpec{
				ChangesetID:    spec.ChangesetID,
				PatchsetID:     spec.PatchsetID,
				PatchsetNumber: spec.PatchsetNumber,
				Title:          spec.Title,
				BaseCommitID:   spec.BaseCommitID,
				ResultTreeID:   spec.ResultTreeID,
				Ref:            spec.Ref,
				AuthorName:     spec.AuthorName,
				AuthorEmail:    spec.AuthorEmail,
				CoAuthors:      spec.CoAuthors,
			})
			if err != nil || res == nil {
				return nil, err
			}
			return &gitmirror.ChangesetPushResult{
				GitSHA: res.GitSHA,
				Ref:    res.Ref,
				Subdir: res.Subdir,
			}, nil
		}
	}
	var delFn func(ctx context.Context, account, slice string, target gitmirror.Target, ref string) error
	if del != nil {
		delFn = func(ctx context.Context, account, slice string, target gitmirror.Target, ref string) error {
			return del(ctx, account, slice, toGitCompatMirrorTarget(target), ref)
		}
	}
	return gitmirror.ChangesetPusherFuncs{
		Push:   pushFn,
		Delete: delFn,
	}
}

func toGitCompatMirrorTarget(target gitmirror.Target) gitcompat.MirrorTarget {
	return gitcompat.MirrorTarget{
		URL:        target.URL,
		Branch:     target.Branch,
		Username:   target.Username,
		Token:      target.Token,
		Resolve:    target.Resolve,
		AllowLocal: target.AllowLocal,
	}
}

func (s *SliceService) mirrorRunner() *gitmirror.Runner {
	return s.gitMirrorRunner
}

func gitMirrorProto(mirror *storage.GitMirror, slice *corev1.Slice) *corev1.SliceGitMirror {
	mode := mirror.EffectiveMode()
	out := &corev1.SliceGitMirror{
		Slice:                  &corev1.SliceRef{Account: slice.GetRef().GetAccount(), Slice: slice.GetRef().GetSlice()},
		Url:                    mirror.URL,
		Branch:                 mirror.Branch,
		Username:               mirror.Username,
		TokenSecret:            mirror.TokenSecret,
		Mode:                   mode,
		WebhookSecret:          mirror.WebhookSecret,
		PollIntervalSeconds:    mirror.PollIntervalSeconds,
		MirrorChangesets:       mirror.MirrorChangesets,
		ChangesetRefPrefix:     mirror.ChangesetRefPrefix,
		OpenPullRequests:       mirror.OpenPullRequests,
		PrIdentity:             mirror.EffectivePRIdentity(),
		RequireUserIdentity:    mirror.RequireUserIdentity,
		Pending:                mirror.Pending(),
		LastAttemptAt:          formatTime(mirror.LastAttemptAt),
		LastPushedAt:           formatTime(mirror.LastPushedAt),
		LastPushedCommit:       mirror.LastPushedCommit,
		LastPushedNativeCommit: mirror.LastPushedNative,
		LastError:              mirror.LastError,
		Failures:               int32(mirror.Failures),
		CreatedBy:              mirror.CreatedBy,
		UpdatedAt:              formatTime(mirror.UpdatedAt),
	}
	if mode == storage.GitMirrorModeFollow && slice.GetRef() != nil {
		out.WebhookPath = gitmirror.WebhookPath(slice.GetRef().GetAccount(), slice.GetRef().GetSlice())
	}
	if mirror.Failures > 0 && mirror.Pending() {
		out.NextAttemptAt = formatTime(mirror.NextAttemptAt)
	}
	if root, err := gitcompat.MirrorSubdir(slice); err == nil && root != "" {
		out.Root = "/" + root
	}
	return out
}

// gitMirrorSlice resolves the slice of a mirror request and checks that the
// caller owns or administers its account.
func (s *SliceService) gitMirrorSlice(ctx context.Context, ref *corev1.SliceRef, allowArchived bool) (string, *corev1.Slice, *gitmirror.Runner, error) {
	runner := s.mirrorRunner()
	if runner == nil || runner.Mirrors == nil {
		return "", nil, nil, status.Error(codes.Unimplemented, "this server has no Git mirrors")
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return "", nil, nil, err
	}
	normalized, err := normalizeServiceSliceRef(ref)
	if err != nil {
		return "", nil, nil, err
	}
	slice, err := s.Slices.Resolve(ctx, normalized)
	if err != nil {
		return "", nil, nil, grpcError(err)
	}
	if allowArchived {
		if err := authorizeSliceOwnerAllowArchived(ctx, s.Auth, subjectID, slice); err != nil {
			return "", nil, nil, err
		}
	} else {
		if err := authorizeSliceOwner(ctx, s.Auth, subjectID, slice); err != nil {
			return "", nil, nil, err
		}
	}
	return subjectID, slice, runner, nil
}

// GetSliceGitMirror returns the slice's Git mirror.
func (s *SliceService) GetSliceGitMirror(ctx context.Context, req *corev1.GetSliceGitMirrorRequest) (*corev1.SliceGitMirror, error) {
	_, slice, runner, err := s.gitMirrorSlice(ctx, req.GetSlice(), true)
	if err != nil {
		return nil, err
	}
	mirror, err := runner.Mirrors.GetGitMirror(ctx, slice.GetId())
	if errors.Is(err, storage.ErrNotFound) {
		return nil, status.Error(codes.NotFound, "this slice has no Git mirror")
	}
	if err != nil {
		return nil, grpcError(err)
	}
	out := gitMirrorProto(mirror, slice)
	if csStore, ok := runner.Mirrors.(storage.GitMirrorChangesetStore); ok {
		if tasks, listErr := csStore.ListChangesetMirrors(ctx, slice.GetId()); listErr == nil && len(tasks) > 0 {
			out.ChangesetMirrors = gitMirrorChangesetStatusesProto(tasks, 10)
		}
	}
	return out, nil
}

// SetSliceGitMirror creates or replaces the slice's Git mirror.
func (s *SliceService) SetSliceGitMirror(ctx context.Context, req *corev1.SetSliceGitMirrorRequest) (*corev1.SliceGitMirror, error) {
	subjectID, slice, runner, err := s.gitMirrorSlice(ctx, req.GetSlice(), false)
	if err != nil {
		return nil, err
	}
	target, err := runner.ValidateURL(req.GetUrl())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "url: %v", err)
	}
	branch, err := gitmirror.ValidateBranch(req.GetBranch())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	username, err := gitmirror.ValidateUsername(req.GetUsername())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	mode, err := gitmirror.ValidateMode(req.GetMode())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	pollInterval, err := gitmirror.ValidatePollIntervalSeconds(req.GetPollIntervalSeconds())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if mode == storage.GitMirrorModeFollow {
		subdir, subErr := gitcompat.MirrorSubdir(slice)
		if subErr != nil || subdir == "" {
			return nil, status.Error(codes.InvalidArgument, "follow mode requires a slice with a single root folder")
		}
	}
	changesetRefPrefix, err := gitmirror.ValidateChangesetRefPrefix(req.GetChangesetRefPrefix())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	prIdentity, err := gitmirror.ValidatePRIdentity(req.GetPrIdentity())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	requireUserIdentity := req.GetRequireUserIdentity()
	if requireUserIdentity && prIdentity == storage.GitMirrorPRIdentityMirror {
		return nil, status.Error(codes.InvalidArgument, "require_user_identity cannot be used with pr_identity=mirror")
	}
	openPRs := req.GetOpenPullRequests()
	mirrorChangesets := req.GetMirrorChangesets() || openPRs
	secret := strings.TrimSpace(req.GetTokenSecret())
	if openPRs {
		if secret == "" {
			return nil, status.Error(codes.InvalidArgument, "open_pull_requests requires token_secret (a GitHub token with Pull requests: Read and write)")
		}
		if owner, repo := gitmirror.ParseOwnerRepo(target); owner == "" || repo == "" {
			return nil, status.Error(codes.InvalidArgument, "open_pull_requests requires an https repository URL with owner and repo (for example https://github.com/acme/app.git)")
		}
	}
	if secret != "" {
		if !storage.ValidSliceSecretName(secret) {
			return nil, status.Errorf(codes.InvalidArgument, "token_secret %q must match ^[A-Z_][A-Z0-9_]*$", secret)
		}
		if _, err := runner.SecretAt(ctx, slice, secret); err != nil {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
	}
	webhookSecret := strings.TrimSpace(req.GetWebhookSecret())
	if webhookSecret != "" {
		if !storage.ValidSliceSecretName(webhookSecret) {
			return nil, status.Errorf(codes.InvalidArgument, "webhook_secret %q must match ^[A-Z_][A-Z0-9_]*$", webhookSecret)
		}
		if _, err := runner.SecretAt(ctx, slice, webhookSecret); err != nil {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
	}
	mirror, err := runner.Mirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:             slice.GetId(),
		URL:                 target,
		Branch:              branch,
		Username:            username,
		TokenSecret:         secret,
		Mode:                mode,
		WebhookSecret:       webhookSecret,
		PollIntervalSeconds: pollInterval,
		MirrorChangesets:    mirrorChangesets,
		ChangesetRefPrefix:  changesetRefPrefix,
		OpenPullRequests:    openPRs,
		PRIdentity:          prIdentity,
		RequireUserIdentity: requireUserIdentity,
		CreatedBy:           subjectID,
	})
	if err != nil {
		return nil, grpcError(err)
	}
	runner.Notify()
	s.syncSliceManifest(ctx, subjectID, slice, "Update slice manifest mirror for "+slice.GetRef().GetAccount()+":"+slice.GetRef().GetSlice())
	out := gitMirrorProto(mirror, slice)
	if csStore, ok := runner.Mirrors.(storage.GitMirrorChangesetStore); ok {
		if tasks, listErr := csStore.ListChangesetMirrors(ctx, slice.GetId()); listErr == nil && len(tasks) > 0 {
			out.ChangesetMirrors = gitMirrorChangesetStatusesProto(tasks, 10)
		}
	}
	return out, nil
}

// DeleteSliceGitMirror stops mirroring the slice.
func (s *SliceService) DeleteSliceGitMirror(ctx context.Context, req *corev1.DeleteSliceGitMirrorRequest) (*corev1.Empty, error) {
	subjectID, slice, runner, err := s.gitMirrorSlice(ctx, req.GetSlice(), true)
	if err != nil {
		return nil, err
	}
	if err := runner.Mirrors.DeleteGitMirror(ctx, slice.GetId()); err != nil {
		return nil, grpcError(err)
	}
	s.syncSliceManifest(ctx, subjectID, slice, "Remove Git mirror from slice manifest for "+slice.GetRef().GetAccount()+":"+slice.GetRef().GetSlice())
	return &corev1.Empty{}, nil
}

// PushSliceGitMirror pushes the slice's mirror now.
func (s *SliceService) PushSliceGitMirror(ctx context.Context, req *corev1.PushSliceGitMirrorRequest) (*corev1.SliceGitMirror, error) {
	_, slice, runner, err := s.gitMirrorSlice(ctx, req.GetSlice(), false)
	if err != nil {
		return nil, err
	}
	if _, err := runner.Mirrors.GetGitMirror(ctx, slice.GetId()); errors.Is(err, storage.ErrNotFound) {
		return nil, status.Error(codes.NotFound, "this slice has no Git mirror")
	} else if err != nil {
		return nil, grpcError(err)
	}
	if err := runner.Mirrors.MarkGitMirrorsPending(ctx, []string{slice.GetId()}, true); err != nil {
		return nil, grpcError(err)
	}
	if err := runner.Mirrors.ResetPendingChangesetMirrors(ctx, slice.GetId()); err != nil {
		return nil, grpcError(err)
	}
	runner.Notify()
	mirror, err := runner.Mirrors.GetGitMirror(ctx, slice.GetId())
	if err != nil {
		return nil, grpcError(err)
	}
	out := gitMirrorProto(mirror, slice)
	if csStore, ok := runner.Mirrors.(storage.GitMirrorChangesetStore); ok {
		if tasks, listErr := csStore.ListChangesetMirrors(ctx, slice.GetId()); listErr == nil && len(tasks) > 0 {
			out.ChangesetMirrors = gitMirrorChangesetStatusesProto(tasks, 10)
		}
	}
	return out, nil
}

func gitMirrorChangesetStatusesProto(tasks []storage.GitMirrorChangesetTask, limit int) []*corev1.SliceGitMirrorChangesetStatus {
	sorted := append([]storage.GitMirrorChangesetTask(nil), tasks...)
	sort.Slice(sorted, func(i, j int) bool {
		a, b := sorted[i], sorted[j]
		aFail, bFail := a.LastError != "", b.LastError != ""
		if aFail != bFail {
			return aFail
		}
		if a.Pending() != b.Pending() {
			return a.Pending()
		}
		if !a.UpdatedAt.Equal(b.UpdatedAt) {
			return a.UpdatedAt.After(b.UpdatedAt)
		}
		return a.ChangesetID < b.ChangesetID
	})
	if limit > 0 && len(sorted) > limit {
		sorted = sorted[:limit]
	}
	out := make([]*corev1.SliceGitMirrorChangesetStatus, 0, len(sorted))
	for _, task := range sorted {
		item := &corev1.SliceGitMirrorChangesetStatus{
			ChangesetId:      task.ChangesetID,
			Action:           task.Action,
			Ref:              task.Ref,
			Pending:          task.Pending(),
			LastGitSha:       task.LastGitSHA,
			LastError:        task.LastError,
			Failures:         int32(task.Failures),
			UpdatedAt:        formatTime(task.UpdatedAt),
			PrNumber:         int32(task.PRNumber),
			PrUrl:            task.PRURL,
			PrState:          task.PRState,
			PrMergeCommitSha: task.PRMergeCommitSHA,
		}
		if task.Failures > 0 && task.Pending() {
			item.NextAttemptAt = formatTime(task.NextAttemptAt)
		}
		out = append(out, item)
	}
	return out
}

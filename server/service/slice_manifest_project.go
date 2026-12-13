package service

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/slicemanifest"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/gitmirror"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/storage"
)

const (
	// SliceManifestProjectorName identifies SliceManifestProjector in projector_checkpoints.
	SliceManifestProjectorName = "slice_manifests"
	// SliceManifestProjectorVersion bumps whenever manifest projection logic changes.
	SliceManifestProjectorVersion = 1
)

// SliceManifestProjector listens for landed commits touching
// /<account>/.gitslice/slices/<slice>.yaml and projects their declarative
// description, included_paths, and Git mirror configuration into storage.
// Visibility, members/RBAC, and runtime mirror state are preserved.
type SliceManifestProjector struct {
	Auth         storage.AuthStore
	Repository   storage.RepositoryStore
	Slices       storage.SliceStore
	Changesets   storage.ChangesetStore
	Objects      ObjectStore
	Mirrors      storage.GitMirrorStore
	MirrorRunner *gitmirror.Runner
}

func (p *SliceManifestProjector) Name() string { return SliceManifestProjectorName }
func (p *SliceManifestProjector) Version() int { return SliceManifestProjectorVersion }

func (p *SliceManifestProjector) MatchPath(filePath string) bool {
	_, _, ok := slicemanifest.ParseManifestPath(filePath)
	return ok
}

// Project implements projector.FileProjector against the head commit of req.Ref.
func (p *SliceManifestProjector) Project(ctx context.Context, req projector.ProjectRequest) error {
	if p == nil || p.Repository == nil || p.Slices == nil || p.Objects == nil {
		return nil
	}
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = "system"
	}
	seen := map[string]struct{}{}
	for _, changedPath := range req.ChangedPaths {
		acct, slug, ok := slicemanifest.ParseManifestPath(changedPath)
		if !ok {
			continue
		}
		if req.Account != "" && acct != req.Account {
			continue
		}
		key := acct + "/" + slug
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if err := p.ProjectSliceManifest(ctx, acct, slug, actor); err != nil {
			slog.WarnContext(ctx, "project slice manifest failed", "account", acct, "slice", slug, "path", changedPath, "error", err)
			return err
		}
	}
	return nil
}

// FanOut inspects a recorded event and projects any slice manifest files
// touched by the landed commit.
func (p *SliceManifestProjector) FanOut(ctx context.Context, event storage.Event) error {
	if p == nil || p.Repository == nil || p.Slices == nil || p.Objects == nil {
		return nil
	}
	if event.Kind != storage.EventChangesetSubmitted && event.Kind != storage.EventPush {
		return nil
	}

	commitID := strings.TrimSpace(event.CommitID)
	if commitID == "" && strings.TrimSpace(event.ChangesetID) != "" && p.Changesets != nil {
		if cs, err := p.Changesets.Get(ctx, event.ChangesetID); err == nil && cs != nil {
			commitID = strings.TrimSpace(cs.GetCommitId())
		}
	}
	if commitID == "" {
		return nil
	}

	commit, err := p.Repository.GetCommit(ctx, commitID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		return err
	}

	type targetManifest struct {
		account string
		slice   string
		path    string
	}
	seen := make(map[string]struct{})
	var targets []targetManifest
	for _, changedPath := range commit.GetChangedPaths() {
		acct, slug, ok := slicemanifest.ParseManifestPath(changedPath)
		if !ok {
			continue
		}
		key := acct + "/" + slug
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		targets = append(targets, targetManifest{account: acct, slice: slug, path: changedPath})
	}
	if len(targets) == 0 {
		return nil
	}

	actor := strings.TrimSpace(event.ActorSubjectID)
	if actor == "" {
		actor = strings.TrimSpace(commit.GetAuthor())
	}
	if actor == "" {
		actor = "system"
	}

	for _, t := range targets {
		if err := p.ProjectSliceManifest(ctx, t.account, t.slice, actor); err != nil {
			slog.WarnContext(ctx, "project slice manifest failed", "account", t.account, "slice", t.slice, "path", t.path, "error", err)
			return err
		}
	}
	return nil
}

// ProjectSliceManifest reads /<account>/.gitslice/slices/<slice>.yaml from the
// account's current head commit and applies its description, paths, and mirror
// config into storage.
func (p *SliceManifestProjector) ProjectSliceManifest(ctx context.Context, account, slug, actor string) error {
	targetRef, refErr := resolveAccountTargetRef(ctx, p.Auth, account, "")
	if refErr != nil || strings.TrimSpace(targetRef) == "" {
		targetRef = storage.DefaultTargetRef
	}
	head, err := p.Repository.GetRef(ctx, targetRef)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		return err
	}
	rootTreeID, err := p.Repository.RootTreeForCommit(ctx, head.GetCommitId())
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		return err
	}

	manifestPath := slicemanifest.ManifestPath(account, slug)
	reader := newGitsliceTreeReader(p.Repository, p.Objects, maxSliceManifestBytes, "", storage.ErrNotFound)
	data, err := reader.ReadFile(ctx, rootTreeID, manifestPath)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}

	manifest, err := slicemanifest.Parse(account, slug, data)
	if err != nil {
		slog.WarnContext(ctx, "skipping invalid landed slice manifest", "path", manifestPath, "error", err)
		return nil
	}

	ref := &corev1.SliceRef{Account: account, Slice: slug}
	existing, err := p.Slices.Resolve(ctx, ref)
	if errors.Is(err, storage.ErrNotFound) {
		if _, retErr := p.Slices.ResolveRetired(ctx, ref); retErr == nil {
			return nil
		}
		def, valErr := p.Slices.ValidateSliceDefinition(ref, &corev1.SliceDefinition{
			IncludedPaths: manifest.Paths,
			Visibility:    "private",
		})
		if valErr != nil {
			return valErr
		}
		if ensurer, ok := p.Repository.(storage.RefDirectoryEnsurer); ok {
			_, _ = ensurer.EnsureDirectoriesOnRef(ctx, targetRef, actor, def.IncludedPaths, "Create directories for slice "+account+":"+slug)
		}
		created, createErr := p.Slices.CreateDefinition(ctx, actor, ref, def)
		if createErr != nil {
			return createErr
		}
		existing = created
	} else if err != nil {
		return err
	} else if existing.GetRef().GetSlice() != slug {
		// Reserved former name of a renamed slice; do not clobber.
		return nil
	}

	// Sync included_paths (preserving visibility and approval fields).
	if !equalStringSlicesSorted(existing.GetDefinition().GetIncludedPaths(), manifest.Paths) {
		updatedDef := &corev1.SliceDefinition{
			SliceId:                existing.GetId(),
			IncludedPaths:          append([]string(nil), manifest.Paths...),
			Visibility:             existing.GetDefinition().GetVisibility(),
			RequiredApprovals:      existing.GetDefinition().GetRequiredApprovals(),
			RequiredHumanApprovals: existing.GetDefinition().GetRequiredHumanApprovals(),
			Approvers:              existing.GetDefinition().GetApprovers(),
		}
		if _, err := p.Slices.UpdateDefinition(ctx, actor, existing.GetId(), existing.GetDefinitionHash(), updatedDef); err != nil {
			return err
		}
	}

	// Sync description.
	if strings.TrimSpace(existing.GetDescription()) != strings.TrimSpace(manifest.Description) {
		if _, err := p.Slices.SetDescription(ctx, existing.GetId(), manifest.Description); err != nil {
			return err
		}
	}

	// Sync Git mirror configuration (preserving runtime cursors when target unchanged).
	if p.Mirrors != nil {
		oldMirror, mErr := p.Mirrors.GetGitMirror(ctx, existing.GetId())
		if mErr != nil && !errors.Is(mErr, storage.ErrNotFound) {
			return mErr
		}
		if manifest.Mirror == nil {
			if oldMirror != nil {
				if err := p.Mirrors.DeleteGitMirror(ctx, existing.GetId()); err != nil && !errors.Is(err, storage.ErrNotFound) {
					return err
				}
			}
		} else {
			desired := storage.GitMirror{
				SliceID:             existing.GetId(),
				Account:             account,
				Slice:               slug,
				URL:                 manifest.Mirror.URL,
				Branch:              manifest.Mirror.Branch,
				Username:            manifest.Mirror.Username,
				TokenSecret:         manifest.Mirror.TokenSecret,
				Mode:                manifest.Mirror.Mode,
				WebhookSecret:       manifest.Mirror.WebhookSecret,
				PollIntervalSeconds: manifest.Mirror.PollIntervalSeconds,
				MirrorChangesets:    manifest.Mirror.MirrorChangesets,
				ChangesetRefPrefix:  manifest.Mirror.ChangesetRefPrefix,
				OpenPullRequests:    manifest.Mirror.OpenPullRequests,
				PRIdentity:          manifest.Mirror.PRIdentity,
				RequireUserIdentity: manifest.Mirror.RequireUserIdentity,
				CreatedBy:           actor,
			}
			if oldMirror == nil || gitMirrorConfigChanged(*oldMirror, desired) {
				if _, err := p.Mirrors.PutGitMirror(ctx, desired); err != nil {
					return err
				}
				if p.MirrorRunner != nil {
					p.MirrorRunner.Notify()
				}
			}
		}
	}

	return nil
}

func equalStringSlicesSorted(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	sa := append([]string(nil), a...)
	sb := append([]string(nil), b...)
	sort.Strings(sa)
	sort.Strings(sb)
	return reflect.DeepEqual(sa, sb)
}

func gitMirrorConfigChanged(a, b storage.GitMirror) bool {
	return strings.TrimSpace(a.URL) != strings.TrimSpace(b.URL) ||
		strings.TrimSpace(a.Branch) != strings.TrimSpace(b.Branch) ||
		strings.TrimSpace(a.Username) != strings.TrimSpace(b.Username) ||
		strings.TrimSpace(a.TokenSecret) != strings.TrimSpace(b.TokenSecret) ||
		a.EffectiveMode() != b.EffectiveMode() ||
		strings.TrimSpace(a.WebhookSecret) != strings.TrimSpace(b.WebhookSecret) ||
		a.PollIntervalSeconds != b.PollIntervalSeconds ||
		a.MirrorChangesets != b.MirrorChangesets ||
		strings.TrimSpace(a.ChangesetRefPrefix) != strings.TrimSpace(b.ChangesetRefPrefix) ||
		a.OpenPullRequests != b.OpenPullRequests ||
		a.EffectivePRIdentity() != b.EffectivePRIdentity() ||
		a.RequireUserIdentity != b.RequireUserIdentity
}

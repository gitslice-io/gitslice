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

// ScanTree implements projector.FullScanProjector by inspecting only
// /<account>/.gitslice/slices/ instead of walking the entire repository tree.
func (p *SliceManifestProjector) ScanTree(ctx context.Context, repo storage.RepositoryStore, rootTreeID, account string) ([]string, error) {
	if repo == nil || strings.TrimSpace(rootTreeID) == "" {
		return nil, nil
	}
	var acctDirs []string
	if acct := strings.Trim(strings.TrimSpace(account), "/"); acct != "" {
		acctDirs = []string{"/" + acct}
	} else {
		roots, err := repo.ListDirectoryAtTree(ctx, rootTreeID, "/")
		if errors.Is(err, storage.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range roots {
			if entry.Kind == "directory" && entry.Path != "" {
				acctDirs = append(acctDirs, entry.Path)
			}
		}
	}
	var out []string
	for _, acctDir := range acctDirs {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		entries, err := repo.ListDirectoryAtTree(ctx, rootTreeID, acctDir+"/.gitslice/slices")
		if errors.Is(err, storage.ErrNotFound) || errors.Is(err, storage.ErrInvalid) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if entry.Kind != "directory" && p.MatchPath(entry.Path) {
				out = append(out, entry.Path)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// Project implements projector.FileProjector against the head tree of req.Ref.
func (p *SliceManifestProjector) Project(ctx context.Context, req projector.ProjectRequest) error {
	if p == nil || p.Repository == nil || p.Slices == nil || p.Objects == nil {
		return nil
	}
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = "system"
	}
	targetRef := strings.TrimSpace(req.Ref)
	if targetRef == "" {
		targetRef = storage.DefaultTargetRef
	}
	ownerRefCache := map[string]string{}
	seen := map[string]struct{}{}
	for _, changedPath := range req.ChangedPaths {
		acct, slug, ok := slicemanifest.ParseManifestPath(changedPath)
		if !ok {
			continue
		}
		if req.Account != "" && acct != req.Account {
			continue
		}
		if p.Auth != nil {
			ownerRef, cached := ownerRefCache[acct]
			if !cached {
				var err error
				ownerRef, err = storage.ResolveAccountTargetRef(ctx, p.Auth, acct)
				if err != nil {
					return err
				}
				ownerRefCache[acct] = ownerRef
			}
			if ownerRef != targetRef {
				continue
			}
		}
		key := acct + "/" + slug
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if err := p.ProjectSliceManifestAtTree(ctx, targetRef, req.RootTreeID, acct, slug, actor); err != nil {
			slog.WarnContext(ctx, "project slice manifest failed", "account", acct, "slice", slug, "path", changedPath, "error", err)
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
	return p.ProjectSliceManifestAtTree(ctx, targetRef, rootTreeID, account, slug, actor)
}

// ProjectSliceManifestAtTree reads /<account>/.gitslice/slices/<slice>.yaml from
// rootTreeID on targetRef and applies its description, paths, and mirror config
// into storage.
func (p *SliceManifestProjector) ProjectSliceManifestAtTree(ctx context.Context, targetRef, rootTreeID, account, slug, actor string) error {
	if strings.TrimSpace(targetRef) == "" {
		resolved, refErr := resolveAccountTargetRef(ctx, p.Auth, account, "")
		if refErr != nil || strings.TrimSpace(resolved) == "" {
			targetRef = storage.DefaultTargetRef
		} else {
			targetRef = resolved
		}
	}
	if strings.TrimSpace(rootTreeID) == "" {
		return nil
	}
	if p.Auth != nil {
		authoritativeRef, err := storage.ResolveAccountTargetRef(ctx, p.Auth, account)
		if err != nil {
			return err
		}
		if authoritativeRef != targetRef {
			return nil
		}
	}
	guardedCtx := storage.WithExpectedAccountRef(ctx, account, targetRef)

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
			if _, ensureErr := ensurer.EnsureDirectoriesOnRef(guardedCtx, targetRef, actor, def.IncludedPaths, "Create directories for slice "+account+":"+slug); ensureErr != nil {
				if errors.Is(ensureErr, storage.ErrAccountRefChanged) {
					return nil
				}
				if errors.Is(ensureErr, storage.ErrGlobalRefFrozen) {
					return ensureErr
				}
			}
		}
		created, createErr := p.Slices.CreateDefinition(guardedCtx, actor, ref, def)
		if errors.Is(createErr, storage.ErrAccountRefChanged) {
			return nil
		}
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
		if _, err := p.Slices.UpdateDefinition(guardedCtx, actor, existing.GetId(), existing.GetDefinitionHash(), updatedDef); errors.Is(err, storage.ErrAccountRefChanged) {
			return nil
		} else if err != nil {
			return err
		}
	}

	// Sync description.
	if strings.TrimSpace(existing.GetDescription()) != strings.TrimSpace(manifest.Description) {
		if _, err := p.Slices.SetDescription(guardedCtx, existing.GetId(), manifest.Description); errors.Is(err, storage.ErrAccountRefChanged) {
			return nil
		} else if err != nil {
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
				if err := p.Mirrors.DeleteGitMirror(guardedCtx, existing.GetId()); errors.Is(err, storage.ErrAccountRefChanged) {
					return nil
				} else if err != nil && !errors.Is(err, storage.ErrNotFound) {
					return err
				}
				if p.MirrorRunner != nil {
					p.MirrorRunner.MirrorConfigUpdated(ctx, account, slug, oldMirror)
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
				if _, err := p.Mirrors.PutGitMirror(guardedCtx, desired); errors.Is(err, storage.ErrAccountRefChanged) {
					return nil
				} else if err != nil {
					return err
				}
				if p.MirrorRunner != nil {
					p.MirrorRunner.MirrorConfigUpdated(ctx, account, slug, oldMirror)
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

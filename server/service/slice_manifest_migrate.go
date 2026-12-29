package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/contracts/mergerules"
	"gitslice.io/gitslice/contracts/slicemanifest"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

// SliceManifestMigrationDeps supplies the stores required by
// MigrateAllSliceManifests.
type SliceManifestMigrationDeps struct {
	Auth       storage.AuthStore
	Repository storage.RepositoryStore
	Slices     storage.SliceStore
	Blobs      storage.BlobStore
	Objects    ObjectStore
	Mirrors    storage.GitMirrorStore
}

// SliceManifestMigrationSummary summarizes an idempotent slice manifest
// migration run.
type SliceManifestMigrationSummary struct {
	AccountsScanned       int      `json:"accounts_scanned"`
	AccountsMigrated      int      `json:"accounts_migrated"`
	ManifestsWritten      int      `json:"manifests_written"`
	MergeFilesUpdated     int      `json:"merge_files_updated"`
	ConfigV2FilesMigrated int      `json:"config_v2_files_migrated"`
	SlicesSkipped         int      `json:"slices_skipped"`
	CommittedRefs         []string `json:"committed_refs,omitempty"`
}

func storeDirectFileBlob(ctx context.Context, blobs storage.BlobStore, objects ObjectStore, data []byte) (blobID, contentHash string, err error) {
	if objects == nil {
		return "", "", fmt.Errorf("object store is not configured")
	}
	contentHash = objectid.RawContentHash(data)
	blobID = objectid.BlobID(data)
	key := objectstore.BlobKey(contentHash)
	if err := objects.Put(ctx, key, bytes.NewReader(data)); err != nil {
		return "", "", err
	}
	if blobs != nil {
		if existing, getErr := blobs.GetByContentHash(ctx, []string{contentHash}); getErr == nil && len(existing) > 0 && existing[0].GetId() != "" {
			blobID = existing[0].GetId()
		} else if upsertErr := blobs.Upsert(ctx, blobID, contentHash, int64(len(data)), key); upsertErr != nil {
			return "", "", upsertErr
		}
	}
	return blobID, contentHash, nil
}

func manifestFromSliceAndMirror(slice *corev1.Slice, mirror *storage.GitMirror) *slicemanifest.File {
	if slice == nil || slice.GetRef() == nil {
		return nil
	}
	f := &slicemanifest.File{
		Account:     slice.GetRef().GetAccount(),
		Slice:       slice.GetRef().GetSlice(),
		Description: strings.TrimSpace(slice.GetDescription()),
		Paths:       append([]string(nil), slice.GetDefinition().GetIncludedPaths()...),
	}
	if mirror != nil && strings.TrimSpace(mirror.URL) != "" {
		f.Mirror = &slicemanifest.MirrorConfig{
			Mode:                mirror.EffectiveMode(),
			URL:                 mirror.URL,
			Branch:              mirror.Branch,
			Username:            mirror.Username,
			TokenSecret:         mirror.TokenSecret,
			WebhookSecret:       mirror.WebhookSecret,
			PollIntervalSeconds: mirror.PollIntervalSeconds,
			MirrorChangesets:    mirror.MirrorChangesets,
			ChangesetRefPrefix:  mirror.ChangesetRefPrefix,
			OpenPullRequests:    mirror.OpenPullRequests,
			PRIdentity:          mirror.EffectivePRIdentity(),
			RequireUserIdentity: mirror.RequireUserIdentity,
		}
	}
	return f
}

func (s *SliceService) syncSliceManifest(ctx context.Context, subjectID string, slice *corev1.Slice, message string) {
	if s == nil || slice == nil || slice.GetRef() == nil || s.Objects == nil || s.Repository == nil {
		return
	}
	committer, ok := s.Repository.(storage.RefEditCommitter)
	if !ok {
		return
	}
	targetRef, err := resolveSliceTargetRef(ctx, s.Auth, slice, "")
	if err != nil {
		slog.DebugContext(ctx, "sync slice manifest: resolve target ref", "slice", slice.GetRef(), "error", err)
		return
	}
	if _, err := s.Repository.GetRef(ctx, targetRef); err != nil {
		return
	}

	var mirror *storage.GitMirror
	if s.gitMirrorRunner != nil && s.gitMirrorRunner.Mirrors != nil {
		if m, mErr := s.gitMirrorRunner.Mirrors.GetGitMirror(ctx, slice.GetId()); mErr == nil {
			mirror = m
		}
	}
	data, err := slicemanifest.Marshal(manifestFromSliceAndMirror(slice, mirror))
	if err != nil {
		slog.WarnContext(ctx, "sync slice manifest: marshal failed", "slice", slice.GetRef(), "error", err)
		return
	}
	blobID, contentHash, err := storeDirectFileBlob(ctx, s.Blobs, s.Objects, data)
	if err != nil {
		slog.WarnContext(ctx, "sync slice manifest: store blob failed", "slice", slice.GetRef(), "error", err)
		return
	}
	manifestPath := slicemanifest.ManifestPath(slice.GetRef().GetAccount(), slice.GetRef().GetSlice())
	if _, err := committer.CommitEditsOnRef(ctx, targetRef, subjectID, []storage.DirectFileEdit{{
		Op:          "upsert",
		Path:        manifestPath,
		BlobID:      blobID,
		ContentHash: contentHash,
		Size:        int64(len(data)),
		Mode:        0o100644,
	}}, message); err != nil {
		slog.WarnContext(ctx, "sync slice manifest: commit failed", "path", manifestPath, "error", err)
	}
}

func (s *SliceService) moveSliceManifest(ctx context.Context, subjectID, account, oldSlug string, renamed *corev1.Slice) {
	if s == nil || renamed == nil || renamed.GetRef() == nil || s.Objects == nil || s.Repository == nil {
		return
	}
	committer, ok := s.Repository.(storage.RefEditCommitter)
	if !ok {
		return
	}
	targetRef, err := resolveSliceTargetRef(ctx, s.Auth, renamed, "")
	if err != nil {
		return
	}
	if _, err := s.Repository.GetRef(ctx, targetRef); err != nil {
		return
	}
	var mirror *storage.GitMirror
	if s.gitMirrorRunner != nil && s.gitMirrorRunner.Mirrors != nil {
		if m, mErr := s.gitMirrorRunner.Mirrors.GetGitMirror(ctx, renamed.GetId()); mErr == nil {
			mirror = m
		}
	}
	data, err := slicemanifest.Marshal(manifestFromSliceAndMirror(renamed, mirror))
	if err != nil {
		return
	}
	blobID, contentHash, err := storeDirectFileBlob(ctx, s.Blobs, s.Objects, data)
	if err != nil {
		return
	}
	oldPath := slicemanifest.ManifestPath(account, oldSlug)
	newPath := slicemanifest.ManifestPath(account, renamed.GetRef().GetSlice())
	_, err = committer.CommitEditsOnRef(ctx, targetRef, subjectID, []storage.DirectFileEdit{
		{Op: "delete", Path: oldPath},
		{Op: "upsert", Path: newPath, BlobID: blobID, ContentHash: contentHash, Size: int64(len(data)), Mode: 0o100644},
	}, fmt.Sprintf("Rename slice manifest %s/%s -> %s", account, oldSlug, renamed.GetRef().GetSlice()))
	if err != nil {
		slog.WarnContext(ctx, "move slice manifest failed", "old", oldPath, "new", newPath, "error", err)
	}
}

func (s *SliceService) deleteSliceManifest(ctx context.Context, subjectID string, slice *corev1.Slice) {
	if s == nil || slice == nil || slice.GetRef() == nil || s.Repository == nil {
		return
	}
	committer, ok := s.Repository.(storage.RefEditCommitter)
	if !ok {
		return
	}
	targetRef, err := resolveSliceTargetRef(ctx, s.Auth, slice, "")
	if err != nil {
		return
	}
	if _, err := s.Repository.GetRef(ctx, targetRef); err != nil {
		return
	}
	manifestPath := slicemanifest.ManifestPath(slice.GetRef().GetAccount(), slice.GetRef().GetSlice())
	_, err = committer.CommitEditsOnRef(ctx, targetRef, subjectID, []storage.DirectFileEdit{
		{Op: "delete", Path: manifestPath},
	}, fmt.Sprintf("Remove slice manifest for deleted slice %s/%s", slice.GetRef().GetAccount(), slice.GetRef().GetSlice()))
	if err != nil {
		slog.WarnContext(ctx, "delete slice manifest failed", "path", manifestPath, "error", err)
	}
}

// MigrateAllSliceManifests materializes //<account>/.gitslice/slices/<slice>.yaml
// for every existing slice that does not yet have one, and propagates legacy
// merge_on_submit: true settings into <folder>/.gitslice/merge.yaml.
// It is strictly idempotent: slices that already have a manifest are skipped.
func MigrateAllSliceManifests(ctx context.Context, deps SliceManifestMigrationDeps) (SliceManifestMigrationSummary, error) {
	var summary SliceManifestMigrationSummary
	lister, ok := deps.Slices.(storage.AllSliceLister)
	if !ok {
		return summary, fmt.Errorf("slice store does not implement AllSliceLister")
	}
	committer, ok := deps.Repository.(storage.RefEditCommitter)
	if !ok {
		return summary, fmt.Errorf("repository store does not implement RefEditCommitter")
	}
	if deps.Objects == nil {
		return summary, fmt.Errorf("object store is not configured")
	}

	allSlices, err := lister.ListAllSlices(ctx, true)
	if err != nil {
		return summary, fmt.Errorf("list slices: %w", err)
	}
	mirrorsBySliceID := make(map[string]*storage.GitMirror)
	if deps.Mirrors != nil {
		if mirrors, mErr := deps.Mirrors.ListGitMirrors(ctx); mErr == nil {
			for i := range mirrors {
				m := mirrors[i]
				mirrorsBySliceID[m.SliceID] = &m
			}
		} else {
			return summary, fmt.Errorf("list git mirrors: %w", mErr)
		}
	}

	byAccount := make(map[string][]*corev1.Slice)
	var accounts []string
	for _, sl := range allSlices {
		if sl == nil || sl.GetRef() == nil || strings.TrimSpace(sl.GetRef().GetAccount()) == "" || strings.TrimSpace(sl.GetRef().GetSlice()) == "" {
			continue
		}
		acct := sl.GetRef().GetAccount()
		if _, exists := byAccount[acct]; !exists {
			accounts = append(accounts, acct)
		}
		byAccount[acct] = append(byAccount[acct], sl)
	}
	sort.Strings(accounts)
	summary.AccountsScanned = len(accounts)

	var accountErrs []error
	for _, account := range accounts {
		targetRef, refErr := resolveAccountTargetRef(ctx, deps.Auth, account, "")
		if refErr != nil {
			err := fmt.Errorf("resolve target ref for %s: %w", account, refErr)
			slog.WarnContext(ctx, "slice manifest migration skipped account", "account", account, "error", err)
			accountErrs = append(accountErrs, err)
			continue
		}
		if strings.TrimSpace(targetRef) == "" {
			err := fmt.Errorf("resolve target ref for %s: empty authoritative target ref", account)
			slog.WarnContext(ctx, "slice manifest migration skipped account", "account", account, "error", err)
			accountErrs = append(accountErrs, err)
			continue
		}
		head, err := deps.Repository.GetRef(ctx, targetRef)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			err = fmt.Errorf("get ref %s for %s: %w", targetRef, account, err)
			slog.WarnContext(ctx, "slice manifest migration skipped account", "account", account, "error", err)
			accountErrs = append(accountErrs, err)
			continue
		}
		rootTreeID, err := deps.Repository.RootTreeForCommit(ctx, head.GetCommitId())
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			err = fmt.Errorf("root tree for %s: %w", account, err)
			slog.WarnContext(ctx, "slice manifest migration skipped account", "account", account, "error", err)
			accountErrs = append(accountErrs, err)
			continue
		}

		reader := newGitsliceTreeReader(deps.Repository, deps.Objects, maxMergeRuleFileBytes, "", storage.ErrNotFound)
		var edits []storage.DirectFileEdit
		plannedConfigPaths := make(map[string]struct{})
		candidateConfigDirs := map[string]struct{}{
			"/" + account: {},
		}
		accountManifests := 0
		accountMergeFiles := 0
		accountConfigV2Files := 0
		var accountFailed error

		for _, sl := range byAccount[account] {
			for _, dir := range sl.GetDefinition().GetIncludedPaths() {
				if cleanDir := strings.TrimSuffix(strings.TrimSpace(dir), "/"); cleanDir != "" {
					candidateConfigDirs[cleanDir] = struct{}{}
				}
			}
			manifestPath := slicemanifest.ManifestPath(account, sl.GetRef().GetSlice())
			if _, getErr := deps.Repository.GetFileAtTree(ctx, rootTreeID, manifestPath); getErr == nil {
				summary.SlicesSkipped++
			} else if errors.Is(getErr, storage.ErrNotFound) {
				data, mErr := slicemanifest.Marshal(manifestFromSliceAndMirror(sl, mirrorsBySliceID[sl.GetId()]))
				if mErr != nil {
					accountFailed = fmt.Errorf("marshal manifest for %s/%s: %w", account, sl.GetRef().GetSlice(), mErr)
					break
				}
				blobID, contentHash, bErr := storeDirectFileBlob(ctx, deps.Blobs, deps.Objects, data)
				if bErr != nil {
					accountFailed = fmt.Errorf("store manifest blob for %s/%s: %w", account, sl.GetRef().GetSlice(), bErr)
					break
				}
				edits = append(edits, storage.DirectFileEdit{
					Op:          "upsert",
					Path:        manifestPath,
					BlobID:      blobID,
					ContentHash: contentHash,
					Size:        int64(len(data)),
					Mode:        0o100644,
				})
				accountManifests++
			} else {
				accountFailed = fmt.Errorf("check %s: %w", manifestPath, getErr)
				break
			}

			// Propagate legacy merge_on_submit: true into <folder>/.gitslice/config.yaml
			// unless <folder>/.gitslice/config.yaml already declares merge.merge_on_submit.
			if sl.GetMergeOnSubmit() {
				for _, dir := range sl.GetDefinition().GetIncludedPaths() {
					unifiedPath := strings.TrimSuffix(dir, "/") + "/" + gitslicecfg.UnifiedConfigPath
					if _, dup := plannedConfigPaths[unifiedPath]; dup {
						continue
					}
					existingData, rErr := reader.ReadFile(ctx, rootTreeID, unifiedPath)
					var nextData []byte
					if errors.Is(rErr, storage.ErrNotFound) {
						nextData = []byte("version: 2\nmerge:\n  merge_on_submit: true\n")
					} else if rErr != nil {
						accountFailed = fmt.Errorf("read %s: %w", unifiedPath, rErr)
						break
					} else {
						parsedCfg, present, pErr := mergerules.ParseConfig(dir, existingData)
						if pErr != nil {
							continue
						}
						if present && parsedCfg != nil && parsedCfg.MergeOnSubmit != nil {
							continue
						}
						if present {
							// Existing config.yaml already has a merge section without merge_on_submit; skip rewriting arbitrary YAML structure.
							continue
						}
						if upgraded, changed, uErr := gitslicecfg.MigrateBasicConfigV1ToV2(existingData); uErr == nil && changed {
							existingData = upgraded
							accountConfigV2Files++
						}
						nextData = appendUnifiedMergeOnSubmitTrue(existingData)
					}
					blobID, contentHash, bErr := storeDirectFileBlob(ctx, deps.Blobs, deps.Objects, nextData)
					if bErr != nil {
						accountFailed = fmt.Errorf("store config.yaml blob for %s: %w", unifiedPath, bErr)
						break
					}
					edits = append(edits, storage.DirectFileEdit{
						Op:          "upsert",
						Path:        unifiedPath,
						BlobID:      blobID,
						ContentHash: contentHash,
						Size:        int64(len(nextData)),
						Mode:        0o100644,
					})
					plannedConfigPaths[unifiedPath] = struct{}{}
					accountMergeFiles++
				}
				if accountFailed != nil {
					break
				}
			}
		}

		// Automatically upgrade basic version: 1 .gitslice/config.yaml files
		// (containing only v1/v2-compatible sections like owners/merge/schemas
		// without legacy checks/automations) to version: 2 in place.
		if accountFailed == nil {
			sortedDirs := make([]string, 0, len(candidateConfigDirs))
			for dir := range candidateConfigDirs {
				sortedDirs = append(sortedDirs, dir)
			}
			sort.Strings(sortedDirs)
			for _, dir := range sortedDirs {
				unifiedPath := strings.TrimSuffix(dir, "/") + "/" + gitslicecfg.UnifiedConfigPath
				if _, dup := plannedConfigPaths[unifiedPath]; dup {
					continue
				}
				existingData, rErr := reader.ReadFile(ctx, rootTreeID, unifiedPath)
				if errors.Is(rErr, storage.ErrNotFound) {
					continue
				}
				if rErr != nil {
					accountFailed = fmt.Errorf("read %s: %w", unifiedPath, rErr)
					break
				}
				upgraded, changed, mErr := gitslicecfg.MigrateBasicConfigV1ToV2(existingData)
				if mErr != nil || !changed {
					continue
				}
				blobID, contentHash, bErr := storeDirectFileBlob(ctx, deps.Blobs, deps.Objects, upgraded)
				if bErr != nil {
					accountFailed = fmt.Errorf("store upgraded config.yaml blob for %s: %w", unifiedPath, bErr)
					break
				}
				edits = append(edits, storage.DirectFileEdit{
					Op:          "upsert",
					Path:        unifiedPath,
					BlobID:      blobID,
					ContentHash: contentHash,
					Size:        int64(len(upgraded)),
					Mode:        0o100644,
				})
				plannedConfigPaths[unifiedPath] = struct{}{}
				accountConfigV2Files++
			}
		}

		if accountFailed != nil {
			slog.WarnContext(ctx, "slice manifest migration skipped account", "account", account, "error", accountFailed)
			accountErrs = append(accountErrs, accountFailed)
			continue
		}
		if len(edits) == 0 {
			continue
		}
		commitMsg := fmt.Sprintf("Migrate %s slice settings to .gitslice/ config files", account)
		if accountManifests == 0 && accountMergeFiles == 0 && accountConfigV2Files > 0 {
			commitMsg = fmt.Sprintf("Migrate %s .gitslice/config.yaml files from version 1 to version 2", account)
		}
		if _, err := committer.CommitEditsOnRef(ctx, targetRef, "system", edits, commitMsg); err != nil {
			err = fmt.Errorf("commit migrated manifests for %s on %s: %w", account, targetRef, err)
			slog.WarnContext(ctx, "slice manifest migration commit failed", "account", account, "ref", targetRef, "error", err)
			accountErrs = append(accountErrs, err)
			continue
		}
		summary.AccountsMigrated++
		summary.ManifestsWritten += accountManifests
		summary.MergeFilesUpdated += accountMergeFiles
		summary.ConfigV2FilesMigrated += accountConfigV2Files
		summary.CommittedRefs = append(summary.CommittedRefs, targetRef)
	}

	return summary, errors.Join(accountErrs...)
}

func appendUnifiedMergeOnSubmitTrue(existing []byte) []byte {
	text := string(existing)
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return []byte(text + "merge:\n  merge_on_submit: true\n")
}

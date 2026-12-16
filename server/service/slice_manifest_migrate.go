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
	AccountsScanned   int      `json:"accounts_scanned"`
	AccountsMigrated  int      `json:"accounts_migrated"`
	ManifestsWritten  int      `json:"manifests_written"`
	MergeFilesUpdated int      `json:"merge_files_updated"`
	SlicesSkipped     int      `json:"slices_skipped"`
	CommittedRefs     []string `json:"committed_refs,omitempty"`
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
	}, fmt.Sprintf("Rename slice manifest %s:%s -> %s", account, oldSlug, renamed.GetRef().GetSlice()))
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
	}, fmt.Sprintf("Remove slice manifest for deleted slice %s:%s", slice.GetRef().GetAccount(), slice.GetRef().GetSlice()))
	if err != nil {
		slog.WarnContext(ctx, "delete slice manifest failed", "path", manifestPath, "error", err)
	}
}

// MigrateAllSliceManifests materializes /<account>/.gitslice/slices/<slice>.yaml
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
		if refErr != nil || strings.TrimSpace(targetRef) == "" {
			targetRef = storage.DefaultTargetRef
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
		plannedMergePaths := make(map[string]struct{})
		accountManifests := 0
		accountMergeFiles := 0
		var accountFailed error

		for _, sl := range byAccount[account] {
			manifestPath := slicemanifest.ManifestPath(account, sl.GetRef().GetSlice())
			if _, getErr := deps.Repository.GetFileAtTree(ctx, rootTreeID, manifestPath); getErr == nil {
				summary.SlicesSkipped++
			} else if errors.Is(getErr, storage.ErrNotFound) {
				data, mErr := slicemanifest.Marshal(manifestFromSliceAndMirror(sl, mirrorsBySliceID[sl.GetId()]))
				if mErr != nil {
					accountFailed = fmt.Errorf("marshal manifest for %s:%s: %w", account, sl.GetRef().GetSlice(), mErr)
					break
				}
				blobID, contentHash, bErr := storeDirectFileBlob(ctx, deps.Blobs, deps.Objects, data)
				if bErr != nil {
					accountFailed = fmt.Errorf("store manifest blob for %s:%s: %w", account, sl.GetRef().GetSlice(), bErr)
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

			// Propagate legacy merge_on_submit: true into <folder>/.gitslice/merge.yaml
			// unless <folder>/.gitslice/config.yaml already declares merge.merge_on_submit.
			if sl.GetMergeOnSubmit() {
				for _, dir := range sl.GetDefinition().GetIncludedPaths() {
					unifiedPath := strings.TrimSuffix(dir, "/") + "/" + gitslicecfg.UnifiedConfigPath
					if unifiedData, uErr := reader.ReadFile(ctx, rootTreeID, unifiedPath); uErr == nil {
						if parsedCfg, present, pErr := mergerules.ParseConfig(dir, unifiedData); pErr == nil && present && parsedCfg != nil && parsedCfg.MergeOnSubmit != nil {
							continue
						}
					} else if !errors.Is(uErr, storage.ErrNotFound) {
						accountFailed = fmt.Errorf("read %s: %w", unifiedPath, uErr)
						break
					}
					mergePath := strings.TrimSuffix(dir, "/") + "/" + mergerules.ConfigName
					if _, dup := plannedMergePaths[mergePath]; dup {
						continue
					}
					existingData, rErr := reader.ReadFile(ctx, rootTreeID, mergePath)
					var nextData []byte
					if errors.Is(rErr, storage.ErrNotFound) {
						nextData = []byte("version: 1\nmerge_on_submit: true\n")
					} else if rErr != nil {
						accountFailed = fmt.Errorf("read %s: %w", mergePath, rErr)
						break
					} else {
						parsed, pErr := mergerules.Parse(dir, existingData)
						if pErr != nil || parsed.MergeOnSubmit != nil {
							continue
						}
						nextData = injectMergeOnSubmitTrue(existingData)
					}
					blobID, contentHash, bErr := storeDirectFileBlob(ctx, deps.Blobs, deps.Objects, nextData)
					if bErr != nil {
						accountFailed = fmt.Errorf("store merge.yaml blob for %s: %w", mergePath, bErr)
						break
					}
					edits = append(edits, storage.DirectFileEdit{
						Op:          "upsert",
						Path:        mergePath,
						BlobID:      blobID,
						ContentHash: contentHash,
						Size:        int64(len(nextData)),
						Mode:        0o100644,
					})
					plannedMergePaths[mergePath] = struct{}{}
					accountMergeFiles++
				}
				if accountFailed != nil {
					break
				}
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
		if _, err := committer.CommitEditsOnRef(ctx, targetRef, "system", edits, fmt.Sprintf("Migrate %s slice settings to .gitslice/ config files", account)); err != nil {
			err = fmt.Errorf("commit migrated manifests for %s on %s: %w", account, targetRef, err)
			slog.WarnContext(ctx, "slice manifest migration commit failed", "account", account, "ref", targetRef, "error", err)
			accountErrs = append(accountErrs, err)
			continue
		}
		summary.AccountsMigrated++
		summary.ManifestsWritten += accountManifests
		summary.MergeFilesUpdated += accountMergeFiles
		summary.CommittedRefs = append(summary.CommittedRefs, targetRef)
	}

	return summary, errors.Join(accountErrs...)
}

func injectMergeOnSubmitTrue(existing []byte) []byte {
	text := string(existing)
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines)+1)
	inserted := false
	for _, line := range lines {
		out = append(out, line)
		if !inserted && strings.HasPrefix(strings.TrimSpace(line), "version:") {
			out = append(out, "merge_on_submit: true")
			inserted = true
		}
	}
	if !inserted {
		out = append([]string{"merge_on_submit: true"}, out...)
	}
	joined := strings.Join(out, "\n")
	if !strings.HasSuffix(joined, "\n") {
		joined += "\n"
	}
	return []byte(joined)
}

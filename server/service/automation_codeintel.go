package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strings"

	"gitslice.io/gitslice/codeintel"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/automations"
	servicecodeintel "gitslice.io/gitslice/server/service/codeintel"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var codeIntelArtifactPattern = regexp.MustCompile(`^codeintel(-[a-zA-Z0-9._-]+)?\.scip(\.gz)?$`)

// isCodeIntelArtifactName reports whether an uploaded automation artifact uses
// the reserved SCIP code intelligence naming convention (codeintel.scip,
// codeintel.scip.gz, or codeintel-<label>.scip[.gz]).
func isCodeIntelArtifactName(name string) bool {
	return codeIntelArtifactPattern.MatchString(strings.TrimSpace(name))
}

type runCodeIntelOptions struct {
	Slice          string
	CommitID       string
	PathPrefix     string
	IndexerName    string
	IndexerVersion string
	BaseIndexID    string
	BaseCommitID   string
	DeletedPaths   []string
	Overlay        bool
	RootTreeID     string
}

type runCodeIntelEventPayload struct {
	Slice *struct {
		Account  string `json:"account"`
		Name     string `json:"name"`
		FullName string `json:"full_name"`
	} `json:"slice"`
	Definition *struct {
		ChangesetID string `json:"changeset_id"`
		PatchsetID  string `json:"patchset_id"`
	} `json:"definition"`
}

type resolvedRunCodeIntelScope struct {
	runFolder  string
	slice      *corev1.Slice
	pathPrefix string
	allowPath  func(canonicalPath string) bool
}

// ServeCodeIntelHTTP handles GET/POST/PUT /automation-codeintel for active
// automation runs, authenticated strictly by Authorization: Bearer <run_token>.
// GET returns the latest matching packed SCIP index (so incremental indexers
// can diff from its commit_id and base_index_id); POST/PUT ingests either a
// full SCIP payload or an incremental delta (base_index_id / base_commit_id +
// optional delete_path). This allows Gitslice automations to manage SCIP code
// intelligence with zero user-configured API tokens or folder secrets.
func (s *AutomationRunService) ServeCodeIntelHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost && r.Method != http.MethodPut {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	token, ok := strings.CutPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ")
	if !ok || strings.TrimSpace(token) == "" {
		http.Error(w, "missing bearer run token", http.StatusUnauthorized)
		return
	}
	call, err := s.call(r.Context(), strings.TrimSpace(token))
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	if s.CodeIntel == nil {
		http.Error(w, "code intelligence storage is not enabled on this server", http.StatusServiceUnavailable)
		return
	}

	q := r.URL.Query()
	opts := runCodeIntelOptions{
		Slice:          q.Get("slice"),
		CommitID:       q.Get("commit_id"),
		PathPrefix:     q.Get("path_prefix"),
		IndexerName:    q.Get("indexer"),
		IndexerVersion: q.Get("indexer_version"),
		BaseIndexID:    q.Get("base_index_id"),
		BaseCommitID:   q.Get("base_commit_id"),
		DeletedPaths:   cleanDeletePathParams(q["delete_path"]),
		Overlay:        parseBoolQueryParam(q.Get("overlay")),
		RootTreeID:     q.Get("root_tree_id"),
	}

	if r.Method == http.MethodGet {
		latest, diff, err := s.latestRunCodeIntel(r.Context(), call, opts)
		if err != nil {
			writeArchiveError(w, err)
			return
		}
		var indexPayload any
		if latest != nil && latest.Index != nil {
			m := runCodeIntelResponseJSON(latest.Index)
			if latest.PathPrefix != "" {
				m["path_prefix"] = latest.PathPrefix
			}
			indexPayload = m
		}
		resp := map[string]any{"index": indexPayload}
		if diff != nil {
			resp["diff"] = diff
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
		return
	}

	data, err := io.ReadAll(io.LimitReader(r.Body, codeintel.MaxCompressedUploadBytes+1))
	if err != nil {
		http.Error(w, "read SCIP body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if int64(len(data)) > codeintel.MaxCompressedUploadBytes {
		http.Error(w, fmt.Sprintf("SCIP payload exceeds %d MiB limit", codeintel.MaxCompressedUploadBytes>>20), http.StatusRequestEntityTooLarge)
		return
	}

	if opts.Overlay {
		overlayInfo, err := s.ingestRunCodeIntelOverlay(r.Context(), call, data, opts)
		if err != nil {
			writeArchiveError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(runCodeIntelOverlayResponseJSON(overlayInfo))
		return
	}

	idx, err := s.ingestRunCodeIntel(r.Context(), call, data, opts)
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(runCodeIntelResponseJSON(idx))
}

func parseBoolQueryParam(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

func cleanDeletePathParams(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func runCodeIntelResponseJSON(idx *corev1.CodeIntelIndex) map[string]any {
	if idx == nil {
		return nil
	}
	sliceStr := ""
	if idx.GetSlice() != nil {
		sliceStr = idx.GetSlice().GetAccount() + "/" + idx.GetSlice().GetSlice()
	}
	return map[string]any{
		"id":               idx.GetId(),
		"slice":            sliceStr,
		"commit_id":        idx.GetCommitId(),
		"indexer_name":     idx.GetIndexerName(),
		"indexer_version":  idx.GetIndexerVersion(),
		"document_count":   idx.GetDocumentCount(),
		"symbol_count":     idx.GetSymbolCount(),
		"occurrence_count": idx.GetOccurrenceCount(),
		"size_bytes":       idx.GetSizeBytes(),
		"uploaded_by":      idx.GetUploadedBySubjectId(),
		"created_at":       idx.GetCreatedAt(),
	}
}

func runCodeIntelOverlayResponseJSON(info *servicecodeintel.OverlayInfo) map[string]any {
	if info == nil {
		return nil
	}
	return map[string]any{
		"overlay":          true,
		"slice_id":         info.SliceID,
		"root_tree_id":     info.RootTreeID,
		"base_index_id":    info.BaseIndexID,
		"base_commit_id":   info.BaseCommitID,
		"indexer_name":     info.IndexerName,
		"indexer_version":  info.IndexerVersion,
		"path_prefix":      info.PathPrefix,
		"document_count":   info.DocumentCount,
		"symbol_count":     info.SymbolCount,
		"occurrence_count": info.OccurrenceCount,
		"size_bytes":       info.SizeBytes,
	}
}

func (s *AutomationRunService) resolveRunCodeIntelScope(
	ctx context.Context,
	call *runCall,
	opts runCodeIntelOptions,
) (*resolvedRunCodeIntelScope, error) {
	if s.CodeIntel == nil {
		return nil, status.Error(codes.Unavailable, "code intelligence storage is not enabled on this server")
	}
	if s.Slices == nil {
		return nil, status.Error(codes.Unavailable, "slice store is not configured")
	}
	run := call.run
	runFolder, err := paths.CanonicalPrefix(run.Folder)
	if err != nil || runFolder == "" || runFolder == "/" {
		return nil, status.Errorf(codes.FailedPrecondition, "automation run %s has invalid folder %q", run.ID, run.Folder)
	}

	var ev runCodeIntelEventPayload
	if len(run.Payload) > 0 {
		_ = json.Unmarshal(run.Payload, &ev)
	}

	// 1. Reject unlanded --from-changeset definitions unless triggered by an account admin.
	if (ev.Definition != nil && strings.TrimSpace(ev.Definition.ChangesetID) != "") || strings.TrimSpace(call.spec.DefinitionTree) != "" {
		if err := s.requireRunAdmin(ctx, run); err != nil {
			return nil, status.Error(codes.PermissionDenied, "code intelligence upload from an unlanded changeset definition requires an account admin")
		}
	}

	// 2. Resolve and strictly scope the target slice to (run.Account, runFolder).
	requestedSlice := strings.TrimSpace(opts.Slice)
	if requestedSlice == "" && call.spec.Inputs != nil {
		requestedSlice = strings.TrimSpace(call.spec.Inputs["slice"])
	}
	slice, err := s.resolveRunCodeIntelSlice(ctx, run, runFolder, requestedSlice, &ev)
	if err != nil {
		return nil, err
	}

	// 3. Reject untrusted external-draft runs that have not been CI-approved.
	if err := s.verifyRunCodeIntelTrust(ctx, run, slice); err != nil {
		return nil, err
	}

	// 4. Resolve path_prefix cleanly (explicit override > input > derived workdir/folder subpath).
	pathPrefix, err := resolveRunCodeIntelPathPrefix(runFolder, slice, opts.PathPrefix, call.spec.Inputs)
	if err != nil {
		return nil, err
	}

	// 5. Enforce per-document containment inside BOTH the target slice AND runFolder
	// so a subfolder automation can never read or poison sibling directories in a broader slice.
	allowPath := func(canonicalPath string) bool {
		return ensureRepositoryPathInSlice(slice, canonicalPath) == nil && pathWithinFolder(canonicalPath, runFolder)
	}

	return &resolvedRunCodeIntelScope{
		runFolder:  runFolder,
		slice:      slice,
		pathPrefix: pathPrefix,
		allowPath:  allowPath,
	}, nil
}

const (
	maxCodeIntelDiffPaths   = 2000
	maxEarlyCutoffDiffFiles = 200
	maxEarlyCutoffFileBytes = 2 << 20 // 2 MiB per file cap for API surface fingerprinting
	earlyCutoffReadWorkers  = 16
)

type runCodeIntelDiff struct {
	BaseCommitID string   `json:"base_commit_id"`
	HeadCommitID string   `json:"head_commit_id"`
	ChangedPaths []string `json:"changed_paths"`
	DeletedPaths []string `json:"deleted_paths"`
	// Pointer slices distinguish "server performed early-cutoff classification
	// (always serialized as a JSON array, even when empty: [])" from
	// "unclassified/truncated diff (omitted)".
	APIChangedPaths   *[]string `json:"api_changed_paths,omitempty"`
	APIUnchangedPaths *[]string `json:"api_unchanged_paths,omitempty"`
	Truncated         bool      `json:"truncated,omitempty"`
}

func (s *AutomationRunService) resolveRunCodeIntelCommitID(ctx context.Context, run *storage.AutomationRun, slice *corev1.Slice) string {
	commitID := strings.TrimSpace(run.CommitID)
	if commitID == "" {
		commitID = strings.TrimSpace(run.DefinitionCommitID)
	}
	if commitID == "" && s.Repository != nil {
		targetRef, rerr := resolveSliceTargetRef(ctx, s.Auth, slice, "")
		if rerr == nil && targetRef != "" {
			if ref, gerr := s.Repository.GetRef(ctx, targetRef); gerr == nil && ref != nil {
				commitID = strings.TrimSpace(ref.GetCommitId())
			}
		}
	}
	return commitID
}

func (s *AutomationRunService) resolveRunCodeIntelRootTreeID(ctx context.Context, run *storage.AutomationRun, slice *corev1.Slice) (string, error) {
	if run == nil {
		return "", status.Error(codes.FailedPrecondition, "automation run is required")
	}
	if csID := strings.TrimSpace(run.ChangesetID); csID != "" && s.Changesets != nil {
		cs, err := s.Changesets.Get(ctx, csID)
		if err != nil {
			return "", grpcError(err)
		}
		if cs != nil {
			targetPS := strings.TrimSpace(run.PatchsetID)
			if targetPS == "" {
				targetPS = strings.TrimSpace(cs.GetCurrentPatchsetId())
			}
			var matched *corev1.Patchset
			for _, ps := range cs.GetPatchsets() {
				if ps == nil {
					continue
				}
				if targetPS != "" && ps.GetId() == targetPS {
					matched = ps
					break
				}
				if targetPS == "" {
					matched = ps
				}
			}
			if targetPS != "" && matched == nil {
				return "", status.Errorf(codes.FailedPrecondition, "patchset %s not found on changeset %s", targetPS, csID)
			}
			if matched != nil {
				if treeID := strings.TrimSpace(matched.GetResultTreeId()); treeID != "" {
					return treeID, nil
				}
			}
		}
	}

	commitID := s.resolveRunCodeIntelCommitID(ctx, run, slice)
	if commitID == "" || s.Repository == nil {
		return "", status.Error(codes.FailedPrecondition, "automation run has no root_tree_id to attach code intelligence overlay to")
	}
	rootTreeID, err := s.Repository.RootTreeForCommit(ctx, commitID)
	if err != nil {
		return "", grpcError(err)
	}
	rootTreeID = strings.TrimSpace(rootTreeID)
	if rootTreeID == "" {
		return "", status.Errorf(codes.FailedPrecondition, "commit %s has no root_tree_id", commitID)
	}
	return rootTreeID, nil
}

func (s *AutomationRunService) computeRunCodeIntelDiff(
	ctx context.Context,
	scope *resolvedRunCodeIntelScope,
	baseCommitID, headCommitID string,
) *runCodeIntelDiff {
	baseCommitID = strings.TrimSpace(baseCommitID)
	headCommitID = strings.TrimSpace(headCommitID)
	if s.Repository == nil || scope == nil || baseCommitID == "" || headCommitID == "" {
		return nil
	}
	if baseCommitID == headCommitID {
		return &runCodeIntelDiff{
			BaseCommitID: baseCommitID,
			HeadCommitID: headCommitID,
			ChangedPaths: []string{},
			DeletedPaths: []string{},
		}
	}
	newTree, err := s.Repository.RootTreeForCommit(ctx, headCommitID)
	if err != nil || strings.TrimSpace(newTree) == "" {
		return nil
	}
	return s.computeRunCodeIntelDiffToTree(ctx, scope, baseCommitID, headCommitID, newTree)
}

func (s *AutomationRunService) computeRunCodeIntelDiffToTree(
	ctx context.Context,
	scope *resolvedRunCodeIntelScope,
	baseCommitID, headCommitID, newTree string,
) *runCodeIntelDiff {
	baseCommitID = strings.TrimSpace(baseCommitID)
	headCommitID = strings.TrimSpace(headCommitID)
	newTree = strings.TrimSpace(newTree)
	if s.Repository == nil || scope == nil || baseCommitID == "" || newTree == "" {
		return nil
	}
	oldTree, err := s.Repository.RootTreeForCommit(ctx, baseCommitID)
	if err != nil || strings.TrimSpace(oldTree) == "" {
		return nil
	}
	if oldTree == newTree {
		return &runCodeIntelDiff{
			BaseCommitID: baseCommitID,
			HeadCommitID: headCommitID,
			ChangedPaths: []string{},
			DeletedPaths: []string{},
		}
	}
	changedEntries, removedPaths, err := s.Repository.DiffTreeAtTree(ctx, oldTree, newTree, scope.runFolder)
	if err != nil {
		return nil
	}

	folderPrefix := strings.TrimRight(scope.runFolder, "/") + "/"
	toRelative := func(canonical string) (string, bool) {
		if !scope.allowPath(canonical) {
			return "", false
		}
		rel, ok := strings.CutPrefix(canonical, folderPrefix)
		if !ok || rel == "" {
			return "", false
		}
		return rel, true
	}

	diff := &runCodeIntelDiff{
		BaseCommitID: baseCommitID,
		HeadCommitID: headCommitID,
		ChangedPaths: []string{},
		DeletedPaths: []string{},
	}
	changedByRel := make(map[string]storage.TreeEntry, len(changedEntries))
	for _, entry := range changedEntries {
		if entry.Kind == "directory" {
			continue
		}
		rel, ok := toRelative(entry.Path)
		if !ok {
			continue
		}
		if _, dup := changedByRel[rel]; dup {
			continue
		}
		if len(diff.ChangedPaths) >= maxCodeIntelDiffPaths {
			diff.Truncated = true
			break
		}
		changedByRel[rel] = entry
		diff.ChangedPaths = append(diff.ChangedPaths, rel)
	}

	deletedSeen := make(map[string]struct{}, len(removedPaths))
	addDeleted := func(canonical string) {
		if diff.Truncated {
			return
		}
		rel, ok := toRelative(canonical)
		if !ok {
			return
		}
		if _, dup := deletedSeen[rel]; dup {
			return
		}
		if len(diff.DeletedPaths) >= maxCodeIntelDiffPaths {
			diff.Truncated = true
			return
		}
		deletedSeen[rel] = struct{}{}
		diff.DeletedPaths = append(diff.DeletedPaths, rel)
	}
	for _, removed := range removedPaths {
		if diff.Truncated {
			break
		}
		entry, gerr := s.Repository.GetEntryAtTree(ctx, oldTree, removed)
		if gerr == nil && entry != nil && entry.Kind == "directory" {
			children, lerr := s.Repository.ListTreeAtTree(ctx, oldTree, removed)
			if lerr != nil {
				diff.Truncated = true
				break
			}
			for _, child := range children {
				if child.Kind == "directory" {
					continue
				}
				addDeleted(child.Path)
			}
			continue
		}
		addDeleted(removed)
	}

	sort.Strings(diff.ChangedPaths)
	sort.Strings(diff.DeletedPaths)

	if !diff.Truncated && len(diff.ChangedPaths) > 0 && len(diff.ChangedPaths) <= maxEarlyCutoffDiffFiles && s.Tree.Objects != nil {
		apiChanged, apiUnchanged := s.classifyRunCodeIntelDiff(ctx, oldTree, diff.ChangedPaths, changedByRel)
		diff.APIChangedPaths = apiChanged
		diff.APIUnchangedPaths = apiUnchanged
	}
	return diff
}

func (s *AutomationRunService) readBoundedBlob(ctx context.Context, contentHash string, maxBytes int64) ([]byte, bool) {
	contentHash = strings.TrimSpace(contentHash)
	if contentHash == "" || s.Tree.Objects == nil {
		return nil, false
	}
	rc, err := s.Tree.Objects.Get(ctx, objectstore.BlobKey(contentHash), 0, maxBytes+1)
	if err != nil {
		return nil, false
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		return nil, false
	}
	return data, true
}

func (s *AutomationRunService) classifyRunCodeIntelDiff(
	ctx context.Context,
	oldTree string,
	changedPaths []string,
	changedByRel map[string]storage.TreeEntry,
) (*[]string, *[]string) {
	type blobPair struct {
		oldBytes []byte
		hasOld   bool
		newBytes []byte
		hasNew   bool
	}
	pairs := make([]blobPair, len(changedPaths))
	idxByRel := make(map[string]int, len(changedPaths))
	for i, rel := range changedPaths {
		idxByRel[rel] = i
	}

	var group errgroup.Group
	group.SetLimit(earlyCutoffReadWorkers)
	for i, rel := range changedPaths {
		i, rel := i, rel
		newEntry, ok := changedByRel[rel]
		if !ok || strings.TrimSpace(newEntry.ContentHash) == "" || newEntry.Size > maxEarlyCutoffFileBytes {
			continue
		}
		group.Go(func() error {
			oldEntry, err := s.Repository.GetFileAtTree(ctx, oldTree, newEntry.Path)
			if err != nil || oldEntry == nil || strings.TrimSpace(oldEntry.ContentHash) == "" || oldEntry.Size > maxEarlyCutoffFileBytes {
				return nil
			}
			if oldEntry.ContentHash == newEntry.ContentHash {
				pairs[i] = blobPair{
					oldBytes: []byte{},
					hasOld:   true,
					newBytes: []byte{},
					hasNew:   true,
				}
				return nil
			}
			oldBytes, okOld := s.readBoundedBlob(ctx, oldEntry.ContentHash, maxEarlyCutoffFileBytes)
			if !okOld {
				return nil
			}
			newBytes, okNew := s.readBoundedBlob(ctx, newEntry.ContentHash, maxEarlyCutoffFileBytes)
			if !okNew {
				return nil
			}
			pairs[i] = blobPair{
				oldBytes: oldBytes,
				hasOld:   true,
				newBytes: newBytes,
				hasNew:   true,
			}
			return nil
		})
	}
	_ = group.Wait()

	classified := codeintel.ClassifyChangedFiles(
		changedPaths,
		func(rel string) ([]byte, bool) {
			idx, ok := idxByRel[rel]
			if !ok || !pairs[idx].hasOld {
				return nil, false
			}
			return pairs[idx].oldBytes, true
		},
		func(rel string) ([]byte, bool) {
			idx, ok := idxByRel[rel]
			if !ok || !pairs[idx].hasNew {
				return nil, false
			}
			return pairs[idx].newBytes, true
		},
	)
	apiChanged := classified.APIChangedPaths
	if apiChanged == nil {
		apiChanged = []string{}
	}
	apiUnchanged := classified.APIUnchangedPaths
	if apiUnchanged == nil {
		apiUnchanged = []string{}
	}
	return &apiChanged, &apiUnchanged
}

func (s *AutomationRunService) latestRunCodeIntel(
	ctx context.Context,
	call *runCall,
	opts runCodeIntelOptions,
) (*CodeIntelLatestIndex, *runCodeIntelDiff, error) {
	scope, err := s.resolveRunCodeIntelScope(ctx, call, opts)
	if err != nil {
		return nil, nil, err
	}
	latest, err := s.CodeIntel.LatestSCIPIndex(
		ctx,
		scope.slice,
		strings.TrimSpace(opts.IndexerName),
		scope.pathPrefix,
		scope.allowPath,
	)
	if err != nil || latest == nil || latest.Index == nil {
		return latest, nil, err
	}
	headCommitID := s.resolveRunCodeIntelCommitID(ctx, call.run, scope.slice)
	if opts.Overlay && strings.TrimSpace(call.run.ChangesetID) != "" {
		if targetTree, terr := s.resolveRunCodeIntelRootTreeID(ctx, call.run, scope.slice); terr == nil && targetTree != "" {
			diff := s.computeRunCodeIntelDiffToTree(ctx, scope, latest.Index.GetCommitId(), headCommitID, targetTree)
			return latest, diff, nil
		}
	}
	diff := s.computeRunCodeIntelDiff(ctx, scope, latest.Index.GetCommitId(), headCommitID)
	return latest, diff, nil
}

// ingestRunCodeIntel validates run-scoped security boundaries (run token,
// trusted definition/draft CI approval, same-account folder-overlapping slice,
// run commit binding, and per-document folder containment) and compiles/stores
// the full or delta SCIP index through CodeIntelService.
func (s *AutomationRunService) ingestRunCodeIntel(
	ctx context.Context,
	call *runCall,
	scipData []byte,
	opts runCodeIntelOptions,
) (*corev1.CodeIntelIndex, error) {
	scope, err := s.resolveRunCodeIntelScope(ctx, call, opts)
	if err != nil {
		return nil, err
	}
	run := call.run
	slice := scope.slice

	// Bind commit_id strictly to the run's authoritative commit (never accept
	// an arbitrary caller-supplied commit_id).
	commitID := s.resolveRunCodeIntelCommitID(ctx, run, slice)
	if commitID == "" {
		return nil, status.Error(codes.FailedPrecondition, "automation run has no commit_id to attach code intelligence to")
	}
	if reqCommit := strings.TrimSpace(opts.CommitID); reqCommit != "" && reqCommit != commitID {
		return nil, status.Errorf(codes.PermissionDenied, "run token for commit %s cannot upload code intelligence for commit %s", commitID, reqCommit)
	}

	indexerName := strings.TrimSpace(opts.IndexerName)
	indexerVersion := strings.TrimSpace(opts.IndexerVersion)

	if strings.TrimSpace(opts.BaseIndexID) != "" || strings.TrimSpace(opts.BaseCommitID) != "" || len(opts.DeletedPaths) > 0 {
		return s.CodeIntel.IngestSCIPDelta(
			ctx,
			slice,
			commitID,
			scope.pathPrefix,
			indexerName,
			indexerVersion,
			scipData,
			CodeIntelDeltaOptions{
				BaseIndexID:  strings.TrimSpace(opts.BaseIndexID),
				BaseCommitID: strings.TrimSpace(opts.BaseCommitID),
				DeletedPaths: opts.DeletedPaths,
			},
			automations.ActorPrefix+run.ID,
			scope.allowPath,
		)
	}

	return s.CodeIntel.IngestSCIPIndex(
		ctx,
		slice,
		commitID,
		scope.pathPrefix,
		indexerName,
		indexerVersion,
		scipData,
		automations.ActorPrefix+run.ID,
		scope.allowPath,
	)
}

// ingestRunCodeIntelOverlay validates run-scoped security boundaries and binds
// a tree-scoped SCIP overlay strictly to the run's authoritative root tree
// (the draft changeset patchset's ResultTreeId, or the run commit's root tree
// when invoked outside a draft changeset).
func (s *AutomationRunService) ingestRunCodeIntelOverlay(
	ctx context.Context,
	call *runCall,
	scipData []byte,
	opts runCodeIntelOptions,
) (*servicecodeintel.OverlayInfo, error) {
	scope, err := s.resolveRunCodeIntelScope(ctx, call, opts)
	if err != nil {
		return nil, err
	}
	run := call.run
	slice := scope.slice

	commitID := s.resolveRunCodeIntelCommitID(ctx, run, slice)
	if reqCommit := strings.TrimSpace(opts.CommitID); reqCommit != "" && commitID != "" && reqCommit != commitID {
		return nil, status.Errorf(codes.PermissionDenied, "run token for commit %s cannot upload code intelligence for commit %s", commitID, reqCommit)
	}

	rootTreeID, err := s.resolveRunCodeIntelRootTreeID(ctx, run, slice)
	if err != nil {
		return nil, err
	}
	if reqTree := strings.TrimSpace(opts.RootTreeID); reqTree != "" && reqTree != rootTreeID {
		return nil, status.Errorf(codes.PermissionDenied, "run token for tree %s cannot upload code intelligence overlay for tree %s", rootTreeID, reqTree)
	}

	baseIndexID := strings.TrimSpace(opts.BaseIndexID)
	baseCommitID := strings.TrimSpace(opts.BaseCommitID)
	if baseIndexID == "" && baseCommitID == "" {
		baseCommitID = commitID
	}

	return s.CodeIntel.IngestSCIPOverlay(
		ctx,
		slice,
		scope.pathPrefix,
		strings.TrimSpace(opts.IndexerName),
		strings.TrimSpace(opts.IndexerVersion),
		scipData,
		servicecodeintel.OverlayIngestOptions{
			RootTreeID:   rootTreeID,
			BaseIndexID:  baseIndexID,
			BaseCommitID: baseCommitID,
			DeletedPaths: opts.DeletedPaths,
		},
		automations.ActorPrefix+run.ID,
		scope.allowPath,
	)
}

func (s *AutomationRunService) requireRunAdmin(ctx context.Context, run *storage.AutomationRun) error {
	if s.Auth == nil {
		return status.Error(codes.PermissionDenied, "auth store unavailable")
	}
	actor := strings.TrimSpace(run.TriggeredBy)
	if actor == "" {
		return status.Error(codes.PermissionDenied, "run has no triggering actor")
	}
	// Resolve username to subject ID when TriggeredBy stores a username.
	subjectID := actor
	if !strings.HasPrefix(subjectID, "user_") && !strings.HasPrefix(subjectID, "agent_") && !strings.HasPrefix(subjectID, "owner_") {
		if resolved, err := s.Auth.SubjectIDForUsername(ctx, actor); err == nil && strings.TrimSpace(resolved) != "" {
			subjectID = strings.TrimSpace(resolved)
		}
	}
	ok, err := canAuthorizeAccount(ctx, s.Auth, subjectID, run.Account, authz.ActionAdmin)
	if err != nil || !ok {
		return status.Error(codes.PermissionDenied, "account admin required")
	}
	return nil
}

func (s *AutomationRunService) verifyRunCodeIntelTrust(ctx context.Context, run *storage.AutomationRun, slice *corev1.Slice) error {
	if strings.TrimSpace(run.ChangesetID) == "" {
		return nil
	}
	if s.Changesets == nil {
		return status.Error(codes.PermissionDenied, "cannot verify draft changeset trust")
	}
	cs, err := s.Changesets.Get(ctx, run.ChangesetID)
	if err != nil {
		return status.Error(codes.PermissionDenied, "cannot verify draft changeset for code intelligence upload")
	}
	if cs.GetStatus() == "submitted" {
		return nil
	}
	if s.Auth == nil {
		return status.Error(codes.PermissionDenied, "untrusted draft changeset run is not authorized to upload code intelligence")
	}
	psAuthor := cs.GetAuthor()
	if run.PatchsetID != "" {
		for _, ps := range cs.GetPatchsets() {
			if ps.GetId() == run.PatchsetID && strings.TrimSpace(ps.GetAuthor()) != "" {
				psAuthor = ps.GetAuthor()
				break
			}
		}
	}
	allowed, aerr := authz.New(s.Auth).AllowsPublicSliceAutoCompute(ctx, psAuthor, cs.GetAuthor(), slice)
	if (aerr != nil || !allowed) && s.Checks != nil && run.PatchsetID != "" {
		if _, cerr := s.Checks.GetPatchsetCIAllowance(ctx, run.ChangesetID, run.PatchsetID); cerr == nil {
			allowed, aerr = true, nil
		}
	}
	if aerr != nil || !allowed {
		return status.Error(codes.PermissionDenied, "untrusted draft changeset run is not authorized to upload code intelligence")
	}
	return nil
}

func parseRunSliceRef(raw, defaultAccount string) (*corev1.SliceRef, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var acct, name string
	if i := strings.IndexAny(trimmed, ":/"); i >= 0 {
		acct = strings.TrimSpace(trimmed[:i])
		name = strings.TrimSpace(trimmed[i+1:])
	} else {
		acct = strings.TrimSpace(defaultAccount)
		name = trimmed
	}
	if acct == "" || name == "" || strings.ContainsAny(name, ":/\\") {
		return nil, status.Errorf(codes.InvalidArgument, "invalid slice reference %q (expected account/slice or account:slice)", raw)
	}
	return &corev1.SliceRef{Account: acct, Slice: name}, nil
}

func (s *AutomationRunService) resolveRunCodeIntelSlice(
	ctx context.Context,
	run *storage.AutomationRun,
	runFolder string,
	requestedSlice string,
	ev *runCodeIntelEventPayload,
) (*corev1.Slice, error) {
	if requestedSlice != "" {
		ref, err := parseRunSliceRef(requestedSlice, run.Account)
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(ref.GetAccount(), run.Account) {
			return nil, status.Errorf(codes.PermissionDenied, "automation in account %s cannot upload code intelligence to slice %s/%s", run.Account, ref.GetAccount(), ref.GetSlice())
		}
		slice, err := s.Slices.Resolve(ctx, ref)
		if err != nil {
			return nil, grpcError(err)
		}
		if !sliceOverlapsRunFolder(slice, runFolder) {
			return nil, status.Errorf(codes.PermissionDenied, "slice %s/%s does not overlap automation folder %s", slice.GetRef().GetAccount(), slice.GetRef().GetSlice(), model.FormatDepotPath(runFolder))
		}
		return slice, nil
	}

	// Next, check event.slice when present and strictly scoped to (run.Account, runFolder).
	if ev != nil && ev.Slice != nil {
		evRef := &corev1.SliceRef{
			Account: strings.TrimSpace(ev.Slice.Account),
			Slice:   strings.TrimSpace(ev.Slice.Name),
		}
		if (evRef.Account == "" || evRef.Slice == "") && strings.TrimSpace(ev.Slice.FullName) != "" {
			if parsed, perr := parseRunSliceRef(ev.Slice.FullName, run.Account); perr == nil && parsed != nil {
				evRef = parsed
			}
		}
		if evRef.Account != "" && evRef.Slice != "" && strings.EqualFold(evRef.Account, run.Account) {
			if slice, err := s.Slices.Resolve(ctx, evRef); err == nil && slice != nil && sliceOverlapsRunFolder(slice, runFolder) {
				return slice, nil
			}
		}
	}

	// Otherwise, automatically select the most-specific covering slice in run.Account for runFolder.
	covering, err := s.Slices.CoveringIDsByPath(ctx, []string{runFolder})
	if err != nil {
		return nil, grpcError(err)
	}
	var candidates []*corev1.Slice
	for _, sliceID := range covering[runFolder] {
		slice, err := s.Slices.Get(ctx, sliceID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			return nil, grpcError(err)
		}
		if slice == nil || !strings.EqualFold(slice.GetRef().GetAccount(), run.Account) {
			continue
		}
		if !sliceOverlapsRunFolder(slice, runFolder) {
			continue
		}
		candidates = append(candidates, slice)
	}
	if len(candidates) == 0 {
		return nil, status.Errorf(codes.NotFound, "no slice in account %s covers automation folder %s", run.Account, runFolder)
	}
	sort.Slice(candidates, func(i, j int) bool {
		si, sj := sliceFolderSpecificity(candidates[i], runFolder), sliceFolderSpecificity(candidates[j], runFolder)
		if si != sj {
			return si > sj
		}
		// Prefer non-home named slice when tied, then lexicographic slice name.
		iHome := strings.EqualFold(candidates[i].GetRef().GetSlice(), "home")
		jHome := strings.EqualFold(candidates[j].GetRef().GetSlice(), "home")
		if iHome != jHome {
			return !iHome
		}
		return candidates[i].GetRef().GetSlice() < candidates[j].GetRef().GetSlice()
	})
	return candidates[0], nil
}

func sliceFolderSpecificity(slice *corev1.Slice, runFolder string) int {
	if slice == nil || slice.GetDefinition() == nil {
		return 0
	}
	best := 0
	inc := slice.GetDefinition().GetIncludedPaths()
	for _, raw := range inc {
		clean, err := paths.CanonicalPrefix(raw)
		if err != nil {
			continue
		}
		if clean == runFolder {
			score := len(clean) + 10_000
			if len(inc) == 1 {
				score += 10_000
			}
			if score > best {
				best = score
			}
		} else if pathWithinFolder(runFolder, clean) {
			if len(clean) > best {
				best = len(clean)
			}
		}
	}
	return best
}

func sliceOverlapsRunFolder(slice *corev1.Slice, runFolder string) bool {
	if slice == nil || runFolder == "" {
		return false
	}
	if ensureRepositoryPathInSlice(slice, runFolder) == nil {
		return true
	}
	if slice.GetDefinition() == nil {
		return false
	}
	for _, raw := range slice.GetDefinition().GetIncludedPaths() {
		clean, err := paths.CanonicalPrefix(raw)
		if err != nil {
			continue
		}
		if pathWithinFolder(clean, runFolder) {
			return true
		}
	}
	return false
}

func pathWithinFolder(candidate, folder string) bool {
	c := path.Clean("/" + strings.TrimPrefix(strings.TrimSpace(candidate), "/"))
	f := path.Clean("/" + strings.TrimPrefix(strings.TrimSpace(folder), "/"))
	if f == "/" {
		return true
	}
	return c == f || strings.HasPrefix(c, f+"/")
}

func resolveRunCodeIntelPathPrefix(runFolder string, slice *corev1.Slice, explicit string, inputs map[string]string) (string, error) {
	prefix := strings.TrimSpace(explicit)
	if prefix == "" && inputs != nil {
		prefix = strings.TrimSpace(inputs["path_prefix"])
	}
	if prefix != "" {
		cleaned := strings.ReplaceAll(prefix, "\\", "/")
		for _, seg := range strings.Split(cleaned, "/") {
			if seg == ".." {
				return "", status.Errorf(codes.InvalidArgument, "path_prefix %q must not contain ..", prefix)
			}
		}
		if strings.HasPrefix(cleaned, "/") {
			canon, err := paths.CanonicalPrefix(cleaned)
			if err != nil {
				return "", status.Errorf(codes.InvalidArgument, "invalid path_prefix %q: %v", prefix, err)
			}
			if !pathWithinFolder(canon, runFolder) {
				return "", status.Errorf(codes.PermissionDenied, "path_prefix %q escapes automation folder %s", prefix, runFolder)
			}
			return canon, nil
		}
		// If the caller supplied a slice-relative path_prefix (e.g. path_prefix: "crates"
		// from runFolder "/org/repo/crates" targeting slice "/org/repo"), recognize it
		// directly when it stays strictly within runFolder so we don't double it into
		// "/org/repo/crates/crates".
		if slice != nil && slice.GetDefinition() != nil {
			for _, raw := range slice.GetDefinition().GetIncludedPaths() {
				incRoot, err := paths.CanonicalPrefix(raw)
				if err != nil {
					continue
				}
				candidate := path.Clean(path.Join(incRoot, cleaned))
				if pathWithinFolder(candidate, runFolder) {
					return candidate, nil
				}
			}
		}
		// Otherwise resolve relative path_prefix against runFolder so sub-folder
		// automations targeting a broader parent slice map cleanly into canonical
		// repository paths without escaping runFolder.
		joined := path.Clean(path.Join(runFolder, cleaned))
		if !pathWithinFolder(joined, runFolder) {
			return "", status.Errorf(codes.PermissionDenied, "path_prefix %q escapes automation folder %s", prefix, runFolder)
		}
		return joined, nil
	}

	// Derive effective base directory when workdir is a subdirectory or runFolder
	// sits deeper than the target slice's included root.
	effectiveBase := runFolder
	if inputs != nil {
		wd := strings.TrimSpace(inputs["workdir"])
		if wd != "" && wd != "." {
			cleaned := strings.ReplaceAll(wd, "\\", "/")
			if strings.HasPrefix(cleaned, "/") {
				return "", status.Errorf(codes.InvalidArgument, "workdir %q must be relative", wd)
			}
			for _, seg := range strings.Split(cleaned, "/") {
				if seg == ".." {
					return "", status.Errorf(codes.InvalidArgument, "workdir %q must not contain ..", wd)
				}
			}
			joined := path.Clean(path.Join(runFolder, cleaned))
			if !pathWithinFolder(joined, runFolder) {
				return "", status.Errorf(codes.PermissionDenied, "workdir %q escapes automation folder %s", wd, runFolder)
			}
			effectiveBase = joined
		}
	}

	// If effectiveBase exactly matches one of the slice's included roots, return ""
	// so NormalizeDocumentPath accepts both slice-relative and root-relative SCIP paths.
	if slice != nil && slice.GetDefinition() != nil {
		for _, raw := range slice.GetDefinition().GetIncludedPaths() {
			if clean, err := paths.CanonicalPrefix(raw); err == nil && clean == effectiveBase {
				return "", nil
			}
		}
	}
	return effectiveBase, nil
}

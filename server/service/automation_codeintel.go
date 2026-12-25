package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"gitslice.io/gitslice/codeintel"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/automations"
	servicecodeintel "gitslice.io/gitslice/server/service/codeintel"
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

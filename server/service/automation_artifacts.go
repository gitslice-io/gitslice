package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	maxAutomationArtifactBytes = 256 << 20 // 256 MiB
	maxArtifactsPerRun         = 20
	automationArtifactTTL      = 30 * 24 * time.Hour
)

var artifactNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

func automationArtifactObjectKey(sha256Hex string) string {
	return storage.AutomationArtifactObjectKey(sha256Hex)
}

func rootRunIDFor(run *storage.AutomationRun) string {
	if run.ParentRunID != "" {
		return run.ParentRunID
	}
	return run.ID
}

// ServeArtifactsHTTP handles PUT/GET /automation-artifacts/{name} and
// GET /automation-artifacts for active automation runs, authenticated strictly
// by Authorization: Bearer <run_token>.
func (s *AutomationRunService) ServeArtifactsHTTP(w http.ResponseWriter, r *http.Request) {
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
	if s.Tree.Objects == nil {
		http.Error(w, "object storage is not configured", http.StatusServiceUnavailable)
		return
	}

	name := strings.TrimPrefix(r.URL.Path, "/automation-artifacts")
	name = strings.TrimPrefix(name, "/")
	if strings.Contains(name, "/") {
		http.Error(w, "invalid artifact name", http.StatusBadRequest)
		return
	}

	switch {
	case r.Method == http.MethodGet && name == "":
		s.handleListArtifacts(w, r, call)
	case r.Method == http.MethodPut && name != "":
		s.handleUploadArtifact(w, r, call, name)
	case r.Method == http.MethodGet && name != "":
		s.handleDownloadArtifact(w, r, call, name)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func runArtifactSliceScope(run *storage.AutomationRun, spec automations.RunSpec) (sliceID, scopeHash string, bound bool) {
	if run == nil {
		return "", "", false
	}
	sliceID = strings.TrimSpace(run.TargetSliceID)
	if sliceID == "" && spec.SliceBinding != nil {
		sliceID = strings.TrimSpace(spec.SliceBinding.TriggerSliceID)
	}
	if sliceID == "" {
		return "", "", false
	}
	return sliceID, runCheckoutScopeHash(run, spec), true
}

func (s *AutomationRunService) resolveArtifactRootRunID(r *http.Request, call *runCall) (string, error) {
	requestedRunID := strings.TrimSpace(r.URL.Query().Get("run_id"))
	if requestedRunID == "" {
		return rootRunIDFor(call.run), nil
	}
	target, err := s.Automations.GetAutomationRun(r.Context(), requestedRunID)
	if err != nil {
		return "", grpcError(err)
	}
	if rootRunIDFor(target) == rootRunIDFor(call.run) {
		return rootRunIDFor(target), nil
	}
	if target.Account != call.run.Account || target.Folder != call.run.Folder {
		return "", status.Errorf(codes.PermissionDenied, "run %s is outside %s", requestedRunID, model.FormatDepotPath(call.run.Folder))
	}
	if automations.IsPreviewRun(*call.run, call.spec) {
		return "", status.Errorf(codes.PermissionDenied, "preview runs cannot download artifacts from other runs")
	}
	var targetSpec automations.RunSpec
	if len(target.Spec) > 0 {
		_ = json.Unmarshal(target.Spec, &targetSpec)
	}
	if automations.IsPreviewRun(*target, targetSpec) {
		return "", status.Errorf(codes.PermissionDenied, "cannot download artifacts from preview run %s", requestedRunID)
	}
	if callerCS := strings.TrimSpace(call.run.ChangesetID); callerCS != "" && strings.TrimSpace(target.ChangesetID) != callerCS {
		return "", status.Errorf(codes.PermissionDenied, "changeset runs cannot download artifacts from other changesets or mainline runs")
	}
	callerSliceID, callerScopeHash, callerBound := runArtifactSliceScope(call.run, call.spec)
	targetSliceID, targetScopeHash, targetBound := runArtifactSliceScope(target, targetSpec)
	if callerBound || targetBound {
		if !callerBound || !targetBound || callerSliceID != targetSliceID || callerScopeHash != targetScopeHash {
			return "", status.Errorf(codes.PermissionDenied, "run %s has a different slice binding scope", requestedRunID)
		}
	}
	return rootRunIDFor(target), nil
}

func (s *AutomationRunService) handleListArtifacts(w http.ResponseWriter, r *http.Request, call *runCall) {
	rootID, err := s.resolveArtifactRootRunID(r, call)
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	items, err := s.Automations.ListAutomationArtifacts(r.Context(), rootID)
	if err != nil {
		writeArchiveError(w, grpcError(err))
		return
	}
	type artifactJSON struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		SHA256    string `json:"sha256"`
		SizeBytes int64  `json:"size_bytes"`
		RunID     string `json:"run_id"`
		RootRunID string `json:"root_run_id"`
		CreatedAt string `json:"created_at"`
		ExpiresAt string `json:"expires_at"`
	}
	out := make([]artifactJSON, 0, len(items))
	for _, a := range items {
		out = append(out, artifactJSON{
			ID:        a.ID,
			Name:      a.Name,
			SHA256:    a.SHA256,
			SizeBytes: a.SizeBytes,
			RunID:     a.RunID,
			RootRunID: a.RootRunID,
			CreatedAt: formatTime(a.CreatedAt),
			ExpiresAt: formatTime(a.ExpiresAt),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"artifacts": out})
}

func (s *AutomationRunService) handleUploadArtifact(w http.ResponseWriter, r *http.Request, call *runCall, name string) {
	if !artifactNamePattern.MatchString(name) {
		http.Error(w, "invalid artifact name (use letters, digits, ., _, - up to 128 chars)", http.StatusBadRequest)
		return
	}
	rootID := rootRunIDFor(call.run)
	existing, err := s.Automations.ListAutomationArtifacts(r.Context(), rootID)
	if err != nil {
		writeArchiveError(w, grpcError(err))
		return
	}
	replacing := false
	for _, item := range existing {
		if item.Name == name {
			replacing = true
			break
		}
	}
	if !replacing && len(existing) >= maxArtifactsPerRun {
		http.Error(w, fmt.Sprintf("at most %d artifacts per run are allowed", maxArtifactsPerRun), http.StatusRequestEntityTooLarge)
		return
	}

	data, err := io.ReadAll(io.LimitReader(r.Body, maxAutomationArtifactBytes+1))
	if err != nil {
		http.Error(w, "read artifact body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if int64(len(data)) > maxAutomationArtifactBytes {
		http.Error(w, fmt.Sprintf("artifact exceeds %d MiB limit", maxAutomationArtifactBytes>>20), http.StatusRequestEntityTooLarge)
		return
	}

	var ingestedCodeIntel *corev1.CodeIntelIndex
	if isCodeIntelArtifactName(name) && s.CodeIntel != nil {
		q := r.URL.Query()
		idx, ierr := s.ingestRunCodeIntel(r.Context(), call, data, runCodeIntelOptions{
			Slice:          q.Get("slice"),
			CommitID:       q.Get("commit_id"),
			PathPrefix:     q.Get("path_prefix"),
			IndexerName:    q.Get("indexer"),
			IndexerVersion: q.Get("indexer_version"),
		})
		if ierr != nil {
			writeArchiveError(w, ierr)
			return
		}
		ingestedCodeIntel = idx
	}

	sum := sha256.Sum256(data)
	sumHex := hex.EncodeToString(sum[:])
	if err := s.Tree.Objects.Put(r.Context(), storage.AutomationArtifactObjectKey(sumHex), bytes.NewReader(data)); err != nil {
		http.Error(w, "store artifact: "+err.Error(), http.StatusInternalServerError)
		return
	}
	saved, err := s.Automations.PutAutomationArtifact(r.Context(), storage.AutomationArtifact{
		Account:   call.run.Account,
		RunID:     call.run.ID,
		RootRunID: rootID,
		Folder:    call.run.Folder,
		Name:      name,
		SHA256:    sumHex,
		SizeBytes: int64(len(data)),
		ExpiresAt: time.Now().UTC().Add(automationArtifactTTL),
	})
	if err != nil {
		writeArchiveError(w, grpcError(err))
		return
	}
	resp := map[string]any{
		"id":          saved.ID,
		"name":        saved.Name,
		"sha256":      saved.SHA256,
		"size_bytes":  saved.SizeBytes,
		"run_id":      saved.RunID,
		"root_run_id": saved.RootRunID,
	}
	if ingestedCodeIntel != nil {
		resp["codeintel"] = runCodeIntelResponseJSON(ingestedCodeIntel)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *AutomationRunService) handleDownloadArtifact(w http.ResponseWriter, r *http.Request, call *runCall, name string) {
	if !artifactNamePattern.MatchString(name) {
		http.Error(w, "invalid artifact name", http.StatusBadRequest)
		return
	}
	rootID, err := s.resolveArtifactRootRunID(r, call)
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	meta, err := s.Automations.GetAutomationArtifact(r.Context(), rootID, name)
	if errors.Is(err, storage.ErrNotFound) {
		http.Error(w, fmt.Sprintf("artifact %q not found for run %s", name, rootID), http.StatusNotFound)
		return
	}
	if err != nil {
		writeArchiveError(w, grpcError(err))
		return
	}
	rc, err := s.Tree.Objects.Get(r.Context(), storage.AutomationArtifactObjectKey(meta.SHA256), 0, 0)
	if err != nil {
		writeArchiveError(w, grpcError(err))
		return
	}
	defer rc.Close()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Artifact-SHA256", meta.SHA256)
	w.Header().Set("Content-Length", strconv.FormatInt(meta.SizeBytes, 10))
	_, _ = io.Copy(w, rc)
}

package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func userArtifactDownloadURL(runID, name string) string {
	return "/v1/artifacts/" + url.PathEscape(runID) + "/" + url.PathEscape(name)
}

func (s *AutomationService) ListAutomationRunArtifacts(ctx context.Context, req *corev1.ListAutomationRunArtifactsRequest) (*corev1.ListAutomationRunArtifactsResponse, error) {
	if s.Automations == nil {
		return nil, status.Error(codes.Unavailable, "automations are not enabled on this server")
	}
	run, access, err := s.authorizeRun(ctx, req.GetRunId())
	if err != nil {
		return nil, err
	}
	if !access.ReadArtifacts {
		return nil, status.Error(codes.PermissionDenied, "access denied to automation run artifacts")
	}
	rootID := rootRunIDFor(run)
	items, err := s.Automations.ListAutomationArtifacts(ctx, rootID)
	if err != nil {
		return nil, grpcError(err)
	}
	out := &corev1.ListAutomationRunArtifactsResponse{}
	now := time.Now().UTC()
	for _, item := range items {
		if !item.ExpiresAt.IsZero() && now.After(item.ExpiresAt) {
			continue
		}
		out.Artifacts = append(out.Artifacts, &corev1.AutomationArtifact{
			Name:        item.Name,
			SizeBytes:   item.SizeBytes,
			Sha256:      item.SHA256,
			ContentType: "application/octet-stream",
			CreatedAt:   formatTime(item.CreatedAt),
			ExpiresAt:   formatTime(item.ExpiresAt),
			DownloadUrl: userArtifactDownloadURL(run.ID, item.Name),
		})
	}
	return out, nil
}

// ServeUserArtifactHTTP serves GET /v1/artifacts/{run_id}/{name} to users
// authorized to read the automation run.
func (s *AutomationService) ServeUserArtifactHTTP(w http.ResponseWriter, r *http.Request) {
	if s == nil || s.Automations == nil || s.Tree.Objects == nil {
		http.Error(w, "artifacts are not enabled on this server", http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/v1/artifacts/")
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		http.NotFound(w, r)
		return
	}
	runID, err := url.PathUnescape(parts[0])
	if err != nil {
		http.Error(w, "invalid run id", http.StatusBadRequest)
		return
	}
	name, err := url.PathUnescape(parts[1])
	if err != nil || !artifactNamePattern.MatchString(name) {
		http.Error(w, "invalid artifact name", http.StatusBadRequest)
		return
	}
	run, access, err := s.authorizeRun(r.Context(), runID)
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	if !access.ReadArtifacts {
		writeArchiveError(w, status.Error(codes.PermissionDenied, "access denied to automation run artifacts"))
		return
	}
	art, err := s.Automations.GetAutomationArtifact(r.Context(), rootRunIDFor(run), name)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "failed to load artifact", http.StatusInternalServerError)
		return
	}
	if !art.ExpiresAt.IsZero() && time.Now().UTC().After(art.ExpiresAt) {
		http.NotFound(w, r)
		return
	}
	rc, err := s.Tree.Objects.Get(r.Context(), automationArtifactObjectKey(art.SHA256), 0, 0)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(art.SizeBytes, 10))
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", art.Name))
	if art.SHA256 != "" {
		w.Header().Set("ETag", `"`+art.SHA256+`"`)
		w.Header().Set("X-Checksum-SHA256", art.SHA256)
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = io.Copy(w, rc)
	}
}

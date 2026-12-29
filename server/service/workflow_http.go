package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"gitslice.io/gitslice/codeintel"
	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	gspaths "gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	maxWorkflowArchiveFiles       = 20_000
	maxWorkflowArchiveBytes       = 256 << 20
	maxWorkflowManifestFiles      = 250_000
	maxWorkflowBlobBatchHashes    = 512
	maxWorkflowBlobBatchBytes     = 64 << 20
	maxWorkflowSingleBlobBytes    = 256 << 20
	maxWorkflowBlobReqBodyBytes   = 1 << 20
	maxCachedArchiveManifests     = 64
	cachedArchiveManifestTTL      = 30 * time.Minute
	archivePrefetch               = 32
	maxWorkflowArtifactBytes      = 256 << 20
	maxArtifactsPerRun            = 20
	workflowArtifactTTL           = 30 * 24 * time.Hour
	maxWorkflowCacheBytes         = 256 << 20
	workflowCacheTTL              = 14 * 24 * time.Hour
	maxWorkflowCacheFolderLen     = 191
	maxInboundWebhookBytes        = 2 << 20
	maxSchedulerTickBodyBytes     = 1 << 20
)

var (
	artifactNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	hashFilesExpr       = regexp.MustCompile(`\$\{\{\s*hashFiles\(([^)]+)\)\s*\}\}`)
)

type cachedArchiveManifest struct {
	rootTreeID        string
	checkoutScopeHash string
	byHash            map[string]storage.TreeEntry
	storedAt          time.Time
}

type archiveManifestEntry struct {
	Path        string `json:"path"`
	ContentHash string `json:"content_hash"`
	Mode        uint32 `json:"mode"`
	Size        int64  `json:"size"`
}

type archiveManifestResponse struct {
	Checkout          string                 `json:"checkout"`
	CheckoutLayout    string                 `json:"checkout_layout,omitempty"`
	CheckoutPrefixes  []string               `json:"checkout_prefixes,omitempty"`
	CheckoutScopeHash string                 `json:"checkout_scope_hash,omitempty"`
	PinnedCommitID    string                 `json:"pinned_commit_id,omitempty"`
	Entries           []archiveManifestEntry `json:"entries"`
}

type archiveBlobsRequest struct {
	Hashes []string `json:"hashes"`
}

type resolvedBashCache struct {
	Key                    string   `json:"key"`
	RestoreKeys            []string `json:"restore_keys,omitempty"`
	Paths                  []string `json:"paths"`
	Confidential           bool     `json:"confidential,omitempty"`
	ShareWithUntrustedRead bool     `json:"share_with_untrusted_read,omitempty"`
}

func workflowArtifactObjectKey(sha256Hex string) string {
	return "workflow-artifacts/" + strings.TrimSpace(sha256Hex)
}

func workflowCacheObjectKey(account, sha256Hex string) string {
	return "workflow-caches/" + strings.TrimSpace(account) + "/" + strings.TrimSpace(sha256Hex)
}

func stagedCodeIntelObjectKey(account, sha256Hex string) string {
	return "staged-codeintel/" + strings.TrimSpace(account) + "/" + strings.TrimSpace(sha256Hex)
}

func extractBearerToken(r *http.Request) (string, error) {
	token, ok := strings.CutPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ")
	if !ok || strings.TrimSpace(token) == "" {
		return "", status.Error(codes.Unauthenticated, "missing bearer run token")
	}
	return strings.TrimSpace(token), nil
}

func readAllBounded(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, status.Errorf(codes.ResourceExhausted, "payload exceeds %d byte limit", maxBytes)
	}
	return data, nil
}

func writeArchiveError(w http.ResponseWriter, err error) {
	st := status.Convert(err)
	code := http.StatusInternalServerError
	switch st.Code() {
	case codes.Unauthenticated:
		code = http.StatusUnauthorized
	case codes.PermissionDenied:
		code = http.StatusForbidden
	case codes.NotFound:
		code = http.StatusNotFound
	case codes.FailedPrecondition:
		code = http.StatusPreconditionFailed
	case codes.InvalidArgument:
		code = http.StatusBadRequest
	case codes.ResourceExhausted:
		code = http.StatusRequestEntityTooLarge
	case codes.Unavailable:
		code = http.StatusServiceUnavailable
	}
	http.Error(w, st.Message(), code)
}

// ServeRunsHTTP dispatches all /v1/runs/* HTTP runtime endpoints.
func (s *WorkflowRunService) ServeRunsHTTP(w http.ResponseWriter, r *http.Request) {
	sub := strings.TrimPrefix(r.URL.Path, "/v1/runs")
	switch {
	case sub == "/archive" || strings.HasPrefix(sub, "/archive/"):
		s.ServeArchiveHTTP(w, r)
	case sub == "/artifacts" || strings.HasPrefix(sub, "/artifacts/"):
		s.ServeArtifactsHTTP(w, r)
	case sub == "/cache" || strings.HasPrefix(sub, "/cache/"):
		s.ServeCacheHTTP(w, r)
	case sub == "/codeintel" || sub == "/codeintel/":
		s.ServeCodeIntelHTTP(w, r)
	case strings.HasPrefix(sub, "/callback/"):
		s.ServeCallbackHTTP(w, r)
	default:
		http.NotFound(w, r)
	}
}

// ServeArchiveHTTP handles /v1/runs/archive, /v1/runs/archive/manifest, and /v1/runs/archive/blobs.
func (s *WorkflowRunService) ServeArchiveHTTP(w http.ResponseWriter, r *http.Request) {
	sub := strings.TrimPrefix(r.URL.Path, "/v1/runs/archive")
	switch sub {
	case "", "/":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.serveArchiveTarball(w, r)
	case "/manifest":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.serveArchiveManifest(w, r)
	case "/blobs":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.serveArchiveBlobs(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *WorkflowRunService) authenticateArchiveRequest(r *http.Request) (*verifiedRunCall, *workflowspec.BashSpec, error) {
	rawTok, err := extractBearerToken(r)
	if err != nil {
		return nil, nil, err
	}
	call, err := s.verifyRunToken(r.Context(), rawTok, workflows.OpReadTree, "")
	if err != nil {
		return nil, nil, err
	}
	if s.Repository == nil || s.Tree.Objects == nil {
		return nil, nil, status.Error(codes.Unavailable, "tree storage is not configured")
	}
	bash := call.wf.Bash
	if bash == nil && !call.run.IsRoot {
		for _, st := range call.wf.Steps {
			if st.ID == call.run.StepKey && st.Bash != nil {
				bash = st.Bash
				break
			}
		}
	}
	if bash == nil {
		bash = &workflowspec.BashSpec{Checkout: "folder"}
	}
	return call, bash, nil
}

func (s *WorkflowRunService) resolveRunCheckoutRootTree(ctx context.Context, call *verifiedRunCall) (string, error) {
	// If bound to a patchset (check-producing run), check out the patchset result tree.
	if call.run.ChangesetID != "" && call.run.PatchsetID != "" && s.Changesets != nil {
		if cs, err := s.Changesets.Get(ctx, call.run.ChangesetID); err == nil && cs != nil {
			for _, ps := range cs.GetPatchsets() {
				if ps != nil && ps.GetId() == call.run.PatchsetID && strings.TrimSpace(ps.GetResultTreeId()) != "" {
					return ps.GetResultTreeId(), nil
				}
			}
		}
	}
	commitID := firstNonEmptyString(call.run.PinnedCommitID, call.run.CommitID, call.run.DefinitionCommitID)
	if commitID == "" {
		return "", status.Error(codes.FailedPrecondition, "workflow run has no pinned commit")
	}
	treeID, err := s.Repository.RootTreeForCommit(ctx, commitID)
	if err != nil {
		return "", grpcError(err)
	}
	return treeID, nil
}

func (s *WorkflowRunService) resolveRunArchiveEntries(ctx context.Context, call *verifiedRunCall, bash *workflowspec.BashSpec, maxFiles int, maxBytes int64) (string, []storage.TreeEntry, []string, error) {
	rootTreeID, err := s.resolveRunCheckoutRootTree(ctx, call)
	if err != nil {
		return "", nil, nil, err
	}
	var boundPrefixes []string
	if strings.TrimSpace(call.run.CheckoutPrefixesJSON) != "" {
		_ = json.Unmarshal([]byte(call.run.CheckoutPrefixesJSON), &boundPrefixes)
	}
	var basePrefixes, includePrefixes, excludes, authorizedScope []string
	accountRoot := "/" + strings.Trim(call.run.AccountID, "/")
	if len(boundPrefixes) > 0 {
		if bash.Checkout == "account" {
			return "", nil, nil, status.Error(codes.InvalidArgument, "checkout: account is not allowed for slice-bound workflows")
		}
		if err := validateSliceIncludePaths(call.run.AccountID, call.run.TargetSliceHandle, boundPrefixes, bash.Include); err != nil {
			return "", nil, nil, status.Error(codes.PermissionDenied, err.Error())
		}
		basePrefixes = boundPrefixes
		authorizedScope = boundPrefixes
		for _, raw := range bash.Include {
			t := strings.TrimSpace(raw)
			if t == "" {
				continue
			}
			if !strings.HasPrefix(t, "/") {
				t = path.Join(accountRoot, t)
			}
			if canon, cerr := gspaths.CanonicalPrefix(t); cerr == nil {
				includePrefixes = append(includePrefixes, canon)
			}
		}
	} else {
		if bash.Checkout == "account" {
			basePrefixes = []string{accountRoot}
		} else {
			basePrefixes = []string{call.run.Folder}
		}
		for _, raw := range bash.Include {
			t := strings.TrimSpace(raw)
			if t == "" {
				continue
			}
			if !strings.HasPrefix(t, "/") {
				t = path.Join(call.run.Folder, t)
			}
			canon, cerr := gspaths.CanonicalPrefix(t)
			if cerr != nil {
				return "", nil, nil, status.Errorf(codes.InvalidArgument, "include %q: %v", raw, cerr)
			}
			if !gspaths.Contains(accountRoot, canon) {
				return "", nil, nil, status.Errorf(codes.PermissionDenied, "include %q escapes account", raw)
			}
			includePrefixes = append(includePrefixes, canon)
		}
		authorizedScope = append(append([]string(nil), basePrefixes...), includePrefixes...)
	}
	for _, raw := range bash.Exclude {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		if !strings.HasPrefix(t, "/") {
			t = path.Join(call.run.Folder, t)
		}
		excludes = append(excludes, path.Clean(t))
	}

	entries, err := s.collectArchiveEntriesScoped(ctx, rootTreeID, basePrefixes, includePrefixes, excludes, authorizedScope, maxFiles, maxBytes)
	if err != nil {
		return "", nil, nil, err
	}
	return rootTreeID, entries, boundPrefixes, nil
}

func (s *WorkflowRunService) serveArchiveTarball(w http.ResponseWriter, r *http.Request) {
	call, bash, err := s.authenticateArchiveRequest(r)
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	if bash.Checkout == "none" {
		w.Header().Set("Content-Type", "application/gzip")
		gz := gzip.NewWriter(w)
		tw := tar.NewWriter(gz)
		_ = tw.Close()
		_ = gz.Close()
		return
	}
	_, entries, _, err := s.resolveRunArchiveEntries(r.Context(), call, bash, maxWorkflowArchiveFiles, maxWorkflowArchiveBytes)
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	accountPrefix := "/" + call.run.AccountID + "/"
	kept := entries[:0:0]
	for _, entry := range entries {
		rel := strings.TrimPrefix(entry.Path, accountPrefix)
		if rel == "" || rel == entry.Path || strings.HasPrefix(rel, "/") || strings.Contains(rel, "..") {
			continue
		}
		kept = append(kept, entry)
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	blobs, next := s.prefetchArchiveBlobs(ctx, kept)
	for i, entry := range kept {
		rel := strings.TrimPrefix(entry.Path, accountPrefix)
		blob := <-blobs[i]
		next()
		if blob.err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return
		}
		mode := int64(entry.Mode & 0o777)
		if mode == 0 {
			mode = 0o644
		}
		if err := tw.WriteHeader(&tar.Header{Name: rel, Mode: mode, Size: entry.Size}); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return
		}
		if _, err := io.CopyN(tw, bytes.NewReader(blob.data), entry.Size); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return
		}
	}
	_ = tw.Close()
	_ = gz.Close()
}

func (s *WorkflowRunService) serveArchiveManifest(w http.ResponseWriter, r *http.Request) {
	call, bash, err := s.authenticateArchiveRequest(r)
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	if bash.Checkout == "none" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(archiveManifestResponse{Checkout: "none", Entries: []archiveManifestEntry{}})
		return
	}
	rootTreeID, entries, boundPrefixes, err := s.resolveRunArchiveEntries(r.Context(), call, bash, maxWorkflowManifestFiles, 0)
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	accountPrefix := "/" + call.run.AccountID + "/"
	manifestEntries := make([]archiveManifestEntry, 0, len(entries))
	byHash := make(map[string]storage.TreeEntry, len(entries))
	for _, entry := range entries {
		rel := strings.TrimPrefix(entry.Path, accountPrefix)
		if rel == "" || rel == entry.Path || strings.HasPrefix(rel, "/") || strings.Contains(rel, "..") {
			continue
		}
		mode := entry.Mode & 0o777
		if mode == 0 {
			mode = 0o644
		}
		manifestEntries = append(manifestEntries, archiveManifestEntry{
			Path:        rel,
			ContentHash: entry.ContentHash,
			Mode:        mode,
			Size:        entry.Size,
		})
		if _, exists := byHash[entry.ContentHash]; !exists {
			byHash[entry.ContentHash] = entry
		}
	}
	s.cacheRunArchiveManifest(call.run.ID, rootTreeID, call.run.CheckoutScopeHash, byHash)
	resp := archiveManifestResponse{
		Checkout:          bash.Checkout,
		CheckoutScopeHash: call.run.CheckoutScopeHash,
		PinnedCommitID:    call.run.PinnedCommitID,
		Entries:           manifestEntries,
	}
	if len(boundPrefixes) > 0 {
		resp.CheckoutLayout = "account_relative"
		resp.CheckoutPrefixes = boundPrefixes
	}
	w.Header().Set("Content-Type", "application/json")
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		_ = json.NewEncoder(gz).Encode(resp)
		_ = gz.Close()
		return
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *WorkflowRunService) serveArchiveBlobs(w http.ResponseWriter, r *http.Request) {
	call, bash, err := s.authenticateArchiveRequest(r)
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	if bash.Checkout == "none" {
		http.Error(w, "checkout is disabled for this run", http.StatusBadRequest)
		return
	}
	var req archiveBlobsRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWorkflowBlobReqBodyBytes)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if len(req.Hashes) == 0 || len(req.Hashes) > maxWorkflowBlobBatchHashes {
		http.Error(w, "invalid hashes count", http.StatusBadRequest)
		return
	}
	rootTreeID, err := s.resolveRunCheckoutRootTree(r.Context(), call)
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	allowed, ok := s.getCachedRunArchiveManifest(call.run.ID, rootTreeID, call.run.CheckoutScopeHash)
	if !ok {
		_, entries, _, err := s.resolveRunArchiveEntries(r.Context(), call, bash, maxWorkflowManifestFiles, 0)
		if err != nil {
			writeArchiveError(w, err)
			return
		}
		accountPrefix := "/" + call.run.AccountID + "/"
		allowed = make(map[string]storage.TreeEntry, len(entries))
		for _, entry := range entries {
			rel := strings.TrimPrefix(entry.Path, accountPrefix)
			if rel == "" || rel == entry.Path || strings.HasPrefix(rel, "/") || strings.Contains(rel, "..") {
				continue
			}
			if _, exists := allowed[entry.ContentHash]; !exists {
				allowed[entry.ContentHash] = entry
			}
		}
		s.cacheRunArchiveManifest(call.run.ID, rootTreeID, call.run.CheckoutScopeHash, allowed)
	}
	seen := make(map[string]struct{}, len(req.Hashes))
	selected := make([]storage.TreeEntry, 0, len(req.Hashes))
	var batchBytes int64
	for _, rawHash := range req.Hashes {
		h := strings.TrimSpace(rawHash)
		if h == "" {
			continue
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		entry, exists := allowed[h]
		if !exists {
			http.Error(w, fmt.Sprintf("blob %q is not in checkout scope", h), http.StatusForbidden)
			return
		}
		if entry.Size < 0 || entry.Size > maxWorkflowSingleBlobBytes {
			http.Error(w, "blob exceeds single-file limit", http.StatusRequestEntityTooLarge)
			return
		}
		if len(selected) > 0 && batchBytes+entry.Size > maxWorkflowBlobBatchBytes {
			http.Error(w, "blob batch exceeds size limit", http.StatusRequestEntityTooLarge)
			return
		}
		batchBytes += entry.Size
		selected = append(selected, entry)
	}

	w.Header().Set("Content-Type", "application/gzip")
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	blobs, next := s.prefetchArchiveBlobs(ctx, selected)
	for i, entry := range selected {
		blob := <-blobs[i]
		next()
		if blob.err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return
		}
		if err := tw.WriteHeader(&tar.Header{Name: entry.ContentHash, Mode: 0o644, Size: entry.Size}); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return
		}
		if _, err := io.CopyN(tw, bytes.NewReader(blob.data), entry.Size); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return
		}
	}
	_ = tw.Close()
	_ = gz.Close()
}

type archiveBlob struct {
	data []byte
	err  error
}

func (s *WorkflowRunService) prefetchArchiveBlobs(ctx context.Context, entries []storage.TreeEntry) ([]chan archiveBlob, func()) {
	blobs := make([]chan archiveBlob, len(entries))
	for i := range blobs {
		blobs[i] = make(chan archiveBlob, 1)
	}
	credits := make(chan struct{}, archivePrefetch)
	for range archivePrefetch {
		credits <- struct{}{}
	}
	go func() {
		for i, entry := range entries {
			select {
			case <-credits:
			case <-ctx.Done():
				for ; i < len(entries); i++ {
					blobs[i] <- archiveBlob{err: ctx.Err()}
				}
				return
			}
			go func(i int, entry storage.TreeEntry) {
				blobs[i] <- s.readArchiveBlob(ctx, entry)
			}(i, entry)
		}
	}()
	return blobs, func() {
		select {
		case credits <- struct{}{}:
		default:
		}
	}
}

func (s *WorkflowRunService) readArchiveBlob(ctx context.Context, entry storage.TreeEntry) archiveBlob {
	rc, err := s.Tree.Objects.Get(ctx, objectstore.BlobKey(entry.ContentHash), 0, 0)
	if err != nil {
		return archiveBlob{err: err}
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, entry.Size+1))
	if err != nil {
		return archiveBlob{err: err}
	}
	if int64(len(data)) != entry.Size {
		return archiveBlob{err: fmt.Errorf("blob size mismatch for %s", entry.Path)}
	}
	return archiveBlob{data: data}
}

func (s *WorkflowRunService) collectArchiveEntriesScoped(ctx context.Context, rootTreeID string, basePrefixes, includePrefixes, excludes, authorizedScope []string, maxFiles int, maxBytes int64) ([]storage.TreeEntry, error) {
	seen := map[string]storage.TreeEntry{}
	var totalBytes int64
	isExcluded := func(p string) bool {
		for _, ex := range excludes {
			if strings.ContainsAny(ex, "*?[{") {
				if ok, _ := doublestar.Match(ex, p); ok {
					return true
				}
				if ok, _ := doublestar.Match(ex+"/**", p); ok {
					return true
				}
				continue
			}
			if gspaths.Contains(ex, p) {
				return true
			}
		}
		return false
	}
	addPrefix := func(prefix string, applyExcludes bool) error {
		if applyExcludes && isExcluded(prefix) {
			return nil
		}
		list, err := s.Repository.ListTreeAtTree(ctx, rootTreeID, prefix)
		if errors.Is(err, storage.ErrNotFound) {
			entry, gerr := s.Repository.GetEntryAtTree(ctx, rootTreeID, prefix)
			if errors.Is(gerr, storage.ErrNotFound) {
				return nil
			}
			if gerr != nil {
				return grpcError(gerr)
			}
			list = []storage.TreeEntry{*entry}
		} else if err != nil {
			return grpcError(err)
		}
		for _, entry := range list {
			if entry.Kind == "tree" || entry.Kind == "dir" || entry.Kind == "directory" || entry.ContentHash == "" {
				continue
			}
			if strings.Contains(entry.Path, "..") || (len(authorizedScope) > 0 && !pathWithinPrefixes(entry.Path, authorizedScope)) {
				continue
			}
			if applyExcludes && isExcluded(entry.Path) {
				continue
			}
			if _, exists := seen[entry.Path]; exists {
				continue
			}
			if maxFiles > 0 && len(seen) >= maxFiles {
				return status.Errorf(codes.ResourceExhausted, "checkout exceeds %d files", maxFiles)
			}
			if entry.Size < 0 || (maxBytes > 0 && totalBytes+entry.Size > maxBytes) {
				return status.Errorf(codes.ResourceExhausted, "checkout exceeds %d MiB", maxBytes>>20)
			}
			totalBytes += entry.Size
			seen[entry.Path] = entry
		}
		return nil
	}
	for _, p := range basePrefixes {
		if err := addPrefix(p, true); err != nil {
			return nil, err
		}
	}
	for _, p := range includePrefixes {
		if err := addPrefix(p, false); err != nil {
			return nil, err
		}
	}
	out := make([]storage.TreeEntry, 0, len(seen))
	for _, entry := range seen {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (s *WorkflowRunService) cacheRunArchiveManifest(runID, rootTreeID, scopeHash string, byHash map[string]storage.TreeEntry) {
	now := time.Now()
	s.archiveManifestMu.Lock()
	defer s.archiveManifestMu.Unlock()
	if s.archiveManifests == nil {
		s.archiveManifests = map[string]cachedArchiveManifest{}
	}
	for id, item := range s.archiveManifests {
		if now.Sub(item.storedAt) > cachedArchiveManifestTTL {
			delete(s.archiveManifests, id)
		}
	}
	if len(s.archiveManifests) >= maxCachedArchiveManifests {
		var oldestID string
		var oldest time.Time
		for id, item := range s.archiveManifests {
			if oldestID == "" || item.storedAt.Before(oldest) {
				oldestID = id
				oldest = item.storedAt
			}
		}
		delete(s.archiveManifests, oldestID)
	}
	s.archiveManifests[runID] = cachedArchiveManifest{
		rootTreeID:        rootTreeID,
		checkoutScopeHash: scopeHash,
		byHash:            byHash,
		storedAt:          now,
	}
}

func (s *WorkflowRunService) getCachedRunArchiveManifest(runID, rootTreeID, scopeHash string) (map[string]storage.TreeEntry, bool) {
	s.archiveManifestMu.Lock()
	defer s.archiveManifestMu.Unlock()
	item, ok := s.archiveManifests[runID]
	if !ok || item.rootTreeID != rootTreeID || item.checkoutScopeHash != scopeHash || time.Since(item.storedAt) > cachedArchiveManifestTTL {
		return nil, false
	}
	return item.byHash, true
}

// ServeArtifactsHTTP handles PUT/GET /v1/runs/artifacts/{name} and GET /v1/runs/artifacts.
// Artifacts are staged with state="staged" and promoted atomically ONLY on fenced FinishRun(success).
func (s *WorkflowRunService) ServeArtifactsHTTP(w http.ResponseWriter, r *http.Request) {
	rawTok, err := extractBearerToken(r)
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	op := workflows.OpStageArtifact
	if r.Method == http.MethodGet {
		op = workflows.OpReadTree
	}
	call, err := s.verifyRunToken(r.Context(), rawTok, op, "")
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	if s.Tree.Objects == nil {
		http.Error(w, "object storage is not configured", http.StatusServiceUnavailable)
		return
	}
	name := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/v1/runs/artifacts"), "/")
	if strings.Contains(name, "/") {
		http.Error(w, "invalid artifact name", http.StatusBadRequest)
		return
	}
	switch {
	case r.Method == http.MethodGet && name == "":
		items, lerr := s.Workflows.ListRunArtifacts(r.Context(), call.run.ID, call.run.Attempt, false)
		if lerr != nil {
			writeArchiveError(w, grpcError(lerr))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"artifacts": items})
	case r.Method == http.MethodPut && name != "":
		if !artifactNamePattern.MatchString(name) {
			http.Error(w, "invalid artifact name", http.StatusBadRequest)
			return
		}
		data, rerr := readAllBounded(r.Body, maxWorkflowArtifactBytes)
		if rerr != nil {
			writeArchiveError(w, rerr)
			return
		}
		sum := sha256.Sum256(data)
		sumHex := hex.EncodeToString(sum[:])
		if err := s.Tree.Objects.Put(r.Context(), workflowArtifactObjectKey(sumHex), bytes.NewReader(data)); err != nil {
			http.Error(w, "store artifact: "+err.Error(), http.StatusInternalServerError)
			return
		}
		artID, _ := objectid.RandomID("wart")
		confidential := len(call.wf.Secrets) > 0 || len(call.wf.Reveal) > 0
		art := storage.WorkflowArtifactRecord{
			ID:           artID,
			AccountID:    call.run.AccountID,
			RunID:        call.run.ID,
			RootRunID:    firstNonEmptyString(call.run.RootRunID, call.run.ID),
			Attempt:      call.run.Attempt,
			Folder:       call.run.Folder,
			Name:         name,
			SHA256:       sumHex,
			SizeBytes:    int64(len(data)),
			Confidential: confidential,
			State:        "staged",
			CreatedAt:    time.Now().UTC(),
			ExpiresAt:    time.Now().UTC().Add(workflowArtifactTTL),
		}
		if err := s.Workflows.StageArtifact(r.Context(), art, call.claims.ExecutionEpoch); err != nil {
			writeArchiveError(w, grpcError(err))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":           art.ID,
			"name":         art.Name,
			"sha256":       art.SHA256,
			"size_bytes":   art.SizeBytes,
			"confidential": art.Confidential,
			"state":        art.State,
		})
	case r.Method == http.MethodGet && name != "":
		art, gerr := s.Workflows.GetRunArtifact(r.Context(), call.run.ID, call.run.Attempt, name)
		if gerr != nil {
			writeArchiveError(w, grpcError(gerr))
			return
		}
		rc, oerr := s.Tree.Objects.Get(r.Context(), workflowArtifactObjectKey(art.SHA256), 0, 0)
		if oerr != nil {
			writeArchiveError(w, grpcError(oerr))
			return
		}
		defer rc.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("X-Artifact-SHA256", art.SHA256)
		w.Header().Set("Content-Length", strconv.FormatInt(art.SizeBytes, 10))
		_, _ = io.Copy(w, rc)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// ServeCacheHTTP handles GET /v1/runs/cache/plan, GET /v1/runs/cache, and PUT /v1/runs/cache
// with strict confidentiality-tier and trust-level enforcement (H18, H27).
func (s *WorkflowRunService) ServeCacheHTTP(w http.ResponseWriter, r *http.Request) {
	rawTok, err := extractBearerToken(r)
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	sub := strings.TrimPrefix(r.URL.Path, "/v1/runs/cache")
	op := workflows.OpReadCache
	if r.Method == http.MethodPut {
		op = workflows.OpWriteCache
	}
	call, err := s.verifyRunToken(r.Context(), rawTok, op, "")
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	if s.Tree.Objects == nil {
		http.Error(w, "object storage is not configured", http.StatusServiceUnavailable)
		return
	}
	arch := firstNonEmptyString(strings.TrimSpace(r.URL.Query().Get("arch")), "linux/amd64")
	switch {
	case r.Method == http.MethodGet && sub == "/plan":
		var out []resolvedBashCache
		if call.wf.Bash != nil {
			for _, c := range call.wf.Bash.Caches {
				out = append(out, resolvedBashCache{
					Key:                    c.Key,
					RestoreKeys:            append([]string(nil), c.RestoreKeys...),
					Paths:                  append([]string(nil), c.Paths...),
					Confidential:           len(call.wf.Secrets) > 0 || len(call.wf.Reveal) > 0,
					ShareWithUntrustedRead: c.ShareWithUntrustedRead,
				})
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"caches": out})
	case r.Method == http.MethodGet && (sub == "" || sub == "/"):
		key := strings.TrimSpace(r.URL.Query().Get("key"))
		if key == "" || len(key) > workflowspec.MaxCacheKeyLen || strings.Contains(key, "..") {
			http.Error(w, "invalid cache key", http.StatusBadRequest)
			return
		}
		meta, gerr := s.Workflows.GetWorkflowCache(r.Context(), call.run.AccountID, call.run.Folder, key, arch)
		if errors.Is(gerr, storage.ErrNotFound) {
			http.Error(w, "cache miss", http.StatusNotFound)
			return
		}
		if gerr != nil {
			writeArchiveError(w, grpcError(gerr))
			return
		}
		if call.claims.TrustLevel != "trusted" && (meta.Confidential || !meta.ShareWithUntrustedRead) {
			http.Error(w, "cache miss", http.StatusNotFound)
			return
		}
		rc, oerr := s.Tree.Objects.Get(r.Context(), workflowCacheObjectKey(call.run.AccountID, meta.SHA256), 0, 0)
		if oerr != nil {
			writeArchiveError(w, grpcError(oerr))
			return
		}
		defer rc.Close()
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("X-Cache-Hit", "exact")
		w.Header().Set("X-Cache-Key", meta.CacheKey)
		w.Header().Set("Content-Length", strconv.FormatInt(meta.SizeBytes, 10))
		_, _ = io.Copy(w, rc)
	case r.Method == http.MethodPut && (sub == "" || sub == "/"):
		if call.claims.IsPreview || call.claims.TrustLevel != "trusted" {
			http.Error(w, "untrusted or preview runs cannot write workflow caches", http.StatusForbidden)
			return
		}
		key := strings.TrimSpace(r.URL.Query().Get("key"))
		if key == "" || len(key) > workflowspec.MaxCacheKeyLen || strings.Contains(key, "..") {
			http.Error(w, "invalid cache key", http.StatusBadRequest)
			return
		}
		data, rerr := readAllBounded(r.Body, maxWorkflowCacheBytes)
		if rerr != nil {
			writeArchiveError(w, rerr)
			return
		}
		sum := sha256.Sum256(data)
		sumHex := hex.EncodeToString(sum[:])
		if err := s.Tree.Objects.Put(r.Context(), workflowCacheObjectKey(call.run.AccountID, sumHex), bytes.NewReader(data)); err != nil {
			http.Error(w, "store cache: "+err.Error(), http.StatusInternalServerError)
			return
		}
		confidential := len(call.wf.Secrets) > 0 || len(call.wf.Reveal) > 0
		shareUntrusted := false
		if call.wf.Bash != nil {
			for _, c := range call.wf.Bash.Caches {
				if c.Key == key && c.ShareWithUntrustedRead && !confidential {
					shareUntrusted = true
				}
			}
		}
		if err := s.Workflows.UpsertWorkflowCache(r.Context(), storage.WorkflowCacheRecord{
			AccountID:              call.run.AccountID,
			Folder:                 call.run.Folder,
			CacheKey:               key,
			RuntimeArch:            arch,
			SHA256:                 sumHex,
			SizeBytes:              int64(len(data)),
			Confidential:           confidential,
			ShareWithUntrustedRead: shareUntrusted,
			UpdatedAt:              time.Now().UTC(),
			ExpiresAt:              time.Now().UTC().Add(workflowCacheTTL),
		}); err != nil {
			writeArchiveError(w, grpcError(err))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"key": key, "sha256": sumHex, "size_bytes": len(data)})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// ServeCodeIntelHTTP handles GET/POST/PUT /v1/runs/codeintel.
// Uploads are staged privately in staged_codeintel_uploads and promoted ONLY on fenced FinishRun(success) (H28).
func (s *WorkflowRunService) ServeCodeIntelHTTP(w http.ResponseWriter, r *http.Request) {
	rawTok, err := extractBearerToken(r)
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	op := workflows.OpStageCodeIntel
	if r.Method == http.MethodGet {
		op = workflows.OpReadTree
	}
	call, err := s.verifyRunToken(r.Context(), rawTok, op, "")
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	if s.CodeIntel == nil || s.Slices == nil || s.Tree.Objects == nil {
		http.Error(w, "code intelligence is not configured", http.StatusServiceUnavailable)
		return
	}
	sliceID := call.run.TargetSliceID
	if qSlice := strings.TrimSpace(r.URL.Query().Get("slice")); qSlice != "" {
		acct, slug, ok := strings.Cut(qSlice, "/")
		if !ok {
			acct, slug = call.run.AccountID, qSlice
		}
		if !strings.EqualFold(acct, call.run.AccountID) {
			http.Error(w, "cross-account slice forbidden", http.StatusForbidden)
			return
		}
		if sl, serr := s.Slices.Resolve(r.Context(), &corev1.SliceRef{Account: acct, Slice: slug}); serr == nil && sl != nil {
			sliceID = sl.GetId()
		}
	}
	if sliceID == "" {
		if covering, cerr := s.Slices.CoveringIDsByPath(r.Context(), []string{call.run.Folder}); cerr == nil && len(covering[call.run.Folder]) > 0 {
			sliceID = covering[call.run.Folder][0]
		}
	}
	if sliceID == "" {
		http.Error(w, "unable to resolve target slice for codeintel", http.StatusNotFound)
		return
	}
	if r.Method == http.MethodGet {
		sl, serr := s.Slices.Get(r.Context(), sliceID)
		if serr != nil {
			writeArchiveError(w, grpcError(serr))
			return
		}
		allowPath := func(canonicalPath string) bool {
			return ensureRepositoryPathInSlice(sl, canonicalPath) == nil && pathWithinFolder(canonicalPath, call.run.Folder)
		}
		latest, lerr := s.CodeIntel.LatestSCIPIndex(r.Context(), sl, strings.TrimSpace(r.URL.Query().Get("indexer")), strings.TrimSpace(r.URL.Query().Get("path_prefix")), allowPath)
		if lerr != nil {
			writeArchiveError(w, lerr)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"index": latest})
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	data, rerr := readAllBounded(r.Body, codeintel.MaxCompressedUploadBytes)
	if rerr != nil {
		writeArchiveError(w, rerr)
		return
	}
	sum := sha256.Sum256(data)
	objKey := stagedCodeIntelObjectKey(call.run.AccountID, hex.EncodeToString(sum[:]))
	if err := s.Tree.Objects.Put(r.Context(), objKey, bytes.NewReader(data)); err != nil {
		http.Error(w, "store staged codeintel: "+err.Error(), http.StatusInternalServerError)
		return
	}
	recID, _ := objectid.RandomID("sci")
	rec := storage.StagedCodeIntelRecord{
		ID:             recID,
		RunID:          call.run.ID,
		ExecutionEpoch: call.claims.ExecutionEpoch,
		SliceID:        sliceID,
		CommitID:       firstNonEmptyString(call.run.CommitID, call.run.PinnedCommitID, call.run.DefinitionCommitID),
		PathPrefix:     strings.TrimSpace(r.URL.Query().Get("path_prefix")),
		Indexer:        strings.TrimSpace(r.URL.Query().Get("indexer")),
		ObjectKey:      objKey,
		State:          "staged",
		CreatedAt:      time.Now().UTC(),
	}
	if err := s.Workflows.StageCodeIntel(r.Context(), rec); err != nil {
		writeArchiveError(w, grpcError(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"staged_id": rec.ID, "state": "staged", "commit_id": rec.CommitID})
}

// ServeCallbackHTTP handles POST /v1/runs/callback/{run_id}/{token}.
func (s *WorkflowRunService) ServeCallbackHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/v1/runs/callback/")
	runID, rawToken, ok := strings.Cut(trimmed, "/")
	if !ok || strings.TrimSpace(runID) == "" || strings.TrimSpace(rawToken) == "" {
		http.NotFound(w, r)
		return
	}
	run, err := s.Workflows.GetRun(r.Context(), strings.TrimSpace(runID))
	if err != nil {
		writeArchiveError(w, grpcError(err))
		return
	}
	if run.Phase != "waiting" || run.WaitingReason != "external_callback" {
		http.Error(w, "run is not waiting for callback", http.StatusConflict)
		return
	}
	if run.CallbackTokenHash == "" || !workflows.VerifyCallbackTokenHash(strings.TrimSpace(rawToken), run.CallbackTokenHash) {
		http.Error(w, "invalid callback token", http.StatusUnauthorized)
		return
	}
	body, rerr := readAllBounded(r.Body, 1<<20)
	if rerr != nil {
		writeArchiveError(w, rerr)
		return
	}
	headers := map[string]string{}
	for k, vals := range r.Header {
		if len(vals) > 0 {
			headers[k] = vals[0]
		}
	}
	if s.Engine != nil && run.ExecutionTarget == "hosted" {
		if err := s.Engine.DispatchCallback(r.Context(), run, strings.TrimSpace(rawToken), body, headers); err != nil {
			writeArchiveError(w, status.Error(codes.Unavailable, err.Error()))
			return
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}
	// Server-hosted HTTP workflow callback: atomically consume token and conclude run.
	leaseID, _ := objectid.RandomID("wls")
	resumed, _, err := s.Workflows.StartCallbackWithToken(r.Context(), run.ID, run.CallbackTokenHash, leaseID, 0, time.Minute)
	if err != nil {
		writeArchiveError(w, grpcError(err))
		return
	}
	_, _ = s.Workflows.FinishRunAndPromoteStaged(r.Context(), resumed.ID, resumed.ExecutionEpoch, "success", "callback_received", nil)
	if done, gerr := s.Workflows.GetRun(r.Context(), resumed.ID); gerr == nil && s.Engine != nil {
		s.Engine.OnRunFinalized(r.Context(), done)
	}
	w.WriteHeader(http.StatusOK)
}

// ServeInboundWebhookHTTP handles POST /v1/webhooks/{account}/{workflow_id}
// with HMAC verification and time-bucket-free deduplication (H6).
func (s *WorkflowRunService) ServeInboundWebhookHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s == nil || s.Workflows == nil || s.Engine == nil {
		http.Error(w, "workflows are not enabled", http.StatusServiceUnavailable)
		return
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/v1/webhooks/")
	account, workflowID, ok := strings.Cut(trimmed, "/")
	account = strings.TrimSpace(account)
	workflowID = strings.TrimSpace(workflowID)
	if !ok || account == "" || workflowID == "" {
		http.NotFound(w, r)
		return
	}
	hook, err := s.Workflows.GetInboundWebhook(r.Context(), account, workflowID)
	if err != nil {
		writeArchiveError(w, grpcError(err))
		return
	}
	body, rerr := readAllBounded(r.Body, maxInboundWebhookBytes)
	if rerr != nil {
		writeArchiveError(w, rerr)
		return
	}

	// Verify HMAC signature against folder secret.
	if hook.SecretName != "" && s.Slices != nil {
		vals, serr := s.Slices.SecretValuesAt(r.Context(), hook.Folder)
		if serr != nil || strings.TrimSpace(vals[hook.SecretName]) == "" {
			http.Error(w, "webhook secret not configured", http.StatusUnauthorized)
			return
		}
		sigHeader := firstNonEmptyString(hook.SignatureHeader, "X-Hub-Signature-256")
		gotSig := strings.TrimSpace(r.Header.Get(sigHeader))
		gotSig = strings.TrimPrefix(gotSig, "sha256=")
		mac := hmac.New(sha256.New, []byte(vals[hook.SecretName]))
		mac.Write(body)
		wantSig := hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(strings.ToLower(gotSig)), []byte(wantSig)) {
			http.Error(w, "invalid webhook signature", http.StatusUnauthorized)
			return
		}
	}

	headers := map[string]string{}
	for k, vals := range r.Header {
		if len(vals) > 0 {
			headers[k] = vals[0]
		}
	}
	dedupeKey, derr := workflows.DeriveWebhookDedupeKey(hook.DeliveryIDHeader, headers, body, hook.RequireDeliveryID)
	if derr != nil {
		http.Error(w, derr.Error(), http.StatusBadRequest)
		return
	}
	ttl := time.Duration(hook.DedupeTTLSec) * time.Second
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}

	evID, _ := objectid.RandomID("wev")
	ev := storage.WorkflowEventRecord{
		ID:             evID,
		AccountID:      account,
		Kind:           "webhook",
		RootEventID:    evID,
		TrustLevel:     "trusted",
		ActorSubjectID: "webhook:" + workflowID,
		PayloadJSON:    string(body),
		CreatedAt:      time.Now().UTC(),
	}
	effID, deduped, ierr := s.Workflows.IngestDeduplicatedEvent(r.Context(), ev, workflowID, "webhook", dedupeKey, ttl)
	if ierr != nil {
		writeArchiveError(w, grpcError(ierr))
		return
	}
	if deduped {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"event_id": effID, "deduplicated": true})
		return
	}
	ev.ID = effID
	def, err := s.Workflows.GetWorkflowDefinition(r.Context(), account, workflowID)
	if err != nil {
		writeArchiveError(w, grpcError(err))
		return
	}
	rev, err := s.Workflows.GetRevision(r.Context(), def.CurrentRevisionDigest)
	if err != nil {
		writeArchiveError(w, grpcError(err))
		return
	}
	var wf workflowspec.CompiledWorkflow
	if err := json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf); err != nil {
		http.Error(w, "invalid workflow revision", http.StatusInternalServerError)
		return
	}
	targetRef, _ := resolveAccountTargetRef(r.Context(), s.Auth, account, "")
	run, err := s.Engine.LaunchWorkflowForEvent(r.Context(), wf, def, rev, ev, "", "", def.DefinitionCommit, targetRef, nil, false, "", "")
	if err != nil {
		writeArchiveError(w, grpcError(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{"event_id": effID, "run_id": run.ID, "deduplicated": false})
}

// ServeSchedulerTickHTTP handles POST /internal/scheduler-tick invoked by the
// Cloudflare Doorbell SchedulerAlarm DO (H26).
func (s *WorkflowRunService) ServeSchedulerTickHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s == nil || s.Engine == nil {
		http.Error(w, "workflow engine not configured", http.StatusServiceUnavailable)
		return
	}
	body, err := readAllBounded(r.Body, maxSchedulerTickBodyBytes)
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	bell := s.Engine.Doorbell()
	if bell == nil || !bell.VerifySchedulerTick(body, r.Header.Get("X-Gitslice-Scheduler-Signature")) {
		http.Error(w, "unauthorized scheduler tick", http.StatusUnauthorized)
		return
	}
	var req workflows.TickRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid tick request JSON", http.StatusBadRequest)
		return
	}
	resp, err := s.Engine.HandleSchedulerTick(r.Context(), req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

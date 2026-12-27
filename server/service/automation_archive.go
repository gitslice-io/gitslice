package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"gitslice.io/gitslice/core/objectstore"
	gspaths "gitslice.io/gitslice/core/paths"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// Tarball checkout caps for ephemeral/legacy clients (GET /automation-archive).
	maxAutomationArchiveFiles = 20_000
	maxAutomationArchiveBytes = 256 << 20 // 256 MiB uncompressed

	// Content-addressed runner checkout limits (GET /automation-archive/manifest,
	// POST /automation-archive/blobs). Self-hosted runners reuse their local
	// ObjectCache across runs and fetch only missing blobs in bounded batches, so
	// total repository size is not capped at 256 MiB.
	maxAutomationManifestFiles    = 250_000
	maxAutomationBlobBatchHashes  = 512
	maxAutomationBlobBatchBytes   = 64 << 20  // 64 MiB uncompressed per batch
	maxAutomationSingleBlobBytes  = 256 << 20 // max single file blob
	maxAutomationBlobReqBodyBytes = 1 << 20
	maxCachedArchiveManifests     = 64
	cachedArchiveManifestTTL      = 30 * time.Minute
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

// ServeArchiveHTTP handles per-run bearer-authenticated checkout requests for
// active bash automation runs:
//   - GET  /automation-archive           : full tar.gz stream (capped at 256 MiB / 20k files)
//   - GET  /automation-archive/manifest  : content-addressed file manifest (JSON, optional gzip)
//   - POST /automation-archive/blobs     : tar.gz stream of requested content-addressed blobs
func (s *AutomationRunService) ServeArchiveHTTP(w http.ResponseWriter, r *http.Request) {
	sub := strings.TrimPrefix(r.URL.Path, "/automation-archive")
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

func (s *AutomationRunService) authenticateArchiveRequest(r *http.Request) (*runCall, *automations.BashAction, error) {
	token, ok := strings.CutPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ")
	if !ok || strings.TrimSpace(token) == "" {
		return nil, nil, status.Error(codes.Unauthenticated, "missing bearer run token")
	}
	call, err := s.call(r.Context(), strings.TrimSpace(token))
	if err != nil {
		return nil, nil, err
	}
	if call.spec.Automation.Action.Kind != automations.ActionBash || call.spec.Automation.Action.Bash == nil {
		return nil, nil, status.Error(codes.InvalidArgument, "archive is only available for bash automations")
	}
	if s.Repository == nil || s.Tree.Objects == nil {
		return nil, nil, status.Error(codes.Unavailable, "tree storage is not configured")
	}
	return call, call.spec.Automation.Action.Bash, nil
}

func runBoundCheckoutPrefixes(run *storage.AutomationRun, spec automations.RunSpec) ([]string, bool) {
	if run == nil {
		return nil, false
	}
	bound := strings.TrimSpace(run.TargetSliceID) != "" ||
		(spec.SliceBinding != nil && strings.TrimSpace(spec.SliceBinding.TriggerSliceID) != "")
	if !bound {
		return nil, false
	}
	if len(run.CheckoutPrefixes) > 0 {
		return append([]string(nil), run.CheckoutPrefixes...), true
	}
	if spec.SliceBinding != nil && len(spec.SliceBinding.CheckoutPrefixes) > 0 {
		return append([]string(nil), spec.SliceBinding.CheckoutPrefixes...), true
	}
	return nil, true
}

func runCheckoutScopeHash(run *storage.AutomationRun, spec automations.RunSpec) string {
	if run != nil && strings.TrimSpace(run.CheckoutScopeHash) != "" {
		return strings.TrimSpace(run.CheckoutScopeHash)
	}
	if spec.SliceBinding != nil {
		return strings.TrimSpace(spec.SliceBinding.CheckoutScopeHash)
	}
	return ""
}

func (s *AutomationRunService) resolveArchiveRootTree(ctx context.Context, call *runCall) (string, error) {
	// A run tried from an open changeset (--from-changeset) checks out that
	// changeset's tree, which its script also came from; only those allowed
	// to run unlanded definitions start such runs.
	if call.spec.DefinitionTree != "" {
		return call.spec.DefinitionTree, nil
	}
	// Always check out a landed tree (never an unapproved draft patchset).
	commitID := strings.TrimSpace(call.run.PinnedCommitID)
	if commitID == "" {
		commitID = call.run.DefinitionCommitID
		if (call.run.EventKind == automations.EventPush || call.run.EventKind == automations.EventTagCreated) && call.run.CommitID != "" {
			commitID = call.run.CommitID
		}
	}
	rootTreeID, err := s.Repository.RootTreeForCommit(ctx, commitID)
	if err != nil {
		return "", grpcError(err)
	}
	return rootTreeID, nil
}

func (s *AutomationRunService) resolveRunEntries(ctx context.Context, call *runCall, bash *automations.BashAction, maxFiles int, maxBytes int64) (string, []storage.TreeEntry, error) {
	rootTreeID, err := s.resolveArchiveRootTree(ctx, call)
	if err != nil {
		return "", nil, err
	}
	var (
		basePrefixes    []string
		includePrefixes []string
		excludes        []string
		authorizedScope []string
	)
	if boundPrefixes, isBound := runBoundCheckoutPrefixes(call.run, call.spec); isBound {
		if len(boundPrefixes) == 0 {
			return "", nil, status.Error(codes.FailedPrecondition, "slice-bound run has no authorized checkout prefixes")
		}
		if bash.Checkout == automations.BashCheckoutAccount {
			return "", nil, status.Error(codes.InvalidArgument, "checkout: account is not allowed for slice-bound workflows")
		}
		if err := automations.ValidateSliceIncludePaths(call.run.Account, call.run.TargetSliceHandle, boundPrefixes, bash.Include); err != nil {
			return "", nil, status.Error(codes.PermissionDenied, err.Error())
		}
		basePrefixes = boundPrefixes
		authorizedScope = boundPrefixes
		accountRoot := "/" + strings.Trim(call.run.Account, "/")
		for _, raw := range bash.Include {
			target := strings.TrimSpace(raw)
			if target == "" {
				continue
			}
			if !strings.HasPrefix(target, "/") {
				target = path.Join(accountRoot, target)
			}
			canonical, cerr := gspaths.CanonicalPrefix(target)
			if cerr != nil {
				return "", nil, status.Error(codes.InvalidArgument, cerr.Error())
			}
			includePrefixes = append(includePrefixes, canonical)
		}
		excludes, err = checkoutExcludes(call.run.Account, accountRoot, bash)
		if err != nil {
			return "", nil, status.Error(codes.InvalidArgument, err.Error())
		}
	} else {
		basePrefixes, includePrefixes, err = checkoutPrefixes(call.run.Account, call.run.Folder, bash)
		if err != nil {
			return "", nil, status.Error(codes.InvalidArgument, err.Error())
		}
		excludes, err = checkoutExcludes(call.run.Account, call.run.Folder, bash)
		if err != nil {
			return "", nil, status.Error(codes.InvalidArgument, err.Error())
		}
		authorizedScope = append(append([]string(nil), basePrefixes...), includePrefixes...)
	}
	entries, err := s.collectArchiveEntriesScoped(ctx, rootTreeID, call.run.Account, basePrefixes, includePrefixes, excludes, authorizedScope, maxFiles, maxBytes)
	if err != nil {
		return "", nil, err
	}
	return rootTreeID, entries, nil
}

func (s *AutomationRunService) serveArchiveTarball(w http.ResponseWriter, r *http.Request) {
	call, bash, err := s.authenticateArchiveRequest(r)
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	if bash.Checkout == automations.BashCheckoutNone {
		w.Header().Set("Content-Type", "application/gzip")
		gz := gzip.NewWriter(w)
		tw := tar.NewWriter(gz)
		_ = tw.Close()
		_ = gz.Close()
		return
	}

	_, entries, err := s.resolveRunEntries(r.Context(), call, bash, maxAutomationArchiveFiles, maxAutomationArchiveBytes)
	if err != nil {
		writeArchiveError(w, err)
		return
	}

	w.Header().Set("Content-Type", "application/gzip")
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	accountPrefix := "/" + call.run.Account + "/"
	kept := entries[:0:0]
	for _, entry := range entries {
		rel := strings.TrimPrefix(entry.Path, accountPrefix)
		if rel == "" || rel == entry.Path || strings.HasPrefix(rel, "/") || strings.Contains(rel, "..") {
			continue
		}
		kept = append(kept, entry)
	}
	// Blobs are fetched ahead, in parallel: one by one, a cold object store
	// takes minutes for a folder of a few thousand files, longer than the
	// container waits for its checkout.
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
		rc := io.NopCloser(bytes.NewReader(blob.data))
		mode := int64(entry.Mode & 0o777)
		if mode == 0 {
			mode = 0o644
		}
		hdr := &tar.Header{
			Name: rel,
			Mode: mode,
			Size: entry.Size,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			_ = rc.Close()
			_ = tw.Close()
			_ = gz.Close()
			return
		}
		_, copyErr := io.CopyN(tw, rc, entry.Size)
		_ = rc.Close()
		if copyErr != nil {
			_ = tw.Close()
			_ = gz.Close()
			return
		}
	}
	_ = tw.Close()
	_ = gz.Close()
}

func (s *AutomationRunService) serveArchiveManifest(w http.ResponseWriter, r *http.Request) {
	call, bash, err := s.authenticateArchiveRequest(r)
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	if bash.Checkout == automations.BashCheckoutNone {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(archiveManifestResponse{Checkout: automations.BashCheckoutNone, Entries: []archiveManifestEntry{}})
		return
	}

	rootTreeID, entries, err := s.resolveRunEntries(r.Context(), call, bash, maxAutomationManifestFiles, 0)
	if err != nil {
		writeArchiveError(w, err)
		return
	}

	accountPrefix := "/" + call.run.Account + "/"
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
	scopeHash := runCheckoutScopeHash(call.run, call.spec)
	s.cacheRunArchiveManifest(call.run.ID, rootTreeID, scopeHash, byHash)

	w.Header().Set("Content-Type", "application/json")
	resp := archiveManifestResponse{
		Checkout:          bash.Checkout,
		CheckoutScopeHash: scopeHash,
		PinnedCommitID:    call.run.PinnedCommitID,
		Entries:           manifestEntries,
	}
	if boundPrefixes, isBound := runBoundCheckoutPrefixes(call.run, call.spec); isBound {
		resp.CheckoutLayout = "account_relative"
		resp.CheckoutPrefixes = boundPrefixes
	}
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		_ = json.NewEncoder(gz).Encode(resp)
		_ = gz.Close()
		return
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *AutomationRunService) serveArchiveBlobs(w http.ResponseWriter, r *http.Request) {
	call, bash, err := s.authenticateArchiveRequest(r)
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	if bash.Checkout == automations.BashCheckoutNone {
		http.Error(w, "checkout is disabled for this run", http.StatusBadRequest)
		return
	}
	var req archiveBlobsRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAutomationBlobReqBodyBytes)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if len(req.Hashes) == 0 {
		http.Error(w, "hashes must not be empty", http.StatusBadRequest)
		return
	}
	if len(req.Hashes) > maxAutomationBlobBatchHashes {
		http.Error(w, fmt.Sprintf("at most %d hashes per batch", maxAutomationBlobBatchHashes), http.StatusBadRequest)
		return
	}

	rootTreeID, err := s.resolveArchiveRootTree(r.Context(), call)
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	scopeHash := runCheckoutScopeHash(call.run, call.spec)
	allowed, ok := s.getCachedRunArchiveManifest(call.run.ID, rootTreeID, scopeHash)
	if !ok {
		_, entries, err := s.resolveRunEntries(r.Context(), call, bash, maxAutomationManifestFiles, 0)
		if err != nil {
			writeArchiveError(w, err)
			return
		}
		accountPrefix := "/" + call.run.Account + "/"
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
		s.cacheRunArchiveManifest(call.run.ID, rootTreeID, scopeHash, allowed)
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
			http.Error(w, fmt.Sprintf("blob %q is not in this run's checkout scope", h), http.StatusForbidden)
			return
		}
		if entry.Size < 0 || entry.Size > maxAutomationSingleBlobBytes {
			http.Error(w, fmt.Sprintf("blob %q exceeds %d MiB single-file limit", h, maxAutomationSingleBlobBytes>>20), http.StatusRequestEntityTooLarge)
			return
		}
		if len(selected) > 0 && batchBytes+entry.Size > maxAutomationBlobBatchBytes {
			http.Error(w, fmt.Sprintf("blob batch exceeds %d MiB limit; split into smaller batches", maxAutomationBlobBatchBytes>>20), http.StatusRequestEntityTooLarge)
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
		hdr := &tar.Header{
			Name: entry.ContentHash,
			Mode: 0o644,
			Size: entry.Size,
		}
		if err := tw.WriteHeader(hdr); err != nil {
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

func (s *AutomationRunService) cacheRunArchiveManifest(runID, rootTreeID, scopeHash string, byHash map[string]storage.TreeEntry) {
	if runID == "" || rootTreeID == "" {
		return
	}
	now := time.Now()
	s.archiveManifestMu.Lock()
	defer s.archiveManifestMu.Unlock()
	if s.archiveManifests == nil {
		s.archiveManifests = make(map[string]cachedArchiveManifest)
	}
	for id, item := range s.archiveManifests {
		if now.Sub(item.storedAt) > cachedArchiveManifestTTL {
			delete(s.archiveManifests, id)
		}
	}
	if len(s.archiveManifests) >= maxCachedArchiveManifests {
		var oldestID string
		var oldestTime time.Time
		for id, item := range s.archiveManifests {
			if oldestID == "" || item.storedAt.Before(oldestTime) {
				oldestID = id
				oldestTime = item.storedAt
			}
		}
		if oldestID != "" {
			delete(s.archiveManifests, oldestID)
		}
	}
	s.archiveManifests[runID] = cachedArchiveManifest{
		rootTreeID:        rootTreeID,
		checkoutScopeHash: scopeHash,
		byHash:            byHash,
		storedAt:          now,
	}
}

func (s *AutomationRunService) getCachedRunArchiveManifest(runID, rootTreeID, scopeHash string) (map[string]storage.TreeEntry, bool) {
	s.archiveManifestMu.Lock()
	defer s.archiveManifestMu.Unlock()
	item, ok := s.archiveManifests[runID]
	if !ok || item.rootTreeID != rootTreeID || item.checkoutScopeHash != scopeHash || time.Since(item.storedAt) > cachedArchiveManifestTTL {
		return nil, false
	}
	return item.byHash, true
}

// archiveBlob is one prefetched file of a checkout archive.
type archiveBlob struct {
	data []byte
	err  error
}

// archivePrefetch is how many blobs a checkout archive reads ahead.
const archivePrefetch = 32

// prefetchArchiveBlobs reads the entries' blobs ahead of the writer, in
// parallel: the i-th channel gets the i-th entry's content. The writer calls
// next after taking each blob, which lets one more read start, so at most
// archivePrefetch blobs are read or waiting at a time.
func (s *AutomationRunService) prefetchArchiveBlobs(ctx context.Context, entries []storage.TreeEntry) (blobs []chan archiveBlob, next func()) {
	blobs = make([]chan archiveBlob, len(entries))
	for i := range blobs {
		blobs[i] = make(chan archiveBlob, 1)
	}
	credits := make(chan struct{}, archivePrefetch)
	for i := 0; i < archivePrefetch; i++ {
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

func (s *AutomationRunService) readArchiveBlob(ctx context.Context, entry storage.TreeEntry) archiveBlob {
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
		return archiveBlob{err: fmt.Errorf("blob of %s has %d bytes, want %d", entry.Path, len(data), entry.Size)}
	}
	return archiveBlob{data: data}
}

func checkoutPrefixes(account, folder string, bash *automations.BashAction) (basePrefixes []string, includePrefixes []string, err error) {
	accountRoot := "/" + strings.Trim(account, "/")
	if bash.Checkout == automations.BashCheckoutAccount {
		basePrefixes = []string{accountRoot}
	} else {
		basePrefixes = []string{folder}
	}
	for _, raw := range bash.Include {
		target := raw
		if !strings.HasPrefix(target, "/") {
			target = path.Join(folder, target)
		}
		canonical, err := gspaths.CanonicalPrefix(target)
		if err != nil {
			return nil, nil, fmt.Errorf("include path %q: %w", raw, err)
		}
		if !gspaths.Contains(accountRoot, canonical) {
			return nil, nil, fmt.Errorf("include path %q is outside account %s", raw, account)
		}
		includePrefixes = append(includePrefixes, canonical)
	}
	return basePrefixes, includePrefixes, nil
}

func checkoutExcludes(account, folder string, bash *automations.BashAction) ([]string, error) {
	if bash == nil || len(bash.Exclude) == 0 {
		return nil, nil
	}
	accountRoot := "/" + strings.Trim(account, "/")
	excludes := make([]string, 0, len(bash.Exclude))
	for _, raw := range bash.Exclude {
		target := strings.TrimSpace(raw)
		if !strings.HasPrefix(target, "/") {
			target = path.Join(folder, target)
		}
		cleaned := path.Clean(target)
		if !strings.HasPrefix(cleaned, "/") {
			cleaned = "/" + cleaned
		}
		if !gspaths.Contains(accountRoot, cleaned) {
			return nil, fmt.Errorf("exclude path %q is outside account %s", raw, account)
		}
		if strings.ContainsAny(cleaned, "*?[{") {
			if !doublestar.ValidatePattern(cleaned) {
				return nil, fmt.Errorf("exclude path %q has invalid glob pattern", raw)
			}
			excludes = append(excludes, cleaned)
			continue
		}
		canonical, err := gspaths.CanonicalPrefix(cleaned)
		if err != nil {
			return nil, fmt.Errorf("exclude path %q: %w", raw, err)
		}
		if !gspaths.Contains(accountRoot, canonical) {
			return nil, fmt.Errorf("exclude path %q is outside account %s", raw, account)
		}
		excludes = append(excludes, canonical)
	}
	return excludes, nil
}

func pathExcluded(canonicalPath string, excludes []string) bool {
	for _, excl := range excludes {
		if strings.ContainsAny(excl, "*?[{") {
			if ok, _ := doublestar.Match(excl, canonicalPath); ok {
				return true
			}
			if ok, _ := doublestar.Match(excl+"/**", canonicalPath); ok {
				return true
			}
			continue
		}
		if gspaths.Contains(excl, canonicalPath) {
			return true
		}
	}
	return false
}

func isSymlinkEntry(entry storage.TreeEntry) bool {
	return entry.Kind == "symlink" || entry.Mode&0o170000 == 0o120000
}

func (s *AutomationRunService) symlinkEscapesScope(ctx context.Context, entry storage.TreeEntry, authorizedScope []string) bool {
	if s.Tree.Objects == nil || len(authorizedScope) == 0 {
		return true
	}
	blob := s.readArchiveBlob(ctx, entry)
	if blob.err != nil {
		return true
	}
	target := strings.TrimSpace(string(blob.data))
	if target == "" || strings.HasPrefix(target, "/") || strings.ContainsRune(target, '\x00') {
		return true
	}
	resolved := path.Clean(path.Join(path.Dir(entry.Path), target))
	if !strings.HasPrefix(resolved, "/") {
		return true
	}
	return !automations.PathWithinPrefixes(resolved, authorizedScope)
}

func (s *AutomationRunService) collectArchiveEntries(ctx context.Context, rootTreeID, account string, basePrefixes, includePrefixes, excludes []string, maxFiles int, maxBytes int64) ([]storage.TreeEntry, error) {
	authorizedScope := append(append([]string(nil), basePrefixes...), includePrefixes...)
	return s.collectArchiveEntriesScoped(ctx, rootTreeID, account, basePrefixes, includePrefixes, excludes, authorizedScope, maxFiles, maxBytes)
}

func (s *AutomationRunService) collectArchiveEntriesScoped(ctx context.Context, rootTreeID, account string, basePrefixes, includePrefixes, excludes, authorizedScope []string, maxFiles int, maxBytes int64) ([]storage.TreeEntry, error) {
	seen := map[string]storage.TreeEntry{}
	var totalBytes int64
	addPrefix := func(prefix string, applyExcludes bool) error {
		if applyExcludes && pathExcluded(prefix, excludes) {
			return nil
		}
		list, err := s.Repository.ListTreeAtTree(ctx, rootTreeID, prefix)
		if errors.Is(err, storage.ErrNotFound) {
			// Single-file include fallback.
			entry, getErr := s.Repository.GetEntryAtTree(ctx, rootTreeID, prefix)
			if errors.Is(getErr, storage.ErrNotFound) {
				return nil
			}
			if getErr != nil {
				return grpcError(getErr)
			}
			list = []storage.TreeEntry{*entry}
		} else if err != nil {
			return grpcError(err)
		}
		for _, entry := range list {
			if entry.Kind == "tree" || entry.Kind == "dir" || entry.Kind == "directory" || entry.ContentHash == "" {
				continue
			}
			if strings.Contains(entry.Path, "..") || (len(authorizedScope) > 0 && !automations.PathWithinPrefixes(entry.Path, authorizedScope)) {
				continue
			}
			if isSymlinkEntry(entry) && s.symlinkEscapesScope(ctx, entry, authorizedScope) {
				continue
			}
			if applyExcludes && pathExcluded(entry.Path, excludes) {
				continue
			}
			if _, exists := seen[entry.Path]; exists {
				continue
			}
			if maxFiles > 0 && len(seen) >= maxFiles {
				return status.Errorf(codes.ResourceExhausted, "checkout exceeds %d files; set checkout: none, add exclude paths, or narrow folder", maxFiles)
			}
			if entry.Size < 0 || (maxBytes > 0 && totalBytes+entry.Size > maxBytes) {
				return status.Errorf(codes.ResourceExhausted, "checkout exceeds %d MiB; set checkout: none, add exclude paths, or narrow folder", maxBytes>>20)
			}
			totalBytes += entry.Size
			seen[entry.Path] = entry
		}
		return nil
	}
	for _, prefix := range basePrefixes {
		if err := addPrefix(prefix, true); err != nil {
			return nil, err
		}
	}
	// Explicit include paths override exclude patterns so callers can exclude a
	// large directory while keeping specific files inside it (e.g. a manifest or
	// migration journal).
	for _, prefix := range includePrefixes {
		if err := addPrefix(prefix, false); err != nil {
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

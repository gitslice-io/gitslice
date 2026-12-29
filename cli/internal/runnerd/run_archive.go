package runnerd

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/sync/errgroup"
)

const (
	runBlobBatchMaxHashes = 128
	runBlobBatchMaxBytes  = 16 << 20 // 16 MiB uncompressed per batch
	runBlobBatchWorkers   = 4
	runMaterializeWorkers = 16
	runCheckoutTimeout    = 5 * time.Minute
	checkoutLayoutAcctRel = "account_relative"
)

type runArchiveManifestEntry struct {
	Path        string `json:"path"`
	ContentHash string `json:"content_hash"`
	Mode        uint32 `json:"mode"`
	Size        int64  `json:"size"`
}

type runArchiveManifestResponse struct {
	Checkout          string                    `json:"checkout"`
	CheckoutLayout    string                    `json:"checkout_layout,omitempty"`
	CheckoutPrefixes  []string                  `json:"checkout_prefixes,omitempty"`
	CheckoutScopeHash string                    `json:"checkout_scope_hash,omitempty"`
	PinnedCommitID    string                    `json:"pinned_commit_id,omitempty"`
	Entries           []runArchiveManifestEntry `json:"entries"`
}

var errRunArchiveManifestUnsupported = errors.New("server does not support /v1/runs/archive/manifest")

// ServerHTTPBaseURL resolves a Gitslice gRPC/HTTP server address into its
// canonical HTTP(S) base URL without a trailing slash.
func ServerHTTPBaseURL(serverAddr string, allowInsecure bool) string {
	addr := strings.TrimSpace(serverAddr)
	if addr == "" {
		return ""
	}
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		return strings.TrimRight(addr, "/")
	}
	addr = strings.TrimPrefix(addr, "grpcs://")
	if strings.HasPrefix(addr, "grpc://") {
		addr = strings.TrimPrefix(addr, "grpc://")
		allowInsecure = true
	}
	addr = strings.TrimRight(addr, "/")
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		if allowInsecure || isLoopbackHost(addr) {
			return "http://" + addr
		}
		return "https://" + addr
	}
	isLoopback := isLoopbackHost(host)
	if allowInsecure || isLoopback {
		return "http://" + addr
	}
	if port == "443" {
		return "https://" + host
	}
	return "https://" + addr
}

// CheckoutRunWorkspace populates workRoot for an active workflow run using the
// immutable content-addressed ObjectCache + writable CoW materialization
// (/v1/runs/archive/manifest + /v1/runs/archive/blobs with Bearer run_token).
// When objCache is nil or the server returns 404/405 for manifest, it falls
// back transparently to GET /v1/runs/archive.
func CheckoutRunWorkspace(ctx context.Context, client *http.Client, baseURL, runToken, workRoot string, objCache *clientcache.ObjectCache) error {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return fmt.Errorf("archive base URL is empty")
	}
	if strings.TrimSpace(runToken) == "" {
		return fmt.Errorf("run token is required for archive checkout")
	}
	var transport http.RoundTripper
	if client != nil {
		transport = client.Transport
	}
	checkoutClient := &http.Client{
		Transport: transport,
		Timeout:   runCheckoutTimeout,
	}
	if objCache == nil {
		return fetchAndExtractRunArchive(ctx, checkoutClient, baseURL, runToken, workRoot)
	}
	manifest, err := fetchRunArchiveManifest(ctx, checkoutClient, baseURL, runToken)
	if errors.Is(err, errRunArchiveManifestUnsupported) {
		return fetchAndExtractRunArchive(ctx, checkoutClient, baseURL, runToken, workRoot)
	}
	if err != nil {
		return err
	}
	if strings.EqualFold(strings.TrimSpace(manifest.Checkout), "none") || len(manifest.Entries) == 0 {
		return nil
	}
	if err := objCache.EnsureDir(); err != nil {
		return fmt.Errorf("prepare object cache: %w", err)
	}
	if err := fetchMissingRunBlobs(ctx, checkoutClient, baseURL, runToken, objCache, manifest.Entries); err != nil {
		return err
	}
	return materializeRunManifest(ctx, objCache, manifest.Entries, workRoot)
}

func fetchRunArchiveManifest(ctx context.Context, client *http.Client, baseURL, runToken string) (*runArchiveManifestResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/runs/archive/manifest", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+runToken)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, errRunArchiveManifestUnsupported
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("manifest HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var manifest runArchiveManifestResponse
	if err := json.NewDecoder(resp.Body).Decode(&manifest); err != nil {
		return nil, fmt.Errorf("decode manifest: %w", err)
	}
	return &manifest, nil
}

func fetchMissingRunBlobs(ctx context.Context, client *http.Client, baseURL, runToken string, objCache *clientcache.ObjectCache, entries []runArchiveManifestEntry) error {
	seen := make(map[string]struct{}, len(entries))
	type missingBlob struct {
		hash string
		size int64
	}
	var missing []missingBlob
	for _, e := range entries {
		h := strings.TrimSpace(e.ContentHash)
		if h == "" {
			continue
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		if objCache.Exists(h) {
			continue
		}
		missing = append(missing, missingBlob{hash: h, size: e.Size})
	}
	if len(missing) == 0 {
		return nil
	}

	var batches [][]string
	var cur []string
	var curBytes int64
	for _, m := range missing {
		if len(cur) > 0 && (len(cur) >= runBlobBatchMaxHashes || curBytes+m.size > runBlobBatchMaxBytes) {
			batches = append(batches, cur)
			cur = nil
			curBytes = 0
		}
		cur = append(cur, m.hash)
		curBytes += m.size
		if m.size >= runBlobBatchMaxBytes {
			batches = append(batches, cur)
			cur = nil
			curBytes = 0
		}
	}
	if len(cur) > 0 {
		batches = append(batches, cur)
	}

	g, groupCtx := errgroup.WithContext(ctx)
	g.SetLimit(runBlobBatchWorkers)
	for _, batch := range batches {
		batch := batch
		g.Go(func() error {
			return fetchRunBlobBatch(groupCtx, client, baseURL, runToken, objCache, batch)
		})
	}
	return g.Wait()
}

func fetchRunBlobBatch(ctx context.Context, client *http.Client, baseURL, runToken string, objCache *clientcache.ObjectCache, hashes []string) error {
	body, err := json.Marshal(struct {
		Hashes []string `json:"hashes"`
	}{Hashes: hashes})
	if err != nil {
		return err
	}
	backoffs := []time.Duration{500 * time.Millisecond, 1 * time.Second, 2 * time.Second}
	var lastErr error
	for attempt := 0; attempt <= len(backoffs); attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/runs/archive/blobs", bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+runToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
		} else {
			if resp.StatusCode == http.StatusOK {
				storeErr := storeRunBlobTarGz(resp.Body, objCache, hashes)
				_ = resp.Body.Close()
				if storeErr == nil {
					return nil
				}
				lastErr = storeErr
			} else {
				msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
				lastErr = fmt.Errorf("blobs HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
				if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusBadGateway && resp.StatusCode != http.StatusServiceUnavailable && resp.StatusCode != http.StatusGatewayTimeout {
					return lastErr
				}
			}
		}
		if attempt == len(backoffs) {
			return lastErr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoffs[attempt]):
		}
	}
	return lastErr
}

func storeRunBlobTarGz(r io.Reader, objCache *clientcache.ObjectCache, expected []string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("open blob batch gzip: %w", err)
	}
	defer gz.Close()
	want := make(map[string]struct{}, len(expected))
	for _, h := range expected {
		want[h] = struct{}{}
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read blob batch tar: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		hash := strings.TrimSpace(hdr.Name)
		if _, ok := want[hash]; !ok {
			continue
		}
		obj, err := objCache.PutReader(tr)
		if err != nil {
			return fmt.Errorf("cache blob %s: %w", hash, err)
		}
		if obj.ContentHash != hash {
			return fmt.Errorf("blob hash mismatch: got %s, want %s", obj.ContentHash, hash)
		}
		delete(want, hash)
	}
	if len(want) > 0 {
		return fmt.Errorf("blob batch missing %d requested object(s)", len(want))
	}
	return nil
}

func materializeRunManifest(ctx context.Context, objCache *clientcache.ObjectCache, entries []runArchiveManifestEntry, workRoot string) error {
	cw, err := workspace.NewConfinedWriter(workRoot)
	if err != nil {
		return err
	}
	defer cw.Close()
	cw.SetFreshRoot(true)

	g, groupCtx := errgroup.WithContext(ctx)
	g.SetLimit(runMaterializeWorkers)
	for _, entry := range entries {
		entry := entry
		g.Go(func() error {
			if err := groupCtx.Err(); err != nil {
				return err
			}
			clean := path.Clean(strings.TrimPrefix(entry.Path, "/"))
			if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
				return nil
			}
			if err := ensureNotReservedGsPath(clean); err != nil {
				return err
			}
			mode := entry.Mode & 0o777
			if mode == 0 {
				mode = 0o644
			}
			srcPath, srcInfo, ok := objCache.Lookup(entry.ContentHash)
			if !ok {
				return fmt.Errorf("cached object %s for %s not found after fetch", entry.ContentHash, clean)
			}
			if _, _, _, err := cw.CloneFromFileWithInfo(clean, mode, srcPath, srcInfo); err != nil {
				return fmt.Errorf("materialize %s: %w", clean, err)
			}
			return nil
		})
	}
	return g.Wait()
}

func fetchAndExtractRunArchive(ctx context.Context, client *http.Client, baseURL, runToken, workRoot string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/runs/archive", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+runToken)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return extractConfinedTarGz(resp.Body, workRoot, 256<<20, 2<<30)
}

func extractConfinedTarGz(r io.Reader, workRoot string, maxFileBytes, maxTotalBytes int64) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()
	rootFS, err := os.OpenRoot(workRoot)
	if err != nil {
		return err
	}
	defer rootFS.Close()
	var totalExtracted int64
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeSymlink {
			continue
		}
		clean := path.Clean(strings.TrimPrefix(hdr.Name, "/"))
		if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
			continue
		}
		if err := ensureNotReservedGsPath(clean); err != nil {
			continue
		}
		relOS := filepath.FromSlash(clean)
		if parent := filepath.Dir(relOS); parent != "." && parent != "" {
			if err := rootMkdirAll(rootFS, parent, 0o755); err != nil {
				return err
			}
		}
		if hdr.Typeflag == tar.TypeSymlink {
			target := strings.TrimSpace(hdr.Linkname)
			if target == "" || strings.HasPrefix(target, "/") {
				continue
			}
			resolved := path.Clean(path.Join(path.Dir(clean), target))
			if resolved == ".." || strings.HasPrefix(resolved, "../") {
				continue
			}
			_ = rootFS.Remove(relOS)
			dst := filepath.Join(workRoot, relOS)
			if parentReal, perr := filepath.EvalSymlinks(filepath.Dir(dst)); perr != nil {
				continue
			} else if realWorkRoot, rerr := filepath.EvalSymlinks(workRoot); rerr != nil {
				continue
			} else if relParent, relErr := filepath.Rel(realWorkRoot, parentReal); relErr != nil || relParent == ".." || strings.HasPrefix(relParent, ".."+string(os.PathSeparator)) {
				continue
			}
			if err := os.Symlink(target, dst); err != nil {
				return err
			}
			continue
		}
		mode := os.FileMode(hdr.Mode & 0o777)
		if mode == 0 {
			mode = 0o644
		}
		_ = rootFS.Remove(relOS)
		f, err := rootFS.OpenFile(relOS, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			return err
		}
		written, copyErr := io.Copy(f, io.LimitReader(tr, maxFileBytes+1))
		closeErr := f.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if written > maxFileBytes {
			return fmt.Errorf("archive entry %q exceeds %d MiB limit", clean, maxFileBytes>>20)
		}
		totalExtracted += written
		if totalExtracted > maxTotalBytes {
			return fmt.Errorf("extracted archive exceeds %d MiB limit", maxTotalBytes>>20)
		}
	}
}

func rootMkdirAll(root *os.Root, relDir string, perm os.FileMode) error {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(relDir)), "/")
	cur := ""
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur = filepath.Join(cur, part)
		}
		if err := root.Mkdir(cur, perm); err != nil && !errors.Is(err, os.ErrExist) {
			if info, serr := root.Stat(cur); serr != nil || !info.IsDir() {
				return err
			}
		}
	}
	return nil
}

// ResolveAccountRelativeSubpath validates and normalizes an account-relative
// workspace subpath (rejecting NULs, backslashes, and ".." traversal segments).
func ResolveAccountRelativeSubpath(raw, fieldName string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "." || trimmed == "/" {
		return "", nil
	}
	if strings.ContainsRune(trimmed, '\x00') || strings.Contains(trimmed, "\\") {
		return "", fmt.Errorf("%s %q escapes workspace root", fieldName, raw)
	}
	rel := strings.TrimLeft(trimmed, "/")
	if rel == "" || rel == "." {
		return "", nil
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%s %q escapes workspace root", fieldName, raw)
		}
	}
	cleaned := path.Clean(rel)
	if cleaned == "." {
		return "", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("%s %q escapes workspace root", fieldName, raw)
	}
	return cleaned, nil
}

// EnsurePathWithinWorkspaceRoot verifies that candidate (and its nearest
// existing ancestor after symlink resolution) does not escape workRoot.
func EnsurePathWithinWorkspaceRoot(workRoot, candidate, rawWorkingDir string) error {
	realRoot, err := filepath.EvalSymlinks(workRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("working_dir %q escapes workspace root", rawWorkingDir)
	}
	cur := filepath.Clean(candidate)
	for {
		realCur, serr := filepath.EvalSymlinks(cur)
		if serr == nil {
			rel, rerr := filepath.Rel(realRoot, realCur)
			if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
				return fmt.Errorf("working_dir %q escapes workspace root", rawWorkingDir)
			}
			return nil
		}
		if !errors.Is(serr, os.ErrNotExist) {
			return fmt.Errorf("working_dir %q escapes workspace root", rawWorkingDir)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return fmt.Errorf("working_dir %q escapes workspace root", rawWorkingDir)
		}
		cur = parent
	}
}

func isAccountRelativeAssignment(run *corev1.WorkflowRunAssignment) bool {
	return run != nil && strings.EqualFold(strings.TrimSpace(run.GetCheckoutLayout()), checkoutLayoutAcctRel)
}

// ResolveRunLogicalWorkDir computes the validated workspace-relative working
// directory (e.g. "/" or "/services/checkout") for a WorkflowRunAssignment,
// honoring account_relative slice-bound layout vs defining-folder layout and
// rejecting path traversal or symlink escapes outside workRoot.
func ResolveRunLogicalWorkDir(workRoot string, run *corev1.WorkflowRunAssignment) (string, error) {
	if run == nil {
		return "/", nil
	}
	if isAccountRelativeAssignment(run) {
		sub, err := ResolveAccountRelativeSubpath(run.GetWorkingDir(), "working_dir")
		if err != nil {
			return "", err
		}
		if sub != "" && strings.TrimSpace(workRoot) != "" {
			if err := EnsurePathWithinWorkspaceRoot(workRoot, filepath.Join(workRoot, filepath.FromSlash(sub)), run.GetWorkingDir()); err != nil {
				return "", err
			}
		}
		if sub == "" {
			return "/", nil
		}
		return "/" + sub, nil
	}

	rawWD := strings.TrimSpace(run.GetWorkingDir())
	if rawWD != "" {
		if _, err := ResolveAccountRelativeSubpath(rawWD, "working_dir"); err != nil {
			return "", err
		}
	}
	folderRel := ""
	if folder := strings.TrimSpace(run.GetFolder()); folder != "" {
		acct := strings.Trim(strings.TrimSpace(run.GetAccount()), "/")
		trimmed := strings.TrimPrefix(folder, "/")
		if acct != "" {
			trimmed = strings.TrimPrefix(trimmed, acct)
			trimmed = strings.TrimPrefix(trimmed, "/")
		}
		if trimmed != "" && trimmed != "." {
			folderRel = path.Clean(trimmed)
		}
	}

	var combined string
	switch {
	case rawWD == "" || rawWD == ".":
		combined = folderRel
	case strings.HasPrefix(rawWD, "/"):
		combined = strings.TrimPrefix(path.Clean(rawWD), "/")
	case folderRel != "":
		cleanedWD := path.Clean(rawWD)
		if cleanedWD == folderRel || strings.HasPrefix(cleanedWD, folderRel+"/") {
			combined = cleanedWD
		} else {
			combined = path.Join(folderRel, cleanedWD)
		}
	default:
		combined = path.Clean(rawWD)
	}
	if combined == "." {
		combined = ""
	}
	if combined != "" && strings.TrimSpace(workRoot) != "" {
		if err := EnsurePathWithinWorkspaceRoot(workRoot, filepath.Join(workRoot, filepath.FromSlash(combined)), rawWD); err != nil {
			return "", err
		}
	}
	if combined == "" {
		return "/", nil
	}
	return "/" + combined, nil
}

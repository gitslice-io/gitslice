package runner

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
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"golang.org/x/sync/errgroup"
)

const (
	runnerBlobBatchMaxHashes = 128
	runnerBlobBatchMaxBytes  = 16 << 20 // 16 MiB uncompressed per batch
	runnerBlobBatchWorkers   = 4
	runnerMaterializeWorkers = 16
	runnerCheckoutTimeout    = 5 * time.Minute
)

type runnerArchiveManifestEntry struct {
	Path        string `json:"path"`
	ContentHash string `json:"content_hash"`
	Mode        uint32 `json:"mode"`
	Size        int64  `json:"size"`
}

type runnerArchiveManifestResponse struct {
	Checkout string                       `json:"checkout"`
	Entries  []runnerArchiveManifestEntry `json:"entries"`
}

var errArchiveManifestUnsupported = errors.New("server does not support /automation-archive/manifest")

// checkoutRunnerWorkspace populates workRoot for an active automation run.
// When objCache is non-nil it uses the content-addressed manifest + batched
// missing-blob protocol (/automation-archive/manifest + /automation-archive/blobs)
// so large repositories bypass the 256 MiB tarball cap and warm runs transfer
// only changed blobs. If the server does not implement the manifest endpoint
// (HTTP 404/405), it falls back transparently to GET /automation-archive.
func checkoutRunnerWorkspace(ctx context.Context, client *http.Client, baseURL, runToken, workRoot string, objCache *clientcache.ObjectCache) error {
	checkoutClient := &http.Client{
		Transport: client.Transport,
		Timeout:   runnerCheckoutTimeout,
	}
	if objCache == nil {
		return fetchAndExtractRunnerArchive(ctx, checkoutClient, baseURL, runToken, workRoot)
	}
	manifest, err := fetchRunnerArchiveManifest(ctx, checkoutClient, baseURL, runToken)
	if errors.Is(err, errArchiveManifestUnsupported) {
		return fetchAndExtractRunnerArchive(ctx, checkoutClient, baseURL, runToken, workRoot)
	}
	if err != nil {
		return err
	}
	if manifest.Checkout == "none" || len(manifest.Entries) == 0 {
		return nil
	}
	if err := objCache.EnsureDir(); err != nil {
		return fmt.Errorf("prepare object cache: %w", err)
	}
	if err := fetchMissingRunnerBlobs(ctx, checkoutClient, baseURL, runToken, objCache, manifest.Entries); err != nil {
		return err
	}
	return materializeRunnerManifest(ctx, objCache, manifest.Entries, workRoot)
}

func fetchRunnerArchiveManifest(ctx context.Context, client *http.Client, baseURL, runToken string) (*runnerArchiveManifestResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/automation-archive/manifest", nil)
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
		return nil, errArchiveManifestUnsupported
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("manifest HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var manifest runnerArchiveManifestResponse
	if err := json.NewDecoder(resp.Body).Decode(&manifest); err != nil {
		return nil, fmt.Errorf("decode manifest: %w", err)
	}
	return &manifest, nil
}

func fetchMissingRunnerBlobs(ctx context.Context, client *http.Client, baseURL, runToken string, objCache *clientcache.ObjectCache, entries []runnerArchiveManifestEntry) error {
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
		if len(cur) > 0 && (len(cur) >= runnerBlobBatchMaxHashes || curBytes+m.size > runnerBlobBatchMaxBytes) {
			batches = append(batches, cur)
			cur = nil
			curBytes = 0
		}
		cur = append(cur, m.hash)
		curBytes += m.size
		if m.size >= runnerBlobBatchMaxBytes {
			batches = append(batches, cur)
			cur = nil
			curBytes = 0
		}
	}
	if len(cur) > 0 {
		batches = append(batches, cur)
	}

	g, groupCtx := errgroup.WithContext(ctx)
	g.SetLimit(runnerBlobBatchWorkers)
	for _, batch := range batches {
		batch := batch
		g.Go(func() error {
			return fetchRunnerBlobBatch(groupCtx, client, baseURL, runToken, objCache, batch)
		})
	}
	return g.Wait()
}

func fetchRunnerBlobBatch(ctx context.Context, client *http.Client, baseURL, runToken string, objCache *clientcache.ObjectCache, hashes []string) error {
	body, err := json.Marshal(struct {
		Hashes []string `json:"hashes"`
	}{Hashes: hashes})
	if err != nil {
		return err
	}
	backoffs := []time.Duration{500 * time.Millisecond, 1 * time.Second, 2 * time.Second}
	var lastErr error
	for attempt := 0; attempt <= len(backoffs); attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/automation-archive/blobs", bytes.NewReader(body))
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
				storeErr := storeRunnerBlobTarGz(resp.Body, objCache, hashes)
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

func storeRunnerBlobTarGz(r io.Reader, objCache *clientcache.ObjectCache, expected []string) error {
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

func materializeRunnerManifest(ctx context.Context, objCache *clientcache.ObjectCache, entries []runnerArchiveManifestEntry, workRoot string) error {
	cw, err := workspace.NewConfinedWriter(workRoot)
	if err != nil {
		return err
	}
	defer cw.Close()
	cw.SetFreshRoot(true)

	g, groupCtx := errgroup.WithContext(ctx)
	g.SetLimit(runnerMaterializeWorkers)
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

func fetchAndExtractRunnerArchive(ctx context.Context, client *http.Client, baseURL, runToken, workRoot string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/automation-archive", nil)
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
	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		return err
	}
	defer gz.Close()
	const (
		maxArchiveFileBytes  int64 = 256 << 20
		maxArchiveTotalBytes int64 = 2 << 30
	)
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
		written, copyErr := io.Copy(f, io.LimitReader(tr, maxArchiveFileBytes+1))
		closeErr := f.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if written > maxArchiveFileBytes {
			return fmt.Errorf("archive entry %q exceeds %d MiB limit", clean, maxArchiveFileBytes>>20)
		}
		totalExtracted += written
		if totalExtracted > maxArchiveTotalBytes {
			return fmt.Errorf("extracted archive exceeds %d MiB limit", maxArchiveTotalBytes>>20)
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

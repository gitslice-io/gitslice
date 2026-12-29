package runnerd

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	workflowHTTPCacheTimeout  = 2 * time.Minute
	maxWorkflowHTTPCacheBytes = 256 << 20
)

var runnerHashFilesExpr = regexp.MustCompile(`\$\{\{\s*hashFiles\(([^)]+)\)\s*\}\}`)

type workflowHTTPCachePlanEntry struct {
	Key                    string   `json:"key"`
	RestoreKeys            []string `json:"restore_keys,omitempty"`
	Paths                  []string `json:"paths"`
	Confidential           bool     `json:"confidential,omitempty"`
	ShareWithUntrustedRead bool     `json:"share_with_untrusted_read,omitempty"`
}

type workflowHTTPCachePlanResponse struct {
	Caches []workflowHTTPCachePlanEntry `json:"caches"`
}

type workflowHTTPCacheItem struct {
	key          string
	paths        []string
	confidential bool
	exactHit     bool
}

type workflowHTTPCacheState struct {
	client       *http.Client
	baseURL      string
	runToken     string
	arch         string
	workspaceDir string
	items        []workflowHTTPCacheItem
}

func runnerCacheArch() string {
	return runtime.GOOS + "/" + runtime.GOARCH
}

// prepareWorkflowHTTPCaches queries GET /v1/runs/cache/plan and restores any
// matching workflow caches via GET /v1/runs/cache using Authorization: Bearer <run_token>.
// Confidentiality tiers are enforced both server-side and locally.
func (d *Daemon) prepareWorkflowHTTPCaches(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	runToken string,
	workRoot string,
	run *corev1.WorkflowRunAssignment,
	emitLog func(string),
) *workflowHTTPCacheState {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" || strings.TrimSpace(runToken) == "" || run == nil {
		return nil
	}
	var transport http.RoundTripper
	if client != nil {
		transport = client.Transport
	}
	httpClient := &http.Client{
		Transport: transport,
		Timeout:   workflowHTTPCacheTimeout,
	}
	arch := runnerCacheArch()
	planReq, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/runs/cache/plan?arch="+url.QueryEscape(arch), nil)
	if err != nil {
		return nil
	}
	planReq.Header.Set("Authorization", "Bearer "+runToken)
	resp, err := httpClient.Do(planReq)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}
	var plan workflowHTTPCachePlanResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&plan); err != nil || len(plan.Caches) == 0 {
		return nil
	}

	state := &workflowHTTPCacheState{
		client:       httpClient,
		baseURL:      baseURL,
		runToken:     runToken,
		arch:         arch,
		workspaceDir: workRoot,
		items:        make([]workflowHTTPCacheItem, 0, len(plan.Caches)),
	}
	for _, entry := range plan.Caches {
		resolvedKey := expandCacheKeyHashFiles(workRoot, entry.Key)
		if strings.TrimSpace(resolvedKey) == "" || len(entry.Paths) == 0 {
			continue
		}
		confidential := entry.Confidential || run.GetConfidentialCache()
		exactHit := false
		if ok, herr := restoreWorkflowHTTPCacheKey(ctx, httpClient, baseURL, runToken, resolvedKey, arch, workRoot); herr == nil && ok {
			exactHit = true
			if emitLog != nil {
				emitLog(fmt.Sprintf("[gitslice] workflow cache hit (exact, key=%s, confidential=%t)\n", resolvedKey, confidential))
			}
		} else {
			restored := false
			for _, rk := range entry.RestoreKeys {
				resolvedRK := expandCacheKeyHashFiles(workRoot, rk)
				if strings.TrimSpace(resolvedRK) == "" {
					continue
				}
				if ok, rerr := restoreWorkflowHTTPCacheKey(ctx, httpClient, baseURL, runToken, resolvedRK, arch, workRoot); rerr == nil && ok {
					restored = true
					if emitLog != nil {
						emitLog(fmt.Sprintf("[gitslice] workflow cache hit (restore_key=%s, confidential=%t)\n", resolvedRK, confidential))
					}
					break
				}
			}
			if !restored && emitLog != nil {
				emitLog(fmt.Sprintf("[gitslice] workflow cache miss (key=%s, confidential=%t)\n", resolvedKey, confidential))
			}
		}
		state.items = append(state.items, workflowHTTPCacheItem{
			key:          resolvedKey,
			paths:        append([]string(nil), entry.Paths...),
			confidential: confidential,
			exactHit:     exactHit,
		})
	}
	if len(state.items) == 0 {
		return nil
	}
	return state
}

func (s *workflowHTTPCacheState) hasPendingSave() bool {
	if s == nil {
		return false
	}
	for _, item := range s.items {
		if !item.exactHit && len(item.paths) > 0 {
			return true
		}
	}
	return false
}

func restoreWorkflowHTTPCacheKey(ctx context.Context, client *http.Client, baseURL, runToken, key, arch, workRoot string) (bool, error) {
	u := fmt.Sprintf("%s/v1/runs/cache?key=%s&arch=%s", baseURL, url.QueryEscape(key), url.QueryEscape(arch))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+runToken)
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return false, fmt.Errorf("cache GET HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	if err := extractConfinedTarGz(resp.Body, workRoot, maxWorkflowHTTPCacheBytes, maxWorkflowHTTPCacheBytes); err != nil {
		return false, err
	}
	return true, nil
}

// saveWorkflowHTTPCaches uploads newly populated workflow cache directories via
// PUT /v1/runs/cache?key=...&arch=... after a successful run.
func (d *Daemon) saveWorkflowHTTPCaches(ctx context.Context, state *workflowHTTPCacheState, mask func(string) string) {
	if state == nil || !state.hasPendingSave() {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	saveCtx, cancel := context.WithTimeout(ctx, workflowHTTPCacheTimeout)
	defer cancel()

	for _, item := range state.items {
		if item.exactHit || len(item.paths) == 0 {
			continue
		}
		payload, fileCount, err := packWorkflowCachePaths(state.workspaceDir, item.paths, maxWorkflowHTTPCacheBytes)
		if err != nil || fileCount == 0 {
			continue
		}
		u := fmt.Sprintf("%s/v1/runs/cache?key=%s&arch=%s", state.baseURL, url.QueryEscape(item.key), url.QueryEscape(state.arch))
		req, err := http.NewRequestWithContext(saveCtx, http.MethodPut, u, bytes.NewReader(payload))
		if err != nil {
			continue
		}
		req.Header.Set("Authorization", "Bearer "+state.runToken)
		req.Header.Set("Content-Type", "application/gzip")
		resp, err := state.client.Do(req)
		if err != nil {
			if saveCtx.Err() == nil {
				msg := fmt.Sprintf("workflow cache writeback failed for %s: %v", item.key, err)
				if mask != nil {
					msg = mask(msg)
				}
				fmt.Fprintln(d.Host.stderr(), msg)
			}
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusForbidden {
			msg := fmt.Sprintf("workflow cache writeback HTTP %d for %s", resp.StatusCode, item.key)
			if mask != nil {
				msg = mask(msg)
			}
			fmt.Fprintln(d.Host.stderr(), msg)
		}
	}
}

func packWorkflowCachePaths(workRoot string, cachePaths []string, maxBytes int64) ([]byte, int, error) {
	realRoot, err := filepath.EvalSymlinks(workRoot)
	if err != nil {
		return nil, 0, err
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	seen := map[string]struct{}{}
	var totalBytes int64
	fileCount := 0

	for _, rawPath := range cachePaths {
		rel, err := ResolveAccountRelativeSubpath(rawPath, "cache.path")
		if err != nil || rel == "" {
			continue
		}
		absTarget := filepath.Join(realRoot, filepath.FromSlash(rel))
		if err := EnsurePathWithinWorkspaceRoot(realRoot, absTarget, rawPath); err != nil {
			continue
		}
		info, err := os.Lstat(absTarget)
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		err = filepath.WalkDir(absTarget, func(p string, entry fs.DirEntry, werr error) error {
			if werr != nil {
				return nil
			}
			if entry.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if entry.IsDir() {
				if entry.Name() == ".gs" {
					return filepath.SkipDir
				}
				return nil
			}
			if !entry.Type().IsRegular() {
				return nil
			}
			relToRoot, rerr := filepath.Rel(realRoot, p)
			if rerr != nil || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(os.PathSeparator)) {
				return nil
			}
			slashRel := filepath.ToSlash(relToRoot)
			if err := ensureNotReservedGsPath(slashRel); err != nil {
				return nil
			}
			if _, dup := seen[slashRel]; dup {
				return nil
			}
			fi, ierr := entry.Info()
			if ierr != nil {
				return nil
			}
			if fi.Size() < 0 || totalBytes+fi.Size() > maxBytes {
				return errors.New("cache payload exceeds limit")
			}
			f, oerr := os.Open(p)
			if oerr != nil {
				return nil
			}
			defer f.Close()
			mode := int64(fi.Mode().Perm())
			if mode == 0 {
				mode = 0o644
			}
			if err := tw.WriteHeader(&tar.Header{Name: slashRel, Mode: mode, Size: fi.Size()}); err != nil {
				return err
			}
			if _, err := io.CopyN(tw, f, fi.Size()); err != nil {
				return err
			}
			seen[slashRel] = struct{}{}
			totalBytes += fi.Size()
			fileCount++
			return nil
		})
		if err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return nil, 0, err
		}
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return nil, 0, err
	}
	if err := gz.Close(); err != nil {
		return nil, 0, err
	}
	return buf.Bytes(), fileCount, nil
}

func expandCacheKeyHashFiles(workRoot, key string) string {
	if !strings.Contains(key, "hashFiles(") {
		return key
	}
	return runnerHashFilesExpr.ReplaceAllStringFunc(key, func(match string) string {
		sub := runnerHashFilesExpr.FindStringSubmatch(match)
		if len(sub) < 2 {
			return ""
		}
		var patterns []string
		for _, part := range strings.Split(sub[1], ",") {
			p := strings.TrimSpace(part)
			p = strings.Trim(p, `"'`)
			if p != "" {
				patterns = append(patterns, p)
			}
		}
		return computeWorkspaceHashFiles(workRoot, patterns)
	})
}

func computeWorkspaceHashFiles(workRoot string, patterns []string) string {
	if len(patterns) == 0 || strings.TrimSpace(workRoot) == "" {
		return ""
	}
	realRoot, err := filepath.EvalSymlinks(workRoot)
	if err != nil {
		return ""
	}
	var matched []string
	_ = filepath.WalkDir(realRoot, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".gs" || d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, rerr := filepath.Rel(realRoot, p)
		if rerr != nil {
			return nil
		}
		slash := filepath.ToSlash(rel)
		for _, pat := range patterns {
			cleanPat := strings.TrimPrefix(path.Clean(strings.ReplaceAll(pat, "\\", "/")), "/")
			if ok, _ := doublestar.Match(cleanPat, slash); ok {
				matched = append(matched, slash)
				break
			}
		}
		return nil
	})
	if len(matched) == 0 {
		return ""
	}
	sort.Strings(matched)
	h := sha256.New()
	for _, rel := range matched {
		data, err := os.ReadFile(filepath.Join(realRoot, filepath.FromSlash(rel)))
		if err != nil {
			continue
		}
		sum := sha256.Sum256(data)
		h.Write([]byte(rel))
		h.Write([]byte{0})
		h.Write(sum[:])
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

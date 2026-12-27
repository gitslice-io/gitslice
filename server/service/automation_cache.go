package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"

	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
)

const (
	maxAutomationCacheBytes = 256 << 20 // 256 MiB
	automationCacheTTL      = 14 * 24 * time.Hour
)

// ResolvedBashCache is a concrete cache spec sent to gs-exec / self-hosted
// runners after server-side ${{ hashFiles(...) }} evaluation.
type ResolvedBashCache struct {
	Key         string   `json:"key"`
	RestoreKeys []string `json:"restore_keys,omitempty"`
	Paths       []string `json:"paths"`
}

// ServeCacheHTTP handles:
//   - GET /automation-cache/plan: returns resolved cache specs for the active bash run
//   - GET /automation-cache?key=<k>&restore_keys=<p1,p2>: streams cached .tar.gz
//   - PUT /automation-cache?key=<k>: stores .tar.gz in object store + cache table
func (s *AutomationRunService) ServeCacheHTTP(w http.ResponseWriter, r *http.Request) {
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

	sub := strings.TrimPrefix(r.URL.Path, "/automation-cache")
	switch {
	case r.Method == http.MethodGet && sub == "/plan":
		caches, err := s.resolveBashCaches(r.Context(), call.run, call.spec)
		if err != nil {
			writeArchiveError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"caches": caches})
	case r.Method == http.MethodGet && (sub == "" || sub == "/"):
		s.handleGetCache(w, r, call)
	case r.Method == http.MethodPut && (sub == "" || sub == "/"):
		s.handlePutCache(w, r, call)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *AutomationRunService) resolveBashCaches(ctx context.Context, run *storage.AutomationRun, spec automations.RunSpec) ([]ResolvedBashCache, error) {
	if spec.Automation.Action.Kind != automations.ActionBash || spec.Automation.Action.Bash == nil || len(spec.Automation.Action.Bash.Cache) == 0 {
		return nil, nil
	}
	bash := spec.Automation.Action.Bash
	var entries []storage.TreeEntry
	entriesLoaded := false
	loadEntries := func() ([]storage.TreeEntry, error) {
		if entriesLoaded {
			return entries, nil
		}
		entriesLoaded = true
		if s.Repository == nil {
			return nil, nil
		}
		rootTreeID := spec.DefinitionTree
		if rootTreeID == "" {
			commitID := run.DefinitionCommitID
			if (run.EventKind == automations.EventPush || run.EventKind == automations.EventTagCreated) && run.CommitID != "" {
				commitID = run.CommitID
			}
			if commitID != "" {
				var err error
				rootTreeID, err = s.Repository.RootTreeForCommit(ctx, commitID)
				if err != nil {
					return nil, err
				}
			}
		}
		if rootTreeID == "" {
			return nil, nil
		}
		list, err := s.Repository.ListTreeAtTree(ctx, rootTreeID, run.Folder)
		if errors.Is(err, storage.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		entries = list
		return entries, nil
	}

	folderPrefix := strings.TrimRight(run.Folder, "/") + "/"
	out := make([]ResolvedBashCache, 0, len(bash.Cache))
	for _, c := range bash.Cache {
		resolvedKey := c.Key
		if strings.Contains(resolvedKey, "hashFiles(") {
			treeEntries, err := loadEntries()
			if err != nil {
				return nil, grpcError(err)
			}
			resolvedKey = automations.HashFilesExpr.ReplaceAllStringFunc(resolvedKey, func(match string) string {
				sub := automations.HashFilesExpr.FindStringSubmatch(match)
				if len(sub) < 2 {
					return ""
				}
				patterns, err := automations.ParseHashFilesPatterns(sub[1])
				if err != nil {
					return ""
				}
				return computeHashFilesDigest(folderPrefix, treeEntries, patterns)
			})
		}
		resolvedKey = strings.TrimSpace(resolvedKey)
		if len(resolvedKey) > automations.MaxBashCacheKeyLen {
			resolvedKey = resolvedKey[:automations.MaxBashCacheKeyLen]
		}
		out = append(out, ResolvedBashCache{
			Key:         resolvedKey,
			RestoreKeys: append([]string(nil), c.RestoreKeys...),
			Paths:       append([]string(nil), c.Paths...),
		})
	}
	return out, nil
}

func computeHashFilesDigest(folderPrefix string, entries []storage.TreeEntry, patterns []string) string {
	type matchedFile struct {
		rel  string
		hash string
	}
	var matched []matchedFile
	for _, entry := range entries {
		if entry.Kind == "tree" || entry.Kind == "dir" || entry.Kind == "directory" || entry.ContentHash == "" {
			continue
		}
		rel := strings.TrimPrefix(entry.Path, folderPrefix)
		if rel == entry.Path {
			continue
		}
		for _, pat := range patterns {
			cleanPat := strings.TrimPrefix(path.Clean(pat), "/")
			ok, err := doublestar.Match(cleanPat, rel)
			if err == nil && ok {
				matched = append(matched, matchedFile{rel: rel, hash: entry.ContentHash})
				break
			}
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].rel < matched[j].rel })
	h := sha256.New()
	for _, item := range matched {
		fmt.Fprintf(h, "%s\x00%s\n", item.rel, item.hash)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func validateCacheKeyParam(key string) error {
	key = strings.TrimSpace(key)
	if key == "" || len(key) > automations.MaxBashCacheKeyLen || strings.ContainsAny(key, "\r\n\x00") || strings.Contains(key, "..") {
		return fmt.Errorf("invalid cache key")
	}
	return nil
}

func (s *AutomationRunService) handleGetCache(w http.ResponseWriter, r *http.Request, call *runCall) {
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	if err := validateCacheKeyParam(key); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var restoreKeys []string
	if raw := strings.TrimSpace(r.URL.Query().Get("restore_keys")); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				restoreKeys = append(restoreKeys, part)
			}
		}
	}
	meta, exact, err := s.Automations.LookupAutomationCache(r.Context(), call.run.Account, call.run.Folder, key, restoreKeys)
	if errors.Is(err, storage.ErrNotFound) {
		http.Error(w, "cache miss", http.StatusNotFound)
		return
	}
	if err != nil {
		writeArchiveError(w, grpcError(err))
		return
	}
	rc, err := s.Tree.Objects.Get(r.Context(), storage.AutomationCacheObjectKey(call.run.Account, meta.SHA256), 0, 0)
	if err != nil {
		writeArchiveError(w, grpcError(err))
		return
	}
	defer rc.Close()

	hitKind := "prefix"
	if exact {
		hitKind = "exact"
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("X-Cache-Hit", hitKind)
	w.Header().Set("X-Cache-Key", meta.Key)
	w.Header().Set("Content-Length", strconv.FormatInt(meta.SizeBytes, 10))
	_, _ = io.Copy(w, rc)
}

func (s *AutomationRunService) handlePutCache(w http.ResponseWriter, r *http.Request, call *runCall) {
	if automations.IsPreviewRun(*call.run, call.spec) {
		http.Error(w, "preview runs from unlanded changesets cannot write shared build caches", http.StatusForbidden)
		return
	}
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	if err := validateCacheKeyParam(key); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxAutomationCacheBytes+1))
	if err != nil {
		http.Error(w, "read cache body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if int64(len(data)) > maxAutomationCacheBytes {
		http.Error(w, fmt.Sprintf("cache exceeds %d MiB limit", maxAutomationCacheBytes>>20), http.StatusRequestEntityTooLarge)
		return
	}
	sum := sha256.Sum256(data)
	sumHex := hex.EncodeToString(sum[:])
	if err := s.Tree.Objects.Put(r.Context(), storage.AutomationCacheObjectKey(call.run.Account, sumHex), bytes.NewReader(data)); err != nil {
		http.Error(w, "store cache: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.Automations.PutAutomationCache(r.Context(), storage.AutomationCache{
		Account:   call.run.Account,
		Folder:    call.run.Folder,
		Key:       key,
		SHA256:    sumHex,
		SizeBytes: int64(len(data)),
		ExpiresAt: time.Now().UTC().Add(automationCacheTTL),
	}); err != nil {
		writeArchiveError(w, grpcError(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"key":        key,
		"sha256":     sumHex,
		"size_bytes": len(data),
	})
}

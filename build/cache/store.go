// Package cache defines the pluggable content-addressed build cache Store
// interface and provides three stdlib-only implementations: DiskStore (local
// CAS with LRU pruning), MemoryStore (hermetic in-memory CAS), and TieredStore
// (L1 local + L2 shared/remote CAS with read-through backfill).
package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"gitslice.io/gitslice/build/graph"
)

// StoreStats reports cached entry count and storage footprint.
type StoreStats struct {
	Root         string `json:"root"`
	ActionCount  int    `json:"action_count"`
	TotalBytes   int64  `json:"total_bytes"`
	ExportHashes int    `json:"export_hashes"`
}

// PruneResult summarizes a cache prune run (Blood-style 85% high-water LRU trim).
type PruneResult struct {
	Root         string `json:"root"`
	DryRun       bool   `json:"dry_run"`
	BudgetBytes  int64  `json:"budget_bytes"`
	BeforeBytes  int64  `json:"before_bytes"`
	AfterBytes   int64  `json:"after_bytes"`
	RemovedFiles int    `json:"removed_files"`
	Reclaimed    int64  `json:"reclaimed_bytes"`
}

// ValidateFullActionPut enforces the centralized cache-reuse write policy: a
// passing full-target entry may only be persisted when it represents complete
// target coverage backed by verified execution or equivalence with complete
// inputs and trace.
func ValidateFullActionPut(res *graph.ActionResult) error {
	dec := graph.EvaluateReuseWrite(graph.ReuseWriteRequest{
		Result: res,
	})
	if !dec.Allowed {
		return fmt.Errorf("%s: %s", dec.Code, dec.Reason)
	}
	return nil
}

// Store is the dependency-inverted interface for build action CAS storage,
// export-surface memoization, base-file snapshotting, and report history.
// Any local disk, in-memory, or remote RPC/object-store backend can implement
// Store without touching build/engine.
type Store interface {
	graph.ActionCacheLookup

	// Put persists a full-target ActionResult under scope and indexes its short
	// handle. Implementations MUST reject partial/unverified passing entries via
	// ValidateFullActionPut.
	Put(scope string, res *graph.ActionResult) error
	// PutTestCase persists an individual hermetic test-case verdict under its
	// per-test ActionKey without touching full-target LatestPassing baselines.
	PutTestCase(scope string, res *graph.ActionResult) error
	// LatestPassing returns the most recent verified full passing ActionResult
	// for target under scope (with read-only fallback to "main").
	LatestPassing(scope, target string) (*graph.ActionResult, bool)
	// LookupByHandleOrKey finds an ActionResult by full sha256 key, short
	// handle ("act_..."), or canonical target address.
	LookupByHandleOrKey(scope, ref string) (*graph.ActionResult, bool)
	// PromoteDraftToMain copies passing ActionResults from a draft scope to "main".
	PromoteDraftToMain(draftScope string) (int, error)

	// GetExportHash retrieves a memoized file export surface hash keyed by
	// (relPath, contentSHA256).
	GetExportHash(relPath, contentSHA256 string) (hash string, ok bool)
	// SetExportHash memoizes a computed file export surface hash.
	SetExportHash(relPath, contentSHA256, exportHash string)
	// FlushExportCache persists buffered export hash updates, if any.
	FlushExportCache() error

	// SaveBaseFile records a clean base source file snapshot as a fallback when
	// no VCS/workspace object cache is attached.
	SaveBaseFile(relPath string, data []byte)
	// LoadBaseFile reads a previously recorded clean base source snapshot.
	LoadBaseFile(relPath string) ([]byte, bool)
	// SaveBaseOwnership persists a file->target-addresses ownership map from a
	// clean base graph so deleted/renamed files still resolve former owners.
	SaveBaseOwnership(scope string, fileToTargets map[string][]string) error
	// LoadBaseOwnership loads the persisted base file->target ownership map.
	LoadBaseOwnership(scope string) map[string][]string

	// SaveLastReport stores the JSON-encoded last run report for `--last`/`--failed`,
	// namespaced by workspace identity and scope so multiple workspaces sharing a
	// cache directory never overwrite each other's last-run metadata.
	SaveLastReport(workspaceID, scope string, data []byte) error
	// LoadLastReport retrieves the JSON-encoded last run report for workspaceID and scope.
	LoadLastReport(workspaceID, scope string) ([]byte, bool)

	// WriteArtifactBundle writes a human-readable intermediate artifact bundle
	// (SUMMARY.md, output.log, action.json, inputs.json, trace.json, diagnostics.json,
	// tests.json) for any action result (passing, failing, partial, or uncached)
	// without affecting trusted cache lookups.
	WriteArtifactBundle(scope string, res *graph.ActionResult) (string, error)
	// ArtifactDir resolves a handle ("act_..."), full ActionKey, or target address
	// to its local human-readable artifact bundle directory, if present.
	ArtifactDir(scope, ref string) (string, bool)

	// Stats inspects the store's footprint.
	Stats() StoreStats
	// Prune trims oldest entries down to 85% of maxBytes (or clears when <= 0).
	Prune(maxBytes int64, dryRun bool) (PruneResult, error)
}

func sanitizeWorkspaceID(workspaceID string) string {
	ws := strings.TrimSpace(workspaceID)
	if ws == "" {
		return "default"
	}
	sum := sha256.Sum256([]byte(ws))
	return "ws_" + hex.EncodeToString(sum[:8])
}

// ActionHandle returns a short deterministic handle ("act_<12 hex>") for an ActionKey.
func ActionHandle(actionKey string) string {
	h := actionHex(actionKey)
	if len(h) > 12 {
		h = h[:12]
	}
	return "act_" + h
}

func isLowerHex(s string) bool {
	if len(s) < 4 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func actionHex(actionKey string) string {
	h := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(actionKey), "sha256:"))
	if isLowerHex(h) {
		return h
	}
	sum := sha256.Sum256([]byte(actionKey))
	return hex.EncodeToString(sum[:])
}

func parseHandleHex(ref string) (string, bool) {
	trimmed := strings.TrimSpace(ref)
	if !strings.HasPrefix(trimmed, "act_") {
		return "", false
	}
	h := strings.ToLower(strings.TrimPrefix(trimmed, "act_"))
	if !isLowerHex(h) {
		return "", false
	}
	return h, true
}

func canonicalScope(scope string) string {
	sc := strings.TrimSpace(scope)
	if sc == "" || sc == "main" {
		return "main"
	}
	return sc
}

const lowerHexDigits = "0123456789abcdef"

// sanitizeScope maps any scope string injectively onto a safe single filesystem
// path segment: [A-Za-z0-9-] pass through verbatim and every other byte
// (including '_', ':', '/', '.') is hex-escaped as "_XX". Distinct scopes can
// never collide.
func sanitizeScope(scope string) string {
	sc := canonicalScope(scope)
	if sc == "main" {
		return "main"
	}
	var b strings.Builder
	b.Grow(len(sc) + 8)
	for i := 0; i < len(sc); i++ {
		c := sc[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
			b.WriteByte(lowerHexDigits[c>>4])
			b.WriteByte(lowerHexDigits[c&0x0f])
		}
	}
	return b.String()
}

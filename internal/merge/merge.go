// Package merge provides deterministic, fail-safe language- and format-aware
// three-way auto-merge fallbacks (Go AST, JSON objects, YAML mappings) and
// structured conflict hunk enrichment with enclosing symbol lookup.
package merge

import (
	"path"
	"strings"
)

// TryAutoMerge attempts a deterministic, format-aware three-way merge when a
// line-level merge reported a conflict. It returns (merged, true) only when the
// result is provably conflict-free and re-validates cleanly; otherwise it
// returns (nil, false) so callers fall back safely to standard conflict markers.
func TryAutoMerge(filePath string, base, ours, theirs []byte) ([]byte, bool) {
	switch strings.ToLower(path.Ext(path.Base(filePath))) {
	case ".go":
		return mergeGoAST(filePath, base, ours, theirs)
	case ".json":
		return mergeJSON(base, ours, theirs)
	case ".yaml", ".yml":
		return mergeYAML(base, ours, theirs)
	default:
		return nil, false
	}
}

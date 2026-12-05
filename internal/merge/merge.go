// Package merge provides deterministic, fail-safe language- and format-aware
// three-way auto-merge fallbacks (Go AST, JSON, JSONC, YAML, TOML, Protobuf,
// go.mod, HCL/Terraform) and structured conflict hunk enrichment with
// enclosing symbol lookup.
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
	normPath := strings.ReplaceAll(filePath, "\\", "/")
	baseName := strings.ToLower(path.Base(normPath))
	if baseName == "go.mod" {
		return mergeGoMod(base, ours, theirs)
	}
	if isJSONCPath(normPath, baseName) {
		return mergeJSONC(base, ours, theirs)
	}
	switch strings.ToLower(path.Ext(baseName)) {
	case ".go":
		return mergeGoAST(filePath, base, ours, theirs)
	case ".json":
		return mergeJSON(base, ours, theirs)
	case ".yaml", ".yml":
		return mergeYAML(base, ours, theirs)
	case ".proto":
		return mergeProto(base, ours, theirs)
	case ".toml":
		return mergeTOML(base, ours, theirs)
	case ".tf", ".hcl", ".tfvars":
		return mergeHCL(base, ours, theirs)
	default:
		return nil, false
	}
}

func isJSONCPath(normPath, lowerBase string) bool {
	if strings.HasSuffix(lowerBase, ".jsonc") {
		return true
	}
	if lowerBase == "tsconfig.json" || lowerBase == "jsconfig.json" {
		return true
	}
	if strings.HasPrefix(lowerBase, "tsconfig.") && strings.HasSuffix(lowerBase, ".json") {
		return true
	}
	if strings.HasSuffix(lowerBase, ".json") {
		dir := strings.ToLower(path.Dir(normPath))
		if path.Base(dir) == ".vscode" {
			return true
		}
	}
	return false
}

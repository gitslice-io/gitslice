package workspace

import (
	"path"
	"strings"

	"gitslice.io/gitslice/core/paths"
)

// CleanGlobalPath normalizes a repository-global slash path.
func CleanGlobalPath(value string) (string, error) {
	value = strings.TrimSpace(strings.ReplaceAll(value, "\\", "/"))
	if value == "" {
		return "/", nil
	}
	if !strings.HasPrefix(value, "/") {
		value = "/" + value
	}
	cleaned := path.Clean(value)
	if cleaned == "." {
		return "/", nil
	}
	return cleaned, nil
}

// NormalizeRootPrefix normalizes a canonical slice folder prefix for flat
// workspaces (e.g. "/acme/app/" -> "/acme/app"). Returns "" for empty or "/".
func NormalizeRootPrefix(value string) string {
	trimmed := strings.TrimSpace(strings.ReplaceAll(value, "\\", "/"))
	if trimmed == "" {
		return ""
	}
	cleaned, err := CleanGlobalPath(trimmed)
	if err != nil || cleaned == "/" {
		return ""
	}
	return strings.TrimSuffix(cleaned, "/")
}

// DefaultLayout returns the default workspace layout and root prefix for a
// slice with includedPaths. Single-path non-root slices default to LayoutFlat;
// multi-path or root ("/") slices use LayoutNested.
func DefaultLayout(includedPaths []string) (layout string, rootPrefix string) {
	if len(includedPaths) == 1 {
		if prefix := NormalizeRootPrefix(includedPaths[0]); prefix != "" {
			return LayoutFlat, prefix
		}
	}
	return LayoutNested, ""
}

// EffectiveRootPrefix returns the canonical prefix stripped from global paths
// when ws uses LayoutFlat, or "" for legacy nested workspaces.
func EffectiveRootPrefix(ws Config) string {
	if ws.Layout != LayoutFlat {
		return ""
	}
	if prefix := NormalizeRootPrefix(ws.RootPrefix); prefix != "" {
		return prefix
	}
	if len(ws.IncludedPaths) == 1 {
		return NormalizeRootPrefix(ws.IncludedPaths[0])
	}
	return ""
}

// IsFlat reports whether ws maps a single-path slice directly onto the
// workspace root.
func IsFlat(ws Config) bool {
	return EffectiveRootPrefix(ws) != ""
}

// RelPath maps a repository-global path into its workspace-relative slash path,
// rejecting reserved .gs paths and paths outside ws.IncludedPaths.
// In flat workspaces, globalPath equal to EffectiveRootPrefix(ws) maps to "".
func RelPath(ws Config, globalPath string) (string, error) {
	cleaned, err := CleanGlobalPath(globalPath)
	if err != nil {
		return "", err
	}
	if err := EnsureNotReservedGsPath(cleaned); err != nil {
		return "", err
	}
	if !paths.InAnyPrefix(ws.IncludedPaths, cleaned) {
		return "", &OutsideSliceError{Path: globalPath}
	}
	if prefix := EffectiveRootPrefix(ws); prefix != "" {
		if cleaned == prefix {
			return "", nil
		}
		if strings.HasPrefix(cleaned, prefix+"/") {
			rel := strings.TrimPrefix(cleaned, prefix+"/")
			if err := EnsureNotReservedGsPath(rel); err != nil {
				return "", err
			}
			return rel, nil
		}
		return "", &OutsideSliceError{Path: globalPath}
	}
	rel := strings.TrimPrefix(cleaned, "/")
	if rel == "" {
		return "", &OutsideSliceError{Path: globalPath}
	}
	return rel, nil
}

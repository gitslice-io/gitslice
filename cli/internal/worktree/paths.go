package worktree

import (
	"fmt"
	"path"
	"strings"

	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// WorkspaceRef returns the WorkspaceRef identifier for ws.
func WorkspaceRef(ws workspace.Config) *corev1.WorkspaceRef {
	return &corev1.WorkspaceRef{Id: ws.Account + "/" + ws.Slice}
}

// CanonicalIncludedRoot normalizes an included slice root path.
func CanonicalIncludedRoot(value string) (string, error) {
	cleaned, err := workspace.CleanGlobalPath(value)
	if err != nil {
		return "", err
	}
	if cleaned == "/" {
		return "/", nil
	}
	return strings.TrimSuffix(cleaned, "/"), nil
}

// InputToGlobalPath resolves a user-supplied global or workspace-relative path
// to a canonical global path inside ws.
func InputToGlobalPath(ws workspace.Config, value string) (string, error) {
	value = strings.TrimSpace(value)
	if len(ws.IncludedPaths) == 0 {
		return "", fmt.Errorf("workspace has no included paths")
	}
	if value == "" || value == "." {
		if prefix := workspace.EffectiveRootPrefix(ws); prefix != "" {
			return prefix, nil
		}
		return CanonicalIncludedRoot(ws.IncludedPaths[0])
	}
	if strings.HasPrefix(value, "/") {
		globalPath, err := workspace.CleanGlobalPath(value)
		if err != nil {
			return "", err
		}
		if err := EnsureNotReservedGsPath(globalPath); err != nil {
			return "", err
		}
		if !paths.InAnyPrefix(ws.IncludedPaths, globalPath) {
			return "", UserError("outside_slice", "path is outside the workspace slice: "+model.FormatDepotPath(globalPath), "Use a path under the workspace's bound slice.")
		}
		return globalPath, nil
	}
	return RelativePathToGlobalPath(ws, value)
}

// RelativePathToGlobalPath resolves a workspace-relative path to a canonical
// global path inside ws.
//
// In flat single-path workspaces, value is unconditionally resolved beneath
// workspace.EffectiveRootPrefix(ws) without calling paths.FromWorkspacePath so
// subdirectories that share the account name cannot collide or be rejected.
func RelativePathToGlobalPath(ws workspace.Config, value string) (string, error) {
	value = strings.TrimSpace(strings.ReplaceAll(value, "\\", "/"))
	if len(ws.IncludedPaths) == 0 {
		return "", fmt.Errorf("workspace has no included paths")
	}
	if err := EnsureNotReservedGsPath(value); err != nil {
		return "", err
	}
	if prefix := workspace.EffectiveRootPrefix(ws); prefix != "" {
		rel := strings.TrimPrefix(value, "/")
		if rel != "" && rel != "." {
			cleanedPlain := path.Clean(rel)
			if cleanedPlain == ".." || strings.HasPrefix(cleanedPlain, "../") {
				return "", UserError("outside_slice", "path is outside the workspace slice: "+value, "Use a path under the workspace's bound slice.")
			}
		}
		cleanedRel := path.Clean("/" + rel)
		globalPath := prefix
		if cleanedRel != "/" {
			globalPath = prefix + cleanedRel
		}
		if err := EnsureNotReservedGsPath(globalPath); err != nil {
			return "", err
		}
		if !paths.InAnyPrefix(ws.IncludedPaths, globalPath) {
			return "", UserError("outside_slice", "path is outside the workspace slice: "+model.FormatDepotPath(globalPath), "Use a path under the workspace's bound slice.")
		}
		return globalPath, nil
	}
	canonicalRel, err := workspace.CleanGlobalPath(value)
	if err == nil && paths.InAnyPrefix(ws.IncludedPaths, canonicalRel) {
		if err := EnsureNotReservedGsPath(canonicalRel); err != nil {
			return "", err
		}
		return canonicalRel, nil
	}
	globalPath, err := paths.FromWorkspacePath(ws.IncludedPaths[0], value)
	if err != nil {
		return "", err
	}
	if err := EnsureNotReservedGsPath(globalPath); err != nil {
		return "", err
	}
	if !paths.InAnyPrefix(ws.IncludedPaths, globalPath) {
		return "", UserError("outside_slice", "path is outside the workspace slice: "+model.FormatDepotPath(globalPath), "Use a path under the workspace's bound slice.")
	}
	return globalPath, nil
}

// RelPath maps a canonical global path inside ws to its slash-separated
// workspace-relative path.
func RelPath(ws workspace.Config, globalPath string) (string, error) {
	rel, err := workspace.RelPath(ws, globalPath)
	if err != nil {
		return "", TranslateWorkspaceError(err)
	}
	return rel, nil
}

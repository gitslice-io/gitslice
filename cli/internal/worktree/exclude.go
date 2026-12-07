package worktree

import (
	"fmt"
	"path"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// InvalidExcludeError reports a malformed --exclude glob pattern.
type InvalidExcludeError struct {
	Pattern string
}

func (e *InvalidExcludeError) Error() string {
	return fmt.Sprintf("invalid --exclude pattern: %s", e.Pattern)
}

// ValidateExcludePatterns normalizes and validates --exclude glob patterns.
func ValidateExcludePatterns(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		p := strings.TrimSpace(strings.ReplaceAll(item, "\\", "/"))
		p = strings.TrimPrefix(p, "./")
		p = strings.TrimSuffix(p, "/")
		if p == "" {
			continue
		}
		if !doublestar.ValidatePattern(p) {
			return nil, &InvalidExcludeError{Pattern: item}
		}
		out = append(out, p)
	}
	return out, nil
}

// WorkspacePathCandidates returns normalized candidate forms of globalPath for
// matching user-supplied relative paths, workspace-root paths, or global paths.
func WorkspacePathCandidates(ws workspace.Config, globalPath string) []string {
	clean := path.Clean("/" + strings.TrimPrefix(strings.TrimSpace(globalPath), "/"))
	candidates := []string{clean, strings.TrimPrefix(clean, "/")}
	for _, inc := range ws.IncludedPaths {
		root := strings.TrimSuffix(path.Clean("/"+strings.TrimPrefix(strings.TrimSpace(inc), "/")), "/")
		if root == "" || root == "/" {
			continue
		}
		if strings.HasPrefix(clean, root+"/") {
			rel := strings.TrimPrefix(clean, root+"/")
			if rel != "" {
				candidates = append(candidates, rel)
			}
		}
	}
	return candidates
}

// MatchesAnyWorkspaceGlob reports whether globalPath matches any pattern in patterns.
func MatchesAnyWorkspaceGlob(ws workspace.Config, globalPath string, patterns []string) bool {
	if len(patterns) == 0 {
		return false
	}
	candidates := WorkspacePathCandidates(ws, globalPath)
	for _, pat := range patterns {
		cleanPat := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(strings.ReplaceAll(pat, "\\", "/")), "./"), "/")
		if cleanPat == "" {
			continue
		}
		for _, cand := range candidates {
			if cand == cleanPat || strings.HasPrefix(cand, cleanPat+"/") {
				return true
			}
			if ok, _ := doublestar.Match(cleanPat, cand); ok {
				return true
			}
		}
	}
	return false
}

// FilterExcludedEdits removes edits whose Path or OldPath matches any pattern.
func FilterExcludedEdits(ws workspace.Config, edits []*corev1.FileEdit, patterns []string) []*corev1.FileEdit {
	if len(patterns) == 0 || len(edits) == 0 {
		return edits
	}
	kept := make([]*corev1.FileEdit, 0, len(edits))
	for _, edit := range edits {
		if edit == nil {
			continue
		}
		if MatchesAnyWorkspaceGlob(ws, edit.Path, patterns) {
			continue
		}
		if edit.OldPath != "" && MatchesAnyWorkspaceGlob(ws, edit.OldPath, patterns) {
			continue
		}
		kept = append(kept, edit)
	}
	return kept
}

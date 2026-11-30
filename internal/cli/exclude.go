package cli

import (
	"path"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func validateExcludePatterns(raw []string) ([]string, error) {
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
			return nil, userError("invalid_exclude", "invalid --exclude pattern: "+item, "Use a path or glob such as design/draft.md or scratch/**.")
		}
		out = append(out, p)
	}
	return out, nil
}

func (r Runner) withExcludePatterns(raw []string) (Runner, error) {
	patterns, err := validateExcludePatterns(raw)
	if err != nil {
		return r, err
	}
	r.excludePatterns = patterns
	return r, nil
}

func filterExcludedWorkspaceEdits(ws WorkspaceConfig, found workspaceEdits, patterns []string) workspaceEdits {
	if len(patterns) == 0 || len(found.edits) == 0 {
		return found
	}
	kept := make([]*corev1.FileEdit, 0, len(found.edits))
	for _, edit := range found.edits {
		if edit == nil {
			continue
		}
		if matchesAnyWorkspaceGlob(ws, edit.Path, patterns) {
			continue
		}
		if edit.OldPath != "" && matchesAnyWorkspaceGlob(ws, edit.OldPath, patterns) {
			continue
		}
		kept = append(kept, edit)
	}
	found.edits = kept
	return found
}

// workspacePathCandidates returns normalized candidate forms of globalPath for
// matching user-supplied relative paths, workspace-root paths, or global paths.
func workspacePathCandidates(ws WorkspaceConfig, globalPath string) []string {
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

func matchesAnyWorkspaceGlob(ws WorkspaceConfig, globalPath string, patterns []string) bool {
	if len(patterns) == 0 {
		return false
	}
	candidates := workspacePathCandidates(ws, globalPath)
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

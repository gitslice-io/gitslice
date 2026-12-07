package cli

import (
	"errors"

	"gitslice.io/gitslice/cli/internal/worktree"
)

func validateExcludePatterns(raw []string) ([]string, error) {
	patterns, err := worktree.ValidateExcludePatterns(raw)
	if err != nil {
		var invalid *worktree.InvalidExcludeError
		if errors.As(err, &invalid) {
			return nil, userError("invalid_exclude", invalid.Error(), "Use a path or glob such as design/draft.md or scratch/**.")
		}
		return nil, err
	}
	return patterns, nil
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
	found.edits = worktree.FilterExcludedEdits(ws, found.edits, patterns)
	return found
}

func workspacePathCandidates(ws WorkspaceConfig, globalPath string) []string {
	return worktree.WorkspacePathCandidates(ws, globalPath)
}

func matchesAnyWorkspaceGlob(ws WorkspaceConfig, globalPath string, patterns []string) bool {
	return worktree.MatchesAnyWorkspaceGlob(ws, globalPath, patterns)
}

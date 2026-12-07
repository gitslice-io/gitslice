package worktree

import (
	"context"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// AncestorGuidesDirName is the subdirectory under .gs/ holding read-only
// ancestor agent guides fetched from parent folders outside the slice.
const AncestorGuidesDirName = "ancestor-guides"

var ancestorGuideFileNames = []string{"AGENTS.md", "CLAUDE.md"}

// AncestorAgentGuide describes an ancestor AGENTS.md or CLAUDE.md fetched from
// a parent directory outside the slice and materialized read-only under
// .gs/ancestor-guides/.
type AncestorAgentGuide struct {
	LocalPath  string `json:"local_path"`
	SourcePath string `json:"source_path"`
}

// AncestorGuideDirs returns strict ancestor directories outside includedPaths,
// ordered top-down (shallowest first, then lexicographically).
//
// Root-level slices (covering "/" or a single top-level segment such as
// "/gitslice") return nil so they incur zero extra ReadFile RPCs.
// Any ancestor directory already covered by another included path in the slice
// is excluded because its files are already hydrated in the workspace.
func AncestorGuideDirs(includedPaths []string) []string {
	if len(includedPaths) == 0 {
		return nil
	}
	normalized := make([]string, 0, len(includedPaths))
	for _, raw := range includedPaths {
		p := cleanAncestorPath(raw)
		if p == "" {
			continue
		}
		if p == "/" {
			return nil
		}
		normalized = append(normalized, p)
	}
	if len(normalized) == 0 {
		return nil
	}

	seen := make(map[string]struct{})
	var dirs []string
	for _, inc := range normalized {
		trimmed := strings.TrimPrefix(inc, "/")
		segs := strings.Split(trimmed, "/")
		// Single-segment root-level slices (e.g. "/gitslice") are not nested
		// under a parent folder inside an account; skip to keep zero overhead.
		if len(segs) <= 1 {
			continue
		}
		// Walk strict ancestors from "/" down to the immediate parent folder.
		for depth := 0; depth < len(segs); depth++ {
			dir := "/"
			if depth > 0 {
				dir = "/" + strings.Join(segs[:depth], "/")
			}
			if _, ok := seen[dir]; ok {
				continue
			}
			if isPathCoveredByIncluded(dir, normalized) {
				continue
			}
			seen[dir] = struct{}{}
			dirs = append(dirs, dir)
		}
	}
	sort.Slice(dirs, func(i, j int) bool {
		di := ancestorPathDepth(dirs[i])
		dj := ancestorPathDepth(dirs[j])
		if di != dj {
			return di < dj
		}
		return dirs[i] < dirs[j]
	})
	return dirs
}

// AncestorGuideCandidatePaths returns deduplicated canonical file paths
// (AGENTS.md and CLAUDE.md) to probe across all ancestor directories.
func AncestorGuideCandidatePaths(includedPaths []string) []string {
	dirs := AncestorGuideDirs(includedPaths)
	if len(dirs) == 0 {
		return nil
	}
	out := make([]string, 0, len(dirs)*len(ancestorGuideFileNames))
	for _, dir := range dirs {
		for _, name := range ancestorGuideFileNames {
			out = append(out, path.Join(dir, name))
		}
	}
	return out
}

func cleanAncestorPath(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	if s == "" {
		return ""
	}
	cleaned := path.Clean("/" + strings.TrimPrefix(s, "/"))
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func isPathCoveredByIncluded(dir string, included []string) bool {
	for _, inc := range included {
		if inc == "/" || dir == inc || strings.HasPrefix(dir, inc+"/") {
			return true
		}
	}
	return false
}

func ancestorPathDepth(p string) int {
	if p == "/" {
		return 0
	}
	return strings.Count(strings.Trim(p, "/"), "/") + 1
}

// HydrateAncestorAgentGuides discovers ancestor AGENTS.md / CLAUDE.md files
// via RepositoryService.ReadFile (best-effort; NotFound, PermissionDenied, and
// transport errors are silently skipped) and materializes them read-only (0444)
// under <workspaceRoot>/.gs/ancestor-guides/<relpath>.
func HydrateAncestorAgentGuides(
	ctx context.Context,
	repo corev1.RepositoryServiceClient,
	workspaceRoot string,
	commitID string,
	includedPaths []string,
) []AncestorAgentGuide {
	candidates := AncestorGuideCandidatePaths(includedPaths)
	if len(candidates) == 0 || repo == nil || strings.TrimSpace(workspaceRoot) == "" {
		return nil
	}

	type fetchedGuide struct {
		sourcePath string
		relPath    string
		data       []byte
	}
	var fetched []fetchedGuide
	for _, candidate := range candidates {
		if ctx.Err() != nil {
			break
		}
		resp, err := repo.ReadFile(ctx, &corev1.ReadFileRequest{
			CommitId: commitID,
			Path:     candidate,
		})
		if err != nil || resp == nil {
			// Strictly best-effort: NotFound, PermissionDenied, Unauthenticated,
			// Unimplemented, or any read failure simply skips this ancestor file.
			continue
		}
		rel := strings.TrimPrefix(candidate, "/")
		if rel == "" || !IsSafeAncestorRelPath(rel) {
			continue
		}
		fetched = append(fetched, fetchedGuide{
			sourcePath: candidate,
			relPath:    rel,
			data:       resp.GetData(),
		})
	}

	guidesRoot := filepath.Join(workspaceRoot, ".gs", AncestorGuidesDirName)
	if len(fetched) == 0 {
		removeReadOnlyTree(guidesRoot)
		return nil
	}

	if err := os.MkdirAll(guidesRoot, 0o755); err != nil {
		return nil
	}

	desired := make(map[string]struct{}, len(fetched))
	materialized := make([]AncestorAgentGuide, 0, len(fetched))
	for _, item := range fetched {
		destPath, ok := SafeJoinUnder(guidesRoot, item.relPath)
		if !ok {
			continue
		}
		if err := WriteReadOnlyGuideFile(destPath, item.data); err != nil {
			continue
		}
		desired[filepath.Clean(destPath)] = struct{}{}
		materialized = append(materialized, AncestorAgentGuide{
			LocalPath:  path.Join(".gs", AncestorGuidesDirName, item.relPath),
			SourcePath: item.sourcePath,
		})
	}

	pruneStaleAncestorGuides(guidesRoot, desired)
	return materialized
}

// IsSafeAncestorRelPath validates that rel is a clean, non-escaping relative slash path.
func IsSafeAncestorRelPath(rel string) bool {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.ContainsRune(rel, '\x00') {
		return false
	}
	cleaned := path.Clean(rel)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return false
	}
	return cleaned == rel
}

// SafeJoinUnder joins relSlash under baseDir and verifies the result stays inside baseDir.
func SafeJoinUnder(baseDir, relSlash string) (string, bool) {
	if !IsSafeAncestorRelPath(relSlash) {
		return "", false
	}
	baseClean := filepath.Clean(baseDir)
	joined := filepath.Clean(filepath.Join(baseClean, filepath.FromSlash(relSlash)))
	rel, err := filepath.Rel(baseClean, joined)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return joined, true
}

// WriteReadOnlyGuideFile atomically writes data to destPath with mode 0444.
func WriteReadOnlyGuideFile(destPath string, data []byte) error {
	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".ancestor-guide-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Chmod(tmpPath, 0o644)
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o444); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		// On some platforms overwriting a 0444 file requires making it writable first.
		_ = os.Chmod(destPath, 0o644)
		if err := os.Rename(tmpPath, destPath); err != nil {
			return err
		}
	}
	cleanupTmp = false
	return os.Chmod(destPath, 0o444)
}

func pruneStaleAncestorGuides(guidesRoot string, desired map[string]struct{}) {
	var dirs []string
	_ = filepath.WalkDir(guidesRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		cleaned := filepath.Clean(p)
		if cleaned == filepath.Clean(guidesRoot) {
			return nil
		}
		if d.IsDir() {
			dirs = append(dirs, cleaned)
			return nil
		}
		if _, keep := desired[cleaned]; !keep {
			_ = os.Chmod(cleaned, 0o644)
			_ = os.Remove(cleaned)
		}
		return nil
	})
	// Remove empty subdirectories deepest-first.
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Remove(dirs[i])
	}
}

func removeReadOnlyTree(root string) {
	if _, err := os.Stat(root); err != nil {
		return
	}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			_ = os.Chmod(p, 0o644)
		}
		return nil
	})
	_ = os.RemoveAll(root)
}

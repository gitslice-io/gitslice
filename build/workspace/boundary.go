package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// CheckPathInSlice verifies that targetPath resolves inside workspaceRoot
// (following symlinks when the path exists on disk) and does not traverse
// outside the slice boundary.
func CheckPathInSlice(workspaceRoot, targetPath string) error {
	rootAbs, err := canonicalDir(workspaceRoot)
	if err != nil {
		return fmt.Errorf("resolve slice root: %w", err)
	}
	candidate := targetPath
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(rootAbs, filepath.FromSlash(candidate))
	}
	cleanCand := filepath.Clean(candidate)
	if !isWithinDir(rootAbs, cleanCand) {
		return fmt.Errorf("path %q escapes slice root %q", targetPath, rootAbs)
	}
	if resolved, rerr := filepath.EvalSymlinks(cleanCand); rerr == nil {
		if !isWithinDir(rootAbs, filepath.Clean(resolved)) {
			return fmt.Errorf("symlink %q resolves outside slice root (%q)", targetPath, resolved)
		}
	}
	return nil
}

// FindEscapingSymlinks inspects relPaths inside workspaceRoot and returns any
// relative paths that are symlinks (or traverse symlinks) resolving outside
// workspaceRoot.
func FindEscapingSymlinks(workspaceRoot string, relPaths []string) []string {
	rootAbs, err := canonicalDir(workspaceRoot)
	if err != nil {
		return nil
	}
	var escaped []string
	seen := make(map[string]bool)
	for _, rel := range relPaths {
		norm := normRel(rel)
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		abs := filepath.Join(rootAbs, filepath.FromSlash(norm))
		if !isWithinDir(rootAbs, filepath.Clean(abs)) {
			escaped = append(escaped, norm)
			continue
		}
		info, lerr := os.Lstat(abs)
		if lerr != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, rerr := os.Readlink(abs)
			if rerr != nil || filepath.IsAbs(linkTarget) {
				escaped = append(escaped, norm)
				continue
			}
			resolved, eerr := filepath.EvalSymlinks(abs)
			if eerr != nil {
				// Check lexical target for dangling symlinks so escaping dangling
				// symlinks are also caught.
				lex := filepath.Clean(filepath.Join(filepath.Dir(abs), linkTarget))
				if !isWithinDir(rootAbs, lex) {
					escaped = append(escaped, norm)
				}
				continue
			}
			if !isWithinDir(rootAbs, filepath.Clean(resolved)) {
				escaped = append(escaped, norm)
			}
			continue
		}
		// Also check parent directory symlinks.
		if resolved, eerr := filepath.EvalSymlinks(abs); eerr == nil {
			if !isWithinDir(rootAbs, filepath.Clean(resolved)) {
				escaped = append(escaped, norm)
			}
		}
	}
	sort.Strings(escaped)
	return escaped
}

func canonicalDir(dir string) (string, error) {
	abs, err := filepath.Abs(strings.TrimSpace(dir))
	if err != nil {
		return "", err
	}
	if realPath, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		return filepath.Clean(realPath), nil
	}
	return filepath.Clean(abs), nil
}

func isWithinDir(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	rel = filepath.ToSlash(rel)
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, "../") && !filepath.IsAbs(rel)
}

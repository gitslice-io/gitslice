package workspace

import (
	"bytes"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
)

// GitProvider implements Provider for standard Git repositories using `git`
// to detect dirty/untracked files against HEAD (including from subdirectories)
// and read HEAD file blobs for early-cutoff, definition-level reachability, and
// spec-integrity auditing.
type GitProvider struct{}

var _ Provider = GitProvider{}

func resolveGitContext(workspaceRoot string) (topLevel, subPrefix string, ok bool) {
	topCmd := exec.Command("git", "rev-parse", "--show-toplevel")
	topCmd.Dir = workspaceRoot
	out, err := topCmd.Output()
	if err != nil {
		return "", "", false
	}
	rawTop := strings.TrimSpace(string(out))
	if rawTop == "" {
		return "", "", false
	}
	topCanon, err := filepath.EvalSymlinks(rawTop)
	if err != nil {
		topCanon, err = filepath.Abs(rawTop)
		if err != nil {
			return "", "", false
		}
	}
	wsCanon, err := filepath.EvalSymlinks(workspaceRoot)
	if err != nil {
		wsCanon, err = filepath.Abs(workspaceRoot)
		if err != nil {
			return "", "", false
		}
	}
	rel, err := filepath.Rel(topCanon, wsCanon)
	if err != nil {
		return "", "", false
	}
	rel = filepath.ToSlash(rel)
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return "", "", false
	}
	if rel == "." {
		rel = ""
	}
	return topCanon, rel, true
}

func mapPathFromGitRoot(subPrefix, topRel string) (string, bool) {
	norm := normRel(topRel)
	if norm == "" {
		return "", false
	}
	if subPrefix == "" {
		return norm, true
	}
	prefix := subPrefix + "/"
	if !strings.HasPrefix(norm, prefix) {
		return "", false
	}
	return strings.TrimPrefix(norm, prefix), true
}

func (GitProvider) LoadMetadata(workspaceRoot string) (Metadata, error) {
	topLevel, subPrefix, ok := resolveGitContext(workspaceRoot)
	if !ok {
		return Metadata{}, nil
	}
	cmd := exec.Command("git", "status", "--porcelain=v1", "-uall", "-z")
	cmd.Dir = topLevel
	out, err := cmd.Output()
	if err != nil {
		// Fail closed: corrupt .git/index or git failure must NOT report DiffVerified=true.
		return Metadata{DiffVerified: false}, err
	}
	changed := make(map[string]bool)
	parts := bytes.Split(out, []byte{0})
	for i := 0; i < len(parts); i++ {
		entry := parts[i]
		if len(entry) < 4 {
			continue
		}
		status := string(entry[:2])
		if rel, inScope := mapPathFromGitRoot(subPrefix, string(entry[3:])); inScope {
			changed[rel] = true
		}
		// Renamed or copied entries carry the original path in the next NUL slot.
		// Retain the original path on renames so CaptureSnapshot observes its
		// deletion and maps it to its former owner; leave copy sources intact.
		if strings.ContainsAny(status, "RC") && i+1 < len(parts) {
			i++
			if strings.Contains(status, "R") {
				if orig, inScope := mapPathFromGitRoot(subPrefix, string(parts[i])); inScope {
					changed[orig] = true
				}
			}
		}
	}
	baseCommit := ""
	headCmd := exec.Command("git", "rev-parse", "--verify", "HEAD")
	headCmd.Dir = topLevel
	if headOut, herr := headCmd.Output(); herr == nil {
		baseCommit = strings.TrimSpace(string(headOut))
	}
	return Metadata{
		ChangedHint:  changed,
		DiffVerified: true,
		BaseCommit:   baseCommit,
	}, nil
}

func (GitProvider) ReadBaseBlob(workspaceRoot, relPath, _ string) ([]byte, bool) {
	topLevel, subPrefix, ok := resolveGitContext(workspaceRoot)
	if !ok {
		return nil, false
	}
	rel := normRel(relPath)
	if rel == "" {
		return nil, false
	}
	topRel := rel
	if subPrefix != "" {
		topRel = path.Join(subPrefix, rel)
	}
	cmd := exec.Command("git", "show", "HEAD:"+topRel)
	cmd.Dir = topLevel
	out, err := cmd.Output()
	if err != nil {
		return nil, false
	}
	return out, true
}

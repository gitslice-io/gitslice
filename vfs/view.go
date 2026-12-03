package vfs

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"gitslice.io/gitslice/core/paths"
	"gitslice.io/gitslice/core/treestore"
)

// View is a path-scoped projection ("slice") over a Versioned File System.
//
// All reads, diffs, history walks, blames, and commits through View are
// strictly confined to its configured Prefixes.
type View struct {
	fs       *FS
	prefixes []string
}

// View returns a path-scoped projection restricted to prefixes.
func (fs *FS) View(prefixes ...string) (*View, error) {
	if len(prefixes) == 0 {
		return nil, fmt.Errorf("%w: at least one prefix is required", ErrInvalidPath)
	}
	norm, err := normalizePrefixes(prefixes)
	if err != nil {
		return nil, err
	}
	return &View{fs: fs, prefixes: norm}, nil
}

// Prefixes returns a copy of the canonical path prefixes included in this View.
func (v *View) Prefixes() []string {
	out := make([]string, len(v.prefixes))
	copy(out, v.prefixes)
	return out
}

// Contains reports whether rawPath falls within the View's allowed prefixes.
func (v *View) Contains(rawPath string) bool {
	p, err := canonicalPath(rawPath)
	if err != nil {
		return false
	}
	return paths.InAnyPrefix(v.prefixes, p)
}

func (v *View) requireInScope(rawPath string) (string, error) {
	p, err := canonicalPath(rawPath)
	if err != nil {
		return "", err
	}
	if !paths.InAnyPrefix(v.prefixes, p) {
		return "", fmt.Errorf("%w: %s", ErrScopeViolation, p)
	}
	return p, nil
}

// Stat returns tree metadata for rawPath at rev if it falls inside the View.
func (v *View) Stat(ctx context.Context, rev, rawPath string) (*treestore.TreeEntry, error) {
	p, err := v.requireInScope(rawPath)
	if err != nil {
		return nil, err
	}
	return v.fs.Stat(ctx, rev, p)
}

// ReadFile reads rawPath at rev if it falls inside the View.
func (v *View) ReadFile(ctx context.Context, rev, rawPath string) ([]byte, *treestore.FileEntry, error) {
	p, err := v.requireInScope(rawPath)
	if err != nil {
		return nil, nil, err
	}
	return v.fs.ReadFile(ctx, rev, p)
}

// ListFiles returns all files visible inside the View at rev.
func (v *View) ListFiles(ctx context.Context, rev string) ([]treestore.FileEntry, error) {
	seen := map[string]bool{}
	var out []treestore.FileEntry
	for _, prefix := range v.prefixes {
		entries, err := v.fs.ListFiles(ctx, rev, prefix)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			return nil, err
		}
		for _, e := range entries {
			if !seen[e.Path] {
				seen[e.Path] = true
				out = append(out, e)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// Diff returns structural differences inside the View between oldRev and newRev.
func (v *View) Diff(ctx context.Context, oldRev, newRev string) (*TreeDiff, error) {
	td, err := v.fs.Diff(ctx, oldRev, newRev, "/")
	if err != nil {
		return nil, err
	}
	filtered := &TreeDiff{
		OldCommitID: td.OldCommitID,
		NewCommitID: td.NewCommitID,
	}
	for _, e := range td.Changed {
		if paths.InAnyPrefix(v.prefixes, e.Path) {
			filtered.Changed = append(filtered.Changed, e)
		}
	}
	for _, r := range td.Removed {
		if paths.InAnyPrefix(v.prefixes, r) {
			filtered.Removed = append(filtered.Removed, r)
		}
	}
	for _, ch := range td.Changes {
		if paths.InAnyPrefix(v.prefixes, ch.Path) || (ch.PreviousPath != "" && paths.InAnyPrefix(v.prefixes, ch.PreviousPath)) {
			filtered.Changes = append(filtered.Changes, ch)
		}
	}
	return filtered, nil
}

// Log lists commits that touched at least one path inside the View.
func (v *View) Log(ctx context.Context, q LogQuery) (CommitPage, error) {
	if strings.TrimSpace(q.Path) != "" {
		if _, err := v.requireInScope(q.Path); err != nil {
			return CommitPage{}, err
		}
	}
	q.Prefixes = v.Prefixes()
	return v.fs.Log(ctx, q)
}

// Blame computes line-level attribution for rawPath inside the View.
func (v *View) Blame(ctx context.Context, rev, rawPath string) (*BlameResult, error) {
	p, err := v.requireInScope(rawPath)
	if err != nil {
		return nil, err
	}
	return v.fs.Blame(ctx, rev, p)
}

// Commit lands edits restricted to the View's prefixes.
func (v *View) Commit(ctx context.Context, req CommitRequest) (CommitResult, error) {
	req.AllowedPrefixes = v.Prefixes()
	return v.fs.Commit(ctx, req)
}

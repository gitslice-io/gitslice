package history

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/core/diffutil"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// WorkingFile describes a local file in a workspace snapshot.
type WorkingFile = worktree.WorkingFile

// WorkingFileReader reads the bytes of a WorkingFile from disk or cache.
type WorkingFileReader func(file WorkingFile, cache *clientcache.ObjectCache) ([]byte, error)

// PathChange is one changed path of a workspace, as gs status and
// gs diff --stat show it.
type PathChange struct {
	Path    string `json:"path"`
	Kind    string `json:"kind"` // added, modified, deleted, renamed
	OldPath string `json:"old_path,omitempty"`
	// Lines added and removed. Counted only when both sides are on this
	// machine (a lazy workspace may not have fetched the base); a binary file
	// is never counted.
	Added   int  `json:"lines_added,omitempty"`
	Removed int  `json:"lines_removed,omitempty"`
	Counted bool `json:"lines_counted"`
	Binary  bool `json:"binary,omitempty"`
}

// SummarizeChanges labels each edit against base and counts its lines from
// content already on this machine; it never reads from the server.
func SummarizeChanges(edits []*corev1.FileEdit, base workspace.BaseSnapshot, current map[string]WorkingFile, cache *clientcache.ObjectCache, readFile WorkingFileReader) []PathChange {
	if readFile == nil {
		readFile = defaultReadWorkingFile
	}
	baseData := func(p string) ([]byte, bool) {
		file, ok := base.Files[p]
		if !ok {
			return nil, true
		}
		if cache == nil || !cache.Exists(file.ContentHash) {
			return nil, false
		}
		data, err := cache.Read(file.ContentHash)
		return data, err == nil
	}
	currentData := func(p string) ([]byte, bool) {
		file, ok := current[p]
		if !ok {
			return nil, true
		}
		if file.AbsPath == "" && (cache == nil || !cache.Exists(file.ContentHash)) {
			return nil, false
		}
		data, err := readFile(file, cache)
		return data, err == nil
	}

	var out []PathChange
	for _, edit := range edits {
		if edit == nil || edit.Op == "mkdir" {
			continue
		}
		change := PathChange{Path: edit.Path}
		oldPath := edit.Path
		switch edit.Op {
		case "delete":
			change.Kind = "deleted"
		case "rename":
			change.Kind = "renamed"
			change.OldPath = edit.OldPath
			oldPath = edit.OldPath
		default:
			if _, ok := base.Files[edit.Path]; ok {
				change.Kind = "modified"
			} else {
				change.Kind = "added"
			}
		}
		oldData, oldOK := baseData(oldPath)
		newData, newOK := currentData(edit.Path)
		if edit.Op == "delete" {
			newData, newOK = nil, true
		}
		if oldOK && newOK {
			change.Added, change.Removed, change.Binary = diffutil.LineStats(oldData, newData)
			change.Counted = !change.Binary
		}
		out = append(out, change)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// PrintChangeSummary writes one line per change: its kind, path and line counts.
func PrintChangeSummary(w io.Writer, changes []PathChange, indent string, color bool) {
	kindWidth := 0
	pathWidth := 0
	for _, c := range changes {
		kindWidth = max(kindWidth, len(c.Kind))
		pathWidth = max(pathWidth, len(changeLabel(c)))
	}
	for _, c := range changes {
		label := changeLabel(c)
		counts := changeCounts(c, color)
		pad := ""
		if counts != "" {
			pad = strings.Repeat(" ", pathWidth-len(label)) + "  "
		}
		fmt.Fprintf(w, "%s%-*s  %s%s%s\n", indent, kindWidth, c.Kind, clibase.Colorize(color, clibase.AnsiBlue, label), pad, counts)
	}
}

func changeLabel(c PathChange) string {
	if c.Kind == "renamed" && c.OldPath != "" {
		return c.OldPath + " -> " + c.Path
	}
	return c.Path
}

func changeCounts(c PathChange, color bool) string {
	switch {
	case c.Binary:
		return "binary"
	case !c.Counted:
		return ""
	case c.Added == 0 && c.Removed == 0:
		return ""
	}
	var parts []string
	if c.Added > 0 {
		parts = append(parts, clibase.Colorize(color, clibase.AnsiGreen, fmt.Sprintf("+%d", c.Added)))
	}
	if c.Removed > 0 {
		parts = append(parts, clibase.Colorize(color, clibase.AnsiRed, fmt.Sprintf("-%d", c.Removed)))
	}
	return strings.Join(parts, " ")
}

// ChangeTotals sums the counted lines, and says how many changes were not
// counted.
func ChangeTotals(changes []PathChange) (added, removed, uncounted int) {
	for _, c := range changes {
		if c.Counted {
			added += c.Added
			removed += c.Removed
		} else if !c.Binary {
			uncounted++
		}
	}
	return added, removed, uncounted
}

// ChangeHeadline formats "3 changed path(s), +12 -4" (the counts only when
// some lines were counted).
func ChangeHeadline(changes []PathChange) string {
	line := fmt.Sprintf("%d changed path(s)", len(changes))
	added, removed, _ := ChangeTotals(changes)
	if added > 0 || removed > 0 {
		line += fmt.Sprintf(", +%d -%d", added, removed)
	}
	return line
}

func defaultReadWorkingFile(file WorkingFile, cache *clientcache.ObjectCache) ([]byte, error) {
	if file.AbsPath != "" {
		if workspace.IsSymlinkMode(file.Mode) {
			target, err := os.Readlink(file.AbsPath)
			if err != nil {
				return nil, err
			}
			return []byte(target), nil
		}
		data, err := os.ReadFile(file.AbsPath)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && file.ContentHash != "" && cache != nil && cache.Exists(file.ContentHash) {
				return cache.Read(file.ContentHash)
			}
			return nil, err
		}
		return data, nil
	}
	if cache == nil || file.ContentHash == "" {
		return nil, os.ErrNotExist
	}
	return cache.Read(file.ContentHash)
}

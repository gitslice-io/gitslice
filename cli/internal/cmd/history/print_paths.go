package history

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
)

// PrintIndentedPaths writes each path prefixed with indent, or "<indent>none" when empty.
func PrintIndentedPaths(w io.Writer, paths []string, indent string) {
	if len(paths) == 0 {
		fmt.Fprintln(w, indent+"none")
		return
	}
	for _, p := range paths {
		fmt.Fprintln(w, indent+p)
	}
}

// PrintPathListColor writes each path on its own line, optionally colorized.
func PrintPathListColor(w io.Writer, paths []string, color bool) {
	for _, p := range paths {
		fmt.Fprintln(w, clibase.Colorize(color, clibase.AnsiBlue, p))
	}
}

// PrintPathStatColor writes a changed-path count header followed by indented paths.
func PrintPathStatColor(w io.Writer, paths []string, color bool) {
	fmt.Fprintf(w, "%d changed path(s)\n", len(paths))
	PrintIndentedPathsColor(w, paths, "  ", color)
}

// PrintUnifiedDiffStatColor prints a compact per-file diffstat with added and
// removed line counts derived from unified diff text, falling back to plain
// path names for entries without diff hunks (e.g. truncated diffs).
func PrintUnifiedDiffStatColor(w io.Writer, paths []string, diffText string, color bool) {
	changes := ParseUnifiedDiffStats(paths, diffText)
	if len(changes) == 0 {
		PrintPathStatColor(w, paths, color)
		return
	}
	fmt.Fprintln(w, ChangeHeadline(changes))
	PrintChangeSummary(w, changes, "  ", color)
}

// ParseUnifiedDiffStats extracts per-path addition/deletion/binary stats from unified diff text.
func ParseUnifiedDiffStats(paths []string, diffText string) []PathChange {
	byPath := map[string]*PathChange{}
	order := make([]string, 0, len(paths))
	ensure := func(p string) *PathChange {
		p = strings.TrimSpace(p)
		if p == "" {
			return nil
		}
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		if existing, ok := byPath[p]; ok {
			return existing
		}
		c := &PathChange{Path: p, Kind: "modified"}
		byPath[p] = c
		order = append(order, p)
		return c
	}
	for _, p := range paths {
		ensure(p)
	}
	var cur *PathChange
	inHunk := false
	for _, line := range strings.Split(diffText, "\n") {
		if strings.HasPrefix(line, "diff --git a/") {
			inHunk = false
			rest := strings.TrimPrefix(line, "diff --git a/")
			if idx := strings.LastIndex(rest, " b/"); idx >= 0 {
				p := rest[idx+3:]
				cur = ensure(p)
			} else {
				cur = nil
			}
			continue
		}
		if cur == nil {
			continue
		}
		switch {
		case strings.HasPrefix(line, "new file mode "):
			cur.Kind = "added"
		case strings.HasPrefix(line, "deleted file mode "):
			cur.Kind = "deleted"
		case strings.HasPrefix(line, "Binary files "):
			cur.Binary = true
			cur.Counted = false
			inHunk = false
		case strings.HasPrefix(line, "Diff too large to render:"):
			cur.Counted = false
			inHunk = false
		case strings.HasPrefix(line, "@@ "):
			inHunk = true
			if !cur.Binary {
				cur.Counted = true
			}
		case inHunk && strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++ "):
			cur.Added++
		case inHunk && strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "--- "):
			cur.Removed++
		}
	}
	if len(order) == 0 {
		return nil
	}
	sort.Strings(order)
	out := make([]PathChange, 0, len(order))
	for _, p := range order {
		out = append(out, *byPath[p])
	}
	return out
}

// PrintIndentedPathsColor writes indented paths, optionally colorized, or "<indent>none" when empty.
func PrintIndentedPathsColor(w io.Writer, paths []string, indent string, color bool) {
	if len(paths) == 0 {
		fmt.Fprintln(w, indent+"none")
		return
	}
	for _, p := range paths {
		fmt.Fprintln(w, indent+clibase.Colorize(color, clibase.AnsiBlue, p))
	}
}

// RenderUnifiedDiff compacts whole-file hunks to contextLines and applies ANSI color when enabled.
func RenderUnifiedDiff(diffText string, contextLines int, color bool) string {
	return clibase.ColorUnifiedDiff(CompactUnifiedDiff(diffText, contextLines), color)
}

// WriteDiffOutput compacts and optionally colorizes diffText before writing it to w.
func WriteDiffOutput(w io.Writer, diffText string, diffCtx clibase.DiffContext, color bool) error {
	_, err := io.WriteString(w, RenderUnifiedDiff(diffText, diffCtx.Lines(), color))
	return err
}

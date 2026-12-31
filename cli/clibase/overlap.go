package clibase

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/model"
)

// OverlapWarningOutput is the canonical structured representation of an
// advisory peer draft overlap warning shared across workspace, changeset,
// history, and intent commands for JSON serialization, deduplication, and
// compact/verbose terminal rendering.
type OverlapWarningOutput struct {
	Kind         string   `json:"kind"`
	ID           string   `json:"id"`
	Owner        string   `json:"owner,omitempty"`
	Pattern      string   `json:"pattern,omitempty"`
	Message      string   `json:"message,omitempty"`
	ExpiresAt    string   `json:"expires_at,omitempty"`
	MatchedPaths []string `json:"matched_paths,omitempty"`
	Summary      string   `json:"summary"`
}

// OverlapWarningItem aliases OverlapWarningOutput for backwards compatibility
// with callers written against the earlier unannotated type name.
type OverlapWarningItem = OverlapWarningOutput

// DeduplicateOverlapWarnings collapses duplicate overlap warnings referring to
// the same peer changeset (or identical summary when ID is empty), preserving
// first-seen order and merging matched paths sorted without duplicates.
func DeduplicateOverlapWarnings(warnings []OverlapWarningItem) []OverlapWarningItem {
	if len(warnings) == 0 {
		return nil
	}
	indexByKey := make(map[string]int, len(warnings))
	out := make([]OverlapWarningItem, 0, len(warnings))
	for _, w := range warnings {
		key := overlapDedupKey(w)
		if key == "" {
			continue
		}
		if idx, exists := indexByKey[key]; exists {
			merged := mergeSortedUniqueStrings(out[idx].MatchedPaths, w.MatchedPaths)
			out[idx].MatchedPaths = merged
			if strings.TrimSpace(out[idx].Summary) == "" && strings.TrimSpace(w.Summary) != "" {
				out[idx].Summary = w.Summary
			}
			if strings.TrimSpace(out[idx].Owner) == "" && strings.TrimSpace(w.Owner) != "" {
				out[idx].Owner = w.Owner
			}
			if strings.TrimSpace(out[idx].Message) == "" && strings.TrimSpace(w.Message) != "" {
				out[idx].Message = w.Message
			}
			continue
		}
		item := w
		item.MatchedPaths = mergeSortedUniqueStrings(nil, w.MatchedPaths)
		indexByKey[key] = len(out)
		out = append(out, item)
	}
	return out
}

func overlapDedupKey(w OverlapWarningItem) string {
	id := strings.TrimSpace(w.ID)
	if id != "" {
		kind := strings.TrimSpace(w.Kind)
		if kind == "" {
			kind = "changeset"
		}
		return kind + ":" + id
	}
	return strings.TrimSpace(w.Summary)
}

func mergeSortedUniqueStrings(a, b []string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, raw := range list {
			s := strings.TrimSpace(raw)
			if s == "" {
				continue
			}
			if _, ok := seen[s]; ok {
				continue
			}
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// FormatOverlapWarnings formats deduplicated overlap warnings into terminal
// lines. When verbose is false and more than one peer changeset overlaps, it
// returns a single concise summary line directing users to --verbose for the
// full per-changeset list.
func FormatOverlapWarnings(warnings []OverlapWarningItem, verbose bool) []string {
	deduped := DeduplicateOverlapWarnings(warnings)
	if len(deduped) == 0 {
		return nil
	}
	if verbose || len(deduped) == 1 {
		lines := make([]string, 0, len(deduped))
		for _, item := range deduped {
			if s := strings.TrimSpace(item.Summary); s != "" {
				lines = append(lines, s)
			}
		}
		return lines
	}
	return []string{formatCompactOverlapSummary(deduped)}
}

// PrintOverlapWarnings writes deduplicated advisory overlap warnings to w,
// using a single compact summary line by default and the full per-changeset
// list when verbose is true.
func PrintOverlapWarnings(w io.Writer, warnings []OverlapWarningItem, verbose bool) {
	for _, line := range FormatOverlapWarnings(warnings, verbose) {
		fmt.Fprintln(w, line)
	}
}

func formatCompactOverlapSummary(warnings []OverlapWarningItem) string {
	var allPaths []string
	var csLabels []string
	seenLabels := make(map[string]struct{}, len(warnings))
	for _, item := range warnings {
		allPaths = append(allPaths, item.MatchedPaths...)
		id := strings.TrimSpace(item.ID)
		if id != "" {
			label := FirstNonEmpty(model.ShortChangesetID(id), id)
			if _, ok := seenLabels[label]; !ok {
				seenLabels[label] = struct{}{}
				csLabels = append(csLabels, label)
			}
		}
	}
	uniquePaths := mergeSortedUniqueStrings(nil, allPaths)

	var scope string
	if len(uniquePaths) > 0 {
		noun := "paths"
		if len(uniquePaths) == 1 {
			noun = "path"
		}
		scope = fmt.Sprintf("%d %s (%s)", len(uniquePaths), noun, summarizeCompactList(uniquePaths, 2))
	} else {
		scope = "paths"
	}

	target := fmt.Sprintf("%d open changesets", len(warnings))
	if len(csLabels) > 0 {
		target = fmt.Sprintf("%d open changesets (%s)", len(warnings), summarizeCompactList(csLabels, 3))
	}
	return fmt.Sprintf("warning: %s overlap %s; pass --verbose for details", scope, target)
}

func summarizeCompactList(items []string, limit int) string {
	if len(items) <= limit {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s, +%d more", strings.Join(items[:limit], ", "), len(items)-limit)
}

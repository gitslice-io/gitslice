// Package intents implements implicit draft-changeset path overlap detection
// for advisory peer warnings.
package intents

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// OpenChangeset describes an open draft changeset and its affected paths for
// implicit peer overlap warnings.
type OpenChangeset struct {
	ID            string
	Title         string
	Author        string
	AffectedPaths []string
}

// OverlapOptions configures filtering when computing draft-changeset overlap
// warnings.
type OverlapOptions struct {
	ExcludeChangesetID  string
	ExcludeChangesetIDs []string
}

func (o OverlapOptions) excludesChangeset(id string) bool {
	if id == "" {
		return false
	}
	if o.ExcludeChangesetID != "" && o.ExcludeChangesetID == id {
		return true
	}
	return slices.Contains(o.ExcludeChangesetIDs, id)
}

// OverlapWarning describes a single advisory overlap with another open draft
// changeset.
type OverlapWarning struct {
	Kind         string // "changeset"
	ID           string
	Owner        string
	Message      string
	MatchedPaths []string
}

// FindPathOverlaps returns advisory warnings for targetPaths against open draft
// changesets.
func FindPathOverlaps(targetPaths []string, openChangesets []OpenChangeset, opts OverlapOptions) []OverlapWarning {
	if len(targetPaths) == 0 || len(openChangesets) == 0 {
		return nil
	}
	cleanTargets := dedupSorted(targetPaths)
	targetSet := make(map[string]struct{}, len(cleanTargets))
	for _, p := range cleanTargets {
		targetSet[p] = struct{}{}
	}

	var warnings []OverlapWarning
	for _, cs := range openChangesets {
		if opts.excludesChangeset(cs.ID) {
			continue
		}
		matched := intersectSets(targetSet, cs.AffectedPaths)
		if len(matched) == 0 {
			continue
		}
		warnings = append(warnings, OverlapWarning{
			Kind:         "changeset",
			ID:           cs.ID,
			Owner:        cs.Author,
			Message:      cs.Title,
			MatchedPaths: matched,
		})
	}
	return warnings
}

// FormatWarningLine formats an OverlapWarning into a single advisory terminal line.
func FormatWarningLine(w OverlapWarning) string {
	var scope string
	if len(w.MatchedPaths) > 0 {
		noun := "paths"
		if len(w.MatchedPaths) == 1 {
			noun = "path"
		}
		scope = fmt.Sprintf("%d %s (%s)", len(w.MatchedPaths), noun, summarizePaths(w.MatchedPaths))
	} else {
		scope = "paths"
	}

	owner := strings.TrimSpace(w.Owner)
	if owner == "" {
		owner = "unknown"
	}

	if strings.TrimSpace(w.Message) != "" {
		return fmt.Sprintf("warning: %s overlap open changeset %s by %s: %q", scope, w.ID, owner, w.Message)
	}
	return fmt.Sprintf("warning: %s overlap open changeset %s by %s", scope, w.ID, owner)
}

func summarizePaths(matched []string) string {
	if len(matched) <= 2 {
		return strings.Join(matched, ", ")
	}
	return fmt.Sprintf("%s, %s, +%d more", matched[0], matched[1], len(matched)-2)
}

func dedupSorted(in []string) []string {
	set := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, p := range in {
		if _, ok := set[p]; ok {
			continue
		}
		set[p] = struct{}{}
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func intersectSets(targetSet map[string]struct{}, pathsList []string) []string {
	if len(pathsList) == 0 || len(targetSet) == 0 {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	for _, p := range pathsList {
		if _, ok := targetSet[p]; !ok {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

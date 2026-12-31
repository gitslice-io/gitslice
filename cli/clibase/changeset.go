package clibase

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// DisplayChangesetID returns the short display handle for cs.
func DisplayChangesetID(cs *corev1.Changeset) string {
	if cs == nil {
		return ""
	}
	return model.ShortChangesetID(cs.Id)
}

// CurrentPatchset returns the active patchset of cs, falling back to the last patchset.
func CurrentPatchset(cs *corev1.Changeset) *corev1.Patchset {
	if cs == nil || len(cs.Patchsets) == 0 {
		return nil
	}
	for _, patchset := range cs.Patchsets {
		if patchset.Id == cs.CurrentPatchsetId {
			return patchset
		}
	}
	return cs.Patchsets[len(cs.Patchsets)-1]
}

// ChangesetSelectorBody returns the normalized hex/alphanumeric body of a
// changeset selector without its "cs_" prefix.
func ChangesetSelectorBody(selector string) (string, bool) {
	prefix, ok := model.ChangesetIDLookupPrefix(selector)
	if !ok {
		return "", false
	}
	return strings.TrimPrefix(prefix, "cs_"), true
}

// SameChangesetSelector reports whether a and b refer to the same changeset
// (exact match or matching lookup prefix body).
func SameChangesetSelector(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	aBody, aOK := ChangesetSelectorBody(a)
	bBody, bOK := ChangesetSelectorBody(b)
	if !aOK || !bOK {
		return false
	}
	return strings.HasPrefix(aBody, bBody) || strings.HasPrefix(bBody, aBody)
}

// StackEntryByChangesetSelector locates the entry in stack matching selector
// by full ID, short display handle, or lookup prefix.
func StackEntryByChangesetSelector(stack *corev1.ChangesetStack, selector string) *corev1.ChangesetStackEntry {
	selector = strings.TrimSpace(selector)
	if selector == "" || stack == nil {
		return nil
	}
	for _, entry := range stack.Entries {
		if entry == nil {
			continue
		}
		if SameChangesetSelector(selector, entry.ChangesetId) {
			return entry
		}
		if entry.Changeset != nil && SameChangesetSelector(selector, DisplayChangesetID(entry.Changeset)) {
			return entry
		}
	}
	return nil
}

// ExcludeChangesetIDsFromStack collects deduplicated changeset IDs from
// currentChangesetID and every entry in stack.
func ExcludeChangesetIDsFromStack(currentChangesetID string, stack *corev1.ChangesetStack) []string {
	seen := make(map[string]struct{})
	var ids []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	add(currentChangesetID)
	if stack != nil {
		for _, entry := range stack.GetEntries() {
			add(entry.GetChangesetId())
			if entry.GetChangeset() != nil {
				add(entry.GetChangeset().GetId())
			}
		}
	}
	return ids
}

// ChangedPathsFromEdits extracts deduplicated, sorted paths touched by edits.
func ChangedPathsFromEdits(edits []*corev1.FileEdit) []string {
	seen := map[string]struct{}{}
	for _, edit := range edits {
		if edit == nil {
			continue
		}
		switch edit.Op {
		case "rename":
			if edit.OldPath != "" {
				seen[edit.OldPath] = struct{}{}
			}
			if edit.Path != "" {
				seen[edit.Path] = struct{}{}
			}
		default:
			if edit.Path != "" {
				seen[edit.Path] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// FirstRestackConflict returns the first changeset in entries whose current
// patchset carries recorded conflicts.
func FirstRestackConflict(entries []*corev1.Changeset) (*corev1.Changeset, *corev1.Patchset) {
	for _, cs := range entries {
		if cs == nil {
			continue
		}
		if patchset := CurrentPatchset(cs); patchset != nil && len(patchset.Conflicts) > 0 {
			return cs, patchset
		}
	}
	return nil, nil
}

// PrintRestackConflictGuidance prints conflict paths and continuation hints
// after a restack stops on a conflicted changeset.
func PrintRestackConflictGuidance(w io.Writer, cs *corev1.Changeset, ps *corev1.Patchset) {
	if cs == nil {
		return
	}
	fmt.Fprintf(w, "conflicts: %s\n", FirstNonEmpty(model.ShortChangesetID(cs.Id), cs.Id))
	for _, c := range ps.GetConflicts() {
		if c != nil && strings.TrimSpace(c.GetPath()) != "" {
			fmt.Fprintf(w, "  %s\n", c.GetPath())
		}
	}
	fmt.Fprintln(w, "Resolve conflicts in the file(s) above, then run gs restack --continue.")
}

// RejectPreStackWorkspaceState returns an error if state comes from the legacy
// pre-dependency workspace format (active changeset without an active stack).
func RejectPreStackWorkspaceState(state workspace.State) error {
	if state.ActiveStackID == "" && (state.CurrentChangesetID != "" || state.CurrentPatchsetID != "") {
		return UserError(
			"unsupported_workspace_state",
			"workspace metadata is from an unsupported pre-dependency format",
			"Run gs init in a new directory or use a one-time migration tool.",
		)
	}
	return nil
}

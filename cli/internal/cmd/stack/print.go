package stack

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// StackOutput is the structured JSON output for `gs deps`, `gs restack`,
// `gs move`, `gs reorder`, `gs detach`, and the nested dependency_tree field of
// `gs status`.
type StackOutput struct {
	StackID             string             `json:"dependency_id"`
	Status              string             `json:"status"`
	ActiveChangesetID   string             `json:"active_changeset_id,omitempty"`
	RootChangesetID     string             `json:"root_changeset_id,omitempty"`
	Entries             []StackEntryOutput `json:"changesets"`
	SubmitStatus        string             `json:"submit_status,omitempty"`
	RestackedChangesets []string           `json:"updated_changesets,omitempty"`
}

// StackEntryOutput is one changeset entry inside StackOutput.
type StackEntryOutput struct {
	ChangesetID       string `json:"changeset_id"`
	ChangesetHandle   string `json:"changeset_handle,omitempty"`
	PatchsetID        string `json:"patchset_id,omitempty"`
	PatchsetNumber    int64  `json:"patchset_number,omitempty"`
	ParentChangesetID string `json:"base_changeset_id,omitempty"`
	ParentPatchsetID  string `json:"base_patchset_id,omitempty"`
	DisplayOrder      int64  `json:"display_order"`
	SiblingOrder      int64  `json:"sibling_order"`
	Depth             int64  `json:"depth"`
	State             string `json:"state"`
	Status            string `json:"status,omitempty"`
}

// StackOutputFromProto converts a proto ChangesetStack to StackOutput.
func StackOutputFromProto(st *corev1.ChangesetStack) StackOutput {
	out := StackOutput{
		StackID:           st.Id,
		Status:            st.Status,
		ActiveChangesetID: st.ActiveEntryId,
		RootChangesetID:   st.RootEntryId,
		Entries:           make([]StackEntryOutput, 0, len(st.Entries)),
	}
	for _, entry := range st.Entries {
		item := StackEntryOutput{
			ChangesetID:       entry.ChangesetId,
			ParentChangesetID: entry.ParentChangesetId,
			ParentPatchsetID:  entry.ParentPatchsetId,
			DisplayOrder:      entry.DisplayOrder,
			SiblingOrder:      entry.SiblingOrder,
			Depth:             entry.Depth,
			State:             DisplayDependencyState(entry.State),
		}
		if entry.Changeset != nil {
			item.ChangesetHandle = displayChangesetID(entry.Changeset)
			item.PatchsetID = entry.Changeset.CurrentPatchsetId
			item.PatchsetNumber = entry.Changeset.CurrentPatchsetNumber
			item.Status = entry.Changeset.Status
		}
		out.Entries = append(out.Entries, item)
	}
	return out
}

// PrintStack writes a human-readable summary of st to w.
func PrintStack(w io.Writer, st *corev1.ChangesetStack) {
	PrintStackWithActive(w, st, "")
}

// PrintStackWithActive writes a human-readable summary of st to w, highlighting
// activeChangesetID (falling back to st.ActiveEntryId).
func PrintStackWithActive(w io.Writer, st *corev1.ChangesetStack, activeChangesetID string) {
	if len(st.GetEntries()) > 1 {
		fmt.Fprintf(w, "dependencies: %s\n", st.Id)
		fmt.Fprintf(w, "status: %s\n", st.Status)
	}
	if active := clibase.FirstNonEmpty(activeChangesetID, st.ActiveEntryId); active != "" {
		fmt.Fprintf(w, "active: %s\n", clibase.FirstNonEmpty(model.ShortChangesetID(active), active))
	}
	PrintStackEntries(w, st)
}

// PrintWorkspaceStack is the dependency tree as gs status shows it: one
// header line with the tree's state when stacked (so "status:" is left to the
// workspace's own changes), the workspace's active changeset, and the
// changesets. Single-changeset stacks omit the internal stk_* header.
func PrintWorkspaceStack(w io.Writer, st *corev1.ChangesetStack, activeChangesetID string) {
	if len(st.GetEntries()) > 1 {
		header := "dependencies: " + st.Id
		if st.Status != "" {
			header += " (" + st.Status + ")"
		}
		fmt.Fprintln(w, header)
	}
	if active := clibase.FirstNonEmpty(activeChangesetID, st.ActiveEntryId); active != "" {
		fmt.Fprintf(w, "active: %s\n", clibase.FirstNonEmpty(model.ShortChangesetID(active), active))
	}
	PrintStackEntries(w, st)
}

// PrintStackEntries writes the indented changeset list of st to w.
func PrintStackEntries(w io.Writer, st *corev1.ChangesetStack) {
	fmt.Fprintln(w, "changesets:")
	if len(st.Entries) == 0 {
		fmt.Fprintln(w, "  none")
		return
	}
	for _, entry := range st.Entries {
		label := clibase.FirstNonEmpty(model.ShortChangesetID(entry.ChangesetId), entry.ChangesetId)
		status := DisplayDependencyState(entry.State)
		patchset := int64(0)
		if entry.Changeset != nil {
			label = clibase.FirstNonEmpty(displayChangesetID(entry.Changeset), label)
			if entry.Changeset.Status != "" {
				status = entry.Changeset.Status
			}
			patchset = entry.Changeset.CurrentPatchsetNumber
		}
		prefix := strings.Repeat("  ", int(entry.Depth)+1)
		if patchset > 0 {
			fmt.Fprintf(w, "%s%s v%d %s\n", prefix, label, patchset, status)
		} else {
			fmt.Fprintf(w, "%s%s %s\n", prefix, label, status)
		}
	}
}

// DisplayDependencyState maps server stack entry state names to user-facing labels.
func DisplayDependencyState(state string) string {
	switch strings.TrimSpace(state) {
	case "needs_restack":
		return "needs_base_update"
	default:
		return state
	}
}

// StackEntryByChangesetSelector resolves a changeset id, short id, or prefix
// against st.Entries.
func StackEntryByChangesetSelector(st *corev1.ChangesetStack, selector string) *corev1.ChangesetStackEntry {
	selector = strings.TrimSpace(selector)
	if selector == "" || st == nil {
		return nil
	}
	for _, entry := range st.Entries {
		if entry == nil {
			continue
		}
		if SameChangesetSelector(selector, entry.ChangesetId) {
			return entry
		}
		if entry.Changeset != nil && SameChangesetSelector(selector, displayChangesetID(entry.Changeset)) {
			return entry
		}
	}
	return nil
}

// StackChildren returns the direct children of parentChangesetID sorted by
// SiblingOrder then ChangesetId.
func StackChildren(st *corev1.ChangesetStack, parentChangesetID string) []*corev1.ChangesetStackEntry {
	if st == nil {
		return nil
	}
	out := []*corev1.ChangesetStackEntry{}
	for _, entry := range st.Entries {
		if entry == nil {
			continue
		}
		if entry.ParentChangesetId == parentChangesetID {
			out = append(out, entry)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SiblingOrder == out[j].SiblingOrder {
			return out[i].ChangesetId < out[j].ChangesetId
		}
		return out[i].SiblingOrder < out[j].SiblingOrder
	})
	return out
}

// SameChangesetSelector reports whether a and b refer to the same changeset
// (exact match or matching lookup prefix).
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

// ChangesetSelectorBody returns the normalized hex/alphanumeric body of a
// changeset selector without its "cs_" prefix.
func ChangesetSelectorBody(selector string) (string, bool) {
	prefix, ok := model.ChangesetIDLookupPrefix(selector)
	if !ok {
		return "", false
	}
	return strings.TrimPrefix(prefix, "cs_"), true
}

// FirstRestackConflict returns the first changeset in entries whose current
// patchset contains recorded conflicts.
func FirstRestackConflict(entries []*corev1.Changeset) (*corev1.Changeset, *corev1.Patchset) {
	for _, cs := range entries {
		if cs == nil {
			continue
		}
		if patchset := currentPatchset(cs); patchset != nil && len(patchset.Conflicts) > 0 {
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
	fmt.Fprintf(w, "conflicts: %s\n", clibase.FirstNonEmpty(model.ShortChangesetID(cs.Id), cs.Id))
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
		return clibase.UserError(
			"unsupported_workspace_state",
			"workspace metadata is from an unsupported pre-dependency format",
			"Run gs init in a new directory or use a one-time migration tool.",
		)
	}
	return nil
}

func currentPatchset(cs *corev1.Changeset) *corev1.Patchset {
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

func currentPatchsetSubmitRequirements(cs *corev1.Changeset) *corev1.SubmitRequirements {
	patchset := currentPatchset(cs)
	if patchset == nil {
		return nil
	}
	return patchset.SubmitRequirements
}

func displayChangesetID(cs *corev1.Changeset) string {
	if cs == nil {
		return ""
	}
	return model.ShortChangesetID(cs.Id)
}

func displaySubmitBlockedReason(reason string) string {
	switch strings.TrimSpace(reason) {
	case "NeedsRestack", "NeedsBaseUpdate":
		return "needs base update"
	case "BlockedOnStackParent", "BlockedOnBaseChangeset":
		return "base changeset has not landed"
	default:
		return reason
	}
}

func changedPathsFromEdits(edits []*corev1.FileEdit) []string {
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

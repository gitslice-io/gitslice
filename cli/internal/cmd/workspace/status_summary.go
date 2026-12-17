package workspace

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	wsmeta "gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/diffutil"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// PathChange is one changed path of a workspace, as gs status shows it.
type PathChange struct {
	Path    string `json:"path"`
	Kind    string `json:"kind"` // added, modified, deleted, renamed
	OldPath string `json:"old_path,omitempty"`
	Added   int    `json:"lines_added,omitempty"`
	Removed int    `json:"lines_removed,omitempty"`
	Counted bool   `json:"lines_counted"`
	Binary  bool   `json:"binary,omitempty"`
}

// StackOutput is the dependency tree representation embedded in gs status JSON.
type StackOutput struct {
	StackID             string             `json:"dependency_id"`
	Status              string             `json:"status"`
	ActiveChangesetID   string             `json:"active_changeset_id,omitempty"`
	RootChangesetID     string             `json:"root_changeset_id,omitempty"`
	Entries             []StackEntryOutput `json:"changesets"`
	SubmitStatus        string             `json:"submit_status,omitempty"`
	RestackedChangesets []string           `json:"updated_changesets,omitempty"`
}

// StackEntryOutput is one entry inside StackOutput.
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

// SummarizeChanges labels each edit against base and counts its lines from
// content already on this machine; it never reads from the server. Files larger
// than 16 MiB or with NUL bytes in their first 8 KiB are treated as large/binary
// without loading multi-GB buffers into memory.
func SummarizeChanges(edits []*corev1.FileEdit, base wsmeta.BaseSnapshot, current map[string]worktree.WorkingFile, cache *clientcache.ObjectCache) []PathChange {
	probeBase := func(p string) (present, available, eligible, binary bool) {
		file, ok := base.Files[p]
		if !ok {
			return false, true, true, false
		}
		if file.Size > worktree.MaxTextConflictBytes {
			_, bin := worktree.ProbeFileTextEligible(cache, "", file.ContentHash, file.Mode, file.Size)
			return true, true, false, bin
		}
		if cache == nil || !cache.Exists(file.ContentHash) {
			return true, false, false, false
		}
		elig, bin := worktree.ProbeFileTextEligible(cache, "", file.ContentHash, file.Mode, file.Size)
		return true, true, elig, bin
	}
	probeCurrent := func(p string) (present, available, eligible, binary bool) {
		file, ok := current[p]
		if !ok {
			return false, true, true, false
		}
		if file.Size > worktree.MaxTextConflictBytes {
			_, bin := worktree.ProbeFileTextEligible(cache, file.AbsPath, file.ContentHash, file.Mode, file.Size)
			return true, true, false, bin
		}
		if file.AbsPath == "" && (cache == nil || !cache.Exists(file.ContentHash)) {
			return true, false, false, false
		}
		elig, bin := worktree.ProbeFileTextEligible(cache, file.AbsPath, file.ContentHash, file.Mode, file.Size)
		return true, true, elig, bin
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
		data, err := worktree.ReadWorkingFile(file, cache)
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
		_, oldAvail, oldElig, oldBin := probeBase(oldPath)
		newAvail, newElig, newBin := true, true, false
		if edit.Op != "delete" {
			_, newAvail, newElig, newBin = probeCurrent(edit.Path)
		}
		if oldBin || newBin {
			change.Binary = true
			change.Counted = false
			out = append(out, change)
			continue
		}
		if !oldElig || !newElig {
			// Over 16 MiB (or ineligible for in-memory text diff): never read full file into RAM.
			change.Counted = false
			out = append(out, change)
			continue
		}
		if !oldAvail || !newAvail {
			out = append(out, change)
			continue
		}
		oldData, oldOK := baseData(oldPath)
		newData, newOK := []byte(nil), true
		if edit.Op != "delete" {
			newData, newOK = currentData(edit.Path)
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

// ChangeTotals sums the counted lines, and reports how many changes were not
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

// PrintChangeSummary writes one line per change: its kind, path, and line counts.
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

// ChangedPathsFromEdits returns sorted unique slice paths touched by edits.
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

// StackOutputFromProto converts a proto ChangesetStack to StackOutput.
func StackOutputFromProto(stack *corev1.ChangesetStack) StackOutput {
	out := StackOutput{
		StackID:           stack.Id,
		Status:            stack.Status,
		ActiveChangesetID: stack.ActiveEntryId,
		RootChangesetID:   stack.RootEntryId,
		Entries:           make([]StackEntryOutput, 0, len(stack.Entries)),
	}
	for _, entry := range stack.Entries {
		item := StackEntryOutput{
			ChangesetID:       entry.ChangesetId,
			ParentChangesetID: entry.ParentChangesetId,
			ParentPatchsetID:  entry.ParentPatchsetId,
			DisplayOrder:      entry.DisplayOrder,
			SiblingOrder:      entry.SiblingOrder,
			Depth:             entry.Depth,
			State:             displayDependencyState(entry.State),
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

// PrintWorkspaceStack formats the dependency tree as gs status shows it.
func PrintWorkspaceStack(w io.Writer, stack *corev1.ChangesetStack, activeChangesetID string) {
	if len(stack.Entries) > 1 {
		header := "dependencies: " + stack.Id
		if stack.Status != "" {
			header += " (" + stack.Status + ")"
		}
		fmt.Fprintln(w, header)
	}
	if active := clibase.FirstNonEmpty(activeChangesetID, stack.ActiveEntryId); active != "" {
		fmt.Fprintf(w, "active: %s\n", clibase.FirstNonEmpty(model.ShortChangesetID(active), active))
	}
	fmt.Fprintln(w, "changesets:")
	if len(stack.Entries) == 0 {
		fmt.Fprintln(w, "  none")
		return
	}
	for _, entry := range stack.Entries {
		label := clibase.FirstNonEmpty(model.ShortChangesetID(entry.ChangesetId), entry.ChangesetId)
		status := displayDependencyState(entry.State)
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

func displayDependencyState(state string) string {
	switch strings.TrimSpace(state) {
	case "needs_restack":
		return "needs_base_update"
	default:
		return state
	}
}

// StackEntryByChangesetSelector locates a stack entry matching selector by full
// ID, short ID, or handle prefix.
func StackEntryByChangesetSelector(stack *corev1.ChangesetStack, selector string) *corev1.ChangesetStackEntry {
	selector = strings.TrimSpace(selector)
	if selector == "" || stack == nil {
		return nil
	}
	for _, entry := range stack.Entries {
		if entry == nil {
			continue
		}
		if sameChangesetSelector(selector, entry.ChangesetId) {
			return entry
		}
		if entry.Changeset != nil && sameChangesetSelector(selector, displayChangesetID(entry.Changeset)) {
			return entry
		}
	}
	return nil
}

func sameChangesetSelector(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	aBody, aOK := changesetSelectorBody(a)
	bBody, bOK := changesetSelectorBody(b)
	if !aOK || !bOK {
		return false
	}
	return strings.HasPrefix(aBody, bBody) || strings.HasPrefix(bBody, aBody)
}

func changesetSelectorBody(selector string) (string, bool) {
	prefix, ok := model.ChangesetIDLookupPrefix(selector)
	if !ok {
		return "", false
	}
	return strings.TrimPrefix(prefix, "cs_"), true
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

// PrintOverlapWarnings writes deduplicated advisory overlap warnings to w in
// compact summary form by default.
func PrintOverlapWarnings(w io.Writer, warnings []OverlapWarningOutput) {
	PrintOverlapWarningsVerbose(w, warnings, false)
}

// PrintOverlapWarningsVerbose writes deduplicated advisory overlap warnings to
// w, showing a single compact summary line by default and the full
// per-changeset list when verbose is true.
func PrintOverlapWarningsVerbose(w io.Writer, warnings []OverlapWarningOutput, verbose bool) {
	items := make([]clibase.OverlapWarningItem, len(warnings))
	for i, item := range warnings {
		items[i] = clibase.OverlapWarningItem{
			Kind:         item.Kind,
			ID:           item.ID,
			Owner:        item.Owner,
			Message:      item.Message,
			MatchedPaths: item.MatchedPaths,
			Summary:      item.Summary,
		}
	}
	clibase.PrintOverlapWarnings(w, items, verbose)
}

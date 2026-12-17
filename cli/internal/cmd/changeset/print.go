package changeset

import (
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// PrintChangesetDetails prints a human-readable summary of cs, optionally
// including validation/explain details.
func PrintChangesetDetails(w io.Writer, cs *corev1.Changeset, explain bool) {
	PrintChangesetDetailsWithOptions(w, cs, explain, ShowFlags{}, nil)
}

// PrintChangesetDetailsWithOptions prints a human-readable summary of cs with
// optional compaction flags (--brief/--no-edits), readiness checklist, and
// validation/explain details.
func PrintChangesetDetailsWithOptions(w io.Writer, cs *corev1.Changeset, explain bool, flags ShowFlags, readiness *ReadinessSummary) {
	fmt.Fprintf(w, "changeset: %s\n", clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.Id))
	fmt.Fprintf(w, "status: %s\n", cs.Status)
	if cs.SubmitBlockedReason != "" {
		fmt.Fprintf(w, "submit_blocked_reason: %s\n", DisplaySubmitBlockedReason(cs.SubmitBlockedReason))
	}
	if cs.Title != "" {
		fmt.Fprintf(w, "title: %s\n", cs.Title)
	}
	if cs.Description != "" && !flags.Brief {
		fmt.Fprintf(w, "description:\n%s\n", IndentLines(cs.Description, "  "))
	}
	authorLine := model.FormatActorAttribution(EffectiveChangesetAttribution(cs), cs.Author)
	if authorLine != "" {
		fmt.Fprintf(w, "author: %s\n", authorLine)
	}
	if cs.OriginalAuthor != "" {
		fmt.Fprintf(w, "original_author: %s\n", cs.OriginalAuthor)
	}
	if len(cs.Collaborators) > 0 {
		fmt.Fprintf(w, "collaborators: %s\n", strings.Join(cs.Collaborators, ", "))
	}
	if subLine := model.FormatActorAttribution(cs.GetSubmittedAttribution(), ""); subLine != "" {
		fmt.Fprintf(w, "submitted_by: %s\n", subLine)
	}
	if len(cs.GetApprovals()) > 0 {
		appLabels := make([]string, 0, len(cs.GetApprovals()))
		for _, app := range cs.GetApprovals() {
			if app == nil {
				continue
			}
			lbl := model.FormatActorAttribution(app.GetAttribution(), clibase.FirstNonEmpty(app.GetUsername(), app.GetSubjectId()))
			if lbl != "" {
				appLabels = append(appLabels, lbl)
			}
		}
		if len(appLabels) > 0 {
			fmt.Fprintf(w, "approved_by: %s\n", strings.Join(appLabels, ", "))
		}
	}
	fmt.Fprintf(w, "authoring_slice: %s\n", clibase.SliceRefLabel(cs.AuthoringSlice))
	if cs.TargetRef != "" {
		fmt.Fprintf(w, "target_ref: %s\n", cs.TargetRef)
	}
	if cs.BaseCommitId != "" {
		fmt.Fprintf(w, "base_commit: %s\n", cs.BaseCommitId)
	}
	if cs.CurrentPatchsetNumber > 0 {
		fmt.Fprintf(w, "revision: v%d\n", cs.CurrentPatchsetNumber)
	}
	if cs.CommitId != "" {
		fmt.Fprintf(w, "commit: %s\n", cs.CommitId)
	}
	if pr := cs.GetExternalPr(); pr != nil && (pr.GetNumber() > 0 || pr.GetUrl() != "") {
		state := pr.GetState()
		if state == "" {
			state = "open"
		}
		if pr.GetNumber() > 0 && pr.GetUrl() != "" {
			fmt.Fprintf(w, "github_pr: #%d (%s) %s\n", pr.GetNumber(), state, pr.GetUrl())
		} else if pr.GetUrl() != "" {
			fmt.Fprintf(w, "github_pr: (%s) %s\n", state, pr.GetUrl())
		} else {
			fmt.Fprintf(w, "github_pr: #%d (%s)\n", pr.GetNumber(), state)
		}
	}
	if readiness != nil {
		PrintReadinessSummary(w, readiness)
	}
	omitPaths := flags.Brief || flags.NoEdits
	if len(cs.AffectedPaths) > 0 && !omitPaths && !sameAsOnlyPatchsetPaths(cs) {
		fmt.Fprintln(w, "affected_paths:")
		printIndentedPaths(w, cs.AffectedPaths, "  ")
	}
	printPatchsetsColor(w, cs, false, omitPaths)
	if explain {
		PrintChangesetExplain(w, cs)
	}
}

func sameAsOnlyPatchsetPaths(cs *corev1.Changeset) bool {
	if cs == nil || len(cs.Patchsets) != 1 {
		return false
	}
	return slices.Equal(cs.AffectedPaths, PatchsetChangedPaths(cs.Patchsets[0]))
}

// PrintChangesetOneLine prints one compact changeset line for `gs cs list`.
func PrintChangesetOneLine(w io.Writer, cs *corev1.Changeset) {
	title := strings.TrimSpace(cs.Title)
	if title == "" {
		title = "(untitled)"
	}
	fmt.Fprintf(w, "  %s %s v%d %s\n", clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.Id), cs.Status, cs.CurrentPatchsetNumber, title)
}

// PrintPatchsets prints patchset summaries without ANSI color.
func PrintPatchsets(w io.Writer, cs *corev1.Changeset) {
	printPatchsetsColor(w, cs, false, false)
}

// PrintPatchsetsColor prints patchset summaries with optional ANSI color.
func PrintPatchsetsColor(w io.Writer, cs *corev1.Changeset, color bool) {
	printPatchsetsColor(w, cs, color, false)
}

func printPatchsetsColor(w io.Writer, cs *corev1.Changeset, color, omitPaths bool) {
	fmt.Fprintln(w, "revisions:")
	if len(cs.Patchsets) == 0 {
		fmt.Fprintln(w, "  none")
		return
	}
	for _, patchset := range cs.Patchsets {
		current := ""
		if patchset.Id == cs.CurrentPatchsetId {
			current = " current"
		}
		changed := PatchsetChangedPaths(patchset)
		number := clibase.Colorize(color, clibase.AnsiYellow, fmt.Sprintf("v%d", patchset.Number))
		current = clibase.Colorize(color, clibase.AnsiGreen, current)
		psActor := model.FormatActorAttribution(patchset.GetAttribution(), patchset.GetAuthor())
		csActor := model.FormatActorAttribution(EffectiveChangesetAttribution(cs), cs.GetAuthor())
		psSuffix := ""
		if psActor != "" && (psActor != csActor || patchset.GetAttribution().GetDaemonId() != "" || patchset.GetAttribution().GetConversationId() != "") {
			psSuffix = fmt.Sprintf(" by %s", psActor)
		}
		fmt.Fprintf(w, "  %s%s changed=%d%s\n", number, current, len(changed), psSuffix)
		if convLine := formatConversationSummaryLine(patchset.GetConversationSummary()); convLine != "" {
			fmt.Fprintf(w, "    conversation: %s\n", convLine)
		}
		if !omitPaths && len(changed) > 0 {
			printIndentedPathsColor(w, changed, "    ", color)
		}
	}
}

// PrintChangesetExplain prints validation metadata (submit requirements, read/write sets, path bases).
func PrintChangesetExplain(w io.Writer, cs *corev1.Changeset) {
	patchset := CurrentPatchset(cs)
	fmt.Fprintln(w, "validation:")
	if patchset == nil {
		fmt.Fprintln(w, "  no current patchset")
		return
	}
	PrintSubmitRequirements(w, patchset.SubmitRequirements)
	fmt.Fprintln(w, "read_set:")
	printIndentedPaths(w, PathSetEntryPaths(patchset.ReadSet), "  ")
	fmt.Fprintln(w, "write_set:")
	printIndentedPaths(w, PathSetEntryPaths(patchset.WriteSet), "  ")
	if len(patchset.PathBases) > 0 {
		fmt.Fprintln(w, "path_bases:")
		for _, base := range patchset.PathBases {
			state := "missing"
			if base.Exists {
				state = base.EntryKind
			}
			fmt.Fprintf(w, "  %s %s %s\n", base.Path, state, clibase.ShortID(base.EntryFingerprint))
		}
	}
}

// PrintSubmitRequirements prints the submit_requirements block for a patchset.
func PrintSubmitRequirements(w io.Writer, req *corev1.SubmitRequirements) {
	fmt.Fprintln(w, "submit_requirements:")
	if req == nil {
		fmt.Fprintln(w, "  none")
		return
	}
	if req.RequiredApprovals > 0 {
		fmt.Fprintf(w, "  required_approvals: %d\n", req.RequiredApprovals)
	}
	if req.RequiredHumanApprovals > 0 {
		fmt.Fprintf(w, "  required_human_approvals: %d\n", req.RequiredHumanApprovals)
	}
	if req.Approvers != "" {
		fmt.Fprintf(w, "  approvers: %s\n", req.Approvers)
	}
	printRequirementField(w, "required_checks", req.RequiredChecks)
	printRequirementField(w, "path_lock_ids", req.PathLockIds)
	if req.SourceSliceDefinitionHash != "" {
		fmt.Fprintf(w, "  source_slice_definition_hash: %s\n", req.SourceSliceDefinitionHash)
	}
	if req.SourcePathLockSetHash != "" {
		fmt.Fprintf(w, "  source_path_lock_set_hash: %s\n", req.SourcePathLockSetHash)
	}
	if req.RequiredApprovals == 0 && req.RequiredHumanApprovals == 0 && req.Approvers == "" && len(req.RequiredChecks) == 0 && len(req.PathLockIds) == 0 && req.SourceSliceDefinitionHash == "" && req.SourcePathLockSetHash == "" {
		fmt.Fprintln(w, "  none")
	}
}

func printRequirementField(w io.Writer, name string, values []string) {
	if len(values) == 0 {
		return
	}
	fmt.Fprintf(w, "  %s: %s\n", name, strings.Join(values, ", "))
}

// PrintOverlapWarnings writes non-empty advisory overlap warning summaries to w.
func PrintOverlapWarnings(w io.Writer, warnings []OverlapWarningOutput) {
	for _, item := range warnings {
		if strings.TrimSpace(item.Summary) != "" {
			fmt.Fprintln(w, item.Summary)
		}
	}
}

// PrintRestackConflictGuidance prints conflict paths and continuation guidance
// when restacking dependents hits a conflict.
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

func printIndentedPaths(w io.Writer, paths []string, indent string) {
	if len(paths) == 0 {
		fmt.Fprintln(w, indent+"none")
		return
	}
	for _, p := range paths {
		fmt.Fprintln(w, indent+p)
	}
}

func printIndentedPathsColor(w io.Writer, paths []string, indent string, color bool) {
	if len(paths) == 0 {
		fmt.Fprintln(w, indent+"none")
		return
	}
	for _, p := range paths {
		fmt.Fprintln(w, indent+clibase.Colorize(color, clibase.AnsiBlue, p))
	}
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

// CurrentPatchsetSubmitRequirements returns the current patchset's SubmitRequirements.
func CurrentPatchsetSubmitRequirements(cs *corev1.Changeset) *corev1.SubmitRequirements {
	patchset := CurrentPatchset(cs)
	if patchset == nil {
		return nil
	}
	return patchset.SubmitRequirements
}

// PatchsetChangedPaths returns the changed paths recorded on patchset or derived from its edits.
func PatchsetChangedPaths(patchset *corev1.Patchset) []string {
	if patchset == nil {
		return nil
	}
	if len(patchset.ChangedPaths) > 0 {
		return append([]string{}, patchset.ChangedPaths...)
	}
	return ChangedPathsFromEdits(patchset.FileEdits)
}

// DisplayChangesetID returns the short display handle for cs.
func DisplayChangesetID(cs *corev1.Changeset) string {
	if cs == nil {
		return ""
	}
	return model.ShortChangesetID(cs.Id)
}

// PathSetEntryPaths formats PathSetEntry items as sorted paths (with /** suffix for recursive entries).
func PathSetEntryPaths(entries []*corev1.PathSetEntry) []string {
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry == nil || entry.Path == "" {
			continue
		}
		p := entry.Path
		if entry.Recursive {
			p += "/**"
		}
		out = append(out, p)
	}
	sort.Strings(out)
	return out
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

func editSlicePaths(edits []*corev1.FileEdit) []string {
	out := make([]string, 0, len(edits))
	seen := make(map[string]struct{}, len(edits))
	for _, e := range edits {
		if e == nil || e.GetPath() == "" {
			continue
		}
		if _, dup := seen[e.GetPath()]; dup {
			continue
		}
		seen[e.GetPath()] = struct{}{}
		out = append(out, e.GetPath())
	}
	sort.Strings(out)
	return out
}

// IndentLines indents every non-empty line of text.
func IndentLines(text, indent string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if line != "" {
			lines[i] = indent + line
		}
	}
	return strings.Join(lines, "\n")
}

// EffectiveChangesetAttribution merges changeset and current-patchset attribution metadata.
func EffectiveChangesetAttribution(cs *corev1.Changeset) *corev1.ActorAttribution {
	if cs == nil {
		return nil
	}
	base := cs.GetAttribution()
	ps := CurrentPatchset(cs)
	psAttr := ps.GetAttribution()
	if base == nil || strings.TrimSpace(base.GetActingSubjectId()) == "" {
		if psAttr != nil {
			return psAttr
		}
		return base
	}
	if psAttr == nil || strings.TrimSpace(psAttr.GetActingSubjectId()) != strings.TrimSpace(base.GetActingSubjectId()) {
		return base
	}
	merged := &corev1.ActorAttribution{
		ActingSubjectId:     base.GetActingSubjectId(),
		ActingUsername:      base.GetActingUsername(),
		ControllerSubjectId: base.GetControllerSubjectId(),
		ControllerUsername:  base.GetControllerUsername(),
		KeyId:               base.GetKeyId(),
		DaemonId:            clibase.FirstNonEmpty(base.GetDaemonId(), psAttr.GetDaemonId()),
		DaemonName:          clibase.FirstNonEmpty(base.GetDaemonName(), psAttr.GetDaemonName()),
		ConversationId:      clibase.FirstNonEmpty(base.GetConversationId(), psAttr.GetConversationId()),
	}
	return merged
}

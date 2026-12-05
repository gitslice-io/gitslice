package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/core/paths"
	"gitslice.io/gitslice/internal/configvalidate"
	"gitslice.io/gitslice/internal/intents"
	"gitslice.io/gitslice/internal/model"
	configv1 "gitslice.io/gitslice/proto/config/v1"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func (b *Backend) validateChangeset(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Changeset       string     `json:"changeset"`
		Slice           string     `json:"slice"`
		ParentChangeset string     `json:"parent_changeset"`
		Edits           []EditSpec `json:"edits"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, badArgs(err)
		}
	}

	csArg := strings.TrimSpace(args.Changeset)
	if csArg == "" && len(args.Edits) == 0 {
		return nil, newUserError("target_required",
			"validate_changeset requires changeset, edits, or both",
			"Pass an existing changeset id/handle, a candidate edits array for dry-run validation, or both.")
	}
	if len(args.Edits) > mcpMaxEditsPerCall {
		return nil, newUserError("invalid_edits", fmt.Sprintf("pass at most %d edits", mcpMaxEditsPerCall), "")
	}

	client := b.changesets()
	var (
		cs                 *corev1.Changeset
		current            *corev1.Patchset
		s                  Slice
		readCommitID       string
		readRootTreeID     string
		priorEdits         []*corev1.FileEdit
		excludeChangesetID []string
		err                error
	)

	if csArg != "" {
		cs, err = client.GetChangeset(b.ctx(ctx), &corev1.GetChangesetRequest{ChangesetId: csArg})
		if err != nil {
			return nil, err
		}
		current = currentPatchset(cs)
		excludeChangesetID = append(excludeChangesetID, cs.GetId())
		if pid := strings.TrimSpace(cs.GetParentChangesetId()); pid != "" {
			excludeChangesetID = append(excludeChangesetID, pid)
		}
		if cs.GetAuthoringSlice() != nil && (cs.GetAuthoringSlice().GetAccount() != "" || cs.GetAuthoringSlice().GetSlice() != "") {
			s, err = b.sliceFromRef(ctx, cs.GetAuthoringSlice())
		} else {
			s, err = b.slice(ctx, args.Slice)
		}
		if err != nil {
			return nil, err
		}
		if current != nil {
			readCommitID = current.GetBaseCommitId()
			readRootTreeID = current.GetResultTreeId()
			priorEdits = current.GetFileEdits()
		}
		readCommitID = firstNonEmpty(readCommitID, cs.GetBaseCommitId())
	} else {
		s, err = b.slice(ctx, args.Slice)
		if err != nil {
			return nil, err
		}
		if parentArg := strings.TrimSpace(args.ParentChangeset); parentArg != "" {
			parentCS, err := client.GetChangeset(b.ctx(ctx), &corev1.GetChangesetRequest{ChangesetId: parentArg})
			if err != nil {
				return nil, err
			}
			excludeChangesetID = append(excludeChangesetID, parentCS.GetId())
			parentCur := currentPatchset(parentCS)
			if parentCur == nil {
				return nil, newUserError("parent_has_no_patchset", fmt.Sprintf("parent changeset %s has no patchset yet", parentArg), "")
			}
			readRootTreeID = parentCur.GetResultTreeId()
			priorEdits = parentCur.GetFileEdits()
			readCommitID = firstNonEmpty(parentCur.GetBaseCommitId(), parentCS.GetBaseCommitId())
		}
	}

	mode := "dry_run"
	if cs != nil && len(args.Edits) > 0 {
		mode = "changeset_overlay_dry_run"
	} else if cs != nil {
		mode = "changeset"
	}

	checkedSet := map[string]struct{}{}
	writtenBytes := map[string][]byte{}
	deletedPaths := map[string]bool{}
	var editErrors []map[string]any

	// Collect paths and delete state from the existing changeset patchset.
	if cs != nil {
		for _, p := range cs.GetAffectedPaths() {
			if p != "" {
				checkedSet[p] = struct{}{}
			}
		}
		if current != nil {
			for _, p := range current.GetChangedPaths() {
				if p != "" {
					checkedSet[p] = struct{}{}
				}
			}
			for _, edit := range current.GetFileEdits() {
				if edit == nil {
					continue
				}
				if edit.GetPath() != "" {
					checkedSet[edit.GetPath()] = struct{}{}
				}
				if edit.GetOldPath() != "" {
					checkedSet[edit.GetOldPath()] = struct{}{}
				}
				switch edit.GetOp() {
				case "delete":
					deletedPaths[edit.GetPath()] = true
				case "rename":
					deletedPaths[edit.GetOldPath()] = true
					delete(deletedPaths, edit.GetPath())
				case "upsert", "add", "update", "copy", "mkdir":
					delete(deletedPaths, edit.GetPath())
				}
			}
		}
	}

	// Simulate dry-run edits without uploading blobs or mutating server state.
	if len(args.Edits) > 0 {
		built, buildErr := b.buildFileEdits(ctx, s, editBuildOptions{
			commitID:       readCommitID,
			rootTreeID:     readRootTreeID,
			priorEdits:     priorEdits,
			upload:         false,
			collectContent: true,
		}, args.Edits)
		if buildErr != nil {
			var uerr *UserError
			if !errors.As(buildErr, &uerr) {
				return nil, buildErr
			}
			entry := map[string]any{"code": uerr.Code, "message": uerr.Message}
			if uerr.Hint != "" {
				entry["hint"] = uerr.Hint
			}
			editErrors = append(editErrors, entry)
			// Still gather raw edit paths so path bounds and overlap warnings are reported.
			for _, edit := range args.Edits {
				if p, perr := s.RepoPath(edit.Path); perr == nil && p != "" {
					checkedSet[p] = struct{}{}
				}
				if strings.TrimSpace(edit.From) != "" {
					if from, ferr := s.RepoPath(edit.From); ferr == nil && from != "" {
						checkedSet[from] = struct{}{}
					}
				}
			}
		} else {
			for _, p := range built.touchedPaths {
				checkedSet[p] = struct{}{}
			}
			for p := range built.deletedPaths {
				deletedPaths[p] = true
				delete(writtenBytes, p)
			}
			for p, data := range built.writtenBytes {
				writtenBytes[p] = data
				delete(deletedPaths, p)
			}
		}
	}

	checkedPaths := make([]string, 0, len(checkedSet))
	for p := range checkedSet {
		checkedPaths = append(checkedPaths, p)
	}
	sort.Strings(checkedPaths)

	// 1. Slice path bounds validation.
	pathViolations := validateSlicePathBounds(s, checkedPaths)
	pathBoundsValid := len(pathViolations) == 0

	// 2. .gitslice/*.yaml config validation.
	configSummary, configValid, err := b.validateTouchedConfigs(ctx, s, readCommitID, readRootTreeID, priorEdits, checkedPaths, writtenBytes, deletedPaths)
	if err != nil {
		return nil, err
	}

	// 3. Advisory path overlap check against open changesets & active path intents.
	overlaps := b.collectValidationOverlaps(ctx, s.Ref, checkedPaths, excludeChangesetID)

	overallValid := len(editErrors) == 0 && pathBoundsValid && configValid

	out := map[string]any{
		"mode":          mode,
		"valid":         overallValid,
		"checked_paths": checkedPaths,
		"path_bounds": map[string]any{
			"valid":          pathBoundsValid,
			"included_paths": nonNilStrings(s.Included),
			"violations":     pathViolations,
		},
		"config_validation": configSummary,
		"overlaps":          overlaps,
	}
	if s.Ref != nil && (s.Ref.GetAccount() != "" || s.Ref.GetSlice() != "") {
		out["slice"] = s.Ref.GetAccount() + "/" + s.Ref.GetSlice()
	}
	if len(editErrors) > 0 {
		out["edit_errors"] = editErrors
	}

	// 4. Existing changeset metadata & submit readiness.
	if cs != nil {
		for k, v := range b.changesetHeader(cs) {
			out[k] = v
		}
		if current != nil {
			out["patchset"] = current.GetNumber()
			if current.GetId() != "" {
				out["patchset_id"] = current.GetId()
			}
		}
		readiness := b.buildSubmitReadiness(ctx, cs, current, overallValid)
		out["readiness"] = readiness
		if reason, ok := readiness["submit_blocked_reason"].(string); ok && reason != "" {
			out["submit_blocked_reason"] = reason
		}
	}

	return out, nil
}

func validateSlicePathBounds(s Slice, checkedPaths []string) []map[string]any {
	violations := []map[string]any{}
	sliceLabel := ""
	if s.Ref != nil {
		sliceLabel = s.Ref.GetAccount() + "/" + s.Ref.GetSlice()
	}
	for _, p := range checkedPaths {
		if !strings.HasPrefix(p, "/") || p == "/" || strings.Contains(p, "/../") || strings.HasSuffix(p, "/..") {
			violations = append(violations, map[string]any{
				"path":    p,
				"code":    "invalid_path",
				"message": fmt.Sprintf("path %q is not a valid repository path", p),
			})
			continue
		}
		if len(s.Included) > 0 && !paths.InAnyPrefix(s.Included, p) {
			violations = append(violations, map[string]any{
				"path":    p,
				"code":    "outside_slice_bounds",
				"message": fmt.Sprintf("path %s is outside slice %s included paths (%s)", p, sliceLabel, strings.Join(s.Included, ", ")),
			})
		}
	}
	return violations
}

func (b *Backend) validateTouchedConfigs(
	ctx context.Context,
	s Slice,
	commitID string,
	rootTreeID string,
	priorEdits []*corev1.FileEdit,
	checkedPaths []string,
	writtenBytes map[string][]byte,
	deletedPaths map[string]bool,
) (map[string]any, bool, error) {
	resolvedCommit := commitID
	fetchContent := func(targetPath string) ([]byte, bool, error) {
		if data, ok := writtenBytes[targetPath]; ok {
			return data, true, nil
		}
		if deletedPaths[targetPath] {
			return nil, false, nil
		}
		if rootTreeID == "" && len(priorEdits) > 0 {
			if data, known, found := readFromPriorEdits(b.deps.ReadCached, priorEdits, targetPath); known {
				return data, found, nil
			}
		}
		if rootTreeID == "" && resolvedCommit == "" {
			headCommit, err := b.head(ctx)
			if err != nil {
				return nil, false, err
			}
			resolvedCommit = headCommit
		}
		return b.fetchSingle(ctx, s.Ref, resolvedCommit, rootTreeID, targetPath)
	}

	touchedConfigs := map[string]bool{}
	seenInputs := map[string]bool{}
	var inputs []*configv1.ConfigFileInput

	for _, p := range checkedPaths {
		if deletedPaths[p] {
			continue
		}
		kind, isKnownConfig := configvalidate.KindFromPath(p)
		if !isKnownConfig {
			ext := strings.ToLower(path.Ext(p))
			if ext != ".yaml" && ext != ".yml" {
				continue
			}
		}
		data, found, err := fetchContent(p)
		if err != nil {
			return nil, false, err
		}
		if !found {
			continue
		}
		if !isKnownConfig && !configvalidate.DetectStandaloneTemplate(p, data) {
			continue
		}
		touchedConfigs[p] = true
		seenInputs[p] = true
		inputs = append(inputs, &configv1.ConfigFileInput{
			Path:    p,
			Kind:    kind,
			Content: data,
		})
	}

	// Include sibling checks.yaml / automations.yaml in the same .gitslice/ directory
	// so cross-file check reference validation runs even when only one file is edited.
	for p := range touchedConfigs {
		kind, ok := configvalidate.KindFromPath(p)
		if !ok {
			continue
		}
		var siblingPath string
		var siblingKind configv1.ConfigKind
		switch kind {
		case configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS:
			siblingPath = path.Join(path.Dir(p), "checks.yaml")
			siblingKind = configv1.ConfigKind_CONFIG_KIND_CHECKS
		case configv1.ConfigKind_CONFIG_KIND_CHECKS:
			siblingPath = path.Join(path.Dir(p), "automations.yaml")
			siblingKind = configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS
		default:
			continue
		}
		if seenInputs[siblingPath] || deletedPaths[siblingPath] {
			continue
		}
		if data, found, err := fetchContent(siblingPath); err == nil && found {
			seenInputs[siblingPath] = true
			inputs = append(inputs, &configv1.ConfigFileInput{
				Path:    siblingPath,
				Kind:    siblingKind,
				Content: data,
			})
		}
	}

	if len(inputs) == 0 {
		return map[string]any{
			"valid":          true,
			"schema_version": configvalidate.SchemaVersion,
			"error_count":    0,
			"warning_count":  0,
			"files":          []map[string]any{},
			"issues":         []map[string]any{},
		}, true, nil
	}

	resp := configvalidate.ValidateFiles(inputs, configvalidate.Options{})
	filesOut := make([]map[string]any, 0, len(touchedConfigs))
	issuesOut := []map[string]any{}
	errorCount := 0
	warningCount := 0

	for _, fr := range resp.GetFiles() {
		touched := touchedConfigs[fr.GetPath()]
		fileValid := true
		for _, iss := range fr.GetIssues() {
			// For untouched sibling files, only surface cross-file missing check reference issues
			// caused by edits to the touched checks.yaml.
			if !touched && iss.GetCode() != configvalidate.CodeMissingCheckRef {
				continue
			}
			sev := "error"
			if iss.GetSeverity() == configv1.ValidationSeverity_VALIDATION_SEVERITY_WARNING {
				sev = "warning"
				warningCount++
			} else {
				errorCount++
				fileValid = false
			}
			item := map[string]any{
				"path":     iss.GetPath(),
				"kind":     configvalidate.KindName(iss.GetKind()),
				"code":     iss.GetCode(),
				"severity": sev,
				"message":  iss.GetMessage(),
			}
			if iss.GetEntry() != "" {
				item["entry"] = iss.GetEntry()
			}
			if iss.GetLine() > 0 {
				item["line"] = iss.GetLine()
			}
			issuesOut = append(issuesOut, item)
		}
		if touched {
			filesOut = append(filesOut, map[string]any{
				"path":        fr.GetPath(),
				"kind":        configvalidate.KindName(fr.GetKind()),
				"valid":       fileValid,
				"entry_count": fr.GetEntryCount(),
				"entries":     nonNilStrings(fr.GetEntries()),
			})
		}
	}

	valid := errorCount == 0
	return map[string]any{
		"valid":          valid,
		"schema_version": resp.GetSchemaVersion(),
		"error_count":    errorCount,
		"warning_count":  warningCount,
		"files":          filesOut,
		"issues":         issuesOut,
	}, valid, nil
}

func (b *Backend) collectValidationOverlaps(ctx context.Context, sliceRef *corev1.SliceRef, checkedPaths, excludeIDs []string) []map[string]any {
	out := []map[string]any{}
	if len(checkedPaths) == 0 || sliceRef == nil {
		return out
	}
	now := time.Now().UTC()
	csClient := b.changesets()

	var active []intents.ActiveIntent
	if intentResp, err := csClient.ListPathIntents(b.ctx(ctx), &corev1.ListPathIntentsRequest{Slice: sliceRef}); err == nil && intentResp != nil {
		for _, item := range intentResp.GetIntents() {
			exp, _ := time.Parse(time.RFC3339, item.GetExpiresAt())
			owner := firstNonEmpty(item.GetUsername(), item.GetSubjectId())
			if ctrl := strings.TrimSpace(item.GetControllerUsername()); ctrl != "" && owner != "" && ctrl != owner {
				owner = owner + " (controller: " + ctrl + ")"
			}
			active = append(active, intents.ActiveIntent{
				ID:               item.GetId(),
				SliceID:          item.GetSliceId(),
				Pattern:          item.GetPattern(),
				Message:          item.GetMessage(),
				CreatorSubjectID: item.GetSubjectId(),
				CreatorName:      owner,
				ChangesetID:      item.GetChangesetId(),
				ExpiresAt:        exp,
			})
		}
	}

	var openCS []intents.OpenChangeset
	if csResp, err := csClient.ListChangesets(b.ctx(ctx), &corev1.ListChangesetsRequest{
		AuthoringSlice: sliceRef,
		Statuses:       []string{"draft"},
		Summary:        true,
		Limit:          200,
	}); err == nil && csResp != nil {
		for _, item := range csResp.GetChangesets() {
			openCS = append(openCS, intents.OpenChangeset{
				ID:            item.GetId(),
				Title:         item.GetTitle(),
				Author:        item.GetAuthor(),
				AffectedPaths: item.GetAffectedPaths(),
			})
		}
	}

	warnings := intents.FindPathOverlaps(checkedPaths, active, openCS, intents.OverlapOptions{
		ExcludeChangesetIDs: excludeIDs,
		Now:                 now,
	})
	for _, w := range warnings {
		row := map[string]any{
			"kind":          w.Kind,
			"id":            w.ID,
			"matched_paths": nonNilStrings(w.MatchedPaths),
			"summary":       intents.FormatWarningLine(w, now),
		}
		if w.Kind == "changeset" {
			if handle := model.ShortChangesetID(w.ID); handle != "" {
				row["changeset"] = handle
			}
		}
		if w.Owner != "" {
			row["owner"] = w.Owner
		}
		if w.Pattern != "" {
			row["pattern"] = w.Pattern
		}
		if w.Message != "" {
			row["message"] = w.Message
		}
		if !w.ExpiresAt.IsZero() {
			row["expires_at"] = w.ExpiresAt.UTC().Format(time.RFC3339)
		}
		out = append(out, row)
	}
	return out
}

func (b *Backend) buildSubmitReadiness(ctx context.Context, cs *corev1.Changeset, current *corev1.Patchset, structuralValid bool) map[string]any {
	status := cs.GetStatus()
	blockedReason := ""
	if status != "submitted" {
		blockedReason = strings.TrimSpace(cs.GetSubmitBlockedReason())
	}

	// Conflicts on current patchset.
	conflicts := []map[string]any{}
	if current != nil {
		for _, c := range current.GetConflicts() {
			item := map[string]any{"path": c.GetPath()}
			if c.GetConflictClass() != "" {
				item["conflict_class"] = c.GetConflictClass()
			}
			conflicts = append(conflicts, item)
		}
	}

	// Submit requirements (prefer current patchset, fall back to changeset).
	reqs := cs.GetSubmitRequirements()
	if current != nil && current.GetSubmitRequirements() != nil {
		reqs = current.GetSubmitRequirements()
	}

	// Approvals.
	approvers := []string{}
	seenApprover := map[string]bool{}
	currentPSID := ""
	if current != nil {
		currentPSID = current.GetId()
	}
	for _, appr := range cs.GetApprovals() {
		if appr == nil {
			continue
		}
		if currentPSID != "" && appr.GetPatchsetId() != "" && appr.GetPatchsetId() != currentPSID {
			continue
		}
		who := firstNonEmpty(appr.GetUsername(), appr.GetSubjectId())
		if who != "" && !seenApprover[who] {
			seenApprover[who] = true
			approvers = append(approvers, who)
		}
	}
	sort.Strings(approvers)

	approvalReqs := []map[string]any{}
	approvalsSatisfied := true
	if as := cs.GetApprovalStatus(); as != nil {
		approvalsSatisfied = as.GetSatisfied()
		for _, r := range as.GetRequirements() {
			if r == nil {
				continue
			}
			row := map[string]any{
				"kind":      r.GetKind(),
				"satisfied": r.GetSatisfied(),
				"required":  r.GetRequired(),
				"current":   r.GetCurrent(),
			}
			if r.GetLabel() != "" {
				row["label"] = r.GetLabel()
			}
			if r.GetDetail() != "" {
				row["detail"] = r.GetDetail()
			}
			approvalReqs = append(approvalReqs, row)
		}
	} else if reqs != nil {
		needed := int(reqs.GetRequiredApprovals())
		if int(reqs.GetRequiredHumanApprovals()) > needed {
			needed = int(reqs.GetRequiredHumanApprovals())
		}
		if needed > 0 && len(approvers) < needed {
			approvalsSatisfied = false
		}
	}

	// Checks.
	requiredChecks := nonNilStrings(reqs.GetRequiredChecks())
	runsOut := []map[string]any{}
	runStatusByName := map[string]string{}
	if current != nil {
		if cc := b.checks(); cc != nil {
			if resp, err := cc.ListCheckRuns(b.ctx(ctx), &corev1.ListCheckRunsRequest{ChangesetId: cs.GetId(), PatchsetId: current.GetId()}); err == nil && resp != nil {
				dedup := b.deps.LatestCheckRuns
				if dedup == nil {
					dedup = LatestPatchsetCheckRuns
				}
				for _, run := range dedup(resp.GetRuns(), current.GetId()) {
					runStatusByName[run.GetCheckName()] = run.GetStatus()
					item := map[string]any{"name": run.GetCheckName(), "status": run.GetStatus()}
					if run.GetSummary() != "" {
						item["summary"] = run.GetSummary()
					}
					runsOut = append(runsOut, item)
				}
			}
		}
	}
	missingRequired := []map[string]any{}
	for _, name := range requiredChecks {
		st, ok := runStatusByName[name]
		if !ok {
			missingRequired = append(missingRequired, map[string]any{"name": name, "status": "missing"})
		} else if st != "passed" {
			missingRequired = append(missingRequired, map[string]any{"name": name, "status": st})
		}
	}

	submitReady := (status == "draft" || status == "open") &&
		blockedReason == "" &&
		len(conflicts) == 0 &&
		approvalsSatisfied &&
		len(missingRequired) == 0 &&
		structuralValid

	readiness := map[string]any{
		"status":       status,
		"submit_ready": submitReady,
		"approvals": map[string]any{
			"satisfied":    approvalsSatisfied,
			"count":        len(approvers),
			"approvers":    approvers,
			"requirements": approvalReqs,
		},
		"checks": map[string]any{
			"required":         requiredChecks,
			"missing_required": missingRequired,
			"runs":             runsOut,
		},
		"conflicts": conflicts,
	}
	if blockedReason != "" {
		readiness["submit_blocked_reason"] = blockedReason
	}
	return readiness
}

func nonNilStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

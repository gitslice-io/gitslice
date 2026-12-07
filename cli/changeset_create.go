package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/internal/cmd/auto"
	"gitslice.io/gitslice/contracts/hooks"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func (r Runner) runChangesetCreate(ctx context.Context, opts commandOptions, title string, empty emptyChangesetOptions, review reviewOptions) error {
	return r.runChangesetCreateWithOptions(ctx, opts, title, "", createSubmitOptions{}, empty, review)
}

func (r Runner) runChangesetCreateWithOptions(ctx context.Context, opts commandOptions, title, description string, submit createSubmitOptions, empty emptyChangesetOptions, review reviewOptions) error {
	if err := empty.validate(); err != nil {
		return err
	}
	cfg, ws, state, err := r.loadLocalState()
	if err != nil {
		return err
	}
	conn, err := r.dialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	changesetClient := corev1.NewChangesetServiceClient(conn)
	if err := r.guardChangesetCreate(ctx, cfg, state, changesetClient); err != nil {
		return err
	}
	var edits []*corev1.FileEdit
	if view, source, isLazy, err := r.lazyLayerEditSourceFor(ws, nil); err != nil {
		return err
	} else if isLazy {
		found, _, err := r.snapshotEditsFromSourceWithStats(
			ctx, conn, cfg, ws, source, BaseSnapshot{}, true,
			defaultCaptureHashConcurrency(), defaultUploadConcurrency(),
			r.reviewLazyEdits(opts, ws, view, nil, review),
		)
		if err != nil {
			return err
		}
		edits = found.edits
	} else {
		base, err := r.readBaseSnapshot()
		if err != nil {
			return err
		}
		edits, _, err = r.snapshotEditsReviewed(ctx, conn, cfg, ws, base, r.reviewEdits(opts, ws, base, review))
		if err != nil {
			return err
		}
	}
	if len(edits) == 0 && !empty.allowEmpty {
		return r.nothingToChange(opts, empty.ifChanged)
	}
	callCtx := authContext(ctx, cfg)
	cs, err := changesetClient.CreateChangeset(callCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
		TargetRef:      model.DefaultTargetRef,
		BaseCommitId:   state.BaseCommitID,
		Title:          title,
		Description:    description,
	})
	if err != nil {
		return err
	}
	patchset, err := changesetClient.UpdateChangeset(callCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:    cs.Id,
		BaseCommitId:   state.BaseCommitID,
		FileEdits:      edits,
		ConversationId: ws.ConversationID,
	})
	if err != nil {
		return err
	}
	state.ActiveStackID = cs.StackId
	state.CurrentChangesetID = cs.Id
	state.CurrentPatchsetID = patchset.Id
	if err := r.writeWorkspaceState(state); err != nil {
		return err
	}
	if submit.enabled {
		return r.runChangesetSubmit(ctx, opts, cs.Id, true, submit.timeout)
	}
	label := firstNonEmpty(displayChangesetID(cs), cs.Id)
	webURL := webResourceURL("/cs/" + label)
	warnings := r.collectPathOverlapWarnings(
		ctx,
		conn,
		cfg,
		&corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
		patchset.GetChangedPaths(),
		[]string{cs.Id},
	)
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, changesetOutput{
			ChangesetID:     cs.Id,
			PatchsetID:      patchset.Id,
			PatchsetNumber:  patchset.Number,
			StackID:         cs.StackId,
			WebURL:          webURL,
			OverlapWarnings: warnings,
		})
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(r.Stdout, "created changeset %s patchset %d\n", label, patchset.Number)
	if webURL != "" {
		fmt.Fprintf(r.Stdout, "view: %s\n", webURL)
	}
	printOverlapWarnings(r.Stdout, warnings)
	r.writeCreateAutomationsHint(ctx, conn, cfg, cs.Id, label)
	return nil
}

// emptyChangesetOptions says what gs create does when the workspace has no
// edits: by default it refuses, so a scheduled job does not land empty
// commits.
type emptyChangesetOptions struct {
	// ifChanged makes "nothing changed" a success that creates nothing.
	ifChanged bool
	// allowEmpty creates the empty changeset anyway.
	allowEmpty bool
}

func (o *emptyChangesetOptions) addFlags(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&o.ifChanged, "if-changed", false, "when nothing changed, create nothing and exit 0 (for scheduled jobs)")
	cmd.Flags().BoolVar(&o.allowEmpty, "allow-empty", false, "create the changeset even when nothing changed")
}

func (o emptyChangesetOptions) validate() error {
	if o.ifChanged && o.allowEmpty {
		return userError("invalid_args", "use --if-changed or --allow-empty, not both", "")
	}
	return nil
}

// nothingToChange answers a create with no edits: a no-op with --if-changed,
// else an error.
func (r Runner) nothingToChange(opts commandOptions, ifChanged bool) error {
	if !ifChanged {
		return userError("nothing_to_change", "nothing changed since the base, so no changeset was created",
			"Edit files first. In a scheduled job, pass --if-changed to make this a no-op that exits 0; --allow-empty creates an empty changeset anyway.")
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, map[string]any{"created": false, "reason": "nothing_to_change"})
	}
	if !opts.Quiet {
		fmt.Fprintln(r.Stdout, "nothing changed; no changeset created")
	}
	return nil
}

type createSubmitOptions struct {
	enabled bool
	timeout time.Duration
}

func (r Runner) runStackCreate(ctx context.Context, opts commandOptions, title, description, parentSelector string, root, sibling, all bool, submit createSubmitOptions, empty emptyChangesetOptions, review reviewOptions) error {
	return r.runStackCreateWithVerify(ctx, opts, title, description, parentSelector, root, sibling, all, submit, empty, review, false)
}

func (r Runner) runStackCreateWithVerify(ctx context.Context, opts commandOptions, title, description, parentSelector string, root, sibling, all bool, submit createSubmitOptions, empty emptyChangesetOptions, review reviewOptions, noVerify bool) error {
	_ = all
	if err := empty.validate(); err != nil {
		return err
	}
	title, err := r.requiredCommandMessage(opts, title, "Changeset title: ", "create requires --message", "Run gs create --message <title>.")
	if err != nil {
		return err
	}
	cfg, ws, state, err := r.loadLocalState()
	if err != nil {
		return err
	}
	if state.ActiveStackID == "" && state.CurrentChangesetID == "" && state.CurrentPatchsetID != "" {
		if err := rejectPreStackWorkspaceState(state); err != nil {
			return err
		}
	}
	conn, err := r.dialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := authContext(ctx, cfg)
	stackClient := corev1.NewChangesetStackServiceClient(conn)
	changesetClient := corev1.NewChangesetServiceClient(conn)

	if root && strings.TrimSpace(parentSelector) != "" {
		return userError("invalid_args", "use --root or --base, not both", "")
	}
	explicitBase := strings.TrimSpace(parentSelector) != ""
	if state.ActiveStackID == "" && state.CurrentChangesetID != "" {
		existingCS, err := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: state.CurrentChangesetID})
		switch {
		case err == nil && (existingCS.Status == "submitted" || existingCS.Status == "abandoned"):
			state.CurrentChangesetID = ""
			state.CurrentPatchsetID = ""
		case err == nil && existingCS.StackId != "":
			state.ActiveStackID = existingCS.StackId
		case grpcstatus.Code(err) == codes.NotFound:
			state.CurrentChangesetID = ""
			state.CurrentPatchsetID = ""
		case err != nil:
			return err
		case !explicitBase:
			label := firstNonEmpty(displayChangesetID(existingCS), model.ShortChangesetID(existingCS.GetId()), existingCS.GetId())
			return userError("workspace_changeset_exists",
				"workspace already has standalone draft changeset "+label,
				"Submit or abandon it first (gs submit "+label+"), or update it with gs cs update.")
		}
	}

	prevStackID := state.ActiveStackID
	prevChangesetID := state.CurrentChangesetID
	var oldStack *corev1.ChangesetStack
	if prevStackID != "" {
		oldStack, err = stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: prevStackID})
		if err != nil {
			if !explicitBase {
				return err
			}
			oldStack = nil
		}
	}

	stackID := prevStackID
	var stack *corev1.ChangesetStack
	newStack := root || stackID == ""
	if newStack {
		// The dependency tree is created once there are edits to put in it;
		// until then it has no entries, as a new one would.
		stack = &corev1.ChangesetStack{BaseCommitId: state.BaseCommitID}
	} else {
		stack = oldStack
	}

	parentID := strings.TrimSpace(parentSelector)
	parentPatchsetID := ""
	baseCommitID := state.BaseCommitID
	baseStack := stack
	baseParentID := ""
	advanceBaseSnapshot := false
	var adoptStandaloneParent *corev1.Changeset

	if explicitBase {
		parent, err := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: parentID})
		if err != nil {
			return err
		}
		if parent.AuthoringSlice != nil && (parent.AuthoringSlice.Account != ws.Account || parent.AuthoringSlice.Slice != ws.Slice) {
			return userError(
				"slice_mismatch",
				fmt.Sprintf("base changeset %s belongs to %s:%s, not %s:%s", firstNonEmpty(displayChangesetID(parent), parent.Id), parent.AuthoringSlice.Account, parent.AuthoringSlice.Slice, ws.Account, ws.Slice),
				"Workspaces cannot stack across slices.",
			)
		}
		if parent.Status == "abandoned" {
			return userError("invalid_base", "base changeset is abandoned", "Choose an open changeset or run gs sync.")
		}
		if parent.Status == "submitted" {
			return userError("invalid_base", "base changeset is already submitted", "Run gs sync and create a new changeset without --base.")
		}
		if strings.TrimSpace(parent.StackId) != "" {
			if oldStack != nil && oldStack.Id == parent.StackId {
				stack = oldStack
			} else {
				stack, err = stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: parent.StackId})
				if err != nil {
					return err
				}
			}
			if stack.Status == "closed" {
				return userError("invalid_base", "base changeset's dependency tree is closed", "Run gs sync and create a new changeset without --base.")
			}
			stackID = stack.Id
			newStack = false
			baseStack = stack
		} else {
			// Parent is a standalone draft: build a synthetic base stack so we
			// compute edits against its tree first, and adopt it as root when
			// creating the new stack on the server.
			adoptStandaloneParent = parent
			stackID = ""
			newStack = true
			baseStack = &corev1.ChangesetStack{
				BaseCommitId: firstNonEmpty(parent.BaseCommitId, state.BaseCommitID),
				RootEntryId:  parent.Id,
				Entries: []*corev1.ChangesetStackEntry{{
					ChangesetId: parent.Id,
					Changeset:   parent,
				}},
			}
			stack = baseStack
		}
		parentID = parent.Id
		parentPatchsetID = parent.CurrentPatchsetId
		baseCommitID = firstNonEmpty(baseStack.BaseCommitId, parent.BaseCommitId, state.BaseCommitID)
		if sibling && parentID != "" {
			parentEntry := stackEntryByChangesetSelector(baseStack, parentID)
			if parentEntry == nil {
				return userError("stack_entry_not_found", "base changeset not found", "Run gs deps to inspect available changesets.")
			}
			parentID = parentEntry.ParentChangesetId
			parentPatchsetID = ""
			if parentID == "" {
				adoptStandaloneParent = nil
			} else {
				parent, err = changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: parentID})
				if err != nil {
					return err
				}
				parentID = parent.Id
				parentPatchsetID = parent.CurrentPatchsetId
			}
		}
		if parentID != "" && parentPatchsetID == "" {
			return userError("parent_has_no_patchset", "base changeset has no current patchset", "Run gs modify on the parent before creating a child.")
		}
		baseParentID = parentID
	} else {
		if !root && state.CurrentChangesetID != "" {
			parentID = state.CurrentChangesetID
		}
		if sibling && parentID != "" {
			parentEntry := stackEntryByChangesetSelector(stack, parentID)
			if parentEntry == nil {
				return userError("stack_entry_not_found", "active changeset not found", "Run gs deps to inspect available changesets.")
			}
			parentID = parentEntry.ParentChangesetId
		}
		baseParentID = parentID
		if !newStack && stack.Status == "closed" && !sibling {
			// The workspace's previous stack has closed (all entries landed or
			// abandoned). Start a fresh stack instead of trying to attach a draft
			// onto a closed stack.
			newStack = true
			if parentID != "" {
				if prev, getErr := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: parentID}); getErr == nil {
					if prev.Status == "submitted" && prev.CommitId != "" {
						baseCommitID = prev.CommitId
						if lazy, lazyErr := r.currentLazyWorkspace(); lazyErr == nil && lazy == nil {
							advanceBaseSnapshot = true
						}
					} else {
						baseParentID = ""
					}
				} else {
					baseParentID = ""
				}
			}
			parentID = ""
			parentPatchsetID = ""
			stack = &corev1.ChangesetStack{BaseCommitId: baseCommitID}
		}
		if parentID != "" {
			parent, err := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: parentID})
			if err != nil {
				return err
			}
			parentID = parent.Id
			parentPatchsetID = parent.CurrentPatchsetId
			baseParentID = parentID
			if parentPatchsetID == "" {
				return userError("parent_has_no_patchset", "base changeset has no current patchset", "Run gs modify on the parent before creating a child.")
			}
		}
	}

	crossWorkspaceAttach := explicitBase && baseParentID != "" && (prevStackID == "" || prevStackID != stackID || prevChangesetID != baseParentID)

	var (
		base                 BaseSnapshot
		parentEffectiveBase  BaseSnapshot
		untouchedParentPaths map[string]bool
		lazyAncestorEdits    []*corev1.FileEdit
		isLazyWorkspace      bool
		edits                []*corev1.FileEdit
		rescanEdits          func() ([]*corev1.FileEdit, error)
	)
	if view, source, isLazy, err := r.lazyLayerEditSourceFor(ws, nil); err != nil {
		return err
	} else if isLazy {
		isLazyWorkspace = true
		ancestorBaseCommit := firstNonEmpty(state.BaseCommitID, view.Record().BaseCommit, ws.BaseCommitID)
		ancestorEdits, err := r.resolveStackAncestorEdits(ctx, conn, cfg, ancestorBaseCommit, baseStack, baseParentID)
		if err != nil {
			return err
		}
		lazyAncestorEdits = ancestorEdits
		var allowedTouchedPaths map[string]bool
		if crossWorkspaceAttach {
			source.ignoreUntouchedAncestors = true
			if prevStackID != "" && oldStack != nil && prevChangesetID != "" && prevStackID != stackID {
				prevEdits, prevErr := r.resolveStackAncestorEdits(ctx, conn, cfg, ancestorBaseCommit, oldStack, prevChangesetID)
				if prevErr == nil {
					prevSource := source
					prevSource.ancestorEdits = prevEdits
					prevSource.ignoreUntouchedAncestors = false
					if prevFound, prevScanErr := prevSource.edits(ctx, BaseSnapshot{}, defaultCaptureHashConcurrency()); prevScanErr == nil {
						allowedTouchedPaths = make(map[string]bool, len(prevFound.edits))
						for _, e := range prevFound.edits {
							if e != nil && e.Path != "" {
								allowedTouchedPaths[e.Path] = true
							}
						}
					}
				}
			}
		}
		source.ancestorEdits = ancestorEdits
		scan := func() ([]*corev1.FileEdit, error) {
			found, _, scanErr := r.snapshotEditsFromSourceWithStats(
				ctx, conn, cfg, ws, source, BaseSnapshot{}, true,
				defaultCaptureHashConcurrency(), defaultUploadConcurrency(),
				r.reviewLazyEdits(opts, ws, view, ancestorEdits, review),
			)
			if scanErr != nil {
				return nil, scanErr
			}
			if allowedTouchedPaths == nil {
				return found.edits, nil
			}
			filtered := make([]*corev1.FileEdit, 0, len(found.edits))
			for _, e := range found.edits {
				if e != nil && allowedTouchedPaths[e.Path] {
					filtered = append(filtered, e)
				}
			}
			return filtered, nil
		}
		edits, err = scan()
		if err != nil {
			return err
		}
		rescanEdits = scan
	} else {
		localBase, err := r.readBaseSnapshot()
		if err != nil {
			return err
		}
		parentEffectiveBase, err = r.stackSnapshotThroughChangesetFromBase(ctx, conn, cfg, ws, localBase, baseStack, baseParentID)
		if err != nil {
			return err
		}
		base = parentEffectiveBase
		if crossWorkspaceAttach {
			prevEffectiveBase := localBase
			if prevStackID != "" && oldStack != nil && prevChangesetID != "" {
				if prevSnap, prevErr := r.stackSnapshotThroughChangesetFromBase(ctx, conn, cfg, ws, localBase, oldStack, prevChangesetID); prevErr == nil {
					prevEffectiveBase = prevSnap
				}
			}
			diskFiles, err := r.scanWorkspaceFiles(ws, localBase.Files)
			if err != nil {
				return err
			}
			adjustedFiles := make(map[string]BaseSnapshotFile, len(parentEffectiveBase.Files))
			for k, v := range parentEffectiveBase.Files {
				adjustedFiles[k] = v
			}
			diffPaths := map[string]struct{}{}
			for p := range parentEffectiveBase.Files {
				diffPaths[p] = struct{}{}
			}
			for p := range prevEffectiveBase.Files {
				diffPaths[p] = struct{}{}
			}
			untouchedParentPaths = map[string]bool{}
			for p := range diffPaths {
				parentFile, parentOK := parentEffectiveBase.Files[p]
				prevFile, prevOK := prevEffectiveBase.Files[p]
				if sameSnapshotFile(parentFile, parentOK, prevFile, prevOK) {
					continue
				}
				diskFile, diskOK := diskFiles[p]
				if sameSnapshotFile(diskFile.BaseSnapshotFile, diskOK, prevFile, prevOK) {
					// This workspace never modified p relative to its prior base;
					// preserve parent's version of p instead of reverting/deleting it.
					if prevOK {
						adjustedFiles[p] = prevFile
					} else {
						delete(adjustedFiles, p)
					}
					untouchedParentPaths[p] = true
				}
			}
			base = BaseSnapshot{CommitID: parentEffectiveBase.CommitID, Files: adjustedFiles}
		}
		scan := func() ([]*corev1.FileEdit, error) {
			e, _, scanErr := r.snapshotEditsReviewed(ctx, conn, cfg, ws, base, r.reviewEdits(opts, ws, base, review))
			return e, scanErr
		}
		edits, err = scan()
		if err != nil {
			return err
		}
		rescanEdits = scan
	}
	if len(edits) == 0 && !empty.allowEmpty {
		return r.nothingToChange(opts, empty.ifChanged)
	}
	if !noVerify {
		if wsRoot, rootErr := r.workspaceRoot(); rootErr == nil {
			hookBase, hbErr := r.loadWorkspaceBaseSnapshotForHooks(ws)
			if hbErr == nil {
				hookEvents := []hooks.Event{hooks.EventPreCreate, hooks.EventCommitMsg}
				_, autofixRan, hookErr := r.runWorkspaceHooks(ctx, opts, conn, cfg, ws, wsRoot, hookBase, hookEvents, editSlicePaths(edits), title, false)
				if hookErr != nil {
					return hookErr
				}
				if autofixRan && rescanEdits != nil {
					edits, err = rescanEdits()
					if err != nil {
						return err
					}
				}
			}
		}
	}
	if newStack {
		stackTitle := title
		stackBaseCommitID := baseCommitID
		if adoptStandaloneParent != nil {
			stackTitle = firstNonEmpty(strings.TrimSpace(adoptStandaloneParent.Title), title)
			stackBaseCommitID = firstNonEmpty(adoptStandaloneParent.BaseCommitId, baseCommitID)
		}
		stack, err = stackClient.CreateStack(callCtx, &corev1.CreateStackRequest{
			AuthoringSlice: &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
			TargetRef:      model.DefaultTargetRef,
			BaseCommitId:   stackBaseCommitID,
			Title:          stackTitle,
		})
		if err != nil {
			return err
		}
		stackID = stack.Id
	}
	cs, err := stackClient.AddStackEntry(callCtx, &corev1.AddStackEntryRequest{
		StackId:           stackID,
		Title:             title,
		Description:       description,
		ParentChangesetId: parentID,
		ParentPatchsetId:  parentPatchsetID,
	})
	if err != nil {
		return err
	}
	updateReq := &corev1.UpdateChangesetRequest{
		ChangesetId:    cs.Id,
		BaseCommitId:   baseCommitID,
		FileEdits:      edits,
		ConversationId: ws.ConversationID,
	}
	if parentPatchsetID != "" {
		updateReq.BaseKind = "patchset"
		updateReq.BasePatchsetId = parentPatchsetID
		updateReq.ExpectedParentPatchsetId = parentPatchsetID
	}
	patchset, err := changesetClient.UpdateChangeset(callCtx, updateReq)
	if err != nil {
		return err
	}
	if advanceBaseSnapshot {
		state.BaseCommitID = baseCommitID
		base.CommitID = baseCommitID
		if err := r.writeBaseSnapshot(base); err != nil {
			return err
		}
	}
	if crossWorkspaceAttach {
		if !isLazyWorkspace && len(untouchedParentPaths) > 0 {
			if wsRoot, rootErr := r.workspaceRoot(); rootErr == nil {
				if err := r.materializeSnapshotDeltaAt(ctx, conn, cfg, ws, wsRoot, base, parentEffectiveBase, untouchedParentPaths); err != nil {
					return err
				}
			}
		} else if isLazyWorkspace && len(lazyAncestorEdits) > 0 {
			if lazy, lazyErr := r.currentLazyWorkspace(); lazyErr == nil && lazy != nil {
				if editsSnap, snapErr := lazy.FetchEditsSnapshotAllowOffline(); snapErr == nil && editsSnap.LiveMount {
					combinedEdits := make([]*corev1.FileEdit, 0, len(lazyAncestorEdits)+len(edits))
					combinedEdits = append(combinedEdits, lazyAncestorEdits...)
					combinedEdits = append(combinedEdits, edits...)
					if diff, diffErr := r.lazyFileEditsDiff(ctx, conn, cfg, ws, lazy, nil, combinedEdits); diffErr == nil {
						_ = r.switchLazyWorkspaceWithDiff(ctx, lazy, ws, nil, diff, lazySwitchOptions{EditsSnap: editsSnap, SkipAutoCheckpoint: true})
					}
				}
			}
		}
	}
	state.ActiveStackID = stackID
	state.CurrentChangesetID = cs.Id
	state.CurrentPatchsetID = patchset.Id
	if err := r.writeWorkspaceState(state); err != nil {
		return err
	}
	link := webResourceURL("/cs/" + firstNonEmpty(displayChangesetID(cs), cs.Id))
	var activeStack *corev1.ChangesetStack
	if stackID != "" {
		activeStack, _ = corev1.NewChangesetStackServiceClient(conn).GetStack(callCtx, &corev1.GetStackRequest{StackId: stackID})
	}
	warnings := r.collectPathOverlapWarnings(
		ctx,
		conn,
		cfg,
		&corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
		patchset.GetChangedPaths(),
		excludeChangesetIDsFromStack(cs.Id, activeStack),
	)
	label := firstNonEmpty(displayChangesetID(cs), cs.Id)
	if !opts.JSONOutput() && !opts.Quiet {
		fmt.Fprintf(r.Stdout, "created %s patchset %d\n", label, patchset.Number)
		if link != "" {
			fmt.Fprintf(r.Stdout, "view: %s\n", link)
		}
		fmt.Fprintf(r.Stdout, "dependencies: %s\n", stackID)
		printOverlapWarnings(r.Stdout, warnings)
		if !submit.enabled {
			r.writeCreateAutomationsHint(ctx, conn, cfg, cs.Id, label)
		}
	}
	out := changesetOutput{
		ChangesetID:     cs.Id,
		PatchsetID:      patchset.Id,
		PatchsetNumber:  patchset.Number,
		StackID:         stackID,
		WebURL:          link,
		OverlapWarnings: warnings,
	}
	var submitErr error
	if submit.enabled {
		res, err := r.submitWhenChecksReport(ctx, opts, conn, cfg, state, submit.timeout)
		if err != nil {
			// The changeset exists either way; say which it is.
			if opts.JSONOutput() {
				_ = r.writeJSONOutput(opts, out)
			}
			return err
		}
		displaySubmitStackResponse(res)
		result := submitDependenciesOutputFromProto(res)
		out.Submit = &result
		if res.Status == "partial" {
			submitErr = userError("submit_blocked", "created "+label+" but could not submit it", "Fix what blocks it, then run gs submit.")
		}
		if !opts.JSONOutput() && !opts.Quiet {
			r.writeSubmitResultsText(res)
			if submitErr == nil {
				postAutomations := r.fetchPostSubmitAutomations(ctx, conn, cfg, cs.Id)
				r.writePostSubmitAutomationsHint(label, postAutomations)
			}
		}
		auto.ReportFailingChecks(r.asApp(), r.autoDeps(), ctx, conn, cfg, opts, res)
	}
	if opts.JSONOutput() {
		if err := r.writeJSONOutput(opts, out); err != nil {
			return err
		}
	}
	return submitErr
}

func (r Runner) requiredCommandMessage(opts commandOptions, value, prompt, message, hint string) (string, error) {
	value = strings.TrimSpace(value)
	if value != "" {
		return value, nil
	}
	if opts.Quiet || opts.NonInteractive || os.Getenv("TERM") == "dumb" || !isTerminal(r.stdin()) {
		return "", userError("message_required", message, hint)
	}
	fmt.Fprint(r.stderr(), prompt)
	line, err := bufio.NewReader(r.stdin()).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	value = strings.TrimSpace(line)
	if value == "" {
		return "", userError("message_required", message, hint)
	}
	return value, nil
}

func (r Runner) guardChangesetCreate(ctx context.Context, cfg UserConfig, state WorkspaceState, changesetClient corev1.ChangesetServiceClient) error {
	if state.CurrentChangesetID == "" {
		return nil
	}
	cs, err := changesetClient.GetChangeset(authContext(ctx, cfg), &corev1.GetChangesetRequest{ChangesetId: state.CurrentChangesetID})
	if err != nil {
		if grpcstatus.Code(err) == codes.NotFound {
			return nil
		}
		return err
	}
	switch cs.Status {
	case "submitted", "abandoned":
		return nil
	}
	label := firstNonEmpty(displayChangesetID(cs), model.ShortChangesetID(state.CurrentChangesetID), state.CurrentChangesetID)
	if cs.Status == "draft" || cs.Status == "" {
		return userError(
			"workspace_changeset_exists",
			"workspace already has draft changeset "+label,
			"Run gs cs update to add a new patchset, or submit/abandon the current changeset before creating another one.",
		)
	}
	return userError(
		"workspace_changeset_exists",
		fmt.Sprintf("workspace already has changeset %s with status %s", label, cs.Status),
		"Run gs cs status "+label+" to inspect it before creating another changeset.",
	)
}

package changeset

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
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/contracts/hooks"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// EmptyChangesetOptions says what gs create does when the workspace has no
// edits: by default it refuses, so a scheduled job does not land empty
// commits.
type EmptyChangesetOptions struct {
	// IfChanged makes "nothing changed" a success that creates nothing.
	IfChanged bool
	// AllowEmpty creates the empty changeset anyway.
	AllowEmpty bool
}

// AddFlags registers --if-changed and --allow-empty on cmd.
func (o *EmptyChangesetOptions) AddFlags(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&o.IfChanged, "if-changed", false, "when nothing changed, create nothing and exit 0 (for scheduled jobs)")
	cmd.Flags().BoolVar(&o.AllowEmpty, "allow-empty", false, "create the changeset even when nothing changed")
}

// Validate rejects mutually exclusive --if-changed and --allow-empty flags.
func (o EmptyChangesetOptions) Validate() error {
	if o.IfChanged && o.AllowEmpty {
		return clibase.UserError("invalid_args", "use --if-changed or --allow-empty, not both", "")
	}
	return nil
}

// CreateSubmitOptions controls `--submit` on `gs create` / `gs cs create`.
type CreateSubmitOptions struct {
	Enabled bool
	Timeout time.Duration
}

// RunChangesetCreate creates a standalone changeset (`gs cs create`) without --submit.
func RunChangesetCreate(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, title string, empty EmptyChangesetOptions, review ReviewOptions) error {
	return RunChangesetCreateWithOptions(app, deps, ctx, opts, title, "", CreateSubmitOptions{}, empty, review)
}

// RunChangesetCreateWithOptions creates a standalone changeset (`gs cs create`).
func RunChangesetCreateWithOptions(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, title, description string, submit CreateSubmitOptions, empty EmptyChangesetOptions, review ReviewOptions) error {
	if err := empty.Validate(); err != nil {
		return err
	}
	cfg, ws, state, err := deps.loadLocalState(app)
	if err != nil {
		return err
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	changesetClient := corev1.NewChangesetServiceClient(conn)
	if err := GuardChangesetCreate(deps, ctx, cfg, state, changesetClient); err != nil {
		return err
	}
	host := deps.worktreeHost(app)
	clearConflicts, err := checkCreateSyncConflicts(app, deps, host, ws, "gs cs create")
	if err != nil {
		return err
	}
	var edits []*corev1.FileEdit
	if view, source, isLazy, err := worktree.LazyLayerEditSourceFor(host, ws, nil); err != nil {
		return err
	} else if isLazy {
		found, _, err := worktree.SnapshotEditsFromSourceWithStats(
			ctx, host, conn, cfg, ws, source, workspace.BaseSnapshot{}, true,
			transfer.DefaultCaptureHashConcurrency(), transfer.DefaultUploadConcurrency(),
			ReviewLazyEdits(app, deps, opts, ws, view, nil, review),
		)
		if err != nil {
			return err
		}
		edits = found.Edits
	} else {
		base, err := deps.readBaseSnapshot(app)
		if err != nil {
			return err
		}
		edits, _, err = worktree.SnapshotEditsReviewed(ctx, host, conn, cfg, ws, base, ReviewEdits(app, opts, ws, base, review))
		if err != nil {
			return err
		}
	}
	if len(edits) == 0 && !empty.AllowEmpty {
		return NothingToChange(app, opts, empty.IfChanged)
	}
	var localAttestations []*corev1.LocalCheckAttestation
	if deps.ResolveLocalAttestations != nil {
		localAttestations, err = deps.resolveLocalAttestations(app, ctx, opts, cfg, ws, state.BaseCommitID, edits, edits, submit.Enabled)
		if err != nil {
			return err
		}
	}
	callCtx := deps.authContext(ctx, cfg)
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
		ChangesetId:       cs.Id,
		BaseCommitId:      state.BaseCommitID,
		FileEdits:         edits,
		ConversationId:    ws.ConversationID,
		LocalAttestations: localAttestations,
	})
	if err != nil {
		abandonEmptyChangesetBestEffort(callCtx, changesetClient, cs.Id)
		return err
	}
	state.ActiveStackID = cs.StackId
	state.CurrentChangesetID = cs.Id
	state.CurrentPatchsetID = patchset.Id
	if err := deps.writeWorkspaceState(app, state); err != nil {
		return err
	}
	if clearConflicts {
		if err := deps.clearWorkspaceConflictState(app); err != nil {
			return err
		}
	}
	secretsAllowed := false
	if deps.AllowSecrets {
		if _, err := allowPatchsetSecrets(app, deps, ctx, opts, conn, cfg, cs.Id, patchset.Id); err != nil {
			return err
		}
		secretsAllowed = true
	}
	convOut, err := maybeAttachOrAdvanceConversation(app, deps, ctx, opts, conn, cfg, cs.Id, patchset)
	if err != nil {
		return err
	}
	if submit.Enabled {
		return RunChangesetSubmit(app, deps, ctx, opts, cs.Id, true, submit.Timeout)
	}
	label := clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.Id)
	webURL := clibase.WebResourceURL("/cs/" + label)
	var warnings []OverlapWarningOutput
	if deps.CollectPathOverlapWarnings != nil {
		warnings = deps.CollectPathOverlapWarnings(
			ctx,
			conn,
			cfg,
			&corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
			patchset.GetChangedPaths(),
			[]string{cs.Id},
		)
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, ChangesetOutput{
			ChangesetID:     cs.Id,
			PatchsetID:      patchset.Id,
			PatchsetNumber:  patchset.Number,
			StackID:         cs.StackId,
			WebURL:          webURL,
			OverlapWarnings: warnings,
			Conversation:    convOut,
			SecretsAllowed:  secretsAllowed,
		})
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(app.Stdout(), "created changeset %s v%d\n", label, patchset.Number)
	if webURL != "" {
		fmt.Fprintf(app.Stdout(), "view: %s\n", webURL)
	}
	if convOut != nil {
		fmt.Fprintf(app.Stdout(), "conversation: %s\n", formatConversationBrief(*convOut))
	}
	printOverlapWarningsVerbose(app.Stdout(), warnings, opts.Verbose)
	WriteCreateWorkflowsHint(app, deps, ctx, conn, cfg, cs.Id, label)
	return nil
}

// NothingToChange answers a create with no edits: a no-op with --if-changed,
// else an error.
func NothingToChange(app clibase.App, opts clibase.Options, ifChanged bool) error {
	if !ifChanged {
		return clibase.UserError("nothing_to_change", "nothing changed since the base, so no changeset was created",
			"Edit files first. In a scheduled job, pass --if-changed to make this a no-op that exits 0; --allow-empty creates an empty changeset anyway.")
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{"created": false, "reason": "nothing_to_change"})
	}
	if !opts.Quiet {
		fmt.Fprintln(app.Stdout(), "nothing changed; no changeset created")
	}
	return nil
}

// RunStackCreate creates a stacked (or root) changeset (`gs create`) with hooks enabled.
func RunStackCreate(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, title, description, parentSelector string, root, sibling, all bool, submit CreateSubmitOptions, empty EmptyChangesetOptions, review ReviewOptions) error {
	return RunStackCreateWithVerify(app, deps, ctx, opts, title, description, parentSelector, root, sibling, all, submit, empty, review, false)
}

// RunStackCreateWithVerify creates a stacked (or root) changeset (`gs create`)
// with optional `--no-verify` hook bypass.
func RunStackCreateWithVerify(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, title, description, parentSelector string, root, sibling, all bool, submit CreateSubmitOptions, empty EmptyChangesetOptions, review ReviewOptions, noVerify bool) error {
	_ = all
	if err := empty.Validate(); err != nil {
		return err
	}
	title, err := RequiredCommandMessage(app, opts, title, "Changeset title: ", "create requires --message", "Run gs create --message <title>.")
	if err != nil {
		return err
	}
	cfg, ws, state, err := deps.loadLocalState(app)
	if err != nil {
		return err
	}
	if state.ActiveStackID == "" && state.CurrentChangesetID == "" && state.CurrentPatchsetID != "" {
		if err := RejectPreStackWorkspaceState(state); err != nil {
			return err
		}
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := deps.authContext(ctx, cfg)
	stackClient := corev1.NewChangesetStackServiceClient(conn)
	changesetClient := corev1.NewChangesetServiceClient(conn)

	if root && strings.TrimSpace(parentSelector) != "" {
		return clibase.UserError("invalid_args", "use --root or --base, not both", "")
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
			label := clibase.FirstNonEmpty(DisplayChangesetID(existingCS), model.ShortChangesetID(existingCS.GetId()), existingCS.GetId())
			return clibase.UserError("workspace_changeset_exists",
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
			return clibase.UserError(
				"slice_mismatch",
				fmt.Sprintf("base changeset %s belongs to %s/%s, not %s/%s", clibase.FirstNonEmpty(DisplayChangesetID(parent), parent.Id), parent.AuthoringSlice.Account, parent.AuthoringSlice.Slice, ws.Account, ws.Slice),
				"Workspaces cannot stack across slices.",
			)
		}
		if parent.Status == "abandoned" {
			return clibase.UserError("invalid_base", "base changeset is abandoned", "Choose an open changeset or run gs sync.")
		}
		if parent.Status == "submitted" {
			return clibase.UserError("invalid_base", "base changeset is already submitted", "Run gs sync and create a new changeset without --base.")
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
				return clibase.UserError("invalid_base", "base changeset's dependency tree is closed", "Run gs sync and create a new changeset without --base.")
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
				BaseCommitId: clibase.FirstNonEmpty(parent.BaseCommitId, state.BaseCommitID),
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
		baseCommitID = clibase.FirstNonEmpty(baseStack.BaseCommitId, parent.BaseCommitId, state.BaseCommitID)
		if sibling && parentID != "" {
			parentEntry := StackEntryByChangesetSelector(baseStack, parentID)
			if parentEntry == nil {
				return clibase.UserError("stack_entry_not_found", "base changeset not found", "Run gs deps to inspect available changesets.")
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
			return clibase.UserError("parent_has_no_patchset", "base changeset has no current patchset", "Run gs modify on the parent before creating a child.")
		}
		baseParentID = parentID
	} else {
		if !root && state.CurrentChangesetID != "" {
			parentID = state.CurrentChangesetID
		}
		if sibling && parentID != "" {
			parentEntry := StackEntryByChangesetSelector(stack, parentID)
			if parentEntry == nil {
				return clibase.UserError("stack_entry_not_found", "active changeset not found", "Run gs deps to inspect available changesets.")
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
						if lazy, lazyErr := deps.currentLazyWorkspace(); lazyErr == nil && lazy == nil {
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
				return clibase.UserError("parent_has_no_patchset", "base changeset has no current patchset", "Run gs modify on the parent before creating a child.")
			}
		}
	}

	crossWorkspaceAttach := explicitBase && baseParentID != "" && (prevStackID == "" || prevStackID != stackID || prevChangesetID != baseParentID)
	host := deps.worktreeHost(app)
	clearConflicts, err := checkCreateSyncConflicts(app, deps, host, ws, "gs create")
	if err != nil {
		return err
	}

	var (
		base                 workspace.BaseSnapshot
		localBase            workspace.BaseSnapshot
		parentEffectiveBase  workspace.BaseSnapshot
		untouchedParentPaths map[string]bool
		lazyAncestorEdits    []*corev1.FileEdit
		lazyBaseCommit       string
		lazyLayerView        worktree.LayerView
		isLazyWorkspace      bool
		edits                []*corev1.FileEdit
		rescanEdits          func() ([]*corev1.FileEdit, error)
	)
	if view, source, isLazy, err := worktree.LazyLayerEditSourceFor(host, ws, nil); err != nil {
		return err
	} else if isLazy {
		isLazyWorkspace = true
		lazyLayerView = view
		ancestorBaseCommit := clibase.FirstNonEmpty(state.BaseCommitID, layerViewBaseCommit(view), ws.BaseCommitID)
		lazyBaseCommit = ancestorBaseCommit
		ancestorEdits, err := worktree.ResolveStackAncestorEdits(ctx, host, conn, cfg, ancestorBaseCommit, baseStack, baseParentID)
		if err != nil {
			return err
		}
		lazyAncestorEdits = ancestorEdits
		var allowedTouchedPaths map[string]bool
		if crossWorkspaceAttach {
			source.IgnoreUntouchedAncestors = true
			if prevStackID != "" && oldStack != nil && prevChangesetID != "" && prevStackID != stackID {
				prevEdits, prevErr := worktree.ResolveStackAncestorEdits(ctx, host, conn, cfg, ancestorBaseCommit, oldStack, prevChangesetID)
				if prevErr == nil {
					prevSource := source
					prevSource.AncestorEdits = prevEdits
					prevSource.IgnoreUntouchedAncestors = false
					if prevFound, prevScanErr := prevSource.Edits(ctx, workspace.BaseSnapshot{}, transfer.DefaultCaptureHashConcurrency()); prevScanErr == nil {
						allowedTouchedPaths = make(map[string]bool, len(prevFound.Edits))
						for _, e := range prevFound.Edits {
							if e != nil && e.Path != "" {
								allowedTouchedPaths[e.Path] = true
							}
						}
					}
				}
			}
		}
		source.AncestorEdits = ancestorEdits
		scan := func() ([]*corev1.FileEdit, error) {
			found, _, scanErr := worktree.SnapshotEditsFromSourceWithStats(
				ctx, host, conn, cfg, ws, source, workspace.BaseSnapshot{}, true,
				transfer.DefaultCaptureHashConcurrency(), transfer.DefaultUploadConcurrency(),
				ReviewLazyEdits(app, deps, opts, ws, view, ancestorEdits, review),
			)
			if scanErr != nil {
				return nil, scanErr
			}
			if allowedTouchedPaths == nil {
				return found.Edits, nil
			}
			filtered := make([]*corev1.FileEdit, 0, len(found.Edits))
			for _, e := range found.Edits {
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
		localBase, err = deps.readBaseSnapshot(app)
		if err != nil {
			return err
		}
		parentEffectiveBase, err = worktree.StackSnapshotThroughChangesetFromBase(ctx, host, conn, cfg, ws, localBase, baseStack, baseParentID)
		if err != nil {
			return err
		}
		base = parentEffectiveBase
		if crossWorkspaceAttach {
			prevEffectiveBase := localBase
			if prevStackID != "" && oldStack != nil && prevChangesetID != "" {
				if prevSnap, prevErr := worktree.StackSnapshotThroughChangesetFromBase(ctx, host, conn, cfg, ws, localBase, oldStack, prevChangesetID); prevErr == nil {
					prevEffectiveBase = prevSnap
				}
			}
			diskFiles, err := worktree.ScanFiles(host, ws, localBase.Files)
			if err != nil {
				return err
			}
			adjustedFiles := make(map[string]workspace.BaseSnapshotFile, len(parentEffectiveBase.Files))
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
				if worktree.SameSnapshotFile(parentFile, parentOK, prevFile, prevOK) {
					continue
				}
				diskFile, diskOK := diskFiles[p]
				if worktree.SameSnapshotFile(diskFile.BaseSnapshotFile, diskOK, prevFile, prevOK) {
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
			base = workspace.BaseSnapshot{CommitID: parentEffectiveBase.CommitID, Files: adjustedFiles}
		}
		scan := func() ([]*corev1.FileEdit, error) {
			e, _, scanErr := worktree.SnapshotEditsReviewed(ctx, host, conn, cfg, ws, base, ReviewEdits(app, opts, ws, base, review))
			return e, scanErr
		}
		edits, err = scan()
		if err != nil {
			return err
		}
		rescanEdits = scan
	}
	if len(edits) == 0 && !empty.AllowEmpty {
		return NothingToChange(app, opts, empty.IfChanged)
	}
	if !noVerify && deps.RunWorkspaceHooks != nil {
		if wsRoot, rootErr := deps.workspaceRoot(app); rootErr == nil {
			var (
				hookBase workspace.BaseSnapshot
				hbErr    error
			)
			if deps.LoadBaseSnapshotForHooks != nil {
				hookBase, hbErr = deps.LoadBaseSnapshotForHooks(ws)
			} else {
				hookBase, hbErr = deps.readBaseSnapshot(app)
			}
			if hbErr == nil {
				hookEvents := []hooks.Event{hooks.EventPreCreate, hooks.EventCommitMsg}
				_, autofixRan, hookErr := deps.RunWorkspaceHooks(ctx, opts, conn, cfg, ws, wsRoot, hookBase, hookEvents, editSlicePaths(edits), title, false)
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
	var localAttestations []*corev1.LocalCheckAttestation
	if deps.ResolveLocalAttestations != nil {
		cacheBaseCommitID := clibase.FirstNonEmpty(state.BaseCommitID, baseCommitID, ws.BaseCommitID)
		cacheEdits := edits
		if isLazyWorkspace {
			if lazyBaseCommit != "" {
				cacheBaseCommitID = lazyBaseCommit
			}
			if len(lazyAncestorEdits) > 0 && lazyLayerView != nil {
				if composed, cerr := worktree.ComposeLazyEffectiveEdits(ws, lazyLayerView.Base(), lazyAncestorEdits, edits); cerr == nil {
					cacheEdits = composed
				}
			}
		} else if parentID != "" {
			if composed, cerr := worktree.EffectiveWorkspaceEdits(ws, localBase, parentEffectiveBase, edits); cerr == nil {
				cacheEdits = composed
			}
		}
		localAttestations, err = deps.resolveLocalAttestations(app, ctx, opts, cfg, ws, cacheBaseCommitID, cacheEdits, edits, submit.Enabled)
		if err != nil {
			return err
		}
	}
	if newStack {
		stackTitle := title
		stackBaseCommitID := baseCommitID
		if adoptStandaloneParent != nil {
			stackTitle = clibase.FirstNonEmpty(strings.TrimSpace(adoptStandaloneParent.Title), title)
			stackBaseCommitID = clibase.FirstNonEmpty(adoptStandaloneParent.BaseCommitId, baseCommitID)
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
		ChangesetId:       cs.Id,
		BaseCommitId:      baseCommitID,
		FileEdits:         edits,
		ConversationId:    ws.ConversationID,
		LocalAttestations: localAttestations,
	}
	if parentPatchsetID != "" {
		updateReq.BaseKind = "patchset"
		updateReq.BasePatchsetId = parentPatchsetID
		updateReq.ExpectedParentPatchsetId = parentPatchsetID
	}
	patchset, err := changesetClient.UpdateChangeset(callCtx, updateReq)
	if err != nil {
		abandonEmptyChangesetBestEffort(callCtx, changesetClient, cs.Id)
		return err
	}
	if advanceBaseSnapshot {
		state.BaseCommitID = baseCommitID
		base.CommitID = baseCommitID
		if err := deps.writeBaseSnapshot(app, base); err != nil {
			return err
		}
	}
	if crossWorkspaceAttach {
		if !isLazyWorkspace && len(untouchedParentPaths) > 0 && deps.MaterializeSnapshotDeltaAt != nil {
			if wsRoot, rootErr := deps.workspaceRoot(app); rootErr == nil {
				if err := deps.MaterializeSnapshotDeltaAt(ctx, conn, cfg, ws, wsRoot, base, parentEffectiveBase, untouchedParentPaths); err != nil {
					return err
				}
			}
		} else if isLazyWorkspace && len(lazyAncestorEdits) > 0 {
			if lazy, lazyErr := deps.currentLazyWorkspace(); lazyErr == nil && lazy != nil {
				combinedEdits := make([]*corev1.FileEdit, 0, len(lazyAncestorEdits)+len(edits))
				combinedEdits = append(combinedEdits, lazyAncestorEdits...)
				combinedEdits = append(combinedEdits, edits...)
				_ = lazy.ApplyCrossWorkspaceEdits(ctx, conn, cfg, ws, combinedEdits)
			}
		}
	}
	state.ActiveStackID = stackID
	state.CurrentChangesetID = cs.Id
	state.CurrentPatchsetID = patchset.Id
	if err := deps.writeWorkspaceState(app, state); err != nil {
		return err
	}
	if clearConflicts {
		if err := deps.clearWorkspaceConflictState(app); err != nil {
			return err
		}
	}
	secretsAllowed := false
	if deps.AllowSecrets {
		if _, err := allowPatchsetSecrets(app, deps, ctx, opts, conn, cfg, cs.Id, patchset.Id); err != nil {
			return err
		}
		secretsAllowed = true
	}
	convOut, err := maybeAttachOrAdvanceConversation(app, deps, ctx, opts, conn, cfg, cs.Id, patchset)
	if err != nil {
		return err
	}
	link := clibase.WebResourceURL("/cs/" + clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.Id))
	var activeStack *corev1.ChangesetStack
	if stackID != "" {
		activeStack, _ = corev1.NewChangesetStackServiceClient(conn).GetStack(callCtx, &corev1.GetStackRequest{StackId: stackID})
	}
	var warnings []OverlapWarningOutput
	if deps.CollectPathOverlapWarnings != nil {
		warnings = deps.CollectPathOverlapWarnings(
			ctx,
			conn,
			cfg,
			&corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
			patchset.GetChangedPaths(),
			ExcludeChangesetIDsFromStack(cs.Id, activeStack),
		)
	}
	label := clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.Id)
	if !opts.JSONOutput() && !opts.Quiet {
		fmt.Fprintf(app.Stdout(), "created %s v%d\n", label, patchset.Number)
		if link != "" {
			fmt.Fprintf(app.Stdout(), "view: %s\n", link)
		}
		if convOut != nil {
			fmt.Fprintf(app.Stdout(), "conversation: %s\n", formatConversationBrief(*convOut))
		}
		if activeStack != nil && len(activeStack.GetEntries()) > 1 {
			fmt.Fprintf(app.Stdout(), "dependencies: %s\n", stackID)
		}
		printOverlapWarningsVerbose(app.Stdout(), warnings, opts.Verbose)
		if !submit.Enabled {
			WriteCreateWorkflowsHint(app, deps, ctx, conn, cfg, cs.Id, label)
		}
	}
	out := ChangesetOutput{
		ChangesetID:     cs.Id,
		PatchsetID:      patchset.Id,
		PatchsetNumber:  patchset.Number,
		StackID:         stackID,
		WebURL:          link,
		OverlapWarnings: warnings,
		Conversation:    convOut,
		SecretsAllowed:  secretsAllowed,
	}
	var submitErr error
	if submit.Enabled {
		res, err := SubmitWhenChecksReport(app, deps, ctx, opts, conn, cfg, state, submit.Timeout)
		if err != nil {
			// The changeset exists either way; say which it is.
			if opts.JSONOutput() {
				_ = app.WriteJSONOutput(opts, out)
			}
			return err
		}
		DisplaySubmitStackResponse(res)
		result := SubmitDependenciesOutputFromProto(res)
		out.Submit = &result
		if res.Status == "partial" {
			submitErr = clibase.UserError("submit_blocked", "created "+label+" but could not submit it", "Fix what blocks it, then run gs submit.")
		}
		if !opts.JSONOutput() && !opts.Quiet {
			WriteSubmitResultsText(app, res)
			if submitErr == nil {
				postWorkflows := FetchPostSubmitWorkflows(deps, ctx, conn, cfg, cs.Id)
				WritePostSubmitWorkflowsHint(app, label, postWorkflows)
			}
		}
		if deps.ReportFailingChecks != nil {
			deps.ReportFailingChecks(ctx, conn, cfg, opts, res)
		}
	}
	if opts.JSONOutput() {
		if err := app.WriteJSONOutput(opts, out); err != nil {
			return err
		}
	}
	return submitErr
}

// RequiredCommandMessage returns value if non-empty, otherwise prompts on a
// terminal or returns a message_required user error.
func RequiredCommandMessage(app clibase.App, opts clibase.Options, value, prompt, message, hint string) (string, error) {
	value = strings.TrimSpace(value)
	if value != "" {
		return value, nil
	}
	if opts.Quiet || opts.NonInteractive || os.Getenv("TERM") == "dumb" || !clibase.IsTerminal(app.Stdin()) {
		return "", clibase.UserError("message_required", message, hint)
	}
	fmt.Fprint(app.Stderr(), prompt)
	line, err := bufio.NewReader(app.Stdin()).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	value = strings.TrimSpace(line)
	if value == "" {
		return "", clibase.UserError("message_required", message, hint)
	}
	return value, nil
}

func checkCreateSyncConflicts(app clibase.App, deps Deps, host worktree.Host, ws workspace.Config, retryCmd string) (bool, error) {
	if deps.AllowConflictMarkers {
		return false, nil
	}
	conflictState, hasConflicts, err := deps.readWorkspaceConflictState(app)
	if err != nil {
		return false, err
	}
	if !hasConflicts || conflictState.ChangesetID != "" {
		return false, nil
	}
	unresolved, err := worktree.UnresolvedConflictPaths(host, ws, conflictState)
	if err != nil {
		return false, err
	}
	if len(unresolved) > 0 {
		return false, clibase.UserError(
			"unresolved_conflicts",
			"workspace has unresolved sync conflicts: "+strings.Join(unresolved, ", "),
			"Resolve conflict markers, then run "+retryCmd+" again.",
		)
	}
	return true, nil
}

// GuardChangesetCreate rejects `gs cs create` when the workspace already has
// an open draft changeset.
func GuardChangesetCreate(deps Deps, ctx context.Context, cfg workspace.UserConfig, state workspace.State, changesetClient corev1.ChangesetServiceClient) error {
	if state.CurrentChangesetID == "" {
		return nil
	}
	cs, err := changesetClient.GetChangeset(deps.authContext(ctx, cfg), &corev1.GetChangesetRequest{ChangesetId: state.CurrentChangesetID})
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
	label := clibase.FirstNonEmpty(DisplayChangesetID(cs), model.ShortChangesetID(state.CurrentChangesetID), state.CurrentChangesetID)
	if cs.Status == "draft" || cs.Status == "" {
		return clibase.UserError(
			"workspace_changeset_exists",
			"workspace already has draft changeset "+label,
			"Run gs cs update to add a new patchset, or submit/abandon the current changeset before creating another one.",
		)
	}
	return clibase.UserError(
		"workspace_changeset_exists",
		fmt.Sprintf("workspace already has changeset %s with status %s", label, cs.Status),
		"Run gs cs status "+label+" to inspect it before creating another changeset.",
	)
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

// RejectPreStackWorkspaceState rejects workspace state files left over from
// the unsupported pre-dependency format.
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

// abandonEmptyChangesetBestEffort cleans up an empty v0 draft changeset when
// initial patchset upload fails so orphaned empty drafts are not left behind.
func abandonEmptyChangesetBestEffort(callCtx context.Context, client corev1.ChangesetServiceClient, changesetID string) {
	changesetID = strings.TrimSpace(changesetID)
	if client == nil || changesetID == "" {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(callCtx), 5*time.Second)
	defer cancel()
	_, _ = client.AbandonChangeset(cleanupCtx, &corev1.AbandonChangesetRequest{
		ChangesetId: changesetID,
	})
}

func printOverlapWarningsVerbose(w io.Writer, warnings []OverlapWarningOutput, verbose bool) {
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

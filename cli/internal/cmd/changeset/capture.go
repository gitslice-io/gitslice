package changeset

import (
	"context"
	"fmt"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// CaptureDiagnostics reports phase timings and counts for `gs cs capture`.
type CaptureDiagnostics struct {
	Result         string
	ChangedPaths   int
	Snapshot       worktree.SnapshotEditsStats
	ChecksDuration time.Duration
	UpdateDuration time.Duration
	TotalDuration  time.Duration
}

// What a capture did.
const (
	CaptureNoChanges         = "no_changes"
	CaptureUnchangedPatchset = "unchanged_patchset"
	CaptureCaptured          = "captured"
)

// CaptureResult is what CaptureChangeset did, as data: callers such as the
// agent daemon read it instead of parsing what gs cs capture prints.
type CaptureResult struct {
	Outcome        string
	ChangesetID    string
	PatchsetID     string
	PatchsetNumber int64
}

// Summary is the one line gs cs capture prints for a new patchset.
func (c CaptureResult) Summary() string {
	label := clibase.FirstNonEmpty(model.ShortChangesetID(c.ChangesetID), c.ChangesetID)
	return fmt.Sprintf("captured changeset %s v%d", label, c.PatchsetNumber)
}

// RunChangesetCapture snapshots the current workspace edits and records them as a
// patchset, creating the changeset on first use and adding a patchset thereafter.
// It is a no-op when the workspace has no pending edits, so an agent daemon can
// call it after every turn without producing empty patchsets. The conversation
// link comes from the workspace config (workspace.Config.ConversationID).
func RunChangesetCapture(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, title string, noChecks bool) error {
	res, err := CaptureChangeset(app, deps, ctx, opts, title, noChecks)
	if err != nil {
		return err
	}
	switch res.Outcome {
	case CaptureNoChanges:
		if !opts.JSONOutput() && !opts.Quiet {
			fmt.Fprintln(app.Stdout(), "no changes to capture")
		}
	case CaptureUnchangedPatchset:
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, ChangesetOutput{ChangesetID: res.ChangesetID, PatchsetID: res.PatchsetID, PatchsetNumber: res.PatchsetNumber})
		}
		if !opts.Quiet {
			fmt.Fprintln(app.Stdout(), "no changes to capture")
		}
	default:
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, ChangesetOutput{ChangesetID: res.ChangesetID, PatchsetID: res.PatchsetID, PatchsetNumber: res.PatchsetNumber})
		}
		if !opts.Quiet {
			fmt.Fprintln(app.Stdout(), res.Summary())
		}
	}
	return nil
}

// CaptureChangeset snapshots the workspace's edits and records them as a
// patchset (see RunChangesetCapture), reporting the outcome instead of
// printing it. Verbose capture diagnostics still go to app.Stderr().
func CaptureChangeset(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, title string, noChecks bool) (result CaptureResult, retErr error) {
	started := time.Now()
	diagnostics := CaptureDiagnostics{Result: "captured"}
	if opts.Verbose || opts.Debug || opts.Trace {
		defer func() {
			diagnostics.TotalDuration = time.Since(started)
			if retErr != nil {
				diagnostics.Result = "error"
			}
			WriteCaptureDiagnostics(app, diagnostics)
		}()
	}

	cfg, ws, state, err := deps.loadLocalState(app)
	if err != nil {
		return result, err
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return result, err
	}
	defer conn.Close()
	callCtx := deps.authContext(ctx, cfg)
	changesetClient := corev1.NewChangesetServiceClient(conn)

	edits, _, snapshotStats, err := worktree.SnapshotEditsWithStats(
		ctx,
		deps.worktreeHost(app),
		conn,
		cfg,
		ws,
		true,
		transfer.DefaultCaptureHashConcurrency(),
		transfer.DefaultUploadConcurrency(),
	)
	diagnostics.Snapshot = snapshotStats
	diagnostics.ChangedPaths = len(edits)
	if err != nil {
		return result, err
	}
	if len(edits) == 0 {
		diagnostics.Result = "no_changes"
		return CaptureResult{Outcome: CaptureNoChanges}, nil
	}

	// Reuse the current draft changeset when one exists; otherwise create one.
	// priorPatchsetID is the changeset's current patchset as the server sees it
	// before this update; the server dedups no-op patchsets by returning that
	// same patchset, so we use it (not local state, which the agent daemon's
	// per-turn workspace doesn't reliably carry forward) to detect "no changes".
	reuse := false
	priorPatchsetID := ""
	stackID := ""
	if state.CurrentChangesetID != "" {
		cs, err := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: state.CurrentChangesetID})
		if err == nil {
			switch cs.Status {
			case "submitted", "abandoned":
			default:
				reuse = true
				priorPatchsetID = cs.CurrentPatchsetId
				stackID = cs.StackId
			}
		} else if grpcstatus.Code(err) != codes.NotFound {
			return result, err
		}
	}

	changesetID := state.CurrentChangesetID
	expectedPatchsetID := priorPatchsetID
	if !reuse {
		stackClient := corev1.NewChangesetStackServiceClient(conn)
		stack, stackErr := stackClient.CreateStack(callCtx, &corev1.CreateStackRequest{
			AuthoringSlice: &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
			TargetRef:      model.DefaultTargetRef,
			BaseCommitId:   state.BaseCommitID,
			Title:          title,
		})
		switch {
		case stackErr == nil:
			cs, err := stackClient.AddStackEntry(callCtx, &corev1.AddStackEntryRequest{
				StackId: stack.Id,
				Title:   title,
			})
			if err != nil {
				return result, err
			}
			stackID = stack.Id
			changesetID = cs.Id
		case grpcstatus.Code(stackErr) == codes.Unimplemented:
			cs, err := changesetClient.CreateChangeset(callCtx, &corev1.CreateChangesetRequest{
				AuthoringSlice: &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
				TargetRef:      model.DefaultTargetRef,
				BaseCommitId:   state.BaseCommitID,
				Title:          title,
			})
			if err != nil {
				return result, err
			}
			stackID = cs.StackId
			changesetID = cs.Id
		default:
			return result, stackErr
		}
		expectedPatchsetID = ""
		priorPatchsetID = ""
	}

	var localAttestations []*corev1.LocalCheckAttestation
	if !noChecks && deps.CaptureLocalAttestations != nil {
		checksStarted := time.Now()
		localAttestations, err = deps.CaptureLocalAttestations(ctx, opts, ws, ChangedPathsFromEdits(edits))
		diagnostics.ChecksDuration = time.Since(checksStarted)
		if err != nil {
			return result, err
		}
	}

	updateStarted := time.Now()
	patchset, err := changesetClient.UpdateChangeset(callCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:               changesetID,
		ExpectedCurrentPatchsetId: expectedPatchsetID,
		BaseCommitId:              state.BaseCommitID,
		FileEdits:                 edits,
		ConversationId:            ws.ConversationID,
		LocalAttestations:         localAttestations,
	})
	diagnostics.UpdateDuration = time.Since(updateStarted)
	if err != nil {
		return result, err
	}
	state.ActiveStackID = stackID
	state.CurrentChangesetID = changesetID
	state.CurrentPatchsetID = patchset.Id
	if priorPatchsetID != "" && patchset.Id == priorPatchsetID {
		diagnostics.Result = "unchanged_patchset"
		// No new patchset: the edits leave the changeset content unchanged.
		// Keep local state pointing at the live patchset so later turns agree.
		if err := deps.writeWorkspaceState(app, state); err != nil {
			return result, err
		}
		return CaptureResult{Outcome: CaptureUnchangedPatchset, ChangesetID: changesetID, PatchsetID: patchset.Id, PatchsetNumber: patchset.Number}, nil
	}
	if err := deps.writeWorkspaceState(app, state); err != nil {
		return result, err
	}
	return CaptureResult{Outcome: CaptureCaptured, ChangesetID: changesetID, PatchsetID: patchset.Id, PatchsetNumber: patchset.Number}, nil
}

// WriteCaptureDiagnostics prints capture phase timing diagnostics to app.Stderr().
func WriteCaptureDiagnostics(app clibase.App, stats CaptureDiagnostics) {
	formatDuration := func(value time.Duration) time.Duration {
		return value.Round(time.Millisecond)
	}
	fmt.Fprintf(
		app.Stderr(),
		"capture diagnostics: result=%s files=%d hashed_bytes=%d changed_paths=%d unique_blobs=%d remote_hits=%d uploaded_blobs=%d uploaded_bytes=%d hash_workers=%d upload_workers=%d walk=%s hash=%s diff=%s blob_status=%s upload=%s checks=%s update=%s total=%s\n",
		stats.Result,
		stats.Snapshot.Scan.FileCount,
		stats.Snapshot.Scan.ByteCount,
		stats.ChangedPaths,
		stats.Snapshot.Blobs.RequiredBlobs,
		stats.Snapshot.Blobs.AvailableBlobs,
		stats.Snapshot.Blobs.UploadedBlobs,
		stats.Snapshot.Blobs.UploadedBytes,
		stats.Snapshot.Scan.HashWorkers,
		stats.Snapshot.Blobs.UploadWorkers,
		formatDuration(stats.Snapshot.Scan.WalkDuration),
		formatDuration(stats.Snapshot.Scan.HashDuration),
		formatDuration(stats.Snapshot.DiffDuration),
		formatDuration(stats.Snapshot.Blobs.StatusDuration),
		formatDuration(stats.Snapshot.Blobs.UploadDuration),
		formatDuration(stats.ChecksDuration),
		formatDuration(stats.UpdateDuration),
		formatDuration(stats.TotalDuration),
	)
}

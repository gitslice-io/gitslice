package fs

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// FileMutationOutput is the structured JSON output for `gs fs` mutating commands.
type FileMutationOutput struct {
	Operation string `json:"operation"`
	Slice     string `json:"slice"`
	// The changeset the edit landed through (or, with --no-submit, waits in
	// for review), and its web page.
	Changeset      string   `json:"changeset"`
	ChangesetID    string   `json:"changeset_id"`
	ChangesetURL   string   `json:"changeset_url,omitempty"`
	Submitted      bool     `json:"submitted"`
	UpToDate       bool     `json:"up_to_date,omitempty"`
	CommitID       string   `json:"commit_id,omitempty"`
	NewRefCommitID string   `json:"new_ref_commit_id,omitempty"`
	ChangedPaths   []string `json:"changed_paths"`
	SkippedPaths   int      `json:"skipped_paths,omitempty"`
	DryRun         bool     `json:"dry_run,omitempty"`
	AddedPaths     []string `json:"added_paths,omitempty"`
	ModifiedPaths  []string `json:"modified_paths,omitempty"`
	DeletedPaths   []string `json:"deleted_paths,omitempty"`
}

// ApplyOptions configures how Mutator applies a batch of remote file edits.
type ApplyOptions struct {
	NoSubmit     bool
	Title        string
	SkippedPaths int
}

// Mutator applies remote file edits through a changeset against a target slice.
type Mutator struct {
	app     clibase.App
	deps    Deps
	session clibase.Session
	slice   *corev1.Slice
	last    FileMutationOutput
}

// NewMutator creates a Mutator bound to an authenticated session and target slice.
func NewMutator(app clibase.App, deps Deps, session clibase.Session, slice *corev1.Slice) *Mutator {
	return &Mutator{
		app:     app,
		deps:    deps,
		session: session,
		slice:   slice,
	}
}

// Slice returns the mutator's target slice.
func (m *Mutator) Slice() *corev1.Slice {
	return m.slice
}

// Last returns the FileMutationOutput from the most recent mutation.
func (m *Mutator) Last() FileMutationOutput {
	return m.last
}

func withHomeMutator(app clibase.App, deps Deps, ctx context.Context, fn func(s clibase.Session, m *Mutator) error) error {
	return app.WithSession(ctx, func(s clibase.Session) error {
		slice, err := PersonalHomeSlice(s)
		if err != nil {
			return err
		}
		return fn(s, NewMutator(app, deps, s, slice))
	})
}

func runMkdir(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, p string, noSubmit bool) error {
	return withHomeMutator(app, deps, ctx, func(s clibase.Session, mutator *Mutator) error {
		cleaned, err := NormalizeMutationPath(mutator.slice, p)
		if err != nil {
			return err
		}
		if exists, err := remoteDirExists(s.Ctx(), s.Repository(), mutator.slice.GetRef(), cleaned); err != nil {
			return err
		} else if exists {
			return mutator.WriteUpToDate(opts, "mkdir")
		}
		return mutator.Apply(ctx, opts, "mkdir", []*corev1.FileEdit{{Op: "mkdir", Path: cleaned}}, noSubmit)
	})
}

func runWrite(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, p string, data []byte, noSubmit bool) error {
	return withHomeMutator(app, deps, ctx, func(s clibase.Session, mutator *Mutator) error {
		cleaned, err := NormalizeMutationPath(mutator.slice, p)
		if err != nil {
			return err
		}
		if upToDate, err := remoteFileMatches(s.Ctx(), s.Repository(), mutator.slice.GetRef(), cleaned, objectid.RawContentHash(data), 0o100644); err != nil {
			return err
		} else if upToDate {
			return mutator.WriteUpToDate(opts, "write")
		}
		edit, err := UploadFileEdit(s.Ctx(), s.Blob(), mutator.slice.Ref, cleaned, data)
		if err != nil {
			return err
		}
		return mutator.Apply(ctx, opts, "write", []*corev1.FileEdit{edit}, noSubmit)
	})
}

func runMove(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, oldPath, newPath string, noSubmit bool) error {
	return runHomeMutation(app, deps, ctx, opts, "mv", []*corev1.FileEdit{{Op: "rename", OldPath: oldPath, Path: newPath}}, noSubmit)
}

func runRemove(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, p string, noSubmit bool) error {
	return runHomeMutation(app, deps, ctx, opts, "rm", []*corev1.FileEdit{{Op: "delete", Path: p}}, noSubmit)
}

func runHomeMutation(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, operation string, edits []*corev1.FileEdit, noSubmit bool) error {
	return withHomeMutator(app, deps, ctx, func(s clibase.Session, mutator *Mutator) error {
		return mutator.Apply(ctx, opts, operation, edits, noSubmit)
	})
}

// UploadFileEdit uploads data as a blob and returns an upsert FileEdit for p.
func UploadFileEdit(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, p string, data []byte) (*corev1.FileEdit, error) {
	upload, err := transfer.UploadBlobBytes(ctx, blobClient, sliceRef, "", data)
	if err != nil {
		return nil, err
	}
	return &corev1.FileEdit{
		Op:          "upsert",
		Path:        p,
		BlobId:      upload.BlobId,
		ContentHash: upload.ContentHash,
		Mode:        0o100644,
	}, nil
}

// Apply creates, updates, and (unless noSubmit) submits a changeset for edits.
func (m *Mutator) Apply(ctx context.Context, opts clibase.Options, operation string, edits []*corev1.FileEdit, noSubmit bool) error {
	return m.ApplyWithOptions(ctx, opts, operation, edits, ApplyOptions{NoSubmit: noSubmit})
}

// ApplyWithOptions creates, updates, and optionally submits a changeset for edits.
func (m *Mutator) ApplyWithOptions(ctx context.Context, opts clibase.Options, operation string, edits []*corev1.FileEdit, applyOpts ApplyOptions) error {
	if len(edits) == 0 {
		return clibase.UserError("empty_mutation", "no file edits to apply", "Pass at least one file path.")
	}
	changed, err := NormalizeMutationEdits(m.slice, edits)
	if err != nil {
		return err
	}
	callCtx := m.session.AuthCtx(ctx)
	repoClient := m.session.Repository()
	ref, err := repoClient.GetRef(callCtx, &corev1.GetRefRequest{
		RefName: model.DefaultTargetRef,
		Slice:   m.slice.GetRef(),
	})
	if err != nil {
		return err
	}
	changesetClient := m.session.Changeset()
	title := strings.TrimSpace(applyOpts.Title)
	if title == "" {
		title = mutationTitle(operation, changed)
	}
	if len(title) > 180 {
		title = title[:180]
	}
	cs, err := changesetClient.CreateChangeset(callCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: m.slice.Ref,
		TargetRef:      model.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          title,
	})
	if err != nil {
		return err
	}
	patchset, err := changesetClient.UpdateChangeset(callCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: ref.CommitId,
		FileEdits:    edits,
	})
	if err != nil {
		return err
	}
	handle := clibase.FirstNonEmpty(displayChangesetID(cs), cs.Id)
	skippedSuffix := ""
	if applyOpts.SkippedPaths > 0 {
		skippedSuffix = fmt.Sprintf(" (%d unchanged skipped)", applyOpts.SkippedPaths)
	}
	if applyOpts.NoSubmit {
		output := FileMutationOutput{
			Operation:    operation,
			Slice:        m.slice.Ref.Account + "/" + m.slice.Ref.Slice,
			Changeset:    handle,
			ChangesetID:  cs.Id,
			ChangesetURL: clibase.WebResourceURL("/cs/" + handle),
			ChangedPaths: changed,
			SkippedPaths: applyOpts.SkippedPaths,
		}
		m.last = output
		if opts.JSONOutput() {
			return m.app.WriteJSONOutput(opts, output)
		}
		if !opts.Quiet {
			stdout := m.app.Stdout()
			fmt.Fprintf(stdout, "%s %s in %s: changeset %s is open for review, not submitted%s\n", operationPastTense(operation), changedPathsSummary(changed), output.Slice, handle, skippedSuffix)
			if output.ChangesetURL != "" {
				fmt.Fprintf(stdout, "view: %s\n", output.ChangesetURL)
			}
			fmt.Fprintf(stdout, "submit it with: gs cs submit %s\n", handle)
		}
		return nil
	}
	res, err := changesetClient.SubmitChangeset(callCtx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: patchset.Id,
	})
	if err != nil {
		return err
	}
	commitID := res.CommitId
	refCommitID := res.NewRefCommitId
	if refCommitID == "" || res.Status == "pending_publish" {
		if m.deps.WaitForChangesetPublished == nil {
			return fmt.Errorf("wait for changeset publish callback is not configured")
		}
		commitID, refCommitID, err = m.deps.WaitForChangesetPublished(ctx, m.session.Conn(), m.session.Config(), cs.Id, displayChangesetID(cs), mutationPublishTimeout(len(edits)), false)
		if err != nil {
			return err
		}
	}
	output := FileMutationOutput{
		Operation:      operation,
		Slice:          m.slice.Ref.Account + "/" + m.slice.Ref.Slice,
		Changeset:      handle,
		ChangesetID:    cs.Id,
		ChangesetURL:   clibase.WebResourceURL("/cs/" + handle),
		Submitted:      true,
		CommitID:       commitID,
		NewRefCommitID: refCommitID,
		ChangedPaths:   changed,
		SkippedPaths:   applyOpts.SkippedPaths,
	}
	m.last = output
	if opts.JSONOutput() {
		return m.app.WriteJSONOutput(opts, output)
	}
	if opts.Quiet {
		return nil
	}
	// Name the changeset and its link first: a commit id is not a changeset
	// id, and agents share whatever id the output offers.
	stdout := m.app.Stdout()
	fmt.Fprintf(stdout, "%s %s in %s through changeset %s%s\n", operationPastTense(operation), changedPathsSummary(changed), output.Slice, handle, skippedSuffix)
	if output.ChangesetURL != "" {
		fmt.Fprintf(stdout, "view: %s\n", output.ChangesetURL)
	}
	if refCommitID != "" {
		fmt.Fprintf(stdout, "landed as commit %s (a commit id, not a changeset id; share the view link)\n", refCommitID)
	}
	return nil
}

// WriteUpToDate records and prints an up-to-date mutation result.
func (m *Mutator) WriteUpToDate(opts clibase.Options, operation string) error {
	return m.WriteUpToDateWithSkipped(opts, operation, 0)
}

// WriteUpToDateWithSkipped records and prints an up-to-date mutation result with a skipped count.
func (m *Mutator) WriteUpToDateWithSkipped(opts clibase.Options, operation string, skipped int) error {
	output := FileMutationOutput{
		Operation:    operation,
		Slice:        m.slice.Ref.Account + "/" + m.slice.Ref.Slice,
		UpToDate:     true,
		ChangedPaths: []string{},
		SkippedPaths: skipped,
	}
	m.last = output
	if opts.JSONOutput() {
		return m.app.WriteJSONOutput(opts, output)
	}
	if !opts.Quiet {
		if skipped > 0 {
			fmt.Fprintf(m.app.Stdout(), "already up to date in %s (no changes to %s; %d unchanged)\n", output.Slice, operation, skipped)
		} else {
			fmt.Fprintf(m.app.Stdout(), "already up to date in %s (no changes to %s)\n", output.Slice, operation)
		}
	}
	return nil
}

func remoteFileMatches(ctx context.Context, repo corev1.RepositoryServiceClient, sliceRef *corev1.SliceRef, remotePath, contentHash string, mode uint32) (bool, error) {
	ref, err := repo.GetRef(ctx, &corev1.GetRefRequest{
		RefName: model.DefaultTargetRef,
		Slice:   sliceRef,
	})
	if err != nil {
		return false, err
	}
	if ref.CommitId == "" {
		return false, nil
	}
	resolved, err := repo.ResolvePath(ctx, &corev1.ResolvePathRequest{CommitId: ref.CommitId, Path: remotePath, Slice: sliceRef})
	if grpcstatus.Code(err) == codes.NotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if resolved.Entry == nil || resolved.Entry.Kind != corev1.EntryKind_ENTRY_KIND_FILE {
		return false, nil
	}
	return resolved.Entry.ContentHash == contentHash && normalizedSnapshotMode(resolved.Entry.Mode) == normalizedSnapshotMode(mode), nil
}

func remoteDirExists(ctx context.Context, repo corev1.RepositoryServiceClient, sliceRef *corev1.SliceRef, remotePath string) (bool, error) {
	ref, err := repo.GetRef(ctx, &corev1.GetRefRequest{
		RefName: model.DefaultTargetRef,
		Slice:   sliceRef,
	})
	if err != nil {
		return false, err
	}
	if ref.CommitId == "" {
		return false, nil
	}
	resolved, err := repo.ResolvePath(ctx, &corev1.ResolvePathRequest{CommitId: ref.CommitId, Path: remotePath, Slice: sliceRef})
	if grpcstatus.Code(err) == codes.NotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return resolved.Entry != nil && resolved.Entry.Kind == corev1.EntryKind_ENTRY_KIND_DIRECTORY, nil
}

func normalizedSnapshotMode(mode uint32) uint32 {
	if mode == 0 {
		return 0o100644
	}
	return mode
}

func displayChangesetID(cs *corev1.Changeset) string {
	if cs == nil {
		return ""
	}
	return model.ShortChangesetID(cs.Id)
}

func mutationPublishTimeout(editCount int) time.Duration {
	timeout := 2 * time.Minute
	if editCount > 0 {
		timeout += time.Duration(editCount/100) * time.Second
	}
	if timeout > 15*time.Minute {
		return 15 * time.Minute
	}
	return timeout
}

// NormalizeMutationEdits validates and cleans all edit paths against slice.
func NormalizeMutationEdits(slice *corev1.Slice, edits []*corev1.FileEdit) ([]string, error) {
	if slice == nil || slice.Definition == nil || len(slice.Definition.IncludedPaths) == 0 {
		return nil, fmt.Errorf("authoring slice has no included paths")
	}
	changedSet := map[string]struct{}{}
	for _, edit := range edits {
		if edit == nil {
			return nil, fmt.Errorf("file edit is nil")
		}
		var err error
		if edit.Path != "" {
			edit.Path, err = NormalizeMutationPath(slice, edit.Path)
			if err != nil {
				return nil, err
			}
			changedSet[edit.Path] = struct{}{}
		}
		if edit.OldPath != "" {
			edit.OldPath, err = NormalizeMutationPath(slice, edit.OldPath)
			if err != nil {
				return nil, err
			}
			changedSet[edit.OldPath] = struct{}{}
		}
	}
	changed := make([]string, 0, len(changedSet))
	for p := range changedSet {
		changed = append(changed, p)
	}
	sort.Strings(changed)
	return changed, nil
}

// NormalizeMutationPath cleans value and verifies it is strictly beneath the slice's included paths.
func NormalizeMutationPath(slice *corev1.Slice, value string) (string, error) {
	return NormalizeHomePath(slice, value, false)
}

// NormalizeHomePath cleans value and verifies it falls within the slice's included paths.
func NormalizeHomePath(slice *corev1.Slice, value string, allowRoot bool) (string, error) {
	if !strings.HasPrefix(strings.TrimSpace(value), "/") {
		account := "account"
		if slice != nil && slice.Ref != nil && slice.Ref.Account != "" {
			account = slice.Ref.Account
		}
		return "", clibase.UserError("invalid_path", "gs fs paths must be absolute: "+value, "Use an absolute path such as //"+account+"/notes/readme.md.")
	}
	cleaned, err := workspace.CleanGlobalPath(value)
	if err != nil {
		return "", err
	}
	if slice == nil || slice.Definition == nil || len(slice.Definition.IncludedPaths) == 0 {
		return "", fmt.Errorf("home slice has no included paths")
	}
	for _, prefix := range slice.Definition.IncludedPaths {
		root, err := workspace.CleanGlobalPath(prefix)
		if err != nil {
			return "", err
		}
		if !paths.Contains(root, cleaned) {
			continue
		}
		if cleaned == root && !allowRoot {
			return "", clibase.UserError("invalid_path", "cannot mutate the home root: "+clibase.FormatDepotPath(cleaned), "Choose a path under "+clibase.FormatDepotPath(root)+".")
		}
		return cleaned, nil
	}
	return "", clibase.UserError("outside_home", "path is outside the home slice: "+clibase.FormatDepotPath(cleaned), "Use a path under "+clibase.FormatDepotPath(slice.Definition.IncludedPaths[0])+".")
}

// HomeSliceRoot returns the canonical root path of the home slice.
func HomeSliceRoot(slice *corev1.Slice) (string, error) {
	if slice == nil || slice.Definition == nil || len(slice.Definition.IncludedPaths) == 0 {
		return "", fmt.Errorf("home slice has no included paths")
	}
	return workspace.CleanGlobalPath(slice.Definition.IncludedPaths[0])
}

func operationPastTense(operation string) string {
	switch operation {
	case "mkdir":
		return "created"
	case "write":
		return "wrote"
	case "upload":
		return "uploaded"
	case "mv":
		return "moved"
	case "rm":
		return "removed"
	default:
		return operation
	}
}

func mutationTitle(operation string, changed []string) string {
	if len(changed) == 0 {
		return "file " + operation
	}
	if len(changed) == 1 {
		return "file " + operation + " " + changed[0]
	}
	return fmt.Sprintf("file %s %s and %d more paths", operation, changed[0], len(changed)-1)
}

func changedPathsSummary(changed []string) string {
	if len(changed) == 0 {
		return "0 paths"
	}
	if len(changed) <= 5 {
		return strings.Join(clibase.FormatDepotPaths(changed), ", ")
	}
	return fmt.Sprintf("%d paths", len(changed))
}

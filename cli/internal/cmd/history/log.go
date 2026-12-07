package history

import (
	"context"
	"fmt"
	"io"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// CommitLogOutput is the JSON payload for `gs log`.
type CommitLogOutput struct {
	Scope         *CommitLogScopeOutput `json:"scope,omitempty"`
	Commits       []CommitOutput        `json:"commits"`
	NextPageToken string                `json:"next_page_token,omitempty"`
}

// CommitLogScopeOutput describes the effective scope of a `gs log` query.
type CommitLogScopeOutput struct {
	RefName     string           `json:"ref_name"`
	Slice       *corev1.SliceRef `json:"slice,omitempty"`
	Path        string           `json:"path,omitempty"`
	FollowMoves bool             `json:"follow_moves"`
	All         bool             `json:"all,omitempty"`
}

// CommitOutput is the JSON representation of a native commit.
type CommitOutput struct {
	ID           string                 `json:"id"`
	ShortID      string                 `json:"short_id"`
	ParentIDs    []string               `json:"parent_ids,omitempty"`
	RootTreeID   string                 `json:"root_tree_id,omitempty"`
	Author       string                 `json:"author,omitempty"`
	CreatedAt    string                 `json:"created_at,omitempty"`
	Message      string                 `json:"message"`
	ChangedPaths []string               `json:"changed_paths,omitempty"`
	GitImport    *CommitGitImportOutput `json:"git_import,omitempty"`
	// The changeset that landed the commit, and its web page. A commit id is
	// not a changeset id: commits have no page of their own.
	Changeset    string `json:"changeset,omitempty"`
	ChangesetURL string `json:"changeset_url,omitempty"`
}

// CommitGitImportOutput describes the original Git commit behind an imported
// native commit.
type CommitGitImportOutput struct {
	GitCommitID string `json:"git_commit_id"`
	AuthorName  string `json:"author_name,omitempty"`
	AuthorEmail string `json:"author_email,omitempty"`
	AuthoredAt  string `json:"authored_at,omitempty"`
	Message     string `json:"message,omitempty"`
}

// CommitLogOptions holds parsed flags for `gs log`.
type CommitLogOptions struct {
	Limit         int
	Path          string
	Slice         string
	PageToken     string
	NoFollowMoves bool
	Follow        bool
	All           bool
	Full          bool
	Oneline       bool
	NameOnly      bool
	Stat          bool
	Patch         bool
	IncludeScope  bool
}

// CommitShowOptions holds parsed flags for `gs show`.
type CommitShowOptions struct {
	Full        bool
	NameOnly    bool
	Stat        bool
	Patch       bool
	DiffContext clibase.DiffContext
}

// CommitResolveScope optionally scopes ResolveCommit by path or slice.
type CommitResolveScope struct {
	Path        string
	Slice       *corev1.SliceRef
	FollowMoves *bool
}

// RunCommitLog executes `gs log`.
func RunCommitLog(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, logOpts CommitLogOptions) error {
	if logOpts.Patch || logOpts.Stat {
		return clibase.UserError("unsupported_option", "commit log patch/stat output is not supported yet", "Use gs show --name-only <commit> or gs diff <commit>.")
	}
	if logOpts.Oneline && opts.Format == "medium" {
		return clibase.UserError("invalid_args", "--oneline cannot be combined with --format medium", "Use either gs log --oneline or gs log --format medium.")
	}
	if logOpts.All && strings.TrimSpace(logOpts.Slice) != "" {
		return clibase.UserError("invalid_args", "--all cannot be combined with --slice", "Use --slice for one slice or --all for broader readable history.")
	}
	return app.WithSession(ctx, func(s clibase.Session) error {
		callCtx := s.Ctx()
		pathFilter, err := ResolveCommitLogPath(app, deps, logOpts.Path)
		if err != nil {
			return err
		}
		if logOpts.Follow && strings.TrimSpace(pathFilter) == "" {
			return clibase.UserError("invalid_args", "--follow requires exactly one path", "Pass a path with gs log --follow -- <path>.")
		}
		scopeSlice, scopeAll, err := resolveCommitLogScope(app, s, logOpts.Slice, logOpts.All)
		if err != nil {
			return err
		}
		req := &corev1.ListCommitsRequest{
			RefName:   model.DefaultTargetRef,
			Limit:     int32(logOpts.Limit),
			Path:      pathFilter,
			Slice:     scopeSlice,
			PageToken: logOpts.PageToken,
		}
		if logOpts.NoFollowMoves {
			followMoves := false
			req.FollowMoves = &followMoves
		}
		res, err := s.Repository().ListCommits(callCtx, req)
		if err != nil {
			return err
		}
		output := CommitLogOutput{
			Commits:       CommitsToOutput(res.Commits),
			NextPageToken: res.NextPageToken,
		}
		if logOpts.IncludeScope {
			output.Scope = &CommitLogScopeOutput{
				RefName:     req.RefName,
				Slice:       scopeSlice,
				Path:        pathFilter,
				FollowMoves: req.FollowMoves == nil || req.GetFollowMoves(),
				All:         scopeAll,
			}
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, output)
		}
		if opts.Quiet {
			return nil
		}
		color := app.ColorEnabled(opts)
		if opts.Format == "medium" {
			PrintCommitLogMedium(app.Stdout(), res.Commits, logOpts.Full, logOpts.NameOnly, color)
		} else {
			PrintCommitLogOneline(app.Stdout(), res.Commits, logOpts.Full, logOpts.NameOnly, color)
		}
		if res.NextPageToken != "" {
			fmt.Fprintf(app.Stdout(), "%s %s\n", clibase.Colorize(color, clibase.AnsiDim, "next_page_token:"), res.NextPageToken)
			fmt.Fprintf(app.Stdout(), "%s Run gs log --page-token %s with the same filters.\n", clibase.Colorize(color, clibase.AnsiDim, "hint:"), res.NextPageToken)
		}
		return nil
	})
}

// RunCommitShow executes `gs show` for a native commit.
func RunCommitShow(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, commitID string, showOpts CommitShowOptions) error {
	return app.WithSession(ctx, func(s clibase.Session) error {
		commit, err := ResolveCommit(s.Ctx(), s.Repository(), commitID, nil)
		if err != nil {
			return err
		}
		out := CommitToOutput(commit)
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, out)
		}
		if opts.Quiet {
			return nil
		}
		color := app.ColorEnabled(opts)
		if showOpts.NameOnly {
			PrintPathListColor(app.Stdout(), commit.ChangedPaths, color)
			return nil
		}
		if showOpts.Stat {
			if diffText, err := commitDiffText(s, deps, "", commit.Id); err == nil {
				PrintUnifiedDiffStatColor(app.Stdout(), commit.ChangedPaths, diffText, color)
				return nil
			}
			PrintPathStatColor(app.Stdout(), commit.ChangedPaths, color)
			return nil
		}
		if showOpts.Patch {
			diffText, err := commitDiffText(s, deps, "", commit.Id)
			if err != nil {
				return err
			}
			return WriteDiffOutput(app.Stdout(), diffText, showOpts.DiffContext, color)
		}
		PrintCommitDetails(app.Stdout(), commit, showOpts.Full, color)
		return nil
	})
}

// ResolveCommitLogPath normalizes an absolute path or resolves a workspace-relative path.
func ResolveCommitLogPath(app clibase.App, deps Deps, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if strings.HasPrefix(raw, "/") {
		return workspace.CleanGlobalPath(raw)
	}
	ws, err := app.ReadWorkspaceConfig()
	if err != nil {
		if clibase.IsUserErrorCode(err, "not_in_workspace") {
			return "", clibase.UserError("invalid_args", "relative log paths require a workspace", "Pass an absolute account-rooted path such as /account/project or run gs log from inside a workspace.")
		}
		return "", err
	}
	return deps.workspaceInputToGlobalPath(ws, raw)
}

func resolveCommitLogScope(app clibase.App, s clibase.Session, sliceRef string, all bool) (*corev1.SliceRef, bool, error) {
	if all {
		return nil, true, nil
	}
	if strings.TrimSpace(sliceRef) != "" {
		ref, err := s.ResolveSliceRef(sliceRef, false)
		return ref, false, err
	}
	if ws, err := app.ReadWorkspaceConfig(); err == nil {
		return &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}, false, nil
	} else if !clibase.IsUserErrorCode(err, "not_in_workspace") {
		return nil, false, err
	}
	slice, err := personalHomeSlice(s)
	if err != nil {
		return nil, false, err
	}
	return slice.Ref, false, nil
}

func personalHomeSlice(s clibase.Session) (*corev1.Slice, error) {
	accountSlug, err := s.PersonalAccountSlug()
	if err != nil {
		return nil, err
	}
	slice, err := s.Slice().ResolveSlice(s.Ctx(), &corev1.ResolveSliceRequest{
		Ref: &corev1.SliceRef{Account: accountSlug, Slice: "home"},
	})
	if err != nil {
		if grpcstatus.Code(err) == codes.NotFound || grpcstatus.Code(err) == codes.PermissionDenied {
			return nil, clibase.UserError("no_home_slice", "personal home slice was not found for "+accountSlug, "Choose a username in the web app to create your account.")
		}
		return nil, err
	}
	return slice, nil
}

// ResolveCommit resolves a commit ID or prefix via the RepositoryService.
func ResolveCommit(ctx context.Context, repo corev1.RepositoryServiceClient, input string, scope *CommitResolveScope) (*corev1.Commit, error) {
	req := &corev1.ResolveCommitRequest{
		CommitId: input,
		RefName:  model.DefaultTargetRef,
	}
	if scope != nil {
		req.Path = scope.Path
		req.Slice = scope.Slice
		req.FollowMoves = scope.FollowMoves
	}
	res, err := repo.ResolveCommit(ctx, req)
	if err != nil {
		if grpcstatus.Code(err) == codes.InvalidArgument {
			return nil, clibase.UserError("invalid_commit_id", grpcstatus.Convert(err).Message(), "Pass a full commit id, sha256:<prefix>, or at least 8 hex characters.")
		}
		if grpcstatus.Code(err) == codes.FailedPrecondition && strings.Contains(err.Error(), "COMMIT_PREFIX_AMBIGUOUS") {
			return nil, clibase.UserError("ambiguous_commit", grpcstatus.Convert(err).Message(), "Use a longer commit id prefix.")
		}
		return nil, err
	}
	return res.Commit, nil
}

// CommitsToOutput converts proto commits into JSON output structs.
func CommitsToOutput(commits []*corev1.Commit) []CommitOutput {
	out := make([]CommitOutput, 0, len(commits))
	for _, commit := range commits {
		out = append(out, CommitToOutput(commit))
	}
	return out
}

// CommitToOutput converts a single proto commit into its JSON output struct.
func CommitToOutput(commit *corev1.Commit) CommitOutput {
	if commit == nil {
		return CommitOutput{}
	}
	out := CommitOutput{
		ID:           commit.Id,
		ShortID:      clibase.ShortID(commit.Id),
		ParentIDs:    append([]string(nil), commit.ParentIds...),
		RootTreeID:   commit.RootTreeId,
		Author:       commit.Author,
		CreatedAt:    commit.CreatedAt,
		Message:      commit.Message,
		ChangedPaths: append([]string(nil), commit.ChangedPaths...),
	}
	if commit.ChangesetId != "" {
		out.Changeset = model.ShortChangesetID(commit.ChangesetId)
		out.ChangesetURL = clibase.WebResourceURL("/cs/" + out.Changeset)
	}
	if imported := commit.GetGitImport(); imported != nil {
		out.GitImport = &CommitGitImportOutput{
			GitCommitID: imported.GitCommitId,
			AuthorName:  imported.AuthorName,
			AuthorEmail: imported.AuthorEmail,
			AuthoredAt:  imported.AuthoredAt,
			Message:     imported.Message,
		}
	}
	return out
}

// PrintCommitLogOneline writes commits in compact one-line format.
func PrintCommitLogOneline(w io.Writer, commits []*corev1.Commit, full, nameOnly, color bool) {
	for _, commit := range commits {
		id := DisplayCommitID(commit.Id, full)
		// Name the changeset next to the commit: its id is the one with a
		// web page.
		landed := ""
		if commit.ChangesetId != "" {
			landed = clibase.Colorize(color, clibase.AnsiDim, "  (changeset "+model.ShortChangesetID(commit.ChangesetId)+")")
		}
		fmt.Fprintf(w, "%s  %s%s\n", clibase.Colorize(color, clibase.AnsiYellow, id), commit.Message, landed)
		if nameOnly {
			PrintIndentedPathsColor(w, commit.ChangedPaths, "  ", color)
		}
	}
}

// PrintCommitLogMedium writes commits in multi-line medium format.
func PrintCommitLogMedium(w io.Writer, commits []*corev1.Commit, full, nameOnly, color bool) {
	for i, commit := range commits {
		if i > 0 {
			fmt.Fprintln(w)
		}
		PrintCommitDetails(w, commit, full, color)
		if nameOnly && len(commit.ChangedPaths) > 0 {
			fmt.Fprintln(w)
			PrintIndentedPathsColor(w, commit.ChangedPaths, "  ", color)
		}
	}
}

// PrintCommitDetails writes full details of a single native commit.
func PrintCommitDetails(w io.Writer, commit *corev1.Commit, full, color bool) {
	id := DisplayCommitID(commit.Id, full)
	fmt.Fprintf(w, "%s %s\n", clibase.Colorize(color, clibase.AnsiDim, "commit"), clibase.Colorize(color, clibase.AnsiYellow, id))
	if len(commit.ParentIds) > 0 {
		parents := make([]string, 0, len(commit.ParentIds))
		for _, parent := range commit.ParentIds {
			parents = append(parents, DisplayCommitID(parent, full))
		}
		fmt.Fprintf(w, "%s %s\n", clibase.Colorize(color, clibase.AnsiDim, "Parents:"), strings.Join(parents, " "))
	}
	if commit.RootTreeId != "" {
		fmt.Fprintf(w, "%s %s\n", clibase.Colorize(color, clibase.AnsiDim, "Root:"), DisplayCommitID(commit.RootTreeId, full))
	}
	if commit.ChangesetId != "" {
		handle := model.ShortChangesetID(commit.ChangesetId)
		fmt.Fprintf(w, "%s %s %s\n", clibase.Colorize(color, clibase.AnsiDim, "Changeset:"), handle, clibase.WebResourceURL("/cs/"+handle))
	}
	if commit.Author != "" {
		fmt.Fprintf(w, "%s %s\n", clibase.Colorize(color, clibase.AnsiDim, "Author:"), commit.Author)
	}
	if commit.CreatedAt != "" {
		fmt.Fprintf(w, "%s   %s\n", clibase.Colorize(color, clibase.AnsiDim, "Date:"), commit.CreatedAt)
	}
	message := commit.Message
	if imported := commit.GetGitImport(); imported != nil {
		origin := "git " + DisplayCommitID(imported.GitCommitId, full)
		if imported.AuthorName != "" {
			origin += fmt.Sprintf(" by %s <%s>", imported.AuthorName, imported.AuthorEmail)
		}
		if imported.AuthoredAt != "" {
			origin += " on " + imported.AuthoredAt
		}
		fmt.Fprintf(w, "%s %s\n", clibase.Colorize(color, clibase.AnsiDim, "Imported:"), origin)
		if strings.TrimSpace(imported.Message) != "" {
			message = imported.Message
		}
	}
	if strings.TrimSpace(message) != "" {
		fmt.Fprintln(w)
		for _, line := range strings.Split(message, "\n") {
			fmt.Fprintf(w, "    %s\n", line)
		}
	}
	if len(commit.ChangedPaths) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, clibase.Colorize(color, clibase.AnsiDim, "Changed paths:"))
		PrintIndentedPathsColor(w, commit.ChangedPaths, "  ", color)
	}
}

// DisplayCommitID returns id verbatim when full is true, or its short 12-char digest otherwise.
func DisplayCommitID(id string, full bool) string {
	if full {
		return id
	}
	return clibase.ShortID(id)
}

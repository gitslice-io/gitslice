package contextcmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/model"
)

// AuthStatus is the subset of authentication status displayed by `gs context`.
type AuthStatus struct {
	SignedIn           bool
	ServerAddr         string
	SubjectID          string
	Accounts           []string
	Reason             string
	PendingInvitations []InvitationOutput
}

// InvitationOutput describes a pending organization invitation, matching the
// JSON schema of auth.InvitationOutput.
type InvitationOutput struct {
	Account  string `json:"account"`
	Role     string `json:"role,omitempty"`
	Username string `json:"username,omitempty"`
}

// Output is the structured JSON output of `gs context`.
type Output struct {
	CWD                string             `json:"cwd"`
	ConfigPath         string             `json:"config_path"`
	ServerAddr         string             `json:"server_addr,omitempty"`
	SignedIn           bool               `json:"signed_in"`
	SubjectID          string             `json:"subject_id,omitempty"`
	AuthReason         string             `json:"auth_reason,omitempty"`
	AuthError          string             `json:"auth_error,omitempty"`
	Workspace          *WorkspaceOutput   `json:"workspace,omitempty"`
	ActiveSlice        string             `json:"active_slice,omitempty"`
	ActiveSliceSource  string             `json:"active_slice_source,omitempty"`
	PendingInvitations []InvitationOutput `json:"pending_invitations,omitempty"`
}

// WorkspaceOutput describes the active local workspace in `gs context`.
type WorkspaceOutput struct {
	Root               string   `json:"root"`
	Ref                string   `json:"ref"`
	SliceID            string   `json:"slice_id"`
	DefinitionHash     string   `json:"definition_hash,omitempty"`
	IncludedPaths      []string `json:"included_paths,omitempty"`
	BaseCommitID       string   `json:"base_commit_id,omitempty"`
	CurrentChangesetID string   `json:"current_changeset_id,omitempty"`
	CurrentPatchsetID  string   `json:"current_patchset_id,omitempty"`
}

// Deps holds callbacks injected by the root cli package.
type Deps struct {
	ProbeAuthStatus                func(ctx context.Context) (AuthStatus, error)
	FormatPendingInvitationsNotice func(invs []InvitationOutput, ownAccounts []string) string
}

// NewCommand builds the `gs context` (alias `ctx`) command.
func NewCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	return &cobra.Command{
		Use:     "context",
		Aliases: []string{"ctx"},
		Short:   "Show resolved CLI context",
		Args:    clibase.NoArgs("gs context [--format text|json] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return Run(app, deps, cmd.Context(), *opts)
		},
	}
}

// Run executes `gs context` and writes text or structured JSON output to app.
func Run(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options) error {
	var (
		authStatus AuthStatus
		authErr    error
	)
	if deps.ProbeAuthStatus != nil {
		authStatus, authErr = deps.ProbeAuthStatus(ctx)
	}
	out := Output{
		CWD:                app.Cwd(),
		ConfigPath:         app.UserConfigPath(),
		ServerAddr:         authStatus.ServerAddr,
		SignedIn:           authStatus.SignedIn,
		SubjectID:          authStatus.SubjectID,
		AuthReason:         authStatus.Reason,
		PendingInvitations: authStatus.PendingInvitations,
	}
	if authErr != nil {
		out.AuthError = authErr.Error()
	}
	if root, err := workspaceRoot(app); err == nil {
		ws, wsErr := app.ReadWorkspaceConfig()
		if wsErr != nil {
			return wsErr
		}
		state, stateErr := readWorkspaceState(root)
		if stateErr != nil {
			return stateErr
		}
		ref := ws.Account + ":" + ws.Slice
		out.Workspace = &WorkspaceOutput{
			Root:               root,
			Ref:                ref,
			SliceID:            ws.SliceID,
			DefinitionHash:     ws.DefinitionHash,
			IncludedPaths:      ws.IncludedPaths,
			BaseCommitID:       state.BaseCommitID,
			CurrentChangesetID: state.CurrentChangesetID,
			CurrentPatchsetID:  state.CurrentPatchsetID,
		}
		if out.Workspace.BaseCommitID == "" {
			out.Workspace.BaseCommitID = ws.BaseCommitID
		}
		out.ActiveSlice = ref
		out.ActiveSliceSource = "workspace"
	} else if !clibase.IsUserErrorCode(err, "not_in_workspace") {
		return err
	} else if authStatus.SignedIn && len(authStatus.Accounts) > 0 {
		out.ActiveSlice = authStatus.Accounts[0] + ":home"
		out.ActiveSliceSource = "signed_in_home"
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	return writeContextText(app, deps, out, authStatus.Accounts)
}

func writeContextText(app clibase.App, deps Deps, out Output, ownAccounts []string) error {
	w := app.Stdout()
	fmt.Fprintf(w, "cwd: %s\n", out.CWD)
	fmt.Fprintf(w, "config: %s\n", out.ConfigPath)
	if out.ServerAddr != "" {
		fmt.Fprintf(w, "server: %s\n", out.ServerAddr)
	}
	if out.SignedIn {
		if out.SubjectID != "" {
			fmt.Fprintf(w, "auth: signed in as %s\n", out.SubjectID)
		} else {
			fmt.Fprintln(w, "auth: signed in")
		}
	} else {
		fmt.Fprintln(w, "auth: not signed in")
		if out.AuthReason != "" {
			fmt.Fprintf(w, "auth_reason: %s\n", strings.ReplaceAll(out.AuthReason, "_", " "))
		}
		if out.AuthError != "" {
			fmt.Fprintf(w, "auth_error: %s\n", out.AuthError)
		}
	}
	if out.Workspace != nil {
		fmt.Fprintf(w, "workspace: %s\n", out.Workspace.Root)
		fmt.Fprintf(w, "workspace_slice: %s\n", out.Workspace.Ref)
		if out.Workspace.BaseCommitID != "" {
			fmt.Fprintf(w, "base_commit: %s\n", out.Workspace.BaseCommitID)
		}
		if out.Workspace.CurrentChangesetID != "" {
			fmt.Fprintf(w, "current_changeset: %s\n", clibase.FirstNonEmpty(model.ShortChangesetID(out.Workspace.CurrentChangesetID), out.Workspace.CurrentChangesetID))
		}
	} else {
		fmt.Fprintln(w, "workspace: none")
	}
	if out.ActiveSlice != "" {
		fmt.Fprintf(w, "active_slice: %s (%s)\n", out.ActiveSlice, out.ActiveSliceSource)
	}
	if deps.FormatPendingInvitationsNotice != nil {
		if notice := deps.FormatPendingInvitationsNotice(out.PendingInvitations, ownAccounts); notice != "" {
			fmt.Fprintf(w, "pending_invitations: %s\n", notice)
		}
	}
	return nil
}

func workspaceRoot(app clibase.App) (string, error) {
	root, err := workspace.FindRoot(app.Cwd())
	return root, translateWorkspaceError(err)
}

func readWorkspaceState(root string) (workspace.State, error) {
	var state workspace.State
	err := workspace.ReadJSONFile(filepath.Join(root, ".gs", "state.json"), &state)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	return state, nil
}

func translateWorkspaceError(err error) error {
	if err == nil {
		return nil
	}
	var reserved *workspace.ReservedPathError
	if errors.As(err, &reserved) {
		return clibase.UserError("reserved_path", reserved.Error(), "Choose a path outside .gs.")
	}
	var damaged *workspace.DamagedError
	if errors.As(err, &damaged) {
		return clibase.UserError("workspace_damaged", damaged.Error(),
			"Restore .gs/slice.json, or move the files you want to keep out and run gs init <slice|account:slice> in a new empty directory.")
	}
	if errors.Is(err, workspace.ErrNotInWorkspace) {
		return clibase.UserError("not_in_workspace", "not in a gitslice workspace", "Run gs init <slice|account:slice>.")
	}
	var outside *workspace.OutsideSliceError
	if errors.As(err, &outside) {
		return clibase.UserError("outside_slice", outside.Error(), "Use a path under the workspace's bound slice.")
	}
	return err
}

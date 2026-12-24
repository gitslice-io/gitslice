package shell

import (
	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/remoteshell"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// Deps supplies host CLI helpers that cannot live inside internal/cmd/shell
// without importing the root cli package or sibling internal/cmd/* packages.
type Deps struct {
	// PersonalHomeSlice resolves the signed-in user's personal home slice.
	// Optional; defaults to resolving <PersonalAccountSlug>:home via s.Slice().
	PersonalHomeSlice func(s clibase.Session) (*corev1.Slice, error)
	// NewMutator creates the remote shell mutator bound to slice for an active session.
	// When nil, the shell runs read-only.
	NewMutator func(s clibase.Session, slice *corev1.Slice) remoteshell.Mutator
}

// NewCommand builds `gs shell`, the interactive server shell.
func NewCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	shellCommit := ""
	shellSlice := ""
	shellCmd := &cobra.Command{
		Use:   "shell",
		Short: "Browse server-side files",
		Args:  clibase.NoArgs("gs shell [--slice slice|account/slice] [--commit commit-id]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runShell(app, deps, cmd.Context(), *opts, shellCommit, shellSlice)
		},
	}
	shellCmd.Flags().StringVar(&shellCommit, "commit", shellCommit, "native commit id to inspect; defaults to the slice's target ref head")
	shellCmd.Flags().StringVar(&shellSlice, "slice", shellSlice, "slice to attach, defaults to workspace slice or personal home slice")

	return shellCmd
}

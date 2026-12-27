package browse

import (
	"context"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"google.golang.org/grpc/metadata"
)

// Deps supplies host CLI helpers that are not on clibase.App.
// Every field is optional and falls back to a standalone default when nil.
type Deps struct {
	// AuthContext attaches the user's bearer token to ctx for gRPC calls dialed via app.DialServer.
	AuthContext func(ctx context.Context, cfg workspace.UserConfig) context.Context
}

func (d Deps) authContext(ctx context.Context, cfg workspace.UserConfig) context.Context {
	if d.AuthContext != nil {
		return d.AuthContext(ctx, cfg)
	}
	if token := strings.TrimSpace(cfg.Token); token != "" {
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	}
	return ctx
}

// NewCommand builds `gs browse`, which opens a slice, changeset, or path in the web app.
func NewCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	browseWebURL := clibase.DefaultWebURL()
	browsePrint := false
	browsePath := ""
	browseCmd := &cobra.Command{
		Use:   "browse [account/slice | //account/path | workspace/path | web-page]",
		Short: "Open the Gitslice web UI for a slice, path, or page",
		Long: `Open (or with --print, print) the web UI link for a target.

Targets:
  (none)               the current workspace's slice, or the web home page
  account/slice        a slice; add --path to open a file or directory in it
  //account/some/path  a depot path; opened in the most specific slice you
                       can see that includes it (the account's home slice
                       otherwise)
  some/path            a path relative to the current workspace directory
  arun_..., run_...    an automation or check run (/runs/<id>)
  cs/<id>, runs/<id>, slices/..., doc/..., claims, changesets, conversations
                       a web app page, as-is

For slice links it checks, when signed in, that the slice and path exist and
warns on stderr if the slice is private (only signed-in members can open it).`,
		Args: clibase.MaxArgs(1, "gs browse [account/slice | //account/path | workspace/path | web-page] [--path //account/path] [--web-url url] [--print]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := ""
			if len(args) > 0 {
				target = args[0]
			}
			return runBrowse(app, deps, cmd.Context(), *opts, browseWebURL, target, browsePath, browsePrint)
		},
	}
	browseCmd.Flags().StringVar(&browsePath, "path", "", "file or directory to open inside the slice (depot //account/... or workspace-relative)")
	browseCmd.Flags().StringVar(&browseWebURL, "web-url", browseWebURL, "web UI base URL")
	browseCmd.Flags().BoolVar(&browsePrint, "print", browsePrint, "print the URL instead of opening a browser")

	return browseCmd
}

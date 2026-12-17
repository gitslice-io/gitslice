package fs

import (
	"context"
	"io"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	"google.golang.org/grpc"
)

// Deps supplies host CLI helpers that cannot live inside internal/cmd/fs
// without importing the root cli package.
type Deps struct {
	// WaitForChangesetPublished waits until a pending_publish changeset lands
	// and returns (commitID, newRefCommitID, err).
	WaitForChangesetPublished func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, changesetID, changesetLabel string, timeout time.Duration, progress bool) (string, string, error)
}

// NewCommand builds the `gs fs` command group, which reads and writes a personal home slice.
func NewCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	fsCmd := &cobra.Command{
		Use:     "fs",
		Aliases: []string{"file"},
		Short:   "Read and mutate files in the signed-in home slice",
		Long: "Read and change files in your home slice. Each change is a changeset that is submitted\n" +
			"and landed at once; --no-submit leaves it open for review instead.",
		RunE: clibase.RequireSubcommand("fs"),
	}
	clibase.MarkSchemaGroup(fsCmd)

	fsNoSubmit := false
	fsCmd.PersistentFlags().BoolVar(&fsNoSubmit, "no-submit", false, "open the changeset for review instead of submitting it")

	fsLsRecursive := false
	fsLsLong := false
	fsLsCmd := &cobra.Command{
		Use:   "ls [remote-path]",
		Short: "List a remote directory or file in the signed-in home slice",
		Long: `List a remote directory or file in the signed-in home slice.

If no path is provided, gs lists the signed-in home slice root. For user nic,
that default remote path is //nic, not the local ~/ directory.

When a path is provided it must be an absolute remote path under the signed-in
home slice root, for example //nic/notes.`,
		Args: clibase.MaxArgs(1, "gs fs ls [remote-path]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			p := ""
			if len(args) > 0 {
				p = args[0]
			}
			return runList(app, cmd.Context(), *opts, p, listOptions{
				Recursive: fsLsRecursive,
				Long:      fsLsLong,
			})
		},
	}
	fsLsCmd.Flags().BoolVarP(&fsLsRecursive, "recursive", "R", fsLsRecursive, "list subdirectories recursively")
	fsLsCmd.Flags().BoolVarP(&fsLsLong, "long", "l", fsLsLong, "show mode, size, and short content hash")

	fsCatCmd := &cobra.Command{
		Use:   "cat <absolute-path>",
		Short: "Print a remote file",
		Args:  clibase.ExactArgs(1, "gs fs cat //account/path"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCat(app, cmd.Context(), *opts, args[0])
		},
	}

	fsMkdirCmd := &cobra.Command{
		Use:   "mkdir <absolute-path>",
		Short: "Create a remote directory",
		Args:  clibase.ExactArgs(1, "gs fs mkdir //account/path"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMkdir(app, deps, cmd.Context(), *opts, args[0], fsNoSubmit)
		},
	}

	fsTouchCmd := &cobra.Command{
		Use:   "touch <absolute-path>",
		Short: "Create an empty remote file",
		Args:  clibase.ExactArgs(1, "gs fs touch //account/path"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runWrite(app, deps, cmd.Context(), *opts, args[0], nil, fsNoSubmit)
		},
	}

	fsWriteText := ""
	fsWriteStdin := false
	fsWriteCmd := &cobra.Command{
		Use:   "write <absolute-path> (--text text|--stdin)",
		Short: "Create or replace a remote file",
		Args:  clibase.ExactArgs(1, "gs fs write //account/path --text text"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if fsWriteStdin && fsWriteText != "" {
				return clibase.UserError("invalid_args", "use --text or --stdin, not both", "Run gs fs write //account/path --text text.")
			}
			if !fsWriteStdin && fsWriteText == "" {
				return clibase.UserError("invalid_args", "file content is required", "Pass --text text or --stdin.")
			}
			var data []byte
			if fsWriteStdin {
				var err error
				data, err = io.ReadAll(app.Stdin())
				if err != nil {
					return err
				}
			} else {
				data = []byte(fsWriteText)
			}
			return runWrite(app, deps, cmd.Context(), *opts, args[0], data, fsNoSubmit)
		},
	}
	fsWriteCmd.Flags().StringVar(&fsWriteText, "text", fsWriteText, "file content")
	fsWriteCmd.Flags().BoolVar(&fsWriteStdin, "stdin", fsWriteStdin, "read file content from stdin")

	fsUploadRecursive := false
	fsUploadConcurrency := transfer.DefaultUploadConcurrency()
	var fsUploadExclude []string
	fsUploadMessage := ""
	fsUploadDryRun := false
	fsUploadDelete := false
	fsUploadForce := false
	fsUploadCmd := &cobra.Command{
		Use:   "upload <local-path> <absolute-remote-path>",
		Short: "Upload a local file or directory into the home slice",
		Long: "Upload a local file or directory into your home slice.\n\n" +
			"Files whose content hash and mode already match the remote slice are skipped\n" +
			"unless --force is set. Use --exclude to omit paths (repeatable), --dry-run to\n" +
			"preview changes, and --delete with --recursive to remove remote files absent locally.",
		Args: clibase.ExactArgs(2, "gs fs upload ./local //account/path [--recursive]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUpload(app, deps, cmd.Context(), *opts, args[0], args[1], uploadOptions{
				Recursive:   fsUploadRecursive,
				Concurrency: fsUploadConcurrency,
				NoSubmit:    fsNoSubmit,
				Exclude:     fsUploadExclude,
				Message:     fsUploadMessage,
				DryRun:      fsUploadDryRun,
				Delete:      fsUploadDelete,
				Force:       fsUploadForce,
			})
		},
	}
	fsUploadCmd.Flags().BoolVarP(&fsUploadRecursive, "recursive", "r", fsUploadRecursive, "upload a directory recursively")
	fsUploadCmd.Flags().IntVar(&fsUploadConcurrency, "concurrency", fsUploadConcurrency, "maximum concurrent file uploads")
	fsUploadCmd.Flags().StringArrayVar(&fsUploadExclude, "exclude", nil, "glob pattern to exclude relative to the local source (repeatable)")
	fsUploadCmd.Flags().StringVarP(&fsUploadMessage, "message", "m", fsUploadMessage, "custom changeset title for the upload")
	fsUploadCmd.Flags().BoolVar(&fsUploadDryRun, "dry-run", fsUploadDryRun, "preview which files would be added, modified, deleted, or skipped without uploading")
	fsUploadCmd.Flags().BoolVar(&fsUploadDelete, "delete", fsUploadDelete, "with --recursive, delete remote files under the destination that do not exist locally")
	fsUploadCmd.Flags().BoolVar(&fsUploadForce, "force", fsUploadForce, "upload all local files even when remote content already matches")

	var fsDiffExclude []string
	fsDiffCmd := &cobra.Command{
		Use:   "diff <local-path> <absolute-remote-path>",
		Short: "Compare a local file or directory against a remote home slice path",
		Args:  clibase.ExactArgs(2, "gs fs diff ./local //account/path [--exclude glob]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDiff(app, cmd.Context(), *opts, args[0], args[1], diffOptions{
				Exclude: fsDiffExclude,
			})
		},
	}
	fsDiffCmd.Flags().StringArrayVar(&fsDiffExclude, "exclude", nil, "glob pattern to exclude relative to the local source (repeatable)")
	clibase.WithSchemaOutput[DiffOutput](fsDiffCmd)

	fsMvCmd := &cobra.Command{
		Use:   "mv <absolute-old-path> <absolute-new-path>",
		Short: "Rename or move a remote file or directory",
		Args:  clibase.ExactArgs(2, "gs fs mv //account/old //account/new"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMove(app, deps, cmd.Context(), *opts, args[0], args[1], fsNoSubmit)
		},
	}

	fsRmCmd := &cobra.Command{
		Use:   "rm <absolute-path>",
		Short: "Delete a remote file or directory",
		Args:  clibase.ExactArgs(1, "gs fs rm //account/path"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRemove(app, deps, cmd.Context(), *opts, args[0], fsNoSubmit)
		},
	}

	fsCmd.AddCommand(fsLsCmd, fsCatCmd, fsMkdirCmd, fsTouchCmd, fsWriteCmd, fsUploadCmd, fsDiffCmd, fsMvCmd, fsRmCmd)
	return fsCmd
}

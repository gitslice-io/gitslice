package cli

import (
	"io"

	"github.com/spf13/cobra"
)

// fsCommand builds gs fs, which reads and writes a personal home slice.
func (r Runner) fsCommand(opts *commandOptions) *cobra.Command {
	fsCmd := &cobra.Command{
		Use:     "fs",
		Aliases: []string{"file"},
		Short:   "Read and mutate files in the signed-in home slice",
		Long: "Read and change files in your home slice. Each change is a changeset that is submitted\n" +
			"and landed at once; --no-submit leaves it open for review instead.",
		RunE: requireSubcommand("fs"),
	}
	markSchemaGroup(fsCmd)
	fsNoSubmit := false
	fsCmd.PersistentFlags().BoolVar(&fsNoSubmit, "no-submit", false, "open the changeset for review instead of submitting it")
	fsLsRecursive := false
	fsLsLong := false
	fsLsCmd := &cobra.Command{
		Use:   "ls [remote-path]",
		Short: "List a remote directory or file in the signed-in home slice",
		Long: `List a remote directory or file in the signed-in home slice.

If no path is provided, gs lists the signed-in home slice root. For user nic,
that default remote path is /nic, not the local ~/ directory.

When a path is provided it must be an absolute remote path under the signed-in
home slice root, for example /nic/notes.`,
		Args: maxArgs(1, "gs fs ls [remote-path]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			p := ""
			if len(args) > 0 {
				p = args[0]
			}
			return r.runFSList(cmd.Context(), *opts, p, fsListOptions{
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
		Args:  exactArgs(1, "gs fs cat /account/path"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runFSCat(cmd.Context(), *opts, args[0])
		},
	}
	fsMkdirCmd := &cobra.Command{
		Use:   "mkdir <absolute-path>",
		Short: "Create a remote directory",
		Args:  exactArgs(1, "gs fs mkdir /account/path"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runFileMkdir(cmd.Context(), *opts, args[0], fsNoSubmit)
		},
	}
	fsTouchCmd := &cobra.Command{
		Use:   "touch <absolute-path>",
		Short: "Create an empty remote file",
		Args:  exactArgs(1, "gs fs touch /account/path"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runFileWrite(cmd.Context(), *opts, args[0], nil, fsNoSubmit)
		},
	}
	fsWriteText := ""
	fsWriteStdin := false
	fsWriteCmd := &cobra.Command{
		Use:   "write <absolute-path> (--text text|--stdin)",
		Short: "Create or replace a remote file",
		Args:  exactArgs(1, "gs fs write /account/path --text text"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if fsWriteStdin && fsWriteText != "" {
				return userError("invalid_args", "use --text or --stdin, not both", "Run gs fs write /account/path --text text.")
			}
			if !fsWriteStdin && fsWriteText == "" {
				return userError("invalid_args", "file content is required", "Pass --text text or --stdin.")
			}
			var data []byte
			if fsWriteStdin {
				var err error
				data, err = io.ReadAll(r.stdin())
				if err != nil {
					return err
				}
			} else {
				data = []byte(fsWriteText)
			}
			return r.runFileWrite(cmd.Context(), *opts, args[0], data, fsNoSubmit)
		},
	}
	fsWriteCmd.Flags().StringVar(&fsWriteText, "text", fsWriteText, "file content")
	fsWriteCmd.Flags().BoolVar(&fsWriteStdin, "stdin", fsWriteStdin, "read file content from stdin")
	fsUploadRecursive := false
	fsUploadConcurrency := defaultUploadConcurrency()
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
		Args: exactArgs(2, "gs fs upload ./local /account/path [--recursive]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runFSUpload(cmd.Context(), *opts, args[0], args[1], fsUploadOptions{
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
		Args:  exactArgs(2, "gs fs diff ./local /account/path [--exclude glob]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runFSDiff(cmd.Context(), *opts, args[0], args[1], fsDiffOptions{
				Exclude: fsDiffExclude,
			})
		},
	}
	fsDiffCmd.Flags().StringArrayVar(&fsDiffExclude, "exclude", nil, "glob pattern to exclude relative to the local source (repeatable)")
	withSchemaOutput[fsDiffOutput](fsDiffCmd)

	fsMvCmd := &cobra.Command{
		Use:   "mv <absolute-old-path> <absolute-new-path>",
		Short: "Rename or move a remote file or directory",
		Args:  exactArgs(2, "gs fs mv /account/old /account/new"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runFileMove(cmd.Context(), *opts, args[0], args[1], fsNoSubmit)
		},
	}
	fsRmCmd := &cobra.Command{
		Use:   "rm <absolute-path>",
		Short: "Delete a remote file or directory",
		Args:  exactArgs(1, "gs fs rm /account/path"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runFileRemove(cmd.Context(), *opts, args[0], fsNoSubmit)
		},
	}
	fsCmd.AddCommand(fsLsCmd, fsCatCmd, fsMkdirCmd, fsTouchCmd, fsWriteCmd, fsUploadCmd, fsDiffCmd, fsMvCmd, fsRmCmd)

	return fsCmd
}

// importCommand builds gs import, the Git history importer.
func (r Runner) importCommand(opts *commandOptions) *cobra.Command {
	importMountPath := ""
	importSlice := ""
	importMode := "shallow"
	importDeep := false
	importMaxCommits := 0
	importResume := true
	importRetries := defaultImportRetries
	importLocal := false
	importBatchSize := defaultLocalImportBatchSize
	importCmd := &cobra.Command{
		Use:   "import <source>",
		Short: "Import a Git repository under a mounted path",
		Args:  exactArgs(1, "gs import <source> --mount /acme/payment/vendor/repo [--slice payment|acme/payment] [--mode shallow|deep] [--local]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			mode := importMode
			if importDeep {
				mode = "deep"
			}
			if importLocal {
				return r.runLocalGitImport(cmd.Context(), *opts, args[0], importMountPath, importSlice, mode, importMaxCommits, importResume, importRetries, importBatchSize)
			}
			return r.runImportGitRepository(cmd.Context(), *opts, args[0], importMountPath, importSlice, mode, importMaxCommits, importResume, importRetries)
		},
	}
	importCmd.Flags().StringVar(&importMountPath, "mount", importMountPath, "absolute Gitslice path where the repository should be mounted")
	importCmd.Flags().StringVar(&importSlice, "slice", importSlice, "authoring slice; defaults to the mount path's account home slice (e.g. /nic/... -> nic:home)")
	importCmd.Flags().StringVar(&importMode, "mode", importMode, "import mode: shallow or deep")
	importCmd.Flags().BoolVar(&importDeep, "deep", importDeep, "import every reachable Git commit")
	importCmd.Flags().IntVar(&importMaxCommits, "max-commits", importMaxCommits, "maximum recent commits to import in deep mode")
	importCmd.Flags().BoolVar(&importResume, "resume", importResume, "resume previously completed commits for the same import")
	importCmd.Flags().IntVar(&importRetries, "retries", importRetries, "when the connection drops, reconnect and resume up to this many times in a row without progress (0 = never)")
	importCmd.Flags().BoolVar(&importLocal, "local", importLocal, "clone/read the repository locally, upload blobs in batches, and publish commits in batches")
	importCmd.Flags().IntVar(&importBatchSize, "batch-size", importBatchSize, "commits per server publish batch with --local (max 1000)")

	return importCmd
}

// shellCommand builds gs shell, the interactive server shell.
func (r Runner) shellCommand(opts *commandOptions) *cobra.Command {
	shellCommit := ""
	shellSlice := ""
	shellCmd := &cobra.Command{
		Use:   "shell",
		Short: "Browse server-side files",
		Args:  noArgs("gs shell [--slice slice|account:slice] [--commit commit-id]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runShell(cmd.Context(), *opts, shellCommit, shellSlice)
		},
	}
	shellCmd.Flags().StringVar(&shellCommit, "commit", shellCommit, "native commit id to inspect; defaults to refs/global/main")
	shellCmd.Flags().StringVar(&shellSlice, "slice", shellSlice, "slice to attach, defaults to workspace slice or personal home slice")

	return shellCmd
}

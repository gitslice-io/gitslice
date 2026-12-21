package slice

import (
	"context"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
)

// Deps holds optional callbacks and subcommands injected by the root CLI
// package so package slice stays isolated from root cli and sibling command
// packages.
type Deps struct {
	// SliceSecretCmd attaches `gs slice secret` (provided by root cli via
	// secret.NewSliceCommand) without introducing a sibling import.
	SliceSecretCmd *cobra.Command
	// MkdirMissingSlicePaths creates missing included directories in the
	// account's home slice when `gs slice create --mkdir` is used.
	MkdirMissingSlicePaths func(ctx context.Context, s clibase.Session, account string, includedPaths []string) error
}

// NewCommand builds `gs slice` and its subcommands.
func NewCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	sliceCmd := &cobra.Command{
		Use:     "slice",
		Aliases: []string{"slices"},
		Short:   "Manage slices",
		RunE:    clibase.RequireSubcommand("slice"),
	}
	clibase.MarkSchemaGroup(sliceCmd)

	sliceCreateVisibility := "private"
	sliceCreateRequiredApprovals := 0
	sliceCreateRequiredHumanApprovals := 0
	sliceCreateApprovers := ""
	var sliceCreateIncludes []string
	sliceCreateDescription := ""
	sliceCreateMkdir := false
	sliceCreateCmd := &cobra.Command{
		Use:   "create <slice|account/slice>",
		Short: "Create a slice",
		Args:  clibase.ExactArgs(1, "gs slice create <slice|account/slice> [--include //account/path] [--mkdir] [--visibility private|public] [--required-approvals n] [--required-human-approvals n] [--approvers @account/group] [--description text]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCreate(app, deps, cmd.Context(), *opts, args[0], sliceCreateIncludes, sliceCreateMkdir, sliceCreateVisibility, sliceCreateRequiredApprovals, sliceCreateRequiredHumanApprovals, sliceCreateApprovers, sliceCreateDescription)
		},
	}
	sliceCreateCmd.Flags().StringArrayVar(&sliceCreateIncludes, "include", nil, "included global path; repeat for multiple paths")
	sliceCreateCmd.Flags().BoolVar(&sliceCreateMkdir, "mkdir", false, "create missing included directories in the account's home slice first")
	sliceCreateCmd.Flags().StringVar(&sliceCreateVisibility, "visibility", sliceCreateVisibility, "slice visibility: private or public")
	sliceCreateCmd.Flags().IntVar(&sliceCreateRequiredApprovals, "required-approvals", sliceCreateRequiredApprovals, "distinct non-author approvals required before submit")
	sliceCreateCmd.Flags().IntVar(&sliceCreateRequiredHumanApprovals, "required-human-approvals", sliceCreateRequiredHumanApprovals, "distinct human (user) approvals required before submit")
	sliceCreateCmd.Flags().StringVar(&sliceCreateApprovers, "approvers", "", "account group (@account/name) eligible to satisfy required approvals")
	sliceCreateCmd.Flags().StringVar(&sliceCreateDescription, "description", "", "a short note shown on the slice's page, such as what it holds or which project it mirrors (up to 500 characters)")

	sliceListShared := false
	sliceListArchived := false
	sliceListCmd := &cobra.Command{
		Use:   "list [account]",
		Short: "List slices in an account, and those shared with you",
		Args:  clibase.MaxArgs(1, "gs slice list [account] [--shared] [--archived]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			account := ""
			if len(args) > 0 {
				account = args[0]
			}
			return runList(app, cmd.Context(), *opts, account, sliceListShared, sliceListArchived)
		},
	}
	sliceListCmd.Flags().BoolVar(&sliceListShared, "shared", false, "only the slices shared with you from other accounts")
	sliceListCmd.Flags().BoolVar(&sliceListArchived, "archived", false, "include archived slices")

	sliceInfoCmd := &cobra.Command{
		Use:     "info <slice|account/slice>",
		Aliases: []string{"show"},
		Short:   "Show slice metadata",
		Args:    clibase.ExactArgs(1, "gs slice info <slice|account/slice>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runInfo(app, cmd.Context(), *opts, args[0])
		},
	}

	slicePathsCmd := &cobra.Command{
		Use:   "paths <slice|account/slice>",
		Short: "Show slice included paths",
		Args:  clibase.ExactArgs(1, "gs slice paths <slice|account/slice>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPaths(app, cmd.Context(), *opts, args[0])
		},
	}

	sliceHistoryPageSize := 50
	sliceHistoryCmd := &cobra.Command{
		Use:   "history <slice|account/slice>",
		Short: "Show slice definition history",
		Args:  clibase.ExactArgs(1, "gs slice history <slice|account/slice> [--page-size n]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runHistory(app, cmd.Context(), *opts, args[0], sliceHistoryPageSize)
		},
	}
	sliceHistoryCmd.Flags().IntVar(&sliceHistoryPageSize, "page-size", sliceHistoryPageSize, "maximum definition versions to print")

	sliceUpdateVisibility := ""
	sliceUpdateRequiredApprovals := 0
	sliceUpdateRequiredHumanApprovals := 0
	sliceUpdateApprovers := ""
	sliceUpdateMergeOnSubmit := ""
	sliceUpdateMergeQueueMode := ""
	var sliceUpdateIncludes []string
	sliceUpdateDescription := ""
	sliceUpdateCmd := &cobra.Command{
		Use:   "update <slice|account/slice>",
		Short: "Update slice included paths, visibility, submit settings or description",
		Args:  clibase.ExactArgs(1, "gs slice update <slice|account/slice> [--include //account/path] [--visibility private|public] [--required-approvals n] [--required-human-approvals n] [--approvers @account/group] [--description text] [--merge-on-submit on|off] [--merge-queue-mode off|path_disjoint_auto_rebase]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			visibilityChanged := cmd.Flags().Changed("visibility")
			includesChanged := cmd.Flags().Changed("include")
			requiredApprovalsChanged := cmd.Flags().Changed("required-approvals")
			requiredHumanApprovalsChanged := cmd.Flags().Changed("required-human-approvals")
			approversChanged := cmd.Flags().Changed("approvers")
			var description *string
			if cmd.Flags().Changed("description") {
				description = &sliceUpdateDescription
			}
			var mergeOnSubmit *bool
			if cmd.Flags().Changed("merge-on-submit") {
				enabled, err := parseOnOff(sliceUpdateMergeOnSubmit)
				if err != nil {
					return clibase.UserError("invalid_args", "--merge-on-submit takes on or off", "Use --merge-on-submit on to merge stale changesets at submit, or off to refuse them.")
				}
				mergeOnSubmit = &enabled
			}
			var mergeQueueMode *string
			if cmd.Flags().Changed("merge-queue-mode") {
				m := strings.ToLower(strings.TrimSpace(sliceUpdateMergeQueueMode))
				if m != "off" && m != "path_disjoint_auto_rebase" {
					return clibase.UserError("invalid_args", "--merge-queue-mode takes off or path_disjoint_auto_rebase", "Use --merge-queue-mode path_disjoint_auto_rebase to auto-rebase path-disjoint changesets on submit, or off.")
				}
				mergeQueueMode = &m
			}
			return runUpdate(app, cmd.Context(), *opts, args[0], sliceUpdateIncludes, includesChanged, sliceUpdateVisibility, visibilityChanged, sliceUpdateRequiredApprovals, requiredApprovalsChanged, sliceUpdateRequiredHumanApprovals, requiredHumanApprovalsChanged, sliceUpdateApprovers, approversChanged, description, mergeOnSubmit, mergeQueueMode)
		},
	}
	sliceUpdateCmd.Flags().StringArrayVar(&sliceUpdateIncludes, "include", nil, "replacement included global path; repeat for multiple paths")
	sliceUpdateCmd.Flags().StringVar(&sliceUpdateVisibility, "visibility", sliceUpdateVisibility, "slice visibility: private or public")
	sliceUpdateCmd.Flags().IntVar(&sliceUpdateRequiredApprovals, "required-approvals", sliceUpdateRequiredApprovals, "replacement distinct non-author approvals required before submit")
	sliceUpdateCmd.Flags().IntVar(&sliceUpdateRequiredHumanApprovals, "required-human-approvals", sliceUpdateRequiredHumanApprovals, "replacement distinct human (user) approvals required before submit")
	sliceUpdateCmd.Flags().StringVar(&sliceUpdateApprovers, "approvers", "", "replacement account group (@account/name) eligible to satisfy required approvals; --approvers '' clears it")
	sliceUpdateCmd.Flags().StringVar(&sliceUpdateDescription, "description", "", "replacement description shown on the slice's page; --description '' clears it")
	sliceUpdateCmd.Flags().StringVar(&sliceUpdateMergeOnSubmit, "merge-on-submit", "", "on: a changeset whose base went stale is merged onto the latest base at submit (a new patchset that reruns CI); off: it is refused until synced")
	sliceUpdateCmd.Flags().StringVar(&sliceUpdateMergeQueueMode, "merge-queue-mode", "", "off or path_disjoint_auto_rebase: speculatively rebase and land path-disjoint changesets without forcing re-sync")

	sliceDeleteYes := false
	sliceDeleteCmd := &cobra.Command{
		Use:   "delete <slice|account/slice>",
		Short: "Delete a slice",
		Long: "Delete a slice. A slice that has changesets can be deleted too when none of them is open and every path it " +
			"includes is covered by another slice or holds no files: the changesets stay, so history stays readable " +
			"on the paths, and the name stays reserved. To hide a slice but keep it, use gs slice archive.",
		Args: clibase.ExactArgs(1, "gs slice delete <slice|account/slice> --yes"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDelete(app, cmd.Context(), *opts, args[0], sliceDeleteYes)
		},
	}
	sliceDeleteCmd.Flags().BoolVar(&sliceDeleteYes, "yes", sliceDeleteYes, "confirm slice deletion")

	var ciDaemonAdd, ciDaemonRemove bool
	sliceSetCIDaemonCmd := &cobra.Command{
		Use:   "set-runner <slice|account/slice> <daemon-id>",
		Short: "Set the slice runner, or add/remove one in its pool",
		Long: "Set the runner that executes the slice's containerized automations and checks. A slice can have\n" +
			"a pool of runners: --add appends one and --remove takes one out. Each run goes to the first\n" +
			"runner of the pool that is online, and a run waiting on a runner that went away moves to the\n" +
			"next one. An empty daemon id (\"\") clears the pool.",
		Args: clibase.ExactArgs(2, "gs slice set-runner <slice|account/slice> <daemon-id> [--add|--remove]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if ciDaemonAdd && ciDaemonRemove {
				return clibase.UserError("invalid_args", "--add and --remove cannot be used together", "Run the command once for each.")
			}
			return runSetCIDaemon(app, cmd.Context(), *opts, args[0], args[1], ciDaemonAdd, ciDaemonRemove)
		},
	}
	sliceSetCIDaemonCmd.Flags().BoolVar(&ciDaemonAdd, "add", false, "add the runner to the slice's runner pool")
	sliceSetCIDaemonCmd.Flags().BoolVar(&ciDaemonRemove, "remove", false, "take the runner out of the slice's pool")

	clibase.WithSchemaOutput[Output](sliceCreateCmd, sliceInfoCmd, sliceUpdateCmd, sliceSetCIDaemonCmd)
	sliceCmd.AddCommand(newMemberCommands(app, opts)...)
	sliceCmd.AddCommand(sliceCreateCmd, sliceListCmd, sliceInfoCmd, slicePathsCmd, sliceHistoryCmd, sliceUpdateCmd, sliceSetCIDaemonCmd, sliceDeleteCmd)
	if deps.SliceSecretCmd != nil {
		sliceCmd.AddCommand(deps.SliceSecretCmd)
	}
	sliceCmd.AddCommand(newLifecycleCommands(app, opts)...)
	sliceCmd.AddCommand(newMirrorCommand(app, opts))

	return sliceCmd
}

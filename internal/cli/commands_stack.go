package cli

import (
	"github.com/spf13/cobra"
	"gitslice.io/gitslice/internal/cli/clibase"
	"time"
)

func reconcileTitleMessageFlags(cmd *cobra.Command, msgFlag, msgVal, titleFlag, titleVal string) (string, error) {
	msgChanged := cmd.Flags().Changed(msgFlag)
	titleChanged := cmd.Flags().Changed(titleFlag)
	if msgChanged && titleChanged && msgVal != titleVal {
		return "", userError("invalid_args", "pass --"+msgFlag+" or --"+titleFlag+", not both with different values", "")
	}
	if titleChanged && !msgChanged {
		return titleVal, nil
	}
	return msgVal, nil
}

// stackCommands builds the top-level changeset and dependency commands: create, modify, submit, stack, deps, update-dependents, switch, up, down, top, bottom, move, insert and detach.
func (r Runner) stackCommands(opts *commandOptions) []*cobra.Command {
	createMessage := ""
	createTitle := ""
	createDescription := ""
	createDescriptionFile := ""
	createParent := ""
	createRoot := false
	createSibling := false
	createAll := false
	createExclude := []string(nil)
	createSubmit := false
	createNoVerify := false
	createWatchTimeout := "15m"
	createEmpty := emptyChangesetOptions{}
	createReview := reviewOptions{}
	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Create a changeset from workspace edits",
		Long: "Create a changeset from workspace edits. With --submit, also submit it: gs create waits for " +
			"required checks that have no result yet (up to --watch-timeout), submits, and waits for it to land. " +
			"A file's path in the changeset is its path in the workspace; no flag re-bases paths. When files would be " +
			"added to a directory that is new, gs create lists those directories first, and asks before adding " +
			"100 or more files to one (--yes skips the question); it refuses when files would repeat the slice's own path.",
		Args: noArgs("gs create --message title [--description text] [--all] [--exclude glob]... [--submit] [--no-verify] [--if-changed | --allow-empty] [--base changeset] [--sibling] [--root] [--yes]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			msg, err := reconcileTitleMessageFlags(cmd, "message", createMessage, "title", createTitle)
			if err != nil {
				return err
			}
			submit := createSubmitOptions{}
			if createSubmit {
				timeout, err := parsePositiveDurationFlag("watch-timeout", createWatchTimeout)
				if err != nil {
					return err
				}
				submit = createSubmitOptions{enabled: true, timeout: timeout}
			}
			description, err := changesetDescriptionFlag(r.Stdin, createDescription, createDescriptionFile)
			if err != nil {
				return err
			}
			runner, err := r.withExcludePatterns(createExclude)
			if err != nil {
				return err
			}
			return runner.runStackCreateWithVerify(cmd.Context(), *opts, msg, description, createParent, createRoot, createSibling, createAll, submit, createEmpty, createReview, createNoVerify)
		},
	}
	createCmd.Flags().StringVarP(&createMessage, "message", "m", createMessage, "changeset title: one line, like a commit subject. A message of several lines is split: the first line is the title, the rest the description")
	createCmd.Flags().StringVar(&createTitle, "title", createTitle, "alias for --message")
	createCmd.Flags().StringVarP(&createDescription, "description", "d", createDescription, "changeset description (Markdown): what and why, shown on its page and, after the title, in the commit message")
	createCmd.Flags().StringVar(&createDescriptionFile, "description-file", createDescriptionFile, "read the description from a file, or from standard input with -")
	createCmd.Flags().StringVar(&createParent, "base", createParent, "base changeset id or handle")
	createCmd.Flags().BoolVar(&createRoot, "root", createRoot, "start a new dependency tree instead of stacking on the active changeset (file paths are not affected)")
	createCmd.Flags().BoolVar(&createSibling, "sibling", createSibling, "create a sibling of the active changeset")
	createCmd.Flags().BoolVar(&createAll, "all", createAll, "snapshot all current workspace edits")
	createCmd.Flags().StringArrayVar(&createExclude, "exclude", nil, "exclude matching path or glob from the changeset (repeatable)")
	createCmd.Flags().BoolVar(&createSubmit, "submit", createSubmit, "submit the changeset once required checks pass, and wait for it to land")
	createCmd.Flags().BoolVar(&createNoVerify, "no-verify", createNoVerify, "skip local .gitslice/hooks.yaml hooks")
	createCmd.Flags().StringVar(&createWatchTimeout, "watch-timeout", createWatchTimeout, "with --submit, how long to wait for required checks and for the changeset to land")
	createEmpty.addFlags(createCmd)
	createReview.addFlags(createCmd)

	modifyMessage := ""
	modifyTitle := ""
	modifyNoRestack := false
	modifyAll := false
	modifyExclude := []string(nil)
	modifySync := false
	modifySubmit := false
	modifyNoVerify := false
	modifyWatchTimeout := "15m"
	modifyCmd := &cobra.Command{
		Use:   "modify",
		Short: "Create a new patchset for the active changeset",
		Long: "Create a new patchset for the active changeset from workspace edits. With --sync, sync onto the latest remote base and upload one patchset in a single step. With --submit, also submit it: " +
			"gs modify waits for required checks that have no result yet (up to --watch-timeout), submits, and waits for it to land.",
		Args: noArgs("gs modify [--all] [--exclude glob]... [-m title] [--sync] [--no-update-dependents] [--no-verify] [--submit] [--watch-timeout 15m]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			msg, err := reconcileTitleMessageFlags(cmd, "message", modifyMessage, "title", modifyTitle)
			if err != nil {
				return err
			}
			var timeout time.Duration
			if modifySubmit {
				if timeout, err = parsePositiveDurationFlag("watch-timeout", modifyWatchTimeout); err != nil {
					return err
				}
			}
			runner, err := r.withExcludePatterns(modifyExclude)
			if err != nil {
				return err
			}
			if modifySync {
				if err := runner.runStackModifyWithSync(cmd.Context(), *opts, msg, modifyNoRestack, modifyAll); err != nil {
					return err
				}
			} else {
				if err := runner.runStackModifyWithVerify(cmd.Context(), *opts, msg, modifyNoRestack, modifyAll, modifyNoVerify); err != nil {
					return err
				}
			}
			if !modifySubmit {
				return nil
			}
			return runner.runStackSubmit(cmd.Context(), *opts, "", false, "", true, timeout)
		},
	}
	modifyCmd.Flags().StringVarP(&modifyMessage, "message", "m", modifyMessage, "new title for the changeset (as gs cs edit --title)")
	modifyCmd.Flags().StringVar(&modifyTitle, "title", modifyTitle, "alias for --message")
	modifyCmd.Flags().BoolVar(&modifySync, "sync", modifySync, "sync workspace onto the latest remote base and upload one patchset")
	modifyCmd.Flags().BoolVar(&modifySubmit, "submit", modifySubmit, "submit the changeset once required checks pass, and wait for it to land")
	modifyCmd.Flags().BoolVar(&modifyNoVerify, "no-verify", modifyNoVerify, "skip local .gitslice/hooks.yaml hooks")
	modifyCmd.Flags().StringVar(&modifyWatchTimeout, "watch-timeout", modifyWatchTimeout, "with --submit, how long to wait for required checks and for the changeset to land")
	modifyCmd.Flags().BoolVar(&modifyNoRestack, "no-update-dependents", modifyNoRestack, "do not update dependent changesets after modifying")
	modifyCmd.Flags().BoolVar(&modifyAll, "all", modifyAll, "snapshot all current workspace edits")
	modifyCmd.Flags().StringArrayVar(&modifyExclude, "exclude", nil, "exclude matching path or glob from the patchset (repeatable)")

	submitStack := false
	submitStackAlias := false
	submitSubtree := ""
	submitNoWatch := false
	submitWaitAll := false
	submitWatchTimeout := "15m"
	submitCmd := &cobra.Command{
		Use:   "submit [changeset]",
		Short: "Submit the active changeset or dependent changesets",
		Args:  maxArgs(1, "gs submit [changeset] [--stack | --with-dependencies] [--subtree changeset] [--no-watch] [--wait-all]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			watchTimeout, err := parsePositiveDurationFlag("watch-timeout", submitWatchTimeout)
			if err != nil {
				return err
			}
			runner := r
			runner.waitAllChecks = submitWaitAll
			return runner.runStackSubmit(cmd.Context(), *opts, id, submitStack || submitStackAlias, submitSubtree, !submitNoWatch, watchTimeout)
		},
	}
	submitCmd.Flags().BoolVar(&submitStackAlias, "stack", submitStackAlias, "submit the entire stack together (alias for --with-dependencies)")
	submitCmd.Flags().BoolVar(&submitStack, "with-dependencies", submitStack, "submit dependent changesets together")
	submitCmd.Flags().StringVar(&submitSubtree, "subtree", submitSubtree, "submit one dependency subtree")
	submitCmd.Flags().BoolVar(&submitNoWatch, "no-watch", submitNoWatch, "return after submit is accepted without waiting for publish")
	submitCmd.Flags().BoolVar(&submitWaitAll, "wait-all", submitWaitAll, "wait for all in-flight required checks to finish before reporting failures")
	submitCmd.Flags().StringVar(&submitWatchTimeout, "watch-timeout", submitWatchTimeout, "maximum time to wait for required checks that have not reported, and for publish")

	depsCmd := &cobra.Command{
		Use:   "deps [dependency-tree]",
		Short: "Show dependent changesets",
		Args:  maxArgs(1, "gs deps [dependency-tree]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return r.runStackShow(cmd.Context(), *opts, id)
		},
	}

	stackCmd := &cobra.Command{
		Use:   "stack [dependency-tree]",
		Short: "Show the dependency stack with titles, checks, approvals, and links",
		Args:  maxArgs(1, "gs stack [dependency-tree]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return r.runStackOverview(cmd.Context(), *opts, id)
		},
	}
	withSchemaOutput[stackOverviewOutput](stackCmd)

	restackChildren := false
	restackAll := false
	restackContinue := false
	updateDependentsCmd := &cobra.Command{
		Use:     "update-dependents [changeset]",
		Aliases: []string{"restack"},
		Short:   "Replay dependent changesets onto current base patchsets",
		Args:    maxArgs(1, "gs update-dependents [changeset] [--children|--all|--continue]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if restackContinue {
				if len(args) > 0 || restackChildren || restackAll {
					return userError("invalid_args", "--continue cannot be combined with [changeset], --children, or --all", "Run gs restack --continue after resolving conflicts.")
				}
				return r.runStackRestackContinue(cmd.Context(), *opts)
			}
			entry := ""
			if len(args) > 0 {
				entry = args[0]
			}
			return r.runStackRestack(cmd.Context(), *opts, entry, restackChildren, restackAll)
		},
	}
	updateDependentsCmd.Flags().BoolVar(&restackChildren, "children", restackChildren, "update the selected changeset and dependents")
	updateDependentsCmd.Flags().BoolVar(&restackAll, "all", restackAll, "update all sibling dependency subtrees")
	updateDependentsCmd.Flags().BoolVar(&restackContinue, "continue", restackContinue, "upload resolved conflicts for the active changeset and resume restacking dependents")

	switchCmd := &cobra.Command{
		Use:   "switch <changeset>",
		Short: "Set the active changeset",
		Args:  exactArgs(1, "gs switch <changeset>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runStackSwitch(cmd.Context(), *opts, args[0])
		},
	}

	upCmd := &cobra.Command{
		Use:   "up [changeset]",
		Short: "Switch to a dependent changeset",
		Args:  maxArgs(1, "gs up [changeset]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			entry := ""
			if len(args) > 0 {
				entry = args[0]
			}
			return r.runStackUp(cmd.Context(), *opts, entry)
		},
	}

	downCmd := &cobra.Command{
		Use:   "down [steps]",
		Short: "Switch to a base changeset",
		Args:  maxArgs(1, "gs down [steps]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			steps := 1
			if len(args) > 0 {
				var err error
				steps, err = clibase.ParsePositiveIntArg("steps", args[0])
				if err != nil {
					return err
				}
			}
			return r.runStackDown(cmd.Context(), *opts, steps)
		},
	}

	topCmd := &cobra.Command{
		Use:   "top",
		Short: "Switch to the top dependent changeset on the current path",
		Args:  noArgs("gs top"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runStackTop(cmd.Context(), *opts)
		},
	}

	bottomCmd := &cobra.Command{
		Use:   "bottom",
		Short: "Switch to the root changeset",
		Args:  noArgs("gs bottom"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runStackBottom(cmd.Context(), *opts)
		},
	}

	moveOnto := ""
	moveBefore := ""
	moveUp := false
	moveDown := false
	moveSiblingOrder := int64(0)
	moveCmd := &cobra.Command{
		Use:   "move [changeset]",
		Short: "Move or swap a changeset within the dependency tree",
		Args:  maxArgs(1, "gs move [changeset] [--onto <base|root> | --before <changeset> | --up | --down]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			entry := ""
			if len(args) > 0 {
				entry = args[0]
			}
			return r.runStackMoveWithOptions(cmd.Context(), *opts, entry, stackMoveOptions{
				Onto:    moveOnto,
				OntoSet: cmd.Flags().Changed("onto"),
				Before:  moveBefore,
				Up:      moveUp,
				Down:    moveDown,
				Order:   moveSiblingOrder,
			})
		},
	}
	moveCmd.Flags().StringVar(&moveOnto, "onto", moveOnto, "new base changeset or root")
	moveCmd.Flags().StringVar(&moveBefore, "before", moveBefore, "insert immediately below this changeset")
	moveCmd.Flags().BoolVar(&moveUp, "up", moveUp, "swap one step toward the top of the stack")
	moveCmd.Flags().BoolVar(&moveDown, "down", moveDown, "swap one step toward the base of the stack")
	moveCmd.Flags().Int64Var(&moveSiblingOrder, "order", moveSiblingOrder, "sibling order under the new base")

	reorderCmd := &cobra.Command{
		Use:   "reorder <changeset> <changeset> [changeset...]",
		Short: "Reorder changesets in the active dependency tree from base to top",
		Args:  clibase.MinArgs(2, "gs reorder <changeset> <changeset> [changeset...]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runStackReorder(cmd.Context(), *opts, args)
		},
	}
	withSchemaOutput[stackOutput](reorderCmd)

	insertParent := ""
	insertMessage := ""
	insertTitle := ""
	insertCmd := &cobra.Command{
		Use:   "insert --base <changeset> --message <title>",
		Short: "Insert a new base changeset before the active dependent",
		Args:  noArgs("gs insert --base <changeset> --message <title>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			msg, err := reconcileTitleMessageFlags(cmd, "message", insertMessage, "title", insertTitle)
			if err != nil {
				return err
			}
			return r.runStackInsert(cmd.Context(), *opts, insertParent, msg)
		},
	}
	insertCmd.Flags().StringVar(&insertParent, "base", insertParent, "base changeset id or handle")
	insertCmd.Flags().StringVarP(&insertMessage, "message", "m", insertMessage, "changeset title")
	insertCmd.Flags().StringVar(&insertTitle, "title", insertTitle, "alias for --message")

	detachMessage := ""
	detachTitle := ""
	detachCmd := &cobra.Command{
		Use:   "detach <changeset>",
		Short: "Detach a dependent changeset into a new dependency tree",
		Args:  exactArgs(1, "gs detach <changeset>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			msg, err := reconcileTitleMessageFlags(cmd, "message", detachMessage, "title", detachTitle)
			if err != nil {
				return err
			}
			return r.runStackDetach(cmd.Context(), *opts, args[0], msg)
		},
	}
	detachCmd.Flags().StringVarP(&detachMessage, "message", "m", detachMessage, "new dependency title")
	detachCmd.Flags().StringVar(&detachTitle, "title", detachTitle, "alias for --message")

	return []*cobra.Command{createCmd, modifyCmd, submitCmd, stackCmd, depsCmd, updateDependentsCmd, switchCmd, upCmd, downCmd, topCmd, bottomCmd, moveCmd, reorderCmd, insertCmd, detachCmd}
}

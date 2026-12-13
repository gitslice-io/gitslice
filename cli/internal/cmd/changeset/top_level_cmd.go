package changeset

import (
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
)

// NewTopLevelCommands builds the top-level `gs create`, `gs modify`, and
// `gs submit` commands.
func NewTopLevelCommands(app clibase.App, opts *clibase.Options, deps Deps) []*cobra.Command {
	return []*cobra.Command{
		newTopLevelCreateCommand(app, opts, deps),
		newTopLevelModifyCommand(app, opts, deps),
		newTopLevelSubmitCommand(app, opts, deps),
	}
}

func newTopLevelCreateCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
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
	createLocalCI := false
	createNoLocalCI := false
	createWatchTimeout := "15m"
	createEmpty := EmptyChangesetOptions{}
	createReview := ReviewOptions{}
	createConv := ConversationAttachOptions{}
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a changeset from workspace edits",
		Long: "Create a changeset from workspace edits. With --submit, also submit it: gs create waits for " +
			"required checks that have no result yet (up to --watch-timeout), submits, and waits for it to land. " +
			"A file's path in the changeset is its path in the workspace; no flag re-bases paths. When files would be " +
			"added to a directory that is new, gs create lists those directories first, and asks before adding " +
			"100 or more files to one (--yes skips the question); it refuses when files would repeat the slice's own path.",
		Args: clibase.NoArgs("gs create --message title [--description text] [--all] [--exclude glob]... [--local-ci | --no-local-ci] [--submit] [--no-verify] [--if-changed | --allow-empty] [--base changeset] [--sibling] [--root] [--yes]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := createConv.Validate(); err != nil {
				return err
			}
			msg, err := clibase.ReconcileTitleMessageFlags(cmd, "message", createMessage, "title", createTitle)
			if err != nil {
				return err
			}
			submit := CreateSubmitOptions{}
			if createSubmit {
				timeout, err := clibase.ParsePositiveDurationFlag("watch-timeout", createWatchTimeout)
				if err != nil {
					return err
				}
				submit = CreateSubmitOptions{Enabled: true, Timeout: timeout}
			}
			description, err := ChangesetDescriptionFlag(app.Stdin(), createDescription, createDescriptionFile)
			if err != nil {
				return err
			}
			d, err := deps.withExcludePatterns(createExclude)
			if err != nil {
				return err
			}
			d.LocalCI = createLocalCI
			d.NoLocalCI = createNoLocalCI
			d.Conversation = createConv
			return RunStackCreateWithVerify(app, d, cmd.Context(), *opts, msg, description, createParent, createRoot, createSibling, createAll, submit, createEmpty, createReview, createNoVerify)
		},
	}
	cmd.Flags().StringVarP(&createMessage, "message", "m", createMessage, "changeset title: one line, like a commit subject. A message of several lines is split: the first line is the title, the rest the description")
	cmd.Flags().StringVar(&createTitle, "title", createTitle, "alias for --message")
	cmd.Flags().StringVarP(&createDescription, "description", "d", createDescription, "changeset description (Markdown): what and why, shown on its page and, after the title, in the commit message")
	cmd.Flags().StringVar(&createDescriptionFile, "description-file", createDescriptionFile, "read the description from a file, or from standard input with -")
	cmd.Flags().StringVar(&createParent, "base", createParent, "base changeset id or handle")
	cmd.Flags().BoolVar(&createRoot, "root", createRoot, "start a new dependency tree instead of stacking on the active changeset (file paths are not affected)")
	cmd.Flags().BoolVar(&createSibling, "sibling", createSibling, "create a sibling of the active changeset")
	cmd.Flags().BoolVar(&createAll, "all", createAll, "snapshot all current workspace edits")
	cmd.Flags().StringArrayVar(&createExclude, "exclude", nil, "exclude matching path or glob from the changeset (repeatable)")
	cmd.Flags().BoolVar(&createLocalCI, "local-ci", createLocalCI, "run containerized CI checks locally (.gitslice/Dockerfile) and upload results + logs with the patchset")
	cmd.Flags().BoolVar(&createNoLocalCI, "no-local-ci", createNoLocalCI, "do not attach cached local container check results from gs ci")
	cmd.Flags().BoolVar(&createSubmit, "submit", createSubmit, "submit the changeset once required checks pass, and wait for it to land")
	cmd.Flags().BoolVar(&createNoVerify, "no-verify", createNoVerify, "skip local .gitslice/hooks.yaml hooks")
	cmd.Flags().StringVar(&createWatchTimeout, "watch-timeout", createWatchTimeout, "with --submit, how long to wait for required checks and for the changeset to land")
	createEmpty.AddFlags(cmd)
	createReview.AddFlags(cmd)
	createConv.AddFlags(cmd)
	return cmd
}

func newTopLevelModifyCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	modifyMessage := ""
	modifyTitle := ""
	modifyNoRestack := false
	modifyAll := false
	modifyExclude := []string(nil)
	modifySync := false
	modifySubmit := false
	modifyNoVerify := false
	modifyLocalCI := false
	modifyNoLocalCI := false
	modifyWatchTimeout := "15m"
	modifyConv := ConversationAttachOptions{}
	cmd := &cobra.Command{
		Use:   "modify",
		Short: "Create a new patchset for the active changeset",
		Long: "Create a new patchset for the active changeset from workspace edits. With --sync, sync onto the latest remote base and upload one patchset in a single step. With --submit, also submit it: " +
			"gs modify waits for required checks that have no result yet (up to --watch-timeout), submits, and waits for it to land.",
		Args: clibase.NoArgs("gs modify [--all] [--exclude glob]... [-m title] [--local-ci | --no-local-ci] [--sync] [--no-update-dependents] [--no-verify] [--submit] [--watch-timeout 15m]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := modifyConv.Validate(); err != nil {
				return err
			}
			msg, err := clibase.ReconcileTitleMessageFlags(cmd, "message", modifyMessage, "title", modifyTitle)
			if err != nil {
				return err
			}
			var timeout time.Duration
			if modifySubmit {
				if timeout, err = clibase.ParsePositiveDurationFlag("watch-timeout", modifyWatchTimeout); err != nil {
					return err
				}
			}
			d, err := deps.withExcludePatterns(modifyExclude)
			if err != nil {
				return err
			}
			d.LocalCI = modifyLocalCI
			d.NoLocalCI = modifyNoLocalCI || (modifySubmit && !modifyLocalCI)
			d.Conversation = modifyConv
			if modifySync {
				if err := RunStackModifyWithSync(app, d, cmd.Context(), *opts, msg, modifyNoRestack, modifyAll); err != nil {
					return err
				}
			} else {
				if err := RunStackModifyWithVerify(app, d, cmd.Context(), *opts, msg, modifyNoRestack, modifyAll, modifyNoVerify); err != nil {
					return err
				}
			}
			if !modifySubmit {
				return nil
			}
			return RunStackSubmit(app, d, cmd.Context(), *opts, "", false, "", true, timeout)
		},
	}
	cmd.Flags().StringVarP(&modifyMessage, "message", "m", modifyMessage, "new title for the changeset (as gs cs edit --title)")
	cmd.Flags().StringVar(&modifyTitle, "title", modifyTitle, "alias for --message")
	cmd.Flags().BoolVar(&modifySync, "sync", modifySync, "sync workspace onto the latest remote base and upload one patchset")
	cmd.Flags().BoolVar(&modifySubmit, "submit", modifySubmit, "submit the changeset once required checks pass, and wait for it to land")
	cmd.Flags().BoolVar(&modifyNoVerify, "no-verify", modifyNoVerify, "skip local .gitslice/hooks.yaml hooks")
	cmd.Flags().BoolVar(&modifyLocalCI, "local-ci", modifyLocalCI, "run containerized CI checks locally (.gitslice/Dockerfile) and upload results + logs with the patchset")
	cmd.Flags().BoolVar(&modifyNoLocalCI, "no-local-ci", modifyNoLocalCI, "do not attach cached local container check results from gs ci")
	cmd.Flags().StringVar(&modifyWatchTimeout, "watch-timeout", modifyWatchTimeout, "with --submit, how long to wait for required checks and for the changeset to land")
	cmd.Flags().BoolVar(&modifyNoRestack, "no-update-dependents", modifyNoRestack, "do not update dependent changesets after modifying")
	cmd.Flags().BoolVar(&modifyAll, "all", modifyAll, "snapshot all current workspace edits")
	cmd.Flags().StringArrayVar(&modifyExclude, "exclude", nil, "exclude matching path or glob from the patchset (repeatable)")
	modifyConv.AddFlags(cmd)
	return cmd
}

func newTopLevelSubmitCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	submitStack := false
	submitStackAlias := false
	submitSubtree := ""
	submitNoWatch := false
	submitWaitAll := false
	submitWatchTimeout := "15m"
	var submitOverrideChecks []string
	submitOverrideReason := ""
	cmd := &cobra.Command{
		Use:   "submit [changeset]",
		Short: "Submit the active changeset or dependent changesets",
		Args:  clibase.MaxArgs(1, "gs submit [changeset] [--stack | --with-dependencies] [--subtree changeset] [--no-watch] [--wait-all] [--override-check <check>] [--override-reason <reason>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			watchTimeout, err := clibase.ParsePositiveDurationFlag("watch-timeout", submitWatchTimeout)
			if err != nil {
				return err
			}
			d := deps
			d.WaitAllChecks = submitWaitAll
			d.OverrideChecks = submitOverrideChecks
			d.OverrideReason = submitOverrideReason
			return RunStackSubmit(app, d, cmd.Context(), *opts, id, submitStack || submitStackAlias, submitSubtree, !submitNoWatch, watchTimeout)
		},
	}
	cmd.Flags().BoolVar(&submitStackAlias, "stack", submitStackAlias, "submit the entire stack together (alias for --with-dependencies)")
	cmd.Flags().BoolVar(&submitStack, "with-dependencies", submitStack, "submit dependent changesets together")
	cmd.Flags().StringVar(&submitSubtree, "subtree", submitSubtree, "submit one dependency subtree")
	cmd.Flags().BoolVar(&submitNoWatch, "no-watch", submitNoWatch, "return after submit is accepted without waiting for publish")
	cmd.Flags().BoolVar(&submitWaitAll, "wait-all", submitWaitAll, "wait for all in-flight required checks to finish before reporting failures")
	cmd.Flags().StringVar(&submitWatchTimeout, "watch-timeout", submitWatchTimeout, "maximum time to wait for required checks that have not reported, and for publish")
	cmd.Flags().StringArrayVar(&submitOverrideChecks, "override-check", nil, "account-admin override for a specific required check on this submit (repeatable)")
	cmd.Flags().StringVar(&submitOverrideReason, "override-reason", submitOverrideReason, "optional audit reason recorded with --override-check")
	return cmd
}

// Package changeset implements `gs cs` (`gs changeset`) and top-level
// `gs create`, `gs modify`, and `gs submit`.
package changeset

import (
	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
)

// NewCSCommand builds `gs cs` (`gs changeset`) and all of its subcommands.
func NewCSCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	csCmd := &cobra.Command{
		Use:     "cs",
		Aliases: []string{"changeset"},
		Short:   "Manage changesets: list, show, status, edit, collaborators, handoff, link, update, submit",
		RunE:    clibase.RequireSubcommand("cs"),
	}
	clibase.MarkSchemaGroup(csCmd)

	csCreateCmd := newCSCreateCommand(app, opts, deps)
	csCaptureCmd := newCSCaptureCommand(app, opts, deps)
	csUpdateCmd := newCSUpdateCommand(app, opts, deps)
	csSubmitCmd := newCSSubmitCommand(app, opts, deps)
	csStatusCmd := newCSStatusCommand(app, opts, deps)
	csShowCmd := newCSShowCommand(app, opts, deps)
	csLinkCmd := newCSLinkCommand(app, opts, deps)
	csExplainCmd := newCSExplainCommand(app, opts, deps)
	csVersionsCmd := newCSVersionsCommand(app, opts, deps)
	csDiffCmd := newCSDiffCommand(app, opts, deps)
	csApproveCmd := newCSApproveCommand(app, opts, deps)
	csChecksCmd := newCSChecksCommand(app, opts, deps)
	csCheckCmd := newCSCheckCommand(app, opts, deps)
	csAllowSecretsCmd := newCSAllowSecretsCommand(app, opts, deps)
	csApproveCICmd := newCSApproveCICommand(app, opts, deps)
	csAbandonCmd := newCSAbandonCommand(app, opts, deps)
	csListCmd := newCSListCommand(app, opts, deps)
	csEditCmd := newCSEditCommand(app, opts, deps)
	csApplyCmd := newCSApplyCommand(app, opts, deps)
	csAttachConvCmd := newCSAttachConversationCommand(app, opts, deps)
	csDetachConvCmd := newCSDetachConversationCommand(app, opts, deps)
	csReviewCmd := newCSReviewCommand(app, opts, deps)
	csCommentCmd := newCSCommentCommand(app, opts, deps)
	csThreadCmd := newCSThreadCommand(app, opts, deps)
	csReviewCtxCmd := newCSReviewContextCommand(app, opts, deps)
	csApplyReproCmd := newCSApplyReproCommand(app, opts, deps)
	csLoopCmd := newCSLoopCommand(app, opts, deps)

	clibase.MarkSchemaExcluded(csCreateCmd, csUpdateCmd, csSubmitCmd, csDiffCmd)
	csCmd.AddCommand(csEditCmd, csApplyCmd, csAttachConvCmd, csDetachConvCmd, collaboratorsCommand(app, opts, deps), handoffCommand(app, opts, deps))
	csCmd.AddCommand(csCreateCmd, csCaptureCmd, csUpdateCmd, csSubmitCmd, csStatusCmd, csShowCmd, csLinkCmd, csExplainCmd, csVersionsCmd, csDiffCmd, csApproveCmd, csChecksCmd, csCheckCmd, csAllowSecretsCmd, csApproveCICmd, csAbandonCmd, csListCmd)
	csCmd.AddCommand(csReviewCmd, csCommentCmd, csThreadCmd, csReviewCtxCmd, csApplyReproCmd, csLoopCmd)

	return csCmd
}

func newCSCreateCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	createTitle := "CLI changeset"
	createMessage := ""
	createDescription := ""
	createDescriptionFile := ""
	createAll := false
	createAllow := false
	createAllowConflictMarkers := false
	createExclude := []string(nil)
	createSubmit := false
	createWatchTimeout := "15m"
	csCreateEmpty := EmptyChangesetOptions{}
	csCreateReview := ReviewOptions{}
	csCreateConv := ConversationAttachOptions{}
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a changeset from workspace edits",
		Args:  clibase.NoArgs("gs cs create [-m|--title title] [--description text] [--all] [--allow] [--exclude glob]... [--submit] [--if-changed | --allow-empty] [--yes]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			_ = createAll
			if err := csCreateConv.Validate(); err != nil {
				return err
			}
			title, err := clibase.ReconcileTitleMessageFlags(cmd, "message", createMessage, "title", createTitle)
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("message") && !cmd.Flags().Changed("title") {
				title = createMessage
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
			d.AllowSecrets = createAllow
			d.AllowConflictMarkers = createAllowConflictMarkers
			d.Conversation = csCreateConv
			return RunChangesetCreateWithOptions(app, d, cmd.Context(), *opts, title, description, submit, csCreateEmpty, csCreateReview)
		},
	}
	cmd.Flags().StringVar(&createTitle, "title", createTitle, "changeset title")
	cmd.Flags().StringVarP(&createMessage, "message", "m", createMessage, "changeset title (alias for --title)")
	cmd.Flags().StringVarP(&createDescription, "description", "d", createDescription, "changeset description (Markdown)")
	cmd.Flags().StringVar(&createDescriptionFile, "description-file", createDescriptionFile, "read the description from a file, or standard input with -")
	cmd.Flags().BoolVar(&createAll, "all", createAll, "snapshot all current workspace edits")
	cmd.Flags().BoolVar(&createAllow, "allow", createAllow, "allow CI secrets for the created patchset (requires account-admin permission)")
	cmd.Flags().BoolVar(&createAllowConflictMarkers, "allow-conflict-markers", createAllowConflictMarkers, "allow uploading files containing merge conflict markers")
	cmd.Flags().StringArrayVar(&createExclude, "exclude", nil, "exclude matching path or glob from the changeset (repeatable)")
	cmd.Flags().BoolVar(&createSubmit, "submit", createSubmit, "submit the changeset once required checks pass, and wait for it to land")
	cmd.Flags().StringVar(&createWatchTimeout, "watch-timeout", createWatchTimeout, "with --submit, how long to wait for required checks and for the changeset to land")
	csCreateEmpty.AddFlags(cmd)
	csCreateReview.AddFlags(cmd)
	csCreateConv.AddFlags(cmd)
	return cmd
}

func newCSCaptureCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	captureTitle := "agent changeset"
	captureNoChecks := false
	cmd := &cobra.Command{
		Use:    "capture",
		Short:  "Capture current workspace edits as a patchset (create or update)",
		Hidden: true,
		Args:   clibase.NoArgs("gs cs capture [--title title]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunChangesetCapture(app, deps, cmd.Context(), *opts, captureTitle, captureNoChecks)
		},
	}
	cmd.Flags().StringVar(&captureTitle, "title", captureTitle, "changeset title used when creating")
	cmd.Flags().BoolVar(&captureNoChecks, "no-checks", captureNoChecks, "skip capture-time checks")
	return cmd
}

func newCSUpdateCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	csUpdateAll := false
	csUpdateAllow := false
	csUpdateAllowConflictMarkers := false
	csUpdateExclude := []string(nil)
	csUpdateConv := ConversationAttachOptions{}
	cmd := &cobra.Command{
		Use:   "update [changeset]",
		Short: "Create a new patchset for the current changeset",
		Args:  clibase.MaxArgs(1, "gs cs update [changeset] [--all] [--allow] [--exclude glob]..."),
		RunE: func(cmd *cobra.Command, args []string) error {
			_ = csUpdateAll
			if err := csUpdateConv.Validate(); err != nil {
				return err
			}
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			d, err := deps.withExcludePatterns(csUpdateExclude)
			if err != nil {
				return err
			}
			d.AllowSecrets = csUpdateAllow
			d.AllowConflictMarkers = csUpdateAllowConflictMarkers
			d.Conversation = csUpdateConv
			return RunChangesetUpdateTarget(app, d, cmd.Context(), *opts, id)
		},
	}
	cmd.Flags().BoolVar(&csUpdateAll, "all", csUpdateAll, "snapshot all current workspace edits")
	cmd.Flags().BoolVar(&csUpdateAllow, "allow", csUpdateAllow, "allow CI secrets for the updated patchset (requires account-admin permission)")
	cmd.Flags().BoolVar(&csUpdateAllowConflictMarkers, "allow-conflict-markers", csUpdateAllowConflictMarkers, "allow uploading files containing merge conflict markers")
	cmd.Flags().StringArrayVar(&csUpdateExclude, "exclude", nil, "exclude matching path or glob from the patchset (repeatable)")
	csUpdateConv.AddFlags(cmd)
	return cmd
}

func newCSSubmitCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	csSubmitNoWatch := false
	csSubmitWaitAll := false
	csSubmitWatchTimeout := "15m"
	var csSubmitOverrideChecks []string
	csSubmitOverrideReason := ""
	cmd := &cobra.Command{
		Use:   "submit [changeset]",
		Short: "Submit the current changeset",
		Args:  clibase.MaxArgs(1, "gs cs submit [changeset] [--no-watch] [--wait-all] [--watch-timeout 15m] [--override-check <check>] [--override-reason <reason>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			watchTimeout, err := clibase.ParsePositiveDurationFlag("watch-timeout", csSubmitWatchTimeout)
			if err != nil {
				return err
			}
			d := deps
			d.WaitAllChecks = csSubmitWaitAll
			d.OverrideChecks = csSubmitOverrideChecks
			d.OverrideReason = csSubmitOverrideReason
			return RunChangesetSubmit(app, d, cmd.Context(), *opts, id, !csSubmitNoWatch, watchTimeout)
		},
	}
	cmd.Flags().BoolVar(&csSubmitNoWatch, "no-watch", csSubmitNoWatch, "return after submit is accepted without waiting for publish")
	cmd.Flags().BoolVar(&csSubmitWaitAll, "wait-all", csSubmitWaitAll, "wait for all in-flight required checks to finish before reporting failures")
	cmd.Flags().StringVar(&csSubmitWatchTimeout, "watch-timeout", csSubmitWatchTimeout, "maximum time to wait for required checks that have not reported, and for publish")
	cmd.Flags().StringArrayVar(&csSubmitOverrideChecks, "override-check", nil, "account-admin override for a specific required check on this submit (repeatable)")
	cmd.Flags().StringVar(&csSubmitOverrideReason, "override-reason", csSubmitOverrideReason, "optional audit reason recorded with --override-check")
	return cmd
}

func newCSStatusCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	csStatusWatch := false
	csStatusWatchTimeout := "5m"
	cmd := &cobra.Command{
		Use:   "status [changeset]",
		Short: "Show the current changeset status",
		Args:  clibase.MaxArgs(1, "gs cs status [changeset] [--watch] [--watch-timeout 5m] [--format text|json] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			watchTimeout, err := clibase.ParsePositiveDurationFlag("watch-timeout", csStatusWatchTimeout)
			if err != nil {
				return err
			}
			return RunChangesetStatus(app, deps, cmd.Context(), *opts, id, csStatusWatch, watchTimeout)
		},
	}
	cmd.Flags().BoolVar(&csStatusWatch, "watch", csStatusWatch, "wait until the changeset reaches a terminal submitted state")
	cmd.Flags().StringVar(&csStatusWatchTimeout, "watch-timeout", csStatusWatchTimeout, "maximum time to wait for status changes")
	return cmd
}

func newCSShowCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	csShowBrief := false
	csShowNoEdits := false
	csShowNameOnly := false
	csShowStat := false
	csShowPatch := false
	csShowContext := 0
	cmd := &cobra.Command{
		Use:   "show [changeset]",
		Short: "Show changeset details",
		Args:  clibase.MaxArgs(1, "gs cs show [changeset] [--brief] [--no-edits] [--name-only] [--stat] [-p|--patch] [-U|--unified n]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			diffCtx := clibase.DiffContextFromFlag(cmd, csShowContext)
			if csShowNameOnly || csShowStat || csShowPatch || diffCtx.Set {
				return RunChangesetDiff(app, deps, cmd.Context(), *opts, id, "", "", "", nil, csShowNameOnly, csShowStat, diffCtx)
			}
			return RunChangesetShowWithFlags(app, deps, cmd.Context(), *opts, id, ShowFlags{
				Brief:   csShowBrief,
				NoEdits: csShowNoEdits,
			})
		},
	}
	cmd.Flags().BoolVar(&csShowBrief, "brief", csShowBrief, "show a compact summary (with --json, omits patchsets[].file_edits, coverage, path_bases, read_set, and write_set)")
	cmd.Flags().BoolVar(&csShowNoEdits, "no-edits", csShowNoEdits, "omit per-file edit listings (with --json, omits patchsets[].file_edits and coverage)")
	cmd.Flags().BoolVar(&csShowNameOnly, "name-only", csShowNameOnly, "show only changed path names")
	cmd.Flags().BoolVar(&csShowStat, "stat", csShowStat, "show a compact changed-path summary")
	cmd.Flags().BoolVarP(&csShowPatch, "patch", "p", csShowPatch, "show the changeset diff patch")
	clibase.AddDiffContextFlag(cmd, &csShowContext)
	return cmd
}

func newCSLinkCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	return &cobra.Command{
		Use:   "link [changeset]",
		Short: "Print a changeset's web link, checked to exist (default: the workspace's changeset)",
		Args:  clibase.MaxArgs(1, "gs cs link [changeset]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunChangesetLink(app, deps, cmd.Context(), *opts, id)
		},
	}
}

func newCSExplainCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	explainImpact := false
	explainNoConflicts := false
	explainPreviews := false
	cmd := &cobra.Command{
		Use:   "explain [changeset]",
		Short: "Explain changeset validation inputs and optional semantic impact",
		Args:  clibase.MaxArgs(1, "gs cs explain [changeset] [--impact] [--no-conflicts] [--previews]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunChangesetExplainWithOptions(app, deps, cmd.Context(), *opts, id, ExplainOptions{
				Impact:          explainImpact,
				IncludeConflict: !explainNoConflicts,
				IncludePreviews: explainPreviews,
			})
		},
	}
	cmd.Flags().BoolVar(&explainImpact, "impact", false, "include language-agnostic semantic impact analysis (changed symbols, callers, downstream dirs, and peer conflicts)")
	cmd.Flags().BoolVar(&explainNoConflicts, "no-conflicts", false, "with --impact, skip peer open-changeset conflict overlap scan")
	cmd.Flags().BoolVar(&explainPreviews, "previews", false, "with --impact, hydrate single-line source previews for reference locations")
	return cmd
}

func newCSVersionsCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	return &cobra.Command{
		Use:     "versions [changeset]",
		Aliases: []string{"patchsets"},
		Short:   "List patchsets for a changeset",
		Args:    clibase.MaxArgs(1, "gs cs versions [changeset]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunChangesetVersions(app, deps, cmd.Context(), *opts, id)
		},
	}
}

func newCSDiffCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	csDiffPatchset := ""
	csDiffFrom := ""
	csDiffTo := ""
	csDiffContext := 0
	csDiffNameOnly := false
	csDiffStat := false
	cmd := &cobra.Command{
		Use:   "diff [changeset]",
		Short: "Show a server-side changeset diff",
		Args:  clibase.MaxArgs(1, "gs cs diff [changeset] [--patchset n|id] [--from n|id --to n|id]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunChangesetDiff(app, deps, cmd.Context(), *opts, id, csDiffPatchset, csDiffFrom, csDiffTo, nil, csDiffNameOnly, csDiffStat, clibase.DiffContextFromFlag(cmd, csDiffContext))
		},
	}
	cmd.Flags().StringVar(&csDiffPatchset, "patchset", csDiffPatchset, "patchset number or id to diff against its base")
	cmd.Flags().StringVar(&csDiffFrom, "from", csDiffFrom, "patchset number or id to diff from")
	cmd.Flags().StringVar(&csDiffTo, "to", csDiffTo, "patchset number or id to diff to")
	cmd.Flags().BoolVar(&csDiffNameOnly, "name-only", csDiffNameOnly, "show only changed path names")
	cmd.Flags().BoolVar(&csDiffStat, "stat", csDiffStat, "show a compact changed-path summary")
	clibase.AddDiffContextFlag(cmd, &csDiffContext)
	return cmd
}

func newCSApproveCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	return &cobra.Command{
		Use:   "approve <changeset>",
		Short: "Approve the current patchset of a changeset",
		Args:  clibase.ExactArgs(1, "gs cs approve <changeset>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunChangesetApprove(app, deps, cmd.Context(), *opts, args[0])
		},
	}
}

func newCSCheckCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	csCheckChangeset := ""
	csCheckPatchset := ""
	csCheckStatus := ""
	csCheckSummary := ""
	csCheckDetailsURL := ""
	csCheckOverride := false
	csCheckReason := ""
	cmd := &cobra.Command{
		Use:   "check [changeset] <check-key>",
		Short: "Report an external check result or admin override on a changeset",
		Args:  clibase.RangeArgs(1, 2, "gs cs check [changeset] <check-key> --status passed|failed|skipped|running [--summary <text>] [--details-url <url>] [--override --reason <text>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			requestedID := csCheckChangeset
			var checkKey string
			if len(args) == 1 {
				checkKey = args[0]
			} else {
				if requestedID != "" {
					return clibase.UserError("invalid_args", "pass changeset either as positional argument or --changeset, not both", "")
				}
				requestedID = args[0]
				checkKey = args[1]
			}
			d := deps
			d.CheckAdminOverride = csCheckOverride
			d.CheckOverrideReason = csCheckReason
			return RunChangesetCheckWithDetails(app, d, cmd.Context(), *opts, requestedID, csCheckPatchset, checkKey, csCheckStatus, csCheckSummary, csCheckDetailsURL)
		},
	}
	cmd.Flags().StringVar(&csCheckChangeset, "changeset", "", "target changeset ID or handle (defaults to active workspace changeset)")
	cmd.Flags().StringVar(&csCheckPatchset, "patchset", "", "target patchset ID (defaults to current patchset)")
	cmd.Flags().StringVar(&csCheckStatus, "status", csCheckStatus, "check status: passed, failed, skipped, or running (pass/fail aliases accepted)")
	cmd.Flags().StringVar(&csCheckSummary, "summary", "", "short human-readable summary for the check evidence")
	cmd.Flags().StringVar(&csCheckDetailsURL, "details-url", "", "optional URL with full external check details")
	cmd.Flags().BoolVar(&csCheckOverride, "override", csCheckOverride, "account-admin override for a required check on the current patchset")
	cmd.Flags().StringVar(&csCheckReason, "reason", csCheckReason, "optional audit reason recorded with --override")
	return cmd
}

func newCSAbandonCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	csAbandonReason := ""
	cmd := &cobra.Command{
		Use:   "abandon [changeset]",
		Short: "Abandon a changeset",
		Args:  clibase.MaxArgs(1, "gs cs abandon [changeset]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunChangesetAbandon(app, deps, cmd.Context(), *opts, id, csAbandonReason)
		},
	}
	cmd.Flags().StringVar(&csAbandonReason, "reason", csAbandonReason, "abandon reason")
	return cmd
}

func newCSListCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	csListSlice := ""
	csListStatus := ""
	csListLimit := 20
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List changesets for a slice",
		Args:  clibase.NoArgs("gs cs list [--slice slice|account/slice] [--status all|draft|pending_publish|submitted|abandoned]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunChangesetList(app, deps, cmd.Context(), *opts, csListSlice, csListStatus, csListLimit)
		},
	}
	cmd.Flags().StringVar(&csListSlice, "slice", csListSlice, "authoring slice, defaults to current workspace slice")
	cmd.Flags().StringVar(&csListStatus, "status", csListStatus, "status filter (all, draft, pending_publish, submitted, abandoned; default: all)")
	cmd.Flags().IntVarP(&csListLimit, "limit", "n", csListLimit, "maximum changesets to list")
	return cmd
}

func newCSEditCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	editTitle, editMessage, editDescription, editDescriptionFile := "", "", "", ""
	cmd := &cobra.Command{
		Use:   "edit [changeset]",
		Short: "Change an open changeset's title or description",
		Long: "Change the title (one line, like a commit subject) or the description (Markdown) of an open changeset: " +
			"the workspace's current one, or the one named. Together they are the message of the commit it lands as, " +
			"so they cannot be changed once it is submitted. Pass --description-file - to read the description from standard input.",
		Args: clibase.MaxArgs(1, "gs cs edit [changeset] [-m|--title title] [--description text | --description-file file]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			resolvedTitle, err := clibase.ReconcileTitleMessageFlags(cmd, "message", editMessage, "title", editTitle)
			if err != nil {
				return err
			}
			titleChanged := cmd.Flags().Changed("title") || cmd.Flags().Changed("message")
			text, err := ChangesetDescriptionFlag(app.Stdin(), editDescription, editDescriptionFile)
			if err != nil {
				return err
			}
			descriptionSet := cmd.Flags().Changed("description") || cmd.Flags().Changed("description-file")
			return RunChangesetEdit(app, deps, cmd.Context(), *opts, id, OptionalString(titleChanged, resolvedTitle), OptionalString(descriptionSet, text))
		},
	}
	cmd.Flags().StringVar(&editTitle, "title", "", "the new title")
	cmd.Flags().StringVarP(&editMessage, "message", "m", "", "alias for --title")
	cmd.Flags().StringVar(&editDescription, "description", "", "the new description; --description '' clears it")
	cmd.Flags().StringVar(&editDescriptionFile, "description-file", "", "read the new description from a file, or standard input with -")
	return cmd
}

func newCSAttachConversationCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	attachConvPatchset := ""
	attachConvHarness := ""
	attachConvTranscript := ""
	attachConvMode := ""
	attachConvFromCursor := ""
	attachConvFromStdin := false
	attachConvDryRun := false
	attachConvIfMissing := false
	cmd := &cobra.Command{
		Use:     "attach-conversation [changeset]",
		Aliases: []string{"attach-conv"},
		Short:   "Attach the scoped coding-agent conversation slice to a patchset",
		Long: "Extract strictly the turns of your coding-agent session (Claude Code, Codex CLI, Cursor, OpenCode, or Antigravity) " +
			"that generated the target changeset patchset, scrub common credentials, and attach them with harness/version and per-reply model metadata. " +
			"In headless/remote environments without on-disk transcripts, pass --from-stdin to pipe JSON, JSONL, or Markdown directly.",
		Args: clibase.MaxArgs(1, "gs cs attach-conversation [changeset] [--patchset n|id] [--harness claude|codex|cursor|opencode|agy] [--transcript path | --from-stdin] [--mode messages|full] [--from-cursor id] [--dry-run]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunAttachConversation(app, deps, cmd.Context(), *opts, id, attachConvPatchset, attachConvHarness, attachConvTranscript, attachConvMode, attachConvFromCursor, attachConvFromStdin, attachConvDryRun, attachConvIfMissing)
		},
	}
	cmd.Flags().StringVar(&attachConvPatchset, "patchset", "", "target patchset number or id (defaults to current patchset)")
	cmd.Flags().StringVar(&attachConvHarness, "harness", "", "coding-agent harness: claude, codex, cursor, opencode, or agy (auto-detected if omitted)")
	cmd.Flags().StringVar(&attachConvTranscript, "transcript", "", "explicit path to session transcript file or OpenCode storage directory")
	cmd.Flags().StringVar(&attachConvMode, "mode", "", "capture verbosity: messages (default) or full")
	cmd.Flags().StringVar(&attachConvFromCursor, "from-cursor", "", "explicit starting event ID inside the session transcript")
	cmd.Flags().BoolVar(&attachConvFromStdin, "from-stdin", false, "read conversation turns (JSON, JSONL, or plain text/Markdown) from standard input")
	cmd.Flags().BoolVar(&attachConvDryRun, "dry-run", false, "preview the extracted conversation slice without uploading or advancing the workspace cursor")
	cmd.Flags().BoolVar(&attachConvIfMissing, "if-missing", false, "skip attachment if the target patchset already has an attached conversation")
	clibase.WithSchemaOutput[AttachConversationOutput](cmd)
	return cmd
}

func newCSDetachConversationCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	detachConvPatchset := ""
	cmd := &cobra.Command{
		Use:     "detach-conversation [changeset]",
		Aliases: []string{"detach-conv"},
		Short:   "Remove an attached coding-agent conversation from a patchset",
		Args:    clibase.MaxArgs(1, "gs cs detach-conversation [changeset] [--patchset n|id]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunDetachConversation(app, deps, cmd.Context(), *opts, id, detachConvPatchset)
		},
	}
	cmd.Flags().StringVar(&detachConvPatchset, "patchset", "", "target patchset number or id (defaults to current patchset)")
	clibase.WithSchemaOutput[DetachConversationOutput](cmd)
	return cmd
}

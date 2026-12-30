package changeset

import (
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
)

// NewTopLevelCommands builds the top-level changeset commands: public `gs push`
// and `gs land`, plus hidden compatibility aliases `gs create`, `gs modify`,
// and `gs submit`.
func NewTopLevelCommands(app clibase.App, opts *clibase.Options, deps Deps) []*cobra.Command {
	return []*cobra.Command{
		NewTopLevelPushCommand(app, opts, deps),
		NewTopLevelLandCommand(app, opts, deps),
		newTopLevelCreateCommand(app, opts, deps),
		newTopLevelModifyCommand(app, opts, deps),
		newTopLevelSubmitCommand(app, opts, deps),
	}
}

// NewTopLevelPushCommand builds top-level `gs push`.
func NewTopLevelPushCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	pushMessage := ""
	pushTitle := ""
	pushDescription := ""
	pushDescriptionFile := ""
	pushNew := false
	pushParent := ""
	pushRoot := false
	pushSibling := false
	pushAll := false
	pushAllow := false
	pushAllowConflictMarkers := false
	pushExclude := []string(nil)
	pushSync := false
	pushNoRestack := false
	pushLand := false
	pushSubmit := false
	pushWait := false
	pushNoWatch := false
	pushAutoMerge := true
	pushSemanticWarnings := false
	pushNoVerify := false
	pushLocalCI := false
	pushNoLocalCI := false
	pushWatchTimeout := "15m"
	var pushOverrideChecks []string
	pushOverrideReason := ""
	pushEmpty := EmptyChangesetOptions{}
	pushReview := ReviewOptions{}
	pushConv := ConversationAttachOptions{}
	cmd := &cobra.Command{
		Use:   "push",
		Short: "Create a changeset or push a new revision to the active changeset",
		Long: "Push workspace edits to Gitslice. If no changeset is active in the workspace, gs push creates one; " +
			"if an open changeset is already active, gs push uploads a new revision (v2, v3, ...) onto it. " +
			"Pass --new to start a new stacked child changeset on top of the active one, or --land to enqueue it " +
			"in the land queue right after pushing (returns immediately by default; pass --wait or --watch-timeout to block with live check progress).",
		Args: clibase.NoArgs("gs push [-m title] [--description text] [--new] [--land | --submit] [--wait | --no-watch] [--watch-timeout 15m] [--all] [--allow] [--exclude glob]... [--if-changed | --allow-empty] [--yes]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := pushConv.Validate(); err != nil {
				return err
			}
			msg, err := clibase.ReconcileTitleMessageFlags(cmd, "message", pushMessage, "title", pushTitle)
			if err != nil {
				return err
			}
			description, err := ChangesetDescriptionFlag(app.Stdin(), pushDescription, pushDescriptionFile)
			if err != nil {
				return err
			}
			descriptionSet := cmd.Flags().Changed("description") || cmd.Flags().Changed("description-file")
			landEnabled := pushLand || pushSubmit
			watchTimeoutChanged := cmd.Flags().Changed("watch-timeout")
			effectiveWait, err := ResolveLandWatchFlags(pushWait, pushNoWatch, watchTimeoutChanged)
			if err != nil {
				return err
			}
			var watchTimeout time.Duration
			if landEnabled || watchTimeoutChanged {
				watchTimeout, err = clibase.ParsePositiveDurationFlag("watch-timeout", pushWatchTimeout)
				if err != nil {
					return err
				}
			}
			d, err := deps.withExcludePatterns(pushExclude)
			if err != nil {
				return err
			}
			d.AllowSecrets = pushAllow
			d.AllowConflictMarkers = pushAllowConflictMarkers
			d.LocalCI = pushLocalCI
			d.NoLocalCI = pushNoLocalCI
			d.SkipLocalCIByDefault = landEnabled
			d.Conversation = pushConv
			d.OverrideChecks = pushOverrideChecks
			d.OverrideReason = pushOverrideReason
			return RunPush(app, d, cmd.Context(), *opts, PushOptions{
				Message:              msg,
				Description:          description,
				DescriptionSet:       descriptionSet,
				New:                  pushNew,
				Parent:               pushParent,
				Root:                 pushRoot,
				Sibling:              pushSibling,
				All:                  pushAll,
				AllowSecrets:         pushAllow,
				AllowConflictMarkers: pushAllowConflictMarkers,
				Sync:                 pushSync,
				NoRestack:            pushNoRestack,
				NoVerify:             pushNoVerify,
				Land:                 landEnabled,
				Wait:                 effectiveWait,
				NoWatch:              pushNoWatch,
				WatchTimeout:         watchTimeout,
				AutoMerge:            pushAutoMerge,
				SemanticWarnings:     pushSemanticWarnings,
				Empty:                pushEmpty,
				Review:               pushReview,
			})
		},
	}
	cmd.Flags().StringVarP(&pushMessage, "message", "m", pushMessage, "changeset title (or new title when updating the active changeset)")
	cmd.Flags().StringVar(&pushTitle, "title", pushTitle, "alias for --message")
	cmd.Flags().StringVarP(&pushDescription, "description", "d", pushDescription, "changeset description (Markdown)")
	cmd.Flags().StringVar(&pushDescriptionFile, "description-file", pushDescriptionFile, "read the description from a file, or from standard input with -")
	cmd.Flags().BoolVar(&pushNew, "new", pushNew, "create a new stacked child changeset instead of updating the active one")
	cmd.Flags().StringVar(&pushParent, "base", pushParent, "base changeset id or handle (creates a new changeset stacked on it)")
	cmd.Flags().BoolVar(&pushRoot, "root", pushRoot, "start a new dependency tree instead of stacking on the active changeset")
	cmd.Flags().BoolVar(&pushSibling, "sibling", pushSibling, "create a sibling of the active changeset")
	cmd.Flags().BoolVar(&pushAll, "all", pushAll, "snapshot all current workspace edits")
	cmd.Flags().BoolVar(&pushAllow, "allow", pushAllow, "allow CI secrets for the pushed patchset (requires account-admin permission)")
	cmd.Flags().BoolVar(&pushAllowConflictMarkers, "allow-conflict-markers", pushAllowConflictMarkers, "allow uploading files containing merge conflict markers")
	cmd.Flags().StringArrayVar(&pushExclude, "exclude", nil, "exclude matching path or glob (repeatable)")
	cmd.Flags().BoolVar(&pushSync, "sync", pushSync, "when updating, sync workspace onto the latest remote base and upload one revision")
	cmd.Flags().BoolVar(&pushNoRestack, "no-update-dependents", pushNoRestack, "when updating, do not restack dependent changesets")
	cmd.Flags().BoolVar(&pushLand, "land", pushLand, "enqueue the changeset in the land queue after pushing")
	cmd.Flags().BoolVar(&pushSubmit, "submit", pushSubmit, "alias for --land")
	cmd.Flags().BoolVar(&pushWait, "wait", pushWait, "with --land, block with live check progress until landed or evicted")
	cmd.Flags().BoolVar(&pushNoWatch, "no-watch", pushNoWatch, "with --land, return immediately after enqueueing without waiting")
	cmd.Flags().BoolVar(&pushAutoMerge, "auto-merge", pushAutoMerge, "with --land, allow automatic merge/rebase onto the latest base if stale")
	cmd.Flags().BoolVar(&pushSemanticWarnings, "semantic-warnings", pushSemanticWarnings, "check open draft changesets in the slice for advisory semantic reference overlaps after pushing")
	cmd.Flags().StringVar(&pushWatchTimeout, "watch-timeout", pushWatchTimeout, "with --land, maximum time to wait for checks and landing (implies --wait unless --no-watch is set)")
	cmd.Flags().BoolVar(&pushNoVerify, "no-verify", pushNoVerify, "skip local .gitslice/config.yaml hooks")
	cmd.Flags().BoolVar(&pushLocalCI, "local-ci", pushLocalCI, "run containerized CI checks locally (.gitslice/Dockerfile) and upload results + logs")
	cmd.Flags().BoolVar(&pushNoLocalCI, "no-local-ci", pushNoLocalCI, "do not attach cached local container check results from gs ci")
	cmd.Flags().StringArrayVar(&pushOverrideChecks, "override-check", nil, "with --land, account-admin override for a specific required check (repeatable)")
	cmd.Flags().StringVar(&pushOverrideReason, "override-reason", pushOverrideReason, "with --land, optional audit reason recorded with --override-check")
	pushEmpty.AddFlags(cmd)
	pushReview.AddFlags(cmd)
	pushConv.AddFlags(cmd)
	return cmd
}

// NewTopLevelLandCommand builds top-level queue-first `gs land`.
func NewTopLevelLandCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	landNoPush := false
	landMessage := ""
	landWait := false
	landNoWatch := false
	landWatchTimeout := "15m"
	landStatus := false
	landList := false
	landIncludeTerminal := false
	landSlice := ""
	landCancel := false
	landAutoMerge := true
	landWaitAll := false
	landRetryFailed := false
	landAllow := false
	var landOverrideChecks []string
	landOverrideReason := ""
	cmd := &cobra.Command{
		Use:   "land [changeset]",
		Short: "Enqueue a changeset to auto-merge once checks and approvals pass",
		Long: "Push any dirty local edits (unless --no-push) and enqueue the changeset in the server land queue " +
			"so it auto-merges as soon as required checks and approvals turn green.\n\n" +
			"By default (or with --no-watch), gs land enqueues and returns immediately. " +
			"Pass --wait or an explicit --watch-timeout (for example --watch-timeout 25m) to block with live check " +
			"progress until the changeset reaches a terminal state (landed or evicted). " +
			"Pass --retry-failed to rerun failed checks on the current patchset before enqueueing. " +
			"Use --status to inspect queue state, --list to inspect the slice's land queue, or --cancel to dequeue.",
		Args: clibase.MaxArgs(1, "gs land [changeset] [--no-push] [-m title] [--allow] [--retry-failed] [--wait | --no-watch] [--watch-timeout 15m] [--status | --list | --cancel] [--auto-merge] [--override-check <check>] [--override-reason <reason>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			effectiveWait, err := ResolveLandWatchFlags(landWait, landNoWatch, cmd.Flags().Changed("watch-timeout"))
			if err != nil {
				return err
			}
			watchTimeout, err := clibase.ParsePositiveDurationFlag("watch-timeout", landWatchTimeout)
			if err != nil {
				return err
			}
			d := deps
			d.AllowSecrets = landAllow
			d.WaitAllChecks = landWaitAll
			d.OverrideChecks = landOverrideChecks
			d.OverrideReason = landOverrideReason
			return RunLand(app, d, cmd.Context(), *opts, id, LandOptions{
				NoPush:          landNoPush,
				Message:         landMessage,
				Wait:            effectiveWait,
				NoWatch:         landNoWatch,
				WatchTimeout:    watchTimeout,
				Status:          landStatus,
				List:            landList,
				IncludeTerminal: landIncludeTerminal,
				Slice:           landSlice,
				Cancel:          landCancel,
				AutoMerge:       landAutoMerge,
				WaitForChecks:   true,
				RetryFailed:     landRetryFailed,
				AllowSecrets:    landAllow,
			})
		},
	}
	cmd.Flags().BoolVar(&landNoPush, "no-push", landNoPush, "do not push dirty local workspace edits before enqueueing")
	cmd.Flags().StringVarP(&landMessage, "message", "m", landMessage, "title to use if auto-push creates a new changeset")
	cmd.Flags().BoolVar(&landWait, "wait", landWait, "block with live check progress until the land queue entry reaches a terminal state (landed or evicted)")
	cmd.Flags().BoolVar(&landNoWatch, "no-watch", landNoWatch, "return immediately after enqueueing without waiting (default fast enqueue)")
	cmd.Flags().StringVar(&landWatchTimeout, "watch-timeout", landWatchTimeout, "maximum time to wait for checks and landing (implies --wait unless --no-watch is set)")
	cmd.Flags().BoolVar(&landRetryFailed, "retry-failed", landRetryFailed, "rerun failed checks on the current patchset before enqueueing to land")
	cmd.Flags().BoolVar(&landAllow, "allow", landAllow, "allow CI secrets for the current patchset before enqueueing (requires account-admin permission)")
	cmd.Flags().BoolVar(&landStatus, "status", landStatus, "show current land queue status for the changeset")
	cmd.Flags().BoolVar(&landList, "list", landList, "list entries in the slice's land queue")
	cmd.Flags().BoolVar(&landIncludeTerminal, "include-terminal", landIncludeTerminal, "with --list, include landed/evicted/errored/canceled entries")
	cmd.Flags().StringVar(&landSlice, "slice", landSlice, "with --list, slice to inspect (account/slice, defaults to workspace slice)")
	cmd.Flags().BoolVar(&landCancel, "cancel", landCancel, "cancel a queued land request for the changeset")
	cmd.Flags().BoolVar(&landAutoMerge, "auto-merge", landAutoMerge, "allow automatic merge/rebase onto the latest base if stale")
	cmd.Flags().BoolVar(&landWaitAll, "wait-all", landWaitAll, "wait for all in-flight required checks when falling back to direct submit")
	cmd.Flags().StringArrayVar(&landOverrideChecks, "override-check", nil, "account-admin override for a specific required check on this land (repeatable)")
	cmd.Flags().StringVar(&landOverrideReason, "override-reason", landOverrideReason, "optional audit reason recorded with --override-check")
	return cmd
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
	createAllow := false
	createAllowConflictMarkers := false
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
		Use:    "create",
		Short:  "Create a changeset from workspace edits (alias for gs push --new)",
		Hidden: true,
		Long: "Create a changeset from workspace edits. With --submit, also submit it: gs create waits for " +
			"required checks that have no result yet (up to --watch-timeout), submits, and waits for it to land. " +
			"A file's path in the changeset is its path in the workspace; no flag re-bases paths. When files would be " +
			"added to a directory that is new, gs create lists those directories first, and asks before adding " +
			"100 or more files to one (--yes skips the question); it refuses when files would repeat the slice's own path.",
		Args: clibase.NoArgs("gs create --message title [--description text] [--all] [--allow] [--exclude glob]... [--local-ci | --no-local-ci] [--submit] [--no-verify] [--if-changed | --allow-empty] [--base changeset] [--sibling] [--root] [--yes]"),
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
			d.AllowSecrets = createAllow
			d.AllowConflictMarkers = createAllowConflictMarkers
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
	cmd.Flags().BoolVar(&createAllow, "allow", createAllow, "allow CI secrets for the created patchset (requires account-admin permission)")
	cmd.Flags().BoolVar(&createAllowConflictMarkers, "allow-conflict-markers", createAllowConflictMarkers, "allow uploading files containing merge conflict markers")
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
	modifyAllow := false
	modifyAllowConflictMarkers := false
	modifyExclude := []string(nil)
	modifySync := false
	modifySubmit := false
	modifyNoVerify := false
	modifyLocalCI := false
	modifyNoLocalCI := false
	modifyWatchTimeout := "15m"
	modifyConv := ConversationAttachOptions{}
	cmd := &cobra.Command{
		Use:    "modify",
		Short:  "Create a new revision for the active changeset (alias for gs push)",
		Hidden: true,
		Long: "Create a new revision for the active changeset from workspace edits. With --sync, sync onto the latest remote base and upload one revision in a single step. With --submit, also submit it: " +
			"gs modify waits for required checks that have no result yet (up to --watch-timeout), submits, and waits for it to land.",
		Args: clibase.NoArgs("gs modify [--all] [--allow] [--exclude glob]... [-m title] [--local-ci | --no-local-ci] [--sync] [--no-update-dependents] [--no-verify] [--submit] [--watch-timeout 15m]"),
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
			d.AllowSecrets = modifyAllow
			d.AllowConflictMarkers = modifyAllowConflictMarkers
			d.LocalCI = modifyLocalCI
			d.NoLocalCI = modifyNoLocalCI
			d.SkipLocalCIByDefault = modifySubmit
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
	cmd.Flags().StringVarP(&modifyMessage, "message", "m", modifyMessage, "replace the changeset title (omit to keep the existing title)")
	cmd.Flags().StringVar(&modifyTitle, "title", modifyTitle, "alias for --message")
	cmd.Flags().BoolVar(&modifySync, "sync", modifySync, "sync workspace onto the latest remote base and upload one patchset")
	cmd.Flags().BoolVar(&modifySubmit, "submit", modifySubmit, "submit the changeset once required checks pass, and wait for it to land")
	cmd.Flags().BoolVar(&modifyNoVerify, "no-verify", modifyNoVerify, "skip local .gitslice/hooks.yaml hooks")
	cmd.Flags().BoolVar(&modifyLocalCI, "local-ci", modifyLocalCI, "run containerized CI checks locally (.gitslice/Dockerfile) and upload results + logs with the patchset")
	cmd.Flags().BoolVar(&modifyNoLocalCI, "no-local-ci", modifyNoLocalCI, "do not attach cached local container check results from gs ci")
	cmd.Flags().StringVar(&modifyWatchTimeout, "watch-timeout", modifyWatchTimeout, "with --submit, how long to wait for required checks and for the changeset to land")
	cmd.Flags().BoolVar(&modifyNoRestack, "no-update-dependents", modifyNoRestack, "do not update dependent changesets after modifying")
	cmd.Flags().BoolVar(&modifyAll, "all", modifyAll, "snapshot all current workspace edits")
	cmd.Flags().BoolVar(&modifyAllow, "allow", modifyAllow, "allow CI secrets for the updated patchset (requires account-admin permission)")
	cmd.Flags().BoolVar(&modifyAllowConflictMarkers, "allow-conflict-markers", modifyAllowConflictMarkers, "allow uploading files containing merge conflict markers")
	cmd.Flags().StringArrayVar(&modifyExclude, "exclude", nil, "exclude matching path or glob from the patchset (repeatable)")
	modifyConv.AddFlags(cmd)
	return cmd
}

func newTopLevelSubmitCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	submitStack := false
	submitStackAlias := false
	submitSubtree := ""
	submitWait := false
	submitNoWatch := false
	submitWaitAll := false
	submitWatchTimeout := "15m"
	var submitOverrideChecks []string
	submitOverrideReason := ""
	cmd := &cobra.Command{
		Use:    "submit [changeset]",
		Short:  "Submit the active changeset or dependent changesets (compatibility alias; prefer gs land)",
		Hidden: true,
		Long: "Submit the active changeset or dependent changesets directly. Watches required checks and publish " +
			"by default (up to --watch-timeout); pass --no-watch to return after submit is accepted without waiting. " +
			"Prefer gs land (fast enqueue by default; pass --wait or --watch-timeout to block with live check progress).",
		Args: clibase.MaxArgs(1, "gs submit [changeset] [--stack | --with-dependencies] [--subtree changeset] [--wait | --no-watch] [--watch-timeout 15m] [--wait-all] [--override-check <check>] [--override-reason <reason>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			watch, err := ResolveSubmitWatchFlags(submitWait, submitNoWatch)
			if err != nil {
				return err
			}
			watchTimeout, err := clibase.ParsePositiveDurationFlag("watch-timeout", submitWatchTimeout)
			if err != nil {
				return err
			}
			d := deps
			d.WaitAllChecks = submitWaitAll
			d.OverrideChecks = submitOverrideChecks
			d.OverrideReason = submitOverrideReason
			return RunStackSubmit(app, d, cmd.Context(), *opts, id, submitStack || submitStackAlias, submitSubtree, watch, watchTimeout)
		},
	}
	cmd.Flags().BoolVar(&submitStackAlias, "stack", submitStackAlias, "submit the entire stack together (alias for --with-dependencies)")
	cmd.Flags().BoolVar(&submitStack, "with-dependencies", submitStack, "submit dependent changesets together")
	cmd.Flags().StringVar(&submitSubtree, "subtree", submitSubtree, "submit one dependency subtree")
	cmd.Flags().BoolVar(&submitWait, "wait", submitWait, "watch required checks and wait for publish (default on gs submit)")
	cmd.Flags().BoolVar(&submitNoWatch, "no-watch", submitNoWatch, "return after submit is accepted without waiting for publish")
	cmd.Flags().BoolVar(&submitWaitAll, "wait-all", submitWaitAll, "wait for all in-flight required checks to finish before reporting failures")
	cmd.Flags().StringVar(&submitWatchTimeout, "watch-timeout", submitWatchTimeout, "maximum time to wait for required checks that have not reported, and for publish")
	cmd.Flags().StringArrayVar(&submitOverrideChecks, "override-check", nil, "account-admin override for a specific required check on this submit (repeatable)")
	cmd.Flags().StringVar(&submitOverrideReason, "override-reason", submitOverrideReason, "optional audit reason recorded with --override-check")
	return cmd
}

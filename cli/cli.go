package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/cmd/account"
	"gitslice.io/gitslice/cli/internal/cmd/agent"
	"gitslice.io/gitslice/cli/internal/cmd/alias"
	"gitslice.io/gitslice/cli/internal/cmd/auth"
	"gitslice.io/gitslice/cli/internal/cmd/blame"
	"gitslice.io/gitslice/cli/internal/cmd/browse"
	buildcmd "gitslice.io/gitslice/cli/internal/cmd/build"
	"gitslice.io/gitslice/cli/internal/cmd/cache"
	"gitslice.io/gitslice/cli/internal/cmd/changeset"
	"gitslice.io/gitslice/cli/internal/cmd/claims"
	codeintelcmd "gitslice.io/gitslice/cli/internal/cmd/codeintel"
	"gitslice.io/gitslice/cli/internal/cmd/configcmd"
	"gitslice.io/gitslice/cli/internal/cmd/contextcmd"
	"gitslice.io/gitslice/cli/internal/cmd/doctor"
	"gitslice.io/gitslice/cli/internal/cmd/feedback"
	fscmd "gitslice.io/gitslice/cli/internal/cmd/fs"
	"gitslice.io/gitslice/cli/internal/cmd/group"
	"gitslice.io/gitslice/cli/internal/cmd/history"
	hookscmd "gitslice.io/gitslice/cli/internal/cmd/hooks"
	"gitslice.io/gitslice/cli/internal/cmd/importcmd"
	"gitslice.io/gitslice/cli/internal/cmd/issue"
	"gitslice.io/gitslice/cli/internal/cmd/mcp"
	mountcmd "gitslice.io/gitslice/cli/internal/cmd/mount"
	"gitslice.io/gitslice/cli/internal/cmd/policy"
	"gitslice.io/gitslice/cli/internal/cmd/rpc"
	"gitslice.io/gitslice/cli/internal/cmd/runner"
	"gitslice.io/gitslice/cli/internal/cmd/schema"
	"gitslice.io/gitslice/cli/internal/cmd/search"
	"gitslice.io/gitslice/cli/internal/cmd/secret"
	"gitslice.io/gitslice/cli/internal/cmd/shell"
	"gitslice.io/gitslice/cli/internal/cmd/skill"
	"gitslice.io/gitslice/cli/internal/cmd/slice"
	stackcmd "gitslice.io/gitslice/cli/internal/cmd/stack"
	"gitslice.io/gitslice/cli/internal/cmd/tag"
	"gitslice.io/gitslice/cli/internal/cmd/upgrade"
	"gitslice.io/gitslice/cli/internal/cmd/workflow"
	workspacecmd "gitslice.io/gitslice/cli/internal/cmd/workspace"
	"gitslice.io/gitslice/cli/internal/friction"
	"gitslice.io/gitslice/cli/internal/runnerd"
	"google.golang.org/grpc"
)

type Runner struct {
	Stdout io.Writer
	Stderr io.Writer
	Stdin  io.Reader
	Dir    string
	Home   string
	// Insecure allows plaintext connections to non-loopback servers, as
	// --insecure does; it is per Runner, so concurrent runs never share it.
	Insecure bool
	// Env overrides process environment variables for the settings Runner
	// reads through Getenv. When non-nil it also hides the host's credentials
	// (such as GS_TOKEN) that Env does not name, so an isolated child run only
	// sees the identity it was given.
	Env map[string]string
	// Dial overrides gRPC dialing for Session and command RPCs (primarily for
	// unit tests); nil uses the default dialer.
	Dial func(ctx context.Context, addr string) (*grpc.ClientConn, error)
	// RunnerDoctorProbes, RunnerService, and RunnerContainerInstall are optional
	// host-operation seams for the runner preflight, user-service, and container
	// runtime install commands. They are primarily useful to unit tests; nil uses
	// the real machine.
	RunnerDoctorProbes     *runnerd.DoctorProbes
	RunnerService          *runnerd.ServiceProbes
	RunnerContainerInstall *runnerd.ContainerInstallProbes
	changesetWait          *changeset.WaitConfig
	// excludePatterns filters workspace paths out of snapshotEditsFromSourceWithStats
	// when --exclude is passed to create/modify commands.
	excludePatterns []string
	// waitAllChecks keeps gs submit waiting for remaining in-flight required
	// checks to settle before reporting failures (--wait-all).
	waitAllChecks bool
}

func Main(args []string, stdout, stderr io.Writer) int {
	configureDefaultHTTPTransportTLS()
	r := Runner{Stdout: stdout, Stderr: stderr, Stdin: os.Stdin}
	if err := r.Run(context.Background(), args); err != nil {
		if clibase.WantsJSON(args) {
			if writeErr := clibase.WriteJSON(stderr, classifyError(err)); writeErr != nil {
				fmt.Fprintln(stderr, err)
			}
		} else {
			fmt.Fprintln(stderr, err)
		}
		return exitCodeForError(err)
	}
	return 0
}

func (r Runner) Run(ctx context.Context, args []string) error {
	if r.Getenv(cache.AutoPruneChildEnv) == "1" {
		cache.RunAutoPrune(r.asApp(), r.cacheDeps())
		return nil
	}
	ctx = withInsecure(ctx, r.Insecure)
	ctx, serverNotice := withDeprecationNoticeSink(ctx)
	args, dir, err := extractDirectoryFlag(args, r.cwd())
	if err != nil {
		return err
	}
	if dir != "" {
		r.Dir = dir
	}
	expanded, err := alias.ExpandArgs(r.asApp(), args)
	if err != nil {
		return r.enhanceCommandError(err)
	}
	root := r.rootCommand()
	root.SetArgs(expanded)
	root.SetOut(r.Stdout)
	root.SetErr(r.Stderr)
	update := r.startUpdateCheck(ctx, expanded)
	err = root.ExecuteContext(ctx)
	err = enhanceFlagError(root, expanded, err)
	err = enhanceUnknownCommandError(root, expanded, err)
	err = r.enhanceCommandError(err)
	r.handleSessionFriction(expanded, err)
	serverNotice.finish(r, expanded)
	update.finish(r)
	cache.SpawnAutoPrune(r.asApp())
	return err
}

func (r Runner) handleSessionFriction(args []string, runErr error) {
	if friction.IsSuppressed(r.Getenv(friction.SuppressEnvVar)) {
		return
	}
	app := r.asApp()
	cfgPath := app.UserConfigPath()
	if cfgPath == "" {
		return
	}
	configDir := filepath.Dir(cfgPath)
	wsLabel := ""
	if ws, err := app.ReadWorkspaceConfig(); err == nil && ws.Account != "" {
		wsLabel = ws.Account + "/" + ws.Slice
	}
	wsKey := friction.WorkspaceKey(wsLabel, r.cwd())
	now := time.Now()
	if runErr != nil {
		classified := classifyError(runErr)
		_ = friction.RecordError(configDir, wsKey, args, classified.Error.Code, classified.Error.Message, now)
		return
	}
	_ = friction.RecordSuccess(configDir, wsKey, args, now)
	if !friction.IsMilestoneCommand(args) || clibase.WantsJSON(args) || hasQuietArg(args) {
		return
	}
	cfg, _ := app.ReadPartialUserConfig()
	mode := friction.EffectiveMode(r.Getenv("GITSLICE_FEEDBACK_PROMPT"), cfg.FeedbackPrompt)
	if mode == friction.ModeOff {
		return
	}
	entries, ok := friction.PendingSessionFriction(configDir, wsKey, friction.DefaultWindow, friction.DefaultCooldown, now)
	if !ok {
		return
	}
	_ = friction.MarkPrompted(configDir, wsKey, now)
	fmt.Fprintln(r.stderr(), friction.FormatNudge(entries, mode))
}

func hasQuietArg(args []string) bool {
	for _, a := range args {
		if a == "--quiet" || a == "-q" {
			return true
		}
	}
	return false
}

func (r Runner) rootCommand() *cobra.Command {
	opts := &commandOptions{Format: "text"}
	jsonFlagValue := ""

	root := &cobra.Command{
		Use:           "gs",
		Short:         "Gitslice native CLI",
		Example:       "  gs auth signup --username nico\n  gs shell\n  gs fs upload ./notes //nico/notes --recursive\n  gs init nico/home\n  gs status\n  gs push --message \"update notes\"\n  gs diff\n  gs land",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			_ = cmd.Help()
			return userError("missing_command", "missing command", "Run gs --help to list available commands.")
		},
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			r.Insecure = r.Insecure || opts.Insecure
			cmd.SetContext(withInsecure(cmd.Context(), r.Insecure))
			if cmd.Root().PersistentFlags().Changed("json") {
				opts.Format = "json"
				fields, err := clibase.ParseJSONFields(jsonFlagValue)
				if err != nil {
					return err
				}
				opts.JSONFields = fields
			}
			if opts.Format != "text" && opts.Format != "json" && opts.Format != "medium" {
				return userError("invalid_format", "invalid output format "+opts.Format, "Use --format text, --format json, --format medium where supported, or --json.")
			}
			if opts.JQ != "" && opts.Template != "" {
				return userError("invalid_format", "cannot use --jq and --template together", "Use --jq to filter JSON or --template to format output.")
			}
			if !opts.Quiet && !opts.JSONOutput() {
				cmd.SetContext(clibase.WithProgress(cmd.Context(), r.stderr()))
			}
			return nil
		},
	}
	root.PersistentFlags().StringVar(&opts.Format, "format", "text", "output format: text, json, or command-specific formats such as medium")
	root.PersistentFlags().StringVar(&jsonFlagValue, "json", "", "emit JSON output; optionally select comma-separated fields with --json=field,field")
	root.PersistentFlags().Lookup("json").NoOptDefVal = "*"
	root.PersistentFlags().StringVar(&opts.JQ, "jq", "", "filter structured output with a jq expression")
	root.PersistentFlags().StringVar(&opts.Template, "template", "", "format structured output with a Go template")
	root.PersistentFlags().BoolVar(&opts.Quiet, "quiet", false, "suppress non-essential text output")
	root.PersistentFlags().BoolVar(&opts.NonInteractive, "non-interactive", false, "fail instead of prompting for input")
	root.PersistentFlags().BoolVar(&opts.NoColor, "no-color", false, "disable colorized output")
	root.PersistentFlags().BoolVar(&opts.Verbose, "verbose", false, "emit additional diagnostic output")
	root.PersistentFlags().BoolVar(&opts.Debug, "debug", false, "emit debug diagnostics")
	root.PersistentFlags().BoolVar(&opts.Trace, "trace", false, "emit trace diagnostics")
	root.PersistentFlags().BoolVar(&opts.Insecure, "insecure", false, "allow plaintext connections to non-loopback servers")
	// -C is applied by Run before the command tree is built (extractDirectoryFlag);
	// it is declared here so help lists it.
	root.PersistentFlags().StringP("directory", "C", "", "run as if gs was started in this directory (like git -C); repeatable, each relative to the last")
	root.SetHelpCommand(r.helpCommand(root))
	const (
		groupQuickFS    = "quick-fs"
		groupWorkspace  = "workspace"
		groupChangesets = "changesets"
		groupAdmin      = "admin"
		groupUtility    = "utility"
	)
	root.AddGroup(
		&cobra.Group{ID: groupQuickFS, Title: "Quick File Ops (Home Slice):"},
		&cobra.Group{ID: groupWorkspace, Title: "Workspaces & History:"},
		&cobra.Group{ID: groupChangesets, Title: "Changesets & Stacking:"},
		&cobra.Group{ID: groupAdmin, Title: "Accounts, Slices & Workflows:"},
		&cobra.Group{ID: groupUtility, Title: "Configuration & Diagnostics:"},
	)
	addGroup := func(groupID string, cmds ...*cobra.Command) {
		for _, cmd := range cmds {
			if cmd != nil {
				cmd.GroupID = groupID
				root.AddCommand(cmd)
			}
		}
	}
	app := r.asApp()
	importDeps := r.importDeps()
	addGroup(groupQuickFS,
		fscmd.NewCommand(app, opts, r.fsDeps()),
		shell.NewCommand(app, opts, r.shellDeps()),
		browse.NewCommand(app, opts, browse.Deps{AuthContext: authContext}),
		importcmd.NewImportCommand(app, opts, importDeps),
		importcmd.NewMigrateCommand(app, opts, importDeps),
	)
	addGroup(groupWorkspace, workspacecmd.NewCommands(app, opts, r.workspaceDeps())...)
	addGroup(groupWorkspace, mountcmd.NewCommands(app, opts, r.mountDeps())...)
	addGroup(groupWorkspace, cache.NewCommand(app, opts, r.cacheDeps()))
	addGroup(groupWorkspace,
		workspacecmd.NewStatusCommand(app, opts, r.workspaceDeps()),
		contextcmd.NewCommand(app, opts, r.contextDeps()),
	)
	addGroup(groupWorkspace, history.NewCommands(app, opts, r.historyDeps())...)
	addGroup(groupWorkspace, workflow.NewCICommand(app, opts, r.workflowDeps()))
	addGroup(groupWorkspace, buildcmd.NewCommands(app, opts, buildcmd.Deps{
		ObjectCacheRoot: func() string { return cache.ObjectCacheRoot(app) },
	})...)
	addGroup(groupWorkspace, blame.NewCommand(app, opts))
	addGroup(groupWorkspace, search.NewCommand(app, opts))
	addGroup(groupWorkspace, codeintelcmd.NewCommand(app, opts))
	addGroup(groupWorkspace, hookscmd.NewCommand(app, opts, r.hooksDeps()))
	addGroup(groupChangesets, changeset.NewTopLevelCommands(app, opts, r.changesetDeps())...)
	addGroup(groupChangesets, stackcmd.NewCommands(app, opts, r.stackDeps())...)
	addGroup(groupChangesets,
		changeset.NewCSCommand(app, opts, r.changesetDeps()),
		tag.NewCommand(app, opts),
		issue.NewCommand(app, opts),
	)
	authDeps := r.authDeps()
	doctorDeps := r.doctorDeps()
	addGroup(groupAdmin,
		auth.NewAuthCommand(app, opts, authDeps),
		auth.NewOnboardCommand(app, opts, authDeps),
		account.NewCommand(app, opts),
		group.NewCommand(app, opts),
		claims.NewCommand(app, opts),
		slice.NewCommand(app, opts, r.sliceDeps(app, opts)),
		policy.NewCommand(app, opts),
		secret.NewCommand(app, opts),
		workflow.NewCommand(app, opts, r.workflowDeps()),
		runner.NewCommand(app, opts, r.runnerDeps()),
		agent.NewCommand(app, opts),
		mcp.NewCommand(app, opts, r.mcpDeps()),
	)
	addGroup(groupUtility,
		configcmd.NewCommand(app, opts),
		alias.NewCommand(app, opts),
		doctor.NewValidateCommand(app, opts, doctorDeps),
		doctor.NewDoctorCommand(app, opts, doctorDeps),
		schema.NewCommand(app, opts, r.schemaDeps()),
		rpc.NewCommand(app, opts, rpc.Deps{DefaultServerAddr: defaultServerAddr, AuthContext: authContext}),
		skill.NewCommand(app, opts),
		feedback.NewCommand(app, opts),
		upgrade.NewUpgradeCommand(app, opts, r.upgradeDeps()),
		upgrade.NewVersionCommand(app, opts, upgrade.VersionDeps{
			Info:               cliVersionInfo,
			LatestKnownRelease: r.latestKnownRelease,
			UpgradeHint:        upgrade.UpgradeHint,
		}),
	)
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	if comp, _, err := root.Find([]string{"completion"}); err == nil && comp != nil && comp != root {
		clibase.WithSchemaCollapsed(comp, "gs completion <shell>", "print a shell completion script (bash, zsh, fish, powershell); changeset, slice, and workflow arguments complete from the server")
	}
	r.attachCompletions(root)
	return root
}

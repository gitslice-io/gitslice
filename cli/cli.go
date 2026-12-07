package cli

import (
	"context"
	"fmt"
	"gitslice.io/gitslice/cli/clibase"
	"io"
	"os"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/cmd/account"
	"gitslice.io/gitslice/cli/cmd/configcmd"
	"gitslice.io/gitslice/cli/cmd/feedback"
	"gitslice.io/gitslice/cli/cmd/secret"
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
	changesetWait          *changesetWaitConfig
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
	ctx = withInsecure(ctx, r.Insecure)
	args, dir, err := extractDirectoryFlag(args, r.cwd())
	if err != nil {
		return err
	}
	if dir != "" {
		r.Dir = dir
	}
	expanded, err := r.expandAliasArgs(args)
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
	err = r.enhanceCommandError(err)
	update.finish(r)
	r.maybePruneObjectCache()
	return err
}

func (r Runner) rootCommand() *cobra.Command {
	opts := &commandOptions{Format: "text"}
	jsonFlagValue := ""

	root := &cobra.Command{
		Use:           "gs",
		Short:         "Gitslice native CLI",
		Example:       "  gs auth signup --username nico\n  gs shell\n  gs fs upload ./notes /nico/notes --recursive\n  gs init nico/home\n  gs status\n  gs create --message \"update notes\"\n  gs diff\n  gs submit",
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
		&cobra.Group{ID: groupAdmin, Title: "Accounts, Slices & Automations:"},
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
	addGroup(groupQuickFS,
		r.fsCommand(opts),
		r.shellCommand(opts),
		r.browseCommand(opts),
		r.importCommand(opts),
		r.migrateCommand(opts),
	)
	addGroup(groupWorkspace, r.workspaceCommands(opts)...)
	addGroup(groupWorkspace, r.mountCommands(opts)...)
	addGroup(groupWorkspace, r.statusCommands(opts)...)
	addGroup(groupWorkspace, r.historyCommands(opts)...)
	addGroup(groupWorkspace, r.blameCommand(opts))
	addGroup(groupWorkspace, r.searchCommand(opts))
	addGroup(groupWorkspace, r.hooksCommand(opts))
	addGroup(groupChangesets, r.stackCommands(opts)...)
	addGroup(groupChangesets,
		r.changesetCommand(opts),
		r.intentCommand(opts),
		r.tagCommand(opts),
	)
	addGroup(groupAdmin,
		r.authCommand(opts),
		r.onboardCommand(opts),
		account.NewCommand(app, opts),
		r.groupCommand(opts),
		r.claimsCommand(opts),
		r.sliceCommand(opts),
		r.policyCommand(opts),
		secret.NewCommand(app, opts),
		r.automationCommand(opts),
		r.runnerCommand(opts),
		r.agentCommand(opts),
		r.mcpCommand(opts),
	)
	addGroup(groupUtility,
		configcmd.NewCommand(app, opts),
		r.aliasCommand(opts),
		r.validateCommand(opts),
		r.doctorCommand(opts),
		r.schemaCommand(opts),
		r.rpcCommand(opts),
		r.skillCommand(opts),
		feedback.NewCommand(app, opts),
		r.upgradeCommand(opts),
		r.versionCommand(opts),
	)
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	if comp, _, err := root.Find([]string{"completion"}); err == nil && comp != nil && comp != root {
		clibase.WithSchemaCollapsed(comp, "gs completion <shell>", "print a shell completion script (bash, zsh, fish, powershell); changeset and slice arguments complete from the server")
	}
	r.attachCompletions(root)
	return root
}

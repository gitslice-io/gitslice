package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/cmd/account"
	"gitslice.io/gitslice/cli/internal/cmd/agent"
	"gitslice.io/gitslice/cli/internal/cmd/alias"
	"gitslice.io/gitslice/cli/internal/cmd/auth"
	"gitslice.io/gitslice/cli/internal/cmd/auto"
	"gitslice.io/gitslice/cli/internal/cmd/blame"
	"gitslice.io/gitslice/cli/internal/cmd/browse"
	"gitslice.io/gitslice/cli/internal/cmd/cache"
	"gitslice.io/gitslice/cli/internal/cmd/changeset"
	"gitslice.io/gitslice/cli/internal/cmd/checkpoint"
	"gitslice.io/gitslice/cli/internal/cmd/claims"
	codeintelcmd "gitslice.io/gitslice/cli/internal/cmd/codeintel"
	"gitslice.io/gitslice/cli/internal/cmd/configcmd"
	"gitslice.io/gitslice/cli/internal/cmd/contextcmd"
	"gitslice.io/gitslice/cli/internal/cmd/decision"
	"gitslice.io/gitslice/cli/internal/cmd/doctor"
	"gitslice.io/gitslice/cli/internal/cmd/feedback"
	fscmd "gitslice.io/gitslice/cli/internal/cmd/fs"
	"gitslice.io/gitslice/cli/internal/cmd/group"
	"gitslice.io/gitslice/cli/internal/cmd/history"
	hookscmd "gitslice.io/gitslice/cli/internal/cmd/hooks"
	"gitslice.io/gitslice/cli/internal/cmd/importcmd"
	"gitslice.io/gitslice/cli/internal/cmd/intent"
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
	workspacecmd "gitslice.io/gitslice/cli/internal/cmd/workspace"
	"gitslice.io/gitslice/cli/internal/remoteshell"
	"gitslice.io/gitslice/cli/internal/runnerd"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/cli/mountd"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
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
	serverNotice.finish(r, expanded)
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
	addGroup(groupWorkspace, auto.NewCICommand(app, opts, r.autoDeps()))
	addGroup(groupWorkspace, blame.NewCommand(app, opts))
	addGroup(groupWorkspace, search.NewCommand(app, opts))
	addGroup(groupWorkspace, codeintelcmd.NewCommand(app, opts))
	addGroup(groupWorkspace, hookscmd.NewCommand(app, opts, r.hooksDeps()))
	addGroup(groupChangesets, changeset.NewTopLevelCommands(app, opts, r.changesetDeps())...)
	addGroup(groupChangesets, stackcmd.NewCommands(app, opts, r.stackDeps())...)
	addGroup(groupChangesets,
		changeset.NewCSCommand(app, opts, r.changesetDeps()),
		intent.NewCommand(app, opts, intent.Deps{}),
		tag.NewCommand(app, opts),
		issue.NewCommand(app, opts),
		decision.NewCommand(app, opts),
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
		auto.NewCommand(app, opts, r.autoDeps()),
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
		clibase.WithSchemaCollapsed(comp, "gs completion <shell>", "print a shell completion script (bash, zsh, fish, powershell); changeset and slice arguments complete from the server")
	}
	r.attachCompletions(root)
	return root
}

func (r Runner) fsDeps() fscmd.Deps {
	return fscmd.Deps{
		WaitForChangesetPublished: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, changesetID, changesetLabel string, timeout time.Duration, progress bool) (string, string, error) {
			return changeset.WaitForChangesetPublished(r.asApp(), r.changesetDeps(), ctx, conn, cfg, changesetID, changesetLabel, timeout, progress)
		},
	}
}

func (r Runner) importDeps() importcmd.Deps {
	return importcmd.Deps{
		DialStream:           dialStream,
		AuthContext:          authContext,
		ResolveSliceRefInput: r.resolveSliceRefInput,
	}
}

func (r Runner) sliceDeps(app clibase.App, opts *clibase.Options) slice.Deps {
	return slice.Deps{
		SliceSecretCmd: secret.NewSliceCommand(app, opts),
		MkdirMissingSlicePaths: func(ctx context.Context, s clibase.Session, account string, includedPaths []string) error {
			homeSlice, err := s.Slice().ResolveSlice(s.Ctx(), &corev1.ResolveSliceRequest{
				Ref: &corev1.SliceRef{Account: account, Slice: "home"},
			})
			if err != nil {
				return err
			}
			repoClient := s.Repository()
			refResp, err := repoClient.GetRef(s.Ctx(), &corev1.GetRefRequest{RefName: "refs/global/main"})
			if err != nil {
				return err
			}
			var edits []*corev1.FileEdit
			for _, p := range includedPaths {
				_, resolveErr := repoClient.ResolvePath(s.Ctx(), &corev1.ResolvePathRequest{
					CommitId: refResp.GetCommitId(),
					Path:     p,
				})
				if resolveErr != nil && grpcstatus.Code(resolveErr) == codes.NotFound {
					edits = append(edits, &corev1.FileEdit{Op: "mkdir", Path: p})
				}
			}
			if len(edits) == 0 {
				return nil
			}
			mut := fscmd.NewMutator(r.asApp(), r.fsDeps(), s, homeSlice)
			return mut.Apply(ctx, clibase.Options{Quiet: true}, "mkdir", edits, false)
		},
	}
}

func (r Runner) doctorDeps() doctor.Deps {
	return doctor.Deps{
		DefaultServerAddr: defaultServerAddr,
		ResolveDialTarget: resolveDialTarget,
		AuthContext:       authContext,
		ObjectCacheRoot:   r.objectCacheRoot,
		ServerHTTPBaseURL: runner.ServerHTTPBaseURL,
		Insecure:          r.Insecure,
	}
}

func (r Runner) autoDeps() auto.Deps {
	return auto.Deps{
		AuthContext: authContext,
		EvaluateConfigValidation: func(ctx context.Context, opts clibase.Options, params auto.ConfigValidateParams) (auto.ConfigValidateResult, error) {
			cfgOut, err := doctor.EvaluateConfigValidation(r.asApp(), r.doctorDeps(), ctx, opts, doctor.ConfigValidateParams{
				Targets:              params.Targets,
				Severity:             params.Severity,
				Target:               params.Target,
				StrictServer:         params.StrictServer,
				Kind:                 params.Kind,
				LegacyAutomationMode: params.LegacyAutomationMode,
			})
			if err != nil {
				return auto.ConfigValidateResult{}, err
			}
			files := make([]auto.ConfigValidateFile, 0, len(cfgOut.Files))
			for _, f := range cfgOut.Files {
				issues := make([]auto.ConfigValidateIssue, 0, len(f.Issues))
				for _, iss := range f.Issues {
					issues = append(issues, auto.ConfigValidateIssue{
						Severity: iss.Severity,
						Message:  iss.Message,
						Source:   iss.Source,
					})
				}
				files = append(files, auto.ConfigValidateFile{
					Path:            f.Path,
					Valid:           f.Valid,
					EntryCount:      f.EntryCount,
					Entries:         f.Entries,
					ServerValidated: f.ServerValidated,
					ServerWarning:   f.ServerWarning,
					Issues:          issues,
				})
			}
			return auto.ConfigValidateResult{
				Valid:         cfgOut.Valid,
				ServerWarning: cfgOut.ServerWarning,
				Files:         files,
			}, nil
		},
		WorkspaceSnapshotEdits: func(ctx context.Context, ws WorkspaceConfig) ([]*corev1.FileEdit, error) {
			edits, _, err := r.snapshotEdits(ctx, nil, UserConfig{}, ws, false)
			return edits, err
		},
		WithChangesetSession: func(ctx context.Context, requestedID string, fn func(s clibase.Session, changesetID string) error) error {
			return r.withChangesetSession(ctx, requestedID, func(s *Session, target ChangesetTarget) error {
				return fn(s, target.ChangesetID)
			})
		},
		ResolveChangesetID: func(s clibase.Session, requestedID string) (string, error) {
			sess, ok := s.(*Session)
			if !ok {
				target, err := r.resolveChangesetTarget(requestedID)
				if err != nil {
					return "", err
				}
				return target.ChangesetID, nil
			}
			target, err := sess.ResolveChangesetTarget(requestedID)
			if err != nil {
				return "", err
			}
			return target.ChangesetID, nil
		},
	}
}

func (r Runner) runnerDeps() runner.Deps {
	return runner.Deps{
		DescribeToken:          doctor.DescribeToken,
		ReleasePublicKey:       ReleasePublicKey,
		ObjectCache:            r.objectCache,
		Dial:                   dial,
		DialStream:             dialAgentStream,
		DialLazy:               dialLazy,
		AuthContext:            authContext,
		UsesNonLoopbackTLS:     serverUsesNonLoopbackTLS,
		InsecureFromContext:    insecureFromContext,
		EnvServerAddr:          envServerAddrOverride,
		CheckTreeWriter:        runnerd.CheckTreeWriter{EnsureDir: ensureConfinedDir, WriteFile: writeConfinedWorkspaceFile},
		Insecure:               r.Insecure,
		DoctorProbes:           r.RunnerDoctorProbes,
		ServiceProbes:          r.RunnerService,
		ContainerInstallProbes: r.RunnerContainerInstall,
	}
}

func (r Runner) authDeps() auth.Deps {
	return auth.Deps{
		DefaultServerAddr: defaultServerAddr,
		AuthContext:       authContext,
		WithConfigSession: func(ctx context.Context, cfg UserConfig, fn func(s clibase.Session) error) error {
			return r.withConfigSession(ctx, cfg, func(s *Session) error {
				return fn(s)
			})
		},
		ReadEnvUserConfig: r.readEnvUserConfig,
		AuthRecoveryHint:  r.authRecoveryHint,
		OpenBrowserURL:    browse.OpenBrowserURL,
		InstallSkill: func(ctx context.Context, target string, project bool, webURL string) ([]string, error) {
			res, err := skill.Install(r.asApp(), ctx, target, project, webURL)
			if err != nil {
				return nil, err
			}
			return res.Installed, nil
		},
		InitWorkspace: func(ctx context.Context, dir string, opts clibase.Options, sliceRef string) error {
			sub := r
			sub.Dir = dir
			return workspacecmd.RunInit(sub.asApp(), sub.workspaceDeps(), ctx, opts, sliceRef, "")
		},
	}
}

func (r Runner) schemaDeps() schema.Deps {
	topics := make([]schema.HelpTopic, len(cliHelpTopics))
	for i, topic := range cliHelpTopics {
		topics[i] = schema.HelpTopic{Name: topic.Name, Summary: topic.Summary}
	}
	return schema.Deps{
		BuildRoot:  r.rootCommand,
		HelpTopics: topics,
	}
}

func (r Runner) upgradeDeps() upgrade.UpgradeDeps {
	return upgrade.UpgradeDeps{
		ReleasePublicKey: ReleasePublicKey,
		RefreshSkills: func(ctx context.Context) []string {
			return skill.RefreshAndRecord(r.homeDir(), ctx, clibase.DefaultWebURL(), 10*time.Second)
		},
	}
}

func (r Runner) mcpDeps() mcp.Deps {
	return mcp.Deps{
		ObjectCache: r.objectCache,
		Trace:       traceEvent,
		FormatError: mcpToolError,
		ResolveSliceRef: func(ctx context.Context, s clibase.Session, value string) (*corev1.SliceRef, error) {
			return r.resolveSliceRefInput(ctx, s.Config(), s.Conn(), value)
		},
	}
}

func (r Runner) contextDeps() contextcmd.Deps {
	return contextcmd.Deps{
		ProbeAuthStatus: func(ctx context.Context) (contextcmd.AuthStatus, error) {
			st, err := auth.ProbeAuthStatus(ctx, r.asApp(), r.authDeps())
			invs := make([]contextcmd.InvitationOutput, len(st.PendingInvitations))
			for i, inv := range st.PendingInvitations {
				invs[i] = contextcmd.InvitationOutput{
					Account:  inv.Account,
					Role:     inv.Role,
					Username: inv.Username,
				}
			}
			return contextcmd.AuthStatus{
				SignedIn:           st.SignedIn,
				ServerAddr:         st.ServerAddr,
				SubjectID:          st.SubjectID,
				Accounts:           st.Accounts,
				PendingInvitations: invs,
				Reason:             st.Reason,
			}, err
		},
		FormatPendingInvitationsNotice: func(invs []contextcmd.InvitationOutput, ownAccounts []string) string {
			converted := make([]auth.InvitationOutput, len(invs))
			for i, inv := range invs {
				converted[i] = auth.InvitationOutput{
					Account:  inv.Account,
					Role:     inv.Role,
					Username: inv.Username,
				}
			}
			return auth.FormatPendingInvitationsNotice(converted, ownAccounts)
		},
	}
}

func (r Runner) cacheDeps() cache.Deps {
	return cache.Deps{
		Home:       r.Home,
		MountsRoot: r.mountsRoot,
	}
}

func (r Runner) hooksDeps() hookscmd.Deps {
	return hookscmd.Deps{
		ObjectCache: r.objectCache,
		AuthContext: authContext,
		LoadBaseSnapshot: func(ws WorkspaceConfig) (BaseSnapshot, error) {
			if lazy, err := r.currentLazyWorkspace(); err == nil && lazy != nil {
				if manifest, merr := lazy.BaseManifest(); merr == nil && manifest != nil {
					return manifestSnapshot(manifest), nil
				}
			}
			return r.readBaseSnapshot()
		},
		ChangedPaths: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, base BaseSnapshot) ([]string, error) {
			edits, _, err := r.snapshotEdits(ctx, conn, cfg, ws, false)
			if err != nil {
				return nil, err
			}
			return hookscmd.EditSlicePaths(edits), nil
		},
	}
}

var _ = checkpoint.MaxAutoCheckpoints

func (r Runner) historyDeps() history.Deps {
	return history.Deps{
		AuthContext:                authContext,
		DialServerLazy:             r.dialServerLazy,
		ObjectCache:                r.objectCache,
		WorkspaceInputToGlobalPath: workspaceInputToGlobalPath,
		LoadLocalState:             r.loadLocalState,
		LoadWorkspaceEdits: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, state WorkspaceState) (history.LocalEdits, error) {
			loaded, err := workspacecmd.LoadWorkspaceEdits(r.asApp(), r.workspaceDeps(), ctx, conn, cfg, ws, state)
			if err != nil {
				return history.LocalEdits{}, err
			}
			return history.LocalEdits{
				Base:    loaded.Base,
				Edits:   loaded.Edits,
				Current: loaded.Current,
			}, nil
		},
		ReadWorkingFile: readWorkingFile,
		ShowChangeset: func(ctx context.Context, opts clibase.Options, requestedID string, showOpts history.CommitShowOptions) error {
			return changeset.RunShowChangeset(r.asApp(), r.changesetDeps(), ctx, opts, requestedID, changeset.ShowOptions{
				Full:        showOpts.Full,
				NameOnly:    showOpts.NameOnly,
				Stat:        showOpts.Stat,
				Patch:       showOpts.Patch,
				DiffContext: showOpts.DiffContext,
			})
		},
		DiffChangeset: func(ctx context.Context, opts clibase.Options, requestedID, patchset, from, to string, pathArgs []string, nameOnly, stat bool, diffCtx clibase.DiffContext) error {
			return changeset.RunChangesetDiff(r.asApp(), r.changesetDeps(), ctx, opts, requestedID, patchset, from, to, pathArgs, nameOnly, stat, diffCtx)
		},
	}
}

type changesetLazyAdapter struct {
	r  Runner
	lw *lazyWorkspace
}

func (a changesetLazyAdapter) WorkspaceID() string { return a.lw.ID }
func (a changesetLazyAdapter) BaseCommit() string  { return a.lw.BaseCommit() }
func (a changesetLazyAdapter) BaseManifest() (*lazyfs.Manifest, error) {
	return a.lw.BaseManifest()
}
func (a changesetLazyAdapter) ListingAt(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, commitID string) (*lazyfs.Manifest, error) {
	return a.r.lazyListingAt(ctx, conn, cfg, a.lw, commitID)
}
func (a changesetLazyAdapter) Rebase(newManifest *lazyfs.Manifest, resolve func(edit lazyfs.Edit) mountd.Resolution) (mountd.ControlReply, error) {
	return a.r.rebaseLazyWorkspace(a.lw, newManifest, resolve)
}
func (a changesetLazyAdapter) ManifestPath(commitID string) string {
	return a.r.mountManifestPath(a.lw.ID, commitID)
}
func (a changesetLazyAdapter) ApplyCrossWorkspaceEdits(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, combinedEdits []*corev1.FileEdit) error {
	editsSnap, err := a.lw.FetchEditsSnapshotAllowOffline()
	if err != nil || !editsSnap.LiveMount {
		return err
	}
	diff, err := a.r.lazyFileEditsDiff(ctx, conn, cfg, ws, a.lw, nil, combinedEdits)
	if err != nil {
		return err
	}
	return a.r.switchLazyWorkspaceWithDiff(ctx, a.lw, ws, nil, diff, lazySwitchOptions{EditsSnap: editsSnap, SkipAutoCheckpoint: true})
}

func (r Runner) workspaceRequiredChecksForChangeset(ctx context.Context, cs *corev1.Changeset) map[string]bool {
	out := map[string]bool{}
	ps := changeset.CurrentPatchset(cs)
	if ps == nil || len(ps.GetChangedPaths()) == 0 {
		return out
	}
	root, err := r.workspaceRoot()
	if err != nil {
		return out
	}
	ws, err := r.readWorkspaceConfig()
	if err != nil {
		return out
	}
	included := append([]string(nil), ws.IncludedPaths...)
	if len(included) == 0 {
		included = []string{"/"}
	}
	runnable, _ := auto.ResolveLocalBashAutomations(ctx, auto.WorkspaceDiskTreeReader{Root: root, IncludedPaths: included}, ps.GetChangedPaths())
	accountPrefix := strings.TrimSpace(ws.Account)
	for _, spec := range runnable {
		if !spec.Required {
			continue
		}
		name := strings.TrimSpace(spec.Name)
		if name == "" {
			continue
		}
		out[name] = true
		if accountPrefix != "" && strings.HasPrefix(name, accountPrefix+"/") {
			out[strings.TrimPrefix(name, accountPrefix+"/")] = true
		}
	}
	return out
}

func (r Runner) changesetDeps() changeset.Deps {
	return changeset.Deps{
		AuthContext:                 authContext,
		ObjectCache:                 r.objectCache,
		WorktreeHost:                r.worktreeHost,
		ExcludePatterns:             r.excludePatterns,
		WaitAllChecks:               r.waitAllChecks,
		ChangesetWait:               r.changesetWait,
		WorkspaceRoot:               r.workspaceRoot,
		LoadLocalState:              r.loadLocalState,
		ReadWorkspaceState:          r.readWorkspaceState,
		WriteWorkspaceState:         r.writeWorkspaceState,
		ReadBaseSnapshot:            r.readBaseSnapshot,
		WriteBaseSnapshot:           r.writeBaseSnapshot,
		CommitWorkspaceBase:         r.commitWorkspaceBase,
		ReadWorkspaceConflictState:  r.readWorkspaceConflictState,
		WriteWorkspaceConflictState: r.writeWorkspaceConflictState,
		ClearWorkspaceConflictState: r.clearWorkspaceConflictState,
		ResolveChangesetTarget: func(requestedID string) (changeset.Target, error) {
			t, err := r.resolveChangesetTarget(requestedID)
			if err != nil {
				return changeset.Target{}, err
			}
			return changeset.Target{
				Config:                t.Config,
				Workspace:             t.Workspace,
				State:                 t.State,
				HasWorkspace:          t.HasWorkspace,
				ChangesetID:           t.ChangesetID,
				UsingWorkspaceCurrent: t.UsingWorkspaceCurrent,
			}, nil
		},
		WithChangesetSession: func(ctx context.Context, requestedID string, fn func(s clibase.Session, target changeset.Target) error) error {
			return r.withChangesetSession(ctx, requestedID, func(s *Session, t ChangesetTarget) error {
				return fn(s, changeset.Target{
					Config:                t.Config,
					Workspace:             t.Workspace,
					State:                 t.State,
					HasWorkspace:          t.HasWorkspace,
					ChangesetID:           t.ChangesetID,
					UsingWorkspaceCurrent: t.UsingWorkspaceCurrent,
				})
			})
		},
		WithSliceSessionOpts: func(ctx context.Context, rawSlice string, opts changeset.SliceResolveOptions, fn func(s clibase.Session, ref *corev1.SliceRef) error) error {
			return r.withSliceSessionOpts(ctx, rawSlice, SliceResolveOptions{
				FallbackToWorkspace: opts.FallbackToWorkspace,
				MissingCode:         opts.MissingCode,
				MissingMessage:      opts.MissingMessage,
				MissingHint:         opts.MissingHint,
			}, func(s *Session, ref *corev1.SliceRef) error {
				return fn(s, ref)
			})
		},
		CurrentLazyWorkspace: func() (changeset.LazyWorkspace, error) {
			lw, err := r.currentLazyWorkspace()
			if err != nil || lw == nil {
				return nil, err
			}
			return changesetLazyAdapter{r: r, lw: lw}, nil
		},
		LoadBaseSnapshotForHooks: r.loadWorkspaceBaseSnapshotForHooks,
		RunWorkspaceHooks:        r.runWorkspaceHooks,
		CollectPathOverlapWarnings: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, sliceRef *corev1.SliceRef, targetPaths, excludeChangesetIDs []string) []changeset.OverlapWarningOutput {
			warnings := r.collectPathOverlapWarnings(ctx, conn, cfg, sliceRef, targetPaths, excludeChangesetIDs)
			out := make([]changeset.OverlapWarningOutput, len(warnings))
			for i, w := range warnings {
				out[i] = changeset.OverlapWarningOutput{
					Kind:         w.Kind,
					ID:           w.ID,
					Owner:        w.Owner,
					Pattern:      w.Pattern,
					Message:      w.Message,
					ExpiresAt:    w.ExpiresAt,
					MatchedPaths: w.MatchedPaths,
					Summary:      w.Summary,
				}
			}
			return out
		},
		CaptureBundledCheckRuns: func(ctx context.Context, opts clibase.Options, ws WorkspaceConfig, changedPaths []string) ([]*corev1.BundledCheckRun, error) {
			return auto.CaptureBundledCheckRuns(r.asApp(), ctx, opts, ws, changedPaths)
		},
		ResolveBundledCheckRuns: func(ctx context.Context, opts clibase.Options, ws WorkspaceConfig, cacheBaseCommitID string, cacheEdits, patchsetEdits []*corev1.FileEdit, runLocalCI, noLocalCI bool) ([]*corev1.BundledCheckRun, error) {
			return auto.ResolveBundledCheckRuns(r.asApp(), ctx, opts, ws, cacheBaseCommitID, cacheEdits, patchsetEdits, runLocalCI, noLocalCI)
		},
		ReportFailingChecks: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, opts clibase.Options, res *corev1.SubmitStackResponse) {
			auto.ReportFailingChecks(r.asApp(), r.autoDeps(), ctx, conn, cfg, opts, res)
		},
		ReportSingleFailingCheck: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, opts clibase.Options, changesetID, blockedReason string) {
			auto.ReportSingleFailingCheck(r.asApp(), r.autoDeps(), ctx, conn, cfg, opts, changesetID, blockedReason)
		},
		NewCheckDaemonWatch: func(out io.Writer) changeset.CheckDaemonWatcher {
			return auto.NewCheckDaemonWatch(out, authContext)
		},
		StartChangesetPushWakeup: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, changesetID string) (<-chan struct{}, func()) {
			return auto.StartChangesetPushWakeup(r.asApp(), r.autoDeps(), ctx, conn, cfg, changesetID)
		},
		PrintCheckRunLogTail: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, run *corev1.CheckRun) {
			auto.PrintCheckRunLogTail(r.asApp(), r.autoDeps(), ctx, conn, cfg, run)
		},
		WorkspaceRequiredChecksForChangeset: r.workspaceRequiredChecksForChangeset,
		FilterDiffPaths:                     history.FilterDiffPaths,
		FilterUnifiedDiffByPaths:            history.FilterUnifiedDiffByPaths,
		PrintPathListColor:                  history.PrintPathListColor,
		PrintUnifiedDiffStatColor:           history.PrintUnifiedDiffStatColor,
		CompactUnifiedDiff:                  history.CompactUnifiedDiff,
		MaterializeWorkspaceSnapshot: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, snapshot BaseSnapshot) error {
			return stackcmd.MaterializeWorkspaceSnapshot(r.asApp(), r.stackDeps(), ctx, conn, cfg, ws, snapshot)
		},
		MaterializeSnapshotDeltaAt: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, root string, currentBase, targetSnapshot BaseSnapshot, pathsToMaterialize map[string]bool) error {
			return stackcmd.MaterializeSnapshotDeltaAt(r.asApp(), r.stackDeps(), ctx, conn, cfg, ws, root, currentBase, targetSnapshot, pathsToMaterialize)
		},
		RunWorkspaceSync: func(ctx context.Context, opts clibase.Options, mergeStrategy string) error {
			return workspacecmd.RunSync(r.asApp(), r.workspaceDeps(), ctx, opts, mergeStrategy)
		},
		PrepareModifySync: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, state WorkspaceState, oldBaseCommitID, newBaseCommitID string, excludePatterns []string, landedAncestorEdits []*corev1.FileEdit) (changeset.ModifySyncPrepared, error) {
			root, err := r.workspaceRoot()
			if err != nil {
				return changeset.ModifySyncPrepared{}, err
			}
			wDeps := r.workspaceDeps()
			lazy, err := r.currentLazyWorkspace()
			if err != nil {
				return changeset.ModifySyncPrepared{}, err
			}
			var (
				metaStore *WorkspaceMetadataStore
				base      BaseSnapshot
				driver    workspacecmd.SyncDriver
			)
			if lazy != nil {
				if oldBaseCommitID == lazy.BaseCommit() {
					oldManifest, merr := lazy.BaseManifest()
					if merr != nil {
						return changeset.ModifySyncPrepared{}, merr
					}
					base = manifestSnapshot(oldManifest)
				} else {
					base, err = r.readBaseSnapshot()
					if err != nil {
						return changeset.ModifySyncPrepared{}, err
					}
				}
				metaStore = &WorkspaceMetadataStore{r: r, Config: ws, State: state, Snapshot: base}
				driver = workspacecmd.NewLazySyncDriver(r.asApp(), wDeps, r.workspaceLazyHandle(lazy))
			} else {
				metaStore, err = r.openWorkspaceMetadataStore()
				if err != nil {
					return changeset.ModifySyncPrepared{}, err
				}
				ws, state, base = metaStore.Config, metaStore.State, metaStore.Snapshot
				driver = workspacecmd.NewEagerSyncDriver(r.asApp(), wDeps, root)
			}
			callCtx := authContext(ctx, cfg)
			repo := corev1.NewRepositoryServiceClient(conn)
			current, err := driver.WorkingFiles(ctx, conn, cfg, ws, base)
			if err != nil {
				return changeset.ModifySyncPrepared{}, err
			}
			planBase := base
			if len(landedAncestorEdits) > 0 {
				clonedFiles := make(map[string]BaseSnapshotFile, len(base.Files))
				for k, v := range base.Files {
					clonedFiles[k] = v
				}
				planBase = BaseSnapshot{CommitID: base.CommitID, Files: clonedFiles}
				if err := worktree.ApplyFileEditsToSnapshot(ws, &planBase, landedAncestorEdits); err != nil {
					return changeset.ModifySyncPrepared{}, err
				}
			}
			cache, err := r.objectCache()
			if err != nil {
				return changeset.ModifySyncPrepared{}, err
			}
			remoteFiles, err := driver.RemoteFiles(ctx, callCtx, conn, cfg, repo, ws, newBaseCommitID)
			if err != nil {
				return changeset.ModifySyncPrepared{}, err
			}
			plan := workspacecmd.BuildSyncPlan(oldBaseCommitID, newBaseCommitID, planBase, current, remoteFiles)
			blobClient := corev1.NewBlobServiceClient(conn)
			sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
			if err := workspacecmd.PrefetchSyncPlanBlobs(callCtx, repo, blobClient, sliceRef, cache, oldBaseCommitID, newBaseCommitID, planBase, remoteFiles, plan, driver.IsLazy()); err != nil {
				return changeset.ModifySyncPrepared{}, err
			}
			if err := workspacecmd.ApplySyncMergeStrategy(callCtx, repo, cache, oldBaseCommitID, newBaseCommitID, workspacecmd.DefaultSyncMergeStrategy, planBase, current, remoteFiles, &plan); err != nil {
				return changeset.ModifySyncPrepared{}, err
			}
			remoteSnapshot := BaseSnapshot{CommitID: newBaseCommitID, Files: remoteBaseSnapshotFiles(remoteFiles)}
			conflictRoot := ""
			if !driver.IsLazy() {
				conflictRoot = root
			}
			edits, err := workspacecmd.BuildSyncChangesetEdits(callCtx, repo, blobClient, sliceRef, cache, conflictRoot, oldBaseCommitID, newBaseCommitID, planBase, current, remoteFiles, remoteSnapshot, plan)
			if err != nil {
				return changeset.ModifySyncPrepared{}, err
			}
			if len(excludePatterns) > 0 {
				edits = worktree.FilterExcludedWorkspaceEdits(ws, worktree.Edits{Edits: edits}, excludePatterns).Edits
			}
			return changeset.ModifySyncPrepared{
				Edits:     edits,
				Conflicts: plan.Conflicts,
				Commit: func(commitCtx context.Context, updatedWS WorkspaceConfig, updatedState WorkspaceState, patchsetID string, conflicts []WorkspaceConflict) error {
					cCallCtx := authContext(commitCtx, cfg)
					if err := driver.ApplySyncPlan(commitCtx, cCallCtx, repo, cache, updatedWS, oldBaseCommitID, newBaseCommitID, planBase, current, remoteFiles, plan, false, false); err != nil {
						return err
					}
					conflictUpdate := &WorkspaceConflictState{}
					if len(conflicts) > 0 {
						conflictUpdate = &WorkspaceConflictState{
							OldBaseCommitID: oldBaseCommitID,
							NewBaseCommitID: newBaseCommitID,
							ChangesetID:     updatedState.CurrentChangesetID,
							PatchsetID:      patchsetID,
							Conflicts:       conflicts,
						}
					}
					return metaStore.CommitBase(updatedWS, updatedState, remoteSnapshot, conflictUpdate)
				},
			}, nil
		},
	}
}

var readStackBaseSnapshot = func(r Runner) (BaseSnapshot, error) {
	return r.readBaseSnapshot()
}

func (r Runner) stackDeps() stackcmd.Deps {
	return stackcmd.Deps{
		WorktreeHost:                r.worktreeHost,
		AuthContext:                 authContext,
		ObjectCache:                 r.objectCache,
		LoadLocalState:              r.loadLocalState,
		WorkspaceRoot:               r.workspaceRoot,
		ReadWorkspaceState:          r.readWorkspaceState,
		WriteWorkspaceState:         r.writeWorkspaceState,
		WriteWorkspaceConfig:        r.writeWorkspaceConfig,
		ReadBaseSnapshot:            r.readBaseSnapshot,
		ReadStackBaseSnapshot:       func() (BaseSnapshot, error) { return readStackBaseSnapshot(r) },
		WriteBaseSnapshot:           r.writeBaseSnapshot,
		ReadWorkspaceConflictState:  r.readWorkspaceConflictState,
		WriteWorkspaceConflictState: r.writeWorkspaceConflictState,
		ClearWorkspaceConflictState: r.clearWorkspaceConflictState,
		CommitWorkspaceBase: func(ws WorkspaceConfig, state WorkspaceState, snapshot BaseSnapshot, conflicts *WorkspaceConflictState) error {
			return (&WorkspaceMetadataStore{r: r}).CommitBase(ws, state, snapshot, conflicts)
		},
		CurrentLazyWorkspace: func() (*stackcmd.LazyHandle, error) {
			lw, err := r.currentLazyWorkspace()
			if err != nil || lw == nil {
				return nil, err
			}
			return &stackcmd.LazyHandle{BaseCommit: lw.BaseCommit(), Raw: lw}, nil
		},
		FetchEditsSnapshotAllowOffline: func(h *stackcmd.LazyHandle) (*stackcmd.LazyEditsSnapshot, error) {
			lw, _ := h.Raw.(*lazyWorkspace)
			snap, err := lw.FetchEditsSnapshotAllowOffline()
			if err != nil {
				return nil, err
			}
			return &stackcmd.LazyEditsSnapshot{LiveMount: snap.LiveMount, Raw: snap}, nil
		},
		FetchEditsSnapshot: func(h *stackcmd.LazyHandle) (*stackcmd.LazyEditsSnapshot, error) {
			lw, _ := h.Raw.(*lazyWorkspace)
			snap, err := lw.FetchEditsSnapshot()
			if err != nil {
				return nil, err
			}
			return &stackcmd.LazyEditsSnapshot{LiveMount: snap.LiveMount, Raw: snap}, nil
		},
		ReportedEditsAgainstAncestors: func(ctx context.Context, h *stackcmd.LazyHandle, ws WorkspaceConfig, snap *stackcmd.LazyEditsSnapshot, ancestorEdits []*corev1.FileEdit) (worktree.Edits, error) {
			lw, _ := h.Raw.(*lazyWorkspace)
			rawSnap, _ := snap.Raw.(*lazyEditsSnapshot)
			return reportedEditsAgainstAncestorsFromSnapshot(ctx, lw, ws, rawSnap, ancestorEdits)
		},
		LazyFileEditsDiff: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, h *stackcmd.LazyHandle, newManifest *lazyfs.Manifest, edits []*corev1.FileEdit) (map[string]*lazyfs.BaseEntry, error) {
			lw, _ := h.Raw.(*lazyWorkspace)
			return r.lazyFileEditsDiff(ctx, conn, cfg, ws, lw, newManifest, edits)
		},
		SwitchLazyWorkspaceWithDiff: func(ctx context.Context, h *stackcmd.LazyHandle, ws WorkspaceConfig, newManifest *lazyfs.Manifest, diff map[string]*lazyfs.BaseEntry, opts stackcmd.LazySwitchOptions) error {
			lw, _ := h.Raw.(*lazyWorkspace)
			var rawSnap *lazyEditsSnapshot
			if opts.EditsSnap != nil {
				rawSnap, _ = opts.EditsSnap.Raw.(*lazyEditsSnapshot)
			}
			return r.switchLazyWorkspaceWithDiff(ctx, lw, ws, newManifest, diff, lazySwitchOptions{EditsSnap: rawSnap})
		},
		SwitchLazyWorkspace: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, h *stackcmd.LazyHandle, newManifest *lazyfs.Manifest, snapshot BaseSnapshot) error {
			lw, _ := h.Raw.(*lazyWorkspace)
			return r.switchLazyWorkspace(ctx, conn, cfg, ws, lw, newManifest, snapshot)
		},
		CurrentPatchsetChecks: func(ctx context.Context, conn *grpc.ClientConn, changesetID, patchsetID string) []stackcmd.CheckOutput {
			checks := changeset.CurrentPatchsetChecks(ctx, conn, changesetID, patchsetID)
			out := make([]stackcmd.CheckOutput, len(checks))
			for i, c := range checks {
				out[i] = stackcmd.CheckOutput{
					Name:   c.Name,
					Status: c.Status,
					RunID:  c.RunID,
					Daemon: c.Daemon,
				}
			}
			return out
		},
	}
}

func (r Runner) workspaceLazyHandle(lw *lazyWorkspace) *workspacecmd.LazyHandle {
	if lw == nil {
		return nil
	}
	return &workspacecmd.LazyHandle{
		ID:         lw.ID,
		Root:       lw.Root,
		Rec:        lw.Rec,
		BaseCommit: lw.BaseCommit(),
		LazyTree:   lw.Rec.LazyTree,
		Manifest:   lw.Manifest,
		Raw:        lw,
	}
}

func (r Runner) workspaceDeps() workspacecmd.Deps {
	return workspacecmd.Deps{
		WithDir: func(dir string) (clibase.App, workspacecmd.Deps) {
			sub := r
			sub.Dir = dir
			return sub.asApp(), sub.workspaceDeps()
		},
		WorktreeHost:         r.worktreeHost,
		AuthContext:          authContext,
		DialServerLazy:       r.dialServerLazy,
		ObjectCache:          r.objectCache,
		ResolveSliceRefInput: r.resolveSliceRefInput,
		CommitWorkspaceBase: func(ws WorkspaceConfig, state WorkspaceState, snapshot BaseSnapshot, conflicts *WorkspaceConflictState) error {
			return (&WorkspaceMetadataStore{r: r}).CommitBase(ws, state, snapshot, conflicts)
		},
		ReadWorkspaceConflictState: r.readWorkspaceConflictState,
		MaterializeWorkspaceSnapshot: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, snapshot BaseSnapshot) error {
			return stackcmd.MaterializeWorkspaceSnapshot(r.asApp(), r.stackDeps(), ctx, conn, cfg, ws, snapshot)
		},
		MaterializeSnapshotDeltaAt: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, root string, fromSnapshot, toSnapshot BaseSnapshot, onlyPaths map[string]bool) error {
			return stackcmd.MaterializeSnapshotDeltaAt(r.asApp(), r.stackDeps(), ctx, conn, cfg, ws, root, fromSnapshot, toSnapshot, onlyPaths)
		},
		CollectPathOverlapWarnings: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, sliceRef *corev1.SliceRef, targetPaths, excludeChangesetIDs []string) []workspacecmd.OverlapWarningOutput {
			warnings := r.collectPathOverlapWarnings(ctx, conn, cfg, sliceRef, targetPaths, excludeChangesetIDs)
			out := make([]workspacecmd.OverlapWarningOutput, len(warnings))
			for i, w := range warnings {
				out[i] = workspacecmd.OverlapWarningOutput{
					Kind:         w.Kind,
					ID:           w.ID,
					Owner:        w.Owner,
					Pattern:      w.Pattern,
					Message:      w.Message,
					ExpiresAt:    w.ExpiresAt,
					MatchedPaths: w.MatchedPaths,
					Summary:      w.Summary,
				}
			}
			return out
		},
		RunInitLazyWithChangeset: r.runInitLazyWithChangeset,
		TrustWorkspaceHooks: func(ctx context.Context, dir string) ([]string, error) {
			sub := r
			sub.Dir = dir
			return hookscmd.TrustWorkspaceBaseHooks(sub.asApp(), sub.hooksDeps(), ctx, dir)
		},
		CurrentLazyWorkspace: func() (*workspacecmd.LazyHandle, error) {
			lw, err := r.currentLazyWorkspace()
			if err != nil || lw == nil {
				return nil, err
			}
			return r.workspaceLazyHandle(lw), nil
		},
		LazyWorkspaceAt:      r.lazyWorkspaceAt,
		MountRecords:         r.mountRecords,
		UnmountLazyWorkspace: r.unmountLazyWorkspace,
		IsMounted:            isMounted,
		CallMountDaemon:      r.callMountDaemon,
		MountStateDir:        r.mountStateDir,
		MountGsDir:           r.mountGsDir,
		MountManifestPath:    r.mountManifestPath,
		LoadMountManifest:    r.loadMountManifest,
		FetchEditsSnapshot: func(h *workspacecmd.LazyHandle) (*workspacecmd.LazyEditsSnapshot, error) {
			lw, _ := h.Raw.(*lazyWorkspace)
			snap, err := lw.FetchEditsSnapshot()
			if err != nil {
				return nil, err
			}
			return &workspacecmd.LazyEditsSnapshot{
				Raw:        snap.Raw,
				BaseCommit: snap.BaseCommit,
				BaseFiles:  snap.BaseFiles,
				BaseDigest: snap.BaseDigest,
				LiveMount:  snap.LiveMount,
				Reported:   snap.Reported,
				RawSnap:    snap,
			}, nil
		},
		SetLazyEditsCache: func(h *workspacecmd.LazyHandle, snap *workspacecmd.LazyEditsSnapshot) {
			lw, _ := h.Raw.(*lazyWorkspace)
			if lw == nil {
				return
			}
			if snap == nil {
				lw.EditsCache = nil
				return
			}
			if rawSnap, ok := snap.RawSnap.(*lazyEditsSnapshot); ok && rawSnap != nil {
				lw.EditsCache = rawSnap
				return
			}
			lw.EditsCache = &lazyEditsSnapshot{
				Raw:        snap.Raw,
				BaseCommit: snap.BaseCommit,
				BaseFiles:  snap.BaseFiles,
				BaseDigest: snap.BaseDigest,
				LiveMount:  snap.LiveMount,
				Reported:   snap.Reported,
			}
		},
		ReportedEditsFromSnapshot: func(ctx context.Context, h *workspacecmd.LazyHandle, ws WorkspaceConfig, snap *workspacecmd.LazyEditsSnapshot) (*worktree.Edits, error) {
			lw, _ := h.Raw.(*lazyWorkspace)
			var rawSnap *lazyEditsSnapshot
			if snap != nil {
				if existing, ok := snap.RawSnap.(*lazyEditsSnapshot); ok && existing != nil {
					rawSnap = existing
				} else {
					rawSnap = &lazyEditsSnapshot{
						Raw:        snap.Raw,
						BaseCommit: snap.BaseCommit,
						BaseFiles:  snap.BaseFiles,
						BaseDigest: snap.BaseDigest,
						LiveMount:  snap.LiveMount,
						Reported:   snap.Reported,
					}
				}
			}
			rep, err := reportedEditsFromSnapshot(ctx, lw, ws, rawSnap)
			if err == nil && snap != nil && rawSnap != nil {
				snap.Reported = rawSnap.Reported
			}
			return rep, err
		},
		LazyBaseManifest: func(h *workspacecmd.LazyHandle) (*lazyfs.Manifest, error) {
			lw, _ := h.Raw.(*lazyWorkspace)
			return lw.BaseManifest()
		},
		LazyListingAt: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, h *workspacecmd.LazyHandle, commitID string) (*lazyfs.Manifest, error) {
			lw, _ := h.Raw.(*lazyWorkspace)
			return r.lazyListingAt(ctx, conn, cfg, lw, commitID)
		},
		RebaseLazyWorkspace: func(h *workspacecmd.LazyHandle, newManifest *lazyfs.Manifest, resolve func(edit lazyfs.Edit) mountd.Resolution) (mountd.ControlReply, error) {
			lw, _ := h.Raw.(*lazyWorkspace)
			return r.rebaseLazyWorkspace(lw, newManifest, resolve)
		},
		SwitchLazyWorkspace: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, h *workspacecmd.LazyHandle, newManifest *lazyfs.Manifest, snapshot BaseSnapshot) error {
			lw, _ := h.Raw.(*lazyWorkspace)
			return r.switchLazyWorkspace(ctx, conn, cfg, ws, lw, newManifest, snapshot)
		},
	}
}

func (r Runner) shellDeps() shell.Deps {
	return shell.Deps{
		PersonalHomeSlice: fscmd.PersonalHomeSlice,
		NewMutator: func(s clibase.Session, target *corev1.Slice) remoteshell.Mutator {
			return &shellMutatorAdapter{
				runner:  r,
				session: s,
				slice:   target,
			}
		},
	}
}

type shellMutatorAdapter struct {
	runner  Runner
	session clibase.Session
	slice   *corev1.Slice
}

func (a *shellMutatorAdapter) WriteFile(ctx context.Context, globalPath string, data []byte) (remoteshell.MutationResult, error) {
	cleaned, err := fscmd.NormalizeMutationPath(a.slice, globalPath)
	if err != nil {
		return remoteshell.MutationResult{}, err
	}
	edit, err := fscmd.UploadFileEdit(a.session.AuthCtx(ctx), a.session.Blob(), a.slice.Ref, cleaned, data)
	if err != nil {
		return remoteshell.MutationResult{}, err
	}
	return a.Apply(ctx, "write", []*corev1.FileEdit{edit})
}

func (a *shellMutatorAdapter) Apply(ctx context.Context, operation string, edits []*corev1.FileEdit) (remoteshell.MutationResult, error) {
	var captured strings.Builder
	sub := a.runner
	sub.Stdout = &captured
	sess := newSession(sub, a.session.Config(), a.session.Conn(), a.session.AuthCtx(ctx))
	m := fscmd.NewMutator(sub.asApp(), sub.fsDeps(), sess, a.slice)
	if err := m.Apply(ctx, clibase.Options{Quiet: true}, operation, edits, false); err != nil {
		return remoteshell.MutationResult{}, err
	}
	last := m.Last()
	return remoteshell.MutationResult{
		Changeset:      last.Changeset,
		ChangesetURL:   last.ChangesetURL,
		NewRefCommitID: last.NewRefCommitID,
	}, nil
}

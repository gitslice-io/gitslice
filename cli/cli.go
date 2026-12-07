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
	"gitslice.io/gitslice/cli/internal/cmd/checkpoint"
	"gitslice.io/gitslice/cli/internal/cmd/claims"
	"gitslice.io/gitslice/cli/internal/cmd/configcmd"
	"gitslice.io/gitslice/cli/internal/cmd/contextcmd"
	"gitslice.io/gitslice/cli/internal/cmd/doctor"
	"gitslice.io/gitslice/cli/internal/cmd/feedback"
	fscmd "gitslice.io/gitslice/cli/internal/cmd/fs"
	"gitslice.io/gitslice/cli/internal/cmd/group"
	"gitslice.io/gitslice/cli/internal/cmd/history"
	hookscmd "gitslice.io/gitslice/cli/internal/cmd/hooks"
	"gitslice.io/gitslice/cli/internal/cmd/importcmd"
	"gitslice.io/gitslice/cli/internal/cmd/intent"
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
	"gitslice.io/gitslice/cli/internal/cmd/tag"
	"gitslice.io/gitslice/cli/internal/cmd/upgrade"
	"gitslice.io/gitslice/cli/internal/remoteshell"
	"gitslice.io/gitslice/cli/internal/runnerd"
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
	importDeps := r.importDeps()
	addGroup(groupQuickFS,
		fscmd.NewCommand(app, opts, r.fsDeps()),
		shell.NewCommand(app, opts, r.shellDeps()),
		browse.NewCommand(app, opts, browse.Deps{AuthContext: authContext}),
		importcmd.NewImportCommand(app, opts, importDeps),
		importcmd.NewMigrateCommand(app, opts, importDeps),
	)
	addGroup(groupWorkspace, r.workspaceCommands(opts)...)
	addGroup(groupWorkspace, mountcmd.NewCommands(app, opts, r.mountDeps())...)
	addGroup(groupWorkspace, r.statusCommands(opts)...)
	addGroup(groupWorkspace, history.NewCommands(app, opts, r.historyDeps())...)
	addGroup(groupWorkspace, auto.NewCICommand(app, opts, r.autoDeps()))
	addGroup(groupWorkspace, blame.NewCommand(app, opts))
	addGroup(groupWorkspace, search.NewCommand(app, opts))
	addGroup(groupWorkspace, hookscmd.NewCommand(app, opts, r.hooksDeps()))
	addGroup(groupChangesets, r.stackCommands(opts)...)
	addGroup(groupChangesets,
		r.changesetCommand(opts),
		intent.NewCommand(app, opts, intent.Deps{}),
		tag.NewCommand(app, opts),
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
		WaitForChangesetPublished: r.waitForChangesetPublished,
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
			return sub.runWorkspaceInit(ctx, opts, sliceRef, "")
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
			loaded, err := r.loadWorkspaceEdits(ctx, conn, cfg, ws, state)
			if err != nil {
				return history.LocalEdits{}, err
			}
			return history.LocalEdits{
				Base:    loaded.base,
				Edits:   loaded.edits,
				Current: loaded.current,
			}, nil
		},
		ReadWorkingFile: readWorkingFile,
		ShowChangeset:   r.runShowChangeset,
		DiffChangeset:   r.runChangesetDiff,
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

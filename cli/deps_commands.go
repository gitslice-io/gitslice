package cli

import (
	"context"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/cmd/auth"
	"gitslice.io/gitslice/cli/internal/cmd/browse"
	"gitslice.io/gitslice/cli/internal/cmd/cache"
	"gitslice.io/gitslice/cli/internal/cmd/changeset"
	"gitslice.io/gitslice/cli/internal/cmd/contextcmd"
	"gitslice.io/gitslice/cli/internal/cmd/doctor"
	fscmd "gitslice.io/gitslice/cli/internal/cmd/fs"
	"gitslice.io/gitslice/cli/internal/cmd/history"
	hookscmd "gitslice.io/gitslice/cli/internal/cmd/hooks"
	"gitslice.io/gitslice/cli/internal/cmd/importcmd"
	"gitslice.io/gitslice/cli/internal/cmd/mcp"
	"gitslice.io/gitslice/cli/internal/cmd/runner"
	"gitslice.io/gitslice/cli/internal/cmd/schema"
	"gitslice.io/gitslice/cli/internal/cmd/secret"
	"gitslice.io/gitslice/cli/internal/cmd/shell"
	"gitslice.io/gitslice/cli/internal/cmd/skill"
	"gitslice.io/gitslice/cli/internal/cmd/slice"
	"gitslice.io/gitslice/cli/internal/cmd/upgrade"
	"gitslice.io/gitslice/cli/internal/cmd/workflow"
	workspacecmd "gitslice.io/gitslice/cli/internal/cmd/workspace"
	"gitslice.io/gitslice/cli/internal/remoteshell"
	"gitslice.io/gitslice/cli/internal/runnerd"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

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
			commitID := homeSlice.GetHeadCommitId()
			if commitID == "" {
				refResp, err := repoClient.GetRef(s.Ctx(), &corev1.GetRefRequest{
					RefName: model.DefaultTargetRef,
					Slice:   homeSlice.GetRef(),
				})
				if err != nil {
					return err
				}
				commitID = refResp.GetCommitId()
			}
			var edits []*corev1.FileEdit
			for _, p := range includedPaths {
				_, resolveErr := repoClient.ResolvePath(s.Ctx(), &corev1.ResolvePathRequest{
					CommitId: commitID,
					Path:     p,
					Slice:    homeSlice.GetRef(),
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

func (r Runner) workflowDeps() workflow.Deps {
	return workflow.Deps{
		AuthContext: authContext,
		EvaluateConfigValidation: func(ctx context.Context, opts clibase.Options, params workflow.ConfigValidateParams) (workflow.ConfigValidateResult, error) {
			cfgOut, err := doctor.EvaluateConfigValidation(r.asApp(), r.doctorDeps(), ctx, opts, doctor.ConfigValidateParams{
				Targets:      params.Targets,
				Severity:     params.Severity,
				Target:       params.Target,
				StrictServer: params.StrictServer,
				Kind:         params.Kind,
				WorkflowMode: params.WorkflowMode,
			})
			if err != nil {
				return workflow.ConfigValidateResult{}, err
			}
			files := make([]workflow.ConfigValidateFile, 0, len(cfgOut.Files))
			for _, f := range cfgOut.Files {
				issues := make([]workflow.ConfigValidateIssue, 0, len(f.Issues))
				for _, iss := range f.Issues {
					issues = append(issues, workflow.ConfigValidateIssue{
						Severity: iss.Severity,
						Message:  iss.Message,
						Source:   iss.Source,
					})
				}
				files = append(files, workflow.ConfigValidateFile{
					Path:            f.Path,
					Valid:           f.Valid,
					EntryCount:      f.EntryCount,
					Entries:         f.Entries,
					ServerValidated: f.ServerValidated,
					ServerWarning:   f.ServerWarning,
					Issues:          issues,
				})
			}
			return workflow.ConfigValidateResult{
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
		LandChangeset: func(ctx context.Context, opts clibase.Options, changesetID string, landOpts workflow.LandRelandOptions) (workflow.LandRelandResult, error) {
			out, err := changeset.RunLandEntry(r.asApp(), r.changesetDeps(), ctx, opts, changesetID, changeset.LandOptions{
				NoPush:         true,
				Wait:           landOpts.Wait,
				NoWatch:        landOpts.NoWatch,
				WatchTimeout:   landOpts.WatchTimeout,
				AutoMerge:      landOpts.AutoMerge,
				WaitForChecks:  true,
				SuppressOutput: landOpts.SuppressOutput,
			})
			return workflow.LandRelandResult{
				ID:            out.ID,
				ChangesetID:   out.ChangesetID,
				Changeset:     out.Changeset,
				State:         out.State,
				Position:      out.Position,
				CommitID:      out.CommitID,
				TargetRef:     out.TargetRef,
				FailureReason: out.FailureReason,
				LastError:     out.LastError,
				WebURL:        out.WebURL,
			}, err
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
		CollectPathOverlapWarnings: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, sliceRef *corev1.SliceRef, targetPaths, excludeChangesetIDs []string) []history.OverlapWarningOutput {
			warnings := r.collectPathOverlapWarnings(ctx, conn, cfg, sliceRef, targetPaths, excludeChangesetIDs)
			out := make([]history.OverlapWarningOutput, len(warnings))
			for i, w := range warnings {
				out[i] = history.OverlapWarningOutput{
					Kind:         w.Kind,
					ID:           w.ID,
					Owner:        w.Owner,
					Message:      w.Message,
					MatchedPaths: w.MatchedPaths,
					Summary:      w.Summary,
				}
			}
			return out
		},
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

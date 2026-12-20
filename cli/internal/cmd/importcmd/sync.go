package importcmd

import (
	"context"
	"fmt"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type importRunOptions struct {
	Source        string
	MountPath     string
	SliceRef      string
	ExplicitSlice *corev1.SliceRef
	Mode          string
	MaxCommits    int
	Resume        bool
	Retries       int
	Local         bool
	BatchSize     int
	DryRun        bool
	Force         bool
	CacheDir      string
	NoCache       bool
	Follow        bool
}

func runImportSync(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	opts clibase.Options,
	rawTarget string,
	syncOpts importRunOptions,
	modeChanged bool,
) error {
	cfg, err := app.ReadUserConfig()
	if err != nil {
		return err
	}
	conn, err := deps.dialStream(app, ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := deps.authContext(ctx, cfg)

	targetMount, targetSlice, err := parseSyncTarget(callCtx, cfg, conn, deps, rawTarget)
	if err != nil {
		return err
	}

	repoClient := corev1.NewRepositoryServiceClient(conn)
	status, err := repoClient.GetGitImportStatus(callCtx, &corev1.GetGitImportStatusRequest{
		MountPath: targetMount,
		Slice:     targetSlice,
		TargetRef: model.DefaultTargetRef,
	})
	if err != nil {
		if grpcstatus.Code(err) == codes.Unimplemented {
			return clibase.UserError(
				"unsupported_server",
				"this server does not support GetGitImportStatus yet",
				"Run gs import <url> --mount <path> --local --resume directly, or upgrade the server.",
			)
		}
		return err
	}
	if !status.GetFound() {
		suggestedMount := status.GetMountPath()
		if suggestedMount == "" {
			suggestedMount = targetMount
		}
		if suggestedMount == "" && targetSlice != nil {
			suggestedMount = "/" + targetSlice.GetAccount() + "/" + targetSlice.GetSlice()
		}
		if suggestedMount == "" {
			suggestedMount = "/account/repo"
		}
		return clibase.UserError(
			"no_prior_import",
			fmt.Sprintf("no prior Git import found for %s", strings.TrimSpace(rawTarget)),
			fmt.Sprintf("Import the repository first with: gs import <git-url> --mount %s --deep --local", clibase.FormatDepotPath(suggestedMount)),
		)
	}

	source := strings.TrimSpace(syncOpts.Source)
	if source == "" {
		source = strings.TrimSpace(status.GetSource())
	}
	if source == "" {
		return clibase.UserError(
			"missing_source",
			fmt.Sprintf("prior Git import for %s has no recorded source URL", strings.TrimSpace(rawTarget)),
			"Re-run with --source <git-url> to specify the repository URL.",
		)
	}

	mountPath := strings.TrimSpace(status.GetMountPath())
	if mountPath == "" {
		mountPath = targetMount
	}
	if mountPath == "" && targetSlice != nil {
		mountPath = "/" + targetSlice.GetAccount() + "/" + targetSlice.GetSlice()
	}

	mode := strings.ToLower(strings.TrimSpace(syncOpts.Mode))
	if !modeChanged || mode == "" {
		if statusMode := strings.ToLower(strings.TrimSpace(status.GetMode())); statusMode != "" {
			mode = statusMode
		} else {
			mode = "deep"
		}
	}

	sliceRef := ""
	if status.GetAuthoringSlice() != nil && status.GetAuthoringSlice().GetAccount() != "" && status.GetAuthoringSlice().GetSlice() != "" {
		sliceRef = clibase.SliceRefLabel(status.GetAuthoringSlice())
	} else if targetSlice != nil {
		sliceRef = clibase.SliceRefLabel(targetSlice)
	}

	runOpts := syncOpts
	runOpts.Source = source
	runOpts.MountPath = mountPath
	runOpts.SliceRef = sliceRef
	runOpts.ExplicitSlice = targetSlice
	runOpts.Mode = mode

	if runOpts.Local {
		return runLocalGitImportWithConn(app, deps, ctx, callCtx, cfg, conn, opts, runOpts, status)
	}
	return runImportGitRepositoryWithConn(app, deps, ctx, callCtx, cfg, conn, opts, runOpts, status)
}

func parseSyncTarget(
	ctx context.Context,
	cfg workspace.UserConfig,
	conn *grpc.ClientConn,
	deps Deps,
	rawTarget string,
) (mountPath string, sliceRef *corev1.SliceRef, err error) {
	trimmed := strings.TrimSpace(rawTarget)
	if trimmed == "" {
		return "", nil, clibase.UserError("invalid_target", "slice or mount path is required", "Pass a slice (e.g. acme/repo) or mount path (e.g. //acme/repo).")
	}
	if strings.HasPrefix(trimmed, "/") {
		canonical, err := paths.Canonical(trimmed)
		if err != nil {
			return "", nil, clibase.UserError("invalid_mount", "invalid mount path "+trimmed, "Pass a slice (e.g. acme/repo) or mount path (e.g. //acme/repo).")
		}
		return canonical, nil, nil
	}
	ref, err := deps.resolveSliceRefInput(ctx, cfg, conn, trimmed)
	if err != nil {
		return "", nil, err
	}
	return "", ref, nil
}

func fetchGitImportStatusBestEffort(
	ctx context.Context,
	repoClient corev1.RepositoryServiceClient,
	mountPath string,
	sliceRef *corev1.SliceRef,
) (*corev1.GetGitImportStatusResponse, error) {
	if repoClient == nil {
		return nil, nil
	}
	res, err := repoClient.GetGitImportStatus(ctx, &corev1.GetGitImportStatusRequest{
		MountPath: mountPath,
		Slice:     sliceRef,
		TargetRef: model.DefaultTargetRef,
	})
	if err != nil {
		if grpcstatus.Code(err) == codes.Unimplemented || grpcstatus.Code(err) == codes.NotFound {
			return nil, nil
		}
		return nil, err
	}
	return res, nil
}

type existingImportInfo struct {
	Found            bool
	HasExistingFiles bool
	ExistingFiles    int32
	Source           string
	MountPath        string
	Slice            *corev1.SliceRef
	LastGitCommitID  string
	Mode             string
}

func existingImportInfoFromStatus(status *corev1.GetGitImportStatusResponse, mountPath string) existingImportInfo {
	if status == nil {
		return existingImportInfo{MountPath: mountPath}
	}
	mp := status.GetMountPath()
	if mp == "" {
		mp = mountPath
	}
	return existingImportInfo{
		Found:            status.GetFound(),
		HasExistingFiles: status.GetHasExistingFiles(),
		Source:           strings.TrimSpace(status.GetSource()),
		MountPath:        mp,
		Slice:            status.GetAuthoringSlice(),
		LastGitCommitID:  strings.TrimSpace(status.GetLastGitCommitId()),
		Mode:             strings.TrimSpace(status.GetMode()),
	}
}

func mergeExistingImportFromBegin(info existingImportInfo, begin *corev1.BeginGitImportResponse) existingImportInfo {
	if begin == nil {
		return info
	}
	if begin.GetHasExistingFiles() || begin.GetExistingMountFileCount() > 0 || len(begin.GetMountedFiles()) > 0 {
		info.HasExistingFiles = true
	}
	if begin.GetExistingMountFileCount() > 0 {
		info.ExistingFiles = begin.GetExistingMountFileCount()
	} else if len(begin.GetMountedFiles()) > 0 && info.ExistingFiles == 0 {
		info.ExistingFiles = int32(len(begin.GetMountedFiles()))
	}
	if s := strings.TrimSpace(begin.GetExistingSource()); s != "" {
		info.Source = s
		info.Found = true
	}
	if sha := strings.TrimSpace(begin.GetLastGitCommitId()); sha != "" {
		info.LastGitCommitID = sha
		info.Found = true
	}
	if begin.GetExistingAuthoringSlice() != nil && info.Slice == nil {
		info.Slice = begin.GetExistingAuthoringSlice()
	}
	if m := strings.TrimSpace(begin.GetExistingMode()); m != "" && info.Mode == "" {
		info.Mode = m
	}
	if mp := strings.TrimSpace(begin.GetMountPath()); mp != "" && info.MountPath == "" {
		info.MountPath = mp
	}
	return info
}

func formatSyncHintTarget(mountPath string, explicitSlice, existingSlice *corev1.SliceRef) string {
	if explicitSlice != nil && explicitSlice.GetAccount() != "" && explicitSlice.GetSlice() != "" && explicitSlice.GetSlice() != "home" {
		return clibase.SliceRefLabel(explicitSlice)
	}
	if canonical, err := paths.Canonical(mountPath); err == nil {
		segs := strings.Split(strings.Trim(canonical, "/"), "/")
		if len(segs) == 2 && segs[1] != "home" {
			return segs[0] + "/" + segs[1]
		}
	}
	if existingSlice != nil && existingSlice.GetAccount() != "" && existingSlice.GetSlice() != "" && existingSlice.GetSlice() != "home" {
		return clibase.SliceRefLabel(existingSlice)
	}
	return clibase.FormatDepotPath(mountPath)
}

func checkPreImportGuard(runOpts importRunOptions, info existingImportInfo) error {
	if runOpts.Force {
		return nil
	}
	hasPrior := info.Found || info.LastGitCommitID != "" || info.Source != ""
	occupied := hasPrior || info.HasExistingFiles
	if !occupied {
		return nil
	}
	// When --resume=false, refuse overwriting an occupied mount or existing import without --force.
	if !runOpts.Resume {
		return existingImportConflictError(
			"refusing to start a fresh import onto an occupied mount without --force",
			runOpts.MountPath,
			runOpts.ExplicitSlice,
			info,
		)
	}
	// When --resume=true and mount already has files with NO prior git_import metadata at all.
	if !hasPrior && info.HasExistingFiles {
		return existingImportConflictError(
			fmt.Sprintf("mount %s already contains files and has no prior Git import history", clibase.FormatDepotPath(runOpts.MountPath)),
			runOpts.MountPath,
			runOpts.ExplicitSlice,
			info,
		)
	}
	// When --resume=true and prior import has a different source repository URL.
	if info.Source != "" && runOpts.Source != "" && normalizeGitSourceURL(info.Source) != normalizeGitSourceURL(runOpts.Source) {
		return existingImportConflictError(
			fmt.Sprintf("mount %s was previously imported from %s, not %s", clibase.FormatDepotPath(runOpts.MountPath), info.Source, runOpts.Source),
			runOpts.MountPath,
			runOpts.ExplicitSlice,
			info,
		)
	}
	return nil
}

func checkPostBeginGuard(runOpts importRunOptions, info existingImportInfo, completedCount, skippedCount int) error {
	if runOpts.Force {
		return nil
	}
	hasPrior := info.Found || info.LastGitCommitID != "" || info.Source != ""
	occupied := hasPrior || info.HasExistingFiles
	if !occupied {
		return nil
	}
	if completedCount == 0 {
		return existingImportConflictError(
			fmt.Sprintf("refusing full re-import onto %s because resume matched 0 prior commits", clibase.FormatDepotPath(runOpts.MountPath)),
			runOpts.MountPath,
			runOpts.ExplicitSlice,
			info,
		)
	}
	if runOpts.Mode == "deep" && runOpts.MaxCommits == 0 && skippedCount == 0 {
		return existingImportConflictError(
			fmt.Sprintf("refusing full re-import onto %s because none of the %d previously imported commit(s) exist in %s", clibase.FormatDepotPath(runOpts.MountPath), completedCount, runOpts.Source),
			runOpts.MountPath,
			runOpts.ExplicitSlice,
			info,
		)
	}
	return nil
}

func existingImportConflictError(message, mountPath string, explicitSlice *corev1.SliceRef, info existingImportInfo) error {
	var details []string
	if info.Source != "" {
		details = append(details, "source="+info.Source)
	}
	if info.Slice != nil && info.Slice.GetAccount() != "" && info.Slice.GetSlice() != "" {
		details = append(details, "slice="+clibase.SliceRefLabel(info.Slice))
	}
	if info.LastGitCommitID != "" {
		details = append(details, "last_git_commit="+clibase.ShortID(info.LastGitCommitID))
	}
	if info.ExistingFiles > 0 {
		details = append(details, fmt.Sprintf("existing_files=%d", info.ExistingFiles))
	}
	fullMsg := message
	if len(details) > 0 {
		fullMsg += " (existing: " + strings.Join(details, ", ") + ")"
	}
	syncTarget := formatSyncHintTarget(mountPath, explicitSlice, info.Slice)
	var hint string
	if info.Found || info.LastGitCommitID != "" || info.Source != "" {
		hint = fmt.Sprintf("Run `gs import sync %s` to sync incrementally, or pass `--force` to overwrite.", syncTarget)
	} else {
		hint = fmt.Sprintf("Import into an empty mount path, or pass `--force` to overwrite existing files at %s.", clibase.FormatDepotPath(mountPath))
	}
	return clibase.UserError("existing_import_conflict", fullMsg, hint)
}

func canUseUpToDateFastPath(resume bool, requestedMode string, status *corev1.GetGitImportStatusResponse) bool {
	if !resume || status == nil || strings.TrimSpace(status.GetLastGitCommitId()) == "" {
		return false
	}
	// Do not skip when upgrading a prior shallow import to deep history.
	if strings.EqualFold(strings.TrimSpace(status.GetMode()), "shallow") && strings.EqualFold(strings.TrimSpace(requestedMode), "deep") {
		return false
	}
	return true
}

func runImportDryRun(
	app clibase.App,
	ctx context.Context,
	callCtx context.Context,
	opts clibase.Options,
	sliceClient corev1.SliceServiceClient,
	authoringSlice *corev1.SliceRef,
	runOpts importRunOptions,
	status *corev1.GetGitImportStatusResponse,
) error {
	info := existingImportInfoFromStatus(status, runOpts.MountPath)
	if err := checkPreImportGuard(runOpts, info); err != nil {
		return err
	}

	quiet := opts.Quiet || opts.JSONOutput()
	stderr := app.Stderr()
	logf := func(format string, args ...any) {
		if !quiet && stderr != nil {
			fmt.Fprintf(stderr, format+"\n", args...)
		}
	}

	remoteHead, defaultBranch, err := resolveGitRemoteHead(ctx, runOpts.Source)
	if err != nil {
		return fmt.Errorf("inspect git remote HEAD for %s: %w", runOpts.Source, err)
	}

	lastGitSHA := ""
	alreadyImported := 0
	if runOpts.Resume && status != nil {
		lastGitSHA = strings.TrimSpace(status.GetLastGitCommitId())
		alreadyImported = int(status.GetImportedCount())
	}

	out := ImportDryRunOutput{
		DryRun:          true,
		Source:          runOpts.Source,
		MountPath:       runOpts.MountPath,
		AuthoringSlice:  clibase.SliceRefLabel(authoringSlice),
		Mode:            runOpts.Mode,
		LastGitCommitID: lastGitSHA,
		RemoteHead:      remoteHead,
		DefaultBranch:   defaultBranch,
	}

	if runOpts.Follow {
		if target, fErr := resolveFollowTargetSlice(callCtx, sliceClient, runOpts.MountPath, runOpts.ExplicitSlice, authoringSlice); fErr == nil {
			out.FollowSlice = clibase.SliceRefLabel(target)
		}
	}

	if canUseUpToDateFastPath(runOpts.Resume, runOpts.Mode, status) && remoteHead == lastGitSHA {
		out.UpToDate = true
		out.NewCommits = 0
		out.AlreadyImported = alreadyImported
		out.TotalCommits = alreadyImported
		if out.TotalCommits == 0 && status != nil && status.GetTotalCommits() > 0 {
			out.TotalCommits = int(status.GetTotalCommits())
		}
	} else if runOpts.Mode == "shallow" {
		out.NewCommits = 1
		out.AlreadyImported = alreadyImported
		out.TotalCommits = alreadyImported + 1
	} else {
		repoDir, cleanup, err := prepareDryRunRepo(ctx, app, runOpts.Source, runOpts.Mode, runOpts.MaxCommits, runOpts.CacheDir, runOpts.NoCache, logf)
		if err != nil {
			return err
		}
		defer cleanup()

		newCount, alreadyCount, totalCount, err := countLocalGitPendingCommits(ctx, repoDir, runOpts.Mode, lastGitSHA, runOpts.MaxCommits)
		if err != nil {
			return fmt.Errorf("count pending git commits: %w", err)
		}
		out.NewCommits = newCount
		if alreadyImported > alreadyCount {
			out.AlreadyImported = alreadyImported
			out.TotalCommits = alreadyImported + newCount
		} else {
			out.AlreadyImported = alreadyCount
			out.TotalCommits = totalCount
		}
		if out.NewCommits == 0 {
			out.UpToDate = true
		}
	}

	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	printDryRunSummary(app.Stdout(), out)
	return nil
}

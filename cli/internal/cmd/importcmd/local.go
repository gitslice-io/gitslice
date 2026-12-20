package importcmd

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/grpccomp"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	grpcstatus "google.golang.org/grpc/status"
)

const (
	defaultLocalImportBatchSize = 250
	maxLocalImportBatchSize     = 1000
	localImportMaxBatchEdits    = 20000
	localImportBlobChunkCount   = 4096
	localImportMaxBlobBytes     = 100 << 20
)

type localImportBlobMeta struct {
	BlobID      string
	ContentHash string
	Size        int64
}

type localImportFile struct {
	Path      string
	GitPath   string
	GitBlobID string
	Mode      uint32
}

type localImportCommitMeta struct {
	Subject     string
	Body        string
	FullMessage string
	AuthorName  string
	AuthorEmail string
	AuthoredAt  string
}

type localImportMountedFile struct {
	ContentHash string
	Mode        uint32
}

type pendingLocalCommit struct {
	gitCommitID    string
	position       int
	meta           localImportCommitMeta
	isInitial      bool
	deleted        []string
	upsertGitPaths []string
	snapshot       map[string]localImportFile
}

type preparedLocalBatch struct {
	commits   []*corev1.ImportGitCommitInput
	firstPos  int
	lastPos   int
	lastGitID string
}

type localGitCommitPair struct {
	position int
	prevID   string
	commitID string
}

func runLocalGitImport(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	opts clibase.Options,
	runOpts importRunOptions,
) error {
	cfg, err := app.ReadUserConfig()
	if err != nil {
		return err
	}
	if runOpts.MountPath == "" {
		return clibase.UserError("missing_mount", "missing import mount path", "Use --mount //account/path, for example --mount //nic/gitslice.")
	}
	conn, err := deps.dialStream(app, ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := deps.authContext(ctx, cfg)
	return runLocalGitImportWithConn(app, deps, ctx, callCtx, cfg, conn, opts, runOpts, nil)
}

func runLocalGitImportWithConn(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	callCtx context.Context,
	cfg workspace.UserConfig,
	conn *grpc.ClientConn,
	opts clibase.Options,
	runOpts importRunOptions,
	prefetchedStatus *corev1.GetGitImportStatusResponse,
) error {
	if runOpts.MountPath == "" {
		return clibase.UserError("missing_mount", "missing import mount path", "Use --mount //account/path, for example --mount //nic/gitslice.")
	}
	mountPath, err := paths.Canonical(runOpts.MountPath)
	if err != nil {
		return clibase.UserError("invalid_mount", "invalid import mount path", "Use --mount //account/path, for example --mount //nic/gitslice.")
	}
	runOpts.MountPath = mountPath

	sliceRefInput := strings.TrimSpace(runOpts.SliceRef)
	userSpecifiedSlice := sliceRefInput != ""
	if sliceRefInput == "" {
		account, err := ImportAccountFromMount(mountPath)
		if err != nil {
			return err
		}
		sliceRefInput = account + "/home"
	}

	mode := strings.ToLower(strings.TrimSpace(runOpts.Mode))
	if mode == "" {
		mode = "shallow"
	}
	if mode != "shallow" && mode != "deep" {
		return clibase.UserError("invalid_mode", "import mode must be shallow or deep", "Pass --mode shallow or --mode deep.")
	}
	runOpts.Mode = mode

	if runOpts.MaxCommits < 0 {
		return clibase.UserError("invalid_max_commits", "max commits must be non-negative", "Use --max-commits 0 for no limit.")
	}
	batchSize := runOpts.BatchSize
	if batchSize <= 0 {
		batchSize = defaultLocalImportBatchSize
	}
	if batchSize > maxLocalImportBatchSize {
		batchSize = maxLocalImportBatchSize
	}

	ref, err := deps.resolveSliceRefInput(callCtx, cfg, conn, sliceRefInput)
	if err != nil {
		return err
	}
	explicitSlice := runOpts.ExplicitSlice
	if explicitSlice == nil && userSpecifiedSlice {
		explicitSlice = ref
		runOpts.ExplicitSlice = ref
	}

	repoClient := corev1.NewRepositoryServiceClient(conn)
	sliceClient := corev1.NewSliceServiceClient(conn)
	blobClient := corev1.NewBlobServiceClient(conn)
	tm := transfer.NewManager(nil, blobClient, ref, nil)

	quiet := opts.Quiet || opts.JSONOutput()
	stderr := app.Stderr()
	var logMu sync.Mutex
	logf := func(format string, args ...any) {
		if !quiet && stderr != nil {
			logMu.Lock()
			fmt.Fprintf(stderr, format+"\n", args...)
			logMu.Unlock()
		}
	}

	status := prefetchedStatus
	if status == nil {
		status, err = fetchGitImportStatusBestEffort(callCtx, repoClient, mountPath, explicitSlice)
		if err != nil {
			return err
		}
	}

	if runOpts.DryRun {
		return runImportDryRun(app, ctx, callCtx, opts, sliceClient, ref, runOpts, status)
	}

	existingInfo := existingImportInfoFromStatus(status, mountPath)
	if err := checkPreImportGuard(runOpts, existingInfo); err != nil {
		return err
	}

	// Fast pre-check before cloning: if resuming and the remote HEAD already
	// matches the last imported Git commit, exit immediately with zero clone.
	if canUseUpToDateFastPath(runOpts.Resume, mode, status) {
		remoteHead, defaultBranch, headErr := resolveGitRemoteHead(ctx, runOpts.Source)
		if headErr == nil && remoteHead != "" && remoteHead == strings.TrimSpace(status.GetLastGitCommitId()) {
			total := int(status.GetImportedCount())
			if total == 0 {
				total = int(status.GetTotalCommits())
			}
			targetRef := status.GetTargetRef()
			if targetRef == "" {
				targetRef = model.DefaultTargetRef
			}
			out := ImportResultOutput{
				Source:          runOpts.Source,
				MountPath:       mountPath,
				Mode:            mode,
				TargetRef:       targetRef,
				FinalCommitID:   status.GetFinalNativeCommitId(),
				NewlyImported:   0,
				Skipped:         total,
				TotalCommits:    total,
				UpToDate:        true,
				LastGitCommitID: remoteHead,
			}
			if runOpts.Follow {
				attachFollowMirrorResult(callCtx, sliceClient, &out, mountPath, runOpts.Source, defaultBranch, explicitSlice, ref, stderr, opts.Quiet)
			}
			if opts.JSONOutput() {
				return app.WriteJSONOutput(opts, out)
			}
			if opts.Quiet {
				return nil
			}
			printImportResultSummary(app.Stdout(), out)
			return nil
		}
	}

	repoDir, importSource, defaultBranch, cleanup, err := prepareLocalImportRepoCached(ctx, app, runOpts.Source, localGitRepoOptions{
		CacheDir:   runOpts.CacheDir,
		NoCache:    runOpts.NoCache,
		Mode:       mode,
		MaxCommits: runOpts.MaxCommits,
	}, logf)
	if err != nil {
		return err
	}
	defer cleanup()

	logf("listing commits...")
	gitCommits, err := localGitSelectedCommits(ctx, repoDir, mode, runOpts.MaxCommits)
	if err != nil {
		return fmt.Errorf("list git commits: %w", err)
	}
	if len(gitCommits) == 0 {
		return clibase.UserError("empty_repo", "git repository has no commits", "Point gs import at a repository with at least one commit.")
	}
	logf("found %d commit(s)", len(gitCommits))

	var beginRes *corev1.BeginGitImportResponse
	if err := retryLocalImportCall(ctx, runOpts.Retries, logf, "begin import", func() error {
		var callErr error
		beginRes, callErr = repoClient.BeginGitImport(callCtx, &corev1.BeginGitImportRequest{
			Source:         importSource,
			MountPath:      mountPath,
			AuthoringSlice: ref,
			Mode:           mode,
			TargetRef:      model.DefaultTargetRef,
			TotalCommits:   int32(len(gitCommits)),
			Resume:         runOpts.Resume,
		})
		return callErr
	}); err != nil {
		return err
	}

	completed := make(map[string]*corev1.ImportedGitCommit, len(beginRes.GetCompletedCommits()))
	for _, c := range beginRes.GetCompletedCommits() {
		completed[c.GetGitCommitId()] = c
	}
	previousMounted := make(map[string]localImportMountedFile, len(beginRes.GetMountedFiles()))
	for _, entry := range beginRes.GetMountedFiles() {
		previousMounted[entry.GetPath()] = localImportMountedFile{
			ContentHash: entry.GetContentHash(),
			Mode:        entry.GetMode(),
		}
	}

	response := &corev1.ImportGitRepositoryResponse{
		Source:        importSource,
		MountPath:     mountPath,
		Mode:          mode,
		TargetRef:     beginRes.GetTargetRef(),
		FinalCommitId: beginRes.GetFinalCommitId(),
	}

	// Partition commits into already-completed (skipped), optional initial
	// commit (when nothing has been imported yet), and delta pairs.
	var initialPos int
	var initialGitID string
	var deltaPairs []localGitCommitPair
	var previousGitCommitID string
	skippedCount := 0
	for i, gitCommitID := range gitCommits {
		if existing, ok := completed[gitCommitID]; ok {
			response.Commits = append(response.Commits, existing)
			response.FinalCommitId = existing.GetNativeCommitId()
			previousGitCommitID = gitCommitID
			skippedCount++
			continue
		}
		if previousGitCommitID == "" {
			initialPos = i + 1
			initialGitID = gitCommitID
		} else {
			deltaPairs = append(deltaPairs, localGitCommitPair{
				position: i + 1,
				prevID:   previousGitCommitID,
				commitID: gitCommitID,
			})
		}
		previousGitCommitID = gitCommitID
	}

	existingInfo = mergeExistingImportFromBegin(existingInfo, beginRes)
	if err := checkPostBeginGuard(runOpts, existingInfo, len(beginRes.GetCompletedCommits()), skippedCount); err != nil {
		return err
	}

	if skippedCount > 0 {
		if initialGitID == "" && len(deltaPairs) == 0 {
			logf("all %d commit(s) were already imported", skippedCount)
		} else {
			logf("resumed: skipped %d already-imported commit(s)", skippedCount)
		}
	}

	startedAt := time.Now()
	importedThisRun := 0

	if initialGitID != "" || len(deltaPairs) > 0 {
		pipeCtx, cancelPipe := context.WithCancel(callCtx)
		defer cancelPipe()
		readyCh := make(chan preparedLocalBatch, 2)
		prodErrCh := make(chan error, 1)

		go func() {
			defer close(readyCh)
			known := make(map[string]localImportBlobMeta)
			var pending []pendingLocalCommit
			var pendingBlobIDs []string
			pendingBlobSeen := map[string]struct{}{}
			pendingEditsCount := 0

			emitBatch := func() error {
				if len(pending) == 0 {
					return nil
				}
				if len(pendingBlobIDs) > 0 {
					if err := uploadLocalImportBlobs(pipeCtx, repoDir, pendingBlobIDs, known, tm, runOpts.Retries, logf); err != nil {
						return err
					}
				}
				commitInputs := make([]*corev1.ImportGitCommitInput, 0, len(pending))
				for _, item := range pending {
					var edits []*corev1.FileEdit
					var err error
					if item.isInitial {
						edits, err = diffInitialLocalSnapshot(previousMounted, item.snapshot, known)
					} else {
						edits, err = buildDeltaLocalEdits(mountPath, item.deleted, item.upsertGitPaths, item.snapshot, known)
					}
					if err != nil {
						return err
					}
					commitInputs = append(commitInputs, &corev1.ImportGitCommitInput{
						GitCommitId: item.gitCommitID,
						Position:    int32(item.position),
						Message:     item.meta.Subject,
						Description: item.meta.Body,
						FullMessage: item.meta.FullMessage,
						AuthorName:  item.meta.AuthorName,
						AuthorEmail: item.meta.AuthorEmail,
						AuthoredAt:  item.meta.AuthoredAt,
						Edits:       edits,
					})
				}
				batch := preparedLocalBatch{
					commits:   commitInputs,
					firstPos:  pending[0].position,
					lastPos:   pending[len(pending)-1].position,
					lastGitID: pending[len(pending)-1].gitCommitID,
				}
				pending = pending[:0]
				pendingBlobIDs = pendingBlobIDs[:0]
				clear(pendingBlobSeen)
				pendingEditsCount = 0

				select {
				case readyCh <- batch:
					return nil
				case <-pipeCtx.Done():
					return pipeCtx.Err()
				}
			}

			addCommit := func(item pendingLocalCommit, commitBlobIDs []string, commitEditEstimate int) error {
				if len(pending) > 0 && (len(pending) >= batchSize || pendingEditsCount+commitEditEstimate > localImportMaxBatchEdits || len(pendingBlobIDs) >= localImportBlobChunkCount) {
					if err := emitBatch(); err != nil {
						return err
					}
				}
				pending = append(pending, item)
				pendingEditsCount += commitEditEstimate
				for _, id := range commitBlobIDs {
					if _, ok := known[id]; ok {
						continue
					}
					if _, seen := pendingBlobSeen[id]; seen {
						continue
					}
					pendingBlobSeen[id] = struct{}{}
					pendingBlobIDs = append(pendingBlobIDs, id)
				}
				if commitEditEstimate > localImportMaxBatchEdits {
					return emitBatch()
				}
				return nil
			}

			if initialGitID != "" {
				meta, err := localGitCommitMetadata(pipeCtx, repoDir, initialGitID)
				if err != nil {
					prodErrCh <- fmt.Errorf("read git commit %s metadata: %w", clibase.ShortID(initialGitID), err)
					return
				}
				snapshot, commitBlobIDs, err := localGitSnapshotMetadata(pipeCtx, repoDir, initialGitID, mountPath)
				if err != nil {
					prodErrCh <- fmt.Errorf("read git commit %s tree: %w", clibase.ShortID(initialGitID), err)
					return
				}
				item := pendingLocalCommit{
					gitCommitID: initialGitID,
					position:    initialPos,
					meta:        meta,
					isInitial:   true,
					snapshot:    snapshot,
				}
				if err := addCommit(item, commitBlobIDs, len(snapshot)+len(previousMounted)); err != nil {
					prodErrCh <- err
					return
				}
			}

			if len(deltaPairs) > 0 {
				if err := streamLocalGitDeltas(pipeCtx, repoDir, deltaPairs, mountPath, func(item pendingLocalCommit, commitBlobIDs []string) error {
					return addCommit(item, commitBlobIDs, len(item.deleted)+len(item.snapshot))
				}); err != nil {
					prodErrCh <- err
					return
				}
			}

			if err := emitBatch(); err != nil {
				prodErrCh <- err
				return
			}
			prodErrCh <- nil
		}()

		var consumeErr error
		for batch := range readyCh {
			var batchRes *corev1.ImportGitCommitBatchResponse
			req := &corev1.ImportGitCommitBatchRequest{
				ImportId:       beginRes.GetImportId(),
				AuthoringSlice: ref,
				MountPath:      mountPath,
				TargetRef:      model.DefaultTargetRef,
				Commits:        batch.commits,
			}
			if err := retryLocalImportCall(ctx, runOpts.Retries, logf, fmt.Sprintf("publish commits %d-%d", batch.firstPos, batch.lastPos), func() error {
				batchCtx, cancel := context.WithTimeout(callCtx, 5*time.Minute)
				defer cancel()
				var callErr error
				batchRes, callErr = repoClient.ImportGitCommitBatch(batchCtx, req, grpc.UseCompressor(grpccomp.ZstdName))
				return callErr
			}); err != nil {
				consumeErr = err
				cancelPipe()
				break
			}
			for _, c := range batchRes.GetCommits() {
				response.Commits = append(response.Commits, c)
				response.FinalCommitId = c.GetNativeCommitId()
			}
			importedThisRun += len(batch.commits)
			elapsed := time.Since(startedAt).Seconds()
			rate := float64(importedThisRun) / max(elapsed, 0.001)
			logf("[commits] published %d/%d %s -> %s (%d commit(s), %.1f commits/s)",
				batch.lastPos, len(gitCommits), clibase.ShortID(batch.lastGitID), clibase.ShortID(response.FinalCommitId), len(batch.commits), rate)
		}
		// Drain readyCh so producer goroutine can exit cleanly on cancellation.
		for range readyCh {
		}
		prodErr := <-prodErrCh
		if consumeErr != nil {
			return consumeErr
		}
		if prodErr != nil {
			return prodErr
		}
	}

	logf("finalizing import and draining indexes...")
	if err := retryLocalImportCall(ctx, runOpts.Retries, logf, "complete import", func() error {
		_, callErr := repoClient.CompleteGitImport(callCtx, &corev1.CompleteGitImportRequest{
			ImportId:       beginRes.GetImportId(),
			AuthoringSlice: ref,
			MountPath:      mountPath,
			TargetRef:      model.DefaultTargetRef,
			FinalCommitId:  response.FinalCommitId,
		})
		return callErr
	}); err != nil {
		return err
	}
	logf("import complete")

	lastGitID := ""
	if len(gitCommits) > 0 {
		lastGitID = gitCommits[len(gitCommits)-1]
	}
	out := ImportResultOutput{
		Source:          response.Source,
		MountPath:       response.MountPath,
		Mode:            response.Mode,
		TargetRef:       response.TargetRef,
		FinalCommitID:   response.FinalCommitId,
		Commits:         response.Commits,
		NewlyImported:   importedThisRun,
		Skipped:         skippedCount,
		TotalCommits:    len(gitCommits),
		UpToDate:        importedThisRun == 0 && skippedCount > 0,
		LastGitCommitID: lastGitID,
	}
	if runOpts.Follow {
		attachFollowMirrorResult(callCtx, sliceClient, &out, mountPath, importSource, defaultBranch, explicitSlice, ref, stderr, opts.Quiet)
	}

	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	printImportResultSummary(app.Stdout(), out)
	return nil
}

func attachFollowMirrorResult(
	callCtx context.Context,
	sliceClient corev1.SliceServiceClient,
	out *ImportResultOutput,
	mountPath string,
	sourceURL string,
	branch string,
	explicitSlice *corev1.SliceRef,
	authoringSlice *corev1.SliceRef,
	stderr interface{ Write([]byte) (int, error) },
	quiet bool,
) {
	summary, err := configureFollowMirror(callCtx, sliceClient, mountPath, sourceURL, branch, explicitSlice, authoringSlice)
	if err != nil {
		out.FollowMirrorError = err.Error()
		if !quiet && stderr != nil {
			fmt.Fprintf(stderr, "warning: import succeeded, but follow mirror setup failed: %v\n", err)
		}
		return
	}
	out.FollowMirror = summary
}

func retryLocalImportCall(ctx context.Context, retries int, logf func(string, ...any), label string, fn func() error) error {
	for attempt := 0; ; attempt++ {
		err := fn()
		if err == nil {
			return nil
		}
		if !importRetryable(err) || attempt >= retries || ctx.Err() != nil {
			return err
		}
		delay := importRetryBaseDelay << attempt
		if delay > importRetryMaxDelay || delay <= 0 {
			delay = importRetryMaxDelay
		}
		logf("%s failed (%s); retrying in %s (%d/%d)...", label, oneLineSummary(grpcstatus.Convert(err).Message()), delay, attempt+1, retries)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

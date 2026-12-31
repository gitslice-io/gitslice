package runnerd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/cli/internal/checkexec"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/secretmask"
	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

const (
	maxCapturedCheckFileBytes  = 8 << 20
	maxCapturedCheckTotalBytes = 16 << 20
)

type activeRunEntry struct {
	epoch   int32
	leaseID string
	cancel  context.CancelFunc
}

func (d *Daemon) HandleAssignRuns(req *corev1.AssignRuns) {
	if req == nil {
		return
	}
	d.activeCheckHandlers.Add(1)
	defer func() {
		d.activeCheckHandlers.Add(-1)
		InvalidateRunnerCacheUsageCache()
		d.maybeTriggerDiskMaintenance()
		d.NotifyIdle()
	}()
	baseCtx := d.checkBaseContext()
	serverAddr, err := ResolveRunChecksServerAddr(d.Host.ServerAddr, req.GetServerAddr())
	if err != nil {
		d.emitSetupFailureForAssignRuns(req, err)
		return
	}

	// Dial gRPC lazily on first run that needs gRPC tree fetch or slice warm-cache
	// so HTTP-archive and BYOA agent runs do not pay an unnecessary dial.
	var (
		connOnce sync.Once
		grpcConn *grpc.ClientConn
		connErr  error
	)
	getConn := func() (*grpc.ClientConn, error) {
		connOnce.Do(func() {
			grpcConn, connErr = d.Host.dial(baseCtx, serverAddr)
		})
		return grpcConn, connErr
	}
	defer func() {
		if grpcConn != nil {
			_ = grpcConn.Close()
		}
	}()

	runs := req.GetRuns()
	if len(runs) == 0 {
		return
	}
	workers := len(runs)
	if d.CheckSlots != nil && cap(d.CheckSlots) > 0 && cap(d.CheckSlots) < workers {
		workers = cap(d.CheckSlots)
	}
	next := make(chan *corev1.WorkflowRunAssignment)
	var wg sync.WaitGroup
	var wbWG sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for run := range next {
				d.handleAssignedRun(serverAddr, getConn, run, &wbWG)
			}
		}()
	}
	for _, run := range runs {
		next <- run
	}
	close(next)
	wg.Wait()
	wbWG.Wait()
}

func (d *Daemon) resolveRunHTTPClientAndBaseURL(ctx context.Context, serverAddr string) (*http.Client, string) {
	httpClient := d.ArchiveHTTPClient
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	baseURL := strings.TrimRight(strings.TrimSpace(d.ArchiveHTTPBaseURL), "/")
	if baseURL == "" {
		baseURL = ServerHTTPBaseURL(serverAddr, d.Host.Insecure || d.Host.insecureFromContext(ctx))
	}
	return httpClient, baseURL
}

func (d *Daemon) handleAssignedRun(
	serverAddr string,
	getConn func() (*grpc.ClientConn, error),
	run *corev1.WorkflowRunAssignment,
	wbWG *sync.WaitGroup,
) {
	if run == nil || strings.TrimSpace(run.GetRunId()) == "" {
		return
	}
	runID := strings.TrimSpace(run.GetRunId())
	epoch := run.GetExecutionEpoch()
	leaseID := strings.TrimSpace(run.GetLeaseId())

	baseCtx := d.checkBaseContext()
	runCtx, cancel := context.WithCancel(baseCtx)
	if !d.startActiveRun(runID, epoch, leaseID, cancel) {
		cancel()
		return
	}
	defer d.clearActiveRun(runID, epoch)
	defer cancel()

	masker := CheckSecretMasker(run)
	var seqMu sync.Mutex
	seq := int64(0)
	emitRunning := func() {
		seqMu.Lock()
		d.emitRunRunning(runID, epoch, leaseID, &seq)
		seqMu.Unlock()
	}
	emitLog := func(stream, log string) {
		if log == "" {
			return
		}
		seqMu.Lock()
		d.emitRunLog(runID, epoch, leaseID, stream, &seq, masker.Mask(log))
		seqMu.Unlock()
	}
	emitTerminal := func(conclusion, reason string, exitCode int32, summary string, captured []*corev1.CapturedRunFile, outputs map[string]string, metrics *corev1.RunMetrics) {
		seqMu.Lock()
		d.emitRunTerminal(runID, epoch, leaseID, &seq, conclusion, reason, exitCode, masker.Mask(summary), captured, outputs, metrics)
		seqMu.Unlock()
	}

	// Acknowledge assignment immediately before waiting for a local execution
	// slot so the 90-second server dispatch deadline does not expire if another
	// slot is momentarily draining.
	emitRunning()

	slotHeld := false
	releaseSlot := func() {
		if slotHeld {
			slotHeld = false
			<-d.CheckSlots
		}
	}
	defer releaseSlot()
	if d.CheckSlots != nil {
		select {
		case d.CheckSlots <- struct{}{}:
			slotHeld = true
		case <-runCtx.Done():
			emitTerminal("canceled", "canceled", -1, "canceled", nil, nil, nil)
			return
		}
	}

	// Dispatch BYOA action == "agent" through the unified AssignRuns loop.
	if strings.EqualFold(strings.TrimSpace(run.GetAction()), "agent") || run.GetAgent() != nil {
		d.handleAssignedAgentRun(baseCtx, runCtx, serverAddr, run, masker, emitLog, emitTerminal)
		return
	}

	tempDir, err := os.MkdirTemp(checkexec.CheckTempDirRoot(), checkexec.CheckTempDirPattern("gitslice-check"))
	if err != nil {
		emitLog("stderr", err.Error())
		emitTerminal("infra_error", "temp_dir_error", -1, OneLineSummary(err.Error()), nil, nil, nil)
		return
	}
	_ = os.Chmod(tempDir, 0o700)
	tempDirOwned := true
	defer func() {
		if !tempDirOwned {
			return
		}
		if err := checkexec.RemoveAllWritable(tempDir); err != nil {
			fmt.Fprintf(d.Host.stderr(), "check workspace remove failed for %s: %v\n", tempDir, err)
		}
	}()

	httpClient, httpBaseURL := d.resolveRunHTTPClientAndBaseURL(runCtx, serverAddr)
	checkoutMode := strings.ToLower(strings.TrimSpace(run.GetCheckout()))
	var grpcConn *grpc.ClientConn

	// Workspace materialization:
	// 1. checkout == "none": skip materialization.
	// 2. run_token != "" and HTTP base URL available: /v1/runs/archive/manifest + /v1/runs/archive/blobs into immutable ObjectCache + writable CoW.
	// 3. Otherwise: gRPC RepositoryService tree fetch (ResultTreeId).
	if checkoutMode != "none" {
		if strings.TrimSpace(run.GetRunToken()) != "" && httpBaseURL != "" {
			objCache, _ := d.Host.objectCache()
			if err := CheckoutRunWorkspace(runCtx, httpClient, httpBaseURL, run.GetRunToken(), tempDir, objCache); err != nil {
				if errors.Is(err, context.Canceled) && baseCtx.Err() == nil {
					emitTerminal("canceled", "canceled", -1, "canceled", nil, nil, nil)
					return
				}
				emitLog("stderr", err.Error())
				emitTerminal("infra_error", "checkout_error", -1, OneLineSummary(err.Error()), nil, nil, nil)
				return
			}
		} else {
			conn, derr := getConn()
			if derr != nil {
				emitLog("stderr", fmt.Sprintf("dial repository service: %v", derr))
				emitTerminal("infra_error", "dial_error", -1, OneLineSummary(fmt.Sprintf("dial repository service: %v", derr)), nil, nil, nil)
				return
			}
			grpcConn = conn
			repo := RepoClient(corev1.NewRepositoryServiceClient(conn))
			if edge := d.newEdgeClient(baseCtx, serverAddr, run.GetSlice(), run.GetCommitId()); edge != nil {
				repo = WrapCheckRepoWithEdge(repo, edge)
			}
			account := strings.TrimSpace(run.GetSlice().GetAccount())
			if account == "" {
				account = strings.TrimSpace(run.GetAccount())
			}
			if account != "" {
				repo = CheckTreeRepoClient{Inner: repo, Account: account}
			}
			if err := d.materializeCheckTree(d.Host.authContext(runCtx), repo, run.GetResultTreeId(), run.GetMaterializePaths(), tempDir); err != nil {
				if errors.Is(err, context.Canceled) && baseCtx.Err() == nil {
					emitTerminal("canceled", "canceled", -1, "canceled", nil, nil, nil)
					return
				}
				emitLog("stderr", err.Error())
				emitTerminal("infra_error", "checkout_error", -1, OneLineSummary(err.Error()), nil, nil, nil)
				return
			}
		}
	}

	// Prepare HTTP workflow caches (/v1/runs/cache/plan + /v1/runs/cache) when run_token is present.
	var httpCacheState *workflowHTTPCacheState
	if strings.TrimSpace(run.GetRunToken()) != "" && httpBaseURL != "" {
		httpCacheState = d.prepareWorkflowHTTPCaches(runCtx, httpClient, httpBaseURL, run.GetRunToken(), tempDir, run, func(line string) {
			emitLog("stdout", line)
		})
	}

	// Prepare slice warm build caches (.gitslice/config.yaml cache.mounts) when slice is configured.
	var warmState *runnerWarmCacheState
	if run.GetSlice() != nil && strings.TrimSpace(run.GetSlice().GetAccount()) != "" && strings.TrimSpace(run.GetSlice().GetSlice()) != "" {
		warmConn := grpcConn
		if warmConn == nil {
			if c, cerr := getConn(); cerr == nil {
				warmConn = c
			}
		}
		if warmConn != nil {
			warmState = d.prepareRunnerWarmCaches(runCtx, warmConn, serverAddr, run, tempDir, func(line string) {
				emitLog("stdout", line)
			})
		}
	}

	checkSpec := CheckSpecFromProto(run)
	logicalWD, wdErr := ResolveRunLogicalWorkDir(tempDir, run)
	if wdErr != nil {
		emitLog("stderr", wdErr.Error())
		emitTerminal("infra_error", "invalid_working_dir", -1, OneLineSummary(wdErr.Error()), nil, nil, nil)
		return
	}
	checkSpec.WorkingDir = logicalWD
	if checkSpec.Build != nil && isAccountRelativeAssignment(run) && strings.TrimSpace(checkSpec.Build.ContextDir) != "" {
		ctxSub, cerr := ResolveAccountRelativeSubpath(checkSpec.Build.ContextDir, "build.context")
		if cerr != nil {
			emitLog("stderr", cerr.Error())
			emitTerminal("infra_error", "invalid_build_context", -1, OneLineSummary(cerr.Error()), nil, nil, nil)
			return
		}
		if ctxSub == "" {
			checkSpec.Build.ContextDir = "/"
		} else {
			checkSpec.Build.ContextDir = "/" + ctxSub
		}
	}

	scope := strings.TrimSpace(run.GetSliceId())
	if scope == "" {
		scope = strings.TrimSpace(run.GetAccount())
	}
	if run.GetConfidentialCache() {
		scope = scope + ":confidential:" + strings.TrimSpace(run.GetWorkflowId())
	}
	checkSpec.Scope = scope

	injectWorkflowRunEnv(&checkSpec, run)

	isHostRun := checkSpec.Image == "" && checkSpec.Build == nil && len(checkSpec.Setup) == 0
	if strings.TrimSpace(run.GetRunToken()) != "" && httpBaseURL != "" {
		if isHostRun {
			if bridgeSrv, bridgeURL, berr := StartRunBridge(httpClient, httpBaseURL, run.GetRunToken(), masker); berr == nil {
				defer bridgeSrv.Close()
				if checkSpec.Env == nil {
					checkSpec.Env = map[string]string{}
				}
				checkSpec.Env["GITSLICE_BRIDGE_URL"] = bridgeURL
			}
		} else if checkSpec.Network || len(checkSpec.Services) > 0 || checkexec.HostNetwork() {
			useLoopback := checkexec.HostNetwork()
			bridgeHost := "127.0.0.1"
			if !useLoopback {
				bridgeHost = containerBridgeHostForRuntime(checkexec.DetectRuntime(runCtx))
			}
			if bridgeSrv, containerBridgeURL, bridgeSecret, berr := StartRunBridgeForContainer(
				httpClient, httpBaseURL, run.GetRunToken(), masker, bridgeHost, useLoopback,
			); berr == nil {
				defer bridgeSrv.Close()
				if checkSpec.Env == nil {
					checkSpec.Env = map[string]string{}
				}
				checkSpec.Env["GITSLICE_BRIDGE_URL"] = containerBridgeURL
				if bridgeSecret != "" {
					masker = maskWithExtra(run, bridgeSecret)
				}
			}
		}
	}

	if isHostRun {
		checkHome, err := os.MkdirTemp("", checkexec.CheckTempDirPattern("gs-check-home"))
		if err != nil {
			emitLog("stderr", err.Error())
			emitTerminal("infra_error", "temp_dir_error", -1, OneLineSummary(err.Error()), nil, nil, nil)
			return
		}
		_ = os.Chmod(checkHome, 0o700)
		defer func() {
			if rmErr := checkexec.RemoveAllWritable(checkHome); rmErr != nil {
				fmt.Fprintf(d.Host.stderr(), "check home remove failed for %s: %v\n", checkHome, rmErr)
			}
		}()
		if checkSpec.Env == nil {
			checkSpec.Env = map[string]string{}
		}
		checkSpec.Env["HOME"] = checkHome
	}

	execCtx := runCtx
	if warmState != nil && len(warmState.relMountPaths) > 0 {
		execCtx = checkexec.WithWarmCachePaths(execCtx, warmState.relMountPaths)
	}
	var (
		result checkexec.Result
		runErr error
	)
	if d.RunExecHook != nil {
		result, runErr = d.RunExecHook(execCtx, tempDir, checkSpec)
	} else {
		result, runErr = checkexec.Run(execCtx, tempDir, checkSpec)
	}
	if runErr != nil {
		result = checkexec.Result{
			Status:   "errored",
			ExitCode: -1,
			Summary:  OneLineSummary(runErr.Error()),
			Log:      runErr.Error(),
		}
	}
	if runCtx.Err() != nil && baseCtx.Err() == nil {
		result.Status = "canceled"
		result.ExitCode = -1
		result.Summary = "canceled"
	}
	if result.Log != "" {
		emitLog("stdout", result.Log)
	}

	conclusion, reason := conclusionFromExecResult(result)
	var captured []*corev1.CapturedRunFile
	if conclusion == "success" && len(run.GetCapturePaths()) > 0 {
		var capErr error
		captured, capErr = captureCheckOutputs(tempDir, run.GetCapturePaths())
		if capErr != nil {
			emitLog("stderr", "capture regenerated outputs failed: "+capErr.Error())
			emitTerminal("infra_error", "capture_failed", -1, OneLineSummary("capture regenerated outputs failed: "+capErr.Error()), nil, nil, nil)
			return
		}
	}
	var claimedWB []claimedWarmWriteback
	if conclusion == "success" && warmState != nil && warmState.hasEligibleWriteback() {
		claimedWB = d.claimRunnerWarmCacheWritebacks(warmState)
	}
	shouldSaveHTTPCache := conclusion == "success" && httpCacheState != nil && httpCacheState.hasPendingSave()

	metrics := &corev1.RunMetrics{
		SetupMs:     result.SetupMs,
		RunMs:       result.RunMs,
		ImageCached: result.Cached,
		CacheHits:   result.CacheHits,
		CacheMisses: result.CacheMisses,
		Runtime:     result.Runtime,
	}
	summary := ""
	if conclusion != "success" && conclusion != "skipped" {
		summary = OneLineSummary(result.Summary)
	}
	emitTerminal(conclusion, reason, result.ExitCode, summary, captured, nil, metrics)

	// Release the execution slot immediately before non-critical cache writebacks
	// so queued workflow runs are never blocked waiting on cache uploads.
	releaseSlot()
	if len(claimedWB) > 0 || shouldSaveHTTPCache {
		flushAll := func() {
			if len(claimedWB) > 0 {
				d.flushClaimedWarmCacheWritebacks(baseCtx, warmState, claimedWB, masker.Mask)
			}
			if shouldSaveHTTPCache {
				d.saveWorkflowHTTPCaches(baseCtx, httpCacheState, masker.Mask)
			}
		}
		if wbWG != nil {
			tempDirOwned = false
			dirToRemove := tempDir
			wbWG.Add(1)
			go func() {
				defer wbWG.Done()
				defer func() {
					if err := checkexec.RemoveAllWritable(dirToRemove); err != nil {
						fmt.Fprintf(d.Host.stderr(), "check workspace remove failed for %s: %v\n", dirToRemove, err)
					}
				}()
				flushAll()
			}()
		} else {
			flushAll()
		}
	}
}

func (d *Daemon) handleAssignedAgentRun(
	baseCtx context.Context,
	runCtx context.Context,
	serverAddr string,
	run *corev1.WorkflowRunAssignment,
	masker *secretmask.Masker,
	emitLog func(stream, log string),
	emitTerminal func(conclusion, reason string, exitCode int32, summary string, captured []*corev1.CapturedRunFile, outputs map[string]string, metrics *corev1.RunMetrics),
) {
	agent := run.GetAgent()
	if agent == nil {
		errMsg := "assigned action=agent workflow run is missing agent specification"
		emitLog("stderr", errMsg)
		emitTerminal("infra_error", "missing_agent_spec", -1, errMsg, nil, nil, nil)
		return
	}
	timeout := 20 * time.Minute
	if run.GetTimeoutMs() > 0 {
		timeout = time.Duration(run.GetTimeoutMs()) * time.Millisecond
	}
	sliceHandle := strings.TrimSpace(agent.GetSlice())
	if sliceHandle == "" && run.GetSlice() != nil {
		acct := strings.TrimSpace(run.GetSlice().GetAccount())
		sl := strings.TrimSpace(run.GetSlice().GetSlice())
		if acct != "" && sl != "" {
			sliceHandle = acct + "/" + sl
		}
	}
	image := strings.TrimSpace(run.GetImage())
	if image == "" {
		image = strings.TrimSpace(d.AgentImage)
	}
	memory := strings.TrimSpace(run.GetMemory())
	if memory == "" {
		memory = strings.TrimSpace(d.AgentMemory)
	}
	cpus := strings.TrimSpace(run.GetCpus())
	if cpus == "" {
		cpus = strings.TrimSpace(d.AgentCPUs)
	}
	allowedHosts := make([]string, 0, len(d.AgentEgressAllow)+len(run.GetAllowedNetwork()))
	allowedHosts = append(allowedHosts, d.AgentEgressAllow...)
	allowedHosts = append(allowedHosts, run.GetAllowedNetwork()...)

	env := map[string]string{}
	secrets := map[string]string{}
	secretSet := map[string]bool{}
	for _, k := range run.GetSecretEnv() {
		secretSet[k] = true
	}
	for k, v := range run.GetEnv() {
		if secretSet[k] {
			secrets[k] = v
		} else {
			env[k] = v
		}
	}
	var maskVals []string
	if tok := strings.TrimSpace(run.GetRunToken()); tok != "" {
		maskVals = append(maskVals, tok)
	}
	if tok := strings.TrimSpace(agent.GetEphemeralToken()); tok != "" {
		maskVals = append(maskVals, tok)
	}
	useProxy := d.AgentProxy
	opts := AgentExecOptions{
		RunID:            run.GetRunId(),
		Account:          run.GetAccount(),
		AutomationID:     run.GetWorkflowId(),
		Folder:           run.GetFolder(),
		EventJSON:        run.GetEventJson(),
		Harness:          agent.GetHarness(),
		EnabledHarnesses: append([]string(nil), d.AgentHarnesses...),
		Model:            agent.GetModel(),
		Slice:            sliceHandle,
		PinnedCommitID:   run.GetCommitId(),
		MaxTurns:         agent.GetMaxTurns(),
		Prompt:           agent.GetPrompt(),
		GSToken:          agent.GetEphemeralToken(),
		ServerAddr:       serverAddr,
		Insecure:         d.Host.Insecure || d.Host.insecureFromContext(runCtx),
		Sandbox:          d.AgentSandbox,
		SkipPermissions:  d.AgentSkipPermissions,
		AgentRuntime:     d.AgentRuntime,
		Image:            image,
		PassEnvKeys:      append([]string(nil), d.AgentPassEnv...),
		AllowedHosts:     allowedHosts,
		UseProxy:         &useProxy,
		Memory:           memory,
		CPUs:             cpus,
		CustomCmd:        d.AgentCustomCmd,
		Env:              env,
		Secrets:          secrets,
		SecretMaskValues: maskVals,
		Timeout:          timeout,
		OnLogLine: func(stream, line string) {
			emitLog(stream, line+"\n")
		},
	}

	start := time.Now()
	var res AgentExecResult
	if d.AgentJobRunner != nil {
		res = d.AgentJobRunner(runCtx, opts)
	} else {
		res = ExecuteAgentJob(runCtx, opts)
	}
	runMs := time.Since(start).Milliseconds()

	metrics := &corev1.RunMetrics{
		RunMs:   runMs,
		Runtime: firstNonEmpty(res.Sandbox, d.AgentSandbox, AgentSandboxHost),
	}
	outputs := map[string]string{}
	for k, v := range res.Outputs {
		if strings.TrimSpace(k) != "" && v != "" {
			outputs[k] = masker.Mask(v)
		}
	}
	if len(outputs) == 0 {
		outputs = nil
	}

	switch {
	case res.Canceled || (runCtx.Err() != nil && baseCtx.Err() == nil && !res.TimedOut):
		emitTerminal("canceled", "canceled", -1, "canceled", nil, outputs, metrics)
	case res.TimedOut:
		summary := "timed out"
		if res.Err != nil {
			summary = OneLineSummary(res.Err.Error())
		}
		emitTerminal("timed_out", "timed_out", -1, summary, nil, outputs, metrics)
	case res.Err != nil:
		exitCode := int32(res.ExitCode)
		if exitCode == 0 {
			exitCode = 1
		}
		emitTerminal("failure", fmt.Sprintf("exit_%d", exitCode), exitCode, OneLineSummary(res.Err.Error()), nil, outputs, metrics)
	default:
		emitTerminal("success", "", 0, "", nil, outputs, metrics)
	}
}

func conclusionFromExecResult(result checkexec.Result) (conclusion, reason string) {
	switch strings.ToLower(strings.TrimSpace(result.Status)) {
	case "passed", "success":
		return "success", ""
	case "failed", "failure":
		return "failure", fmt.Sprintf("exit_%d", result.ExitCode)
	case "canceled", "cancelled":
		return "canceled", "canceled"
	case "timed_out":
		return "timed_out", "timed_out"
	default:
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(result.Summary)), "timed out") {
			return "timed_out", "timed_out"
		}
		return "infra_error", "infra_error"
	}
}

func injectWorkflowRunEnv(spec *workflowspec.ExecSpec, run *corev1.WorkflowRunAssignment) {
	if spec == nil || run == nil {
		return
	}
	setIfAbsent := func(k, v string) {
		v = strings.TrimSpace(v)
		if v == "" || strings.ContainsAny(v, "\r\n\x00") {
			return
		}
		if spec.Env == nil {
			spec.Env = map[string]string{}
		}
		if _, exists := spec.Env[k]; !exists {
			spec.Env[k] = v
		}
	}
	setIfAbsent("GITSLICE_RUN_ID", run.GetRunId())
	setIfAbsent("GITSLICE_ACCOUNT", run.GetAccount())
	setIfAbsent("GITSLICE_WORKFLOW_ID", run.GetWorkflowId())
	setIfAbsent("GITSLICE_FOLDER", run.GetFolder())
	setIfAbsent("GITSLICE_COMMIT", run.GetCommitId())
	setIfAbsent("GITSLICE_PINNED_COMMIT", run.GetCommitId())
	setIfAbsent("GITSLICE_CHANGESET_ID", run.GetChangesetId())
	setIfAbsent("GITSLICE_PATCHSET_ID", run.GetPatchsetId())
	if sl := run.GetSlice(); sl != nil && strings.TrimSpace(sl.GetAccount()) != "" && strings.TrimSpace(sl.GetSlice()) != "" {
		setIfAbsent("GITSLICE_TARGET_SLICE", strings.TrimSpace(sl.GetAccount())+"/"+strings.TrimSpace(sl.GetSlice()))
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func captureCheckOutputs(workspaceRoot string, capturePaths []string) ([]*corev1.CapturedRunFile, error) {
	if len(capturePaths) == 0 {
		return nil, nil
	}
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, err
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, err
	}
	rootFS, err := os.OpenRoot(realRoot)
	if err != nil {
		return nil, fmt.Errorf("open workspace root: %w", err)
	}
	defer rootFS.Close()

	var out []*corev1.CapturedRunFile
	var total int64
	seen := map[string]struct{}{}
	for _, raw := range capturePaths {
		logical := strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(raw)), "/")
		if logical == "" || logical == "." || strings.HasPrefix(logical, "..") {
			return nil, fmt.Errorf("invalid capture path %q", raw)
		}
		if _, dup := seen[logical]; dup {
			continue
		}
		seen[logical] = struct{}{}

		relOS := filepath.FromSlash(logical)
		info, err := rootFS.Lstat(relOS)
		if errors.Is(err, os.ErrNotExist) {
			out = append(out, &corev1.CapturedRunFile{
				Path:    logical,
				Deleted: true,
			})
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("stat captured path %q: %w", logical, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("captured path %q is a symlink (not permitted)", logical)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("captured path %q is not a regular file", logical)
		}
		if info.Size() > maxCapturedCheckFileBytes {
			return nil, fmt.Errorf("captured file %q exceeds %d MiB limit", logical, maxCapturedCheckFileBytes>>20)
		}
		f, err := rootFS.Open(relOS)
		if err != nil {
			return nil, fmt.Errorf("open captured path %q: %w", logical, err)
		}
		data, readErr := io.ReadAll(io.LimitReader(f, maxCapturedCheckFileBytes+1))
		_ = f.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read captured path %q: %w", logical, readErr)
		}
		if int64(len(data)) > maxCapturedCheckFileBytes {
			return nil, fmt.Errorf("captured file %q exceeds %d MiB limit", logical, maxCapturedCheckFileBytes>>20)
		}
		total += int64(len(data))
		if total > maxCapturedCheckTotalBytes {
			return nil, fmt.Errorf("captured files exceed %d MiB total limit", maxCapturedCheckTotalBytes>>20)
		}
		mode := uint32(0o100644)
		if info.Mode()&0o111 != 0 {
			mode = 0o100755
		}
		out = append(out, &corev1.CapturedRunFile{
			Path:    logical,
			Content: data,
			Mode:    mode,
		})
	}
	return out, nil
}

func (d *Daemon) materializeCheckTree(ctx context.Context, repo RepoClient, rootTreeID string, paths []string, destRoot string) error {
	if repo == nil {
		return fmt.Errorf("repository client is required")
	}
	if strings.TrimSpace(rootTreeID) == "" {
		return fmt.Errorf("root tree id is required")
	}
	if strings.TrimSpace(destRoot) == "" {
		return fmt.Errorf("destination root is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	prefixes, err := NormalizeCheckMaterializePrefixes(paths)
	if err != nil {
		return err
	}
	if len(prefixes) == 0 {
		prefixes = []string{"/"}
	}
	cache, err := d.Host.objectCache()
	if err != nil {
		return err
	}
	plan, err := d.fetchCheckTreePlanCoalesced(ctx, repo, cache, rootTreeID, prefixes)
	if err != nil {
		return err
	}
	return materializeCheckTreePlan(ctx, repo, cache, d.Host.CheckTreeWriter, rootTreeID, plan, destRoot)
}

func (d *Daemon) fetchCheckTreePlanCoalesced(
	ctx context.Context,
	repo RepoClient,
	cache *clientcache.ObjectCache,
	rootTreeID string,
	prefixes []string,
) (*CheckMaterializePlan, error) {
	account := ""
	if tree, ok := repo.(CheckTreeRepoClient); ok {
		account = strings.TrimSpace(tree.Account)
	}
	key := account + "\x00" + strings.TrimSpace(rootTreeID) + "\x00" + strings.Join(prefixes, "\x00")
	ch := d.treeFetchFlight.DoChan(key, func() (any, error) {
		flightCtx, flightCancel := context.WithCancel(context.WithoutCancel(ctx))
		defer flightCancel()
		if d.BaseCtx != nil {
			stop := context.AfterFunc(d.BaseCtx, flightCancel)
			defer stop()
		}
		return fetchCheckTreePlan(flightCtx, repo, cache, d.Host.FetchCheckBatch, rootTreeID, prefixes)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*CheckMaterializePlan), nil
	}
}

func (d *Daemon) emitSetupFailureForAssignRuns(req *corev1.AssignRuns, err error) {
	for _, run := range req.GetRuns() {
		if run == nil || strings.TrimSpace(run.GetRunId()) == "" {
			continue
		}
		runID := strings.TrimSpace(run.GetRunId())
		epoch := run.GetExecutionEpoch()
		if !d.startActiveRun(runID, epoch, run.GetLeaseId(), func() {}) {
			continue
		}
		masked := CheckSecretMasker(run).Mask(err.Error())
		d.emitRunError(runID, epoch, run.GetLeaseId(), 0, errors.New(masked))
		d.clearActiveRun(runID, epoch)
	}
}

func recentRunKey(runID string, epoch int32) string {
	return fmt.Sprintf("%s#%d", strings.TrimSpace(runID), epoch)
}

func (d *Daemon) startActiveRun(runID string, epoch int32, leaseID string, cancel context.CancelFunc) bool {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.checkRuns == nil {
		d.checkRuns = map[string]activeRunEntry{}
	}
	if existing, ok := d.checkRuns[runID]; ok && existing.cancel != nil {
		return false
	}
	if _, ok := d.recentCheckRuns[recentRunKey(runID, epoch)]; ok {
		return false
	}
	d.checkRuns[runID] = activeRunEntry{epoch: epoch, leaseID: strings.TrimSpace(leaseID), cancel: cancel}
	return true
}

// ActiveRunsSnapshot returns a deterministic snapshot of all workflow runs
// currently active on this runner daemon, for registration and heartbeat
// reconciliation across reconnects and server deploys.
func (d *Daemon) ActiveRunsSnapshot() []*corev1.ActiveRunnerRun {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.checkRuns) == 0 {
		return nil
	}
	out := make([]*corev1.ActiveRunnerRun, 0, len(d.checkRuns))
	for runID, entry := range d.checkRuns {
		if runID == "" || entry.epoch <= 0 {
			continue
		}
		out = append(out, &corev1.ActiveRunnerRun{
			RunId:          runID,
			ExecutionEpoch: entry.epoch,
			LeaseId:        entry.leaseID,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].GetRunId() < out[j].GetRunId()
	})
	return out
}

func (d *Daemon) clearActiveRun(runID string, epoch int32) {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.checkRuns, runID)
	d.rememberRecentCheckRunLocked(recentRunKey(runID, epoch))
}

func (d *Daemon) rememberRecentCheckRunLocked(key string) {
	if d.recentCheckRuns == nil {
		d.recentCheckRuns = map[string]struct{}{}
	}
	if _, ok := d.recentCheckRuns[key]; ok {
		for i, existing := range d.recentCheckRunOrder {
			if existing == key {
				copy(d.recentCheckRunOrder[i:], d.recentCheckRunOrder[i+1:])
				d.recentCheckRunOrder = d.recentCheckRunOrder[:len(d.recentCheckRunOrder)-1]
				break
			}
		}
	}
	d.recentCheckRuns[key] = struct{}{}
	d.recentCheckRunOrder = append(d.recentCheckRunOrder, key)
	for len(d.recentCheckRunOrder) > RecentCheckRunLimit {
		oldest := d.recentCheckRunOrder[0]
		copy(d.recentCheckRunOrder, d.recentCheckRunOrder[1:])
		d.recentCheckRunOrder = d.recentCheckRunOrder[:len(d.recentCheckRunOrder)-1]
		delete(d.recentCheckRuns, oldest)
	}
}

func (d *Daemon) HandleCancelAssignedRun(cancel *corev1.CancelAssignedRun) {
	if cancel == nil {
		return
	}
	runID := strings.TrimSpace(cancel.GetRunId())
	if runID == "" {
		return
	}
	reqEpoch := cancel.GetExecutionEpoch()
	d.mu.Lock()
	entry, ok := d.checkRuns[runID]
	d.mu.Unlock()
	if !ok || entry.cancel == nil {
		return
	}
	if reqEpoch > 0 && entry.epoch > 0 && reqEpoch != entry.epoch {
		return
	}
	entry.cancel()
}

func (d *Daemon) checkBaseContext() context.Context {
	if d.BaseCtx != nil {
		return d.BaseCtx
	}
	return context.Background()
}

package cli

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/cli/internal/runnerd"
	"gitslice.io/gitslice/contracts/automationspec"
	"gitslice.io/gitslice/contracts/checks"
	"gitslice.io/gitslice/contracts/secretmask"
)

type runnerClaimCache struct {
	Key   string   `json:"key,omitempty"`
	Paths []string `json:"paths,omitempty"`
}

type runnerClaimJob struct {
	RunID              string                    `json:"run_id"`
	RunToken           string                    `json:"run_token"`
	Account            string                    `json:"account"`
	AutomationID       string                    `json:"automation_id"`
	Folder             string                    `json:"folder"`
	EventKind          string                    `json:"event_kind"`
	CommitID           string                    `json:"commit_id"`
	DefinitionCommitID string                    `json:"definition_commit_id"`
	TargetRef          string                    `json:"target_ref"`
	EventJSON          string                    `json:"event_json"`
	Script             string                    `json:"script"`
	Checkout           string                    `json:"checkout"`
	WorkingDir         string                    `json:"working_dir"`
	Env                map[string]string         `json:"env"`
	Secrets            map[string]string         `json:"secrets"`
	Inputs             map[string]string         `json:"inputs"`
	TimeoutMs          int64                     `json:"timeout_ms"`
	Caches             []runnerClaimCache        `json:"caches,omitempty"`
	Image              string                    `json:"image,omitempty"`
	Build              *checks.Build             `json:"build,omitempty"`
	Setup              []string                  `json:"setup,omitempty"`
	Services           map[string]checks.Service `json:"services,omitempty"`
	Memory             string                    `json:"memory,omitempty"`
	CPUs               string                    `json:"cpus,omitempty"`
	AllowNetwork       bool                      `json:"allow_network,omitempty"`
}

func (j *runnerClaimJob) hasContainer() bool {
	return j != nil && (strings.TrimSpace(j.Image) != "" || j.Build != nil || len(j.Setup) > 0 || len(j.Services) > 0)
}

func (r Runner) runnerPollCommand(opts *commandOptions) *cobra.Command {
	var account string
	var daemonID string
	var labels []string
	var pollInterval time.Duration
	var once bool
	var serverURL string
	var noAutoUpgrade bool
	var autoUpgradeInterval time.Duration

	cmd := &cobra.Command{
		Use:    "poll",
		Hidden: true,
		Short:  "Run a lightweight HTTP poller for action.bash runs_on jobs (prefer gs runner start --account)",
		Long: `Poll Gitslice over outbound HTTPS for queued action.bash runs_on jobs
matching this runner's identity (agent ID, daemon ID, @account/group
memberships, username, or optional --label). For normal runners, prefer the
unified command: gs runner start --account <account> [--label <label>].`,
		Args: noArgs("gs runner poll --account <account> [--daemon-id <id>] [--label <label>]... [--poll-interval 5s] [--once] [--no-auto-upgrade] [--auto-upgrade-interval DURATION]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runRunnerPoll(cmd.Context(), *opts, account, daemonID, labels, pollInterval, once, serverURL, noAutoUpgrade, autoUpgradeInterval, cmd.Flags().Changed("auto-upgrade-interval"))
		},
	}
	cmd.Flags().StringVar(&account, "account", "", "account slug to claim runs_on jobs for")
	cmd.Flags().StringVar(&daemonID, "daemon-id", "", "optional runner daemon ID to claim jobs targeted at that runner")
	cmd.Flags().StringArrayVar(&labels, "label", nil, "optional runner label(s) matching action.bash.runs_on (admin-authorized)")
	cmd.Flags().DurationVar(&pollInterval, "poll-interval", 5*time.Second, "poll interval when no job is queued")
	cmd.Flags().BoolVar(&once, "once", false, "claim and run at most one job, then exit")
	cmd.Flags().StringVar(&serverURL, "server-url", "", "override HTTP(S) base URL (defaults to signed-in server)")
	cmd.Flags().BoolVar(&noAutoUpgrade, "no-auto-upgrade", false, "disable automatic self-upgrade to newer gs releases while idle (env GS_RUNNER_AUTO_UPGRADE=0)")
	cmd.Flags().DurationVar(&autoUpgradeInterval, "auto-upgrade-interval", runnerd.DefaultAutoUpgradeInterval, "how often to check for a newer gs release while idle (env GS_RUNNER_AUTO_UPGRADE_INTERVAL)")
	return cmd
}

func (r Runner) runRunnerPoll(ctx context.Context, opts commandOptions, account, daemonID string, labels []string, pollInterval time.Duration, once bool, serverURL string, noAutoUpgrade bool, autoUpgradeInterval time.Duration, autoUpgradeIntervalSet bool) error {
	account = strings.TrimSpace(account)
	daemonID = strings.TrimSpace(daemonID)
	if account == "" {
		return userError("invalid_args", "--account is required", "Usage: gs runner poll --account <account> [--daemon-id <id>] [--label <label>]")
	}
	cfg, err := r.readUserConfig()
	if err != nil {
		return err
	}
	if strings.TrimSpace(cfg.Token) == "" {
		return userError("not_logged_in", "no saved auth token", "Sign in with gs auth login or gs auth use-key first.")
	}
	var upgrader *runnerd.AutoUpgrader
	if !once {
		upgradeCfg, err := runnerd.ResolveAutoUpgradeConfig(
			noAutoUpgrade,
			autoUpgradeInterval,
			autoUpgradeIntervalSet,
			cliVersionInfo().Version,
			r.homeDir(),
			ReleasePublicKey,
			r.stderr(),
			opts.Quiet,
		)
		if err != nil {
			return err
		}
		upgrader = runnerd.NewAutoUpgrader(upgradeCfg)
	}
	runCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return r.runRunnerPollLoop(runCtx, opts, cfg, account, daemonID, labels, pollInterval, once, serverURL, upgrader, nil)
}

func (r Runner) runRunnerPollLoop(runCtx context.Context, opts commandOptions, cfg UserConfig, account, daemonID string, labels []string, pollInterval time.Duration, once bool, serverURL string, upgrader *runnerd.AutoUpgrader, onJobDone func()) error {
	if pollInterval < 250*time.Millisecond {
		pollInterval = 250 * time.Millisecond
	}
	baseURL := strings.TrimRight(strings.TrimSpace(serverURL), "/")
	if baseURL == "" {
		baseURL = serverHTTPBaseURL(cfg.ServerAddr, opts.Insecure || r.Insecure)
	}

	client := &http.Client{Timeout: 60 * time.Second}
	if !opts.Quiet {
		fmt.Fprintf(r.stderr(), "runner listening for %s against %s\n", account, baseURL)
	}

	for {
		job, err := claimRunnerJob(runCtx, client, baseURL, cfg.Token, account, daemonID, labels)
		if err != nil {
			if runCtx.Err() != nil {
				return nil
			}
			if !opts.Quiet {
				fmt.Fprintf(r.stderr(), "runner claim error: %v\n", err)
			}
			if once {
				return err
			}
		} else if job != nil {
			if !opts.Quiet {
				fmt.Fprintf(r.stderr(), "running %s (%s)\n", job.AutomationID, job.RunID)
			}
			if execErr := executeRunnerJob(runCtx, client, baseURL, job); execErr != nil && !opts.Quiet {
				fmt.Fprintf(r.stderr(), "run %s error: %v\n", job.RunID, execErr)
			}
			if onJobDone != nil {
				onJobDone()
				return nil
			}
			if once {
				return nil
			}
			continue
		} else if once {
			return nil
		} else if upgrader != nil {
			if _, binPath, upgraded := upgrader.MaybeUpgrade(runCtx); upgraded {
				return runnerd.RestartUpgradedRunner(binPath, os.Args, os.Environ())
			}
		}

		select {
		case <-runCtx.Done():
			return nil
		case <-time.After(pollInterval):
		}
	}
}

func serverHTTPBaseURL(serverAddr string, allowInsecure bool) string {
	addr := strings.TrimSpace(serverAddr)
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		return strings.TrimRight(addr, "/")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "https://" + addr
	}
	isLoopback := host == "localhost" || host == "127.0.0.1" || host == "::1"
	if allowInsecure || isLoopback {
		return "http://" + addr
	}
	if port == "443" {
		return "https://" + host
	}
	return "https://" + addr
}

func claimRunnerJob(ctx context.Context, client *http.Client, baseURL, token, account, daemonID string, labels []string) (*runnerClaimJob, error) {
	payload := map[string]any{
		"account": account,
		"version": cliVersionInfo().Version,
	}
	if daemonID != "" {
		payload["daemon_id"] = daemonID
	}
	if len(labels) > 0 {
		payload["labels"] = labels
	}
	if meta := runnerMetadataToOutput(runnerd.CollectRunnerMetadata(labels, runnerd.DetectContainerRuntimes(), !checkexec.RequireContainerChecks(), 1)); meta != nil {
		payload["metadata"] = meta
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/automation-runner/claim", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var job runnerClaimJob
	if err := json.NewDecoder(resp.Body).Decode(&job); err != nil {
		return nil, err
	}
	return &job, nil
}

func executeRunnerJob(ctx context.Context, client *http.Client, baseURL string, job *runnerClaimJob) error {
	secretVals := make([]string, 0, len(job.Secrets)+1)
	for _, v := range job.Secrets {
		secretVals = append(secretVals, v)
	}
	if job.RunToken != "" {
		secretVals = append(secretVals, job.RunToken)
	}
	masker := secretmask.New(secretVals)

	bridgeSrv, bridgeURL, err := startRunnerBridge(client, baseURL, job.RunToken, masker)
	if err != nil {
		_ = callRunnerRPC(context.Background(), client, baseURL, "FinishRun", map[string]any{
			"runToken": job.RunToken, "outcome": "errored", "error": "start runner bridge: " + err.Error(), "finish": true,
		})
		return err
	}
	defer bridgeSrv.Close()

	tmpDir, err := os.MkdirTemp("", "gitslice-runner-"+job.RunID+"-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	workRoot := filepath.Join(tmpDir, "work")
	secretDir := filepath.Join(tmpDir, "secrets")
	if err := os.MkdirAll(workRoot, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(secretDir, 0o700); err != nil {
		return err
	}
	for name, val := range job.Secrets {
		if name == "" || strings.ContainsAny(name, "/\\") {
			continue
		}
		_ = os.WriteFile(filepath.Join(secretDir, name), []byte(val), 0o400)
	}
	eventPath := filepath.Join(tmpDir, "event.json")
	eventJSON := job.EventJSON
	if strings.TrimSpace(eventJSON) == "" {
		eventJSON = "{}"
	}
	_ = os.WriteFile(eventPath, []byte(eventJSON), 0o600)

	if job.Checkout != "" && job.Checkout != "none" {
		if err := fetchAndExtractRunnerArchive(ctx, client, baseURL, job.RunToken, workRoot); err != nil {
			_ = callRunnerRPC(context.Background(), client, baseURL, "FinishRun", map[string]any{
				"runToken": job.RunToken, "outcome": "errored", "error": masker.Mask("checkout failed: " + err.Error()), "finish": true,
			})
			return err
		}
	}

	workDir := workRoot
	folderRel := strings.TrimPrefix(strings.TrimPrefix(job.Folder, "/"+job.Account), "/")
	if folderRel != "" {
		workDir = filepath.Join(workDir, filepath.FromSlash(folderRel))
	}
	if wd := strings.TrimSpace(job.WorkingDir); wd != "" && wd != "." {
		workDir = filepath.Join(workDir, filepath.FromSlash(path.Clean("/"+wd)))
	}
	if rel, rerr := filepath.Rel(workRoot, workDir); rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("working_dir %q escapes workspace root", job.WorkingDir)
	}
	_ = os.MkdirAll(workDir, 0o755)

	timeout := 5 * time.Minute
	if job.TimeoutMs > 0 {
		timeout = time.Duration(job.TimeoutMs) * time.Millisecond
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if job.hasContainer() {
		return executeContainerRunnerJob(runCtx, client, baseURL, workRoot, folderRel, job, timeout, masker)
	}

	cmd, _, err := checkexec.HostScriptCommand(runCtx, tmpDir, job.Script)
	if err != nil {
		_ = callRunnerRPC(context.Background(), client, baseURL, "FinishRun", map[string]any{
			"runToken": job.RunToken, "outcome": "errored", "error": masker.Mask("prepare host shell: " + err.Error()), "finish": true,
		})
		return err
	}
	cmd.Dir = workDir
	env := runnerd.SanitizedRuntimeEnv(os.Environ())
	env = append(env,
		"GITSLICE_BRIDGE_URL="+bridgeURL,
		"GITSLICE_EVENT_FILE="+eventPath,
		"GITSLICE_SECRETS_DIR="+secretDir,
		"GITSLICE_RUN_ID="+job.RunID,
		"GITSLICE_ACCOUNT="+job.Account,
		"GITSLICE_AUTOMATION_ID="+job.AutomationID,
		"GITSLICE_FOLDER="+job.Folder,
		"GITSLICE_EVENT="+job.EventKind,
	)
	commitID := firstNonEmpty(job.CommitID, job.DefinitionCommitID)
	if commitID != "" {
		env = append(env, "GITSLICE_COMMIT="+commitID)
	}
	if job.DefinitionCommitID != "" {
		env = append(env, "GITSLICE_DEFINITION_COMMIT="+job.DefinitionCommitID)
	}
	if job.TargetRef != "" {
		env = append(env, "GITSLICE_REF="+job.TargetRef)
	}
	for k, v := range job.Env {
		env = append(env, k+"="+v)
	}
	for k, v := range job.Inputs {
		envName := "INPUT_" + strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(k), "-", "_"))
		env = append(env, envName+"="+v)
	}
	for k, v := range job.Secrets {
		env = append(env, k+"="+v)
	}
	cmd.Env = env

	var outBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &outBuf
	runErr := checkexec.RunManagedCommand(cmd)

	streamRunnerLogs(client, baseURL, job.RunToken, outBuf.String(), masker)

	outcome := "succeeded"
	errText := ""
	if runErr != nil {
		outcome = "failed"
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			errText = fmt.Sprintf("bash runner timed out after %s", timeout)
		} else {
			errText = masker.Mask(runErr.Error())
		}
	}
	return callRunnerRPC(context.Background(), client, baseURL, "FinishRun", map[string]any{
		"runToken": job.RunToken,
		"outcome":  outcome,
		"error":    errText,
		"finish":   true,
	})
}

func streamRunnerLogs(client *http.Client, baseURL, runToken, text string, masker *secretmask.Masker) {
	if text == "" {
		return
	}
	var lines []map[string]string
	scanner := bufio.NewScanner(strings.NewReader(text))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		lines = append(lines, map[string]string{"stream": "stdout", "text": masker.Mask(scanner.Text())})
		if len(lines) >= 100 {
			_ = callRunnerRPC(context.Background(), client, baseURL, "AppendRunLog", map[string]any{
				"runToken": runToken, "lines": lines,
			})
			lines = nil
		}
	}
	if len(lines) > 0 {
		_ = callRunnerRPC(context.Background(), client, baseURL, "AppendRunLog", map[string]any{
			"runToken": runToken, "lines": lines,
		})
	}
}

func executeContainerRunnerJob(ctx context.Context, client *http.Client, baseURL, workRoot, folderRel string, job *runnerClaimJob, timeout time.Duration, masker *secretmask.Masker) error {
	extraEnv := make(map[string]string, len(job.Inputs)+len(job.Secrets)+8)
	for k, v := range job.Inputs {
		extraEnv["INPUT_"+strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(k), "-", "_"))] = v
	}
	for k, v := range job.Secrets {
		extraEnv[k] = v
	}
	extraEnv["GITSLICE_RUN_ID"] = job.RunID
	extraEnv["GITSLICE_ACCOUNT"] = job.Account
	extraEnv["GITSLICE_AUTOMATION_ID"] = job.AutomationID
	extraEnv["GITSLICE_FOLDER"] = job.Folder
	extraEnv["GITSLICE_EVENT"] = job.EventKind
	if commitID := firstNonEmpty(job.CommitID, job.DefinitionCommitID); commitID != "" {
		extraEnv["GITSLICE_COMMIT"] = commitID
	}
	if job.TargetRef != "" {
		extraEnv["GITSLICE_REF"] = job.TargetRef
	}
	var caches []automationspec.BashCacheSpec
	for _, c := range job.Caches {
		caches = append(caches, automationspec.BashCacheSpec{Key: c.Key, Paths: c.Paths})
	}
	bash := &automationspec.BashAction{
		WorkingDir:       job.WorkingDir,
		Env:              job.Env,
		Cache:            caches,
		Image:            job.Image,
		Build:            job.Build,
		Setup:            job.Setup,
		ServiceSpecs:     job.Services,
		Memory:           job.Memory,
		CPUs:             job.CPUs,
		ContainerNetwork: job.AllowNetwork,
	}
	spec := automationspec.BashToCheckSpec(job.Account, job.Folder, job.AutomationID, job.Script, timeout, bash, extraEnv, false)

	result, err := checkexec.Run(ctx, workRoot, spec)
	if result.Log != "" {
		streamRunnerLogs(client, baseURL, job.RunToken, result.Log, masker)
	}
	outcome := "succeeded"
	errText := ""
	switch {
	case err != nil:
		outcome = "errored"
		errText = masker.Mask(err.Error())
	case result.Status == "passed":
		outcome = "succeeded"
	case result.Status == "failed":
		outcome = "failed"
		errText = masker.Mask(firstNonEmpty(result.Summary, fmt.Sprintf("exit %d", result.ExitCode)))
	default:
		outcome = "errored"
		errText = masker.Mask(firstNonEmpty(result.Summary, "container run errored"))
	}
	return callRunnerRPC(context.Background(), client, baseURL, "FinishRun", map[string]any{
		"runToken": job.RunToken,
		"outcome":  outcome,
		"error":    errText,
		"finish":   true,
	})
}

func startRunnerBridge(client *http.Client, baseURL, runToken string, masker *secretmask.Masker) (*http.Server, string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/artifacts", func(w http.ResponseWriter, r *http.Request) {
		proxyRunnerBridge(w, r, client, baseURL+"/automation-artifacts"+querySuffix(r), runToken)
	})
	mux.HandleFunc("/artifacts/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/artifacts/")
		proxyRunnerBridge(w, r, client, baseURL+"/automation-artifacts/"+name+querySuffix(r), runToken)
	})
	mux.HandleFunc("/cache/plan", func(w http.ResponseWriter, r *http.Request) {
		proxyRunnerBridge(w, r, client, baseURL+"/automation-cache/plan", runToken)
	})
	mux.HandleFunc("/cache", func(w http.ResponseWriter, r *http.Request) {
		proxyRunnerBridge(w, r, client, baseURL+"/automation-cache"+querySuffix(r), runToken)
	})
	mux.HandleFunc("/gs/", func(w http.ResponseWriter, r *http.Request) {
		methodMap := map[string]string{
			"/gs/output/set":      "SetRunOutput",
			"/gs/details-url/set": "SetRunDetailsUrl",
			"/gs/state/get":       "GetRunState",
			"/gs/state/set":       "SetRunState",
			"/gs/check/create":    "CreateCheck",
			"/gs/check/update":    "UpdateCheck",
		}
		rpcMethod := methodMap[r.URL.Path]
		if rpcMethod == "" {
			http.Error(w, "unknown bridge endpoint", http.StatusNotFound)
			return
		}
		var payload map[string]any
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&payload); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		if payload == nil {
			payload = map[string]any{}
		}
		if rpcMethod == "SetRunOutput" {
			if val, ok := payload["value"].(string); ok {
				payload["value"] = masker.Mask(val)
			}
		}
		payload["runToken"] = runToken
		respBytes, err := callRunnerRPCWithResponse(r.Context(), client, baseURL, rpcMethod, payload)
		if err != nil {
			http.Error(w, masker.Mask(err.Error()), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if len(bytes.TrimSpace(respBytes)) == 0 {
			respBytes = []byte(`{"ok":true}`)
		}
		_, _ = w.Write(respBytes)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	return srv, "http://" + ln.Addr().String(), nil
}

func querySuffix(r *http.Request) string {
	if r.URL.RawQuery == "" {
		return ""
	}
	return "?" + r.URL.RawQuery
}

func proxyRunnerBridge(w http.ResponseWriter, r *http.Request, client *http.Client, targetURL, runToken string) {
	const maxBridgeBodyBytes = 128 << 20
	bodyBytes, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBridgeBodyBytes))
	if err != nil {
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
		return
	}
	var resp *http.Response
	backoffs := []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, 1 * time.Second, 2 * time.Second, 4 * time.Second}
	for attempt := 0; attempt <= len(backoffs); attempt++ {
		req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(bodyBytes))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		req.Header.Set("Authorization", "Bearer "+runToken)
		if ct := r.Header.Get("Content-Type"); ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		resp, err = client.Do(req)
		if err == nil && resp.StatusCode != http.StatusBadGateway && resp.StatusCode != http.StatusServiceUnavailable && resp.StatusCode != http.StatusGatewayTimeout {
			break
		}
		if resp != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		if attempt == len(backoffs) {
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
			return
		}
		time.Sleep(backoffs[attempt])
	}
	defer resp.Body.Close()
	for _, h := range []string{"Content-Type", "Content-Length", "X-Artifact-SHA256", "X-Cache-Hit", "X-Cache-Key"} {
		if val := resp.Header.Get(h); val != "" {
			w.Header().Set(h, val)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func callRunnerRPC(ctx context.Context, client *http.Client, baseURL, method string, payload map[string]any) error {
	_, err := callRunnerRPCWithResponse(ctx, client, baseURL, method, payload)
	return err
}

func callRunnerRPCWithResponse(ctx context.Context, client *http.Client, baseURL, method string, payload map[string]any) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	backoffs := []time.Duration{500 * time.Millisecond, 1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}
	var lastErr error
	for attempt := 0; attempt <= len(backoffs); attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/gitslice.core.v1.AutomationRunService/"+method, bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err == nil {
			respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			_ = resp.Body.Close()
			if resp.StatusCode/100 == 2 {
				return respBody, nil
			}
			lastErr = fmt.Errorf("%s HTTP %d: %s", method, resp.StatusCode, strings.TrimSpace(string(respBody)))
			if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusBadGateway && resp.StatusCode != http.StatusServiceUnavailable && resp.StatusCode != http.StatusGatewayTimeout {
				return nil, lastErr
			}
		} else {
			lastErr = err
		}
		if attempt == len(backoffs) {
			return nil, lastErr
		}
		select {
		case <-ctx.Done():
			return nil, lastErr
		case <-time.After(backoffs[attempt]):
		}
	}
	return nil, lastErr
}

func fetchAndExtractRunnerArchive(ctx context.Context, client *http.Client, baseURL, runToken, workRoot string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/automation-archive", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+runToken)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		return err
	}
	defer gz.Close()
	const (
		maxArchiveFileBytes  int64 = 256 << 20
		maxArchiveTotalBytes int64 = 2 << 30
	)
	rootFS, err := os.OpenRoot(workRoot)
	if err != nil {
		return err
	}
	defer rootFS.Close()
	var totalExtracted int64
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeSymlink {
			continue
		}
		clean := path.Clean(strings.TrimPrefix(hdr.Name, "/"))
		if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
			continue
		}
		relOS := filepath.FromSlash(clean)
		if parent := filepath.Dir(relOS); parent != "." && parent != "" {
			if err := rootMkdirAll(rootFS, parent, 0o755); err != nil {
				return err
			}
		}
		if hdr.Typeflag == tar.TypeSymlink {
			target := strings.TrimSpace(hdr.Linkname)
			if target == "" || strings.HasPrefix(target, "/") {
				continue
			}
			resolved := path.Clean(path.Join(path.Dir(clean), target))
			if resolved == ".." || strings.HasPrefix(resolved, "../") {
				continue
			}
			_ = rootFS.Remove(relOS)
			dst := filepath.Join(workRoot, relOS)
			if parentReal, perr := filepath.EvalSymlinks(filepath.Dir(dst)); perr != nil {
				continue
			} else if realWorkRoot, rerr := filepath.EvalSymlinks(workRoot); rerr != nil {
				continue
			} else if relParent, relErr := filepath.Rel(realWorkRoot, parentReal); relErr != nil || relParent == ".." || strings.HasPrefix(relParent, ".."+string(os.PathSeparator)) {
				continue
			}
			if err := os.Symlink(target, dst); err != nil {
				return err
			}
			continue
		}
		mode := os.FileMode(hdr.Mode & 0o777)
		if mode == 0 {
			mode = 0o644
		}
		_ = rootFS.Remove(relOS)
		f, err := rootFS.OpenFile(relOS, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			return err
		}
		written, copyErr := io.Copy(f, io.LimitReader(tr, maxArchiveFileBytes+1))
		closeErr := f.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if written > maxArchiveFileBytes {
			return fmt.Errorf("archive entry %q exceeds %d MiB limit", clean, maxArchiveFileBytes>>20)
		}
		totalExtracted += written
		if totalExtracted > maxArchiveTotalBytes {
			return fmt.Errorf("extracted archive exceeds %d MiB limit", maxArchiveTotalBytes>>20)
		}
	}
}

func rootMkdirAll(root *os.Root, relDir string, perm os.FileMode) error {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(relDir)), "/")
	cur := ""
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur = filepath.Join(cur, part)
		}
		if err := root.Mkdir(cur, perm); err != nil && !errors.Is(err, os.ErrExist) {
			if info, serr := root.Stat(cur); serr != nil || !info.IsDir() {
				return err
			}
		}
	}
	return nil
}

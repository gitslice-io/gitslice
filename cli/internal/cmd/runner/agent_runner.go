package runner

import (
	"context"
	"net/http"
	"sync"
	"time"

	"gitslice.io/gitslice/cli/internal/runnerd"
)

type runnerClaimAgent struct {
	Harness       string   `json:"harness"`
	Model         string   `json:"model,omitempty"`
	Slice         string   `json:"slice,omitempty"`
	Role          string   `json:"role"`
	WritePaths    []string `json:"write_paths,omitempty"`
	MaxChangesets int32    `json:"max_changesets"`
	MaxTurns      int32    `json:"max_turns"`
	Prompt        string   `json:"prompt"`
	GSToken       string   `json:"gs_token"`
}

type activeRunTracker struct {
	mu      sync.Mutex
	cancels map[string]context.CancelFunc
}

func newActiveRunTracker() *activeRunTracker {
	return &activeRunTracker{cancels: map[string]context.CancelFunc{}}
}

func (t *activeRunTracker) Register(runID string, cancel context.CancelFunc) {
	if t == nil || runID == "" {
		return
	}
	t.mu.Lock()
	t.cancels[runID] = cancel
	t.mu.Unlock()
}

func (t *activeRunTracker) Unregister(runID string) {
	if t == nil || runID == "" {
		return
	}
	t.mu.Lock()
	delete(t.cancels, runID)
	t.mu.Unlock()
}

func (t *activeRunTracker) Cancel(runID string) bool {
	if t == nil || runID == "" {
		return false
	}
	t.mu.Lock()
	cancel := t.cancels[runID]
	t.mu.Unlock()
	if cancel != nil {
		cancel()
		return true
	}
	return false
}

type pollAgentOptions struct {
	Harnesses  []string
	CustomCmd  string
	Sandbox    string
	ServerAddr string
	Insecure   bool
	WakeCh     <-chan struct{}
	ActiveRuns *activeRunTracker
}

func executeAgentRunnerJob(ctx context.Context, client *http.Client, baseURL string, job *runnerClaimJob, agentOpts pollAgentOptions) error {
	if job == nil || job.Agent == nil {
		return callRunnerRPC(context.Background(), client, baseURL, "FinishRun", map[string]any{
			"runToken": job.RunToken,
			"outcome":  "errored",
			"error":    "runner claimed action.agent job without agent payload",
			"finish":   true,
		})
	}

	jobCtx, cancelJob := context.WithCancel(ctx)
	defer cancelJob()
	agentOpts.ActiveRuns.Register(job.RunID, cancelJob)
	defer agentOpts.ActiveRuns.Unregister(job.RunID)

	var logMu sync.Mutex
	var logBuf []map[string]string
	flushLogs := func() {
		logMu.Lock()
		if len(logBuf) == 0 {
			logMu.Unlock()
			return
		}
		batch := logBuf
		logBuf = nil
		logMu.Unlock()
		_ = callRunnerRPC(context.Background(), client, baseURL, "AppendRunLog", map[string]any{
			"runToken": job.RunToken,
			"lines":    batch,
		})
	}

	stopFlusher := make(chan struct{})
	var flusherWG sync.WaitGroup
	flusherWG.Add(1)
	go func() {
		defer flusherWG.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				flushLogs()
			case <-stopFlusher:
				flushLogs()
				return
			}
		}
	}()

	timeout := 20 * time.Minute
	if job.TimeoutMs > 0 {
		timeout = time.Duration(job.TimeoutMs) * time.Millisecond
	}

	var maskVals []string
	if job.RunToken != "" {
		maskVals = append(maskVals, job.RunToken)
	}
	res := runnerd.ExecuteAgentJob(jobCtx, runnerd.AgentExecOptions{
		RunID:            job.RunID,
		Account:          job.Account,
		AutomationID:     job.AutomationID,
		Folder:           job.Folder,
		EventKind:        job.EventKind,
		EventJSON:        job.EventJSON,
		Harness:          job.Agent.Harness,
		EnabledHarnesses: agentOpts.Harnesses,
		Model:            job.Agent.Model,
		Slice:            job.Agent.Slice,
		MaxTurns:         job.Agent.MaxTurns,
		Prompt:           job.Agent.Prompt,
		GSToken:          job.Agent.GSToken,
		ServerAddr:       agentOpts.ServerAddr,
		Insecure:         agentOpts.Insecure,
		Sandbox:          agentOpts.Sandbox,
		CustomCmd:        agentOpts.CustomCmd,
		Env:              job.Env,
		Secrets:          job.Secrets,
		SecretMaskValues: maskVals,
		Timeout:          timeout,
		OnLogLine: func(stream, line string) {
			logMu.Lock()
			logBuf = append(logBuf, map[string]string{"stream": stream, "text": line})
			shouldFlush := len(logBuf) >= 20
			logMu.Unlock()
			if shouldFlush {
				flushLogs()
			}
		},
	})

	close(stopFlusher)
	flusherWG.Wait()

	for k, v := range res.Outputs {
		if k == "" || v == "" {
			continue
		}
		_ = callRunnerRPC(context.Background(), client, baseURL, "SetRunOutput", map[string]any{
			"runToken": job.RunToken,
			"key":      k,
			"value":    v,
		})
	}

	outcome := "succeeded"
	errText := ""
	if res.Err != nil {
		if res.Canceled {
			outcome = "failed"
		} else {
			outcome = "failed"
		}
		errText = res.Err.Error()
	}
	return callRunnerRPC(context.Background(), client, baseURL, "FinishRun", map[string]any{
		"runToken": job.RunToken,
		"outcome":  outcome,
		"error":    errText,
		"finish":   true,
	})
}

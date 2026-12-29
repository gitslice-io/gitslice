package runnerd

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/contracts/workflowspec"
)

const (
	// LocalSocketOpRunCheck requests local containerized check execution on the
	// running runner daemon over its user-private Unix domain socket.
	LocalSocketOpRunCheck = "run_local_check"

	localCheckMaxRequestBytes  = 512 << 10
	localCheckMaxResponseBytes = 4 << 20
)

// ErrLocalRunnerUnavailable indicates that no compatible local runner daemon
// could accept a local check request over Unix socket, so callers should fall
// back transparently to direct checkexec.Run execution.
var ErrLocalRunnerUnavailable = errors.New("local runner socket unavailable")

// LocalCheckRequest is the single-line JSON request sent by `gs ci` /
// `gs create --local-ci` to execute a containerized check through the local
// runner daemon.
type LocalCheckRequest struct {
	Op            string                `json:"op"`
	ServerAddr    string                `json:"server_addr"`
	TokenHash     string                `json:"token_hash"`
	WorkspaceRoot string                `json:"workspace_root"`
	Spec          workflowspec.ExecSpec `json:"spec"`
}

// LocalCheckResult mirrors checkexec.Result with explicit JSON field names.
type LocalCheckResult struct {
	Status         string `json:"status"`
	ExitCode       int32  `json:"exit_code"`
	Summary        string `json:"summary,omitempty"`
	Log            string `json:"log,omitempty"`
	SetupMs        int64  `json:"setup_ms,omitempty"`
	Cached         bool   `json:"cached,omitempty"`
	RunMs          int64  `json:"run_ms,omitempty"`
	Runtime        string `json:"runtime,omitempty"`
	DockerfileHash string `json:"dockerfile_hash,omitempty"`
	Unrunnable     bool   `json:"unrunnable,omitempty"`
}

func localCheckResultFromExec(r checkexec.Result) *LocalCheckResult {
	return &LocalCheckResult{
		Status:         r.Status,
		ExitCode:       r.ExitCode,
		Summary:        r.Summary,
		Log:            r.Log,
		SetupMs:        r.SetupMs,
		Cached:         r.Cached,
		RunMs:          r.RunMs,
		Runtime:        r.Runtime,
		DockerfileHash: r.DockerfileHash,
		Unrunnable:     r.Unrunnable,
	}
}

func (r *LocalCheckResult) toExecResult() checkexec.Result {
	if r == nil {
		return checkexec.Result{}
	}
	return checkexec.Result{
		Status:         r.Status,
		ExitCode:       r.ExitCode,
		Summary:        r.Summary,
		Log:            r.Log,
		SetupMs:        r.SetupMs,
		Cached:         r.Cached,
		RunMs:          r.RunMs,
		Runtime:        r.Runtime,
		DockerfileHash: r.DockerfileHash,
		Unrunnable:     r.Unrunnable,
	}
}

// LocalCheckResponse is the single-line JSON response returned by the runner
// daemon when a local check finishes.
type LocalCheckResponse struct {
	OK       bool              `json:"ok"`
	DaemonID string            `json:"daemon_id,omitempty"`
	Error    string            `json:"error,omitempty"`
	Result   *LocalCheckResult `json:"result,omitempty"`
}

// StartLocalSocketServer starts the daemon's user-private Unix domain socket
// server (handling both event subscriptions and run_local_check requests) and
// returns a stop/cleanup callback.
func (d *Daemon) StartLocalSocketServer(ctx context.Context) func() {
	return d.startEventsSocketServer(ctx)
}

func writeLocalCheckResponse(conn net.Conn, resp LocalCheckResponse) bool {
	raw, err := json.Marshal(resp)
	if err != nil {
		return false
	}
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err = conn.Write(append(raw, '\n'))
	_ = conn.SetWriteDeadline(time.Time{})
	return err == nil
}

func (d *Daemon) runLocalCheckExec(ctx context.Context, workspaceRoot string, spec workflowspec.ExecSpec) (checkexec.Result, error) {
	if d.LocalCheckRunner != nil {
		return d.LocalCheckRunner(ctx, workspaceRoot, spec)
	}
	return checkexec.Run(ctx, workspaceRoot, spec)
}

func (d *Daemon) serveLocalCheckConn(ctx context.Context, conn net.Conn, line []byte) {
	if d.EventsOnly {
		writeLocalCheckResponse(conn, LocalCheckResponse{OK: false, Error: "events_only_runner"})
		return
	}
	var req LocalCheckRequest
	if err := json.Unmarshal(line, &req); err != nil {
		writeLocalCheckResponse(conn, LocalCheckResponse{OK: false, Error: "invalid_request"})
		return
	}
	if normalizeEventServerAddr(req.ServerAddr) != normalizeEventServerAddr(d.Host.ServerAddr) {
		writeLocalCheckResponse(conn, LocalCheckResponse{OK: false, Error: "server_mismatch"})
		return
	}
	expectedHash := TokenFingerprint(d.Host.Token)
	gotHash := strings.TrimSpace(req.TokenHash)
	if expectedHash == "" || len(gotHash) != len(expectedHash) || subtle.ConstantTimeCompare([]byte(gotHash), []byte(expectedHash)) != 1 {
		writeLocalCheckResponse(conn, LocalCheckResponse{OK: false, Error: "identity_mismatch"})
		return
	}
	wsRoot := strings.TrimSpace(req.WorkspaceRoot)
	if wsRoot == "" || !filepath.IsAbs(wsRoot) {
		writeLocalCheckResponse(conn, LocalCheckResponse{OK: false, Error: "invalid_workspace_root"})
		return
	}
	if info, err := os.Stat(wsRoot); err != nil || !info.IsDir() {
		writeLocalCheckResponse(conn, LocalCheckResponse{OK: false, Error: "invalid_workspace_root"})
		return
	}
	if strings.TrimSpace(req.Spec.Run) == "" {
		writeLocalCheckResponse(conn, LocalCheckResponse{OK: false, Error: "invalid_check_spec"})
		return
	}

	d.activeCheckHandlers.Add(1)
	d.beginWork()
	defer func() {
		d.endWork()
		d.activeCheckHandlers.Add(-1)
		d.maybeTriggerDiskMaintenance()
	}()

	baseCtx := d.checkBaseContext()
	if baseCtx == nil {
		baseCtx = ctx
	}
	runCtx, cancel := context.WithCancel(baseCtx)
	defer cancel()

	// Cancel the check container immediately if the CLI client disconnects (e.g. Ctrl-C).
	go func() {
		var buf [1]byte
		_, _ = conn.Read(buf[:])
		cancel()
	}()

	if d.CheckSlots != nil {
		select {
		case d.CheckSlots <- struct{}{}:
			defer func() { <-d.CheckSlots }()
		case <-runCtx.Done():
			writeLocalCheckResponse(conn, LocalCheckResponse{OK: false, Error: "canceled"})
			return
		}
	}

	res, err := d.runLocalCheckExec(runCtx, wsRoot, req.Spec)
	d.mu.Lock()
	daemonID := d.DaemonID
	d.mu.Unlock()
	if daemonID == "" {
		daemonID = d.Name
	}
	if err != nil {
		writeLocalCheckResponse(conn, LocalCheckResponse{
			OK:       false,
			DaemonID: daemonID,
			Error:    err.Error(),
		})
		return
	}
	writeLocalCheckResponse(conn, LocalCheckResponse{
		OK:       true,
		DaemonID: daemonID,
		Result:   localCheckResultFromExec(res),
	})
}

func isLocalRunnerFallbackError(code string) bool {
	switch strings.TrimSpace(code) {
	case "events_only_runner", "invalid_request", "server_mismatch", "identity_mismatch", "empty_subscription", "unsupported_op":
		return true
	default:
		return false
	}
}

// RunLocalCheckViaSocket delegates execution of one local containerized check
// to the running local gs-runner daemon over its user-private Unix socket so
// local CI shares the daemon's CheckSlots semaphore, container runtime config,
// and image/build caches. Returns ErrLocalRunnerUnavailable when no matching
// local runner is available so callers can fall back transparently to
// checkexec.Run.
func RunLocalCheckViaSocket(
	ctx context.Context,
	socketPath string,
	serverAddr string,
	token string,
	workspaceRoot string,
	spec workflowspec.ExecSpec,
) (checkexec.Result, string, error) {
	socketPath = strings.TrimSpace(socketPath)
	if socketPath == "" || runtime.GOOS == "windows" {
		return checkexec.Result{}, "", ErrLocalRunnerUnavailable
	}
	if strings.TrimSpace(token) == "" || strings.TrimSpace(serverAddr) == "" {
		return checkexec.Result{}, "", ErrLocalRunnerUnavailable
	}
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return checkexec.Result{}, "", err
	}

	var dialer net.Dialer
	dialCtx, cancelDial := context.WithTimeout(ctx, eventsSocketDialTimeout)
	defer cancelDial()
	conn, err := dialer.DialContext(dialCtx, "unix", socketPath)
	if err != nil {
		return checkexec.Result{}, "", fmt.Errorf("%w: %v", ErrLocalRunnerUnavailable, err)
	}
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	defer func() {
		stopCancel()
		_ = conn.Close()
	}()

	req := LocalCheckRequest{
		Op:            LocalSocketOpRunCheck,
		ServerAddr:    serverAddr,
		TokenHash:     TokenFingerprint(token),
		WorkspaceRoot: absRoot,
		Spec:          spec,
	}
	rawReq, err := json.Marshal(req)
	if err != nil {
		return checkexec.Result{}, "", err
	}
	if len(rawReq)+1 > localCheckMaxRequestBytes {
		return checkexec.Result{}, "", ErrLocalRunnerUnavailable
	}
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write(append(rawReq, '\n')); err != nil {
		return checkexec.Result{}, "", fmt.Errorf("%w: %v", ErrLocalRunnerUnavailable, err)
	}
	_ = conn.SetWriteDeadline(time.Time{})

	reader := bufio.NewReader(io.LimitReader(conn, localCheckMaxResponseBytes))
	respLine, err := reader.ReadBytes('\n')
	if err != nil {
		if ctx.Err() != nil {
			return checkexec.Result{}, "", ctx.Err()
		}
		return checkexec.Result{}, "", fmt.Errorf("%w: %v", ErrLocalRunnerUnavailable, err)
	}
	var resp LocalCheckResponse
	if err := json.Unmarshal(respLine, &resp); err != nil {
		return checkexec.Result{}, "", fmt.Errorf("%w: invalid response", ErrLocalRunnerUnavailable)
	}
	if !resp.OK {
		if isLocalRunnerFallbackError(resp.Error) {
			return checkexec.Result{}, "", fmt.Errorf("%w: %s", ErrLocalRunnerUnavailable, resp.Error)
		}
		if resp.Error == "" {
			resp.Error = "local runner check failed"
		}
		return checkexec.Result{}, resp.DaemonID, errors.New(resp.Error)
	}
	if resp.Result == nil {
		return checkexec.Result{}, "", fmt.Errorf("%w: empty result", ErrLocalRunnerUnavailable)
	}
	return resp.Result.toExecResult(), resp.DaemonID, nil
}

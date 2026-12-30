package runnerd

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func buildBlobTarGz(t *testing.T, blobs map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range blobs {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestHandleAssignRunsHTTPArchiveAndCacheRoundTrip(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}

	lockBody := []byte("lock-v2-checksum\n")
	scriptBody := []byte("#!/bin/sh\nmkdir -p .cache_out\necho cached-val > .cache_out/item.txt\ncat lock.txt\n")
	lockHash := objectid.RawContentHash(lockBody)
	scriptHash := objectid.RawContentHash(scriptBody)

	var (
		mu             sync.Mutex
		manifestCalls  int
		blobCalls      int
		planCalls      int
		cacheGetKeys   []string
		cachePutKeys   []string
		cachePutBodies = map[string][]byte{}
		sawBearer      = true
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if r.Header.Get("Authorization") != "Bearer tok_run_http_1" {
			sawBearer = false
		}
		mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/runs/archive/manifest":
			mu.Lock()
			manifestCalls++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(runArchiveManifestResponse{
				Checkout: "tree",
				Entries: []runArchiveManifestEntry{
					{Path: "lock.txt", ContentHash: lockHash, Mode: 0o644, Size: int64(len(lockBody))},
					{Path: "run.sh", ContentHash: scriptHash, Mode: 0o755, Size: int64(len(scriptBody))},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/runs/archive/blobs":
			mu.Lock()
			blobCalls++
			mu.Unlock()
			var req struct {
				Hashes []string `json:"hashes"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			out := map[string][]byte{}
			for _, h := range req.Hashes {
				if h == lockHash {
					out[h] = lockBody
				} else if h == scriptHash {
					out[h] = scriptBody
				}
			}
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(buildBlobTarGz(t, out))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/runs/cache/plan":
			mu.Lock()
			planCalls++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(workflowHTTPCachePlanResponse{
				Caches: []workflowHTTPCachePlanEntry{{
					Paths:       []string{".cache_out"},
					Key:         "build-${{ hashFiles('lock.txt') }}",
					RestoreKeys: []string{"build-"},
				}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/runs/cache":
			key := r.URL.Query().Get("key")
			mu.Lock()
			cacheGetKeys = append(cacheGetKeys, key)
			body, ok := cachePutBodies[key]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("X-Cache-Key", key)
			_, _ = w.Write(body)
		case r.Method == http.MethodPut && r.URL.Path == "/v1/runs/cache":
			key := r.URL.Query().Get("key")
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			cachePutKeys = append(cachePutKeys, key)
			cachePutBodies[key] = body
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	sq := newTestAgentSendQueue(32)
	d := newTestCheckDaemon(t)
	d.Host.ServerAddr = "127.0.0.1:50051"
	d.BaseCtx = context.Background()
	d.SendQueue = sq
	d.ArchiveHTTPBaseURL = srv.URL
	d.ArchiveHTTPClient = srv.Client()

	// Run 1: cold archive fetch + cold cache miss -> saves .cache_out tar.gz.
	d.HandleAssignRuns(&corev1.AssignRuns{
		Runs: []*corev1.WorkflowRunAssignment{{
			RunId:          "wrun_http_1",
			ExecutionEpoch: 1,
			LeaseId:        "lease_1",
			WorkflowId:     "build",
			Account:        "acme",
			RunToken:       "tok_run_http_1",
			Checkout:       "tree",
			Command:        "./run.sh",
		}},
	})

	u1 := collectCheckRunUpdates(sq.Ch, "wrun_http_1")
	if len(u1) < 2 || !u1[len(u1)-1].GetFinal() || u1[len(u1)-1].GetConclusion() != "success" {
		t.Fatalf("run 1 updates = %+v, want final success", u1)
	}

	mu.Lock()
	gotManifest1, gotBlobs1, gotPlan1 := manifestCalls, blobCalls, planCalls
	gotPutKeys := append([]string(nil), cachePutKeys...)
	gotBearer := sawBearer
	mu.Unlock()
	if !gotBearer {
		t.Fatal("expected Authorization: Bearer tok_run_http_1 on all archive/cache requests")
	}
	if gotManifest1 != 1 || gotBlobs1 != 1 || gotPlan1 != 1 {
		t.Fatalf("run 1 calls = (manifest=%d, blobs=%d, plan=%d), want (1, 1, 1)", gotManifest1, gotBlobs1, gotPlan1)
	}
	if len(gotPutKeys) != 1 || !strings.HasPrefix(gotPutKeys[0], "build-") {
		t.Fatalf("run 1 cachePutKeys = %v, want 1 build-<hash> key", gotPutKeys)
	}

	// Run 2: warm ObjectCache (0 blob fetches!) + exact HTTP cache hit!
	d.HandleAssignRuns(&corev1.AssignRuns{
		Runs: []*corev1.WorkflowRunAssignment{{
			RunId:          "wrun_http_2",
			ExecutionEpoch: 1,
			LeaseId:        "lease_2",
			WorkflowId:     "build",
			Account:        "acme",
			RunToken:       "tok_run_http_1",
			Checkout:       "tree",
			Command:        `test "$(cat .cache_out/item.txt)" = "cached-val"`,
		}},
	})

	u2 := collectCheckRunUpdates(sq.Ch, "wrun_http_2")
	if len(u2) < 2 || !u2[len(u2)-1].GetFinal() || u2[len(u2)-1].GetConclusion() != "success" {
		t.Fatalf("run 2 updates = %+v, want final success (hydrated from HTTP cache)", u2)
	}
	mu.Lock()
	gotBlobs2 := blobCalls
	gotPutCount2 := len(cachePutKeys)
	mu.Unlock()
	if gotBlobs2 != 1 {
		t.Fatalf("run 2 triggered extra blob fetch (blobCalls=%d), want 1 (warm ObjectCache)", gotBlobs2)
	}
	if gotPutCount2 != 1 {
		t.Fatalf("exact cache hit should not re-upload cache (putCount=%d, want 1)", gotPutCount2)
	}
	_ = cacheGetKeys
}

func TestHandleAssignRunsAgentDispatchOutputsAndEpochFencedCancel(t *testing.T) {
	started := make(chan AgentExecOptions, 2)
	canceled := make(chan struct{}, 2)

	sq := newTestAgentSendQueue(32)
	d := newTestCheckDaemon(t)
	d.Host.ServerAddr = "127.0.0.1:50051"
	d.BaseCtx = context.Background()
	d.SendQueue = sq
	d.AgentHarnesses = []string{"claude"}
	d.AgentSandbox = AgentSandboxHost
	d.AgentJobRunner = func(ctx context.Context, opts AgentExecOptions) AgentExecResult {
		started <- opts
		if opts.OnLogLine != nil {
			opts.OnLogLine("stdout", "agent step started "+opts.RunID)
		}
		if opts.RunID == "wrun_agent_cancel" {
			<-ctx.Done()
			canceled <- struct{}{}
			return AgentExecResult{Canceled: true, Err: ctx.Err()}
		}
		return AgentExecResult{
			ExitCode: 0,
			Outputs:  map[string]string{"pr_url": "https://example.test/cs/1"},
		}
	}

	// 1. Successful BYOA agent run via AssignRuns emits live logs + outputs + success.
	d.HandleAssignRuns(&corev1.AssignRuns{
		Runs: []*corev1.WorkflowRunAssignment{{
			RunId:          "wrun_agent_ok",
			ExecutionEpoch: 1,
			LeaseId:        "lease_ag_1",
			WorkflowId:     "review-agent",
			Account:        "acme",
			Action:         "agent",
			CommitId:       "sha256:abc123",
			Agent: &corev1.RunnerAgentAssignment{
				Harness:        "claude",
				Model:          "claude-sonnet",
				Prompt:         "Review this diff",
				EphemeralToken: "gsk_ephemeral_secret_val",
				Slice:          "acme/app",
			},
		}},
	})
	opts := <-started
	if opts.Harness != "claude" || opts.Model != "claude-sonnet" || opts.GSToken != "gsk_ephemeral_secret_val" || opts.PinnedCommitID != "sha256:abc123" {
		t.Fatalf("unexpected AgentExecOptions: %+v", opts)
	}
	updates := collectCheckRunUpdates(sq.Ch, "wrun_agent_ok")
	if len(updates) < 3 {
		t.Fatalf("expected running + log + terminal updates, got %d", len(updates))
	}
	final := updates[len(updates)-1]
	if !final.GetFinal() || final.GetConclusion() != "success" || final.GetExecutionEpoch() != 1 {
		t.Fatalf("unexpected agent final update: %+v", final)
	}
	if final.GetOutputs()["pr_url"] != "https://example.test/cs/1" {
		t.Fatalf("missing agent outputs in terminal update: %+v", final.GetOutputs())
	}

	// 2. Epoch-fenced cancellation: stale epoch ignored, matching epoch cancels.
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.HandleAssignRuns(&corev1.AssignRuns{
			Runs: []*corev1.WorkflowRunAssignment{{
				RunId:          "wrun_agent_cancel",
				ExecutionEpoch: 2,
				LeaseId:        "lease_ag_2",
				WorkflowId:     "review-agent",
				Account:        "acme",
				Action:         "agent",
				Agent:          &corev1.RunnerAgentAssignment{Harness: "claude", Prompt: "wait"},
			}},
		})
	}()
	<-started

	// Stale epoch 1 must NOT cancel epoch 2!
	d.HandleCancelAssignedRun(&corev1.CancelAssignedRun{RunId: "wrun_agent_cancel", ExecutionEpoch: 1})
	select {
	case <-canceled:
		t.Fatal("stale-epoch CancelAssignedRun canceled active epoch 2 run")
	case <-time.After(60 * time.Millisecond):
	}

	// Matching epoch 2 cancels cleanly.
	d.HandleCancelAssignedRun(&corev1.CancelAssignedRun{RunId: "wrun_agent_cancel", ExecutionEpoch: 2})
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("matching-epoch CancelAssignedRun did not cancel active agent run")
	}
	<-done
	cancelUpdates := collectCheckRunUpdates(sq.Ch, "wrun_agent_cancel")
	lastCancel := cancelUpdates[len(cancelUpdates)-1]
	if !lastCancel.GetFinal() || lastCancel.GetConclusion() != "canceled" || lastCancel.GetExecutionEpoch() != 2 {
		t.Fatalf("unexpected canceled terminal update: %+v", lastCancel)
	}
}

func TestHandleAssignRunsEpochDedupAndConfidentialCacheScope(t *testing.T) {
	sq := newTestAgentSendQueue(32)
	d := newTestCheckDaemon(t)
	d.Host.ServerAddr = "127.0.0.1:50051"
	d.BaseCtx = context.Background()
	d.SendQueue = sq

	var seenScopes []string
	var runs int
	d.RunExecHook = func(_ context.Context, _ string, spec workflowspec.ExecSpec) (checkexec.Result, error) {
		runs++
		seenScopes = append(seenScopes, spec.Scope)
		return checkexec.Result{Status: "passed", ExitCode: 0, Summary: "ok"}, nil
	}

	assign := func(epoch int32, confidential bool) *corev1.AssignRuns {
		return &corev1.AssignRuns{
			Runs: []*corev1.WorkflowRunAssignment{{
				RunId:             "wrun_epoch_test",
				ExecutionEpoch:    epoch,
				WorkflowId:        "release/deploy",
				Account:           "acme",
				SliceId:           "sl_1",
				Checkout:          "none",
				Command:           "true",
				ConfidentialCache: confidential,
			}},
		}
	}

	// Epoch 1 runs once; duplicate epoch 1 is deduped; epoch 2 executes again.
	d.HandleAssignRuns(assign(1, false))
	d.HandleAssignRuns(assign(1, false))
	d.HandleAssignRuns(assign(2, true))

	if runs != 2 {
		t.Fatalf("runs executed = %d, want 2 (epoch 1 once + epoch 2 once)", runs)
	}
	if len(seenScopes) != 2 || seenScopes[0] != "sl_1" || seenScopes[1] != "sl_1:confidential:release/deploy" {
		t.Fatalf("scopes = %v, want [sl_1 sl_1:confidential:release/deploy]", seenScopes)
	}
}

func TestStandbyWakesOnEligibleQueuedWithoutPendingFlag(t *testing.T) {
	t.Setenv("GITSLICE_RUNNER_POLL_INTERVAL", "10ms")
	var polls atomic.Int32
	d, _ := standbyDaemon(func(context.Context) (*corev1.StandbyPollResponse, error) {
		n := polls.Add(1)
		return &corev1.StandbyPollResponse{
			RunnerId: "runner_eq_1",
			Pending:  false,
			EligibleQueued: func() int32 {
				if n >= 2 {
					return 3
				}
				return 0
			}(),
			PollAfterMs: 30000,
		}, nil
	})
	if err := d.Standby(context.Background()); err != nil {
		t.Fatalf("Standby err = %v, want nil when EligibleQueued > 0", err)
	}
	if polls.Load() != 2 {
		t.Fatalf("polls = %d, want 2", polls.Load())
	}
}

func TestResolveRunLogicalWorkDirAccountRelativeAndTraversalGuards(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "services", "checkout"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}

	got, err := ResolveRunLogicalWorkDir(root, &corev1.WorkflowRunAssignment{
		CheckoutLayout: "account_relative",
		WorkingDir:     "services/checkout",
	})
	if err != nil || got != "/services/checkout" {
		t.Fatalf("account_relative valid = (%q, %v), want (/services/checkout, nil)", got, err)
	}

	if _, err := ResolveRunLogicalWorkDir(root, &corev1.WorkflowRunAssignment{
		CheckoutLayout: "account_relative",
		WorkingDir:     "../escape",
	}); err == nil {
		t.Fatal("expected traversal working_dir to be rejected")
	}

	if _, err := ResolveRunLogicalWorkDir(root, &corev1.WorkflowRunAssignment{
		CheckoutLayout: "account_relative",
		WorkingDir:     "escape/sub",
	}); err == nil {
		t.Fatal("expected symlink escape working_dir to be rejected")
	}
}

func TestDaemonChecksSuccessEmitsEmptySummary(t *testing.T) {
	sq := newTestAgentSendQueue(32)
	d := newTestCheckDaemon(t)
	d.Host.ServerAddr = "127.0.0.1:50051"
	d.BaseCtx = context.Background()
	d.SendQueue = sq

	var nextResult checkexec.Result
	d.RunExecHook = func(_ context.Context, _ string, _ workflowspec.ExecSpec) (checkexec.Result, error) {
		return nextResult, nil
	}
	d.AgentHarnesses = []string{"agy"}
	d.AgentSandbox = AgentSandboxHost
	d.AgentJobRunner = func(_ context.Context, _ AgentExecOptions) AgentExecResult {
		return AgentExecResult{ExitCode: 0}
	}

	lastFinalUpdate := func(runID string) *corev1.WorkflowRunUpdate {
		t.Helper()
		updates := collectCheckRunUpdates(sq.Ch, runID)
		if len(updates) == 0 {
			t.Fatalf("no WorkflowRunUpdate emitted for %s", runID)
		}
		last := updates[len(updates)-1]
		if !last.GetFinal() {
			t.Fatalf("last update for %s is not final: %+v", runID, last)
		}
		return last
	}

	// 1. Passing bash check where checkexec reports Summary="exit 0" must emit empty summary.
	nextResult = checkexec.Result{Status: "passed", ExitCode: 0, Summary: "exit 0"}
	d.HandleAssignRuns(&corev1.AssignRuns{
		Runs: []*corev1.WorkflowRunAssignment{{
			RunId:          "wrun_pass_summary",
			ExecutionEpoch: 1,
			WorkflowId:     "src/vet",
			Account:        "acme",
			Checkout:       "none",
			Command:        "true",
		}},
	})
	passUpd := lastFinalUpdate("wrun_pass_summary")
	if passUpd.GetConclusion() != "success" || passUpd.GetSummary() != "" {
		t.Fatalf("passing bash final update = (conclusion=%q summary=%q), want (success, \"\")", passUpd.GetConclusion(), passUpd.GetSummary())
	}

	// 2. Passing agent run must also emit empty summary (not "exit 0").
	d.HandleAssignRuns(&corev1.AssignRuns{
		Runs: []*corev1.WorkflowRunAssignment{{
			RunId:          "wrun_agent_pass_summary",
			ExecutionEpoch: 1,
			WorkflowId:     "review-agent",
			Account:        "acme",
			Action:         "agent",
			Agent:          &corev1.RunnerAgentAssignment{Harness: "agy", Prompt: "ok"},
		}},
	})
	agentPassUpd := lastFinalUpdate("wrun_agent_pass_summary")
	if agentPassUpd.GetConclusion() != "success" || agentPassUpd.GetSummary() != "" {
		t.Fatalf("passing agent final update = (conclusion=%q summary=%q), want (success, \"\")", agentPassUpd.GetConclusion(), agentPassUpd.GetSummary())
	}

	// 3. Failing bash check must still emit its failure summary.
	nextResult = checkexec.Result{Status: "failed", ExitCode: 1, Summary: "exit 1: vet failed"}
	d.HandleAssignRuns(&corev1.AssignRuns{
		Runs: []*corev1.WorkflowRunAssignment{{
			RunId:          "wrun_fail_summary",
			ExecutionEpoch: 1,
			WorkflowId:     "src/vet",
			Account:        "acme",
			Checkout:       "none",
			Command:        "false",
		}},
	})
	failUpd := lastFinalUpdate("wrun_fail_summary")
	if failUpd.GetConclusion() != "failure" || failUpd.GetSummary() != "exit 1: vet failed" {
		t.Fatalf("failing bash final update = (conclusion=%q summary=%q), want (failure, %q)", failUpd.GetConclusion(), failUpd.GetSummary(), "exit 1: vet failed")
	}
}

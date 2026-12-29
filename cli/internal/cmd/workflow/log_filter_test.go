package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func TestExtractFailureLogsFiltersInfoNoiseAcrossLanguages(t *testing.T) {
	t.Run("go test failure without INFO flood", func(t *testing.T) {
		log := strings.Join([]string{
			"2026-12-17T05:00:01Z INFO booting test server",
			"2026-12-17T05:00:01Z INFO retry failed_attempts=0 error=nil",
			"=== RUN   TestPass",
			"--- PASS: TestPass (0.01s)",
			"=== RUN   TestFlaky",
			"2026-12-17T05:00:02Z INFO handling submit changeset=cs_1",
			"--- FAIL: TestFlaky (0.12s)",
			"    flaky_test.go:42: expected submitted, got draft",
			"    flaky_test.go:43: body: blocked",
			"2026-12-17T05:00:03Z INFO shutting down server",
			"2026-12-17T05:00:03Z DEBUG connection closed",
			"FAIL\tgitslice.io/gitslice/cli\t1.234s",
		}, "\n") + "\n"

		got := ExtractFailureLogs(log, 0)
		for _, want := range []string{
			"--- FAIL: TestFlaky (0.12s)",
			"    flaky_test.go:42: expected submitted, got draft",
			"    flaky_test.go:43: body: blocked",
			"FAIL\tgitslice.io/gitslice/cli\t1.234s",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("ExtractFailureLogs missing %q:\n%s", want, got)
			}
		}
		for _, noise := range []string{"INFO booting", "INFO retry", "INFO handling", "INFO shutting down", "DEBUG connection", "--- PASS:"} {
			if strings.Contains(got, noise) {
				t.Errorf("ExtractFailureLogs leaked noise %q:\n%s", noise, got)
			}
		}
	})

	t.Run("go panic and data race", func(t *testing.T) {
		log := strings.Join([]string{
			`{"level":"info","msg":"starting"}`,
			"panic: runtime error: invalid memory address or nil pointer dereference",
			"goroutine 19 [running]:",
			"gitslice.io/gitslice/cli.foo()",
			"\t/src/foo.go:12 +0x20",
			`{"level":"info","msg":"cleanup"}`,
		}, "\n")
		got := ExtractFailureLogs(log, 0)
		if !strings.Contains(got, "panic: runtime error") || !strings.Contains(got, "/src/foo.go:12") {
			t.Fatalf("missing panic stack:\n%s", got)
		}
		if strings.Contains(got, `"level":"info"`) {
			t.Fatalf("leaked JSON info log:\n%s", got)
		}
	})

	t.Run("typescript and vitest errors", func(t *testing.T) {
		log := strings.Join([]string{
			"[INFO] running pnpm test",
			"src/app.tsx(14,5): error TS2345: Argument of type 'number' is not assignable to parameter of type 'string'.",
			"[INFO] done",
		}, "\n")
		got := ExtractFailureLogs(log, 0)
		if !strings.Contains(got, "error TS2345:") || strings.Contains(got, "[INFO]") {
			t.Fatalf("unexpected TS failure extract:\n%s", got)
		}
	})

	t.Run("pytest traceback", func(t *testing.T) {
		log := strings.Join([]string{
			"INFO collecting tests",
			"FAILED tests/test_auth.py::test_token",
			"Traceback (most recent call last):",
			"  File \"tests/test_auth.py\", line 10, in test_token",
			"    assert resp.status == 200",
			"AssertionError: 403 != 200",
			"INFO teardown complete",
		}, "\n")
		got := ExtractFailureLogs(log, 0)
		if !strings.Contains(got, "FAILED tests/test_auth.py::test_token") || !strings.Contains(got, "AssertionError: 403 != 200") {
			t.Fatalf("missing pytest excerpt:\n%s", got)
		}
		if strings.Contains(got, "INFO collecting") || strings.Contains(got, "INFO teardown") {
			t.Fatalf("leaked INFO noise:\n%s", got)
		}
	})

	t.Run("fallback generic error without standard marker", func(t *testing.T) {
		log := "level=info msg=starting\nmigration parity mismatch in 0091.sql\nlevel=info msg=done\n"
		got := ExtractFailureLogs(log, 0)
		if !strings.Contains(got, "migration parity mismatch") || strings.Contains(got, "level=info") {
			t.Fatalf("unexpected fallback extract:\n%s", got)
		}
	})

	t.Run("checkexec service failure and exited with exit code N", func(t *testing.T) {
		log := strings.Join([]string{
			"service postgres (postgres:16) was not ready after 1m0s; its last log lines:",
			"2026-12-22 12:00:01 UTC [1] LOG: database system is ready to accept connections",
			"last readiness probe (pg_isready -U postgres -h 127.0.0.1) failed: exit status 2",
			"check runner exited with exit code 1",
		}, "\n") + "\n"
		got := ExtractFailureLogs(log, 0)
		for _, want := range []string{
			"service postgres (postgres:16) was not ready after 1m0s",
			"last readiness probe (pg_isready -U postgres -h 127.0.0.1) failed: exit status 2",
			"check runner exited with exit code 1",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("ExtractFailureLogs missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("clean passing log returns empty", func(t *testing.T) {
		log := "2026-12-17T05:00:00Z INFO ok\n=== RUN TestA\n--- PASS: TestA (0.00s)\nok\texample.com/pkg\t0.01s\n"
		if got := ExtractFailureLogs(log, 0); got != "" {
			t.Fatalf("expected empty failures extract on clean log, got %q", got)
		}
	})
}

func TestFilterLogTextCompositionAndValidation(t *testing.T) {
	if _, err := (LogFilterOptions{Tail: -1}).Validate(); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("negative tail err = %v, want invalid_args", err)
	}
	if _, err := (LogFilterOptions{GrepContext: -1}).Validate(); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("negative context err = %v, want invalid_args", err)
	}
	if _, err := (LogFilterOptions{Grep: "["}).Validate(); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("invalid grep err = %v, want invalid_args", err)
	}

	log := strings.Join([]string{
		"2026-12-17T05:00:00Z INFO start",
		"--- FAIL: TestOne (0.1s)",
		"    one_test.go:10: err1",
		"2026-12-17T05:00:01Z INFO mid",
		"--- FAIL: TestTwo (0.2s)",
		"    two_test.go:20: err2",
		"    two_test.go:21: detail2",
	}, "\n") + "\n"

	got := FilterLogText(log, LogFilterOptions{Failures: true, Tail: 2}, nil)
	want := "    two_test.go:20: err2\n    two_test.go:21: detail2\n"
	if got != want {
		t.Fatalf("FilterLogText(--failures --tail 2) = %q, want %q", got, want)
	}
}

type fakeLogsServer struct {
	corev1.UnimplementedWorkflowServiceServer
	corev1.UnimplementedCheckServiceServer

	runs        map[string]*corev1.WorkflowRun
	runLogs     map[string][]*corev1.WorkflowRunLog
	verdicts    map[string][]*corev1.CheckVerdict
	evidenceLog map[string]string
}

func (f *fakeLogsServer) GetRun(_ context.Context, req *corev1.GetRunRequest) (*corev1.WorkflowRun, error) {
	return f.runs[req.GetRunId()], nil
}

func (f *fakeLogsServer) ListRunLogs(_ context.Context, req *corev1.ListRunLogsRequest) (*corev1.ListRunLogsResponse, error) {
	var out []*corev1.WorkflowRunLog
	for _, l := range f.runLogs[req.GetRunId()] {
		if l.Seq > req.GetAfterSeq() {
			out = append(out, l)
		}
	}
	return &corev1.ListRunLogsResponse{Logs: out}, nil
}

func (f *fakeLogsServer) ListChecks(_ context.Context, req *corev1.ListChecksRequest) (*corev1.ListChecksResponse, error) {
	return &corev1.ListChecksResponse{Checks: f.verdicts[req.GetChangesetId()]}, nil
}

func (f *fakeLogsServer) GetCheckEvidenceLog(_ context.Context, req *corev1.GetCheckEvidenceLogRequest) (*corev1.GetCheckEvidenceLogResponse, error) {
	return &corev1.GetCheckEvidenceLogResponse{
		EvidenceId: req.GetEvidenceId(),
		Content:    f.evidenceLog[req.GetEvidenceId()],
	}, nil
}

func TestWorkflowLogsCLIFlagsFailuresAndEvidenceFallback(t *testing.T) {
	noisyFailLog := strings.Join([]string{
		"2026-12-17T05:00:00Z INFO booting",
		"--- FAIL: TestBoom (0.05s)",
		"    boom_test.go:19: expected 200, got 500",
		"2026-12-17T05:00:01Z INFO cleanup",
		"FAIL\texample.com/app\t0.10s",
	}, "\n") + "\n"

	srv := &fakeLogsServer{
		runs: map[string]*corev1.WorkflowRun{
			"wrun_fail": {Id: "wrun_fail", Phase: "completed", Conclusion: "failure", WorkflowId: "src/test"},
			"wrun_pass": {Id: "wrun_pass", Phase: "completed", Conclusion: "success", WorkflowId: "src/vet"},
		},
		runLogs: map[string][]*corev1.WorkflowRunLog{
			"wrun_fail": {{Seq: 1, Stream: "stdout", Chunk: noisyFailLog}},
			"wrun_pass": {{Seq: 1, Stream: "stdout", Chunk: "2026-12-17T05:00:00Z INFO all good\n"}},
		},
		verdicts: map[string][]*corev1.CheckVerdict{
			"cs_1": {
				{
					CheckKey: "src/local-attest",
					Status:   "failed",
					ActiveEvidence: &corev1.CheckEvidence{
						Id:           "cev_1",
						EvidenceKind: "user_attestation",
						HasLog:       true,
					},
				},
			},
		},
		evidenceLog: map[string]string{
			"cev_1": noisyFailLog,
		},
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	corev1.RegisterWorkflowServiceServer(gs, srv)
	corev1.RegisterCheckServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	var stdout, stderr bytes.Buffer
	app := &wfTestApp{
		cwd:    t.TempDir(),
		conn:   conn,
		stdout: &stdout,
		stderr: &stderr,
		csByID: map[string]*corev1.Changeset{
			"cs_1": {Id: "cs_1", CurrentPatchsetId: "ps_1"},
		},
	}

	// 1. Workflow run --failures (text)
	if err := runLogsWithOptions(app, Deps{}, context.Background(), clibase.Options{Format: "text"}, logsCommandOptions{
		Target: "wrun_fail",
		Filter: LogFilterOptions{Failures: true},
	}); err != nil {
		t.Fatalf("runLogsWithOptions --failures: %v", err)
	}
	if !strings.Contains(stdout.String(), "--- FAIL: TestBoom") || strings.Contains(stdout.String(), "INFO booting") {
		t.Fatalf("wrun --failures stdout =\n%s", stdout.String())
	}

	// 2. Workflow run --failures --tail 1 --json
	stdout.Reset()
	if err := runLogsWithOptions(app, Deps{}, context.Background(), clibase.Options{Format: "json"}, logsCommandOptions{
		Target: "wrun_fail",
		Filter: LogFilterOptions{Failures: true, Tail: 1},
	}); err != nil {
		t.Fatalf("runLogsWithOptions --failures --tail --json: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal wrun json: %v", err)
	}
	if payload["run_id"] != "wrun_fail" || payload["failures_only"] != true || !strings.Contains(payload["log"].(string), "FAIL\texample.com/app") {
		t.Fatalf("unexpected wrun json payload: %#v", payload)
	}

	// 3. Local attestation check evidence log fallback --failures --json
	stdout.Reset()
	if err := runLogsWithOptions(app, Deps{}, context.Background(), clibase.Options{Format: "json"}, logsCommandOptions{
		Changeset: "cs_1",
		Target:    "local-attest",
		Filter:    LogFilterOptions{Failures: true},
	}); err != nil {
		t.Fatalf("runLogsWithOptions evidence fallback: %v", err)
	}
	var evPayload map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &evPayload); err != nil {
		t.Fatalf("unmarshal evidence json: %v", err)
	}
	if evPayload["evidence_id"] != "cev_1" || evPayload["check_key"] != "src/local-attest" || evPayload["failures_only"] != true {
		t.Fatalf("unexpected evidence json payload: %#v", evPayload)
	}
	if strings.Contains(evPayload["log"].(string), "INFO cleanup") || !strings.Contains(evPayload["log"].(string), "boom_test.go:19") {
		t.Fatalf("unexpected evidence filtered log: %q", evPayload["log"])
	}

	// 4. Clean workflow run with --failures prints note on stderr and empty stdout.
	stdout.Reset()
	stderr.Reset()
	if err := runLogsWithOptions(app, Deps{}, context.Background(), clibase.Options{Format: "text"}, logsCommandOptions{
		Target: "wrun_pass",
		Filter: LogFilterOptions{Failures: true},
	}); err != nil {
		t.Fatalf("runLogsWithOptions wrun_pass --failures: %v", err)
	}
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "no failure lines matched") {
		t.Fatalf("wrun_pass --failures stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	// 5. Verify Cobra flag registration for --failures, --tail, --grep, --context, --follow on `gs workflow logs`.
	cmd := NewCommand(app, &clibase.Options{Format: "text"}, Deps{})
	logsSub, _, err := cmd.Find([]string{"logs"})
	if err != nil || logsSub == nil {
		t.Fatalf("find logs subcommand: %v", err)
	}
	for _, flag := range []string{"tail", "failures", "grep", "context", "follow", "jsonl"} {
		if logsSub.Flags().Lookup(flag) == nil {
			t.Errorf("gs workflow logs missing --%s flag", flag)
		}
	}
}

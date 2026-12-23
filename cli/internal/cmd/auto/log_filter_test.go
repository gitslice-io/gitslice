package auto

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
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
	corev1.UnimplementedAutomationServiceServer
	corev1.UnimplementedCheckServiceServer

	autoRuns  map[string]*corev1.AutomationRun
	autoLogs  map[string][]*corev1.AutomationRunLog
	checkRuns map[string]*corev1.CheckRun
	checkLogs map[string][]*corev1.CheckRunLog
}

func (f *fakeLogsServer) GetAutomationRun(_ context.Context, req *corev1.GetAutomationRunRequest) (*corev1.AutomationRun, error) {
	return f.autoRuns[req.GetRunId()], nil
}

func (f *fakeLogsServer) ListAutomationRunLogs(_ context.Context, req *corev1.ListAutomationRunLogsRequest) (*corev1.ListAutomationRunLogsResponse, error) {
	var out []*corev1.AutomationRunLog
	for _, l := range f.autoLogs[req.GetRunId()] {
		if l.Seq > req.GetAfterSeq() {
			out = append(out, l)
		}
	}
	return &corev1.ListAutomationRunLogsResponse{Logs: out}, nil
}

func (f *fakeLogsServer) GetCheckRun(_ context.Context, req *corev1.GetCheckRunRequest) (*corev1.CheckRun, error) {
	return f.checkRuns[req.GetRunId()], nil
}

func (f *fakeLogsServer) StreamCheckRun(req *corev1.StreamCheckRunRequest, stream corev1.CheckService_StreamCheckRunServer) error {
	for _, l := range f.checkLogs[req.GetRunId()] {
		if l.Seq > req.GetAfterSeq() {
			if err := stream.Send(l); err != nil {
				return err
			}
		}
	}
	return nil
}

type sessionApp struct {
	*stubApp
	conn *grpc.ClientConn
}

type fakeAutoSession struct {
	ctx  context.Context
	conn *grpc.ClientConn
}

func (s *fakeAutoSession) Config() workspace.UserConfig                { return workspace.UserConfig{} }
func (s *fakeAutoSession) Conn() *grpc.ClientConn                      { return s.conn }
func (s *fakeAutoSession) Ctx() context.Context                        { return s.ctx }
func (s *fakeAutoSession) AuthCtx(ctx context.Context) context.Context { return ctx }
func (s *fakeAutoSession) DefaultAccount() (string, error)             { return "acme", nil }
func (s *fakeAutoSession) ResolveAccount(raw string) (string, error)   { return raw, nil }
func (s *fakeAutoSession) ActiveAccount() (string, error)              { return "acme", nil }
func (s *fakeAutoSession) PersonalAccountSlug() (string, error)        { return "alice", nil }
func (s *fakeAutoSession) ResolveSliceRef(string, bool) (*corev1.SliceRef, error) {
	return &corev1.SliceRef{Account: "acme", Slice: "app"}, nil
}
func (s *fakeAutoSession) ResolveOptionalSliceRef(string) (*corev1.SliceRef, error) {
	return &corev1.SliceRef{Account: "acme", Slice: "app"}, nil
}
func (s *fakeAutoSession) GetChangeset(string) (*corev1.Changeset, error) {
	return &corev1.Changeset{}, nil
}
func (s *fakeAutoSession) Auth() corev1.AuthServiceClient { return corev1.NewAuthServiceClient(s.conn) }
func (s *fakeAutoSession) Slice() corev1.SliceServiceClient {
	return corev1.NewSliceServiceClient(s.conn)
}
func (s *fakeAutoSession) Changeset() corev1.ChangesetServiceClient {
	return corev1.NewChangesetServiceClient(s.conn)
}
func (s *fakeAutoSession) ChangesetStack() corev1.ChangesetStackServiceClient {
	return corev1.NewChangesetStackServiceClient(s.conn)
}
func (s *fakeAutoSession) Repository() corev1.RepositoryServiceClient {
	return corev1.NewRepositoryServiceClient(s.conn)
}
func (s *fakeAutoSession) Blob() corev1.BlobServiceClient { return corev1.NewBlobServiceClient(s.conn) }
func (s *fakeAutoSession) Runner() corev1.RunnerServiceClient {
	return corev1.NewRunnerServiceClient(s.conn)
}
func (s *fakeAutoSession) Check() corev1.CheckServiceClient {
	return corev1.NewCheckServiceClient(s.conn)
}
func (s *fakeAutoSession) Secret() corev1.SecretServiceClient {
	return corev1.NewSecretServiceClient(s.conn)
}
func (s *fakeAutoSession) Automation() corev1.AutomationServiceClient {
	return corev1.NewAutomationServiceClient(s.conn)
}
func (s *fakeAutoSession) Notification() corev1.NotificationServiceClient {
	return corev1.NewNotificationServiceClient(s.conn)
}
func (s *fakeAutoSession) Issue() corev1.IssueServiceClient {
	return corev1.NewIssueServiceClient(s.conn)
}

func (a *sessionApp) WithSession(ctx context.Context, fn func(clibase.Session) error) error {
	return fn(&fakeAutoSession{ctx: ctx, conn: a.conn})
}

func TestAutoLogsCLIFlagsFailuresAndTailForAutomationAndCheckRuns(t *testing.T) {
	noisyFailLog := strings.Join([]string{
		"2026-12-17T05:00:00Z INFO booting",
		"--- FAIL: TestBoom (0.05s)",
		"    boom_test.go:19: expected 200, got 500",
		"2026-12-17T05:00:01Z INFO cleanup",
		"FAIL\texample.com/app\t0.10s",
	}, "\n") + "\n"

	srv := &fakeLogsServer{
		autoRuns: map[string]*corev1.AutomationRun{
			"arun_fail": {Id: "arun_fail", Status: "failed", AutomationId: "src/test"},
		},
		autoLogs: map[string][]*corev1.AutomationRunLog{
			"arun_fail": {{Seq: 1, Stream: "stdout", Chunk: noisyFailLog}},
		},
		checkRuns: map[string]*corev1.CheckRun{
			"run_fail": {Id: "run_fail", CheckName: "src/test", Status: "failed"},
			"run_pass": {Id: "run_pass", CheckName: "src/vet", Status: "passed"},
		},
		checkLogs: map[string][]*corev1.CheckRunLog{
			"run_fail": {{Seq: 1, Stream: "stdout", Chunk: noisyFailLog}},
			"run_pass": {{Seq: 1, Stream: "stdout", Chunk: "2026-12-17T05:00:00Z INFO all good\n"}},
		},
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	corev1.RegisterAutomationServiceServer(gs, srv)
	corev1.RegisterCheckServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	app := &sessionApp{stubApp: newStubApp(t.TempDir()), conn: conn}

	// 1. Automation run --failures (text)
	if err := runLogsFiltered(app, Deps{}, context.Background(), clibase.Options{Format: "text"}, "", "arun_fail", "", false, LogFilterOptions{Failures: true}); err != nil {
		t.Fatalf("runLogsFiltered --failures: %v", err)
	}
	if !strings.Contains(app.stdout.String(), "--- FAIL: TestBoom") || strings.Contains(app.stdout.String(), "INFO booting") {
		t.Fatalf("arun --failures stdout =\n%s", app.stdout.String())
	}

	// 2. Automation run --failures --tail 1 --json
	app.stdout.Reset()
	if err := runLogsFiltered(app, Deps{}, context.Background(), clibase.Options{Format: "json"}, "", "arun_fail", "", false, LogFilterOptions{Failures: true, Tail: 1}); err != nil {
		t.Fatalf("runLogsFiltered --failures --tail --json: %v", err)
	}
	var autoPayload map[string]any
	if err := json.Unmarshal(app.stdout.Bytes(), &autoPayload); err != nil {
		t.Fatalf("unmarshal arun json: %v", err)
	}
	if autoPayload["run_id"] != "arun_fail" || autoPayload["failures_only"] != true || !strings.Contains(autoPayload["log"].(string), "FAIL\texample.com/app") {
		t.Fatalf("unexpected arun json payload: %#v", autoPayload)
	}

	// 3. Check run --failures --json
	app.stdout.Reset()
	if err := runCheckLogs(app, Deps{}, context.Background(), clibase.Options{Format: "json"}, "", "run_fail", false, LogFilterOptions{Failures: true}); err != nil {
		t.Fatalf("runCheckLogs --failures --json: %v", err)
	}
	var checkPayload map[string]any
	if err := json.Unmarshal(app.stdout.Bytes(), &checkPayload); err != nil {
		t.Fatalf("unmarshal run_fail json: %v", err)
	}
	if checkPayload["run_id"] != "run_fail" || checkPayload["check_name"] != "src/test" || checkPayload["failures_only"] != true {
		t.Fatalf("unexpected check json payload: %#v", checkPayload)
	}
	if strings.Contains(checkPayload["log"].(string), "INFO cleanup") || !strings.Contains(checkPayload["log"].(string), "boom_test.go:19") {
		t.Fatalf("unexpected check filtered log: %q", checkPayload["log"])
	}

	// 4. Clean check run with --failures prints note on stderr and empty stdout.
	app.stdout.Reset()
	app.stderr.Reset()
	if err := runCheckLogs(app, Deps{}, context.Background(), clibase.Options{Format: "text"}, "", "run_pass", false, LogFilterOptions{Failures: true}); err != nil {
		t.Fatalf("runCheckLogs run_pass --failures: %v", err)
	}
	if app.stdout.Len() != 0 || !strings.Contains(app.stderr.String(), "no failure lines matched") {
		t.Fatalf("run_pass --failures stdout=%q stderr=%q", app.stdout.String(), app.stderr.String())
	}

	// 5. Verify Cobra flag registration for --failures and --tail on `gs auto logs`.
	cmd := NewCommand(app, &clibase.Options{Format: "text"}, Deps{})
	logsSub, _, err := cmd.Find([]string{"logs"})
	if err != nil || logsSub == nil {
		t.Fatalf("find logs subcommand: %v", err)
	}
	for _, flag := range []string{"tail", "failures", "grep", "context", "follow"} {
		if logsSub.Flags().Lookup(flag) == nil {
			t.Errorf("gs auto logs missing --%s flag", flag)
		}
	}
}

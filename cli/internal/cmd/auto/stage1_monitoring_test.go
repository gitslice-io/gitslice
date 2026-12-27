package auto

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func TestAutoRunShowRunsRerunClickableURLsAndWebURLJSON(t *testing.T) {
	t.Setenv("GS_WEB_URL", "https://gitslice.test")
	t.Setenv("GITSLICE_WEB_URL", "")

	srv := &fakeFollowServer{
		getRun: func(_ int, id string) *corev1.AutomationRun {
			return &corev1.AutomationRun{
				Id:           id,
				AutomationId: "ops/apply-vm-config",
				Status:       "succeeded",
				Action:       "bash",
				EventKind:    "manual",
				CreatedAt:    "2026-12-20T00:00:00Z",
				StartedAt:    "2026-12-20T00:00:02Z",
				FinishedAt:   "2026-12-20T00:00:12Z",
			}
		},
		listRuns: func(_ int) []*corev1.AutomationRun {
			return []*corev1.AutomationRun{
				{
					Id:           "arun_list_1",
					AutomationId: "ops/apply-vm-config",
					Status:       "succeeded",
					EventKind:    "manual",
					CreatedAt:    "2026-12-20T00:00:00Z",
				},
			}
		},
	}
	app, cleanup := startFakeFollowApp(t, srv)
	defer cleanup()

	// 1. gs auto run default text output prints queued, view:, and watch: hints.
	if err := runRun(app, context.Background(), clibase.Options{Format: "text"}, "gitslice", "ops/apply-vm-config", "", "", "", nil, true, false); err != nil {
		t.Fatalf("runRun(text): %v", err)
	}
	wantRunText := "queued run arun_follow_json of ops/apply-vm-config\n" +
		"view:  https://gitslice.test/runs/arun_follow_json\n" +
		"watch: gs auto logs -f arun_follow_json\n"
	if got := app.stdout.String(); got != wantRunText {
		t.Fatalf("runRun(text) stdout =\n%q\nwant:\n%q", got, wantRunText)
	}

	// 2. gs auto run --json emits web_url.
	app.stdout.Reset()
	if err := runRun(app, context.Background(), clibase.Options{Format: "json"}, "gitslice", "ops/apply-vm-config", "", "", "", nil, true, false); err != nil {
		t.Fatalf("runRun(json): %v", err)
	}
	var runJSON AutomationRunOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &runJSON); err != nil {
		t.Fatalf("unmarshal runRun json: %v\n%s", err, app.stdout.String())
	}
	if runJSON.WebURL != "https://gitslice.test/runs/arun_follow_json" {
		t.Fatalf("runRun web_url = %q, want https://gitslice.test/runs/arun_follow_json", runJSON.WebURL)
	}

	// 3. gs auto show <arun> prints view: + logs: hints and emits web_url in JSON.
	app.stdout.Reset()
	if err := runShow(app, context.Background(), clibase.Options{Format: "text"}, "arun_show_1"); err != nil {
		t.Fatalf("runShow(text): %v", err)
	}
	showText := app.stdout.String()
	for _, want := range []string{
		"view: https://gitslice.test/runs/arun_show_1",
		"logs: gs auto logs arun_show_1",
	} {
		if !strings.Contains(showText, want) {
			t.Fatalf("runShow(text) missing %q:\n%s", want, showText)
		}
	}

	app.stdout.Reset()
	if err := runShow(app, context.Background(), clibase.Options{Format: "json"}, "arun_show_1"); err != nil {
		t.Fatalf("runShow(json): %v", err)
	}
	var showJSON AutomationRunOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &showJSON); err != nil {
		t.Fatalf("unmarshal runShow json: %v", err)
	}
	if showJSON.WebURL != "https://gitslice.test/runs/arun_show_1" {
		t.Fatalf("runShow web_url = %q", showJSON.WebURL)
	}

	// 4. gs auto runs --json emits web_url on each run.
	app.stdout.Reset()
	if err := runRuns(app, context.Background(), clibase.Options{Format: "json"}, "gitslice", "", "", "", "", "", 20, false, 0); err != nil {
		t.Fatalf("runRuns(json): %v", err)
	}
	var runsPayload struct {
		Runs []AutomationRunOutput `json:"runs"`
	}
	if err := json.Unmarshal(app.stdout.Bytes(), &runsPayload); err != nil {
		t.Fatalf("unmarshal runRuns json: %v", err)
	}
	if len(runsPayload.Runs) != 1 || runsPayload.Runs[0].WebURL != "https://gitslice.test/runs/arun_list_1" {
		t.Fatalf("runRuns web_url payload = %+v", runsPayload.Runs)
	}

	// 5. gs auto rerun prints view: + watch: hints and emits web_url in JSON for both arun_ and run_.
	rerunSrv := newFakeRerunServer()
	rerunSrv.checkRuns = []*corev1.CheckRun{
		{Id: "run_chk1", ChangesetId: "cs_79ad586afc0000000000", PatchsetId: "ps_1", CheckName: "src/test", Status: "failed", Attempt: 1},
	}
	rerunSrv.autoRuns = []*corev1.AutomationRun{
		{Id: "arun_dep1", AutomationId: "ops/deploy", ChangesetId: "cs_79ad586afc0000000000", PatchsetId: "ps_1", Status: "failed"},
	}
	rerunApp, _ := startFakeRerunGRPC(t, rerunSrv)

	optsText := clibase.Options{Format: "text", NonInteractive: true}
	cmdCheck := NewCommand(rerunApp, &optsText, Deps{})
	cmdCheck.SetArgs([]string{"rerun", "run_chk1"})
	if err := cmdCheck.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("rerun run_chk1 text: %v", err)
	}
	for _, want := range []string{
		"rerunning src/test as run_chk1_retry (attempt 2)",
		"view:  https://gitslice.test/runs/run_chk1_retry",
		"watch: gs auto logs -f run_chk1_retry",
	} {
		if !strings.Contains(rerunApp.stdout.String(), want) {
			t.Fatalf("rerun check text missing %q:\n%s", want, rerunApp.stdout.String())
		}
	}

	rerunApp.stdout.Reset()
	optsJSON := clibase.Options{Format: "json", NonInteractive: true}
	cmdAuto := NewCommand(rerunApp, &optsJSON, Deps{})
	cmdAuto.SetArgs([]string{"rerun", "arun_dep1"})
	if err := cmdAuto.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("rerun arun_dep1 json: %v", err)
	}
	var rerunAutoJSON AutomationRunOutput
	if err := json.Unmarshal(rerunApp.stdout.Bytes(), &rerunAutoJSON); err != nil {
		t.Fatalf("unmarshal rerun arun json: %v", err)
	}
	if rerunAutoJSON.WebURL != "https://gitslice.test/runs/arun_dep1_retry" {
		t.Fatalf("rerun arun web_url = %q", rerunAutoJSON.WebURL)
	}

	// 6. GITSLICE_WEB_URL fallback works when GS_WEB_URL is empty.
	t.Setenv("GS_WEB_URL", "")
	t.Setenv("GITSLICE_WEB_URL", "https://alt.gitslice.example")
	if got := runWebURL("arun_alt"); got != "https://alt.gitslice.example/runs/arun_alt" {
		t.Fatalf("runWebURL with GITSLICE_WEB_URL = %q", got)
	}
}

func TestAutoShowCheckRunTextAndJSON(t *testing.T) {
	t.Setenv("GS_WEB_URL", "https://gitslice.test")

	srv := &fakeLogsServer{
		checkRuns: map[string]*corev1.CheckRun{
			"run_chk_show": {
				Id:              "run_chk_show",
				CheckName:       "src/e2e-cli",
				Status:          "failed",
				ChangesetId:     "cs_79ad586afc0000000000",
				PatchsetId:      "ps_42",
				Attempt:         2,
				ExitCode:        1,
				Summary:         "1 test failed",
				Provenance:      "automation",
				DaemonName:      "linux-runner-1",
				AutomationRunId: "arun_parent_9",
				CreatedAt:       "2026-12-20T00:00:00Z",
				StartedAt:       "2026-12-20T00:00:04Z",
				FinishedAt:      "2026-12-20T00:00:34Z",
				DurationMs:      30000,
				Metrics: &corev1.RunMetrics{
					SetupMs: 2000,
					RunMs:   28000,
					Runtime: "container",
				},
			},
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
	t.Cleanup(func() { gs.Stop(); _ = lis.Close() })

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	app := &sessionApp{stubApp: newStubApp(t.TempDir()), conn: conn}

	if err := runShow(app, context.Background(), clibase.Options{Format: "text"}, "run_chk_show"); err != nil {
		t.Fatalf("runShow(run_chk_show, text): %v", err)
	}
	text := app.stdout.String()
	for _, want := range []string{
		"run: run_chk_show",
		"check: src/e2e-cli",
		"status: failed",
		"attempt: 2",
		"changeset: 79ad586afc",
		"automation_run: arun_parent_9",
		"daemon: linux-runner-1",
		"duration: 30s",
		"queue: 4s",
		"exit_code: 1",
		"summary: 1 test failed",
		"view: https://gitslice.test/runs/run_chk_show",
		"logs: gs auto logs run_chk_show",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("runShow check text missing %q:\n%s", want, text)
		}
	}

	app.stdout.Reset()
	if err := runShow(app, context.Background(), clibase.Options{Format: "json"}, "run_chk_show"); err != nil {
		t.Fatalf("runShow(run_chk_show, json): %v", err)
	}
	var got CheckRunDetailOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal check show json: %v\n%s", err, app.stdout.String())
	}
	if got.ID != "run_chk_show" || got.CheckName != "src/e2e-cli" || got.Status != "failed" ||
		got.DurationMs != 30000 || got.QueueMs != 4000 || got.AutomationRunID != "arun_parent_9" ||
		got.WebURL != "https://gitslice.test/runs/run_chk_show" {
		t.Fatalf("unexpected CheckRunDetailOutput: %+v", got)
	}
}

func TestAutoLogsFollowJSONWaitsToCompletionAndReportsFailure(t *testing.T) {
	t.Setenv("GS_WEB_URL", "https://gitslice.test")
	prevPoll := autoFollowPollInterval
	autoFollowPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { autoFollowPollInterval = prevPoll })

	// 1. Succeeded run: must poll until terminal and emit complete final JSON document.
	srv := &fakeFollowServer{
		getRun: func(call int, id string) *corev1.AutomationRun {
			status := "queued"
			if call == 2 {
				status = "running"
			} else if call >= 3 {
				status = "succeeded"
			}
			return &corev1.AutomationRun{Id: id, AutomationId: "ops/deploy", Status: status}
		},
		logs: func(call int, _ string, afterSeq int64) []*corev1.AutomationRunLog {
			all := []*corev1.AutomationRunLog{
				{Seq: 1, Stream: "stdout", Chunk: "booting\n", CreatedAt: "2026-12-20T00:00:01Z"},
			}
			if call >= 3 {
				all = append(all, &corev1.AutomationRunLog{Seq: 2, Stream: "stdout", Chunk: "deployed\n", CreatedAt: "2026-12-20T00:00:05Z"})
			}
			var out []*corev1.AutomationRunLog
			for _, l := range all {
				if l.Seq > afterSeq {
					out = append(out, l)
				}
			}
			return out
		},
	}
	app, cleanup := startFakeFollowApp(t, srv)
	defer cleanup()

	if err := runLogsFiltered(app, Deps{}, context.Background(), clibase.Options{Format: "json"}, "", "arun_fjson_ok", "", true, LogFilterOptions{}); err != nil {
		t.Fatalf("runLogsFiltered(-f --json ok): %v", err)
	}
	var payload struct {
		RunID  string `json:"run_id"`
		Status string `json:"status"`
		WebURL string `json:"web_url"`
		Logs   []struct {
			Seq   int64  `json:"seq"`
			Chunk string `json:"chunk"`
		} `json:"logs"`
	}
	if err := json.Unmarshal(app.stdout.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal -f --json: %v\n%s", err, app.stdout.String())
	}
	if payload.RunID != "arun_fjson_ok" || payload.Status != "succeeded" || payload.WebURL != "https://gitslice.test/runs/arun_fjson_ok" {
		t.Fatalf("unexpected payload header: %+v", payload)
	}
	if len(payload.Logs) != 2 || payload.Logs[0].Chunk != "booting\n" || payload.Logs[1].Chunk != "deployed\n" {
		t.Fatalf("expected both initial and late chunks in -f --json output, got %+v", payload.Logs)
	}

	// 2. Failed run: emits complete final JSON AND returns automation_failed error.
	srvFail := &fakeFollowServer{
		getRun: func(call int, id string) *corev1.AutomationRun {
			status := "running"
			errMsg := ""
			if call >= 3 {
				status = "failed"
				errMsg = "exit status 2"
			}
			return &corev1.AutomationRun{Id: id, AutomationId: "ops/deploy", Status: status, Error: errMsg}
		},
		logs: func(call int, _ string, afterSeq int64) []*corev1.AutomationRunLog {
			if call < 3 || afterSeq >= 1 {
				return nil
			}
			return []*corev1.AutomationRunLog{{Seq: 1, Stream: "stderr", Chunk: "fatal boom\n"}}
		},
	}
	appFail, cleanupFail := startFakeFollowApp(t, srvFail)
	defer cleanupFail()

	err := runLogsFiltered(appFail, Deps{}, context.Background(), clibase.Options{Format: "json"}, "", "arun_fjson_fail", "", true, LogFilterOptions{})
	if !clibase.IsUserErrorCode(err, "automation_failed") {
		t.Fatalf("expected automation_failed for failed -f --json run, got %v", err)
	}
	var failPayload map[string]any
	if uerr := json.Unmarshal(appFail.stdout.Bytes(), &failPayload); uerr != nil {
		t.Fatalf("expected valid JSON document on stdout before error return: %v\n%s", uerr, appFail.stdout.String())
	}
	if failPayload["status"] != "failed" {
		t.Fatalf("expected status=failed in JSON payload, got %#v", failPayload)
	}
}

func TestAutoLogsPipelineSnapshotIncludesChildStepLogs(t *testing.T) {
	t.Setenv("GS_WEB_URL", "https://gitslice.test")

	srv := &fakeFollowServer{
		getRun: func(_ int, id string) *corev1.AutomationRun {
			if id == "arun_pipe_1" {
				return &corev1.AutomationRun{
					Id:           "arun_pipe_1",
					AutomationId: "ops/release",
					Action:       "steps",
					Status:       "succeeded",
				}
			}
			return &corev1.AutomationRun{Id: id, Status: "succeeded"}
		},
		listRuns: func(_ int) []*corev1.AutomationRun {
			// Deliberately return step 2 before step 1 to verify step-index ordering.
			return []*corev1.AutomationRun{
				{Id: "arun_step_2", ParentRunId: "arun_pipe_1", StepIndex: 2, StepId: "deploy", Status: "succeeded", Action: "bash"},
				{Id: "arun_step_1", ParentRunId: "arun_pipe_1", StepIndex: 1, StepId: "build", Status: "succeeded", Action: "bash"},
			}
		},
		logs: func(_ int, id string, afterSeq int64) []*corev1.AutomationRunLog {
			if afterSeq > 0 {
				return nil
			}
			switch id {
			case "arun_pipe_1":
				return []*corev1.AutomationRunLog{{Seq: 1, Stream: "stdout", Chunk: "pipeline starting\n"}}
			case "arun_step_1":
				return []*corev1.AutomationRunLog{{Seq: 1, Stream: "stdout", Chunk: "compiling binary\n"}}
			case "arun_step_2":
				return []*corev1.AutomationRunLog{{Seq: 1, Stream: "stdout", Chunk: "deploying release\n"}}
			default:
				return nil
			}
		},
	}
	app, cleanup := startFakeFollowApp(t, srv)
	defer cleanup()

	// 1. Snapshot text mode (no -f) prints parent + ordered child step logs and headers.
	if err := runLogsFiltered(app, Deps{}, context.Background(), clibase.Options{Format: "text"}, "", "arun_pipe_1", "", false, LogFilterOptions{}); err != nil {
		t.Fatalf("pipeline snapshot text: %v", err)
	}
	stdout := app.stdout.String()
	stderr := app.stderr.String()
	idxParent := strings.Index(stdout, "pipeline starting\n")
	idxBuild := strings.Index(stdout, "compiling binary\n")
	idxDeploy := strings.Index(stdout, "deploying release\n")
	if idxParent < 0 || idxBuild < 0 || idxDeploy < 0 || !(idxParent < idxBuild && idxBuild < idxDeploy) {
		t.Fatalf("expected ordered parent + step1 + step2 logs on stdout, got:\n%s", stdout)
	}
	for _, wantHeader := range []string{
		"==> step 1: build (arun_step_1)",
		"<== step 1: build succeeded",
		"==> step 2: deploy (arun_step_2)",
		"<== step 2: deploy succeeded",
	} {
		if !strings.Contains(stderr, wantHeader) {
			t.Fatalf("pipeline snapshot stderr missing %q:\n%s", wantHeader, stderr)
		}
	}

	// 2. Snapshot JSON mode includes steps array with ordered logs and web_url.
	app.stdout.Reset()
	app.stderr.Reset()
	if err := runLogsFiltered(app, Deps{}, context.Background(), clibase.Options{Format: "json"}, "", "arun_pipe_1", "", false, LogFilterOptions{}); err != nil {
		t.Fatalf("pipeline snapshot json: %v", err)
	}
	var pipeJSON struct {
		RunID  string `json:"run_id"`
		WebURL string `json:"web_url"`
		Steps  []struct {
			RunID     string `json:"run_id"`
			StepIndex int    `json:"step_index"`
			StepID    string `json:"step_id"`
			WebURL    string `json:"web_url"`
			Logs      []struct {
				Chunk string `json:"chunk"`
			} `json:"logs"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(app.stdout.Bytes(), &pipeJSON); err != nil {
		t.Fatalf("unmarshal pipeline snapshot json: %v\n%s", err, app.stdout.String())
	}
	if len(pipeJSON.Steps) != 2 ||
		pipeJSON.Steps[0].StepID != "build" || pipeJSON.Steps[0].Logs[0].Chunk != "compiling binary\n" ||
		pipeJSON.Steps[1].StepID != "deploy" || pipeJSON.Steps[1].Logs[0].Chunk != "deploying release\n" ||
		pipeJSON.Steps[0].WebURL != "https://gitslice.test/runs/arun_step_1" {
		t.Fatalf("unexpected pipeline steps JSON: %+v", pipeJSON)
	}
}

type fakeDynamicCheckLogsServer struct {
	corev1.UnimplementedCheckServiceServer
	corev1.UnimplementedAutomationServiceServer

	mu         sync.Mutex
	getCalls   map[string]int
	statusFn   func(id string, call int) (status, summary string)
	streamLogs map[string][]*corev1.CheckRunLog
}

func (s *fakeDynamicCheckLogsServer) GetCheckRun(_ context.Context, req *corev1.GetCheckRunRequest) (*corev1.CheckRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.getCalls == nil {
		s.getCalls = map[string]int{}
	}
	s.getCalls[req.GetRunId()]++
	call := s.getCalls[req.GetRunId()]
	st, sum := s.statusFn(req.GetRunId(), call)
	return &corev1.CheckRun{
		Id:        req.GetRunId(),
		CheckName: "src/unit",
		Status:    st,
		Summary:   sum,
	}, nil
}

func (s *fakeDynamicCheckLogsServer) StreamCheckRun(req *corev1.StreamCheckRunRequest, stream corev1.CheckService_StreamCheckRunServer) error {
	for _, l := range s.streamLogs[req.GetRunId()] {
		if l.Seq > req.GetAfterSeq() {
			if err := stream.Send(l); err != nil {
				return err
			}
		}
	}
	return nil
}

func TestAutoLogsCheckRunFollowReturnsNonZeroOnFailure(t *testing.T) {
	t.Setenv("GS_WEB_URL", "https://gitslice.test")

	srv := &fakeDynamicCheckLogsServer{
		statusFn: func(id string, call int) (string, string) {
			if id == "run_pass_follow" {
				if call == 1 {
					return "running", ""
				}
				return "passed", "all green"
			}
			if call == 1 {
				return "running", ""
			}
			return "failed", "TestFoo failed"
		},
		streamLogs: map[string][]*corev1.CheckRunLog{
			"run_fail_follow": {{Seq: 1, Stream: "stdout", Chunk: "--- FAIL: TestFoo\n"}},
			"run_pass_follow": {{Seq: 1, Stream: "stdout", Chunk: "PASS\n"}},
		},
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	corev1.RegisterCheckServiceServer(gs, srv)
	corev1.RegisterAutomationServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() { gs.Stop(); _ = lis.Close() })

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	app := &sessionApp{stubApp: newStubApp(t.TempDir()), conn: conn}

	// 1. Text follow on failed check returns check_failed.
	err = runCheckLogs(app, Deps{}, context.Background(), clibase.Options{Format: "text"}, "", "run_fail_follow", true, LogFilterOptions{})
	if !clibase.IsUserErrorCode(err, "check_failed") {
		t.Fatalf("expected check_failed on follow of failed check run, got %v", err)
	}
	if !strings.Contains(app.stdout.String(), "--- FAIL: TestFoo") {
		t.Fatalf("expected failure log on stdout, got %q", app.stdout.String())
	}

	// 2. JSON follow on failed check emits updated status + web_url AND returns check_failed.
	app.stdout.Reset()
	srv.mu.Lock()
	srv.getCalls["run_fail_follow"] = 0
	srv.mu.Unlock()
	err = runCheckLogs(app, Deps{}, context.Background(), clibase.Options{Format: "json"}, "", "run_fail_follow", true, LogFilterOptions{})
	if !clibase.IsUserErrorCode(err, "check_failed") {
		t.Fatalf("expected check_failed on JSON follow of failed check run, got %v", err)
	}
	var jsonOut map[string]any
	if uerr := json.Unmarshal(app.stdout.Bytes(), &jsonOut); uerr != nil {
		t.Fatalf("unmarshal check follow json: %v\n%s", uerr, app.stdout.String())
	}
	if jsonOut["status"] != "failed" || jsonOut["web_url"] != "https://gitslice.test/runs/run_fail_follow" {
		t.Fatalf("unexpected check follow json: %#v", jsonOut)
	}

	// 3. Quiet follow on failed check still returns check_failed without writing stdout.
	app.stdout.Reset()
	srv.mu.Lock()
	srv.getCalls["run_fail_follow"] = 0
	srv.mu.Unlock()
	err = runCheckLogs(app, Deps{}, context.Background(), clibase.Options{Format: "text", Quiet: true}, "", "run_fail_follow", true, LogFilterOptions{})
	if !clibase.IsUserErrorCode(err, "check_failed") {
		t.Fatalf("expected check_failed on quiet follow of failed check run, got %v", err)
	}
	if app.stdout.Len() != 0 {
		t.Fatalf("expected empty stdout in quiet mode, got %q", app.stdout.String())
	}

	// 4. Text follow on passed check exits 0.
	app.stdout.Reset()
	if err := runCheckLogs(app, Deps{}, context.Background(), clibase.Options{Format: "text"}, "", "run_pass_follow", true, LogFilterOptions{}); err != nil {
		t.Fatalf("expected nil error on follow of passed check run, got %v", err)
	}

	// 5. Non-follow log inspection on failed check exits 0 (matching arun_...).
	app.stdout.Reset()
	if err := runCheckLogs(app, Deps{}, context.Background(), clibase.Options{Format: "text"}, "", "run_fail_follow", false, LogFilterOptions{}); err != nil {
		t.Fatalf("expected nil error on non-follow check log inspection, got %v", err)
	}
}

type fakeSingleRunWatchServer struct {
	corev1.UnimplementedNotificationServiceServer
	corev1.UnimplementedAutomationServiceServer
	corev1.UnimplementedCheckServiceServer

	autoRun  *corev1.AutomationRun
	checkRun *corev1.CheckRun
	watchFn  func(req *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error
}

func (s *fakeSingleRunWatchServer) GetAutomationRun(_ context.Context, _ *corev1.GetAutomationRunRequest) (*corev1.AutomationRun, error) {
	return s.autoRun, nil
}

func (s *fakeSingleRunWatchServer) GetCheckRun(_ context.Context, _ *corev1.GetCheckRunRequest) (*corev1.CheckRun, error) {
	return s.checkRun, nil
}

func (s *fakeSingleRunWatchServer) WatchEvents(req *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
	return s.watchFn(req, stream)
}

func TestAutoWatchPositionalRunIDAutoDetection(t *testing.T) {
	t.Setenv("GS_WEB_URL", "https://gitslice.test")

	var lastReq *corev1.WatchEventsRequest
	srv := &fakeSingleRunWatchServer{
		autoRun: &corev1.AutomationRun{
			Id:           "arun_pos_1",
			AutomationId: "ops/deploy",
			Status:       "running",
		},
		checkRun: &corev1.CheckRun{
			Id:          "run_pos_1",
			ChangesetId: "cs_79ad586afc0000000000",
			CheckName:   "src/unit",
			Status:      "running",
		},
		watchFn: func(req *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
			lastReq = req
			if len(req.GetAutomationRunIds()) > 0 {
				return stream.Send(&corev1.WatchEvent{
					Kind: "automation.updated",
					AutomationRun: &corev1.AutomationRun{
						Id:           "arun_pos_1",
						AutomationId: "ops/deploy",
						Status:       "succeeded",
					},
				})
			}
			return stream.Send(&corev1.WatchEvent{
				Kind: "check.updated",
				CheckRun: &corev1.CheckRun{
					Id:          "run_pos_1",
					ChangesetId: "cs_79ad586afc0000000000",
					CheckName:   "src/unit",
					Status:      "passed",
					Attempt:     1,
				},
			})
		},
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	corev1.RegisterNotificationServiceServer(gs, srv)
	corev1.RegisterAutomationServiceServer(gs, srv)
	corev1.RegisterCheckServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() { gs.Stop(); _ = lis.Close() })

	app := &fullWatchDialApp{
		stubApp: newStubApp(t.TempDir()),
		addr:    lis.Addr().String(),
	}
	deps := Deps{
		AuthContext: func(c context.Context, _ workspace.UserConfig) context.Context { return c },
	}

	// 1. Positional arun_... without --run flag.
	opts := clibase.Options{Format: "json"}
	cmd := NewCommand(app, &opts, deps)
	cmd.SetArgs([]string{"watch", "arun_pos_1", "--direct"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("gs auto watch arun_pos_1: %v", err)
	}
	if lastReq == nil || len(lastReq.GetAutomationRunIds()) != 1 || lastReq.GetAutomationRunIds()[0] != "arun_pos_1" {
		t.Fatalf("expected WatchEvents subscription for arun_pos_1, got %+v", lastReq)
	}
	var autoOut AutomationRunOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &autoOut); err != nil {
		t.Fatalf("unmarshal watch arun json: %v\n%s", err, app.stdout.String())
	}
	if autoOut.ID != "arun_pos_1" || autoOut.WebURL != "https://gitslice.test/runs/arun_pos_1" {
		t.Fatalf("unexpected watch arun json: %+v", autoOut)
	}

	// 2. Positional run_... without --run flag.
	app.stdout.Reset()
	lastReq = nil
	cmd2 := NewCommand(app, &opts, deps)
	cmd2.SetArgs([]string{"watch", "run_pos_1", "--direct"})
	if err := cmd2.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("gs auto watch run_pos_1: %v", err)
	}
	var checkOut CheckRunOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &checkOut); err != nil {
		t.Fatalf("unmarshal watch run json: %v\n%s", err, app.stdout.String())
	}
	if checkOut.RunID != "run_pos_1" || checkOut.WebURL != "https://gitslice.test/runs/run_pos_1" {
		t.Fatalf("unexpected watch run json: %+v", checkOut)
	}

	// 3. Conflicting positional run ID + --run or --changeset returns invalid_args.
	for _, badArgs := range [][]string{
		{"watch", "arun_pos_1", "--run", "arun_pos_2"},
		{"watch", "arun_pos_1", "--changeset", "79ad586afc"},
	} {
		cmdBad := NewCommand(app, &opts, deps)
		cmdBad.SetArgs(badArgs)
		if err := cmdBad.ExecuteContext(context.Background()); !clibase.IsUserErrorCode(err, "invalid_args") {
			t.Fatalf("args %v: got %v, want invalid_args", badArgs, err)
		}
	}
}

func TestAutoUsageStringsUseGSAuto(t *testing.T) {
	app := newStubApp(t.TempDir())
	opts := clibase.Options{Format: "text"}
	for _, args := range [][]string{
		{"ls", "a", "b"},
		{"runs", "extra"},
		{"show"},
		{"logs"},
		{"run"},
		{"rerun", "a", "b", "c"},
		{"allow", "a", "b"},
		{"approve-ci", "a", "b"},
		{"cancel"},
		{"inspect"},
		{"watch", "a", "b"},
	} {
		cmd := NewCommand(app, &opts, Deps{})
		cmd.SetArgs(args)
		err := cmd.ExecuteContext(context.Background())
		if err == nil {
			t.Fatalf("expected usage error for args %v", args)
		}
		if strings.Contains(err.Error(), "gs automation ") {
			t.Fatalf("args %v error still mentions legacy 'gs automation ': %v", args, err)
		}
		if !strings.Contains(err.Error(), "gs auto ") {
			t.Fatalf("args %v error missing 'gs auto ' usage hint: %v", args, err)
		}
	}
}

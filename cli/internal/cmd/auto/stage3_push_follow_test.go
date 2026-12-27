package auto

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/runnerd"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type stage3PushServer struct {
	corev1.UnimplementedNotificationServiceServer
	corev1.UnimplementedAutomationServiceServer
	corev1.UnimplementedCheckServiceServer
	corev1.UnimplementedChangesetServiceServer

	mu            sync.Mutex
	runs          map[string]*corev1.AutomationRun
	children      map[string][]*corev1.AutomationRun
	logs          map[string][]*corev1.AutomationRunLog
	listRuns      func(req *corev1.ListAutomationRunsRequest) []*corev1.AutomationRun
	runAuto       func(req *corev1.RunAutomationRequest) *corev1.AutomationRun
	watchRequests []*corev1.WatchEventsRequest
	watchFn       func(req *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error
	logPageSize   int
}

func newStage3PushServer() *stage3PushServer {
	return &stage3PushServer{
		runs:        map[string]*corev1.AutomationRun{},
		children:    map[string][]*corev1.AutomationRun{},
		logs:        map[string][]*corev1.AutomationRunLog{},
		logPageSize: 1000,
	}
}

func (s *stage3PushServer) GetChangeset(_ context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	return &corev1.Changeset{
		Id:             "cs_stage3_1234567890",
		Status:         "submitted",
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "web"},
	}, nil
}

func (s *stage3PushServer) ListCheckRuns(_ context.Context, _ *corev1.ListCheckRunsRequest) (*corev1.ListCheckRunsResponse, error) {
	return &corev1.ListCheckRunsResponse{}, nil
}

func (s *stage3PushServer) RunAutomation(_ context.Context, req *corev1.RunAutomationRequest) (*corev1.AutomationRun, error) {
	s.mu.Lock()
	fn := s.runAuto
	s.mu.Unlock()
	if fn != nil {
		return fn(req), nil
	}
	return &corev1.AutomationRun{
		Id:           "arun_manual_1",
		Account:      req.GetAccount(),
		AutomationId: req.GetAutomationId(),
		Status:       "queued",
		CreatedAt:    "2026-12-27T10:00:00Z",
	}, nil
}

func (s *stage3PushServer) GetAutomationRun(_ context.Context, req *corev1.GetAutomationRunRequest) (*corev1.AutomationRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run, ok := s.runs[req.GetRunId()]; ok {
		return run, nil
	}
	return &corev1.AutomationRun{Id: req.GetRunId(), Status: "running"}, nil
}

func (s *stage3PushServer) ListAutomationRuns(_ context.Context, req *corev1.ListAutomationRunsRequest) (*corev1.ListAutomationRunsResponse, error) {
	s.mu.Lock()
	fn := s.listRuns
	parentID := req.GetParentRunId()
	children := append([]*corev1.AutomationRun(nil), s.children[parentID]...)
	s.mu.Unlock()
	if parentID != "" {
		return &corev1.ListAutomationRunsResponse{Runs: children}, nil
	}
	if fn != nil {
		return &corev1.ListAutomationRunsResponse{Runs: fn(req)}, nil
	}
	return &corev1.ListAutomationRunsResponse{}, nil
}

func (s *stage3PushServer) ListAutomationRunLogs(_ context.Context, req *corev1.ListAutomationRunLogsRequest) (*corev1.ListAutomationRunLogsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := s.logs[req.GetRunId()]
	pageSize := s.logPageSize
	if pageSize <= 0 {
		pageSize = 1000
	}
	var out []*corev1.AutomationRunLog
	for _, l := range all {
		if l.GetSeq() > req.GetAfterSeq() {
			out = append(out, l)
			if len(out) >= pageSize {
				break
			}
		}
	}
	return &corev1.ListAutomationRunLogsResponse{Logs: out}, nil
}

func (s *stage3PushServer) WatchEvents(req *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
	s.mu.Lock()
	reqCopy := &corev1.WatchEventsRequest{
		ChangesetIds:       append([]string(nil), req.GetChangesetIds()...),
		AutomationRunIds:   append([]string(nil), req.GetAutomationRunIds()...),
		AccountAutomations: append([]string(nil), req.GetAccountAutomations()...),
		LogRunIds:          append([]string(nil), req.GetLogRunIds()...),
		SinceCursor:        req.GetSinceCursor(),
		IncludeSnapshot:    req.GetIncludeSnapshot(),
	}
	if len(req.GetLogAfterSeq()) > 0 {
		reqCopy.LogAfterSeq = make(map[string]int64, len(req.GetLogAfterSeq()))
		for k, v := range req.GetLogAfterSeq() {
			reqCopy.LogAfterSeq[k] = v
		}
	}
	s.watchRequests = append(s.watchRequests, reqCopy)
	fn := s.watchFn
	s.mu.Unlock()
	if fn != nil {
		return fn(reqCopy, stream)
	}
	<-stream.Context().Done()
	return nil
}

func (s *stage3PushServer) getWatchRequests() []*corev1.WatchEventsRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*corev1.WatchEventsRequest, len(s.watchRequests))
	copy(out, s.watchRequests)
	return out
}

type stage3DialApp struct {
	*stubApp
	addr string
}

type stage3StubSession struct {
	clibase.Session
	ctx  context.Context
	conn *grpc.ClientConn
	cfg  workspace.UserConfig
}

func (s *stage3StubSession) Ctx() context.Context                        { return s.ctx }
func (s *stage3StubSession) AuthCtx(ctx context.Context) context.Context { return ctx }
func (s *stage3StubSession) Conn() *grpc.ClientConn                      { return s.conn }
func (s *stage3StubSession) Config() workspace.UserConfig                { return s.cfg }
func (s *stage3StubSession) Automation() corev1.AutomationServiceClient {
	return corev1.NewAutomationServiceClient(s.conn)
}
func (s *stage3StubSession) Check() corev1.CheckServiceClient {
	return corev1.NewCheckServiceClient(s.conn)
}
func (s *stage3StubSession) Changeset() corev1.ChangesetServiceClient {
	return corev1.NewChangesetServiceClient(s.conn)
}
func (s *stage3StubSession) GetChangeset(id string) (*corev1.Changeset, error) {
	return corev1.NewChangesetServiceClient(s.conn).GetChangeset(s.ctx, &corev1.GetChangesetRequest{ChangesetId: id})
}
func (s *stage3StubSession) ResolveAccount(raw string) (string, error) {
	if strings.TrimSpace(raw) != "" {
		return strings.TrimSpace(raw), nil
	}
	return "acme", nil
}

func (a *stage3DialApp) WithSession(ctx context.Context, fn func(clibase.Session) error) error {
	conn, err := grpc.NewClient(a.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer conn.Close()
	return fn(&stage3StubSession{
		ctx:  ctx,
		conn: conn,
		cfg:  workspace.UserConfig{ServerAddr: a.addr, Token: "gsk_stage3"},
	})
}

func startStage3PushApp(t *testing.T, srv *stage3PushServer) (*stage3DialApp, func()) {
	t.Helper()
	t.Setenv(runnerd.EventsSocketEnv, "none")
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer()
	corev1.RegisterNotificationServiceServer(gs, srv)
	corev1.RegisterAutomationServiceServer(gs, srv)
	corev1.RegisterCheckServiceServer(gs, srv)
	corev1.RegisterChangesetServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()

	app := &stage3DialApp{
		stubApp: newStubApp(t.TempDir()),
		addr:    lis.Addr().String(),
	}
	return app, func() {
		gs.Stop()
		_ = lis.Close()
	}
}

func TestStage3PushFollowOver1000ChunkDurableAndPushMerge(t *testing.T) {
	t.Setenv("GS_WEB_URL", "https://gitslice.test")

	srv := newStage3PushServer()
	const runID = "arun_big_1500"
	srv.runs[runID] = &corev1.AutomationRun{
		Id:           runID,
		AutomationId: "ops/migrate",
		Status:       "running",
		StartedAt:    "2026-12-27T10:00:00Z",
	}

	// Seed 1,250 initial durable chunks (requiring 2 durable pages of 1,000 + 250).
	initialLogs := make([]*corev1.AutomationRunLog, 0, 1250)
	for i := int64(1); i <= 1250; i++ {
		streamName := "stdout"
		if i == 500 {
			streamName = "stderr"
		}
		initialLogs = append(initialLogs, &corev1.AutomationRunLog{
			Seq:    i,
			Stream: streamName,
			Chunk:  fmt.Sprintf("line-%04d\n", i),
		})
	}
	srv.logs[runID] = initialLogs

	srv.watchFn = func(req *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
		// 1. Persist seq 1251 durably (matching server AppendRunLog-before-NotifyRunLog),
		// then send overlapping seq 1250 (must be deduplicated) and contiguous seq 1251.
		srv.mu.Lock()
		srv.logs[runID] = append(srv.logs[runID], &corev1.AutomationRunLog{
			Seq:    1251,
			Stream: "stdout",
			Chunk:  "line-1251\n",
		})
		srv.mu.Unlock()
		for _, ev := range []*corev1.WatchEvent{
			{
				Kind:             "run.log",
				RunId:            runID,
				LogOffset:        1250,
				LogChunk:         "line-1250\n",
				LogSourceRunId:   runID,
				LogSourceKind:    "automation",
				LogSourceAttempt: 1,
				LogStream:        "stdout",
			},
			{
				Kind:             "run.log",
				RunId:            runID,
				LogOffset:        1251,
				LogChunk:         "line-1251\n",
				LogSourceRunId:   runID,
				LogSourceKind:    "automation",
				LogSourceAttempt: 1,
				LogStream:        "stdout",
			},
		} {
			if err := stream.Send(ev); err != nil {
				return err
			}
		}

		// 2. Append 1,200 more durable chunks (1252..2451) and jump straight to live chunk 2451
		// (>1,000-chunk gap recovery!).
		srv.mu.Lock()
		for i := int64(1252); i <= 2451; i++ {
			streamName := "stdout"
			if i == 2000 {
				streamName = "stderr"
			}
			srv.logs[runID] = append(srv.logs[runID], &corev1.AutomationRunLog{
				Seq:    i,
				Stream: streamName,
				Chunk:  fmt.Sprintf("line-%04d\n", i),
			})
		}
		srv.mu.Unlock()

		if err := stream.Send(&corev1.WatchEvent{
			Kind:             "run.log",
			RunId:            runID,
			LogOffset:        2451,
			LogChunk:         "line-2451\n",
			LogSourceRunId:   runID,
			LogSourceKind:    "automation",
			LogSourceAttempt: 1,
			LogStream:        "stdout",
		}); err != nil {
			return err
		}

		// 3. Append final chunk 2452 durably and emit terminal status (tested by final drain).
		srv.mu.Lock()
		srv.logs[runID] = append(srv.logs[runID], &corev1.AutomationRunLog{
			Seq:    2452,
			Stream: "stdout",
			Chunk:  "line-2452\n",
		})
		doneRun := &corev1.AutomationRun{
			Id:           runID,
			AutomationId: "ops/migrate",
			Status:       "succeeded",
			StartedAt:    "2026-12-27T10:00:00.000Z",
			FinishedAt:   "2026-12-27T10:00:12.400Z",
		}
		srv.runs[runID] = doneRun
		srv.mu.Unlock()

		if err := stream.Send(&corev1.WatchEvent{
			Kind:          "automation.updated",
			RunId:         runID,
			AutomationRun: doneRun,
		}); err != nil {
			return err
		}
		<-stream.Context().Done()
		return nil
	}

	app, cleanup := startStage3PushApp(t, srv)
	defer cleanup()

	err := runLogsWithOptions(app, Deps{}, context.Background(), clibase.Options{Format: "text"}, logsCommandOptions{
		Target: runID,
		Follow: true,
	})
	if err != nil {
		t.Fatalf("runLogsWithOptions(>1000-chunk merge): %v", err)
	}

	stdoutLines := strings.Split(strings.TrimSuffix(app.stdout.String(), "\n"), "\n")
	// Total 2452 lines: 2 of them (500 and 2000) went to stderr -> 2450 on stdout.
	if len(stdoutLines) != 2450 {
		t.Fatalf("expected 2450 stdout lines (0 dupes, 0 missing), got %d", len(stdoutLines))
	}
	if stdoutLines[0] != "line-0001" || stdoutLines[len(stdoutLines)-1] != "line-2452" {
		t.Fatalf("unexpected stdout bounds: first=%q last=%q", stdoutLines[0], stdoutLines[len(stdoutLines)-1])
	}
	stderr := app.stderr.String()
	for _, want := range []string{"line-0500\n", "line-2000\n", "succeeded in 12.4s"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr missing %q:\n%s", want, stderr)
		}
	}
}

func TestStage3PushFollowSequentialPipelineDynamicSingleChildAndSkippedSteps(t *testing.T) {
	t.Setenv("GS_WEB_URL", "https://gitslice.test")

	srv := newStage3PushServer()
	const pipeID = "arun_pipe_20"

	// Build a 20-step pipeline declaration:
	// - Step 1 ("fast"): finishes immediately BEFORE subscribe (tests mandatory final durable sweep!)
	// - Step 2 ("build"): active child #1 -> streams live
	// - Step 3 ("on_fail"): skipped step (never creates child run!)
	// - Step 4 ("deploy"): active child #2 -> dynamic subscription switch!
	// - Steps 5..20: skipped steps (so we prove client NEVER subscribes to 20 children at once!)
	makeSteps := func(s2Status, s4Status string) []*corev1.AutomationPipelineStep {
		steps := []*corev1.AutomationPipelineStep{
			{Index: 1, Id: "fast", Name: "Fast init", Status: "succeeded", ChildRunId: "arun_s1"},
			{Index: 2, Id: "build", Name: "Build binary", Status: s2Status, ChildRunId: "arun_s2"},
			{Index: 3, Id: "on_fail", Name: "Rollback", Condition: "failure", Status: "skipped", SkipReason: "previous step succeeded"},
			{Index: 4, Id: "deploy", Name: "Deploy prod", Status: s4Status, ChildRunId: "arun_s4"},
		}
		for i := int32(5); i <= 20; i++ {
			steps = append(steps, &corev1.AutomationPipelineStep{
				Index:      i,
				Id:         fmt.Sprintf("opt_%d", i),
				Name:       fmt.Sprintf("Optional %d", i),
				Status:     "skipped",
				SkipReason: "not enabled",
			})
		}
		return steps
	}

	step1 := &corev1.AutomationRun{Id: "arun_s1", ParentRunId: pipeID, StepIndex: 1, StepId: "fast", Status: "succeeded"}
	step2Running := &corev1.AutomationRun{Id: "arun_s2", ParentRunId: pipeID, StepIndex: 2, StepId: "build", Status: "running"}
	step2Done := &corev1.AutomationRun{Id: "arun_s2", ParentRunId: pipeID, StepIndex: 2, StepId: "build", Status: "succeeded"}
	step4Running := &corev1.AutomationRun{Id: "arun_s4", ParentRunId: pipeID, StepIndex: 4, StepId: "deploy", Status: "running"}
	step4Done := &corev1.AutomationRun{Id: "arun_s4", ParentRunId: pipeID, StepIndex: 4, StepId: "deploy", Status: "succeeded"}

	srv.runs[pipeID] = &corev1.AutomationRun{
		Id:            pipeID,
		AutomationId:  "ops/release-pipeline",
		Action:        "steps",
		Status:        "running",
		StartedAt:     "2026-12-27T10:00:00Z",
		PipelineSteps: makeSteps("running", "pending"),
	}
	srv.children[pipeID] = []*corev1.AutomationRun{step1, step2Running}
	srv.logs[pipeID] = []*corev1.AutomationRunLog{{Seq: 1, Stream: "stdout", Chunk: "pipeline init\n"}}
	srv.logs["arun_s1"] = []*corev1.AutomationRunLog{{Seq: 1, Stream: "stdout", Chunk: "fast step log\n"}}
	srv.logs["arun_s2"] = []*corev1.AutomationRunLog{{Seq: 1, Stream: "stdout", Chunk: "building...\n"}}
	srv.logs["arun_s4"] = []*corev1.AutomationRunLog{}

	srv.watchFn = func(req *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
		hasLog := func(id string) bool {
			for _, x := range req.GetLogRunIds() {
				if x == id {
					return true
				}
			}
			return false
		}
		switch {
		case hasLog("arun_s2"):
			// Stream live chunk for step 2, then finish step 2 and start step 4!
			if err := stream.Send(&corev1.WatchEvent{
				Kind:      "run.log",
				RunId:     "arun_s2",
				LogOffset: 2,
				LogChunk:  "build complete\n",
				LogStream: "stdout",
			}); err != nil {
				return err
			}
			srv.mu.Lock()
			srv.logs["arun_s2"] = append(srv.logs["arun_s2"], &corev1.AutomationRunLog{Seq: 2, Stream: "stdout", Chunk: "build complete\n"})
			srv.children[pipeID] = []*corev1.AutomationRun{step1, step2Done, step4Running}
			srv.runs[pipeID] = &corev1.AutomationRun{
				Id:            pipeID,
				AutomationId:  "ops/release-pipeline",
				Action:        "steps",
				Status:        "running",
				StartedAt:     "2026-12-27T10:00:00Z",
				PipelineSteps: makeSteps("succeeded", "running"),
			}
			srv.mu.Unlock()
			_ = stream.Send(&corev1.WatchEvent{Kind: "automation.updated", RunId: "arun_s2", AutomationRun: step2Done})
			_ = stream.Send(&corev1.WatchEvent{Kind: "automation.updated", RunId: "arun_s4", AutomationRun: step4Running})
		case hasLog("arun_s4"):
			// Stream live chunk for step 4, add trailing durable line, and finish pipeline!
			if err := stream.Send(&corev1.WatchEvent{
				Kind:      "run.log",
				RunId:     "arun_s4",
				LogOffset: 1,
				LogChunk:  "deploying...\n",
				LogStream: "stdout",
			}); err != nil {
				return err
			}
			srv.mu.Lock()
			srv.logs["arun_s4"] = []*corev1.AutomationRunLog{
				{Seq: 1, Stream: "stdout", Chunk: "deploying...\n"},
				{Seq: 2, Stream: "stdout", Chunk: "deploy verified\n"},
			}
			srv.children[pipeID] = []*corev1.AutomationRun{step1, step2Done, step4Done}
			finalPipe := &corev1.AutomationRun{
				Id:            pipeID,
				AutomationId:  "ops/release-pipeline",
				Action:        "steps",
				Status:        "succeeded",
				StartedAt:     "2026-12-27T10:00:00.000Z",
				FinishedAt:    "2026-12-27T10:00:05.500Z",
				PipelineSteps: makeSteps("succeeded", "succeeded"),
			}
			srv.runs[pipeID] = finalPipe
			srv.mu.Unlock()
			_ = stream.Send(&corev1.WatchEvent{Kind: "automation.updated", RunId: "arun_s4", AutomationRun: step4Done})
			_ = stream.Send(&corev1.WatchEvent{Kind: "automation.updated", RunId: pipeID, AutomationRun: finalPipe})
		}
		<-stream.Context().Done()
		return nil
	}

	app, cleanup := startStage3PushApp(t, srv)
	defer cleanup()

	err := runLogsWithOptions(app, Deps{}, context.Background(), clibase.Options{Format: "text"}, logsCommandOptions{
		Target: pipeID,
		Follow: true,
	})
	if err != nil {
		t.Fatalf("pipeline follow error: %v", err)
	}

	// Verify dynamic subscription NEVER subscribed to more than 2 log_run_ids
	// (parent + single active child) and switched cleanly from arun_s2 to arun_s4
	// in order without ever subscribing to both concurrently.
	reqs := srv.getWatchRequests()
	idxS2, idxS4 := -1, -1
	for i, r := range reqs {
		if len(r.GetLogRunIds()) > 2 {
			t.Fatalf("WatchEvents[%d] subscribed to %d log_run_ids (%v); must never exceed 2 (parent + active child)", i, len(r.GetLogRunIds()), r.GetLogRunIds())
		}
		var hasS2, hasS4 bool
		for _, id := range r.GetLogRunIds() {
			if id == "arun_s2" {
				hasS2 = true
			}
			if id == "arun_s4" {
				hasS4 = true
			}
		}
		if hasS2 && hasS4 {
			t.Fatalf("WatchEvents[%d] subscribed to arun_s2 and arun_s4 concurrently: %v", i, r.GetLogRunIds())
		}
		if hasS2 && idxS2 < 0 {
			idxS2 = i
		}
		if hasS4 && idxS4 < 0 {
			idxS4 = i
		}
	}
	if idxS2 < 0 || idxS4 <= idxS2 {
		t.Fatalf("expected dynamic WatchEvents subscriptions for arun_s2 then arun_s4, got idxS2=%d idxS4=%d reqs=%+v", idxS2, idxS4, reqs)
	}

	stdout := app.stdout.String()
	for _, want := range []string{"pipeline init\n", "fast step log\n", "building...\n", "build complete\n", "deploying...\n", "deploy verified\n"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("pipeline stdout missing %q:\n%s", want, stdout)
		}
	}
	stderr := app.stderr.String()
	for _, want := range []string{
		"==> step 1: Fast init (arun_s1)",
		"<== step 1: Fast init succeeded",
		"==> step 2: Build binary (arun_s2)",
		"<== step 2: Build binary succeeded",
		"==> step 3: Rollback (skipped: previous step succeeded)",
		"==> step 4: Deploy prod (arun_s4)",
		"<== step 4: Deploy prod succeeded",
		"succeeded in 5.5s",
	} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("pipeline stderr missing %q:\n%s", want, stderr)
		}
	}
}

func TestStage3PushFollowTimeoutJSONJSONLAndFailureViewURL(t *testing.T) {
	t.Setenv("GS_WEB_URL", "https://gitslice.test")

	// 1. --timeout on gs auto logs -f returns "timeout" user error.
	srvTimeout := newStage3PushServer()
	srvTimeout.runs["arun_hang"] = &corev1.AutomationRun{Id: "arun_hang", AutomationId: "ops/hang", Status: "running"}
	appTimeout, cleanupTimeout := startStage3PushApp(t, srvTimeout)
	defer cleanupTimeout()

	optsText := clibase.Options{Format: "text"}
	cmdTimeout := NewCommand(appTimeout, &optsText, Deps{})
	cmdTimeout.SetArgs([]string{"logs", "-f", "--timeout", "80ms", "arun_hang"})
	if err := cmdTimeout.ExecuteContext(context.Background()); !clibase.IsUserErrorCode(err, "timeout") {
		t.Fatalf("expected timeout user error on gs auto logs -f --timeout, got %v", err)
	}

	// 2. Flag validation: --timeout without -f and --json + --jsonl are rejected.
	for _, badArgs := range [][]string{
		{"logs", "--timeout", "5s", "arun_hang"},
		{"run", "--timeout", "5s", "ops/deploy"},
		{"logs", "-f", "--jsonl", "arun_hang"}, // with Format="json" below
	} {
		o := clibase.Options{Format: "text"}
		if badArgs[len(badArgs)-2] == "--jsonl" {
			o.Format = "json"
		}
		c := NewCommand(appTimeout, &o, Deps{})
		c.SetArgs(badArgs)
		if err := c.ExecuteContext(context.Background()); !clibase.IsUserErrorCode(err, "invalid_args") {
			t.Fatalf("args %v: expected invalid_args, got %v", badArgs, err)
		}
	}

	// 3. gs auto run -f --jsonl streams newline-delimited JSON events + fails with automation_failed.
	srvFail := newStage3PushServer()
	srvFail.runAuto = func(req *corev1.RunAutomationRequest) *corev1.AutomationRun {
		r := &corev1.AutomationRun{
			Id:           "arun_jsonl_fail",
			Account:      req.GetAccount(),
			AutomationId: req.GetAutomationId(),
			Status:       "running",
			StartedAt:    "2026-12-27T10:00:00.000Z",
		}
		srvFail.mu.Lock()
		srvFail.runs[r.Id] = r
		srvFail.mu.Unlock()
		return r
	}
	srvFail.watchFn = func(_ *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
		_ = stream.Send(&corev1.WatchEvent{
			Kind:             "run.log",
			RunId:            "arun_jsonl_fail",
			LogOffset:        1,
			LogChunk:         "boom stderr\n",
			LogSourceRunId:   "arun_jsonl_fail",
			LogSourceKind:    "automation",
			LogSourceAttempt: 1,
			LogStream:        "stderr",
		})
		doneRun := &corev1.AutomationRun{
			Id:           "arun_jsonl_fail",
			AutomationId: "ops/deploy",
			Status:       "failed",
			Error:        "exit status 1",
			StartedAt:    "2026-12-27T10:00:00.000Z",
			FinishedAt:   "2026-12-27T10:00:08.100Z",
		}
		srvFail.mu.Lock()
		srvFail.runs["arun_jsonl_fail"] = doneRun
		srvFail.mu.Unlock()
		_ = stream.Send(&corev1.WatchEvent{Kind: "automation.updated", RunId: "arun_jsonl_fail", AutomationRun: doneRun})
		<-stream.Context().Done()
		return nil
	}
	appFail, cleanupFail := startStage3PushApp(t, srvFail)
	defer cleanupFail()

	cmdJSONL := NewCommand(appFail, &optsText, Deps{})
	cmdJSONL.SetArgs([]string{"run", "-f", "--jsonl", "--yes", "--account", "acme", "ops/deploy"})
	err := cmdJSONL.ExecuteContext(context.Background())
	if !clibase.IsUserErrorCode(err, "automation_failed") {
		t.Fatalf("expected automation_failed for failed run -f --jsonl, got %v", err)
	}
	lines := strings.Split(strings.TrimSpace(appFail.stdout.String()), "\n")
	if len(lines) < 3 {
		t.Fatalf("expected >= 3 JSONL lines (status, log, summary), got %d:\n%s", len(lines), appFail.stdout.String())
	}
	var sawLog, sawSummary bool
	for _, line := range lines {
		var ev FollowJSONLEvent
		if uerr := json.Unmarshal([]byte(line), &ev); uerr != nil {
			t.Fatalf("invalid JSONL line %q: %v", line, uerr)
		}
		if ev.Type == "log" && ev.Stream == "stderr" && ev.Chunk == "boom stderr\n" {
			sawLog = true
		}
		if ev.Type == "summary" && ev.Status == "failed" && ev.WebURL == "https://gitslice.test/runs/arun_jsonl_fail" {
			sawSummary = true
		}
	}
	if !sawLog || !sawSummary {
		t.Fatalf("expected both stderr log and failed summary in JSONL:\n%s", appFail.stdout.String())
	}

	// 4. gs auto run -f (text) emits failure terminal summary with view: URL on stderr.
	appFail.stdout.Reset()
	appFail.stderr.Reset()
	cmdTextFail := NewCommand(appFail, &optsText, Deps{})
	cmdTextFail.SetArgs([]string{"run", "-f", "--yes", "--account", "acme", "ops/deploy"})
	err = cmdTextFail.ExecuteContext(context.Background())
	if !clibase.IsUserErrorCode(err, "automation_failed") {
		t.Fatalf("expected automation_failed for text run -f, got %v", err)
	}
	if !strings.Contains(appFail.stderr.String(), "failed in 8.1s — view: https://gitslice.test/runs/arun_jsonl_fail") {
		t.Fatalf("expected failure summary with view URL on stderr, got:\n%s", appFail.stderr.String())
	}

	// 5. gs auto run -f --json emits ONE single complete JSON document.
	appFail.stdout.Reset()
	appFail.stderr.Reset()
	optsJSON := clibase.Options{Format: "json"}
	cmdJSON := NewCommand(appFail, &optsJSON, Deps{})
	cmdJSON.SetArgs([]string{"run", "-f", "--yes", "--account", "acme", "ops/deploy"})
	err = cmdJSON.ExecuteContext(context.Background())
	if !clibase.IsUserErrorCode(err, "automation_failed") {
		t.Fatalf("expected automation_failed for json run -f, got %v", err)
	}
	var finalDoc AutomationRunOutput
	if uerr := json.Unmarshal(appFail.stdout.Bytes(), &finalDoc); uerr != nil {
		t.Fatalf("expected single valid final JSON document, got error %v:\n%s", uerr, appFail.stdout.String())
	}
	if finalDoc.ID != "arun_jsonl_fail" || finalDoc.Status != "failed" || finalDoc.WebURL != "https://gitslice.test/runs/arun_jsonl_fail" {
		t.Fatalf("unexpected final JSON document: %+v", finalDoc)
	}
}

func TestStage3PushFollowCollapseQueuedSupersessionMidFollow(t *testing.T) {
	srv := newStage3PushServer()
	srv.runs["arun_old"] = &corev1.AutomationRun{Id: "arun_old", AutomationId: "ops/deploy", Status: "queued"}
	srv.runs["arun_new"] = &corev1.AutomationRun{Id: "arun_new", AutomationId: "ops/deploy", Status: "running"}
	srv.logs["arun_new"] = []*corev1.AutomationRunLog{{Seq: 1, Stream: "stdout", Chunk: "coalesced deploy ok\n"}}

	srv.watchFn = func(req *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
		if len(req.GetAutomationRunIds()) == 1 && req.GetAutomationRunIds()[0] == "arun_old" {
			sup := &corev1.AutomationRun{
				Id:           "arun_old",
				AutomationId: "ops/deploy",
				Status:       "canceled",
				Error:        "superseded by newer queued run arun_new",
			}
			srv.mu.Lock()
			srv.runs["arun_old"] = sup
			srv.mu.Unlock()
			_ = stream.Send(&corev1.WatchEvent{Kind: "automation.updated", RunId: "arun_old", AutomationRun: sup})
		} else if len(req.GetAutomationRunIds()) == 1 && req.GetAutomationRunIds()[0] == "arun_new" {
			done := &corev1.AutomationRun{
				Id:           "arun_new",
				AutomationId: "ops/deploy",
				Status:       "succeeded",
				StartedAt:    "2026-12-27T10:00:00Z",
				FinishedAt:   "2026-12-27T10:00:02Z",
			}
			srv.mu.Lock()
			srv.runs["arun_new"] = done
			srv.mu.Unlock()
			_ = stream.Send(&corev1.WatchEvent{Kind: "automation.updated", RunId: "arun_new", AutomationRun: done})
		}
		<-stream.Context().Done()
		return nil
	}

	app, cleanup := startStage3PushApp(t, srv)
	defer cleanup()

	err := runLogsWithOptions(app, Deps{}, context.Background(), clibase.Options{Format: "text"}, logsCommandOptions{
		Target: "arun_old",
		Follow: true,
	})
	if err != nil {
		t.Fatalf("expected supersession follow to succeed on arun_new, got %v", err)
	}
	if !strings.Contains(app.stdout.String(), "coalesced deploy ok\n") {
		t.Fatalf("expected logs from superseding run arun_new, got:\n%s", app.stdout.String())
	}
	if !strings.Contains(app.stderr.String(), "collapsed into arun_new") {
		t.Fatalf("expected supersession note on stderr, got:\n%s", app.stderr.String())
	}
}

func TestStage3PushAutoRunsWatchAccountAutomationsAndChangeset(t *testing.T) {
	// Keep autoFollowPollInterval huge so this test PROVES zero 1.5s polling!
	prevPoll := autoFollowPollInterval
	autoFollowPollInterval = 1 * time.Hour
	t.Cleanup(func() { autoFollowPollInterval = prevPoll })

	// 1. Account-wide `gs auto runs --watch --account acme` via account_automations + resync.
	srv := newStage3PushServer()
	var listState int
	srv.listRuns = func(_ *corev1.ListAutomationRunsRequest) []*corev1.AutomationRun {
		srv.mu.Lock()
		st := listState
		srv.mu.Unlock()
		s1 := "running"
		if st >= 1 {
			s1 = "succeeded"
		}
		return []*corev1.AutomationRun{
			{Id: "arun_acct_1", Account: "acme", AutomationId: "ops/nightly", EventKind: "schedule", Status: s1, CreatedAt: "2026-12-27T10:00:00Z"},
		}
	}
	srv.watchFn = func(req *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
		// Transition run to succeeded and emit account.automations.updated.
		time.Sleep(25 * time.Millisecond)
		srv.mu.Lock()
		listState = 1
		srv.mu.Unlock()
		_ = stream.Send(&corev1.WatchEvent{
			Kind:    "account.automations.updated",
			Account: "acme",
			RunId:   "arun_acct_1",
		})
		<-stream.Context().Done()
		return nil
	}

	app, cleanup := startStage3PushApp(t, srv)
	defer cleanup()

	if err := runRunsWithDeps(app, Deps{}, context.Background(), clibase.Options{Format: "text"}, "acme", "", "", "", "", "", 20, true, 5*time.Second); err != nil {
		t.Fatalf("runRunsWithDeps(--watch --account acme): %v", err)
	}
	reqs := srv.getWatchRequests()
	if len(reqs) != 1 ||
		len(reqs[0].GetAccountAutomations()) != 1 || reqs[0].GetAccountAutomations()[0] != "acme" ||
		len(reqs[0].GetAutomationRunIds()) != 1 || reqs[0].GetAutomationRunIds()[0] != "arun_acct_1" {
		t.Fatalf("expected WatchEvents(account_automations=[acme], automation_run_ids=[arun_acct_1]), got %+v", reqs)
	}
	out := app.stdout.String()
	if !strings.Contains(out, "arun_acct_1\trunning") || !strings.Contains(out, "arun_acct_1\tsucceeded") {
		t.Fatalf("unexpected account watch output:\n%s", out)
	}

	// 2. Changeset `gs auto runs --watch --changeset ...` via changeset_ids + resync + failure exit.
	srvCS := newStage3PushServer()
	var csState int
	srvCS.listRuns = func(_ *corev1.ListAutomationRunsRequest) []*corev1.AutomationRun {
		srvCS.mu.Lock()
		st := csState
		srvCS.mu.Unlock()
		status := "queued"
		if st >= 1 {
			status = "failed"
		}
		return []*corev1.AutomationRun{
			{Id: "arun_cs_1", AutomationId: "web/deploy", EventKind: "push", Status: status, CreatedAt: "2026-12-27T10:00:00Z"},
		}
	}
	srvCS.watchFn = func(_ *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
		time.Sleep(25 * time.Millisecond)
		srvCS.mu.Lock()
		csState = 1
		srvCS.mu.Unlock()
		_ = stream.Send(&corev1.WatchEvent{Kind: "resync"})
		<-stream.Context().Done()
		return nil
	}
	appCS, cleanupCS := startStage3PushApp(t, srvCS)
	defer cleanupCS()

	err := runRunsWithDeps(appCS, Deps{}, context.Background(), clibase.Options{Format: "text"}, "", "", "stage3", "push", "", "", 20, true, 5*time.Second)
	if !clibase.IsUserErrorCode(err, "automation_failed") {
		t.Fatalf("expected automation_failed on failed changeset watch, got %v", err)
	}
	csReqs := srvCS.getWatchRequests()
	if len(csReqs) != 1 || len(csReqs[0].GetChangesetIds()) != 1 || csReqs[0].GetChangesetIds()[0] != "cs_stage3_1234567890" {
		t.Fatalf("expected WatchEvents(changeset_ids=[cs_stage3_1234567890]), got %+v", csReqs)
	}

	// 3. Timeout on push-driven gs auto runs --watch returns "timeout".
	srvTO := newStage3PushServer()
	srvTO.listRuns = func(_ *corev1.ListAutomationRunsRequest) []*corev1.AutomationRun {
		return []*corev1.AutomationRun{
			{Id: "arun_to_1", Account: "acme", AutomationId: "ops/slow", EventKind: "manual", Status: "running", CreatedAt: "2026-12-27T10:00:00Z"},
		}
	}
	appTO, cleanupTO := startStage3PushApp(t, srvTO)
	defer cleanupTO()
	err = runRunsWithDeps(appTO, Deps{}, context.Background(), clibase.Options{Format: "text"}, "acme", "", "", "", "", "", 20, true, 80*time.Millisecond)
	if !clibase.IsUserErrorCode(err, "timeout") {
		t.Fatalf("expected timeout on gs auto runs --watch --timeout, got %v", err)
	}
}

func TestStage3PushFollowLinkedCheckRetrySequenceReset(t *testing.T) {
	srv := newStage3PushServer()
	const runID = "arun_linked_retry"
	srv.runs[runID] = &corev1.AutomationRun{Id: runID, AutomationId: "src/unit", Status: "running"}

	srv.watchFn = func(_ *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
		// Attempt 1 emits seq 1 and seq 2.
		for _, ev := range []*corev1.WatchEvent{
			{
				Kind:             "run.log",
				RunId:            runID,
				LogOffset:        1,
				LogChunk:         "attempt1-line1\n",
				LogSourceRunId:   "run_chk_a1",
				LogSourceKind:    "check",
				LogSourceAttempt: 1,
				LogStream:        "stdout",
			},
			{
				Kind:             "run.log",
				RunId:            runID,
				LogOffset:        2,
				LogChunk:         "attempt1-fail\n",
				LogSourceRunId:   "run_chk_a1",
				LogSourceKind:    "check",
				LogSourceAttempt: 1,
				LogStream:        "stderr",
			},
			// Attempt 2 starts fresh at seq 1 and seq 2 -> must NOT be dropped as <= deliveredSeq!
			{
				Kind:             "run.log",
				RunId:            runID,
				LogOffset:        1,
				LogChunk:         "attempt2-line1\n",
				LogSourceRunId:   "run_chk_a2",
				LogSourceKind:    "check",
				LogSourceAttempt: 2,
				LogStream:        "stdout",
			},
			{
				Kind:             "run.log",
				RunId:            runID,
				LogOffset:        2,
				LogChunk:         "attempt2-pass\n",
				LogSourceRunId:   "run_chk_a2",
				LogSourceKind:    "check",
				LogSourceAttempt: 2,
				LogStream:        "stdout",
			},
		} {
			if err := stream.Send(ev); err != nil {
				return err
			}
		}
		done := &corev1.AutomationRun{
			Id:           runID,
			AutomationId: "src/unit",
			Status:       "succeeded",
			StartedAt:    "2026-12-27T10:00:00Z",
			FinishedAt:   "2026-12-27T10:00:03Z",
		}
		srv.mu.Lock()
		srv.runs[runID] = done
		srv.mu.Unlock()
		_ = stream.Send(&corev1.WatchEvent{Kind: "automation.updated", RunId: runID, AutomationRun: done})
		<-stream.Context().Done()
		return nil
	}

	app, cleanup := startStage3PushApp(t, srv)
	defer cleanup()

	if err := runLogsWithOptions(app, Deps{}, context.Background(), clibase.Options{Format: "text"}, logsCommandOptions{
		Target: runID,
		Follow: true,
	}); err != nil {
		t.Fatalf("runLogsWithOptions(linked check retry): %v", err)
	}
	stdout := app.stdout.String()
	for _, want := range []string{"attempt1-line1\n", "attempt2-line1\n", "attempt2-pass\n"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("expected %q in stdout after attempt reset, got:\n%s", want, stdout)
		}
	}
	if !strings.Contains(app.stderr.String(), "attempt1-fail\n") {
		t.Fatalf("expected attempt 1 stderr chunk on stderr, got:\n%s", app.stderr.String())
	}
}

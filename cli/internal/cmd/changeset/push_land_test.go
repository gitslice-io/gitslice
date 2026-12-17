package changeset

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcstatus "google.golang.org/grpc/status"
)

type fakePushLandServer struct {
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedChangesetStackServiceServer
	corev1.UnimplementedBlobServiceServer
	corev1.UnimplementedAutomationServiceServer

	mu            sync.Mutex
	stacks        map[string]*corev1.ChangesetStack
	changesets    map[string]*corev1.Changeset
	nextCSSeq     int
	nextPSSeq     int
	nextStackSeq  int
	enqueueCalls  []*corev1.EnqueueLandRequest
	statusCalls   []*corev1.GetLandStatusRequest
	listCalls     []*corev1.ListLandQueueRequest
	cancelCalls   []*corev1.CancelLandRequest
	submitCalls   []*corev1.SubmitChangesetRequest
	enqueueErr    error
	statusSeq     []*corev1.LandQueueEntry
	listEntries   []*corev1.LandQueueEntry
	cancelResp    *corev1.LandQueueEntry
	submitResp    *corev1.SubmitChangesetResponse
	updateInfoReq []*corev1.UpdateChangesetInfoRequest
}

func newFakePushLandServer() *fakePushLandServer {
	return &fakePushLandServer{
		stacks:     map[string]*corev1.ChangesetStack{},
		changesets: map[string]*corev1.Changeset{},
	}
}

func (s *fakePushLandServer) GetBlobStatus(_ context.Context, _ *corev1.GetBlobStatusRequest) (*corev1.GetBlobStatusResponse, error) {
	return &corev1.GetBlobStatusResponse{}, nil
}

func (s *fakePushLandServer) UploadBlob(_ context.Context, req *corev1.UploadBlobRequest) (*corev1.UploadBlobResponse, error) {
	return &corev1.UploadBlobResponse{BlobId: "blob_" + req.GetContentHash(), ContentHash: req.GetContentHash()}, nil
}

func (s *fakePushLandServer) UploadBlobs(_ context.Context, req *corev1.UploadBlobsRequest) (*corev1.UploadBlobsResponse, error) {
	out := make([]*corev1.UploadBlobResponse, 0, len(req.GetBlobs()))
	for _, b := range req.GetBlobs() {
		out = append(out, &corev1.UploadBlobResponse{BlobId: "blob_" + b.GetContentHash(), ContentHash: b.GetContentHash()})
	}
	return &corev1.UploadBlobsResponse{Blobs: out}, nil
}

func (s *fakePushLandServer) ListAutomationRuns(_ context.Context, _ *corev1.ListAutomationRunsRequest) (*corev1.ListAutomationRunsResponse, error) {
	return &corev1.ListAutomationRunsResponse{}, nil
}

func (s *fakePushLandServer) CreateStack(_ context.Context, req *corev1.CreateStackRequest) (*corev1.ChangesetStack, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextStackSeq++
	id := "stk_000000000" + string(rune('0'+s.nextStackSeq))
	st := &corev1.ChangesetStack{
		Id:             id,
		AuthoringSlice: req.GetAuthoringSlice(),
		TargetRef:      req.GetTargetRef(),
		BaseCommitId:   req.GetBaseCommitId(),
		Title:          req.GetTitle(),
		Status:         "open",
	}
	s.stacks[id] = st
	return st, nil
}

func (s *fakePushLandServer) GetStack(_ context.Context, req *corev1.GetStackRequest) (*corev1.ChangesetStack, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.stacks[req.GetStackId()]
	if !ok {
		return nil, grpcstatus.Errorf(codes.NotFound, "stack %s not found", req.GetStackId())
	}
	return st, nil
}

func (s *fakePushLandServer) AddStackEntry(_ context.Context, req *corev1.AddStackEntryRequest) (*corev1.Changeset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.stacks[req.GetStackId()]
	if !ok {
		return nil, grpcstatus.Errorf(codes.NotFound, "stack %s not found", req.GetStackId())
	}
	s.nextCSSeq++
	csID := "cs_100000000" + string(rune('0'+s.nextCSSeq))
	cs := &corev1.Changeset{
		Id:                csID,
		AuthoringSlice:    st.AuthoringSlice,
		TargetRef:         st.TargetRef,
		BaseCommitId:      st.BaseCommitId,
		Title:             req.GetTitle(),
		Description:       req.GetDescription(),
		Status:            "draft",
		StackId:           st.Id,
		ParentChangesetId: req.GetParentChangesetId(),
	}
	s.changesets[csID] = cs
	depth := int64(0)
	if req.GetParentChangesetId() != "" {
		depth = 1
	}
	st.Entries = append(st.Entries, &corev1.ChangesetStackEntry{
		ChangesetId:       csID,
		ParentChangesetId: req.GetParentChangesetId(),
		ParentPatchsetId:  req.GetParentPatchsetId(),
		Depth:             depth,
		State:             "clean",
		Changeset:         cs,
	})
	st.ActiveEntryId = csID
	if st.RootEntryId == "" {
		st.RootEntryId = csID
	}
	return cs, nil
}

func (s *fakePushLandServer) Restack(_ context.Context, req *corev1.RestackRequest) (*corev1.RestackResponse, error) {
	return &corev1.RestackResponse{StackId: req.GetStackId(), Status: "clean"}, nil
}

func (s *fakePushLandServer) GetChangeset(_ context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, cs := range s.changesets {
		if id == req.GetChangesetId() || SameChangesetSelector(req.GetChangesetId(), id) {
			return cs, nil
		}
	}
	return nil, grpcstatus.Errorf(codes.NotFound, "changeset %s not found", req.GetChangesetId())
}

func (s *fakePushLandServer) UpdateChangeset(_ context.Context, req *corev1.UpdateChangesetRequest) (*corev1.Patchset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cs, ok := s.changesets[req.GetChangesetId()]
	if !ok {
		return nil, grpcstatus.Errorf(codes.NotFound, "changeset %s not found", req.GetChangesetId())
	}
	s.nextPSSeq++
	num := int64(len(cs.Patchsets) + 1)
	psID := "ps_" + cs.Id + "_" + string(rune('0'+num))
	paths := ChangedPathsFromEdits(req.GetFileEdits())
	ps := &corev1.Patchset{
		Id:           psID,
		Number:       num,
		BaseCommitId: req.GetBaseCommitId(),
		FileEdits:    req.GetFileEdits(),
		ChangedPaths: paths,
	}
	cs.Patchsets = append(cs.Patchsets, ps)
	cs.CurrentPatchsetId = psID
	cs.CurrentPatchsetNumber = num
	cs.AffectedPaths = paths
	return ps, nil
}

func (s *fakePushLandServer) UpdateChangesetInfo(_ context.Context, req *corev1.UpdateChangesetInfoRequest) (*corev1.Changeset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updateInfoReq = append(s.updateInfoReq, req)
	cs, ok := s.changesets[req.GetChangesetId()]
	if !ok {
		return nil, grpcstatus.Errorf(codes.NotFound, "changeset %s not found", req.GetChangesetId())
	}
	if req.Title != nil {
		cs.Title = *req.Title
	}
	if req.Description != nil {
		cs.Description = *req.Description
	}
	return cs, nil
}

func (s *fakePushLandServer) EnqueueLand(_ context.Context, req *corev1.EnqueueLandRequest) (*corev1.LandQueueEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.enqueueCalls = append(s.enqueueCalls, req)
	if s.enqueueErr != nil {
		return nil, s.enqueueErr
	}
	return &corev1.LandQueueEntry{
		Id:            "lq_1",
		ChangesetId:   req.GetChangesetId(),
		TargetRef:     "refs/global/main",
		State:         "queued",
		Position:      1,
		AutoMerge:     req.GetAutoMerge(),
		WaitForChecks: req.GetWaitForChecks(),
	}, nil
}

func (s *fakePushLandServer) GetLandStatus(_ context.Context, req *corev1.GetLandStatusRequest) (*corev1.LandQueueEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statusCalls = append(s.statusCalls, req)
	idx := len(s.statusCalls) - 1
	if len(s.statusSeq) > 0 {
		if idx >= len(s.statusSeq) {
			idx = len(s.statusSeq) - 1
		}
		return s.statusSeq[idx], nil
	}
	return &corev1.LandQueueEntry{
		Id:          "lq_1",
		ChangesetId: req.GetChangesetId(),
		TargetRef:   "refs/global/main",
		State:       "queued",
		Position:    1,
	}, nil
}

func (s *fakePushLandServer) ListLandQueue(_ context.Context, req *corev1.ListLandQueueRequest) (*corev1.ListLandQueueResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listCalls = append(s.listCalls, req)
	return &corev1.ListLandQueueResponse{
		Slice:     req.GetSlice(),
		TargetRef: req.GetTargetRef(),
		Entries:   s.listEntries,
	}, nil
}

func (s *fakePushLandServer) CancelLand(_ context.Context, req *corev1.CancelLandRequest) (*corev1.LandQueueEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelCalls = append(s.cancelCalls, req)
	if s.cancelResp != nil {
		return s.cancelResp, nil
	}
	return &corev1.LandQueueEntry{
		Id:          "lq_1",
		ChangesetId: req.GetChangesetId(),
		State:       "canceled",
	}, nil
}

func (s *fakePushLandServer) SubmitChangeset(_ context.Context, req *corev1.SubmitChangesetRequest) (*corev1.SubmitChangesetResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.submitCalls = append(s.submitCalls, req)
	if s.submitResp != nil {
		return s.submitResp, nil
	}
	if cs, ok := s.changesets[req.GetChangesetId()]; ok {
		cs.Status = "submitted"
		cs.CommitId = "commit_fallback_1"
	}
	return &corev1.SubmitChangesetResponse{
		Status:         "submitted",
		CommitId:       "commit_fallback_1",
		NewRefCommitId: "commit_fallback_1",
		TargetRef:      "refs/global/main",
	}, nil
}

type dialStubApp struct {
	*stubApp
	addr  string
	wsCfg workspace.Config
}

func (a *dialStubApp) ReadUserConfig() (workspace.UserConfig, error) {
	return workspace.UserConfig{ServerAddr: a.addr, Token: "tok"}, nil
}

func (a *dialStubApp) ReadWorkspaceConfig() (workspace.Config, error) {
	return a.wsCfg, nil
}

func (a *dialStubApp) DialServer(_ context.Context, addr string) (*grpc.ClientConn, error) {
	return grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
}

func (a *dialStubApp) WithSession(ctx context.Context, fn func(clibase.Session) error) error {
	conn, err := a.DialServer(ctx, a.addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	sess := &stubSession{
		ctx:  ctx,
		cfg:  workspace.UserConfig{ServerAddr: a.addr, Token: "tok"},
		conn: conn,
		ws:   a.wsCfg,
	}
	return fn(sess)
}

type stubSession struct {
	clibase.Session
	ctx  context.Context
	cfg  workspace.UserConfig
	conn *grpc.ClientConn
	ws   workspace.Config
}

func (s *stubSession) Ctx() context.Context                        { return s.ctx }
func (s *stubSession) AuthCtx(ctx context.Context) context.Context { return ctx }
func (s *stubSession) Config() workspace.UserConfig                { return s.cfg }
func (s *stubSession) Conn() *grpc.ClientConn                      { return s.conn }
func (s *stubSession) Auth() corev1.AuthServiceClient              { return corev1.NewAuthServiceClient(s.conn) }
func (s *stubSession) Slice() corev1.SliceServiceClient            { return corev1.NewSliceServiceClient(s.conn) }
func (s *stubSession) Repository() corev1.RepositoryServiceClient {
	return corev1.NewRepositoryServiceClient(s.conn)
}
func (s *stubSession) Blob() corev1.BlobServiceClient { return corev1.NewBlobServiceClient(s.conn) }
func (s *stubSession) Changeset() corev1.ChangesetServiceClient {
	return corev1.NewChangesetServiceClient(s.conn)
}
func (s *stubSession) ChangesetStack() corev1.ChangesetStackServiceClient {
	return corev1.NewChangesetStackServiceClient(s.conn)
}
func (s *stubSession) Check() corev1.CheckServiceClient { return corev1.NewCheckServiceClient(s.conn) }
func (s *stubSession) Automation() corev1.AutomationServiceClient {
	return corev1.NewAutomationServiceClient(s.conn)
}
func (s *stubSession) GetChangeset(id string) (*corev1.Changeset, error) {
	return corev1.NewChangesetServiceClient(s.conn).GetChangeset(s.ctx, &corev1.GetChangesetRequest{ChangesetId: id})
}
func (s *stubSession) ActiveAccount() (string, error) {
	return s.ws.Account, nil
}
func (s *stubSession) ResolveSliceRef(raw string, fallback bool) (*corev1.SliceRef, error) {
	if raw == "" && fallback {
		return &corev1.SliceRef{Account: s.ws.Account, Slice: s.ws.Slice}, nil
	}
	return clibase.ParseSliceRef(raw)
}

func startFakePushLandGRPC(t *testing.T, srv *fakePushLandServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer()
	corev1.RegisterChangesetServiceServer(gs, srv)
	corev1.RegisterChangesetStackServiceServer(gs, srv)
	corev1.RegisterBlobServiceServer(gs, srv)
	corev1.RegisterAutomationServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	return lis.Addr().String()
}

func setupPushLandWorkspace(t *testing.T, addr string) (*dialStubApp, Deps, string) {
	t.Helper()
	root := t.TempDir()
	home := t.TempDir()
	gsDir := filepath.Join(root, ".gs")
	if err := os.MkdirAll(filepath.Join(root, "acme", "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(gsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wsCfg := workspace.Config{
		Account:       "acme",
		Slice:         "app",
		BaseCommitID:  "base-commit-1",
		IncludedPaths: []string{"/acme/app"},
	}
	if err := workspace.WriteJSONFile(filepath.Join(gsDir, "slice.json"), wsCfg, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(gsDir, "state.json"), workspace.State{BaseCommitID: "base-commit-1"}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteBaseSnapshot(root, workspace.BaseSnapshot{CommitID: "base-commit-1", Files: map[string]workspace.BaseSnapshotFile{}}); err != nil {
		t.Fatal(err)
	}
	base := newStubApp()
	base.cwd = root
	base.home = home
	app := &dialStubApp{stubApp: base, addr: addr, wsCfg: wsCfg}
	deps := Deps{
		ChangesetWait: &WaitConfig{
			PublishSteps: []time.Duration{time.Millisecond},
			Sleep:        func(context.Context, time.Duration) error { return nil },
		},
	}
	return app, deps, root
}

func TestRunPush_CreateThenUpdateThenNewStacked(t *testing.T) {
	srv := newFakePushLandServer()
	addr := startFakePushLandGRPC(t, srv)
	app, deps, root := setupPushLandWorkspace(t, addr)

	// 1. First gs push creates a new changeset (v1) and hides dependencies: stk_*.
	if err := os.WriteFile(filepath.Join(root, "acme", "app", "hello.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := RunPush(app, deps, context.Background(), clibase.Options{Format: "text", NonInteractive: true}, PushOptions{
		Message: "Initial change",
	})
	if err != nil {
		t.Fatalf("first RunPush failed: %v", err)
	}
	out1 := app.stdout.String()
	if !strings.Contains(out1, "created 1000000001 v1") {
		t.Fatalf("first push output missing v1 label:\n%s", out1)
	}
	if strings.Contains(out1, "dependencies:") || strings.Contains(out1, "stk_") {
		t.Fatalf("single-CS push should hide dependencies: stk_*:\n%s", out1)
	}

	// 2. Second gs push updates the active changeset to v2 (and updates description if set).
	app.stdout.Reset()
	if err := os.WriteFile(filepath.Join(root, "acme", "app", "hello.go"), []byte("package app\n// v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = RunPush(app, deps, context.Background(), clibase.Options{Format: "text", NonInteractive: true}, PushOptions{
		Description:    "updated body",
		DescriptionSet: true,
	})
	if err != nil {
		t.Fatalf("second RunPush failed: %v", err)
	}
	out2 := app.stdout.String()
	if !strings.Contains(out2, "updated 1000000001 v2") {
		t.Fatalf("second push output missing v2 label:\n%s", out2)
	}
	if len(srv.updateInfoReq) != 1 || srv.updateInfoReq[0].GetDescription() != "updated body" {
		t.Fatalf("expected UpdateChangesetInfo with description, got %+v", srv.updateInfoReq)
	}

	// 3. gs push --new creates a stacked child changeset and shows dependencies: stk_*.
	app.stdout.Reset()
	if err := os.WriteFile(filepath.Join(root, "acme", "app", "child.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = RunPush(app, deps, context.Background(), clibase.Options{Format: "text", NonInteractive: true}, PushOptions{
		Message: "Stacked child",
		New:     true,
	})
	if err != nil {
		t.Fatalf("stacked RunPush --new failed: %v", err)
	}
	out3 := app.stdout.String()
	if !strings.Contains(out3, "created 1000000002 v1") {
		t.Fatalf("stacked push output missing v1 label:\n%s", out3)
	}
	if !strings.Contains(out3, "dependencies: stk_0000000001") {
		t.Fatalf("multi-CS stack push should show dependencies: stk_*:\n%s", out3)
	}
}

func TestRunLand_AutoPushQueueWaitStatusListCancelAndFallback(t *testing.T) {
	srv := newFakePushLandServer()
	addr := startFakePushLandGRPC(t, srv)
	app, deps, root := setupPushLandWorkspace(t, addr)

	// 1. Write dirty file and run gs land --json without an active changeset -> auto-pushes then calls EnqueueLand.
	if err := os.WriteFile(filepath.Join(root, "acme", "app", "feature.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := RunLand(app, deps, context.Background(), clibase.Options{Format: "json", NonInteractive: true}, "", LandOptions{
		Message:       "Land me",
		AutoMerge:     true,
		WaitForChecks: true,
	})
	if err != nil {
		t.Fatalf("RunLand auto-push+enqueue failed: %v", err)
	}
	var entryOut LandQueueEntryOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &entryOut); err != nil {
		t.Fatalf("unmarshal land json: %v\n%s", err, app.stdout.String())
	}
	if entryOut.State != "queued" || !entryOut.PushedBeforeLand || entryOut.Position != 1 {
		t.Fatalf("unexpected land output: %+v", entryOut)
	}
	if len(srv.enqueueCalls) != 1 || !srv.enqueueCalls[0].GetAutoMerge() || !srv.enqueueCalls[0].GetWaitForChecks() {
		t.Fatalf("unexpected EnqueueLand call: %+v", srv.enqueueCalls)
	}

	// 2. Running gs land again when clean does NOT push a duplicate revision.
	app.stdout.Reset()
	srv.statusSeq = []*corev1.LandQueueEntry{
		{Id: "lq_1", ChangesetId: "cs_1000000001", State: "validating"},
		{Id: "lq_1", ChangesetId: "cs_1000000001", State: "landed", CommitId: "commit_landed_42", TargetRef: "refs/global/main"},
	}
	err = RunLand(app, deps, context.Background(), clibase.Options{Format: "text", NonInteractive: true}, "", LandOptions{
		Wait:          true,
		WatchTimeout:  5 * time.Second,
		AutoMerge:     true,
		WaitForChecks: true,
	})
	if err != nil {
		t.Fatalf("RunLand --wait failed: %v", err)
	}
	if len(srv.changesets["cs_1000000001"].Patchsets) != 1 {
		t.Fatalf("clean workspace should not push duplicate revision; patchsets=%d", len(srv.changesets["cs_1000000001"].Patchsets))
	}
	if !strings.Contains(app.stdout.String(), "landed 1000000001 to refs/global/main") {
		t.Fatalf("expected landed text output:\n%s", app.stdout.String())
	}

	// 3. --status, --list, --cancel.
	app.stdout.Reset()
	srv.statusCalls = nil
	if err := RunLand(app, deps, context.Background(), clibase.Options{Format: "text"}, "cs_1000000001", LandOptions{Status: true}); err != nil {
		t.Fatalf("RunLand --status failed: %v", err)
	}
	if !strings.Contains(app.stdout.String(), "land 1000000001: validating") {
		t.Fatalf("unexpected --status output:\n%s", app.stdout.String())
	}

	app.stdout.Reset()
	srv.listEntries = []*corev1.LandQueueEntry{
		{Id: "lq_1", ChangesetId: "cs_1000000001", State: "queued", Position: 1},
	}
	if err := RunLand(app, deps, context.Background(), clibase.Options{Format: "text"}, "", LandOptions{List: true}); err != nil {
		t.Fatalf("RunLand --list failed: %v", err)
	}
	if !strings.Contains(app.stdout.String(), "land queue for acme/app") || !strings.Contains(app.stdout.String(), "1000000001  queued  pos=1") {
		t.Fatalf("unexpected --list output:\n%s", app.stdout.String())
	}

	app.stdout.Reset()
	if err := RunLand(app, deps, context.Background(), clibase.Options{Format: "text"}, "cs_1000000001", LandOptions{Cancel: true}); err != nil {
		t.Fatalf("RunLand --cancel failed: %v", err)
	}
	if !strings.Contains(app.stdout.String(), "canceled land request for 1000000001 (state: canceled)") {
		t.Fatalf("unexpected --cancel output:\n%s", app.stdout.String())
	}

	// 4. Graceful fallback to SubmitChangeset when EnqueueLand returns Unimplemented.
	app.stdout.Reset()
	app.stderr.Reset()
	srv.enqueueErr = grpcstatus.Error(codes.Unimplemented, "EnqueueLand not implemented")
	if err := RunLand(app, deps, context.Background(), clibase.Options{Format: "text"}, "cs_1000000001", LandOptions{NoPush: true}); err != nil {
		t.Fatalf("RunLand Unimplemented fallback failed: %v", err)
	}
	if len(srv.submitCalls) != 1 {
		t.Fatalf("expected 1 SubmitChangeset fallback call, got %d", len(srv.submitCalls))
	}
	if !strings.Contains(app.stderr.String(), "falling back to direct submit") {
		t.Fatalf("expected fallback notice on stderr:\n%s", app.stderr.String())
	}
}

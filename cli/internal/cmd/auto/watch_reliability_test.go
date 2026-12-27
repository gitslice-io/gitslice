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

func TestAutoWatchInboxDeduplicatesReplayedNotificationsAndHandlesResync(t *testing.T) {
	const targetCS = "cs_dedupe_111122223333"
	events := []*corev1.WatchEvent{
		{
			Kind:   "notification.created",
			Cursor: "seq:1",
			Notification: &corev1.Notification{
				Id:          "notif_dup_1",
				Kind:        "changeset.approved",
				Title:       "alice approved",
				ChangesetId: targetCS,
			},
		},
		{
			Kind:   "resync",
			Cursor: "seq:2",
		},
		{
			// Replayed duplicate after failover / cursor catch-up.
			Kind:   "notification.created",
			Cursor: "seq:1",
			Notification: &corev1.Notification{
				Id:          "notif_dup_1",
				Kind:        "changeset.approved",
				Title:       "alice approved",
				ChangesetId: targetCS,
			},
		},
		{
			// notification.updated should not be printed as a new creation.
			Kind:   "notification.updated",
			Cursor: "seq:3",
			Notification: &corev1.Notification{
				Id:          "notif_dup_1",
				Kind:        "changeset.approved",
				Title:       "alice approved",
				ChangesetId: targetCS,
			},
		},
		{
			Kind:   "notification.created",
			Cursor: "seq:4",
			Notification: &corev1.Notification{
				Id:          "notif_new_2",
				Kind:        "changeset.ci_approved",
				Title:       "ci passed",
				ChangesetId: targetCS,
			},
		},
	}

	sentAll := make(chan struct{})
	srv := &fakeChangesetWatchServer{
		watchFn: func(stream corev1.NotificationService_WatchEventsServer) error {
			for _, ev := range events {
				if err := stream.Send(ev); err != nil {
					return err
				}
			}
			close(sentAll)
			<-stream.Context().Done()
			return nil
		},
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer()
	corev1.RegisterNotificationServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	defer func() {
		gs.Stop()
		_ = lis.Close()
	}()

	app := &watchDialApp{
		stubApp: newStubApp(t.TempDir()),
		addr:    lis.Addr().String(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	deps := Deps{
		AuthContext: func(c context.Context, _ workspace.UserConfig) context.Context { return c },
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- runWatch(app, deps, ctx, clibase.Options{Format: "json"}, automationWatchOptions{
			Inbox:     true,
			Direct:    true,
			Changeset: targetCS,
			Timeout:   5 * time.Second,
		})
	}()

	select {
	case <-sentAll:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for fake watch server to send inbox events")
	}
	time.Sleep(150 * time.Millisecond)
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("runWatch(--inbox): %v", err)
	}
	lines := strings.Split(strings.TrimSpace(app.stdout.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected exactly 2 deduplicated NDJSON lines, got %d:\n%s", len(lines), app.stdout.String())
	}
	if !strings.Contains(lines[0], `"notif_dup_1"`) || !strings.Contains(lines[1], `"notif_new_2"`) {
		t.Fatalf("unexpected deduplicated lines: %v", lines)
	}
}

type fakeChangesetWatchServer struct {
	corev1.UnimplementedNotificationServiceServer
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedCheckServiceServer
	corev1.UnimplementedAutomationServiceServer

	mu         sync.Mutex
	cs         *corev1.Changeset
	checkRuns  []*corev1.CheckRun
	autoRuns   []*corev1.AutomationRun
	watchFn    func(stream corev1.NotificationService_WatchEventsServer) error
	listChecks int
}

func (s *fakeChangesetWatchServer) GetChangeset(_ context.Context, _ *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cs, nil
}

func (s *fakeChangesetWatchServer) ListCheckRuns(_ context.Context, _ *corev1.ListCheckRunsRequest) (*corev1.ListCheckRunsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listChecks++
	return &corev1.ListCheckRunsResponse{Runs: s.checkRuns}, nil
}

func (s *fakeChangesetWatchServer) ListAutomationRuns(_ context.Context, _ *corev1.ListAutomationRunsRequest) (*corev1.ListAutomationRunsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &corev1.ListAutomationRunsResponse{Runs: s.autoRuns}, nil
}

func (s *fakeChangesetWatchServer) WatchEvents(_ *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
	return s.watchFn(stream)
}

type fullWatchStubSession struct {
	clibase.Session
	ctx  context.Context
	conn *grpc.ClientConn
	cfg  workspace.UserConfig
}

func (s *fullWatchStubSession) Ctx() context.Context         { return s.ctx }
func (s *fullWatchStubSession) Conn() *grpc.ClientConn       { return s.conn }
func (s *fullWatchStubSession) Config() workspace.UserConfig { return s.cfg }
func (s *fullWatchStubSession) Check() corev1.CheckServiceClient {
	return corev1.NewCheckServiceClient(s.conn)
}
func (s *fullWatchStubSession) Automation() corev1.AutomationServiceClient {
	return corev1.NewAutomationServiceClient(s.conn)
}
func (s *fullWatchStubSession) GetChangeset(id string) (*corev1.Changeset, error) {
	return corev1.NewChangesetServiceClient(s.conn).GetChangeset(s.ctx, &corev1.GetChangesetRequest{ChangesetId: id})
}

type fullWatchDialApp struct {
	*stubApp
	addr string
}

func (a *fullWatchDialApp) WithSession(ctx context.Context, fn func(clibase.Session) error) error {
	conn, err := grpc.NewClient(a.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer conn.Close()
	return fn(&fullWatchStubSession{
		ctx:  ctx,
		conn: conn,
		cfg:  workspace.UserConfig{ServerAddr: a.addr, Token: "gsk_test"},
	})
}

func startFakeChangesetWatchApp(t *testing.T, srv *fakeChangesetWatchServer) (*fullWatchDialApp, func()) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer()
	corev1.RegisterNotificationServiceServer(gs, srv)
	corev1.RegisterChangesetServiceServer(gs, srv)
	corev1.RegisterCheckServiceServer(gs, srv)
	corev1.RegisterAutomationServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()

	app := &fullWatchDialApp{
		stubApp: newStubApp(t.TempDir()),
		addr:    lis.Addr().String(),
	}
	return app, func() {
		gs.Stop()
		_ = lis.Close()
	}
}

func TestAutoWatchChangesetSupersedesOldPatchsetChecks(t *testing.T) {
	const csID = "cs_ps_supersede_1"
	srv := &fakeChangesetWatchServer{
		cs: &corev1.Changeset{
			Id:                csID,
			Status:            "draft",
			CurrentPatchsetId: "ps_1",
		},
		watchFn: func(stream corev1.NotificationService_WatchEventsServer) error {
			// Initial snapshot has a running check on ps_1 that NEVER finishes.
			for _, ev := range []*corev1.WatchEvent{
				{
					Kind:        "check.updated",
					ChangesetId: csID,
					RunId:       "run_ps1",
					CheckRun: &corev1.CheckRun{
						Id:          "run_ps1",
						ChangesetId: csID,
						PatchsetId:  "ps_1",
						CheckName:   "unit",
						Status:      "running",
					},
				},
				{Kind: "snapshot"},
				// New patchset ps_2 pushed mid-watch supersedes ps_1!
				{
					Kind:        "changeset.updated",
					ChangesetId: csID,
					Changeset: &corev1.Changeset{
						Id:                csID,
						Status:            "draft",
						CurrentPatchsetId: "ps_2",
					},
				},
				// Late event for superseded ps_1 must be ignored.
				{
					Kind:        "check.updated",
					ChangesetId: csID,
					RunId:       "run_ps1",
					CheckRun: &corev1.CheckRun{
						Id:          "run_ps1",
						ChangesetId: csID,
						PatchsetId:  "ps_1",
						CheckName:   "unit",
						Status:      "failed",
					},
				},
				// Check for ps_2 passes -> watchChangeset must exit passed!
				{
					Kind:        "check.updated",
					ChangesetId: csID,
					RunId:       "run_ps2",
					CheckRun: &corev1.CheckRun{
						Id:          "run_ps2",
						ChangesetId: csID,
						PatchsetId:  "ps_2",
						CheckName:   "unit",
						Status:      "passed",
					},
				},
			} {
				if err := stream.Send(ev); err != nil {
					return err
				}
			}
			<-stream.Context().Done()
			return nil
		},
	}

	app, cleanup := startFakeChangesetWatchApp(t, srv)
	defer cleanup()

	deps := Deps{
		AuthContext: func(c context.Context, _ workspace.UserConfig) context.Context { return c },
		ResolveChangesetID: func(_ clibase.Session, raw string) (string, error) {
			return raw, nil
		},
	}
	err := runWatch(app, deps, context.Background(), clibase.Options{Format: "json"}, automationWatchOptions{
		Changeset: csID,
		Direct:    true,
		Timeout:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("runWatch(superseded patchset): %v", err)
	}
	var summary WatchChangesetSummary
	if err := json.Unmarshal(app.stdout.Bytes(), &summary); err != nil {
		t.Fatalf("decode summary: %v (raw=%s)", err, app.stdout.String())
	}
	if summary.Status != "passed" || len(summary.Checks) != 1 || summary.Checks[0].RunID != "run_ps2" {
		t.Fatalf("expected only ps_2 passed check in summary, got %+v", summary)
	}
}

func TestAutoWatchChangesetResyncRefreshesStateCleanly(t *testing.T) {
	const csID = "cs_resync_1"
	srv := &fakeChangesetWatchServer{
		cs: &corev1.Changeset{
			Id:                csID,
			Status:            "draft",
			CurrentPatchsetId: "ps_1",
		},
		checkRuns: []*corev1.CheckRun{
			{
				Id:          "run_resync",
				ChangesetId: csID,
				PatchsetId:  "ps_1",
				CheckName:   "unit",
				Status:      "running",
			},
		},
	}
	srv.watchFn = func(stream corev1.NotificationService_WatchEventsServer) error {
		// 1. A resync BEFORE snapshot must not break snapshot evaluation or exit early.
		if err := stream.Send(&corev1.WatchEvent{Kind: "resync"}); err != nil {
			return err
		}
		if err := stream.Send(&corev1.WatchEvent{
			Kind:        "check.updated",
			ChangesetId: csID,
			RunId:       "run_resync",
			CheckRun: &corev1.CheckRun{
				Id:          "run_resync",
				ChangesetId: csID,
				PatchsetId:  "ps_1",
				CheckName:   "unit",
				Status:      "running",
			},
		}); err != nil {
			return err
		}
		if err := stream.Send(&corev1.WatchEvent{Kind: "snapshot"}); err != nil {
			return err
		}
		// 2. Now the check completes on the server, and the stream emits ONLY "resync".
		srv.mu.Lock()
		srv.checkRuns = []*corev1.CheckRun{
			{
				Id:          "run_resync",
				ChangesetId: csID,
				PatchsetId:  "ps_1",
				CheckName:   "unit",
				Status:      "passed",
			},
		}
		srv.mu.Unlock()
		if err := stream.Send(&corev1.WatchEvent{Kind: "resync"}); err != nil {
			return err
		}
		<-stream.Context().Done()
		return nil
	}

	app, cleanup := startFakeChangesetWatchApp(t, srv)
	defer cleanup()

	deps := Deps{
		AuthContext: func(c context.Context, _ workspace.UserConfig) context.Context { return c },
		ResolveChangesetID: func(_ clibase.Session, raw string) (string, error) {
			return raw, nil
		},
	}
	err := runWatch(app, deps, context.Background(), clibase.Options{Format: "json"}, automationWatchOptions{
		Changeset: csID,
		Direct:    true,
		Timeout:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("runWatch(resync): %v", err)
	}
	var summary WatchChangesetSummary
	if err := json.Unmarshal(app.stdout.Bytes(), &summary); err != nil {
		t.Fatalf("decode summary: %v (raw=%s)", err, app.stdout.String())
	}
	if summary.Status != "passed" || len(summary.Checks) != 1 || summary.Checks[0].Status != "passed" {
		t.Fatalf("expected passed check after resync refresh, got %+v", summary)
	}
	srv.mu.Lock()
	calls := srv.listChecks
	srv.mu.Unlock()
	if calls < 2 {
		t.Fatalf("expected ListCheckRuns to be called on resync events, got %d", calls)
	}
}

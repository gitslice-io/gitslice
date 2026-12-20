package auto

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type fakeInboxWatchServer struct {
	corev1.UnimplementedNotificationServiceServer
	events   []*corev1.WatchEvent
	holdOpen bool
}

func (s *fakeInboxWatchServer) WatchEvents(_ *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
	for _, ev := range s.events {
		if err := stream.Send(ev); err != nil {
			return err
		}
	}
	if s.holdOpen {
		<-stream.Context().Done()
	}
	return nil
}

type watchStubSession struct {
	clibase.Session
	ctx  context.Context
	conn *grpc.ClientConn
	cfg  workspace.UserConfig
}

func (s *watchStubSession) Ctx() context.Context         { return s.ctx }
func (s *watchStubSession) Conn() *grpc.ClientConn       { return s.conn }
func (s *watchStubSession) Config() workspace.UserConfig { return s.cfg }

type watchDialApp struct {
	*stubApp
	addr string
}

func (a *watchDialApp) WithSession(ctx context.Context, fn func(clibase.Session) error) error {
	conn, err := grpc.NewClient(a.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer conn.Close()
	return fn(&watchStubSession{
		ctx:  ctx,
		conn: conn,
		cfg:  workspace.UserConfig{ServerAddr: a.addr, Token: "gsk_test"},
	})
}

func startFakeInboxWatchApp(t *testing.T, events []*corev1.WatchEvent) (*watchDialApp, func()) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer()
	corev1.RegisterNotificationServiceServer(gs, &fakeInboxWatchServer{events: events})
	go func() { _ = gs.Serve(lis) }()

	app := &watchDialApp{
		stubApp: newStubApp(t.TempDir()),
		addr:    lis.Addr().String(),
	}
	return app, func() {
		gs.Stop()
		_ = lis.Close()
	}
}

func TestAutoWatchInboxFiltersByChangesetAndKind(t *testing.T) {
	const (
		targetCS = "cs_79ad586afc0000000000"
		otherCS  = "cs_11111111110000000000"
	)
	events := []*corev1.WatchEvent{
		{
			Kind: "notification.created",
			Notification: &corev1.Notification{
				Id:            "notif_1",
				Kind:          "changeset.commented",
				ActorUsername: "alice",
				Title:         "alice commented",
				ChangesetId:   targetCS,
			},
		},
		{
			Kind: "notification.created",
			Notification: &corev1.Notification{
				Id:            "notif_2",
				Kind:          "changeset.approved",
				ActorUsername: "bob",
				Title:         "bob approved other",
				ChangesetId:   otherCS,
			},
		},
		{
			Kind: "notification.created",
			Notification: &corev1.Notification{
				Id:            "notif_3",
				Kind:          "changeset.ci_approved",
				ActorUsername: "slices",
				Title:         "slices approved CI",
				ChangesetId:   targetCS,
			},
		},
		{
			Kind: "notification.created",
			Notification: &corev1.Notification{
				Id:            "notif_4",
				Kind:          "changeset.approved",
				ActorUsername: "slices",
				Title:         "slices approved target",
				ChangesetId:   targetCS,
			},
		},
	}

	app, cleanup := startFakeInboxWatchApp(t, events)
	defer cleanup()

	deps := Deps{
		AuthContext: func(ctx context.Context, _ workspace.UserConfig) context.Context { return ctx },
		ResolveChangesetID: func(_ clibase.Session, raw string) (string, error) {
			if raw == "79ad586afc" {
				return targetCS, nil
			}
			return raw, nil
		},
	}

	err := runWatch(app, deps, context.Background(), clibase.Options{Format: "json"}, automationWatchOptions{
		Inbox:     true,
		Once:      true,
		Direct:    true,
		Changeset: "79ad586afc",
		Kinds:     []string{"changeset.approved,changeset.ci_approved"},
		Timeout:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("runWatch(--inbox --changeset --kind --once): %v", err)
	}

	var got WatchNotificationOutput
	if err := json.Unmarshal([]byte(strings.TrimSpace(app.stdout.String())), &got); err != nil {
		t.Fatalf("decode JSON output %q: %v", app.stdout.String(), err)
	}
	if got.ID != "notif_3" || got.Kind != "changeset.ci_approved" || got.ChangesetID != targetCS {
		t.Fatalf("got notification %+v, want notif_3 (changeset.ci_approved on %s)", got, targetCS)
	}
}

func TestAutoWatchInboxRepeatableKindStreaming(t *testing.T) {
	const targetCS = "cs_aaaa1111222233334444"
	events := []*corev1.WatchEvent{
		{
			Kind: "notification.created",
			Notification: &corev1.Notification{
				Id:          "n1",
				Kind:        "changeset.commented",
				Title:       "comment",
				ChangesetId: targetCS,
			},
		},
		{
			Kind: "notification.created",
			Notification: &corev1.Notification{
				Id:          "n2",
				Kind:        "changeset.ci_approved",
				Title:       "ci approved",
				ChangesetId: targetCS,
			},
		},
		{
			Kind: "notification.created",
			Notification: &corev1.Notification{
				Id:          "n3",
				Kind:        "changeset.approved",
				Title:       "approved",
				ChangesetId: targetCS,
			},
		},
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer()
	corev1.RegisterNotificationServiceServer(gs, &fakeInboxWatchServer{events: events, holdOpen: true})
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
			Kinds:     []string{"changeset.ci_approved", "changeset.approved"},
			Timeout:   5 * time.Second,
		})
	}()

	// Wait briefly for the 2 matching NDJSON lines, then cancel cleanly.
	time.Sleep(150 * time.Millisecond)
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("runWatch streaming: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(app.stdout.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 NDJSON lines, got %d:\n%s", len(lines), app.stdout.String())
	}
	if !strings.Contains(lines[0], `"n2"`) || !strings.Contains(lines[1], `"n3"`) {
		t.Fatalf("unexpected NDJSON lines: %v", lines)
	}
}

func TestAutoWatchInboxFlagValidation(t *testing.T) {
	app := newStubApp(t.TempDir())
	cases := []struct {
		name string
		in   automationWatchOptions
	}{
		{
			name: "kind without inbox",
			in:   automationWatchOptions{Kinds: []string{"changeset.approved"}},
		},
		{
			name: "once without inbox",
			in:   automationWatchOptions{Once: true},
		},
		{
			name: "inbox with run",
			in:   automationWatchOptions{Inbox: true, RunID: "arun_1"},
		},
		{
			name: "inbox with event",
			in:   automationWatchOptions{Inbox: true, EventKind: "push"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := runWatch(app, Deps{}, context.Background(), clibase.Options{}, tc.in)
			if !clibase.IsUserErrorCode(err, "invalid_args") {
				t.Fatalf("%s: got err=%v, want invalid_args", tc.name, err)
			}
		})
	}
}

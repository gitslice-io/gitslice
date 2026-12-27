package events

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/internal/runnerd"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcstatus "google.golang.org/grpc/status"
)

type fakeEventsSender struct {
	corev1.AgentService_ConnectClient
	sent chan *corev1.DaemonMessage
}

func (f *fakeEventsSender) Send(msg *corev1.DaemonMessage) error {
	f.sent <- msg
	return nil
}

func (f *fakeEventsSender) CloseSend() error { return nil }

type scriptedWatchServer struct {
	corev1.UnimplementedNotificationServiceServer

	mu       sync.Mutex
	requests []*corev1.WatchEventsRequest
	handlers []func(*corev1.WatchEventsRequest, corev1.NotificationService_WatchEventsServer) error
}

func (s *scriptedWatchServer) WatchEvents(req *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
	s.mu.Lock()
	idx := len(s.requests)
	reqCopy := &corev1.WatchEventsRequest{
		ChangesetIds:     append([]string(nil), req.GetChangesetIds()...),
		AutomationRunIds: append([]string(nil), req.GetAutomationRunIds()...),
		SliceRefs:        cloneSliceRefs(req.GetSliceRefs()),
		AccountRunners:   append([]string(nil), req.GetAccountRunners()...),
		LogRunIds:        append([]string(nil), req.GetLogRunIds()...),
		SinceCursor:      req.GetSinceCursor(),
		IncludeInbox:     req.GetIncludeInbox(),
		IncludeSnapshot:  req.GetIncludeSnapshot(),
	}
	s.requests = append(s.requests, reqCopy)
	var handler func(*corev1.WatchEventsRequest, corev1.NotificationService_WatchEventsServer) error
	if idx < len(s.handlers) {
		handler = s.handlers[idx]
	}
	s.mu.Unlock()
	if handler != nil {
		return handler(reqCopy, stream)
	}
	<-stream.Context().Done()
	return stream.Context().Err()
}

func (s *scriptedWatchServer) getRequests() []*corev1.WatchEventsRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*corev1.WatchEventsRequest, len(s.requests))
	copy(out, s.requests)
	return out
}

func startScriptedWatchGRPC(t *testing.T, srv *scriptedWatchServer) (*grpc.ClientConn, string, func()) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer()
	corev1.RegisterNotificationServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		gs.Stop()
		_ = lis.Close()
		t.Fatalf("grpc.NewClient: %v", err)
	}
	return conn, lis.Addr().String(), func() {
		_ = conn.Close()
		gs.Stop()
		_ = lis.Close()
	}
}

func TestOpenPushEventStreamForwardsAllFieldsAndCursorAcrossFailoverAndReconnect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix runner events socket is disabled on windows")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start fake direct NotificationService.WatchEvents server:
	// Call 1 sends seq:12 then drops with Unavailable.
	// Call 2 sends seq:13 then holds open until canceled.
	watchSrv := &scriptedWatchServer{
		handlers: []func(*corev1.WatchEventsRequest, corev1.NotificationService_WatchEventsServer) error{
			func(_ *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
				if err := stream.Send(&corev1.WatchEvent{
					Kind:   "issue.updated",
					Cursor: "seq:12",
					Slice:  &corev1.SliceRef{Account: "acme", Slice: "web"},
				}); err != nil {
					return err
				}
				return grpcstatus.Error(codes.Unavailable, "transient drop")
			},
			func(_ *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
				if err := stream.Send(&corev1.WatchEvent{
					Kind:    "runner.updated",
					Cursor:  "seq:13",
					Account: "acme",
				}); err != nil {
					return err
				}
				<-stream.Context().Done()
				return nil
			},
		},
	}
	conn, serverAddr, cleanupGRPC := startScriptedWatchGRPC(t, watchSrv)
	defer cleanupGRPC()

	sockDir, err := os.MkdirTemp("/tmp", "gs-stream-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "ev.sock")
	t.Setenv(runnerd.EventsSocketEnv, sockPath)

	const tok = "tok_stream_failover"
	daemonCtx, daemonCancel := context.WithCancel(context.Background())
	defer daemonCancel()
	d := runnerd.NewDaemon(daemonCtx, runnerd.HostCallbacks{
		ServerAddr: serverAddr,
		Token:      tok,
	})
	d.EventsSocket = sockPath
	d.SetDaemonID("daemon_failover")
	sender := &fakeEventsSender{sent: make(chan *corev1.DaemonMessage, 16)}
	d.SendQueue = runnerd.NewSendQueue(daemonCtx, sender, 16)
	defer func() {
		daemonCancel()
		_ = d.SendQueue.Wait()
	}()
	stopSock := d.StartLocalSocketServer(daemonCtx)
	defer stopSock()

	evCh, errCh := OpenPushEventStream(ctx, conn, nil, serverAddr, tok, t.TempDir(), false, &corev1.WatchEventsRequest{
		ChangesetIds:     []string{"cs_1"},
		AutomationRunIds: []string{"arun_1"},
		SliceRefs:        []*corev1.SliceRef{{Account: "Acme", Slice: "Web"}},
		AccountRunners:   []string{"Acme"},
		LogRunIds:        []string{"run_log_1"},
		SinceCursor:      "seq:10",
		IncludeInbox:     true,
		IncludeSnapshot:  true,
	})

	// 1. Verify runner socket received all fields in SubscribeEvents.
	select {
	case msg := <-sender.sent:
		sub := msg.GetSubscribeEvents()
		if sub == nil {
			t.Fatalf("expected SubscribeEvents, got %+v", msg)
		}
		if sub.GetSinceCursor() != "seq:10" ||
			!sub.GetIncludeInbox() ||
			len(sub.GetChangesetIds()) != 1 || sub.GetChangesetIds()[0] != "cs_1" ||
			len(sub.GetAutomationRunIds()) != 1 || sub.GetAutomationRunIds()[0] != "arun_1" ||
			len(sub.GetSliceRefs()) != 1 || sub.GetSliceRefs()[0].GetAccount() != "acme" || sub.GetSliceRefs()[0].GetSlice() != "web" ||
			len(sub.GetAccountRunners()) != 1 || sub.GetAccountRunners()[0] != "acme" ||
			len(sub.GetLogRunIds()) != 1 || sub.GetLogRunIds()[0] != "run_log_1" {
			t.Fatalf("SubscribeEvents did not preserve all fields: %+v", sub)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SubscribeEvents on runner daemon")
	}

	// 2. Deliver seq:11 over the local runner socket.
	d.HandleEventNotice(&corev1.WatchEvent{
		Kind:     "run.log",
		RunId:    "run_log_1",
		Cursor:   "seq:11",
		LogChunk: "hello\n",
	})
	select {
	case ev := <-evCh:
		if ev.GetKind() != "run.log" || ev.GetCursor() != "seq:11" || ev.GetLogChunk() != "hello\n" {
			t.Fatalf("unexpected local socket event: %+v", ev)
		}
	case err := <-errCh:
		t.Fatalf("unexpected stream error: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for seq:11 from local socket")
	}

	// 3. Stop the local daemon so the local socket drops and OpenPushEventStream
	// seamlessly fails over to direct WatchEvents carrying SinceCursor="seq:11".
	daemonCancel()

	// Expect seq:12 from direct WatchEvents #1.
	select {
	case ev := <-evCh:
		if ev.GetKind() != "issue.updated" || ev.GetCursor() != "seq:12" {
			t.Fatalf("unexpected failover event: %+v", ev)
		}
	case err := <-errCh:
		t.Fatalf("unexpected stream error on failover: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for seq:12 after local socket failover")
	}

	// Expect seq:13 from direct WatchEvents #2 (after Unavailable reconnect).
	select {
	case ev := <-evCh:
		if ev.GetKind() != "runner.updated" || ev.GetCursor() != "seq:13" {
			t.Fatalf("unexpected reconnect event: %+v", ev)
		}
	case err := <-errCh:
		t.Fatalf("unexpected stream error on reconnect: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for seq:13 after direct WatchEvents reconnect")
	}

	cancel()
	reqs := watchSrv.getRequests()
	if len(reqs) < 2 {
		t.Fatalf("expected >= 2 direct WatchEvents requests, got %d", len(reqs))
	}
	r0 := reqs[0]
	if r0.GetSinceCursor() != "seq:11" ||
		len(r0.GetSliceRefs()) != 1 || r0.GetSliceRefs()[0].GetAccount() != "Acme" || r0.GetSliceRefs()[0].GetSlice() != "Web" ||
		len(r0.GetAccountRunners()) != 1 || r0.GetAccountRunners()[0] != "Acme" ||
		len(r0.GetLogRunIds()) != 1 || r0.GetLogRunIds()[0] != "run_log_1" {
		t.Fatalf("failover WatchEvents request mismatch: %+v", r0)
	}
	r1 := reqs[1]
	if r1.GetSinceCursor() != "seq:12" || !r1.GetIncludeSnapshot() {
		t.Fatalf("reconnect WatchEvents request mismatch: since=%q snapshot=%v", r1.GetSinceCursor(), r1.GetIncludeSnapshot())
	}
}

func TestStartChangesetPushWakeupWakesOnResync(t *testing.T) {
	t.Setenv(runnerd.EventsSocketEnv, "none")
	watchSrv := &scriptedWatchServer{
		handlers: []func(*corev1.WatchEventsRequest, corev1.NotificationService_WatchEventsServer) error{
			func(_ *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
				if err := stream.Send(&corev1.WatchEvent{Kind: "resync"}); err != nil {
					return err
				}
				<-stream.Context().Done()
				return nil
			},
		},
	}
	conn, serverAddr, cleanupGRPC := startScriptedWatchGRPC(t, watchSrv)
	defer cleanupGRPC()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wake, stop := StartChangesetPushWakeup(ctx, conn, nil, serverAddr, "tok", t.TempDir(), "cs_resync")
	defer stop()

	select {
	case <-wake:
	case <-time.After(2 * time.Second):
		t.Fatal("expected StartChangesetPushWakeup to wake on resync event")
	}
}

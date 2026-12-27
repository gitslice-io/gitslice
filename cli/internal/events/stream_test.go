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
		ChangesetIds:       append([]string(nil), req.GetChangesetIds()...),
		AutomationRunIds:   append([]string(nil), req.GetAutomationRunIds()...),
		SliceRefs:          cloneSliceRefs(req.GetSliceRefs()),
		AccountRunners:     append([]string(nil), req.GetAccountRunners()...),
		AccountAutomations: append([]string(nil), req.GetAccountAutomations()...),
		LogRunIds:          append([]string(nil), req.GetLogRunIds()...),
		SinceCursor:        req.GetSinceCursor(),
		IncludeInbox:       req.GetIncludeInbox(),
		IncludeSnapshot:    req.GetIncludeSnapshot(),
	}
	if len(req.GetLogAfterSeq()) > 0 {
		reqCopy.LogAfterSeq = make(map[string]int64, len(req.GetLogAfterSeq()))
		for k, v := range req.GetLogAfterSeq() {
			reqCopy.LogAfterSeq[k] = v
		}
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

func TestOpenPushEventStreamNineConcurrentLogFollowersOverflowFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix runner events socket is disabled on windows")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Direct WatchEvents server handles the overflowing 9th follower cleanly.
	directStreamSeen := make(chan string, 4)
	watchSrv := &scriptedWatchServer{
		handlers: []func(*corev1.WatchEventsRequest, corev1.NotificationService_WatchEventsServer) error{
			func(req *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
				if len(req.GetLogRunIds()) != 1 {
					return grpcstatus.Errorf(codes.InvalidArgument, "expected 1 log run id, got %v", req.GetLogRunIds())
				}
				rid := req.GetLogRunIds()[0]
				directStreamSeen <- rid
				if err := stream.Send(&corev1.WatchEvent{
					Kind:             "run.log",
					RunId:            rid,
					LogOffset:        1,
					LogChunk:         "direct-fallback:" + rid + "\n",
					LogSourceRunId:   rid,
					LogSourceKind:    "automation",
					LogSourceAttempt: 1,
					LogStream:        "stdout",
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

	sockDir, err := os.MkdirTemp("/tmp", "gs-stream-9-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "ev.sock")
	t.Setenv(runnerd.EventsSocketEnv, sockPath)

	const tok = "tok_9_followers"
	daemonCtx, daemonCancel := context.WithCancel(context.Background())
	defer daemonCancel()
	d := runnerd.NewDaemon(daemonCtx, runnerd.HostCallbacks{
		ServerAddr: serverAddr,
		Token:      tok,
	})
	d.EventsSocket = sockPath
	d.SetDaemonID("daemon_9")
	sender := &fakeEventsSender{sent: make(chan *corev1.DaemonMessage, 64)}
	d.SendQueue = runnerd.NewSendQueue(daemonCtx, sender, 64)
	defer func() {
		daemonCancel()
		_ = d.SendQueue.Wait()
	}()
	stopSock := d.StartLocalSocketServer(daemonCtx)
	defer stopSock()

	// Drain SubscribeEvents messages continuously and verify cap <= 8 is NEVER exceeded.
	maxUpstreamLogs := 0
	var maxMu sync.Mutex
	upstreamEightReady := make(chan struct{})
	var readyOnce sync.Once
	go func() {
		for {
			select {
			case <-daemonCtx.Done():
				return
			case msg := <-sender.sent:
				if sub := msg.GetSubscribeEvents(); sub != nil {
					n := len(sub.GetLogRunIds())
					maxMu.Lock()
					if n > maxUpstreamLogs {
						maxUpstreamLogs = n
					}
					maxMu.Unlock()
					if n == runnerd.MaxEventsSocketLogRunIDs {
						readyOnce.Do(func() { close(upstreamEightReady) })
					}
				}
			}
		}
	}()

	home := t.TempDir()
	// Open first 8 followers on the shared local runner socket.
	firstEight := make([]<-chan *corev1.WatchEvent, 8)
	for i := 0; i < 8; i++ {
		rid := "arun_shared_" + string(rune('1'+i))
		evCh, _ := OpenPushEventStream(ctx, conn, nil, serverAddr, tok, home, false, &corev1.WatchEventsRequest{
			LogRunIds: []string{rid},
		})
		firstEight[i] = evCh
	}
	select {
	case <-upstreamEightReady:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first 8 log followers to attach to local runner socket")
	}

	// Open the 9th concurrent follower -> local socket rejects with capacity exceeded
	// and OpenPushEventStream transparently falls back to direct WatchEvents!
	ev9, err9 := OpenPushEventStream(ctx, conn, nil, serverAddr, tok, home, false, &corev1.WatchEventsRequest{
		LogRunIds: []string{"arun_overflow_9"},
	})

	select {
	case rid := <-directStreamSeen:
		if rid != "arun_overflow_9" {
			t.Fatalf("expected direct WatchEvents for arun_overflow_9, got %q", rid)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for 9th follower to fall back to direct WatchEvents")
	}

	select {
	case ev := <-ev9:
		if ev.GetLogChunk() != "direct-fallback:arun_overflow_9\n" || ev.GetLogStream() != "stdout" {
			t.Fatalf("unexpected 9th follower event: %+v", ev)
		}
	case err := <-err9:
		t.Fatalf("9th follower returned error: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for log chunk on 9th follower")
	}

	// All 8 shared-socket followers MUST remain healthy and receive live chunks.
	for i := 0; i < 8; i++ {
		rid := "arun_shared_" + string(rune('1'+i))
		d.HandleEventNotice(&corev1.WatchEvent{
			Kind:             "run.log",
			RunId:            rid,
			LogOffset:        1,
			LogChunk:         "shared:" + rid + "\n",
			LogSourceRunId:   rid,
			LogSourceKind:    "automation",
			LogSourceAttempt: 1,
			LogStream:        "stderr",
		})
		select {
		case ev := <-firstEight[i]:
			if ev.GetLogChunk() != "shared:"+rid+"\n" || ev.GetLogStream() != "stderr" {
				t.Fatalf("shared follower %d got unexpected event: %+v", i+1, ev)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("shared follower %d stopped receiving events after 9th overflow", i+1)
		}
	}

	maxMu.Lock()
	gotMax := maxUpstreamLogs
	maxMu.Unlock()
	if gotMax > runnerd.MaxEventsSocketLogRunIDs {
		t.Fatalf("upstream SubscribeEvents exceeded %d log_run_ids: max=%d", runnerd.MaxEventsSocketLogRunIDs, gotMax)
	}
	if reqs := watchSrv.getRequests(); len(reqs) != 1 || reqs[0].GetLogRunIds()[0] != "arun_overflow_9" {
		t.Fatalf("expected exactly 1 direct WatchEvents fallback for arun_overflow_9, got %+v", reqs)
	}
}

func TestOpenPushEventStreamLogAfterSeqResumeAndAttemptReset(t *testing.T) {
	t.Setenv(runnerd.EventsSocketEnv, "none")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Call 1: streams check attempt 1 up to seq 50, then drops with Unavailable.
	// Call 2: expects log_after_seq["arun_retry"]=50, streams check attempt 2 (seq 3), then drops with Unavailable.
	// Call 3: expects log_after_seq["arun_retry"]=3 (reset on attempt change!), streams seq 4.
	watchSrv := &scriptedWatchServer{
		handlers: []func(*corev1.WatchEventsRequest, corev1.NotificationService_WatchEventsServer) error{
			func(_ *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
				if err := stream.Send(&corev1.WatchEvent{
					Kind:             "run.log",
					RunId:            "arun_retry",
					LogOffset:        50,
					LogChunk:         "attempt 1 line 50\n",
					LogSourceRunId:   "run_chk_1",
					LogSourceKind:    "check",
					LogSourceAttempt: 1,
					LogStream:        "stdout",
				}); err != nil {
					return err
				}
				return grpcstatus.Error(codes.Unavailable, "drop after attempt 1")
			},
			func(_ *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
				if err := stream.Send(&corev1.WatchEvent{
					Kind:             "run.log",
					RunId:            "arun_retry",
					LogOffset:        3,
					LogChunk:         "attempt 2 line 3\n",
					LogSourceRunId:   "run_chk_2",
					LogSourceKind:    "check",
					LogSourceAttempt: 2,
					LogStream:        "stderr",
				}); err != nil {
					return err
				}
				return grpcstatus.Error(codes.Unavailable, "drop after attempt 2")
			},
			func(_ *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
				if err := stream.Send(&corev1.WatchEvent{
					Kind:             "run.log",
					RunId:            "arun_retry",
					LogOffset:        4,
					LogChunk:         "attempt 2 line 4\n",
					LogSourceRunId:   "run_chk_2",
					LogSourceKind:    "check",
					LogSourceAttempt: 2,
					LogStream:        "stdout",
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

	evCh, errCh := OpenPushEventStream(ctx, conn, nil, serverAddr, "tok", t.TempDir(), true, &corev1.WatchEventsRequest{
		AutomationRunIds:   []string{"arun_retry"},
		LogRunIds:          []string{"arun_retry"},
		LogAfterSeq:        map[string]int64{"arun_retry": 10},
		AccountAutomations: []string{"acme"},
	})

	for _, want := range []string{"attempt 1 line 50\n", "attempt 2 line 3\n", "attempt 2 line 4\n"} {
		select {
		case ev := <-evCh:
			if ev.GetLogChunk() != want {
				t.Fatalf("got chunk %q, want %q", ev.GetLogChunk(), want)
			}
		case err := <-errCh:
			t.Fatalf("unexpected error: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %q", want)
		}
	}
	cancel()

	reqs := watchSrv.getRequests()
	if len(reqs) < 3 {
		t.Fatalf("expected >= 3 WatchEvents requests, got %d", len(reqs))
	}
	if reqs[0].GetLogAfterSeq()["arun_retry"] != 10 {
		t.Fatalf("req[0] log_after_seq = %+v, want 10", reqs[0].GetLogAfterSeq())
	}
	if len(reqs[0].GetAccountAutomations()) != 1 || reqs[0].GetAccountAutomations()[0] != "acme" {
		t.Fatalf("req[0] account_automations = %+v, want [acme]", reqs[0].GetAccountAutomations())
	}
	if reqs[1].GetLogAfterSeq()["arun_retry"] != 50 {
		t.Fatalf("req[1] log_after_seq = %+v, want 50", reqs[1].GetLogAfterSeq())
	}
	if reqs[2].GetLogAfterSeq()["arun_retry"] != 3 {
		t.Fatalf("req[2] log_after_seq = %+v, want 3 (reset on attempt change)", reqs[2].GetLogAfterSeq())
	}
}

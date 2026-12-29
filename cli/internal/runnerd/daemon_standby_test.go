package runnerd

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/net/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcstatus "google.golang.org/grpc/status"
)

func standbyDaemon(poll func(context.Context) (*corev1.StandbyPollResponse, error)) (*Daemon, *SafeBuffer) {
	var stderr SafeBuffer
	return &Daemon{
		Host:          HostCallbacks{Stderr: &stderr},
		checkRuns:     map[string]activeRunEntry{},
		DetachAfter:   20 * time.Millisecond,
		StandbyPollFn: poll,
	}, &stderr
}

func TestStandbyPollsUntilChecksAreQueued(t *testing.T) {
	t.Setenv("GITSLICE_RUNNER_POLL_INTERVAL", "10ms")
	var polls atomic.Int32
	d, stderr := standbyDaemon(func(context.Context) (*corev1.StandbyPollResponse, error) {
		n := polls.Add(1)
		return &corev1.StandbyPollResponse{RunnerId: "agent_1", Pending: n >= 4, PollAfterMs: 30000}, nil
	})
	start := time.Now()
	if err := d.Standby(context.Background()); err != nil {
		t.Fatalf("standby = %v, want nil once checks are queued", err)
	}
	if polls.Load() != 4 {
		t.Fatalf("polled %d times, want 4", polls.Load())
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("took %s; the override should beat the server's 30s hint", took)
	}
	if got := stderr.String(); got == "" {
		t.Fatal("standby said nothing about detaching")
	}
}

func TestStandbyStopsWhenTheDaemonStops(t *testing.T) {
	d, _ := standbyDaemon(func(context.Context) (*corev1.StandbyPollResponse, error) {
		return &corev1.StandbyPollResponse{PollAfterMs: 60000}, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := d.Standby(ctx); err == nil {
		t.Fatal("standby returned nil after its context ended")
	}
}

func TestDaemonStaysConnectedToAServerWithoutStandby(t *testing.T) {
	for _, code := range []codes.Code{codes.Unimplemented, codes.FailedPrecondition} {
		d, _ := standbyDaemon(func(context.Context) (*corev1.StandbyPollResponse, error) {
			return nil, grpcstatus.Error(code, "no")
		})
		if got := d.TryDetach(context.Background()); got != DetachUnsupported {
			t.Fatalf("%s: tryDetach = %v, want unsupported", code, got)
		}
		if !d.StandbyUnsupported.Load() || d.Detaching.Load() {
			t.Fatalf("%s: the daemon must remember the server cannot, and not start detaching", code)
		}
	}
}

func TestDaemonDoesNotDetachWhileBusyOrWhenWorkIsQueued(t *testing.T) {
	var polls atomic.Int32
	d, _ := standbyDaemon(func(context.Context) (*corev1.StandbyPollResponse, error) {
		polls.Add(1)
		return &corev1.StandbyPollResponse{Pending: true}, nil
	})
	d.checkRuns["run_1"] = activeRunEntry{epoch: 1, cancel: func() {}}
	if d.ChecksIdle() {
		t.Fatal("a daemon with a running check is idle")
	}
	delete(d.checkRuns, "run_1")
	d.checkRunOutboxes = map[string]*CheckRunOutbox{"run_1": {}}
	if d.ChecksIdle() {
		t.Fatal("a daemon with unacknowledged check updates is idle")
	}
	delete(d.checkRunOutboxes, "run_1")
	if !d.ChecksIdle() {
		t.Fatal("a daemon with nothing to do is not idle")
	}
	if got := d.TryDetach(context.Background()); got != DetachLater || d.Detaching.Load() {
		t.Fatalf("tryDetach with work queued = %v, want to wait", got)
	}
}

func TestDetachAfterFlagAndEnv(t *testing.T) {
	cases := []struct {
		name      string
		detachSet bool
		detach    time.Duration
		env       string
		want      time.Duration
		wantErr   bool
	}{
		{"default", false, 0, "", DefaultDetachAfter, false},
		{"env", false, 0, "45s", 45 * time.Second, false},
		{"env 0 stays connected", false, 0, "0", 0, false},
		{"flag beats env", true, time.Minute, "5m", time.Minute, false},
		{"flag 0 stays connected", true, 0, "", 0, false},
		{"negative", true, -time.Second, "", 0, true},
		{"bad env", false, 0, "soon", 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("GITSLICE_RUNNER_DETACH_AFTER", c.env)
			got, err := DetachAfterFor(c.detachSet, c.detach)
			if (err != nil) != c.wantErr || (err == nil && got != c.want) {
				t.Fatalf("DetachAfterFor = %v, %v; want %v (error %v)", got, err, c.want, c.wantErr)
			}
		})
	}
}

func TestStandbyRetriesAFailedPollInsteadOfConnecting(t *testing.T) {
	t.Setenv("GITSLICE_RUNNER_POLL_INTERVAL", "10ms")
	var polls atomic.Int32
	d, stderr := standbyDaemon(func(context.Context) (*corev1.StandbyPollResponse, error) {
		switch n := polls.Add(1); {
		case n <= 3:
			return nil, grpcstatus.Error(codes.DeadlineExceeded, "context deadline exceeded")
		case n == 4:
			return &corev1.StandbyPollResponse{PollAfterMs: 30000}, nil
		default:
			return &corev1.StandbyPollResponse{Pending: true}, nil
		}
	})
	if err := d.Standby(context.Background()); err != nil {
		t.Fatalf("standby = %v, want nil once checks are queued", err)
	}
	if polls.Load() != 5 {
		t.Fatalf("polled %d times, want 5: three failures and an empty poll are not a reason to connect", polls.Load())
	}
	out := stderr.String()
	if !bytes.Contains([]byte(out), []byte("standby poll failed")) || !bytes.Contains([]byte(out), []byte("trying again")) {
		t.Fatalf("standby did not say it would retry:\n%s", out)
	}
	if bytes.Contains([]byte(out), []byte("reconnecting")) {
		t.Fatalf("a failed poll was treated as a reason to connect:\n%s", out)
	}
	if !bytes.Contains([]byte(out), []byte("a workflow run is queued: connecting")) {
		t.Fatalf("standby did not say why it connected:\n%s", out)
	}
}

func TestStandbyRetryWaitBacksOffToTheCap(t *testing.T) {
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute, 5 * time.Minute}
	for i, w := range want {
		if got := StandbyRetryWait(i + 1); got != w {
			t.Fatalf("StandbyRetryWait(%d) = %s, want %s", i+1, got, w)
		}
	}
	if StandbyRetryWait(0) != 30*time.Second || StandbyRetryWait(1000) != 5*time.Minute {
		t.Fatal("StandbyRetryWait is out of range at its ends")
	}
}

type fakeDoorbell struct {
	srv    *httptest.Server
	token  atomic.Value
	ring   chan struct{}
	drop   chan struct{}
	opened atomic.Int32
}

func newFakeDoorbell(t *testing.T) *fakeDoorbell {
	t.Helper()
	b := &fakeDoorbell{ring: make(chan struct{}, 1), drop: make(chan struct{}, 1)}
	ws := websocket.Server{
		Handshake: func(*websocket.Config, *http.Request) error { return nil },
		Handler: func(conn *websocket.Conn) {
			b.token.Store(conn.Request().Header.Get("Authorization"))
			b.opened.Add(1)
			go func() {
				for {
					var msg string
					if websocket.Message.Receive(conn, &msg) != nil {
						return
					}
					if msg == "ping" {
						_ = websocket.Message.Send(conn, "pong")
					}
				}
			}()
			select {
			case <-b.ring:
				_ = websocket.Message.Send(conn, "wake")
				time.Sleep(100 * time.Millisecond)
			case <-b.drop:
			}
			conn.Close()
		},
	}
	b.srv = httptest.NewServer(ws)
	t.Cleanup(b.srv.Close)
	return b
}

func (b *fakeDoorbell) waitURL() string {
	return "ws" + strings.TrimPrefix(b.srv.URL, "http") + "/wait"
}

func TestStandbyPollsWhenTheDoorbellRings(t *testing.T) {
	t.Setenv("GITSLICE_RUNNER_POLL_INTERVAL", "")
	bell := newFakeDoorbell(t)
	var polls atomic.Int32
	var d *Daemon
	var sawOpen []bool
	d, stderr := standbyDaemon(func(context.Context) (*corev1.StandbyPollResponse, error) {
		n := polls.Add(1)
		sawOpen = append(sawOpen, d.DoorbellOpen.Load())
		// Poll 1: DoorbellOpen=false (opens doorbell)
		// Poll 2: DoorbellOpen=true (confirms doorbell open to arm standby_until)
		// Poll 3: triggered by doorbell ring -> Pending=true
		return &corev1.StandbyPollResponse{
			RunnerId:          "agent_1",
			Pending:           n >= 3,
			PollAfterMs:       60_000,
			DoorbellUrl:       bell.waitURL(),
			DoorbellToken:     "gsdb1.agent_1.9.x",
			SafetyPollAfterMs: 20 * 60_000,
		}, nil
	})
	d.Host.ServerAddr = "127.0.0.1:50051"
	go func() {
		for polls.Load() < 2 {
			time.Sleep(10 * time.Millisecond)
		}
		bell.ring <- struct{}{}
	}()
	start := time.Now()
	if err := d.Standby(context.Background()); err != nil {
		t.Fatalf("standby = %v", err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("took %s; the ring should have woken it", took)
	}
	if polls.Load() != 3 {
		t.Fatalf("polled %d times, want 3 (initial + doorbell-open confirm + wake)", polls.Load())
	}
	if len(sawOpen) != 3 || sawOpen[0] || !sawOpen[1] || !sawOpen[2] {
		t.Fatalf("DoorbellOpen sequence = %v, want [false true true]", sawOpen)
	}
	if got, _ := bell.token.Load().(string); got != "Bearer gsdb1.agent_1.9.x" {
		t.Fatalf("the doorbell saw %q", got)
	}
	if !strings.Contains(stderr.String(), "doorbell rang") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestStandbyPollsWhenTheDoorbellDrops(t *testing.T) {
	t.Setenv("GITSLICE_RUNNER_POLL_INTERVAL", "")
	bell := newFakeDoorbell(t)
	var polls atomic.Int32
	d, _ := standbyDaemon(func(context.Context) (*corev1.StandbyPollResponse, error) {
		n := polls.Add(1)
		// Poll 1: initial, Poll 2: confirm DoorbellOpen=true, Poll 3: ring, Poll 4: drop.
		return &corev1.StandbyPollResponse{
			Pending:           n >= 4,
			PollAfterMs:       60_000,
			DoorbellUrl:       bell.waitURL(),
			DoorbellToken:     "t",
			SafetyPollAfterMs: 20 * 60_000,
		}, nil
	})
	d.Host.ServerAddr = "127.0.0.1:50051"
	go func() {
		for polls.Load() < 2 {
			time.Sleep(10 * time.Millisecond)
		}
		bell.ring <- struct{}{}
		for bell.opened.Load() < 2 {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(100 * time.Millisecond)
		bell.drop <- struct{}{}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := d.Standby(ctx); err != nil {
		t.Fatalf("standby = %v; a drop should have made it poll", err)
	}
}

func TestStandbyWaitsForInitialDoorbellReadyBeforeChoosingPollInterval(t *testing.T) {
	wsDone := make(chan struct{})
	srv := httptest.NewServer(websocket.Handler(func(conn *websocket.Conn) {
		<-wsDone
		_ = conn.Close()
	}))
	defer srv.Close()
	defer close(wsDone)

	wsURL := "ws://" + strings.TrimPrefix(srv.URL, "http://")

	var polls atomic.Int32
	var d *Daemon
	var openOnPoll [4]atomic.Bool
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	d, _ = standbyDaemon(func(context.Context) (*corev1.StandbyPollResponse, error) {
		n := polls.Add(1)
		if int(n) <= len(openOnPoll) {
			openOnPoll[n-1].Store(d.DoorbellOpen.Load())
		}
		if n >= 3 {
			return &corev1.StandbyPollResponse{Pending: true}, nil
		}
		// Even against an older server that returns SafetyPollAfterMs on the
		// first DoorbellOpen=false poll, the daemon must send a confirming
		// DoorbellOpen=true poll before sleeping for SafetyPollAfterMs so the
		// server arms standby_until and never marks the daemon offline.
		return &corev1.StandbyPollResponse{
			RunnerId:          "agent_race_test",
			PollAfterMs:       80,
			SafetyPollAfterMs: 3600000,
			DoorbellUrl:       wsURL,
			DoorbellToken:     "tok_test",
		}, nil
	})
	d.Host.ServerAddr = "127.0.0.1:50051"

	errCh := make(chan error, 1)
	go func() {
		errCh <- d.Standby(ctx)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for polls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := polls.Load(); got < 2 {
		cancel()
		<-errCh
		t.Fatalf("standby polled %d times within 2s, want 2 (initial + DoorbellOpen=true confirmation)", got)
	}
	// After the 2nd poll confirms DoorbellOpen=true, standby must sleep for
	// SafetyPollAfterMs (1h) rather than PollAfterMs (80ms).
	time.Sleep(200 * time.Millisecond)
	if got := polls.Load(); got != 2 {
		cancel()
		<-errCh
		t.Fatalf("standby polled %d times after doorbell confirmation, want 2 (safety-poll sleep)", got)
	}
	if openOnPoll[0].Load() || !openOnPoll[1].Load() {
		cancel()
		<-errCh
		t.Fatalf("DoorbellOpen on polls 1..2 = [%v %v], want [false true]", openOnPoll[0].Load(), openOnPoll[1].Load())
	}
	if !d.DoorbellOpen.Load() {
		cancel()
		<-errCh
		t.Fatal("expected d.DoorbellOpen to be true after doorbell handshake")
	}
	cancel()
	<-errCh
}

func TestStandbyConfirmationPollCatchesCheckQueuedDuringDoorbellDial(t *testing.T) {
	wsDone := make(chan struct{})
	srv := httptest.NewServer(websocket.Handler(func(conn *websocket.Conn) {
		<-wsDone
		_ = conn.Close()
	}))
	defer srv.Close()
	defer close(wsDone)

	wsURL := "ws://" + strings.TrimPrefix(srv.URL, "http://")

	var polls atomic.Int32
	var d *Daemon
	d, _ = standbyDaemon(func(context.Context) (*corev1.StandbyPollResponse, error) {
		n := polls.Add(1)
		if n == 1 {
			return &corev1.StandbyPollResponse{
				RunnerId:      "agent_race_queued",
				PollAfterMs:   30_000,
				DoorbellUrl:   wsURL,
				DoorbellToken: "tok_test",
			}, nil
		}
		if !d.DoorbellOpen.Load() {
			t.Errorf("confirming poll %d had DoorbellOpen=false, want true", n)
		}
		return &corev1.StandbyPollResponse{
			RunnerId:          "agent_race_queued",
			Pending:           true,
			SafetyPollAfterMs: 3600000,
		}, nil
	})
	d.Host.ServerAddr = "127.0.0.1:50051"

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d.Standby(ctx); err != nil {
		t.Fatalf("Standby = %v, want nil (confirming poll should catch queued work immediately)", err)
	}
	if got := polls.Load(); got != 2 {
		t.Fatalf("polled %d times, want 2", got)
	}
}

func TestExternalBusyBlocksChecksIdleAndDetach(t *testing.T) {
	busy := true
	d, _ := standbyDaemon(func(context.Context) (*corev1.StandbyPollResponse, error) {
		return &corev1.StandbyPollResponse{RunnerId: "agent_busy", Pending: false}, nil
	})
	d.ExternalBusy = func() bool { return busy }

	if d.ChecksIdle() {
		t.Fatal("ChecksIdle() = true while ExternalBusy() is true, want false")
	}
	if res := d.TryDetach(context.Background()); res != DetachLater {
		t.Fatalf("TryDetach() = %v while ExternalBusy() is true, want DetachLater", res)
	}
	busy = false
	if !d.ChecksIdle() {
		t.Fatal("ChecksIdle() = false after ExternalBusy() became false, want true")
	}
}

type fakeRunnerConnectServer struct {
	corev1.UnimplementedRunnerServiceServer
}

func (s *fakeRunnerConnectServer) Connect(stream corev1.RunnerService_ConnectServer) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	if err := stream.Send(&corev1.ServerMessage{
		Payload: &corev1.ServerMessage_Registered{
			Registered: &corev1.RunnerRegistered{RunnerId: "daemon_reconnect_1"},
		},
	}); err != nil {
		return err
	}
	<-stream.Context().Done()
	return stream.Context().Err()
}

func TestServeConnectionNotifiesStandbyChangeWhenConnected(t *testing.T) {
	// Avoid shelling out to host docker/podman info during RegisterDaemon so
	// the test is deterministic and fast across CI runners.
	t.Setenv("PATH", t.TempDir())

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer()
	corev1.RegisterRunnerServiceServer(gs, &fakeRunnerConnectServer{})
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var d *Daemon
	notifiedConnected := make(chan bool, 1)
	d = NewDaemon(ctx, HostCallbacks{
		ServerAddr: lis.Addr().String(),
		DialStream: func(ctx context.Context, addr string) (*grpc.ClientConn, error) {
			return grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		},
		AuthContext: func(ctx context.Context) context.Context { return ctx },
	})
	d.Quiet = true
	d.OnStandbyChange = func() {
		select {
		case notifiedConnected <- d.Connected():
		default:
		}
		cancel()
	}

	// Simulate reconnect after standby (reportOnline=false): OnStandbyChange
	// must still fire once d.Connected() is true so runPollLoop wakes immediately.
	serveErr := d.ServeConnection(ctx, "runner", AutomationRuntimeName, false)

	select {
	case connected := <-notifiedConnected:
		if !connected {
			t.Fatal("OnStandbyChange fired while d.Connected() == false, want true")
		}
	default:
		t.Fatalf("OnStandbyChange did not fire on reconnect ServeConnection (err=%v)", serveErr)
	}
}

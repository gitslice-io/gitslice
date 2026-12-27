package runnerd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

type fakeDaemonMessageSender struct {
	corev1.AgentService_ConnectClient
	sent chan *corev1.DaemonMessage
}

func (f *fakeDaemonMessageSender) Send(msg *corev1.DaemonMessage) error {
	f.sent <- msg
	return nil
}

func (f *fakeDaemonMessageSender) CloseSend() error { return nil }

func TestEventsSocketFanOutAndIdentityIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket fan-out is disabled on windows")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sockDir, err := os.MkdirTemp("/tmp", "gs-ev-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "ev.sock")
	d := NewDaemon(ctx, HostCallbacks{
		ServerAddr: "api.gitslice.io:443",
		Token:      "tok_alice_secret",
	})
	d.EventsSocket = sockPath
	d.SetDaemonID("daemon_1")

	sender := &fakeDaemonMessageSender{sent: make(chan *corev1.DaemonMessage, 16)}
	d.SendQueue = NewSendQueue(ctx, sender, 16)
	defer func() {
		cancel()
		_ = d.SendQueue.Wait()
	}()

	stop := d.startEventsSocketServer(ctx)
	defer stop()

	// 1. Different server or different auth token must be rejected cleanly.
	if _, _, err := DialEventsSocket(ctx, sockPath, "other.example.com:443", "tok_alice_secret", LocalEventSubscribeRequest{
		ChangesetIDs: []string{"cs_1"},
	}); err == nil {
		t.Fatal("expected server_mismatch rejection")
	}
	if _, _, err := DialEventsSocket(ctx, sockPath, "api.gitslice.io:443", "tok_bob_other", LocalEventSubscribeRequest{
		ChangesetIDs: []string{"cs_1"},
	}); err == nil {
		t.Fatal("expected identity_mismatch rejection")
	}

	// 2. Matching server + token subscribes and updates Connect SubscribeEvents.
	events, closeSub, err := DialEventsSocket(ctx, sockPath, "api.gitslice.io:443", "tok_alice_secret", LocalEventSubscribeRequest{
		ChangesetIDs: []string{"cs_1"},
	})
	if err != nil {
		t.Fatalf("DialEventsSocket: %v", err)
	}
	if !d.HasEventSubscribers() || d.ChecksIdle() {
		t.Fatal("expected daemon with active event subscriber to report HasEventSubscribers=true and ChecksIdle=false")
	}

	select {
	case msg := <-sender.sent:
		sub := msg.GetSubscribeEvents()
		if sub == nil || len(sub.GetChangesetIds()) != 1 || sub.GetChangesetIds()[0] != "cs_1" {
			t.Fatalf("unexpected SubscribeEvents message: %+v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SubscribeEvents over Connect")
	}

	// 3. Matching EventNotice is forwarded; unrelated changeset event is filtered out.
	d.HandleEventNotice(&corev1.WatchEvent{Kind: "check.updated", ChangesetId: "cs_other", RunId: "run_other"})
	d.HandleEventNotice(&corev1.WatchEvent{
		Kind:        "check.updated",
		ChangesetId: "cs_1",
		RunId:       "run_1",
		CheckRun:    &corev1.CheckRun{Id: "run_1", CheckName: "app/test", Status: "passed"},
	})

	select {
	case ev := <-events:
		if ev.GetChangesetId() != "cs_1" || ev.GetCheckRun().GetStatus() != "passed" {
			t.Fatalf("unexpected event forwarded: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for forwarded event")
	}

	// 4. Closing subscriber unsubscribes on the Connect stream and restores ChecksIdle.
	closeSub()
	select {
	case msg := <-sender.sent:
		sub := msg.GetSubscribeEvents()
		if sub == nil || len(sub.GetChangesetIds()) != 0 || sub.GetIncludeInbox() {
			t.Fatalf("expected empty SubscribeEvents on disconnect, got %+v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for unsubscribe message")
	}
	if d.HasEventSubscribers() {
		t.Fatal("expected HasEventSubscribers=false after client disconnect")
	}
}

func TestStreamEndedCleanlyReconnectsOnUnsolicitedEOF(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	if streamEndedCleanly(ctx, context.Canceled) {
		t.Fatal("expected streamEndedCleanly=false while ctx is active")
	}
	if streamEndedCleanly(ctx, io.EOF) {
		t.Fatal("expected unsolicited io.EOF to trigger reconnect, not clean exit")
	}
	cancel()
	if !streamEndedCleanly(ctx, io.EOF) {
		t.Fatal("expected canceled ctx + io.EOF to end cleanly")
	}
}

func TestEventsSocketDisconnectsLocalSubscribersOnUpstreamDrop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket fan-out is disabled on windows")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sockDir, err := os.MkdirTemp("/tmp", "gs-ev-drop-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "ev.sock")

	d := NewDaemon(ctx, HostCallbacks{
		ServerAddr: "api.gitslice.io:443",
		Token:      "tok_drop_test",
	})
	d.EventsSocket = sockPath
	d.SetDaemonID("daemon_drop")
	sender := &fakeDaemonMessageSender{sent: make(chan *corev1.DaemonMessage, 8)}
	d.SendQueue = NewSendQueue(ctx, sender, 8)
	defer func() {
		cancel()
		_ = d.SendQueue.Wait()
	}()
	stop := d.startEventsSocketServer(ctx)
	defer stop()

	events, closeSub, err := DialEventsSocket(ctx, sockPath, "api.gitslice.io:443", "tok_drop_test", LocalEventSubscribeRequest{
		ChangesetIDs:    []string{"cs_drop"},
		IncludeSnapshot: true,
	})
	if err != nil {
		t.Fatalf("DialEventsSocket: %v", err)
	}
	defer closeSub()
	<-sender.sent // consume initial SubscribeEvents

	// Simulate upstream RunnerService.Connect drop -> local channel must close immediately.
	d.eventRelay.disconnectAll()
	select {
	case _, ok := <-events:
		if ok {
			t.Fatal("expected closed events channel on upstream drop")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("local subscriber hung after upstream Connect drop")
	}
}

func TestDialEventsSocketPreservesImmediateEventsAfterHandshake(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket fan-out is disabled on windows")
	}
	sockDir, err := os.MkdirTemp("/tmp", "gs-ev-pipe-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "ev.sock")

	lis, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer lis.Close()

	ev1 := &corev1.WatchEvent{
		Kind:        "check.updated",
		ChangesetId: "cs_immediate",
		RunId:       "run_1",
		Cursor:      "seq:101",
		CheckRun:    &corev1.CheckRun{Id: "run_1", CheckName: "unit", Status: "running"},
	}
	ev2 := &corev1.WatchEvent{
		Kind:   "snapshot",
		Cursor: "seq:102",
	}
	hsRaw, err := json.Marshal(LocalEventHandshakeResponse{OK: true, DaemonID: "daemon_pipe"})
	if err != nil {
		t.Fatalf("marshal handshake: %v", err)
	}
	ev1Raw, err := protojson.Marshal(ev1)
	if err != nil {
		t.Fatalf("marshal ev1: %v", err)
	}
	ev2Raw, err := protojson.Marshal(ev2)
	if err != nil {
		t.Fatalf("marshal ev2: %v", err)
	}

	// Write handshake AND both WatchEvent frames in a SINGLE Write() syscall to
	// guarantee they arrive in the same kernel read buffer (reproducing the old
	// double-bufio.NewReader data-loss bug).
	combined := append(append(hsRaw, '\n'), append(ev1Raw, '\n')...)
	combined = append(combined, append(ev2Raw, '\n')...)

	serverDone := make(chan error, 1)
	go func() {
		conn, aerr := lis.Accept()
		if aerr != nil {
			serverDone <- aerr
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		if _, rerr := readBoundedLine(r, eventsSocketMaxHandshake); rerr != nil {
			serverDone <- rerr
			return
		}
		if _, werr := conn.Write(combined); werr != nil {
			serverDone <- werr
			return
		}
		serverDone <- nil
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, closeSub, err := DialEventsSocket(ctx, sockPath, "api.gitslice.io:443", "tok_pipe", LocalEventSubscribeRequest{
		ChangesetIDs:    []string{"cs_immediate"},
		IncludeSnapshot: true,
	})
	if err != nil {
		t.Fatalf("DialEventsSocket: %v", err)
	}
	defer closeSub()

	var got []*corev1.WatchEvent
	for i := 0; i < 2; i++ {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("events channel closed early after %d events", len(got))
			}
			got = append(got, ev)
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for immediate event %d (got %d)", i+1, len(got))
		}
	}
	if err := <-serverDone; err != nil {
		t.Fatalf("server error: %v", err)
	}
	if got[0].GetKind() != "check.updated" || got[0].GetCursor() != "seq:101" || got[0].GetRunId() != "run_1" {
		t.Fatalf("first event mismatch: %+v", got[0])
	}
	if got[1].GetKind() != "snapshot" || got[1].GetCursor() != "seq:102" {
		t.Fatalf("second event mismatch: %+v", got[1])
	}

	// Also verify readBoundedLine enforces maxBytes and preserves trailing bytes.
	r := bufio.NewReader(strings.NewReader("first-line\nsecond-line\n"))
	l1, err := readBoundedLine(r, 32)
	if err != nil || string(l1) != "first-line\n" {
		t.Fatalf("readBoundedLine l1 = %q, %v", string(l1), err)
	}
	l2, err := readBoundedLine(r, 32)
	if err != nil || string(l2) != "second-line\n" {
		t.Fatalf("readBoundedLine l2 = %q, %v", string(l2), err)
	}
	rBig := bufio.NewReader(strings.NewReader(strings.Repeat("x", 100) + "\n"))
	if _, err := readBoundedLine(rBig, 16); !errors.Is(err, errEventsSocketLineTooLong) {
		t.Fatalf("expected errEventsSocketLineTooLong, got %v", err)
	}
}

func TestEventsSocketFullParityAndMatching(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket fan-out is disabled on windows")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sockDir, err := os.MkdirTemp("/tmp", "gs-ev-parity-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "ev.sock")

	d := NewDaemon(ctx, HostCallbacks{
		ServerAddr: "api.gitslice.io:443",
		Token:      "tok_parity",
	})
	d.EventsSocket = sockPath
	d.SetDaemonID("daemon_parity")
	sender := &fakeDaemonMessageSender{sent: make(chan *corev1.DaemonMessage, 32)}
	d.SendQueue = NewSendQueue(ctx, sender, 32)
	defer func() {
		cancel()
		_ = d.SendQueue.Wait()
	}()
	stop := d.startEventsSocketServer(ctx)
	defer stop()

	// Subscribe using ONLY new target types (SliceRefs, AccountRunners, LogRunIDs, SinceCursor).
	evSlice, closeSlice, err := DialEventsSocket(ctx, sockPath, "api.gitslice.io:443", "tok_parity", LocalEventSubscribeRequest{
		SliceRefs:      []LocalSliceRef{{Account: "Acme", Slice: "Web"}, {Account: "acme", Slice: "api"}},
		AccountRunners: []string{"Acme"},
		LogRunIDs:      []string{"run_log_1"},
		SinceCursor:    "seq:7",
	})
	if err != nil {
		t.Fatalf("DialEventsSocket(slice/runner/log): %v", err)
	}
	defer closeSlice()

	msg := <-sender.sent
	sub := msg.GetSubscribeEvents()
	if sub == nil {
		t.Fatalf("expected SubscribeEvents, got %+v", msg)
	}
	if sub.GetSinceCursor() != "seq:7" ||
		len(sub.GetSliceRefs()) != 2 ||
		sub.GetSliceRefs()[0].GetAccount() != "acme" || sub.GetSliceRefs()[0].GetSlice() != "api" ||
		sub.GetSliceRefs()[1].GetAccount() != "acme" || sub.GetSliceRefs()[1].GetSlice() != "web" ||
		len(sub.GetAccountRunners()) != 1 || sub.GetAccountRunners()[0] != "acme" ||
		len(sub.GetLogRunIds()) != 1 || sub.GetLogRunIds()[0] != "run_log_1" {
		t.Fatalf("unexpected aggregated SubscribeEvents: %+v", sub)
	}

	// Second subscriber watching inbox + automation parent run + snapshot.
	evInbox, closeInbox, err := DialEventsSocket(ctx, sockPath, "api.gitslice.io:443", "tok_parity", LocalEventSubscribeRequest{
		AutomationRunIDs: []string{"arun_parent"},
		IncludeInbox:     true,
		IncludeSnapshot:  true,
	})
	if err != nil {
		t.Fatalf("DialEventsSocket(inbox): %v", err)
	}
	defer closeInbox()
	<-sender.sent

	// Push one event of every supported kind (plus non-matching noise).
	d.HandleEventNotice(&corev1.WatchEvent{Kind: "runner.updated", Account: "OTHER"})
	d.HandleEventNotice(&corev1.WatchEvent{Kind: "runner.updated", Account: "ACME", EntityId: "d1"})
	d.HandleEventNotice(&corev1.WatchEvent{Kind: "run.log", EntityId: "run_log_1", LogChunk: "chunk1"})
	d.HandleEventNotice(&corev1.WatchEvent{Kind: "issue.updated", Slice: &corev1.SliceRef{Account: "ACME", Slice: "WEB"}, EntityId: "iss_1"})
	d.HandleEventNotice(&corev1.WatchEvent{Kind: "release.updated", Slice: &corev1.SliceRef{Account: "acme", Slice: "api"}, EntityId: "rel_1"})
	d.HandleEventNotice(&corev1.WatchEvent{Kind: "mirror.updated", Slice: &corev1.SliceRef{Account: "acme", Slice: "web"}, EntityId: "mir_1"})
	d.HandleEventNotice(&corev1.WatchEvent{Kind: "slice.updated", Slice: &corev1.SliceRef{Account: "acme", Slice: "web"}})
	d.HandleEventNotice(&corev1.WatchEvent{Kind: "review.updated", Slice: &corev1.SliceRef{Account: "acme", Slice: "web"}, ChangesetId: "cs_99"})
	d.HandleEventNotice(&corev1.WatchEvent{Kind: "notification.updated", Notification: &corev1.Notification{Id: "n_read"}})
	d.HandleEventNotice(&corev1.WatchEvent{Kind: "automation.updated", RunId: "arun_child", AutomationRun: &corev1.AutomationRun{Id: "arun_child", ParentRunId: "arun_parent"}})
	d.HandleEventNotice(&corev1.WatchEvent{Kind: "snapshot"})
	d.HandleEventNotice(&corev1.WatchEvent{Kind: "snapshot"}) // duplicate snapshot must be suppressed
	d.HandleEventNotice(&corev1.WatchEvent{Kind: "resync"})

	wantSliceKinds := []string{
		"runner.updated",
		"run.log",
		"issue.updated",
		"release.updated",
		"mirror.updated",
		"slice.updated",
		"review.updated",
		"resync",
	}
	for _, want := range wantSliceKinds {
		select {
		case ev := <-evSlice:
			if ev.GetKind() != want {
				t.Fatalf("evSlice got kind=%q, want %q", ev.GetKind(), want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %q on evSlice", want)
		}
	}

	wantInboxKinds := []string{
		"notification.updated",
		"automation.updated",
		"snapshot",
		"resync",
	}
	for _, want := range wantInboxKinds {
		select {
		case ev := <-evInbox:
			if ev.GetKind() != want {
				t.Fatalf("evInbox got kind=%q, want %q", ev.GetKind(), want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %q on evInbox", want)
		}
	}
}

func TestEventsSocketConcurrentSubscribersPreserveLastCursor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket fan-out is disabled on windows")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sockDir, err := os.MkdirTemp("/tmp", "gs-ev-cursor-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "ev.sock")

	d := NewDaemon(ctx, HostCallbacks{
		ServerAddr: "api.gitslice.io:443",
		Token:      "tok_cursor",
	})
	d.EventsSocket = sockPath
	d.SetDaemonID("daemon_cursor")
	sender := &fakeDaemonMessageSender{sent: make(chan *corev1.DaemonMessage, 32)}
	d.SendQueue = NewSendQueue(ctx, sender, 32)
	defer func() {
		cancel()
		_ = d.SendQueue.Wait()
	}()
	stop := d.startEventsSocketServer(ctx)
	defer stop()

	// 1. Sub 1 subscribes to inbox with no cursor.
	ev1, close1, err := DialEventsSocket(ctx, sockPath, "api.gitslice.io:443", "tok_cursor", LocalEventSubscribeRequest{
		IncludeInbox: true,
	})
	if err != nil {
		t.Fatalf("sub1: %v", err)
	}
	if sub := (<-sender.sent).GetSubscribeEvents(); sub.GetSinceCursor() != "" || !sub.GetIncludeInbox() {
		t.Fatalf("unexpected initial sub: %+v", sub)
	}

	// Upstream delivers notification with cursor seq:42.
	d.HandleEventNotice(&corev1.WatchEvent{
		Kind:         "notification.created",
		Cursor:       "seq:42",
		Notification: &corev1.Notification{Id: "n_42"},
	})
	if got := <-ev1; got.GetCursor() != "seq:42" {
		t.Fatalf("sub1 got cursor %q, want seq:42", got.GetCursor())
	}

	// 2. Concurrent Sub 2 joins without a cursor -> SubscribeEvents MUST carry
	// hub's lastCursor="seq:42" so Sub 1 never loses in-flight inbox events!
	_, close2, err := DialEventsSocket(ctx, sockPath, "api.gitslice.io:443", "tok_cursor", LocalEventSubscribeRequest{
		ChangesetIDs: []string{"cs_2"},
	})
	if err != nil {
		t.Fatalf("sub2: %v", err)
	}
	if sub := (<-sender.sent).GetSubscribeEvents(); sub.GetSinceCursor() != "seq:42" || !sub.GetIncludeInbox() {
		t.Fatalf("expected concurrent join to preserve lastCursor=seq:42, got %+v", sub)
	}

	// 3. Sub 3 joins with an OLDER explicit cursor "seq:30" -> SubscribeEvents
	// rewinds to "seq:30" for catch-up.
	_, close3, err := DialEventsSocket(ctx, sockPath, "api.gitslice.io:443", "tok_cursor", LocalEventSubscribeRequest{
		ChangesetIDs: []string{"cs_3"},
		SinceCursor:  "seq:30",
	})
	if err != nil {
		t.Fatalf("sub3: %v", err)
	}
	if sub := (<-sender.sent).GetSubscribeEvents(); sub.GetSinceCursor() != "seq:30" {
		t.Fatalf("expected older explicit cursor seq:30, got %+v", sub)
	}

	// Advance stream to seq:50, then close Sub 2 -> SubscribeEvents must carry
	// seq:50 (NOT stale seq:30).
	d.HandleEventNotice(&corev1.WatchEvent{
		Kind:         "notification.created",
		Cursor:       "seq:50",
		Notification: &corev1.Notification{Id: "n_50"},
	})
	<-ev1
	close2()
	if sub := (<-sender.sent).GetSubscribeEvents(); sub.GetSinceCursor() != "seq:50" || !sub.GetIncludeInbox() {
		t.Fatalf("expected sub2 leave to carry seq:50, got %+v", sub)
	}

	// Close remaining subscribers -> final SubscribeEvents has empty SinceCursor.
	close1()
	<-sender.sent
	close3()
	if sub := (<-sender.sent).GetSubscribeEvents(); sub.GetSinceCursor() != "" || len(sub.GetChangesetIds()) != 0 || sub.GetIncludeInbox() {
		t.Fatalf("expected empty final SubscribeEvents, got %+v", sub)
	}
}

func TestEventsSocketOverflowEvictsSlowSubscriberAndResyncs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	d := NewDaemon(ctx, HostCallbacks{
		ServerAddr: "api.gitslice.io:443",
		Token:      "tok_overflow",
	})
	sender := &fakeDaemonMessageSender{sent: make(chan *corev1.DaemonMessage, 16)}
	d.SendQueue = NewSendQueue(ctx, sender, 16)
	defer func() {
		cancel()
		_ = d.SendQueue.Wait()
	}()

	slow := d.eventRelay.add(LocalEventSubscribeRequest{ChangesetIDs: []string{"cs_1"}})
	fast := d.eventRelay.add(LocalEventSubscribeRequest{ChangesetIDs: []string{"cs_1", "cs_2"}})

	closedSlowConn := make(chan struct{}, 1)
	slow.setOnClose(func() {
		closedSlowConn <- struct{}{}
	})

	totalEvents := eventsSocketSubBuffer + 5
	for i := 0; i < totalEvents; i++ {
		d.HandleEventNotice(&corev1.WatchEvent{
			Kind:        "check.updated",
			ChangesetId: "cs_1",
			RunId:       "run_overflow",
		})
		select {
		case <-fast.events:
		case <-fast.done:
			t.Fatalf("fast subscriber unexpectedly closed at event %d/%d", i+1, totalEvents)
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for fast subscriber event %d/%d", i+1, totalEvents)
		}
	}

	// Slow subscriber must be evicted, closed, and its onClose hook fired.
	select {
	case <-slow.done:
	case <-time.After(2 * time.Second):
		t.Fatal("expected slow subscriber done channel to close on overflow")
	}
	select {
	case <-closedSlowConn:
	case <-time.After(2 * time.Second):
		t.Fatal("expected slow subscriber connection close hook to fire on overflow")
	}

	// Fast subscriber must still be attached after receiving all events.
	if d.eventRelay.count() != 1 {
		t.Fatalf("expected 1 remaining subscriber, got %d", d.eventRelay.count())
	}

	// Async syncEventSubscriptions must run after eviction.
	select {
	case msg := <-sender.sent:
		sub := msg.GetSubscribeEvents()
		if sub == nil || len(sub.GetChangesetIds()) != 2 {
			t.Fatalf("unexpected post-eviction SubscribeEvents: %+v", sub)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async SubscribeEvents resync after eviction")
	}
}

type failingDaemonMessageSender struct {
	corev1.AgentService_ConnectClient
	err error
}

func (f *failingDaemonMessageSender) Send(*corev1.DaemonMessage) error { return f.err }
func (f *failingDaemonMessageSender) CloseSend() error                 { return nil }

func TestEventsSocketRejectsHandshakeWhenSubscribeSyncFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket fan-out is disabled on windows")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sockDir, err := os.MkdirTemp("/tmp", "gs-ev-syncfail-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "ev.sock")

	d := NewDaemon(ctx, HostCallbacks{
		ServerAddr: "api.gitslice.io:443",
		Token:      "tok_syncfail",
	})
	d.EventsSocket = sockPath
	d.SetDaemonID("daemon_syncfail")

	// Start a SendQueue whose context is already canceled so Send() fails immediately.
	deadCtx, deadCancel := context.WithCancel(ctx)
	deadCancel()
	d.SendQueue = NewSendQueue(deadCtx, &failingDaemonMessageSender{err: errors.New("stream dead")}, 4)
	_ = d.SendQueue.Wait()

	stop := d.startEventsSocketServer(ctx)
	defer stop()

	_, _, err = DialEventsSocket(ctx, sockPath, "api.gitslice.io:443", "tok_syncfail", LocalEventSubscribeRequest{
		ChangesetIDs: []string{"cs_fail"},
	})
	if err == nil || !strings.Contains(err.Error(), "subscribe_sync_failed") {
		t.Fatalf("expected subscribe_sync_failed error, got %v", err)
	}
	if d.HasEventSubscribers() {
		t.Fatal("expected failed subscriber to be detached from eventRelay")
	}
}

func TestEventsSocketKeepaliveAndStalledServerTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket fan-out is disabled on windows")
	}
	prevKeepalive := eventsSocketKeepaliveInterval
	prevReadTimeout := eventsSocketReadTimeout
	eventsSocketKeepaliveInterval = 30 * time.Millisecond
	eventsSocketReadTimeout = 200 * time.Millisecond
	t.Cleanup(func() {
		eventsSocketKeepaliveInterval = prevKeepalive
		eventsSocketReadTimeout = prevReadTimeout
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sockDir, err := os.MkdirTemp("/tmp", "gs-ev-ka-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	// 1. Live daemon keeps idle subscriber alive past readTimeout via keepalives,
	// without leaking heartbeat frames to the caller.
	liveSock := filepath.Join(sockDir, "live.sock")
	d := NewDaemon(ctx, HostCallbacks{
		ServerAddr: "api.gitslice.io:443",
		Token:      "tok_ka",
	})
	d.EventsSocket = liveSock
	d.SetDaemonID("daemon_ka")
	sender := &fakeDaemonMessageSender{sent: make(chan *corev1.DaemonMessage, 8)}
	d.SendQueue = NewSendQueue(ctx, sender, 8)
	defer func() {
		cancel()
		_ = d.SendQueue.Wait()
	}()
	stop := d.startEventsSocketServer(ctx)
	defer stop()

	evCh, closeSub, err := DialEventsSocket(ctx, liveSock, "api.gitslice.io:443", "tok_ka", LocalEventSubscribeRequest{
		ChangesetIDs: []string{"cs_ka"},
	})
	if err != nil {
		t.Fatalf("DialEventsSocket(live): %v", err)
	}
	defer closeSub()
	<-sender.sent

	select {
	case ev, ok := <-evCh:
		t.Fatalf("unexpected event or early close during idle keepalive window: ok=%v ev=%+v", ok, ev)
	case <-time.After(260 * time.Millisecond):
	}
	d.HandleEventNotice(&corev1.WatchEvent{Kind: "changeset.updated", ChangesetId: "cs_ka"})
	select {
	case ev, ok := <-evCh:
		if !ok || ev.GetKind() != "changeset.updated" {
			t.Fatalf("expected changeset.updated after keepalive idle period, got ok=%v ev=%+v", ok, ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for event after keepalive idle window")
	}

	// 2. Frozen server that sends OK handshake and then stalls forever triggers
	// readTimeout so the CLI fails over cleanly instead of hanging.
	stallSock := filepath.Join(sockDir, "stall.sock")
	lis, err := net.Listen("unix", stallSock)
	if err != nil {
		t.Fatalf("listen stall: %v", err)
	}
	defer lis.Close()
	go func() {
		conn, aerr := lis.Accept()
		if aerr != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		_, _ = readBoundedLine(r, eventsSocketMaxHandshake)
		writeLocalHandshake(conn, LocalEventHandshakeResponse{OK: true, DaemonID: "stalled"})
		<-ctx.Done()
	}()

	stallCh, closeStall, err := DialEventsSocket(ctx, stallSock, "api.gitslice.io:443", "tok_ka", LocalEventSubscribeRequest{
		ChangesetIDs: []string{"cs_stall"},
	})
	if err != nil {
		t.Fatalf("DialEventsSocket(stall): %v", err)
	}
	defer closeStall()

	select {
	case _, ok := <-stallCh:
		if ok {
			t.Fatal("expected stallCh to close on read timeout")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected stalled local socket to close on read timeout")
	}
}

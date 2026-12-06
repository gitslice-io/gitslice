package runnerd

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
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

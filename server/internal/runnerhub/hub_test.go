package runnerhub

import (
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestHubDaemonLifecycleAndEventFanout(t *testing.T) {
	h := New()
	c1 := h.RegisterDaemon("d1", "d1/inst-a", 2)
	c2 := h.RegisterDaemon("d1", "d1/inst-b", 4)
	if len(h.Conns("d1")) != 2 {
		t.Fatalf("Conns = %d, want 2", len(h.Conns("d1")))
	}
	if newest, ok := h.Daemon("d1"); !ok || newest != c2 {
		t.Fatalf("Daemon(d1) = %v, %v, want c2", newest, ok)
	}

	// Reconnecting same instance closes the old conn's Done channel.
	c1Replacement := h.RegisterDaemon("d1", "d1/inst-a", 2)
	select {
	case <-c1.Done:
	default:
		t.Fatal("expected replaced connection Done channel to be closed")
	}
	if c1.TrySend(&corev1.ServerMessage{}) {
		t.Fatal("expected TrySend on closed connection to return false")
	}

	c1Replacement.TrackRun("run_1")
	if !c1Replacement.HasRuns() {
		t.Fatal("expected HasRuns true after TrackRun")
	}
	c1Replacement.UntrackRun("run_1")
	if c1Replacement.HasRuns() {
		t.Fatal("expected HasRuns false after UntrackRun")
	}

	h.UnregisterDaemon(c2)
	h.UnregisterDaemon(c1Replacement)
	if len(h.OnlineDaemonIDs()) != 0 {
		t.Fatalf("OnlineDaemonIDs = %v, want empty", h.OnlineDaemonIDs())
	}
}

func TestDaemonConnTrySendIsStrictlyNonBlocking(t *testing.T) {
	h := New()
	conn := h.RegisterDaemon("d_slow", "d_slow/inst-1", 1)
	defer h.UnregisterDaemon(conn)

	bufCap := cap(conn.Send)
	for i := 0; i < bufCap; i++ {
		if !conn.TrySend(&corev1.ServerMessage{}) {
			t.Fatalf("TrySend #%d returned false before buffer reached capacity %d", i, bufCap)
		}
	}

	// Buffer is full: TrySend must return false immediately without blocking.
	done := make(chan bool, 1)
	go func() {
		done <- conn.TrySend(&corev1.ServerMessage{})
	}()
	if sent := <-done; sent {
		t.Fatal("TrySend on full Send channel returned true, want false")
	}

	// Draining one message allows another send immediately.
	<-conn.Send
	if !conn.TrySend(&corev1.ServerMessage{}) {
		t.Fatal("TrySend returned false after draining one slot")
	}
}

func TestRegisterDaemonPreservesInFlightRunsAndCapacity(t *testing.T) {
	h := New()
	c1 := h.RegisterDaemon("t420", "t420/inst-1", 2)
	if !c1.TryReserveRun("run_1") || !c1.TryReserveRun("run_2") {
		t.Fatal("expected first two TryReserveRun calls to succeed")
	}
	if c1.TryReserveRun("run_3") {
		t.Fatal("expected third TryReserveRun to fail at capacity=2")
	}

	// Non-authoritative reconnect (legacy runner) must preserve tracked runs and close old conn.
	c2 := h.RegisterDaemon("t420", "t420/inst-1", 2)
	if c1.TryReserveRun("run_3") {
		t.Fatal("expected TryReserveRun on superseded connection to return false")
	}
	if got := c2.RunCount(); got != 2 {
		t.Fatalf("reconnected RunCount = %d, want 2", got)
	}
	if c2.TryReserveRun("run_3") {
		t.Fatal("expected reconnected conn at 2/2 to reject run_3")
	}

	// Authoritative reconnect with 1 active run replaces the tracked set cleanly.
	c3 := h.RegisterDaemonWithRuns("t420", "t420/inst-1", 2, []string{"run_2"}, true)
	if got := c3.RunCount(); got != 1 {
		t.Fatalf("authoritative RunCount = %d, want 1", got)
	}
	if !c3.TryReserveRun("run_3") {
		t.Fatal("expected TryReserveRun(run_3) to succeed when 1/2 slots occupied")
	}
	if c3.TryReserveRun("run_4") {
		t.Fatal("expected TryReserveRun(run_4) to fail at 2/2")
	}

	// Hub.UntrackRun frees the slot across live connections of the daemon.
	h.UntrackRun("t420", "run_2")
	if got := c3.RunCount(); got != 1 {
		t.Fatalf("RunCount after Hub.UntrackRun = %d, want 1", got)
	}
	if !c3.TryReserveRun("run_4") {
		t.Fatal("expected TryReserveRun(run_4) to succeed after UntrackRun freed a slot")
	}

	// Authoritative reconnect with an empty list starts with 0 occupied slots.
	c4 := h.RegisterDaemonWithRuns("t420", "t420/inst-1", 2, []string{}, true)
	if got := c4.RunCount(); got != 0 {
		t.Fatalf("authoritative empty reconnect RunCount = %d, want 0", got)
	}
}

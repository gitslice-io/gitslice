package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/doorbell"
	"gitslice.io/gitslice/server/storage"
)

// A detached daemon is told where the doorbell is, counts as online while it
// waits there, and the server rings when a check is queued for it.
func TestStandbyPollUsesTheDoorbellAndQueuedChecksRingIt(t *testing.T) {
	rung := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg struct {
			DaemonID string `json:"daemon_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&msg)
		rung <- msg.DaemonID
		_, _ = w.Write([]byte(`{"listening":1}`))
	}))
	defer srv.Close()

	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	bell, err := doorbell.New(srv.URL, "secret")
	if err != nil {
		t.Fatal(err)
	}
	handlers.setDoorbell(bell)

	first, err := handlers.Agent.StandbyPoll(ctx, &corev1.StandbyPollRequest{Name: "ci", Runtime: ciDaemonRuntime})
	if err != nil || first.DoorbellUrl != "ws"+strings.TrimPrefix(srv.URL, "http")+"/wait" || !strings.HasPrefix(first.DoorbellToken, "gsdb1."+first.DaemonId+".") || first.SafetyPollAfterMs != 0 {
		t.Fatalf("first poll (DoorbellOpen=false) = %v, %v; want SafetyPollAfterMs=0 until DoorbellOpen=true", first, err)
	}
	second, err := handlers.Agent.StandbyPoll(ctx, &corev1.StandbyPollRequest{Name: "ci", Runtime: ciDaemonRuntime, DoorbellOpen: true})
	if err != nil || second.SafetyPollAfterMs != doorbellSafetyPoll.Milliseconds() {
		t.Fatalf("second poll (DoorbellOpen=true) = %v, %v; want SafetyPollAfterMs=%d", second, err, doorbellSafetyPoll.Milliseconds())
	}
	if err := mem.Agents.SetDaemonStatus(ctx, first.DaemonId, "online"); err != nil {
		t.Fatal(err)
	}
	if !handlers.Agent.dispatcher.daemonReachable(ctx, first.DaemonId) {
		t.Fatal("daemon with DoorbellOpen=true should be reachable")
	}

	putChecksForPoolTest(t, mem, "c1")
	ref, _ := poolSlice(t, ctx, mem, "bell", []string{first.DaemonId}, "c1")
	base, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	createDispatchTestPatchset(t, ctx, handlers, ref, base.CommitId, "/acme/payment/bell/a.go", "package bell\n", "bell")
	select {
	case daemonID := <-rung:
		if daemonID != first.DaemonId {
			t.Fatalf("rang for %s, want %s", daemonID, first.DaemonId)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the doorbell was not rung")
	}
}

type countingDoorbellLease struct {
	storage.LeaseCoordinator
	probed atomic.Int32
}

func (c *countingDoorbellLease) TryAcquireLease(ctx context.Context, name, owner string, ttl time.Duration) (bool, error) {
	c.probed.Add(1)
	return c.LeaseCoordinator.TryAcquireLease(ctx, name, owner, ttl)
}

func TestDoorbellPreservesStandbyWhenConnectedOnPeerReplica(t *testing.T) {
	rung := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg struct {
			DaemonID string `json:"daemon_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&msg)
		rung <- msg.DaemonID
		// Zero doorbell listeners (daemon is connected via Connect stream to pod-b, not doorbell).
		_, _ = w.Write([]byte(`{"listening":0}`))
	}))
	defer srv.Close()

	mem, handlers := newMemoryHandlers()
	leaseProbeCounter := &countingDoorbellLease{LeaseCoordinator: mem.Coordinator}
	handlers.Agent.leases = leaseProbeCounter
	handlers.Agent.nodeID = "pod-a"
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	bell, err := doorbell.New(srv.URL, "secret")
	if err != nil {
		t.Fatal(err)
	}
	handlers.setDoorbell(bell)

	d, err := mem.Agents.RegisterDaemon(ctx, storage.AgentDaemonInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "remote-ci",
		Runtime:   ciDaemonRuntime,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an idle peer replica ("pod-b") holding a live Connect stream and
	// setting an hourly standby_until + daemon_conn lease.
	if err := mem.Agents.SetDaemonStandby(ctx, d.Id, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	mem.PutSlice(sliceRef, []string{"/acme/payment"}, "private")
	base, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cs, ps := createStandaloneChangesetWithPatchset(t, ctx, handlers, base.CommitId, "doorbell peer test", "/acme/payment/bell_peer.go", "package payment\n")
	if _, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
		CheckName:   "unit",
		DaemonID:    d.Id,
		Provenance:  "ci",
		Status:      "queued",
	}); err != nil {
		t.Fatal(err)
	}
	ok, err := mem.Coordinator.TryAcquireLease(ctx, storage.DaemonConnLeaseName(d.Id), "pod-b:conn", time.Hour)
	if err != nil || !ok {
		t.Fatalf("TryAcquireLease(pod-b) = (%v, %v)", ok, err)
	}

	// 1. Recently active online daemon: read-only check returns true with 0 worker_leases probe writes.
	if !handlers.Agent.daemonConnectedElsewhere(ctx, d.Id) {
		t.Fatal("expected daemonConnectedElsewhere=true for recently active remote daemon")
	}
	if got := leaseProbeCounter.probed.Load(); got != 0 {
		t.Fatalf("worker_leases probed %d times for recently active daemon, want 0", got)
	}

	handlers.Agent.ringDaemon(ctx, d.Id, 1)
	select {
	case <-rung:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for doorbell ring")
	}
	time.Sleep(30 * time.Millisecond)

	got, err := mem.Agents.GetDaemon(ctx, d.Id)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetStatus() != "online" {
		t.Fatalf("daemon status after peer-connected doorbell ring = %q, want online", got.GetStatus())
	}

	// 2. Even if status/last_seen isn't fresh, an active pod-b daemon_conn lease still protects it.
	if err := mem.Agents.SetDaemonStatus(ctx, d.Id, "offline"); err != nil {
		t.Fatal(err)
	}
	if !handlers.Agent.daemonConnectedElsewhere(ctx, d.Id) {
		t.Fatal("expected daemonConnectedElsewhere=true while pod-b holds daemon_conn lease")
	}
	if leaseProbeCounter.probed.Load() == 0 {
		t.Fatal("expected daemon_conn lease probe to run when read-only signals were not fresh")
	}

	// 3. Releasing pod-b's lease confirms daemonConnectedElsewhere flips to false so dead standby daemons are cleared.
	_ = mem.Coordinator.ReleaseLease(ctx, storage.DaemonConnLeaseName(d.Id), "pod-b:conn")
	if handlers.Agent.daemonConnectedElsewhere(ctx, d.Id) {
		t.Fatal("expected daemonConnectedElsewhere=false once lease released and daemon not recently active")
	}
}

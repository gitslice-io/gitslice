package clusterbus

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

func TestMemoryNetworkBroadcastsToPeersOnly(t *testing.T) {
	net := NewMemoryNetwork()
	a := net.Node("pod-a")
	b := net.Node("pod-b")

	gotA := make(chan Signal, 4)
	gotB := make(chan Signal, 4)
	cancelA := a.Subscribe(func(sig Signal) { gotA <- sig })
	defer cancelA()
	cancelB := b.Subscribe(func(sig Signal) { gotB <- sig })
	defer cancelB()

	if err := a.Publish(context.Background(), Signal{
		Kind:   KindWorkflowRunQueued,
		Target: "runner_1",
	}); err != nil {
		t.Fatalf("publish: %v", err)
	}

	select {
	case sig := <-gotB:
		if sig.Kind != KindWorkflowRunQueued || sig.Target != "runner_1" || sig.Origin != "pod-a" {
			t.Fatalf("unexpected signal on peer: %+v", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for peer signal")
	}

	select {
	case sig := <-gotA:
		t.Fatalf("origin node should not receive its own signal, got %+v", sig)
	default:
	}

	cancelB()
	if err := a.Publish(context.Background(), Signal{Kind: KindWorkflowRunLog, Target: "run_1"}); err != nil {
		t.Fatalf("publish after cancel: %v", err)
	}
	select {
	case sig := <-gotB:
		t.Fatalf("canceled subscriber should not receive signal, got %+v", sig)
	default:
	}
}

func TestMemoryNetworkNewLiveEventSignalKinds(t *testing.T) {
	net := NewMemoryNetwork()
	a := net.Node("pod-a")
	b := net.Node("pod-b")

	gotB := make(chan Signal, 8)
	cancelB := b.Subscribe(func(sig Signal) { gotB <- sig })
	defer cancelB()

	cases := []Signal{
		{Kind: KindSliceEvent, Target: "acme/app", Ref: "issue.updated|42"},
		{Kind: KindRunnerEvent, Target: "acme", Ref: "runner.updated|runner_1"},
		{Kind: KindWorkflowRunLog, Target: "run_123"},
	}
	for _, want := range cases {
		if err := a.Publish(context.Background(), want); err != nil {
			t.Fatalf("publish %+v: %v", want, err)
		}
		select {
		case got := <-gotB:
			if got.Kind != want.Kind || got.Target != want.Target || got.Ref != want.Ref || got.Origin != "pod-a" {
				t.Fatalf("got %+v, want kind=%q target=%q ref=%q origin=pod-a", got, want.Kind, want.Target, want.Ref)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for %+v", want)
		}
	}
}

func TestPostgresBusDeliversAcrossNodes(t *testing.T) {
	dbURL := os.Getenv("GITSLICE_TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("GITSLICE_TEST_DATABASE_URL not set")
	}
	db, err := sql.Open("pgx", dbURL)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	channel := "gitslice_cluster_test_" + NewNodeID()[:8]
	podA, err := NewPostgres(db, dbURL, PostgresOptions{Channel: channel, Origin: "pod-a"})
	if err != nil {
		t.Fatalf("NewPostgres podA: %v", err)
	}
	podB, err := NewPostgres(db, dbURL, PostgresOptions{Channel: channel, Origin: "pod-b"})
	if err != nil {
		t.Fatalf("NewPostgres podB: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	gotA := make(chan Signal, 4)
	gotB := make(chan Signal, 4)
	unsubA := podA.Subscribe(func(sig Signal) { gotA <- sig })
	defer unsubA()
	unsubB := podB.Subscribe(func(sig Signal) { gotB <- sig })
	defer unsubB()

	go podA.Run(ctx)
	go podB.Run(ctx)

	// Publish until listener is ready (bounded retry handles startup race).
	deadline := time.Now().Add(5 * time.Second)
	var received Signal
	for time.Now().Before(deadline) {
		if err := podA.Publish(ctx, Signal{
			Kind:   KindWorkflowRunCancel,
			Target: "runner_42",
			Ref:    "run_99",
		}); err != nil {
			t.Fatalf("publish: %v", err)
		}
		select {
		case received = <-gotB:
			goto done
		case <-time.After(100 * time.Millisecond):
		}
	}
	t.Fatal("timed out waiting for Postgres LISTEN/NOTIFY delivery")

done:
	if received.Kind != KindWorkflowRunCancel || received.Target != "runner_42" || received.Ref != "run_99" || received.Origin != "pod-a" {
		t.Fatalf("unexpected received signal: %+v", received)
	}
	select {
	case sig := <-gotA:
		t.Fatalf("origin pod should not receive its own NOTIFY, got %+v", sig)
	case <-time.After(100 * time.Millisecond):
	}
}

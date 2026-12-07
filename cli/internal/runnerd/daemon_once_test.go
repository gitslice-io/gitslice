package runnerd

import (
	"bytes"
	"context"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestDaemonOnceExitsAfterTerminalAck(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stderr bytes.Buffer
	d := NewDaemon(ctx, HostCallbacks{Stderr: &stderr})
	d.Once = true
	d.OnceAckTimeout = 2 * time.Second
	d.onceCancel = cancel

	// Simulate receiving a RunChecks batch and queueing a terminal update.
	d.onceClaimed.Store(true)
	seq := int64(0)
	d.emitCheckRunTerminal("run-once-1", &seq, "passed", 0, "exit 0")

	// Before ack, outbox is still pending so once must NOT cancel yet.
	d.maybeFinishOnce()
	if ctx.Err() != nil {
		t.Fatal("daemon exited before terminal check update was acked")
	}

	// Ack the terminal sequence: daemon should immediately trigger exit.
	d.HandleCheckRunAck(&corev1.CheckRunAck{
		RunId:          "run-once-1",
		AckedClientSeq: seq,
	})
	if ctx.Err() == nil {
		t.Fatal("daemon did not exit after terminal check update was acked")
	}
	if !d.onceDone.Load() {
		t.Fatal("onceDone = false, want true")
	}
}

func TestDaemonOnceFallbackExitsWithoutServerAck(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	d := NewDaemon(ctx, HostCallbacks{})
	d.Once = true
	d.OnceAckTimeout = 30 * time.Millisecond
	d.onceCancel = cancel
	d.onceClaimed.Store(true)

	seq := int64(0)
	d.emitCheckRunTerminal("run-once-fallback", &seq, "passed", 0, "exit 0")
	d.scheduleOnceAckFallback()

	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("daemon did not exit after OnceAckTimeout fallback")
	}
	if !d.onceDone.Load() {
		t.Fatal("onceDone = false, want true")
	}
}

package events

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

type countingWorkflowsConsumer struct {
	drains atomic.Int32
	ch     chan struct{}
}

func (c *countingWorkflowsConsumer) MayHaveWorkflows(context.Context) bool { return true }

func (c *countingWorkflowsConsumer) FanOut(context.Context, storage.Event, storage.EventEntities, []byte) error {
	return nil
}

func (c *countingWorkflowsConsumer) Drain(context.Context) {
	c.drains.Add(1)
	select {
	case c.ch <- struct{}{}:
	default:
	}
}

func TestDispatcherWaitActiveOrNudgeWakesIdleDeploymentImmediately(t *testing.T) {
	prevPoll := pollInterval
	prevPrune := pruneInterval
	pollInterval = 25 * time.Millisecond
	pruneInterval = 40 * time.Millisecond
	defer func() {
		pollInterval = prevPoll
		pruneInterval = prevPrune
	}()

	mem := memory.New()
	gate := activity.NewIdle(time.Hour)
	auto := &countingWorkflowsConsumer{ch: make(chan struct{}, 16)}

	d := NewDispatcher(Stores{
		Events: mem.Events,
	}, Options{
		Workflows: auto,
		Gate:      gate,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.Run(ctx)
	}()

	// While gate is idle and no nudge arrives, Run stays parked without draining.
	time.Sleep(40 * time.Millisecond)
	if got := auto.drains.Load(); got != 0 {
		cancel()
		<-done
		t.Fatalf("drains while idle before nudge = %d, want 0", got)
	}

	// 1. First nudge wakes startup waitActiveOrNudge while gate remains idle.
	d.Nudge()
	select {
	case <-auto.ch:
	case <-time.After(2 * time.Second):
		cancel()
		<-done
		t.Fatal("timed out waiting for dispatcher drain after startup nudge on idle gate")
	}

	// 2. Wait long enough for ticker.C and prune.C to fire so Run enters
	// waitActiveOrNudge inside the retry/prune branches while still idle.
	time.Sleep(80 * time.Millisecond)
	d.Nudge()
	select {
	case <-auto.ch:
	case <-time.After(2 * time.Second):
		cancel()
		<-done
		t.Fatal("timed out waiting for dispatcher drain after nudge while blocked in retry/prune idle wait")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("dispatcher did not stop on context cancel")
	}
}

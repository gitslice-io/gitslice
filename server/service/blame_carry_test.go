package service

import (
	"context"
	"fmt"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestClaimAndMergeLocksEvictWhenIdle(t *testing.T) {
	_, handlers := newMemoryHandlers()
	ctx := context.Background()

	for i := 0; i < 5; i++ {
		runnerID := fmt.Sprintf("runner-ephemeral-%d", i)
		conn := handlers.Runner.hub.RegisterDaemon(runnerID, runnerID+"/inst", 2)
		handlers.Runner.dispatchQueuedForRunner(ctx, runnerID, conn)
		handlers.Runner.hub.UnregisterDaemon(conn)
	}
	if got := len(handlers.Runner.hub.OnlineDaemonIDs()); got != 0 {
		t.Fatalf("OnlineDaemonIDs() len = %d, want 0 when idle", got)
	}

	cs := &corev1.Changeset{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
		TargetRef:      storage.DefaultTargetRef,
	}
	unlock, err := handlers.Changeset.lockMergeTarget(ctx, cs)
	if err != nil {
		t.Fatalf("lockMergeTarget() error = %v", err)
	}
	if got := handlers.Changeset.changesetCore.mergeLocks.Len(); got != 1 {
		t.Fatalf("mergeLocks.Len() while held = %d, want 1", got)
	}
	unlock()
	if got := handlers.Changeset.changesetCore.mergeLocks.Len(); got != 0 {
		t.Fatalf("mergeLocks.Len() after unlock = %d, want 0", got)
	}
}

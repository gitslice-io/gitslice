package runnerd

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestCaptureCheckOutputsAndSecurityGuards(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app", "package-lock.json"), []byte("lock-v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app", "run.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "app", "escape.lock")); err != nil {
		t.Fatal(err)
	}

	got, err := captureCheckOutputs(root, []string{"app/package-lock.json", "app/run.sh", "app/deleted.lock"})
	if err != nil {
		t.Fatalf("captureCheckOutputs: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("captured count = %d, want 3", len(got))
	}
	if got[0].Path != "app/package-lock.json" || string(got[0].Content) != "lock-v2\n" || got[0].Mode != 0o100644 || got[0].Deleted {
		t.Fatalf("got[0] = %+v", got[0])
	}
	wantExecMode := uint32(0o100755)
	if runtime.GOOS == "windows" {
		wantExecMode = 0o100644
	}
	if got[1].Path != "app/run.sh" || got[1].Mode != wantExecMode {
		t.Fatalf("got[1] = %+v", got[1])
	}
	if got[2].Path != "app/deleted.lock" || !got[2].Deleted {
		t.Fatalf("got[2] = %+v", got[2])
	}

	// Symlink escape must be rejected.
	if _, err := captureCheckOutputs(root, []string{"app/escape.lock"}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlink capture err = %v, want symlink error", err)
	}
}

func TestHandleRunChecksCapturesRegeneratedFiles(t *testing.T) {
	oldLock := []byte("old-lock\n")
	repo := newFakeCheckRepo(
		map[string][]*corev1.TreeEntry{
			"/":    {{Path: "/app", Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY}},
			"/app": {{Path: "/app/package-lock.json", Kind: corev1.EntryKind_ENTRY_KIND_FILE, ContentHash: objectid.RawContentHash(oldLock), Mode: 0o100644}},
		},
		map[string][]byte{
			"/app/package-lock.json": oldLock,
		},
	)
	addr, stop := startFakeCheckRepoServer(t, repo)
	defer stop()

	sendQueue := &SendQueue{
		Ch:   make(chan *corev1.RunnerMessage, 16),
		Done: make(chan struct{}),
	}
	d := newTestCheckDaemon(t)
	d.Host.ServerAddr = addr
	d.BaseCtx = context.Background()
	d.SendQueue = sendQueue
	d.checkRuns = map[string]activeRunEntry{}
	req := &corev1.AssignRuns{
		ServerAddr: addr,
		Runs: []*corev1.WorkflowRunAssignment{{
			RunId:            "run-regen",
			ExecutionEpoch:   1,
			WorkflowId:       "regen-lockfile",
			ResultTreeId:     "tree-1",
			Command:          "printf 'new-regenerated-lock\\n' > app/package-lock.json",
			MaterializePaths: []string{"/"},
			CapturePaths:     []string{"app/package-lock.json"},
		}},
	}

	d.HandleAssignRuns(req)

	updates := collectCheckRunUpdates(sendQueue.Ch, "run-regen")
	if len(updates) < 2 {
		t.Fatalf("updates = %d, want running and terminal", len(updates))
	}
	final := updates[len(updates)-1]
	if final.GetConclusion() != "success" || !final.GetFinal() {
		t.Fatalf("final update = %+v, want success final", final)
	}
	if len(final.GetCapturedFiles()) != 1 {
		t.Fatalf("captured files = %+v, want 1", final.GetCapturedFiles())
	}
	cf := final.GetCapturedFiles()[0]
	if cf.GetPath() != "app/package-lock.json" || string(cf.GetContent()) != "new-regenerated-lock\n" || cf.GetDeleted() {
		t.Fatalf("captured file = %+v", cf)
	}
}

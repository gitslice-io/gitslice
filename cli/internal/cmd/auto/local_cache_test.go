package auto

import (
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestBundleWorkspaceResultsPreservesRuntimeAndSkipsUnrunnable(t *testing.T) {
	bundled, left := BundleWorkspaceResults([]WorkspaceCheckResult{
		{
			Name:           "src/test",
			Status:         "passed",
			ExitCode:       0,
			Summary:        "ok",
			Log:            "PASS\n",
			Runtime:        "container",
			DockerfileHash: "sha256:abc123",
		},
		{
			Name:     "src/host-only",
			Status:   "passed",
			ExitCode: 0,
			Runtime:  "host",
		},
		{
			Name:       "src/unrunnable",
			Status:     "errored",
			Unrunnable: true,
		},
	})
	if len(bundled) != 2 {
		t.Fatalf("bundled len = %d, want 2: %+v", len(bundled), bundled)
	}
	if bundled[0].GetName() != "src/test" || bundled[0].GetRuntime() != "container" || bundled[0].GetDockerfileHash() != "sha256:abc123" {
		t.Fatalf("bundled[0] = %+v", bundled[0])
	}
	if bundled[1].GetName() != "src/host-only" || bundled[1].GetRuntime() != "host" {
		t.Fatalf("bundled[1] = %+v", bundled[1])
	}
	if len(left) != 1 || left[0].Name != "src/unrunnable" {
		t.Fatalf("leftToCI = %+v, want only src/unrunnable", left)
	}
}

func TestLocalCICacheRoundTripAndInvalidation(t *testing.T) {
	root := t.TempDir()
	edits1 := []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/a.go", ContentHash: "sha256:111", Mode: 0o100644},
		{Op: "upsert", Path: "/acme/b.go", ContentHash: "sha256:222", Mode: 0o100644},
	}
	// Order-independent fingerprint.
	fp1 := WorkspaceEditsFingerprint("sha256:base1", edits1)
	fp1Rev := WorkspaceEditsFingerprint("sha256:base1", []*corev1.FileEdit{edits1[1], edits1[0]})
	if fp1 != fp1Rev {
		t.Fatalf("fingerprints differed across edit order: %q vs %q", fp1, fp1Rev)
	}

	if err := SaveLocalCICache(root, fp1, []WorkspaceCheckResult{
		{Name: "src/test", Status: "passed", ExitCode: 0, Log: "ok\n", Runtime: "container", DockerfileHash: "sha256:df1"},
		{Name: "src/host", Status: "passed", ExitCode: 0, Runtime: "host"},
		{Name: "src/unrun", Status: "errored", Unrunnable: true},
	}); err != nil {
		t.Fatalf("SaveLocalCICache: %v", err)
	}

	loaded := LoadLocalCICache(root, fp1)
	if len(loaded) != 1 || loaded[0].GetName() != "src/test" || loaded[0].GetRuntime() != "container" || loaded[0].GetDockerfileHash() != "sha256:df1" {
		t.Fatalf("LoadLocalCICache = %+v, want only containerized src/test", loaded)
	}

	// Changing a file hash invalidates cache.
	fp2 := WorkspaceEditsFingerprint("sha256:base1", []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/a.go", ContentHash: "sha256:999", Mode: 0o100644},
		edits1[1],
	})
	if stale := LoadLocalCICache(root, fp2); len(stale) != 0 {
		t.Fatalf("expected cache miss after file edit, got %+v", stale)
	}
}

package auto

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type localCIStubAppWithIO struct {
	localCIStubApp
	cwd    string
	stdout io.Writer
	stderr io.Writer
}

func (a *localCIStubAppWithIO) Cwd() string { return a.cwd }
func (a *localCIStubAppWithIO) Stdout() io.Writer {
	if a.stdout != nil {
		return a.stdout
	}
	return io.Discard
}
func (a *localCIStubAppWithIO) Stderr() io.Writer {
	if a.stderr != nil {
		return a.stderr
	}
	return io.Discard
}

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

	// Changing a file hash invalidates cache and reports a clear miss reason.
	fp2 := WorkspaceEditsFingerprint("sha256:base1", []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/a.go", ContentHash: "sha256:999", Mode: 0o100644},
		edits1[1],
	})
	stale, reason := LoadLocalCICacheWithStatus(root, fp2)
	if len(stale) != 0 {
		t.Fatalf("expected cache miss after file edit, got %+v", stale)
	}
	if reason == "" {
		t.Fatal("expected non-empty miss reason when cache fingerprint differs")
	}

	// Host-only cache returns no uploadable runs and reports a clear reason.
	hostRoot := t.TempDir()
	if err := SaveLocalCICache(hostRoot, fp1, []WorkspaceCheckResult{
		{Name: "src/host", Status: "passed", ExitCode: 0, Log: "host output\n", Runtime: "host"},
	}); err != nil {
		t.Fatalf("SaveLocalCICache(host): %v", err)
	}
	hostLoaded, hostReason := LoadLocalCICacheWithStatus(hostRoot, fp1)
	if len(hostLoaded) != 0 {
		t.Fatalf("expected 0 containerized runs from host-only cache, got %+v", hostLoaded)
	}
	if hostReason == "" {
		t.Fatal("expected miss reason for host-only local CI cache")
	}
}

func TestResolveBundledCheckRunsStackedCacheHitAndMissDiagnostic(t *testing.T) {
	wsRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wsRoot, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, ".gs", "slice.json"), []byte(`{"account":"acme","slice":"web","included_paths":["/acme/web"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ws := workspace.Config{Account: "acme", Slice: "web", IncludedPaths: []string{"/acme/web"}}
	parentEdit := &corev1.FileEdit{Op: "upsert", Path: "/acme/web/a.ts", ContentHash: "sha256:aaa", Mode: 0o100644}
	childEdit := &corev1.FileEdit{Op: "upsert", Path: "/acme/web/b.ts", ContentHash: "sha256:bbb", Mode: 0o100644}
	cumulativeEdits := []*corev1.FileEdit{parentEdit, childEdit}
	deltaEdits := []*corev1.FileEdit{childEdit}

	// Simulate `gs ci` caching cumulative workspace edits against base commit.
	fp := WorkspaceEditsFingerprint("sha256:base0", cumulativeEdits)
	if err := SaveLocalCICache(wsRoot, fp, []WorkspaceCheckResult{
		{Name: "web/build", Status: "passed", ExitCode: 0, Log: "built\n", Runtime: "container", DockerfileHash: "sha256:df"},
	}); err != nil {
		t.Fatalf("SaveLocalCICache: %v", err)
	}

	var stderr bytes.Buffer
	app := &localCIStubAppWithIO{localCIStubApp: localCIStubApp{home: wsRoot}, cwd: wsRoot, stderr: &stderr}

	// Stacked `gs create` passes cumulative cacheEdits + delta patchsetEdits -> cache HIT!
	got, err := ResolveBundledCheckRuns(app, context.Background(), clibase.Options{Format: "text"}, ws, "sha256:base0", cumulativeEdits, deltaEdits, false, false)
	if err != nil {
		t.Fatalf("ResolveBundledCheckRuns(hit): %v", err)
	}
	if len(got) != 1 || got[0].GetName() != "web/build" {
		t.Fatalf("got = %+v, want cached web/build", got)
	}
	if !strings.Contains(stderr.String(), "attached 1 local container check result(s) from gs ci cache") {
		t.Fatalf("stderr = %q, want cache hit notice", stderr.String())
	}

	// Excluded edit changes effective tree -> cache MISS with diagnostic on stderr.
	stderr.Reset()
	excludedCumulative := []*corev1.FileEdit{parentEdit}
	gotMiss, err := ResolveBundledCheckRuns(app, context.Background(), clibase.Options{Format: "text"}, ws, "sha256:base0", excludedCumulative, deltaEdits, false, false)
	if err != nil {
		t.Fatalf("ResolveBundledCheckRuns(miss): %v", err)
	}
	if len(gotMiss) != 0 {
		t.Fatalf("expected cache miss when effective tree differs, got %+v", gotMiss)
	}
	if !strings.Contains(stderr.String(), "local CI cache skipped:") {
		t.Fatalf("stderr = %q, want cache miss diagnostic", stderr.String())
	}
}

package workflow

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

func TestBuildLocalAttestationsPreservesProofAndSkipsUnrunnable(t *testing.T) {
	atts, left := BuildLocalAttestations([]WorkspaceCheckResult{
		{
			Name:                "src/test",
			CheckKeys:           []string{"src/test"},
			Status:              "passed",
			ExitCode:            0,
			Summary:             "ok",
			Log:                 "PASS\n",
			SetupMs:             150,
			RunMs:               350,
			Runtime:             "container",
			DockerfileHash:      "sha256:abc123",
			ContainerSpecDigest: "sha256:spec999",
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
	if len(atts) != 2 {
		t.Fatalf("atts len = %d, want 2: %+v", len(atts), atts)
	}
	if atts[0].GetCheckKey() != "src/test" || atts[0].GetRuntime() != "container" ||
		atts[0].GetDockerfileHash() != "sha256:abc123" || atts[0].GetContainerSpecDigest() != "sha256:spec999" ||
		atts[0].GetDurationMs() != 500 {
		t.Fatalf("atts[0] = %+v", atts[0])
	}
	if atts[1].GetCheckKey() != "src/host-only" || atts[1].GetRuntime() != "host" {
		t.Fatalf("atts[1] = %+v", atts[1])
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
	fp1 := WorkspaceEditsFingerprint("sha256:base1", edits1)
	fp1Rev := WorkspaceEditsFingerprint("sha256:base1", []*corev1.FileEdit{edits1[1], edits1[0]})
	if fp1 != fp1Rev {
		t.Fatalf("fingerprints differed across edit order: %q vs %q", fp1, fp1Rev)
	}

	if err := SaveLocalCICache(root, fp1, []WorkspaceCheckResult{
		{
			Name:                "src/test",
			CheckKeys:           []string{"src/test"},
			Status:              "passed",
			ExitCode:            0,
			Log:                 "ok\n",
			Runtime:             "container",
			DockerfileHash:      "sha256:df1",
			ContainerSpecDigest: "sha256:spec1",
			RunMs:               200,
		},
		{Name: "src/host", Status: "passed", ExitCode: 0, Runtime: "host"},
		{Name: "src/unrun", Status: "errored", Unrunnable: true},
	}); err != nil {
		t.Fatalf("SaveLocalCICache: %v", err)
	}

	loaded := LoadLocalCICache(root, fp1)
	if len(loaded) != 1 || loaded[0].GetCheckKey() != "src/test" ||
		loaded[0].GetRuntime() != "container" || loaded[0].GetDockerfileHash() != "sha256:df1" ||
		loaded[0].GetContainerSpecDigest() != "sha256:spec1" {
		t.Fatalf("LoadLocalCICache = %+v, want only containerized src/test", loaded)
	}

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

	hostRoot := t.TempDir()
	if err := SaveLocalCICache(hostRoot, fp1, []WorkspaceCheckResult{
		{Name: "src/host", Status: "passed", ExitCode: 0, Log: "host output\n", Runtime: "host"},
	}); err != nil {
		t.Fatalf("SaveLocalCICache(host): %v", err)
	}
	hostLoaded, hostReason := LoadLocalCICacheWithStatus(hostRoot, fp1)
	if len(hostLoaded) != 0 {
		t.Fatalf("expected 0 containerized attestations from host-only cache, got %+v", hostLoaded)
	}
	if hostReason == "" {
		t.Fatal("expected miss reason for host-only local CI cache")
	}
}

func TestResolveLocalAttestationsStackedCacheHitAndMissDiagnostic(t *testing.T) {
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

	fp := WorkspaceEditsFingerprint("sha256:base0", cumulativeEdits)
	if err := SaveLocalCICache(wsRoot, fp, []WorkspaceCheckResult{
		{
			Name:                "web/build",
			CheckKeys:           []string{"web/build"},
			Status:              "passed",
			ExitCode:            0,
			Log:                 "built\n",
			Runtime:             "container",
			DockerfileHash:      "sha256:df",
			ContainerSpecDigest: "sha256:digest1",
		},
	}); err != nil {
		t.Fatalf("SaveLocalCICache: %v", err)
	}

	var stderr bytes.Buffer
	app := &localCIStubAppWithIO{localCIStubApp: localCIStubApp{home: wsRoot}, cwd: wsRoot, stderr: &stderr}

	got, err := ResolveLocalAttestations(app, context.Background(), clibase.Options{Format: "text"}, ws, "sha256:base0", cumulativeEdits, deltaEdits, false, false)
	if err != nil {
		t.Fatalf("ResolveLocalAttestations(hit): %v", err)
	}
	if len(got) != 1 || got[0].GetCheckKey() != "web/build" || got[0].GetContainerSpecDigest() != "sha256:digest1" {
		t.Fatalf("got = %+v, want cached web/build", got)
	}
	if !strings.Contains(stderr.String(), "attached 1 local container check attestation(s) from gs ci cache") {
		t.Fatalf("stderr = %q, want cache hit notice", stderr.String())
	}

	stderr.Reset()
	excludedCumulative := []*corev1.FileEdit{parentEdit}
	gotMiss, err := ResolveLocalAttestations(app, context.Background(), clibase.Options{Format: "text"}, ws, "sha256:base0", excludedCumulative, deltaEdits, false, false)
	if err != nil {
		t.Fatalf("ResolveLocalAttestations(miss): %v", err)
	}
	if len(gotMiss) != 0 {
		t.Fatalf("expected cache miss when effective tree differs, got %+v", gotMiss)
	}
	if !strings.Contains(stderr.String(), "local CI cache skipped:") {
		t.Fatalf("stderr = %q, want cache miss diagnostic", stderr.String())
	}
}

package runnerd

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSanitizeContainerAndTempSegments(t *testing.T) {
	if got := sanitizeContainerNameSegment("Run_ID/123!@#"); got != "run_id123" {
		t.Errorf("sanitizeContainerNameSegment = %q, want run_id123", got)
	}
	if got := sanitizeContainerNameSegment("---___---"); got != "run" {
		t.Errorf("sanitizeContainerNameSegment trim fallback = %q, want run", got)
	}
	if got := sanitizeContainerNameSegment("abcdefghijklmnopqrstuvwxyz0123456789"); len(got) != 24 {
		t.Errorf("sanitizeContainerNameSegment len = %d (%q), want 24", len(got), got)
	}

	if got := sanitizeTempSegment("Run-1_2/../../bad"); got != "Run-1_2bad" {
		t.Errorf("sanitizeTempSegment = %q, want Run-1_2bad", got)
	}
	if got := sanitizeTempSegment("!!!"); got != "run" {
		t.Errorf("sanitizeTempSegment fallback = %q, want run", got)
	}
}

func TestDetectWorkspaceChangesetID(t *testing.T) {
	dir := t.TempDir()
	if got := detectWorkspaceChangesetID(dir); got != "" {
		t.Fatalf("missing workspace.json = %q, want empty", got)
	}

	gsDir := filepath.Join(dir, ".gs")
	if err := os.MkdirAll(gsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wsPath := filepath.Join(gsDir, "workspace.json")

	if err := os.WriteFile(wsPath, []byte(`{"changeset_id":"cs_legacy"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := detectWorkspaceChangesetID(dir); got != "cs_legacy" {
		t.Fatalf("legacy changeset_id = %q, want cs_legacy", got)
	}

	if err := os.WriteFile(wsPath, []byte(`{"current_changeset_id":"cs_current","changeset_id":"cs_legacy"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := detectWorkspaceChangesetID(dir); got != "cs_current" {
		t.Fatalf("current_changeset_id = %q, want cs_current", got)
	}
}

func TestRewriteServerAddrForContainer(t *testing.T) {
	cases := []struct {
		addr   string
		target string
		want   string
	}{
		{"http://127.0.0.1:8080", "host.docker.internal", "http://host.docker.internal:8080"},
		{"http://localhost", "host.docker.internal", "http://host.docker.internal"},
		{"[::1]:50051", "192.168.64.1", "192.168.64.1:50051"},
		{"localhost", "host.containers.internal", "host.containers.internal"},
		{"https://api.gitslice.io:443", "host.docker.internal", "https://api.gitslice.io:443"},
		{"127.0.0.1:8080", "127.0.0.1", "127.0.0.1:8080"},
	}
	for _, tc := range cases {
		if got := rewriteServerAddrForContainer(tc.addr, tc.target); got != tc.want {
			t.Errorf("rewriteServerAddrForContainer(%q, %q) = %q, want %q", tc.addr, tc.target, got, tc.want)
		}
	}
}

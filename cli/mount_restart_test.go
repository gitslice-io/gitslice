package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestMountRestartWhenNoSupervisorRunning(t *testing.T) {
	home := t.TempDir()
	runDir := shortTempDir(t, "gsrun-")

	var stdout, stderr bytes.Buffer
	r := Runner{
		Home:   home,
		Env:    map[string]string{"XDG_RUNTIME_DIR": runDir},
		Stdout: &stdout,
		Stderr: &stderr,
	}
	if err := r.Run(context.Background(), []string{"mount", "restart"}); err != nil {
		t.Fatalf("gs mount restart failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "no mount supervisor is running") {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if err := r.Run(context.Background(), []string{"mount", "restart", "--json"}); err != nil {
		t.Fatalf("gs mount restart --json failed: %v\nstderr:\n%s", err, stderr.String())
	}
	var out mountRestartOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("invalid json %q: %v", stdout.String(), err)
	}
	if out.Restarted || out.Message != "no mount supervisor is running" {
		t.Fatalf("unexpected json output: %+v", out)
	}
}

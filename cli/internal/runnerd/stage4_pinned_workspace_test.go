package runnerd

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestExecuteAgentJobHydratesWorkspacePinnedToCommit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script test")
	}
	dir := t.TempDir()
	logFile := filepath.Join(dir, "gs-invocations.log")
	envFile := filepath.Join(dir, "agent-env.log")
	fakeGS := filepath.Join(dir, "gs")
	script := `#!/bin/sh
echo "$@" >> "` + logFile + `"
if [ "${1:-}" = "init" ] && [ "${2:-}" = "--warm-cache" ] && [ "${REJECT_WARM_CACHE:-0}" = "1" ]; then
  echo "Error: unknown flag: --warm-cache" >&2
  exit 1
fi
if [ "${1:-}" = "init" ] && [ "${FAIL_AT_FLAG:-0}" = "1" ]; then
  echo "Error: unknown flag: --at" >&2
  exit 1
fi
exit 0
`
	if err := os.WriteFile(fakeGS, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	readLines := func() []string {
		b, _ := os.ReadFile(logFile)
		trimmed := strings.TrimSpace(string(b))
		if trimmed == "" {
			return nil
		}
		return strings.Split(trimmed, "\n")
	}

	t.Run("passes --at commit alongside --warm-cache and exports GITSLICE_PINNED_COMMIT", func(t *testing.T) {
		_ = os.Remove(logFile)
		_ = os.Remove(envFile)
		res := ExecuteAgentJob(context.Background(), AgentExecOptions{
			RunID:            "arun_pin_1",
			Account:          "acme",
			AutomationID:     "ops/review",
			Folder:           "/acme/ops",
			EventKind:        "push",
			Harness:          "custom",
			EnabledHarnesses: []string{"custom"},
			CustomCmd:        `echo "PIN=$GITSLICE_PINNED_COMMIT" > "` + envFile + `"`,
			Slice:            "acme/checkout",
			PinnedCommitID:   "sha256:pinned111",
			GSToken:          "gs_tok_pin",
			ServerAddr:       "127.0.0.1:50051",
			GSBin:            fakeGS,
		})
		if res.Err != nil {
			t.Fatalf("ExecuteAgentJob failed: %+v", res)
		}
		lines := readLines()
		if len(lines) == 0 || lines[0] != "init --warm-cache --at sha256:pinned111 acme/checkout ." {
			t.Fatalf("unexpected gs init args: %v", lines)
		}
		envOut, err := os.ReadFile(envFile)
		if err != nil {
			t.Fatalf("read envFile: %v", err)
		}
		if strings.TrimSpace(string(envOut)) != "PIN=sha256:pinned111" {
			t.Fatalf("agent env = %q, want PIN=sha256:pinned111", strings.TrimSpace(string(envOut)))
		}
	})

	t.Run("preserves --at commit when retrying without --warm-cache", func(t *testing.T) {
		_ = os.Remove(logFile)
		t.Setenv("REJECT_WARM_CACHE", "1")
		res := ExecuteAgentJob(context.Background(), AgentExecOptions{
			RunID:            "arun_pin_2",
			Account:          "acme",
			AutomationID:     "ops/review",
			Folder:           "/acme/ops",
			EventKind:        "push",
			Harness:          "custom",
			EnabledHarnesses: []string{"custom"},
			CustomCmd:        "true",
			Slice:            "acme/checkout",
			PinnedCommitID:   "sha256:pinned222",
			GSToken:          "gs_tok_pin",
			ServerAddr:       "127.0.0.1:50051",
			GSBin:            fakeGS,
		})
		if res.Err != nil {
			t.Fatalf("ExecuteAgentJob fallback failed: %+v", res)
		}
		lines := readLines()
		if len(lines) < 2 ||
			lines[0] != "init --warm-cache --at sha256:pinned222 acme/checkout ." ||
			lines[1] != "init --at sha256:pinned222 acme/checkout ." {
			t.Fatalf("expected --at preserved across warm-cache fallback, got %v", lines)
		}
	})

	t.Run("explicit WarmCache=false still passes --at commit", func(t *testing.T) {
		_ = os.Remove(logFile)
		warmFalse := false
		res := ExecuteAgentJob(context.Background(), AgentExecOptions{
			RunID:            "arun_pin_3",
			Account:          "acme",
			AutomationID:     "ops/review",
			Folder:           "/acme/ops",
			EventKind:        "push",
			Harness:          "custom",
			EnabledHarnesses: []string{"custom"},
			CustomCmd:        "true",
			Slice:            "acme/checkout",
			PinnedCommitID:   "sha256:pinned333",
			WarmCache:        &warmFalse,
			GSToken:          "gs_tok_pin",
			ServerAddr:       "127.0.0.1:50051",
			GSBin:            fakeGS,
		})
		if res.Err != nil {
			t.Fatalf("ExecuteAgentJob warm=false failed: %+v", res)
		}
		lines := readLines()
		if len(lines) == 0 || lines[0] != "init --at sha256:pinned333 acme/checkout ." {
			t.Fatalf("expected plain pinned init, got %v", lines)
		}
	})

	t.Run("fails closed if pinned gs init fails (never silently drifts to head)", func(t *testing.T) {
		_ = os.Remove(logFile)
		t.Setenv("FAIL_AT_FLAG", "1")
		res := ExecuteAgentJob(context.Background(), AgentExecOptions{
			RunID:            "arun_pin_fail",
			Account:          "acme",
			AutomationID:     "ops/review",
			Folder:           "/acme/ops",
			EventKind:        "push",
			Harness:          "custom",
			EnabledHarnesses: []string{"custom"},
			CustomCmd:        "true",
			Slice:            "acme/checkout",
			PinnedCommitID:   "sha256:pinned444",
			GSToken:          "gs_tok_pin",
			ServerAddr:       "127.0.0.1:50051",
			GSBin:            fakeGS,
		})
		if res.Err == nil {
			t.Fatal("expected error when gs init --at fails")
		}
		lines := readLines()
		if len(lines) != 1 || lines[0] != "init --warm-cache --at sha256:pinned444 acme/checkout ." {
			t.Fatalf("must not silently retry without --at, got %v", lines)
		}
	})
}

func TestBuildMinimalContainerAgentEnvPinnedCommit(t *testing.T) {
	envWithPin := buildMinimalContainerAgentEnv("127.0.0.1:50051", AgentExecOptions{
		RunID:          "arun_1",
		Account:        "acme",
		Slice:          "acme/checkout",
		PinnedCommitID: "sha256:pin999",
		GSToken:        "tok",
	}, "claude")
	if envWithPin["GITSLICE_PINNED_COMMIT"] != "sha256:pin999" {
		t.Fatalf("GITSLICE_PINNED_COMMIT = %q, want sha256:pin999", envWithPin["GITSLICE_PINNED_COMMIT"])
	}

	envNoPin := buildMinimalContainerAgentEnv("127.0.0.1:50051", AgentExecOptions{
		RunID:   "arun_2",
		Account: "acme",
		Slice:   "acme/checkout",
		GSToken: "tok",
	}, "claude")
	if _, ok := envNoPin["GITSLICE_PINNED_COMMIT"]; ok {
		t.Fatalf("expected GITSLICE_PINNED_COMMIT omitted when empty, got %v", envNoPin["GITSLICE_PINNED_COMMIT"])
	}
}

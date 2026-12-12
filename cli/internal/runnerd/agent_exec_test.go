package runnerd

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseAgentHarnessesAndSelect(t *testing.T) {
	harnesses, err := ParseAgentHarnesses([]string{"claude,codex", "opencode", "agy"}, false)
	if err != nil {
		t.Fatalf("ParseAgentHarnesses: %v", err)
	}
	want := "claude,codex,opencode,agy"
	if got := strings.Join(harnesses, ","); got != want {
		t.Fatalf("harnesses = %q, want %q", got, want)
	}

	if _, err := ParseAgentHarnesses([]string{"custom"}, false); err == nil {
		t.Fatal("expected error for custom harness without --agent-cmd")
	}
	withCustom, err := ParseAgentHarnesses([]string{"claude"}, true)
	if err != nil {
		t.Fatalf("ParseAgentHarnesses(withCustom): %v", err)
	}
	if got := strings.Join(withCustom, ","); got != "claude,custom" {
		t.Fatalf("withCustom = %q, want claude,custom", got)
	}

	if _, err := ParseAgentHarnesses([]string{"unknown-cli"}, false); err == nil {
		t.Fatal("expected error for unknown harness")
	}

	sel, err := SelectHarness("auto", harnesses)
	if err != nil || sel != "claude" {
		t.Fatalf("SelectHarness(auto) = (%q, %v), want claude", sel, err)
	}
	sel, err = SelectHarness("agy", harnesses)
	if err != nil || sel != "agy" {
		t.Fatalf("SelectHarness(agy) = (%q, %v), want agy", sel, err)
	}
	if _, err := SelectHarness("codex", []string{"claude"}); err == nil {
		t.Fatal("expected error selecting disabled harness")
	}
}

func TestFormatHarnessStreamLine(t *testing.T) {
	claudeLine := `{"type":"assistant","message":{"content":[{"type":"text","text":"Editing parser.go"},{"type":"tool_use","name":"Edit"}]}}`
	if got := FormatHarnessStreamLine("claude", claudeLine); got != "Editing parser.go | [tool] Edit" {
		t.Fatalf("claude format = %q", got)
	}
	codexLine := `{"type":"item.completed","item":{"text":"Tests passed"}}`
	if got := FormatHarnessStreamLine("codex", codexLine); got != "Tests passed" {
		t.Fatalf("codex format = %q", got)
	}
	opencodeLine := `{"part":{"text":"Updated config"}}`
	if got := FormatHarnessStreamLine("opencode", opencodeLine); got != "Updated config" {
		t.Fatalf("opencode format = %q", got)
	}
	if got := FormatHarnessStreamLine("agy", "Plain progress line"); got != "Plain progress line" {
		t.Fatalf("agy format = %q", got)
	}
}

func TestExecuteAgentJobIsolatedConfigMaskingAndCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake harness test is unix-only")
	}

	// Build a fake harness binary that verifies isolated GS_CONFIG_DIR, reads
	// prompt from stdin, prints a secret that must be masked, and emits claude JSON.
	tmpBin := t.TempDir()
	fakeClaude := filepath.Join(tmpBin, "fake-claude")
	script := `#!/bin/sh
set -eu
PROMPT="$(cat)"
if [ ! -f "$GS_CONFIG_DIR/config.json" ]; then
  echo "missing isolated config.json" >&2
  exit 2
fi
grep -q "gsk_ephemeral_secret_token" "$GS_CONFIG_DIR/config.json"
echo '{"type":"assistant","message":{"content":[{"type":"text","text":"Handling prompt: '"$PROMPT"' with secret gsk_ephemeral_secret_token and API_KEY_VAL"}]}}'
`
	if err := os.WriteFile(fakeClaude, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// Ensure a host GS_TOKEN in parent env is NOT leaked into the child.
	t.Setenv("GS_TOKEN", "host_super_secret_should_not_leak")

	var mu sync.Mutex
	var logs []string
	res := ExecuteAgentJob(context.Background(), AgentExecOptions{
		RunID:             "arun_test_1",
		Account:           "acme",
		AutomationID:      "app/auto-fix",
		Folder:            "/acme/app",
		EventKind:         "issue.labeled",
		EventJSON:         `{"issue":{"number":7}}`,
		Harness:           "claude",
		EnabledHarnesses:  []string{"claude"},
		Model:             "claude-sonnet-4-6",
		MaxTurns:          10,
		Prompt:            "Fix issue #7",
		GSToken:           "gsk_ephemeral_secret_token",
		ServerAddr:        "127.0.0.1:50051",
		Sandbox:           AgentSandboxHost,
		Secrets:           map[string]string{"MY_API_KEY": "API_KEY_VAL"},
		SkipWorkspaceInit: true,
		BinOverrides:      map[string]string{"claude": fakeClaude},
		OnLogLine: func(_ string, line string) {
			mu.Lock()
			logs = append(logs, line)
			mu.Unlock()
		},
	})
	if res.Err != nil || res.ExitCode != 0 {
		t.Fatalf("ExecuteAgentJob failed: res=%+v logs=%v", res, logs)
	}
	if res.Harness != "claude" || res.Sandbox != AgentSandboxHost {
		t.Fatalf("unexpected res metadata: %+v", res)
	}
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "Handling prompt: Fix issue #7") {
		t.Fatalf("logs missing prompt line: %q", joined)
	}
	if strings.Contains(joined, "gsk_ephemeral_secret_token") || strings.Contains(joined, "API_KEY_VAL") {
		t.Fatalf("secret leaked in agent logs: %q", joined)
	}

	// Verify cancellation kills a sleeping agent subprocess quickly.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	cancelRes := ExecuteAgentJob(ctx, AgentExecOptions{
		RunID:             "arun_cancel_1",
		Account:           "acme",
		AutomationID:      "app/auto-fix",
		Harness:           "custom",
		EnabledHarnesses:  []string{"custom"},
		CustomCmd:         "sleep 30",
		GSToken:           "gsk_ephemeral_cancel",
		ServerAddr:        "127.0.0.1:50051",
		SkipWorkspaceInit: true,
		CancelGracePeriod: 500 * time.Millisecond,
	})
	if !cancelRes.Canceled || cancelRes.Err == nil {
		t.Fatalf("expected canceled result, got %+v", cancelRes)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("cancellation took too long: %s", elapsed)
	}
}

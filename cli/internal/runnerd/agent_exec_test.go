package runnerd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/internal/checkexec"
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
	if got := FormatHarnessStreamLine("agy", `{"event":"init","init":{"model":"gemini-4-neon-medium"}}`); got != "[init] model=gemini-4-neon-medium" {
		t.Fatalf("agy init format = %q", got)
	}
	if got := FormatHarnessStreamLine("agy", `{"event":"step_update","step_update":{"state":"ACTIVE","step_type":"agent_response","text_delta":"Auditing commit delta"}}`); got != "Auditing commit delta" {
		t.Fatalf("agy step_update format = %q", got)
	}
	if got := FormatHarnessStreamLine("agy", `{"event":"result","result":{"status":"SUCCESS","response":"Done"}}`); got != "[result] Done" {
		t.Fatalf("agy result format = %q", got)
	}
}

func TestBuildHarnessCommandNonInteractiveFlags(t *testing.T) {
	ctx := context.Background()

	agyCmd, agyStdin, err := BuildHarnessCommand(ctx, HarnessCommandSpec{
		Harness: "agy",
		Model:   "gemini-4-neon-medium",
		Prompt:  "Audit commits",
		WorkDir: t.TempDir(),
		Sandbox: AgentSandboxHost,
	})
	if err != nil {
		t.Fatalf("BuildHarnessCommand(agy): %v", err)
	}
	if agyStdin != nil {
		t.Fatalf("agy should pass prompt via -p=, not stdin")
	}
	wantAgy := "agy --output-format stream-json --mode auto --model gemini-4-neon-medium -p=Audit commits"
	if got := strings.Join(agyCmd.Args, " "); got != wantAgy {
		t.Fatalf("agy args = %q, want %q", got, wantAgy)
	}

	agySkipCmd, agySkipStdin, err := BuildHarnessCommand(ctx, HarnessCommandSpec{
		Harness:         "agy",
		Model:           "gemini-4-neon-high",
		Prompt:          "Audit commits",
		WorkDir:         t.TempDir(),
		Sandbox:         AgentSandboxHost,
		SkipPermissions: true,
	})
	if err != nil || agySkipStdin != nil {
		t.Fatalf("BuildHarnessCommand(agy skip-permissions): (%v, %v)", err, agySkipStdin)
	}
	wantAgySkip := "agy --output-format stream-json --dangerously-skip-permissions --model gemini-4-neon-high -p=Audit commits"
	if got := strings.Join(agySkipCmd.Args, " "); got != wantAgySkip {
		t.Fatalf("agy skip-permissions args = %q, want %q", got, wantAgySkip)
	}

	agyContainerCmd, _, err := BuildHarnessCommand(ctx, HarnessCommandSpec{
		Harness:       "agy",
		Model:         "gemini-4-neon-high",
		Prompt:        "Audit commits",
		WorkDir:       t.TempDir(),
		ConfigDir:     t.TempDir(),
		MetaDir:       t.TempDir(),
		Sandbox:       AgentSandboxContainer,
		Runtime:       checkexec.RuntimeInfo{Name: "docker", Path: "/usr/bin/docker"},
		Image:         "ghcr.io/acme/agy:v1",
		ContainerName: "gitslice-agent-agy-1",
	})
	if err != nil {
		t.Fatalf("BuildHarnessCommand(agy container): %v", err)
	}
	joinedAgyContainer := strings.Join(agyContainerCmd.Args, " ")
	if !strings.Contains(joinedAgyContainer, "agy --output-format stream-json --dangerously-skip-permissions --model gemini-4-neon-high -p=Audit commits") {
		t.Fatalf("agy container args missing --dangerously-skip-permissions: %q", joinedAgyContainer)
	}

	claudeCmd, claudeStdin, err := BuildHarnessCommand(ctx, HarnessCommandSpec{
		Harness:  "claude",
		Model:    "claude-sonnet-4-6",
		MaxTurns: 25,
		Prompt:   "Fix bug",
		WorkDir:  t.TempDir(),
		Sandbox:  AgentSandboxHost,
	})
	if err != nil || claudeStdin == nil {
		t.Fatalf("BuildHarnessCommand(claude): (%v, %v)", err, claudeStdin)
	}
	wantClaude := "claude -p --output-format stream-json --verbose --permission-mode bypassPermissions --max-turns 25 --model claude-sonnet-4-6"
	if got := strings.Join(claudeCmd.Args, " "); got != wantClaude {
		t.Fatalf("claude args = %q, want %q", got, wantClaude)
	}

	codexHostCmd, codexStdin, err := BuildHarnessCommand(ctx, HarnessCommandSpec{
		Harness: "codex",
		Model:   "o4-mini",
		Prompt:  "Check diff",
		WorkDir: t.TempDir(),
		Sandbox: AgentSandboxHost,
	})
	if err != nil || codexStdin == nil {
		t.Fatalf("BuildHarnessCommand(codex host): (%v, %v)", err, codexStdin)
	}
	wantCodexHost := "codex exec --json --skip-git-repo-check --sandbox workspace-write --model o4-mini -"
	if got := strings.Join(codexHostCmd.Args, " "); got != wantCodexHost {
		t.Fatalf("codex host args = %q, want %q", got, wantCodexHost)
	}

	codexSkipCmd, codexSkipStdin, err := BuildHarnessCommand(ctx, HarnessCommandSpec{
		Harness:         "codex",
		Model:           "o4-mini",
		Prompt:          "Check diff",
		WorkDir:         t.TempDir(),
		Sandbox:         AgentSandboxHost,
		SkipPermissions: true,
	})
	if err != nil || codexSkipStdin == nil {
		t.Fatalf("BuildHarnessCommand(codex skip-permissions): (%v, %v)", err, codexSkipStdin)
	}
	wantCodexSkip := "codex exec --json --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox --model o4-mini -"
	if got := strings.Join(codexSkipCmd.Args, " "); got != wantCodexSkip {
		t.Fatalf("codex skip-permissions args = %q, want %q", got, wantCodexSkip)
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

func TestResolveAgentSandboxImage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test is unix-only")
	}

	// Explicit override image is validated and returned directly without building.
	got, err := ResolveAgentSandboxImage(context.Background(), checkexec.RuntimeInfo{}, "agy", "ghcr.io/acme/agy:v1")
	if err != nil || got != "ghcr.io/acme/agy:v1" {
		t.Fatalf("override image = (%q, %v), want (ghcr.io/acme/agy:v1, nil)", got, err)
	}
	if _, err := ResolveAgentSandboxImage(context.Background(), checkexec.RuntimeInfo{}, "claude", "-bad-ref"); err == nil {
		t.Fatal("expected error for invalid override image ref")
	}

	// agy and custom without an explicit image return actionable errors.
	for _, h := range []string{"agy", "custom"} {
		_, err := ResolveAgentSandboxImage(context.Background(), checkexec.RuntimeInfo{Name: "docker", Path: "/bin/true"}, h, "")
		if err == nil || !strings.Contains(err.Error(), "--agent-image") || !strings.Contains(err.Error(), "action.agent.image") {
			t.Fatalf("harness %q without image: err = %v, want actionable error mentioning --agent-image and action.agent.image", h, err)
		}
	}

	// Built-in npm-installable harnesses generate deterministic Dockerfiles and build via BuildCachedDockerfile.
	tmpDir := t.TempDir()
	capturedDockerfile := filepath.Join(tmpDir, "captured.Dockerfile")
	fakeDocker := filepath.Join(tmpDir, "docker")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
if [ "$1" = "image" ] && [ "$2" = "inspect" ]; then
  exit 1
fi
if [ "$1" = "build" ]; then
  df=""
  prev=""
  for a in "$@"; do
    if [ "$prev" = "-f" ]; then
      df="$a"
      break
    fi
    prev="$a"
  done
  cp "$df" %q
  exit 0
fi
exit 0
`, capturedDockerfile)
	if err := os.WriteFile(fakeDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	rt := checkexec.RuntimeInfo{Name: "docker", Path: fakeDocker}
	for harness, pkg := range map[string]string{
		"claude":   "@anthropic-ai/claude-code",
		"codex":    "@openai/codex",
		"opencode": "opencode-ai",
	} {
		tag, err := ResolveAgentSandboxImage(context.Background(), rt, harness, "")
		if err != nil {
			t.Fatalf("ResolveAgentSandboxImage(%s): %v", harness, err)
		}
		if !strings.HasPrefix(tag, "gitslice-agent-sandbox/"+harness+":") {
			t.Fatalf("tag(%s) = %q, want prefix gitslice-agent-sandbox/%s:", harness, tag, harness)
		}
		dfBytes, err := os.ReadFile(capturedDockerfile)
		if err != nil {
			t.Fatalf("read captured Dockerfile: %v", err)
		}
		df := string(dfBytes)
		if !strings.Contains(df, "FROM node:22-bookworm-slim") || !strings.Contains(df, pkg) {
			t.Fatalf("Dockerfile for %s missing expected base/pkg:\n%s", harness, df)
		}
	}
}

func writeFakeRuntimeScript(t *testing.T, dir, binName, argsOut, envOut, cfgOut, logOut string, sleepOnRun bool) string {
	t.Helper()
	binPath := filepath.Join(dir, binName)
	argsTmp := argsOut + ".tmp"
	sleepBlock := ""
	if sleepOnRun {
		sleepBlock = "sleep 30\n"
	}
	script := fmt.Sprintf(`#!/bin/sh
set -eu
printf '%%s\n' "$*" >> %q
if [ "${1:-}" = "run" ]; then
  printf '%%s\n' "$@" > %q
  prev=""
  for a in "$@"; do
    if [ "$prev" = "--env-file" ] && [ -f "$a" ]; then
      cp "$a" %q
    fi
    if [ "$prev" = "-v" ]; then
      host_path="${a%%%%:*}"
      if [ ! -d "$host_path" ]; then
        echo "NON_DIR_MOUNT:$host_path" >&2
        exit 91
      fi
      case "$a" in
        *:/gitslice/config*)
          if [ -f "$host_path/config.json" ]; then
            cp "$host_path/config.json" %q
          fi
          ;;
      esac
    fi
    prev="$a"
  done
  mv %q %q
  %secho 'agent ran ok'
  exit 0
fi
exit 0
`, logOut, argsTmp, envOut, cfgOut, argsTmp, argsOut, sleepBlock)
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binPath
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	raw := strings.TrimRight(string(data), "\n")
	if raw == "" {
		return nil
	}
	return strings.Split(raw, "\n")
}

func waitForFileAndCancel(path string, cancel context.CancelFunc) {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			cancel()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
}

func parseEnvFileMap(t *testing.T, path string) (map[string]string, string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read env file %s: %v", path, err)
	}
	m := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok {
			m[k] = v
		}
	}
	return m, string(data)
}

func TestExecuteAgentJobContainerDirectoryMountsAgyAndServerRewrite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test is unix-only")
	}

	tmpDir := t.TempDir()
	argsOut := filepath.Join(tmpDir, "args.txt")
	envOut := filepath.Join(tmpDir, "env.txt")
	cfgOut := filepath.Join(tmpDir, "config.json")
	logOut := filepath.Join(tmpDir, "log.txt")
	fakeDocker := writeFakeRuntimeScript(t, tmpDir, "docker", argsOut, envOut, cfgOut, logOut, false)

	rt := checkexec.RuntimeInfo{Name: "docker", Path: fakeDocker}
	res := ExecuteAgentJob(context.Background(), AgentExecOptions{
		RunID:             "arun_agy_mounts",
		Account:           "acme",
		AutomationID:      "app/triage",
		Folder:            "/acme/app",
		EventKind:         "issue.opened",
		EventJSON:         `{"issue":1}`,
		Harness:           "agy",
		EnabledHarnesses:  []string{"agy"},
		Prompt:            "Triage issue 1",
		GSToken:           "gsk_ephemeral_agy",
		ServerAddr:        "127.0.0.1:50051",
		Insecure:          true,
		Sandbox:           AgentSandboxContainer,
		Image:             "ghcr.io/acme/agy-sandbox:v1",
		SkipWorkspaceInit: true,
		RuntimeOverride:   &rt,
	})
	if res.Err != nil || res.ExitCode != 0 {
		t.Fatalf("ExecuteAgentJob failed: %+v", res)
	}

	args := readLines(t, argsOut)
	joinedArgs := strings.Join(args, " ")

	// Verify directory-only mounts (fake script already failed with exit 91 on any non-directory mount).
	var mounts []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-v" {
			mounts = append(mounts, args[i+1])
		}
	}
	if len(mounts) != 3 {
		t.Fatalf("expected exactly 3 directory mounts, got %d: %v", len(mounts), mounts)
	}
	for _, wantSuffix := range []string{":/workspace", ":/gitslice/config", ":/gitslice/meta:ro"} {
		found := false
		for _, m := range mounts {
			if strings.HasSuffix(m, wantSuffix) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing mount with suffix %q in %v", wantSuffix, mounts)
		}
	}

	// Verify agy receives headless container permission-bypass flags and prompt argument.
	if !strings.Contains(joinedArgs, "--output-format stream-json --dangerously-skip-permissions -p=Triage issue 1") {
		t.Fatalf("agy argv missing headless flags/prompt: %s", joinedArgs)
	}

	// Verify loopback ServerAddr was rewritten for container config.json and env-file.
	cfgBytes, err := os.ReadFile(cfgOut)
	if err != nil {
		t.Fatalf("read captured config.json: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(cfgBytes, &cfg); err != nil {
		t.Fatalf("unmarshal config.json: %v", err)
	}
	if cfg["server_addr"] != "host.docker.internal:50051" {
		t.Fatalf("config.json server_addr = %v, want host.docker.internal:50051", cfg["server_addr"])
	}
	envMap, _ := parseEnvFileMap(t, envOut)
	if envMap["GITSLICE_SERVER"] != "host.docker.internal:50051" {
		t.Fatalf("GITSLICE_SERVER = %q, want host.docker.internal:50051", envMap["GITSLICE_SERVER"])
	}
	if envMap["GS_CONFIG_DIR"] != "/gitslice/config" || envMap["GITSLICE_PROMPT_FILE"] != "/gitslice/meta/prompt.md" || envMap["GITSLICE_EVENT_FILE"] != "/gitslice/meta/event.json" {
		t.Fatalf("unexpected container path env vars: %+v", envMap)
	}

	// Verify remote ServerAddr (e.g. api.gitslice.io) is left untouched.
	if got := rewriteServerAddrForContainer("api.gitslice.io:443", "host.docker.internal"); got != "api.gitslice.io:443" {
		t.Fatalf("remote server_addr rewritten unexpectedly: %q", got)
	}
}

func TestExecuteAgentJobContainerEnvFileProxyEnabledAndDisabled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test is unix-only")
	}

	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-raw-host-secret-value")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-host-secret-must-not-leak")
	t.Setenv("EXTRA_TOOL_TOKEN", "extra-token-value-123")

	t.Run("proxy_enabled", func(t *testing.T) {
		tmpDir := t.TempDir()
		argsOut := filepath.Join(tmpDir, "args.txt")
		envOut := filepath.Join(tmpDir, "env.txt")
		cfgOut := filepath.Join(tmpDir, "config.json")
		logOut := filepath.Join(tmpDir, "log.txt")
		fakeDocker := writeFakeRuntimeScript(t, tmpDir, "docker", argsOut, envOut, cfgOut, logOut, false)
		rt := checkexec.RuntimeInfo{Name: "docker", Path: fakeDocker}

		res := ExecuteAgentJob(context.Background(), AgentExecOptions{
			RunID:             "arun_proxy_on",
			Account:           "acme",
			AutomationID:      "app/fix",
			Harness:           "claude",
			EnabledHarnesses:  []string{"claude"},
			Prompt:            "Fix bug",
			GSToken:           "gsk_run_tok_1",
			ServerAddr:        "api.gitslice.io:443",
			Sandbox:           AgentSandboxContainer,
			Image:             "ghcr.io/acme/claude:v1",
			PassEnvKeys:       []string{"EXTRA_TOOL_TOKEN"},
			AllowedHosts:      []string{"registry.npmjs.org"},
			SkipWorkspaceInit: true,
			RuntimeOverride:   &rt,
		})
		if res.Err != nil || res.ExitCode != 0 {
			t.Fatalf("ExecuteAgentJob(proxy_enabled) failed: %+v", res)
		}

		envMap, rawEnv := parseEnvFileMap(t, envOut)
		if !strings.HasPrefix(envMap["ANTHROPIC_BASE_URL"], "http://host.docker.internal:") || !strings.HasSuffix(envMap["ANTHROPIC_BASE_URL"], "/llm/anthropic") {
			t.Fatalf("ANTHROPIC_BASE_URL = %q, want http://host.docker.internal:<port>/llm/anthropic", envMap["ANTHROPIC_BASE_URL"])
		}
		if !strings.HasPrefix(envMap["ANTHROPIC_API_KEY"], "gsap_") {
			t.Fatalf("ANTHROPIC_API_KEY = %q, want dummy gsap_* token", envMap["ANTHROPIC_API_KEY"])
		}
		if strings.Contains(rawEnv, "sk-ant-raw-host-secret-value") {
			t.Fatalf("raw host ANTHROPIC_API_KEY leaked into --env-file:\n%s", rawEnv)
		}
		if !strings.HasPrefix(envMap["HTTP_PROXY"], "http://host.docker.internal:") || !strings.HasPrefix(envMap["HTTPS_PROXY"], "http://host.docker.internal:") {
			t.Fatalf("missing HTTP_PROXY/HTTPS_PROXY in env-file: %+v", envMap)
		}
		if envMap["EXTRA_TOOL_TOKEN"] != "extra-token-value-123" {
			t.Fatalf("non-LLM PassEnvKeys entry missing: got %q", envMap["EXTRA_TOOL_TOKEN"])
		}
		if _, leaked := envMap["AWS_SECRET_ACCESS_KEY"]; leaked {
			t.Fatalf("arbitrary host env AWS_SECRET_ACCESS_KEY leaked into --env-file")
		}
	})

	t.Run("proxy_disabled", func(t *testing.T) {
		tmpDir := t.TempDir()
		argsOut := filepath.Join(tmpDir, "args.txt")
		envOut := filepath.Join(tmpDir, "env.txt")
		cfgOut := filepath.Join(tmpDir, "config.json")
		logOut := filepath.Join(tmpDir, "log.txt")
		fakeDocker := writeFakeRuntimeScript(t, tmpDir, "docker", argsOut, envOut, cfgOut, logOut, false)
		rt := checkexec.RuntimeInfo{Name: "docker", Path: fakeDocker}

		useProxy := false
		res := ExecuteAgentJob(context.Background(), AgentExecOptions{
			RunID:             "arun_proxy_off",
			Account:           "acme",
			AutomationID:      "app/fix",
			Harness:           "claude",
			EnabledHarnesses:  []string{"claude"},
			Prompt:            "Fix bug",
			GSToken:           "gsk_run_tok_2",
			ServerAddr:        "api.gitslice.io:443",
			Sandbox:           AgentSandboxContainer,
			Image:             "ghcr.io/acme/claude:v1",
			PassEnvKeys:       []string{"EXTRA_TOOL_TOKEN"},
			UseProxy:          &useProxy,
			SkipWorkspaceInit: true,
			RuntimeOverride:   &rt,
		})
		if res.Err != nil || res.ExitCode != 0 {
			t.Fatalf("ExecuteAgentJob(proxy_disabled) failed: %+v", res)
		}

		envMap, _ := parseEnvFileMap(t, envOut)
		if envMap["ANTHROPIC_API_KEY"] != "sk-ant-raw-host-secret-value" {
			t.Fatalf("expected allowlisted ANTHROPIC_API_KEY when proxy disabled, got %q", envMap["ANTHROPIC_API_KEY"])
		}
		if envMap["EXTRA_TOOL_TOKEN"] != "extra-token-value-123" {
			t.Fatalf("expected EXTRA_TOOL_TOKEN when proxy disabled, got %q", envMap["EXTRA_TOOL_TOKEN"])
		}
		if _, hasProxy := envMap["HTTP_PROXY"]; hasProxy {
			t.Fatalf("unexpected HTTP_PROXY when proxy disabled")
		}
		if _, hasBase := envMap["ANTHROPIC_BASE_URL"]; hasBase {
			t.Fatalf("unexpected ANTHROPIC_BASE_URL when proxy disabled")
		}
		if _, leaked := envMap["AWS_SECRET_ACCESS_KEY"]; leaked {
			t.Fatalf("arbitrary host env AWS_SECRET_ACCESS_KEY leaked when proxy disabled")
		}
	})
}

func TestExecuteAgentJobDockerHardeningAndCancelCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test is unix-only")
	}

	tmpDir := t.TempDir()
	argsOut := filepath.Join(tmpDir, "args.txt")
	envOut := filepath.Join(tmpDir, "env.txt")
	cfgOut := filepath.Join(tmpDir, "config.json")
	logOut := filepath.Join(tmpDir, "log.txt")
	fakeDocker := writeFakeRuntimeScript(t, tmpDir, "docker", argsOut, envOut, cfgOut, logOut, true)
	rt := checkexec.RuntimeInfo{Name: "docker", Path: fakeDocker}

	ctx, cancel := context.WithCancel(context.Background())
	go waitForFileAndCancel(argsOut, cancel)

	res := ExecuteAgentJob(ctx, AgentExecOptions{
		RunID:             "arun_docker_cancel",
		Account:           "acme",
		AutomationID:      "app/fix",
		Harness:           "claude",
		EnabledHarnesses:  []string{"claude"},
		Prompt:            "Fix bug",
		GSToken:           "gsk_docker_cancel",
		ServerAddr:        "api.gitslice.io:443",
		Sandbox:           AgentSandboxContainer,
		Image:             "ghcr.io/acme/claude:v1",
		Memory:            "4g",
		CPUs:              "2",
		SkipWorkspaceInit: true,
		RuntimeOverride:   &rt,
		CancelGracePeriod: 300 * time.Millisecond,
	})
	if !res.Canceled || res.Err == nil {
		t.Fatalf("expected canceled result, got %+v", res)
	}

	args := readLines(t, argsOut)
	joined := strings.Join(args, " ")
	var containerName string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--name" {
			containerName = args[i+1]
			break
		}
	}
	if !strings.HasPrefix(containerName, "gitslice-agent-") {
		t.Fatalf("container name = %q, want gitslice-agent-*", containerName)
	}
	for _, want := range []string{
		"--rm",
		"-i",
		"--security-opt=no-new-privileges",
		"--cap-drop=ALL",
		"--pids-limit=512",
		"--memory=4g",
		"--cpus=2",
		"--label gitslice.managed=1",
		"-w /workspace",
		"-- ghcr.io/acme/claude:v1",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("docker args missing %q:\n%s", want, joined)
		}
	}
	if runtime.GOOS == "linux" && !strings.Contains(joined, "--add-host=host.docker.internal:host-gateway") {
		t.Fatalf("Linux docker args missing host-gateway flag:\n%s", joined)
	}

	logText := strings.Join(readLines(t, logOut), "\n")
	wantCleanup := "rm -f -v -- " + containerName
	if !strings.Contains(logText, wantCleanup) {
		t.Fatalf("docker cancel cleanup missing %q; log:\n%s", wantCleanup, logText)
	}
}

func TestExecuteAgentJobAppleContainerHardeningAndCancelCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test is unix-only")
	}

	tmpDir := t.TempDir()
	argsOut := filepath.Join(tmpDir, "args.txt")
	envOut := filepath.Join(tmpDir, "env.txt")
	cfgOut := filepath.Join(tmpDir, "config.json")
	logOut := filepath.Join(tmpDir, "log.txt")
	fakeApple := writeFakeRuntimeScript(t, tmpDir, "container", argsOut, envOut, cfgOut, logOut, true)
	rt := checkexec.RuntimeInfo{Name: checkexec.AppleContainerRuntimeName, Path: fakeApple}

	ctx, cancel := context.WithCancel(context.Background())
	go waitForFileAndCancel(argsOut, cancel)

	res := ExecuteAgentJob(ctx, AgentExecOptions{
		RunID:             "arun_apple_cancel",
		Account:           "acme",
		AutomationID:      "app/fix",
		Harness:           "claude",
		EnabledHarnesses:  []string{"claude"},
		Prompt:            "Fix bug",
		GSToken:           "gsk_apple_cancel",
		ServerAddr:        "api.gitslice.io:443",
		Sandbox:           AgentSandboxContainer,
		Image:             "ghcr.io/acme/claude:v1",
		Memory:            "6g",
		CPUs:              "3",
		SkipWorkspaceInit: true,
		RuntimeOverride:   &rt,
		CancelGracePeriod: 300 * time.Millisecond,
	})
	if !res.Canceled || res.Err == nil {
		t.Fatalf("expected canceled result, got %+v", res)
	}

	args := readLines(t, argsOut)
	joined := strings.Join(args, " ")
	var containerName string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--name" {
			containerName = args[i+1]
			break
		}
	}
	if !strings.HasPrefix(containerName, "gitslice-agent-") {
		t.Fatalf("container name = %q, want gitslice-agent-*", containerName)
	}
	wantTokens := []string{
		"--rm",
		"-i",
		"--name " + containerName,
		"--cap-drop ALL",
		"--memory 6g",
		"--cpus 3",
		"--label gitslice.managed=1",
		"-w /workspace",
		"ghcr.io/acme/claude:v1",
	}
	if arch := checkexec.AppleContainerArch(); arch != "" {
		wantTokens = append(wantTokens, "--arch "+arch)
	}
	for _, want := range wantTokens {
		if !strings.Contains(joined, want) {
			t.Fatalf("Apple container args missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "--security-opt=") || strings.Contains(joined, "--pids-limit=") {
		t.Fatalf("Apple container args should not include Docker-only flags:\n%s", joined)
	}

	logText := strings.Join(readLines(t, logOut), "\n")
	wantCleanup := "delete --force " + containerName
	if !strings.Contains(logText, wantCleanup) {
		t.Fatalf("Apple container cancel cleanup missing %q; log:\n%s", wantCleanup, logText)
	}
}

func TestExecuteAgentJobPodmanHardeningAndProxyHost(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test is unix-only")
	}

	t.Setenv("OPENAI_API_KEY", "sk-openai-real-key")
	tmpDir := t.TempDir()
	argsOut := filepath.Join(tmpDir, "args.txt")
	envOut := filepath.Join(tmpDir, "env.txt")
	cfgOut := filepath.Join(tmpDir, "config.json")
	logOut := filepath.Join(tmpDir, "log.txt")
	fakePodman := writeFakeRuntimeScript(t, tmpDir, "podman", argsOut, envOut, cfgOut, logOut, false)
	rt := checkexec.RuntimeInfo{Name: "podman", Path: fakePodman, Rootless: true}

	res := ExecuteAgentJob(context.Background(), AgentExecOptions{
		RunID:             "arun_podman_1",
		Account:           "acme",
		AutomationID:      "app/fix",
		Harness:           "codex",
		EnabledHarnesses:  []string{"codex"},
		Prompt:            "Fix bug",
		GSToken:           "gsk_podman_tok",
		ServerAddr:        "api.gitslice.io:443",
		Sandbox:           AgentSandboxContainer,
		Image:             "ghcr.io/acme/codex:v1",
		SkipWorkspaceInit: true,
		RuntimeOverride:   &rt,
	})
	if res.Err != nil || res.ExitCode != 0 {
		t.Fatalf("ExecuteAgentJob(podman) failed: %+v", res)
	}

	joined := strings.Join(readLines(t, argsOut), " ")
	for _, want := range []string{"--security-opt=no-new-privileges", "--cap-drop=ALL", "--pids-limit=512"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("podman args missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "host-gateway") {
		t.Fatalf("podman should not pass Docker-only --add-host=host.docker.internal:host-gateway:\n%s", joined)
	}
	envMap, rawEnv := parseEnvFileMap(t, envOut)
	if !strings.HasPrefix(envMap["OPENAI_BASE_URL"], "http://host.containers.internal:") {
		t.Fatalf("OPENAI_BASE_URL = %q, want http://host.containers.internal:*", envMap["OPENAI_BASE_URL"])
	}
	if strings.Contains(rawEnv, "sk-openai-real-key") {
		t.Fatalf("raw OPENAI_API_KEY leaked into podman --env-file")
	}
}

func TestExecuteAgentJobWarmCacheInitAndFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake gs test is unix-only")
	}

	// Fake gs binary that logs invocations and rejects --warm-cache when REJECT_WARM_CACHE=1.
	tmpDir := t.TempDir()
	gsLog := filepath.Join(tmpDir, "gs.log")
	fakeGS := filepath.Join(tmpDir, "gs")
	gsScript := fmt.Sprintf(`#!/bin/sh
set -eu
printf '%%s\n' "$*" >> %q
if [ "${1:-}" = "init" ] && [ "${2:-}" = "--warm-cache" ] && [ "${REJECT_WARM_CACHE:-0}" = "1" ]; then
  echo "Error: unknown flag: --warm-cache" >&2
  exit 1
fi
exit 0
`, gsLog)
	if err := os.WriteFile(fakeGS, []byte(gsScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Default WarmCache (nil -> true) passes --warm-cache.
	res := ExecuteAgentJob(context.Background(), AgentExecOptions{
		RunID:            "arun_warm_default",
		Harness:          "custom",
		EnabledHarnesses: []string{"custom"},
		CustomCmd:        "true",
		Slice:            "acme/app",
		GSToken:          "gsk_warm_1",
		ServerAddr:       "127.0.0.1:50051",
		GSBin:            fakeGS,
	})
	if res.Err != nil {
		t.Fatalf("default warm-cache run failed: %+v", res)
	}
	lines := readLines(t, gsLog)
	if len(lines) == 0 || lines[0] != "init --warm-cache acme/app ." {
		t.Fatalf("expected init --warm-cache, got %v", lines)
	}

	// 2. Unknown --warm-cache flag triggers automatic fallback retry without --warm-cache.
	_ = os.Remove(gsLog)
	t.Setenv("REJECT_WARM_CACHE", "1")
	res = ExecuteAgentJob(context.Background(), AgentExecOptions{
		RunID:            "arun_warm_fallback",
		Harness:          "custom",
		EnabledHarnesses: []string{"custom"},
		CustomCmd:        "true",
		Slice:            "acme/app",
		GSToken:          "gsk_warm_2",
		ServerAddr:       "127.0.0.1:50051",
		GSBin:            fakeGS,
	})
	if res.Err != nil {
		t.Fatalf("warm-cache fallback run failed: %+v", res)
	}
	lines = readLines(t, gsLog)
	if len(lines) < 2 || lines[0] != "init --warm-cache acme/app ." || lines[1] != "init acme/app ." {
		t.Fatalf("expected warm-cache retry fallback, got %v", lines)
	}

	// 3. Explicit WarmCache=false skips --warm-cache directly.
	_ = os.Remove(gsLog)
	warmFalse := false
	res = ExecuteAgentJob(context.Background(), AgentExecOptions{
		RunID:            "arun_warm_false",
		Harness:          "custom",
		EnabledHarnesses: []string{"custom"},
		CustomCmd:        "true",
		Slice:            "acme/app",
		WarmCache:        &warmFalse,
		GSToken:          "gsk_warm_3",
		ServerAddr:       "127.0.0.1:50051",
		GSBin:            fakeGS,
	})
	if res.Err != nil {
		t.Fatalf("warm-cache=false run failed: %+v", res)
	}
	lines = readLines(t, gsLog)
	if len(lines) == 0 || lines[0] != "init acme/app ." {
		t.Fatalf("expected plain init without --warm-cache, got %v", lines)
	}
}

func TestExecuteAgentJobSuppressesFrictionOnlyForBootstrapCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake gs test is unix-only")
	}

	tmpDir := t.TempDir()
	gsLog := filepath.Join(tmpDir, "gs.env.log")
	agentEnvFile := filepath.Join(tmpDir, "agent.env")
	fakeGS := filepath.Join(tmpDir, "gs")
	gsScript := fmt.Sprintf(`#!/bin/sh
set -eu
printf '%%s|%%s\n' "$*" "${GITSLICE_SUPPRESS_FRICTION:-}" >> %q
if [ "${1:-}" = "workspace" ] && [ "${2:-}" = "agent-setup" ]; then
  exit 1
fi
exit 0
`, gsLog)
	if err := os.WriteFile(fakeGS, []byte(gsScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// Ensure a host-side suppress flag does not leak into the child agent env.
	t.Setenv("GITSLICE_SUPPRESS_FRICTION", "1")
	warmFalse := false
	res := ExecuteAgentJob(context.Background(), AgentExecOptions{
		RunID:            "arun_bootstrap_friction",
		Harness:          "custom",
		EnabledHarnesses: []string{"custom"},
		CustomCmd:        fmt.Sprintf("printf '%%s' \"${GITSLICE_SUPPRESS_FRICTION:-}\" > %q", agentEnvFile),
		Slice:            "acme/app",
		WarmCache:        &warmFalse,
		GSToken:          "gsk_friction_1",
		ServerAddr:       "127.0.0.1:50051",
		GSBin:            fakeGS,
	})
	if res.Err != nil {
		t.Fatalf("agent job failed: %+v", res)
	}

	lines := readLines(t, gsLog)
	if len(lines) < 2 {
		t.Fatalf("expected init and workspace agent-setup invocations, got %v", lines)
	}
	if lines[0] != "init acme/app .|1" {
		t.Fatalf("expected gs init to run with GITSLICE_SUPPRESS_FRICTION=1, got %q", lines[0])
	}
	if lines[1] != "workspace agent-setup|1" {
		t.Fatalf("expected gs workspace agent-setup to run with GITSLICE_SUPPRESS_FRICTION=1, got %q", lines[1])
	}

	agentVal, err := os.ReadFile(agentEnvFile)
	if err != nil {
		t.Fatalf("read agent env file: %v", err)
	}
	if strings.TrimSpace(string(agentVal)) != "" {
		t.Fatalf("expected child agent env to not inherit GITSLICE_SUPPRESS_FRICTION, got %q", string(agentVal))
	}
}

func TestAgentIsolatedConfigAndEnvEnableTranscriptAndLocalCI(t *testing.T) {
	dir := t.TempDir()
	hostCfgDir := filepath.Join(dir, "host-cfg")
	if err := os.MkdirAll(hostCfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeIsolatedGSConfig(hostCfgDir, "api.gitslice.io:443", "gsk_ephemeral", false, "agy", true); err != nil {
		t.Fatalf("writeIsolatedGSConfig(host): %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(hostCfgDir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var hostCfg map[string]any
	if err := json.Unmarshal(raw, &hostCfg); err != nil {
		t.Fatal(err)
	}
	if hostCfg["attach_conversation"] != true || hostCfg["conversation_mode"] != "messages" || hostCfg["conversation_harness"] != "agy" || hostCfg["local_ci"] != true {
		t.Fatalf("unexpected host isolated config: %+v", hostCfg)
	}

	ctrCfgDir := filepath.Join(dir, "ctr-cfg")
	if err := os.MkdirAll(ctrCfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeIsolatedGSConfig(ctrCfgDir, "api.gitslice.io:443", "gsk_ephemeral", false, "claude", false); err != nil {
		t.Fatalf("writeIsolatedGSConfig(container): %v", err)
	}
	rawCtr, err := os.ReadFile(filepath.Join(ctrCfgDir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ctrCfg map[string]any
	if err := json.Unmarshal(rawCtr, &ctrCfg); err != nil {
		t.Fatal(err)
	}
	if ctrCfg["attach_conversation"] != true || ctrCfg["conversation_harness"] != "claude" {
		t.Fatalf("unexpected container isolated config: %+v", ctrCfg)
	}
	if _, exists := ctrCfg["local_ci"]; exists {
		t.Fatalf("expected container config to omit local_ci, got %+v", ctrCfg)
	}

	parentEnv := []string{
		"PATH=/usr/bin",
		"GS_TOKEN=host_secret",
		"AGY_CONVERSATION_ID=parent-conv-should-be-stripped",
		"CLAUDE_SESSION_ID=parent-claude-should-be-stripped",
		"GS_TRANSCRIPT_PATH=/tmp/parent-transcript.jsonl",
	}
	env := buildIsolatedAgentEnv(parentEnv, hostCfgDir, "/tmp/event.json", "/tmp/prompt.md", AgentExecOptions{
		RunID:      "arun_1",
		GSToken:    "gsk_ephemeral",
		ServerAddr: "api.gitslice.io:443",
	}, "agy")
	envMap := parseHostEnvMap(env)
	if envMap["GS_CONVERSATION_HARNESS"] != "agy" || envMap["GITSLICE_LOCAL_CI"] != "1" {
		t.Fatalf("expected GS_CONVERSATION_HARNESS=agy and GITSLICE_LOCAL_CI=1, got %+v", envMap)
	}
	for _, stripped := range []string{"AGY_CONVERSATION_ID", "CLAUDE_SESSION_ID", "GS_TRANSCRIPT_PATH"} {
		if v, ok := envMap[stripped]; ok {
			t.Fatalf("expected parent %s to be stripped, got %q", stripped, v)
		}
	}
}

func TestExtractHarnessSessionID(t *testing.T) {
	cases := []struct {
		harness string
		line    string
		want    string
	}{
		{"agy", `{"event":"init","init":{"conversation_id":"conv-agy-1","model":"gemini-3"}}`, "conv-agy-1"},
		{"claude", `{"type":"system","session_id":"sess-claude-2"}`, "sess-claude-2"},
		{"codex", `{"type":"thread.started","thread_id":"thr-codex-3"}`, "thr-codex-3"},
		{"opencode", `{"type":"text","sessionID":"ses-oc-4"}`, "ses-oc-4"},
		{"agy", `plain text line`, ""},
	}
	for _, tc := range cases {
		if got := ExtractHarnessSessionID(tc.harness, tc.line); got != tc.want {
			t.Errorf("ExtractHarnessSessionID(%q, %q) = %q, want %q", tc.harness, tc.line, got, tc.want)
		}
	}
}

func TestExecuteAgentJobDetectsStateJSONAndRunsPostRunTranscriptAttach(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test is unix-only")
	}
	dir := t.TempDir()
	gsLog := filepath.Join(dir, "gs.log")
	gsEnvLog := filepath.Join(dir, "gs.env")
	fakeGS := filepath.Join(dir, "gs")
	gsScript := fmt.Sprintf(`#!/bin/sh
set -eu
printf '%%s\n' "$*" >> %q
printf 'AGY_CONVERSATION_ID=%%s\nGS_CONVERSATION_HARNESS=%%s\nGITSLICE_LOCAL_CI=%%s\n' "${AGY_CONVERSATION_ID:-}" "${GS_CONVERSATION_HARNESS:-}" "${GITSLICE_LOCAL_CI:-}" > %q
echo "attached conversation"
`, gsLog, gsEnvLog)
	if err := os.WriteFile(fakeGS, []byte(gsScript), 0o755); err != nil {
		t.Fatal(err)
	}

	fakeAgy := filepath.Join(dir, "agy")
	agyScript := `#!/bin/sh
set -eu
echo '{"event":"init","init":{"conversation_id":"conv-agy-99","model":"gemini-3"}}'
mkdir -p .gs
printf '{"current_changeset_id":"cs_state_42","base_commit_id":"c1"}\n' > .gs/state.json
echo '{"event":"result","result":{"response":"done"}}'
`
	if err := os.WriteFile(fakeAgy, []byte(agyScript), 0o755); err != nil {
		t.Fatal(err)
	}

	res := ExecuteAgentJob(context.Background(), AgentExecOptions{
		RunID:             "arun_attach_1",
		Harness:           "agy",
		EnabledHarnesses:  []string{"agy"},
		SkipWorkspaceInit: true,
		GSToken:           "gsk_attach_1",
		ServerAddr:        "127.0.0.1:50051",
		GSBin:             fakeGS,
		BinOverrides:      map[string]string{"agy": fakeAgy},
	})
	if res.Err != nil {
		t.Fatalf("ExecuteAgentJob failed: %+v", res)
	}
	if res.ChangesetID != "cs_state_42" || res.Outputs["changeset_id"] != "cs_state_42" {
		t.Fatalf("detected changeset = (%q, %+v), want cs_state_42", res.ChangesetID, res.Outputs)
	}
	lines := readLines(t, gsLog)
	wantCmd := "cs attach-conversation cs_state_42 --if-missing --harness agy"
	if len(lines) != 1 || lines[0] != wantCmd {
		t.Fatalf("post-run gs invocations = %v, want [%q]", lines, wantCmd)
	}
	envBytes, err := os.ReadFile(gsEnvLog)
	if err != nil {
		t.Fatal(err)
	}
	envText := string(envBytes)
	if !strings.Contains(envText, "AGY_CONVERSATION_ID=conv-agy-99") ||
		!strings.Contains(envText, "GS_CONVERSATION_HARNESS=agy") ||
		!strings.Contains(envText, "GITSLICE_LOCAL_CI=1") {
		t.Fatalf("unexpected post-run env:\n%s", envText)
	}
}

func TestExecuteAgentJobFailsOnHeadlessAGYPermissionAutoDenialAbort(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test is unix-only")
	}
	dir := t.TempDir()
	fakeAgy := filepath.Join(dir, "agy")
	agyScript := `#!/bin/sh
set -eu
echo '{"event":"init","init":{"conversation_id":"conv-agy-denied","model":"gemini-3"}}'
echo 'jetski: no output produced — a tool required the "command" permission that headless mode cannot prompt for, so it was auto-denied' >&2
echo '{"event":"result","result":{"status":"SUCCESS"}}'
exit 0
`
	if err := os.WriteFile(fakeAgy, []byte(agyScript), 0o755); err != nil {
		t.Fatal(err)
	}

	res := ExecuteAgentJob(context.Background(), AgentExecOptions{
		RunID:             "arun_agy_denied_1",
		Harness:           "agy",
		EnabledHarnesses:  []string{"agy"},
		SkipWorkspaceInit: true,
		GSToken:           "gsk_test",
		ServerAddr:        "127.0.0.1:50051",
		BinOverrides:      map[string]string{"agy": fakeAgy},
	})
	if res.Err == nil {
		t.Fatalf("expected non-nil error when agy aborts with headless permission auto-denial, got %+v", res)
	}
	if res.ExitCode == 0 || res.Outputs["exit_code"] == "0" {
		t.Fatalf("expected non-zero exit code on agy abort, got exit=%d outputs=%+v", res.ExitCode, res.Outputs)
	}
	if !strings.Contains(res.Err.Error(), "jetski: no output produced") {
		t.Fatalf("err = %q, want mention of jetski no output abort", res.Err.Error())
	}
}

func TestDetectHarnessAbortErrorIgnoresJSONToolOutputAndQuotedProse(t *testing.T) {
	// Tool output containing a literal abort line (e.g. from gs feedback list or
	// reading a failed run log / test file) must never trigger a false abort.
	toolStepLine := `{"event":"step_update","step_update":{"step_type":"tool","state":"DONE","tool_name":"run_command","tool_info":{"name":"run_command","output":"jetski: no output produced — a tool required the \"command\" permission that headless mode cannot prompt for, so it was auto-denied"}}}`
	if got := DetectHarnessAbortError("agy", toolStepLine); got != "" {
		t.Fatalf("DetectHarnessAbortError(tool_info.output) = %q, want empty", got)
	}

	// Agent prose quoting issue #5 in a markdown report must not trigger a false abort.
	quotedResult := `{"event":"result","result":{"status":"SUCCESS","response":"### Audit\n- Closed #5 ('jetski: no output produced — headless mode cannot prompt for, so it was auto-denied') verified resolved."}}`
	if got := DetectHarnessAbortError("agy", quotedResult); got != "" {
		t.Fatalf("DetectHarnessAbortError(quoted prose result) = %q, want empty", got)
	}
	quotedDelta := `{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"- Issue #5 quoted 'jetski: no output produced' in closed feedback"}}`
	if got := DetectHarnessAbortError("agy", quotedDelta); got != "" {
		t.Fatalf("DetectHarnessAbortError(quoted prose delta) = %q, want empty", got)
	}

	// Direct structured abort lines in result.response, error events, or plain stderr still fail
	// for both the current "agy: no output produced" and legacy "jetski: no output produced" prefixes.
	directResult := `{"event":"result","result":{"status":"SUCCESS","response":"jetski: no output produced — a tool required the \"command\" permission that headless mode cannot prompt for, so it was auto-denied"}}`
	if got := DetectHarnessAbortError("agy", directResult); !strings.HasPrefix(got, "jetski: no output produced") {
		t.Fatalf("DetectHarnessAbortError(direct result) = %q, want jetski abort", got)
	}
	directAgyResult := `{"event":"result","result":{"status":"SUCCESS","response":"agy: no output produced — a tool required the \"command\" permission that headless mode cannot prompt for, so it was auto-denied"}}`
	if got := DetectHarnessAbortError("agy", directAgyResult); !strings.HasPrefix(got, "agy: no output produced") {
		t.Fatalf("DetectHarnessAbortError(direct agy result) = %q, want agy abort", got)
	}
	directAgyErrDelta := `{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"Error: agy: no output produced"}}`
	if got := DetectHarnessAbortError("agy", directAgyErrDelta); !strings.HasPrefix(got, "Error: agy: no output produced") {
		t.Fatalf("DetectHarnessAbortError(direct agy error delta) = %q, want agy abort", got)
	}
	quotedAgyResult := `{"event":"result","result":{"status":"SUCCESS","response":"### Audit\n- Fixed #16 ('agy: no output produced — headless mode cannot prompt for, so it was auto-denied')."}}`
	if got := DetectHarnessAbortError("agy", quotedAgyResult); got != "" {
		t.Fatalf("DetectHarnessAbortError(quoted agy prose result) = %q, want empty", got)
	}
	errEvent := `{"event":"error","error":"permission auto-denied"}`
	if got := DetectHarnessAbortError("agy", errEvent); got != "permission auto-denied" {
		t.Fatalf("DetectHarnessAbortError(error event) = %q, want permission auto-denied", got)
	}
	plainLine := `jetski: no output produced — a tool required the "command" permission that headless mode cannot prompt for, so it was auto-denied`
	if got := DetectHarnessAbortError("agy", plainLine); got != plainLine {
		t.Fatalf("DetectHarnessAbortError(plain line) = %q, want %q", got, plainLine)
	}
	plainAgyLine := `agy: no output produced`
	if got := DetectHarnessAbortError("agy", plainAgyLine); got != plainAgyLine {
		t.Fatalf("DetectHarnessAbortError(plain agy line) = %q, want %q", got, plainAgyLine)
	}
}

func TestExecuteAgentJobSucceedsWhenToolOutputQuotesAGYAbortAndCapturesLaterRealAbort(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test is unix-only")
	}

	// 1. Succeeding run whose tool_info.output quotes the abort phrase stays green.
	dir := t.TempDir()
	fakeAgyOK := filepath.Join(dir, "agy-ok")
	okScript := `#!/bin/sh
set -eu
echo '{"event":"init","init":{"conversation_id":"conv-ok","model":"gemini-4"}}'
echo '{"event":"step_update","step_update":{"step_type":"tool","state":"DONE","tool_info":{"name":"run_command","output":"#5 jetski: no output produced — headless mode cannot prompt for, so it was auto-denied"}}}'
echo '{"event":"result","result":{"status":"SUCCESS","response":"Audit complete; verified #5 closed."}}'
exit 0
`
	if err := os.WriteFile(fakeAgyOK, []byte(okScript), 0o755); err != nil {
		t.Fatal(err)
	}
	res := ExecuteAgentJob(context.Background(), AgentExecOptions{
		RunID:             "arun_agy_tool_quote_ok",
		Harness:           "agy",
		EnabledHarnesses:  []string{"agy"},
		SkipWorkspaceInit: true,
		GSToken:           "gsk_test",
		ServerAddr:        "127.0.0.1:50051",
		BinOverrides:      map[string]string{"agy": fakeAgyOK},
	})
	if res.Err != nil || res.ExitCode != 0 {
		t.Fatalf("expected clean success when tool_info.output quotes abort phrase, got %+v", res)
	}

	// 2. Run that first reads quoted tool_info.output and later truly aborts captures the real abort (not the JSON line).
	fakeAgyRealAbort := filepath.Join(dir, "agy-abort")
	abortScript := `#!/bin/sh
set -eu
echo '{"event":"init","init":{"conversation_id":"conv-abort","model":"gemini-4"}}'
echo '{"event":"step_update","step_update":{"step_type":"tool","state":"DONE","tool_info":{"name":"run_command","output":"#5 jetski: no output produced"}}}'
echo 'jetski: no output produced — a tool required the "command" permission that headless mode cannot prompt for, so it was auto-denied' >&2
echo '{"event":"result","result":{"status":"SUCCESS"}}'
exit 0
`
	if err := os.WriteFile(fakeAgyRealAbort, []byte(abortScript), 0o755); err != nil {
		t.Fatal(err)
	}
	res = ExecuteAgentJob(context.Background(), AgentExecOptions{
		RunID:             "arun_agy_real_abort_after_quote",
		Harness:           "agy",
		EnabledHarnesses:  []string{"agy"},
		SkipWorkspaceInit: true,
		GSToken:           "gsk_test",
		ServerAddr:        "127.0.0.1:50051",
		BinOverrides:      map[string]string{"agy": fakeAgyRealAbort},
	})
	if res.Err == nil || res.ExitCode == 0 {
		t.Fatalf("expected failure on later real abort, got %+v", res)
	}
	if strings.Contains(res.Err.Error(), `"step_update"`) {
		t.Fatalf("real abort was obscured by JSON tool_info line: %q", res.Err.Error())
	}
	if !strings.Contains(res.Err.Error(), "jetski: no output produced") {
		t.Fatalf("err = %q, want real jetski abort message", res.Err.Error())
	}
}

func TestAgentWorkspaceAndEnvRespectFalsyLocalCI(t *testing.T) {
	for _, falsy := range []string{"0", "false", "no", "off", " FALSE "} {
		ws, err := prepareAgentWorkspace(AgentExecOptions{
			RunID:      "arun_local_ci_off",
			GSToken:    "gsk_ephemeral",
			ServerAddr: "api.gitslice.io:443",
			Env:        map[string]string{"GITSLICE_LOCAL_CI": falsy},
		}, "agy", AgentSandboxHost)
		if err != nil {
			t.Fatalf("prepareAgentWorkspace(%q): %v", falsy, err)
		}
		raw, err := os.ReadFile(filepath.Join(ws.configDir, "config.json"))
		_ = os.RemoveAll(ws.tmpDir)
		if err != nil {
			t.Fatal(err)
		}
		var cfg map[string]any
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatal(err)
		}
		if _, exists := cfg["local_ci"]; exists {
			t.Fatalf("GITSLICE_LOCAL_CI=%q: expected config.json to omit local_ci, got %+v", falsy, cfg)
		}
	}

	// Host default without falsy GITSLICE_LOCAL_CI still enables local_ci.
	wsDefault, err := prepareAgentWorkspace(AgentExecOptions{
		RunID:      "arun_local_ci_default",
		GSToken:    "gsk_ephemeral",
		ServerAddr: "api.gitslice.io:443",
	}, "agy", AgentSandboxHost)
	if err != nil {
		t.Fatalf("prepareAgentWorkspace(default): %v", err)
	}
	rawDef, err := os.ReadFile(filepath.Join(wsDefault.configDir, "config.json"))
	_ = os.RemoveAll(wsDefault.tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	var defCfg map[string]any
	if err := json.Unmarshal(rawDef, &defCfg); err != nil {
		t.Fatal(err)
	}
	if defCfg["local_ci"] != true {
		t.Fatalf("default host config.json = %+v, want local_ci=true", defCfg)
	}

	// buildIsolatedAgentEnv strips host GITSLICE_LOCAL_CI and does not emit a
	// duplicate GITSLICE_LOCAL_CI=1 when opts.Env sets GITSLICE_LOCAL_CI=0.
	env := buildIsolatedAgentEnv(
		[]string{"PATH=/usr/bin", "GITSLICE_LOCAL_CI=1"},
		"/tmp/cfg",
		"/tmp/event.json",
		"/tmp/prompt.md",
		AgentExecOptions{
			RunID:      "arun_local_ci_env",
			GSToken:    "gsk_ephemeral",
			ServerAddr: "api.gitslice.io:443",
			Env:        map[string]string{"GITSLICE_LOCAL_CI": "0"},
		},
		"agy",
	)
	var localCIEntries []string
	for _, entry := range env {
		if k, _, ok := strings.Cut(entry, "="); ok && strings.EqualFold(k, "GITSLICE_LOCAL_CI") {
			localCIEntries = append(localCIEntries, entry)
		}
	}
	if len(localCIEntries) != 1 || localCIEntries[0] != "GITSLICE_LOCAL_CI=0" {
		t.Fatalf("GITSLICE_LOCAL_CI entries = %v, want [GITSLICE_LOCAL_CI=0]", localCIEntries)
	}
}

func TestExecuteAgentJobSurfacesAndFailsOnUncommittedEditsWithoutChangeset(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test is unix-only")
	}

	t.Run("mid-wait idle exit with uncommitted edits fails and surfaces paths", func(t *testing.T) {
		dir := t.TempDir()
		gsEnvLog := filepath.Join(dir, "gs-status.env")
		fakeGS := filepath.Join(dir, "gs")
		gsScript := fmt.Sprintf(`#!/bin/sh
set -eu
if [ "${1:-}" = "status" ]; then
  printf 'GITSLICE_SUPPRESS_FRICTION=%%s\n' "${GITSLICE_SUPPRESS_FRICTION:-}" > %q
  printf '{"changed_path_count":2,"changed_paths":["web/src/routes/DocPage.tsx","src/README.md"]}\n'
  exit 0
fi
exit 0
`, gsEnvLog)
		if err := os.WriteFile(fakeGS, []byte(gsScript), 0o755); err != nil {
			t.Fatal(err)
		}

		fakeAgy := filepath.Join(dir, "agy")
		agyScript := `#!/bin/sh
set -eu
mkdir -p .gs
printf '{"account":"gitslice","slice":"home"}\n' > .gs/slice.json
echo '{"event":"init","init":{"conversation_id":"conv-idle-1","model":"gemini-4"}}'
echo 'root agent idle; waiting for 1 background task(s) to finish' >&2
echo '{"event":"result","result":{"status":"SUCCESS","response":"Waiting for background task to finish."}}'
exit 0
`
		if err := os.WriteFile(fakeAgy, []byte(agyScript), 0o755); err != nil {
			t.Fatal(err)
		}

		var logMu sync.Mutex
		var logLines []string
		res := ExecuteAgentJob(context.Background(), AgentExecOptions{
			RunID:             "arun_idle_uncommitted",
			Harness:           "agy",
			EnabledHarnesses:  []string{"agy"},
			SkipWorkspaceInit: true,
			GSToken:           "gsk_test",
			ServerAddr:        "127.0.0.1:50051",
			GSBin:             fakeGS,
			BinOverrides:      map[string]string{"agy": fakeAgy},
			OnLogLine: func(stream, line string) {
				logMu.Lock()
				logLines = append(logLines, stream+": "+line)
				logMu.Unlock()
			},
		})
		if res.Err == nil || res.ExitCode == 0 || res.Outputs["exit_code"] == "0" {
			t.Fatalf("expected failure on premature idle exit with uncommitted edits, got %+v", res)
		}
		if res.Outputs["uncommitted_changes"] != "2" {
			t.Fatalf("uncommitted_changes = %q, want 2 (outputs=%+v)", res.Outputs["uncommitted_changes"], res.Outputs)
		}
		if !strings.Contains(res.Outputs["uncommitted_paths"], "web/src/routes/DocPage.tsx") ||
			!strings.Contains(res.Outputs["uncommitted_paths"], "src/README.md") {
			t.Fatalf("uncommitted_paths = %q, want both changed paths", res.Outputs["uncommitted_paths"])
		}
		if !strings.Contains(res.Outputs["idle_wait_detected"], "root agent idle; waiting for 1 background task(s) to finish") {
			t.Fatalf("idle_wait_detected = %q, want idle wait message", res.Outputs["idle_wait_detected"])
		}
		joinedLogs := strings.Join(logLines, "\n")
		if !strings.Contains(joinedLogs, "web/src/routes/DocPage.tsx") || !strings.Contains(joinedLogs, "src/README.md") {
			t.Fatalf("expected runner logs to surface uncommitted paths, got:\n%s", joinedLogs)
		}
		envBytes, err := os.ReadFile(gsEnvLog)
		if err != nil {
			t.Fatalf("expected gs status to run: %v", err)
		}
		if strings.TrimSpace(string(envBytes)) != "GITSLICE_SUPPRESS_FRICTION=1" {
			t.Fatalf("gs status env = %q, want GITSLICE_SUPPRESS_FRICTION=1", string(envBytes))
		}
	})

	t.Run("uncommitted edits with no changeset fails even without idle-wait line", func(t *testing.T) {
		dir := t.TempDir()
		fakeGS := filepath.Join(dir, "gs")
		gsScript := `#!/bin/sh
set -eu
if [ "${1:-}" = "status" ]; then
  printf '{"changed_path_count":1,"changed_paths":["src/cli/main.go"]}\n'
  exit 0
fi
exit 0
`
		if err := os.WriteFile(fakeGS, []byte(gsScript), 0o755); err != nil {
			t.Fatal(err)
		}
		fakeAgy := filepath.Join(dir, "agy")
		agyScript := `#!/bin/sh
set -eu
mkdir -p .gs
printf '{"account":"gitslice","slice":"home"}\n' > .gs/slice.json
echo '{"event":"result","result":{"status":"SUCCESS","response":"Done editing."}}'
exit 0
`
		if err := os.WriteFile(fakeAgy, []byte(agyScript), 0o755); err != nil {
			t.Fatal(err)
		}

		res := ExecuteAgentJob(context.Background(), AgentExecOptions{
			RunID:             "arun_dirty_no_cs",
			Harness:           "agy",
			EnabledHarnesses:  []string{"agy"},
			SkipWorkspaceInit: true,
			GSToken:           "gsk_test",
			ServerAddr:        "127.0.0.1:50051",
			GSBin:             fakeGS,
			BinOverrides:      map[string]string{"agy": fakeAgy},
		})
		if res.Err == nil || res.ExitCode == 0 {
			t.Fatalf("expected failure when uncommitted edits would be discarded, got %+v", res)
		}
		if res.Outputs["uncommitted_changes"] != "1" || res.Outputs["uncommitted_paths"] != "src/cli/main.go" {
			t.Fatalf("unexpected uncommitted outputs: %+v", res.Outputs)
		}
	})

	t.Run("idle wait with clean workspace warns without false-failing", func(t *testing.T) {
		dir := t.TempDir()
		fakeGS := filepath.Join(dir, "gs")
		gsScript := `#!/bin/sh
set -eu
if [ "${1:-}" = "status" ]; then
  printf '{"changed_path_count":0,"changed_paths":[]}\n'
  exit 0
fi
exit 0
`
		if err := os.WriteFile(fakeGS, []byte(gsScript), 0o755); err != nil {
			t.Fatal(err)
		}
		fakeAgy := filepath.Join(dir, "agy")
		agyScript := `#!/bin/sh
set -eu
mkdir -p .gs
printf '{"account":"gitslice","slice":"home"}\n' > .gs/slice.json
echo 'root agent idle; waiting for 1 background task(s) to finish' >&2
echo '{"event":"result","result":{"status":"SUCCESS","response":"No changes required."}}'
exit 0
`
		if err := os.WriteFile(fakeAgy, []byte(agyScript), 0o755); err != nil {
			t.Fatal(err)
		}

		var logMu sync.Mutex
		var logLines []string
		res := ExecuteAgentJob(context.Background(), AgentExecOptions{
			RunID:             "arun_idle_clean",
			Harness:           "agy",
			EnabledHarnesses:  []string{"agy"},
			SkipWorkspaceInit: true,
			GSToken:           "gsk_test",
			ServerAddr:        "127.0.0.1:50051",
			GSBin:             fakeGS,
			BinOverrides:      map[string]string{"agy": fakeAgy},
			OnLogLine: func(stream, line string) {
				logMu.Lock()
				logLines = append(logLines, stream+": "+line)
				logMu.Unlock()
			},
		})
		if res.Err != nil || res.ExitCode != 0 {
			t.Fatalf("expected clean workspace idle-wait run to warn without failing, got %+v", res)
		}
		if !strings.Contains(res.Outputs["idle_wait_detected"], "root agent idle; waiting for 1 background task(s) to finish") {
			t.Fatalf("expected idle_wait_detected output, got %+v", res.Outputs)
		}
		if !strings.Contains(strings.Join(logLines, "\n"), "warning:") {
			t.Fatalf("expected warning log line, got %v", logLines)
		}
	})

	t.Run("run with created changeset succeeds even if idle wait appeared earlier", func(t *testing.T) {
		dir := t.TempDir()
		fakeGS := filepath.Join(dir, "gs")
		gsScript := `#!/bin/sh
set -eu
exit 0
`
		if err := os.WriteFile(fakeGS, []byte(gsScript), 0o755); err != nil {
			t.Fatal(err)
		}
		fakeAgy := filepath.Join(dir, "agy")
		agyScript := `#!/bin/sh
set -eu
mkdir -p .gs
printf '{"account":"gitslice","slice":"home"}\n' > .gs/slice.json
printf '{"current_changeset_id":"cs_created_1","base_commit_id":"c1"}\n' > .gs/state.json
echo 'root agent idle; waiting for 1 background task(s) to finish' >&2
echo '{"event":"result","result":{"status":"SUCCESS","response":"Pushed changeset."}}'
exit 0
`
		if err := os.WriteFile(fakeAgy, []byte(agyScript), 0o755); err != nil {
			t.Fatal(err)
		}
		res := ExecuteAgentJob(context.Background(), AgentExecOptions{
			RunID:             "arun_idle_with_cs",
			Harness:           "agy",
			EnabledHarnesses:  []string{"agy"},
			SkipWorkspaceInit: true,
			GSToken:           "gsk_test",
			ServerAddr:        "127.0.0.1:50051",
			GSBin:             fakeGS,
			BinOverrides:      map[string]string{"agy": fakeAgy},
		})
		if res.Err != nil || res.ExitCode != 0 || res.ChangesetID != "cs_created_1" {
			t.Fatalf("expected success when changeset was created, got %+v", res)
		}
	})

	t.Run("agent-setup baseline dirty files are excluded from post-run uncommitted check", func(t *testing.T) {
		dir := t.TempDir()
		fakeGS := filepath.Join(dir, "gs")
		gsScript := `#!/bin/sh
set -eu
case "${1:-}" in
  init)
    mkdir -p .gs
    printf '{"account":"gitslice","slice":"home"}\n' > .gs/slice.json
    exit 0
    ;;
  workspace)
    # Simulate gs workspace agent-setup creating a local settings file.
    mkdir -p .claude
    printf '{"permissions":{}}\n' > .claude/settings.local.json
    exit 0
    ;;
  status)
    printf '{"changed_path_count":1,"changed_paths":[".claude/settings.local.json"]}\n'
    exit 0
    ;;
esac
exit 0
`
		if err := os.WriteFile(fakeGS, []byte(gsScript), 0o755); err != nil {
			t.Fatal(err)
		}
		fakeAgy := filepath.Join(dir, "agy")
		agyScript := `#!/bin/sh
set -eu
echo '{"event":"result","result":{"status":"SUCCESS","response":"Audit found no issues."}}'
exit 0
`
		if err := os.WriteFile(fakeAgy, []byte(agyScript), 0o755); err != nil {
			t.Fatal(err)
		}
		res := ExecuteAgentJob(context.Background(), AgentExecOptions{
			RunID:            "arun_setup_baseline",
			Slice:            "gitslice/home",
			Harness:          "agy",
			EnabledHarnesses: []string{"agy"},
			GSToken:          "gsk_test",
			ServerAddr:       "127.0.0.1:50051",
			GSBin:            fakeGS,
			BinOverrides:     map[string]string{"agy": fakeAgy},
		})
		if res.Err != nil || res.ExitCode != 0 {
			t.Fatalf("expected baseline agent-setup file to be ignored, got %+v", res)
		}
		if res.Outputs["uncommitted_changes"] != "" {
			t.Fatalf("expected no uncommitted_changes output for baseline file, got %+v", res.Outputs)
		}
	})
}

func TestDetectHarnessIdleWaitIgnoresJSONAndDetectsPlainLine(t *testing.T) {
	plain := "root agent idle; waiting for 1 background task(s) to finish"
	if got := DetectHarnessIdleWait("agy", plain); got != plain {
		t.Fatalf("DetectHarnessIdleWait(plain) = %q, want %q", got, plain)
	}
	if got := DetectHarnessIdleWait("claude", plain); got != "" {
		t.Fatalf("DetectHarnessIdleWait(claude) = %q, want empty", got)
	}
	toolLine := `{"event":"step_update","step_update":{"step_type":"tool","state":"DONE","tool_info":{"output":"root agent idle; waiting for 1 background task(s) to finish"}}}`
	if got := DetectHarnessIdleWait("agy", toolLine); got != "" {
		t.Fatalf("DetectHarnessIdleWait(tool json) = %q, want empty", got)
	}
	resultLine := `{"event":"result","result":{"status":"SUCCESS","response":"Audited issue #11 ('root agent idle; waiting for 1 background task(s) to finish')."}}`
	if got := DetectHarnessIdleWait("agy", resultLine); got != "" {
		t.Fatalf("DetectHarnessIdleWait(result json) = %q, want empty", got)
	}
}

func TestExecuteAgentJobFailsFastWhenEphemeralTokenMissing(t *testing.T) {
	var logs []string
	res := ExecuteAgentJob(context.Background(), AgentExecOptions{
		RunID:            "wrun_missing_ephemeral_tok",
		Harness:          "agy",
		EnabledHarnesses: []string{"agy"},
		Slice:            "acme/app",
		GSToken:          "",
		ServerAddr:       "127.0.0.1:50051",
		GSBin:            "/nonexistent/gs-should-not-be-invoked",
		BinOverrides:     map[string]string{"agy": "/nonexistent/agy-should-not-be-invoked"},
		OnLogLine: func(_ string, line string) {
			logs = append(logs, line)
		},
	})
	if res.Err == nil || !strings.Contains(res.Err.Error(), "missing ephemeral GS token") {
		t.Fatalf("expected fail-fast missing ephemeral GS token error, got %+v (logs=%v)", res, logs)
	}
}

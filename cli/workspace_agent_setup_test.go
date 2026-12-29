package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/internal/friction"
)

func TestWorkspaceAgentSetupPreservesExistingClaudeSettingsAndDryRun(t *testing.T) {
	wsDir := t.TempDir()
	sliceDir := filepath.Join(wsDir, "acme", "payments")
	if err := os.MkdirAll(filepath.Join(wsDir, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(wsDir, ".gs", "slice.json"), WorkspaceConfig{
		Account:       "acme",
		Slice:         "payments",
		IncludedPaths: []string{"/acme/payments"},
		BaseCommitID:  "sha256:c1",
	}, 0o644); err != nil {
		t.Fatal(err)
	}
	// Seed an inherited ancestor guide.
	ancFile := filepath.Join(wsDir, ".gs", "ancestor-guides", "acme", "AGENTS.md")
	if err := writeReadOnlyGuideFile(ancFile, []byte("# Acme Guide\n")); err != nil {
		t.Fatal(err)
	}

	// Write .gitslice/config.yaml under the slice root.
	cfgDir := filepath.Join(sliceDir, ".gitslice")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agentYAML := `version: 2
agent:
  guides:
    - docs/architecture.md
  ignore:
    - "**/*.pb.go"
    - "vendor/**"
  verify:
    - name: unit
      run: "go test ./..."
  mcp:
    enabled: true
    endpoint: https://gitslice.io/mcp
`
	if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte(agentYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// Pre-populate .claude/settings.json with existing user settings.
	claudeDir := filepath.Join(sliceDir, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	existingSettings := `{
  "model": "claude-opus-4-6",
  "enableAllProjectMcpServers": false,
  "permissions": {
    "allow": ["Bash(go test:*)"],
    "deny": ["Read(.env)", "Read(**/*.pb.go)"]
  }
}
`
	settingsPath := filepath.Join(claudeDir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(existingSettings), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Dry-run should not modify .claude/settings.json.
	var stdout, stderr bytes.Buffer
	r := Runner{Home: t.TempDir(), Dir: wsDir, Stdout: &stdout, Stderr: &stderr}
	if err := r.Run(context.Background(), []string{"workspace", "agent-setup", "--dry-run", "--json"}); err != nil {
		t.Fatalf("dry-run failed: %v\nstderr:\n%s", err, stderr.String())
	}
	var dryOut workspaceAgentSetupOutput
	if err := json.Unmarshal(stdout.Bytes(), &dryOut); err != nil {
		t.Fatalf("decode dry-run json: %v\n%s", err, stdout.String())
	}
	if !dryOut.DryRun || dryOut.SettingsAction != "would_update" {
		t.Fatalf("unexpected dry-run output: %+v", dryOut)
	}
	if !reflect.DeepEqual(dryOut.AddedDenyRules, []string{"Read(vendor/**)"}) {
		t.Fatalf("AddedDenyRules = %v, want [Read(vendor/**)]", dryOut.AddedDenyRules)
	}
	if !reflect.DeepEqual(dryOut.AncestorGuides, []string{".gs/ancestor-guides/acme/AGENTS.md"}) {
		t.Fatalf("AncestorGuides = %v", dryOut.AncestorGuides)
	}
	afterDryBytes, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterDryBytes) != existingSettings {
		t.Fatalf("dry-run modified settings.json:\n%s", string(afterDryBytes))
	}

	// 2. Real run merges new deny rule while preserving all existing user settings.
	stdout.Reset()
	stderr.Reset()
	if err := r.Run(context.Background(), []string{"workspace", "agent-setup", "--json"}); err != nil {
		t.Fatalf("agent-setup failed: %v\nstderr:\n%s", err, stderr.String())
	}
	var realOut workspaceAgentSetupOutput
	if err := json.Unmarshal(stdout.Bytes(), &realOut); err != nil {
		t.Fatalf("decode json: %v\n%s", err, stdout.String())
	}
	if realOut.SettingsAction != "updated" {
		t.Fatalf("SettingsAction = %q, want updated", realOut.SettingsAction)
	}

	mergedRaw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	var merged map[string]any
	if err := json.Unmarshal(mergedRaw, &merged); err != nil {
		t.Fatalf("parse merged settings.json: %v", err)
	}
	if merged["model"] != "claude-opus-4-6" {
		t.Fatalf("user model setting was clobbered: %#v", merged["model"])
	}
	// Existing explicit enableAllProjectMcpServers=false must be respected!
	if merged["enableAllProjectMcpServers"] != false {
		t.Fatalf("explicit enableAllProjectMcpServers=false was overwritten: %#v", merged["enableAllProjectMcpServers"])
	}
	perms := merged["permissions"].(map[string]any)
	allow := perms["allow"].([]any)
	if len(allow) != 1 || allow[0] != "Bash(go test:*)" {
		t.Fatalf("permissions.allow was modified: %#v", allow)
	}
	deny := perms["deny"].([]any)
	wantDeny := []any{"Read(.env)", "Read(**/*.pb.go)", "Read(vendor/**)"}
	if !reflect.DeepEqual(deny, wantDeny) {
		t.Fatalf("permissions.deny = %#v, want %#v", deny, wantDeny)
	}

	// 3. Re-running is idempotent.
	stdout.Reset()
	stderr.Reset()
	if err := r.Run(context.Background(), []string{"workspace", "agent-setup", "--json"}); err != nil {
		t.Fatalf("second agent-setup failed: %v", err)
	}
	var secondOut workspaceAgentSetupOutput
	if err := json.Unmarshal(stdout.Bytes(), &secondOut); err != nil {
		t.Fatal(err)
	}
	if secondOut.SettingsAction != "unchanged" {
		t.Fatalf("second run SettingsAction = %q, want unchanged", secondOut.SettingsAction)
	}
}

func TestWorkspaceAgentSetupMultiHarnessSkillProjection(t *testing.T) {
	projectDir := t.TempDir()
	skillSrc := filepath.Join(projectDir, "plugins", "gitslice", "skills", "gitslice", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillSrc), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillSrc, []byte("---\nname: gitslice\n---\n# Skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(projectDir, ".gitslice", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	agentYAML := `version: 2
agent:
  harnesses: [all]
  ignore:
    - "dist/**"
  skills:
    - plugins/gitslice/skills/gitslice/SKILL.md
  mcp: true
`
	if err := os.WriteFile(cfgPath, []byte(agentYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// Put a pre-existing regular file in .pi/skills/gitslice/SKILL.md to verify no clobbering.
	piExisting := filepath.Join(projectDir, ".pi", "skills", "gitslice", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(piExisting), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(piExisting, []byte("custom pi skill"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	r := Runner{Home: t.TempDir(), Dir: projectDir, Stdout: &stdout, Stderr: &stderr}
	if err := r.Run(context.Background(), []string{"workspace", "agent-setup", "--json"}); err != nil {
		t.Fatalf("agent-setup failed: %v\nstderr:\n%s", err, stderr.String())
	}

	var out workspaceAgentSetupOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode json: %v\n%s", err, stdout.String())
	}
	wantHarnesses := []string{"claude", "codex", "agy", "opencode", "pi"}
	if !reflect.DeepEqual(out.Harnesses, wantHarnesses) {
		t.Fatalf("Harnesses = %v, want %v", out.Harnesses, wantHarnesses)
	}
	if out.SettingsAction != "created" {
		t.Fatalf("SettingsAction = %q, want created", out.SettingsAction)
	}

	// Verify symlinks created for claude, codex (.agents + .codex), agy (.agent), opencode (.opencode).
	for _, relTarget := range []string{
		".claude/skills/gitslice/SKILL.md",
		".agents/skills/gitslice/SKILL.md",
		".codex/skills/gitslice/SKILL.md",
		".agent/skills/gitslice/SKILL.md",
		".opencode/skills/gitslice/SKILL.md",
	} {
		full := filepath.Join(projectDir, filepath.FromSlash(relTarget))
		info, err := os.Lstat(full)
		if err != nil {
			t.Fatalf("expected symlink at %s: %v", relTarget, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%s is not a symlink", relTarget)
		}
		linkDest, err := os.Readlink(full)
		if err != nil {
			t.Fatal(err)
		}
		if filepath.IsAbs(linkDest) {
			t.Fatalf("%s symlink target %q must be relative", relTarget, linkDest)
		}
		content, err := os.ReadFile(full)
		if err != nil {
			t.Fatalf("reading through symlink %s failed: %v", relTarget, err)
		}
		if !strings.Contains(string(content), "name: gitslice") {
			t.Fatalf("unexpected content through symlink %s: %q", relTarget, string(content))
		}
	}

	// Verify existing user file under .pi/skills was NOT clobbered.
	piBytes, err := os.ReadFile(piExisting)
	if err != nil {
		t.Fatal(err)
	}
	if string(piBytes) != "custom pi skill" {
		t.Fatalf(".pi existing file was overwritten: %q", string(piBytes))
	}

	// Verify gs validate --local --kind agent accepts this file too.
	stdout.Reset()
	stderr.Reset()
	if err := r.Run(context.Background(), []string{"validate", "--local", "--kind", "agent", "--json"}); err != nil {
		t.Fatalf("gs validate --local --kind agent failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"valid": true`) {
		t.Fatalf("expected valid agent config output, got:\n%s", stdout.String())
	}
}

func TestWorkspaceAgentSetupRejectsCorruptExistingSettings(t *testing.T) {
	projectDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(projectDir, ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, ".gitslice", "config.yaml"), []byte("version: 2\nagent:\n  ignore: [\"dist/**\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projectDir, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, ".claude", "settings.json"), []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	r := Runner{Home: t.TempDir(), Dir: projectDir, Stdout: &stdout, Stderr: &stderr}
	err := r.Run(context.Background(), []string{"workspace", "agent-setup"})
	if err == nil || !isUserErrorCode(err, "invalid_settings_json") {
		t.Fatalf("expected invalid_settings_json error, got %v", err)
	}
}

func TestWorkspaceAgentSetupDoesNotRecordSpuriousFriction(t *testing.T) {
	// 1. Missing agent: section (no_agent_config) should never record CLI friction.
	wsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wsDir, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(wsDir, ".gs", "slice.json"), WorkspaceConfig{
		Account:       "gitslice",
		Slice:         "home",
		IncludedPaths: []string{"/gitslice"},
		BaseCommitID:  "sha256:c1",
	}, 0o644); err != nil {
		t.Fatal(err)
	}
	homeDir := t.TempDir()
	cfgDir := filepath.Join(homeDir, ".config", "gitslice")
	env := map[string]string{"GS_CONFIG_DIR": cfgDir}
	var stdout, stderr bytes.Buffer
	r := Runner{
		Home:   homeDir,
		Dir:    wsDir,
		Stdout: &stdout,
		Stderr: &stderr,
		Env:    env,
	}
	err := r.Run(context.Background(), []string{"workspace", "agent-setup"})
	if err == nil || !isUserErrorCode(err, "no_agent_config") {
		t.Fatalf("expected no_agent_config error, got %v", err)
	}
	wsKey := friction.WorkspaceKey("gitslice/home", wsDir)
	if entries := friction.RecentEntries(cfgDir, wsKey, friction.DefaultWindow, time.Now()); len(entries) != 0 {
		t.Fatalf("expected no friction entries for no_agent_config, got %+v", entries)
	}

	// 2. GITSLICE_SUPPRESS_FRICTION=1 suppresses recording even for normally recorded errors.
	if err := os.MkdirAll(filepath.Join(wsDir, ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".gitslice", "config.yaml"), []byte("version: 2\nagent:\n  ignore: [\"dist/**\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsDir, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".claude", "settings.json"), []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	env[friction.SuppressEnvVar] = "1"
	err = r.Run(context.Background(), []string{"workspace", "agent-setup"})
	if err == nil || !isUserErrorCode(err, "invalid_settings_json") {
		t.Fatalf("expected invalid_settings_json error, got %v", err)
	}
	if entries := friction.RecentEntries(cfgDir, wsKey, friction.DefaultWindow, time.Now()); len(entries) != 0 {
		t.Fatalf("expected GITSLICE_SUPPRESS_FRICTION=1 to suppress friction recording, got %+v", entries)
	}

	// 3. Without GITSLICE_SUPPRESS_FRICTION, the same error is still recorded normally.
	delete(env, friction.SuppressEnvVar)
	err = r.Run(context.Background(), []string{"workspace", "agent-setup"})
	if err == nil || !isUserErrorCode(err, "invalid_settings_json") {
		t.Fatalf("expected invalid_settings_json error, got %v", err)
	}
	if entries := friction.RecentEntries(cfgDir, wsKey, friction.DefaultWindow, time.Now()); len(entries) != 1 {
		t.Fatalf("expected 1 recorded friction entry without suppression, got %+v", entries)
	}
}

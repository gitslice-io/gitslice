package automations

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestContextReflectTemplateParsesAndBinds(t *testing.T) {
	tmplPath := filepath.Join("..", "..", "automations", "context-reflect.yaml")
	data, err := os.ReadFile(tmplPath)
	if err != nil {
		t.Fatalf("read %s: %v", tmplPath, err)
	}

	parsed, err := ParseTemplate(data)
	if err != nil {
		t.Fatalf("ParseTemplate(context-reflect.yaml): %v", err)
	}
	if parsed.Action.Kind != ActionBash || parsed.Action.Bash == nil || parsed.Action.Bash.Script != "scripts/context-reflect.sh" {
		t.Fatalf("unexpected template action: %+v", parsed.Action)
	}

	tree := validateTestTree{
		"tree-main": {
			"/gitslice/automations/context-reflect.yaml": string(data),
		},
	}
	ref, err := ParseUsesRef("/gitslice/automations/context-reflect")
	if err != nil {
		t.Fatalf("ParseUsesRef: %v", err)
	}
	loaded, err := ResolveTemplate(context.Background(), tree, nil, "gitslice", "commit-1", "tree-main", ref)
	if err != nil {
		t.Fatalf("ResolveTemplate: %v", err)
	}

	// Caller listening to check_run.completed and manual runs binds cleanly.
	caller := Automation{
		On:      []string{EventCheckRunCompleted, EventManual},
		Network: []string{"gitslice.io", "api.gitslice.io"},
		Action: Action{
			Kind: ActionUses,
			Uses: &UsesAction{
				Ref: "/gitslice/automations/context-reflect@v2.0.0",
				With: map[string]string{
					"target_file":     "AGENTS.md",
					"directory":       "services/billing",
					"only_on_failure": "true",
				},
			},
		},
	}
	bound, err := BindTemplate(caller, "acme", loaded, nil, nil)
	if err != nil {
		t.Fatalf("BindTemplate cross-account: %v", err)
	}
	if bound.Inputs["target_file"] != "AGENTS.md" || bound.Inputs["directory"] != "services/billing" || bound.Inputs["only_on_failure"] != "true" {
		t.Fatalf("unexpected bound inputs: %+v", bound.Inputs)
	}

	// Invalid target_file must be rejected by template choice validation.
	badCaller := caller
	badCaller.Action.Uses = &UsesAction{
		Ref:  "/gitslice/automations/context-reflect@v2.0.0",
		With: map[string]string{"target_file": "README.md"},
	}
	if _, err := BindTemplate(badCaller, "acme", loaded, nil, nil); err == nil {
		t.Fatal("expected BindTemplate to reject invalid target_file")
	}
}

func TestContextReflectScriptSyntaxAndBehavior(t *testing.T) {
	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "automations", "scripts", "context-reflect.sh"))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Verify shell syntax with `bash -n`.
	syntaxCmd := exec.Command("bash", "-n", scriptPath)
	if out, err := syntaxCmd.CombinedOutput(); err != nil {
		t.Fatalf("bash -n %s failed: %v\n%s", scriptPath, err, string(out))
	}

	// 2. Execute end-to-end with mocked gs + gs-auto to verify failed-check
	//    reflection creates a draft changeset (NEVER --submit) and passing checks skip.
	tmpDir := t.TempDir()
	binDir := filepath.Join(tmpDir, "bin")
	workDir := filepath.Join(tmpDir, "work")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	gsLog := filepath.Join(tmpDir, "gs.log")
	autoLog := filepath.Join(tmpDir, "gs-auto.log")
	mockGs := filepath.Join(binDir, "gs")
	if err := os.WriteFile(mockGs, []byte("#!/usr/bin/env bash\necho \"$*\" >> \""+gsLog+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	mockAuto := filepath.Join(binDir, "gs-auto")
	if err := os.WriteFile(mockAuto, []byte("#!/usr/bin/env bash\necho \"$*\" >> \""+autoLog+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Case A: Passing check_run.completed skips reflection.
	passEvent := filepath.Join(tmpDir, "pass-event.json")
	if err := os.WriteFile(passEvent, []byte(`{"event":"check_run.completed","check_run":{"name":"unit","status":"passed"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cmdPass := exec.Command("bash", scriptPath)
	cmdPass.Dir = workDir
	cmdPass.Env = append(os.Environ(),
		"PATH="+binDir+":"+os.Getenv("PATH"),
		"GS_BIN="+mockGs,
		"GITSLICE_EVENT_FILE="+passEvent,
		"INPUT_ONLY_ON_FAILURE=true",
	)
	if out, err := cmdPass.CombinedOutput(); err != nil {
		t.Fatalf("passing check run failed: %v\n%s", err, string(out))
	}
	if _, err := os.Stat(gsLog); !os.IsNotExist(err) {
		t.Fatalf("expected passing check not to invoke gs create")
	}

	// Case B: Failed check_run.completed updates AGENTS.md and invokes gs create WITHOUT --submit.
	failEvent := filepath.Join(tmpDir, "fail-event.json")
	if err := os.WriteFile(failEvent, []byte(`{"event":"check_run.completed","changeset":{"handle":"cs_abc"},"check_run":{"name":"migrations-parity","status":"failed","summary":"missing mysql 0084 migration"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cmdFail := exec.Command("bash", scriptPath)
	cmdFail.Dir = workDir
	cmdFail.Env = append(os.Environ(),
		"PATH="+binDir+":"+os.Getenv("PATH"),
		"GS_BIN="+mockGs,
		"GITSLICE_EVENT_FILE="+failEvent,
		"INPUT_TARGET_FILE=AGENTS.md",
	)
	if out, err := cmdFail.CombinedOutput(); err != nil {
		t.Fatalf("failed check reflection errored: %v\n%s", err, string(out))
	}

	guideBytes, err := os.ReadFile(filepath.Join(workDir, "AGENTS.md"))
	if err != nil {
		t.Fatalf("read generated AGENTS.md: %v", err)
	}
	guide := string(guideBytes)
	if !strings.Contains(guide, "## Learned Guardrails") || !strings.Contains(guide, "migrations-parity") || !strings.Contains(guide, "missing mysql 0084 migration") {
		t.Fatalf("unexpected AGENTS.md contents:\n%s", guide)
	}

	gsArgsBytes, err := os.ReadFile(gsLog)
	if err != nil {
		t.Fatalf("read gs.log: %v", err)
	}
	gsArgs := string(gsArgsBytes)
	if !strings.Contains(gsArgs, "create --all --if-changed --message") {
		t.Fatalf("expected gs create invocation, got: %q", gsArgs)
	}
	if strings.Contains(gsArgs, "--submit") {
		t.Fatalf("context-reflect.sh MUST NEVER pass --submit, got: %q", gsArgs)
	}

	// Case C: Custom AGENT_CMD + review_notes + dry_run works cleanly.
	cmdCustom := exec.Command("bash", scriptPath)
	cmdCustom.Dir = workDir
	cmdCustom.Env = append(os.Environ(),
		"PATH="+binDir+":"+os.Getenv("PATH"),
		"GS_BIN="+mockGs,
		"INPUT_TARGET_FILE=CLAUDE.md",
		"INPUT_REVIEW_NOTES=Always run pnpm test with TZ=UTC",
		"INPUT_DRY_RUN=true",
		"AGENT_CMD=echo '- Always run TZ=UTC pnpm test before creating a changeset.'",
	)
	if out, err := cmdCustom.CombinedOutput(); err != nil {
		t.Fatalf("custom AGENT_CMD run failed: %v\n%s", err, string(out))
	}
	claudeBytes, err := os.ReadFile(filepath.Join(workDir, "CLAUDE.md"))
	if err != nil {
		t.Fatalf("read CLAUDE.md: %v", err)
	}
	if !strings.Contains(string(claudeBytes), "Always run TZ=UTC pnpm test before creating a changeset.") {
		t.Fatalf("unexpected CLAUDE.md contents:\n%s", string(claudeBytes))
	}

	// Case D: Minimal PATH without jq/python3 still parses event JSON via POSIX fallback.
	noJqWork := filepath.Join(tmpDir, "work-nojq")
	if err := os.MkdirAll(noJqWork, 0o755); err != nil {
		t.Fatal(err)
	}
	cmdNoJq := exec.Command("/bin/bash", scriptPath)
	cmdNoJq.Dir = noJqWork
	cmdNoJq.Env = []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + tmpDir,
		"GS_BIN=" + mockGs,
		"GITSLICE_EVENT_FILE=" + failEvent,
		"INPUT_TARGET_FILE=AGENTS.md",
		"INPUT_DRY_RUN=true",
	}
	if out, err := cmdNoJq.CombinedOutput(); err != nil {
		t.Fatalf("no-jq fallback reflection failed: %v\n%s", err, string(out))
	}
	noJqGuide, err := os.ReadFile(filepath.Join(noJqWork, "AGENTS.md"))
	if err != nil {
		t.Fatalf("read no-jq AGENTS.md: %v", err)
	}
	if !strings.Contains(string(noJqGuide), "migrations-parity") || !strings.Contains(string(noJqGuide), "missing mysql 0084 migration") {
		t.Fatalf("unexpected no-jq AGENTS.md contents:\n%s", string(noJqGuide))
	}

	// Case E: Path traversal in directory must be rejected.
	cmdBadDir := exec.Command("bash", scriptPath)
	cmdBadDir.Dir = workDir
	cmdBadDir.Env = append(os.Environ(),
		"INPUT_DIRECTORY=../escape",
		"INPUT_REVIEW_NOTES=bad",
	)
	if err := cmdBadDir.Run(); err == nil {
		t.Fatal("expected path traversal directory to be rejected")
	}
}

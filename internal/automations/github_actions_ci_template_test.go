package automations

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRepositoryGitHubActionsCITemplateBinding(t *testing.T) {
	data, err := os.ReadFile("../../templates/github-actions-ci.yaml")
	if err != nil {
		t.Fatal(err)
	}
	scriptBytes, err := os.ReadFile("../../templates/github-actions-ci.sh")
	if err != nil {
		t.Fatal(err)
	}
	if len(scriptBytes) == 0 {
		t.Fatal("templates/github-actions-ci.sh is empty")
	}

	tree := validateTestTree{
		"tree-main": {
			"/gitslice/gitslice/templates/github-actions-ci.yaml": string(data),
		},
	}
	ref, err := ParseUsesRef("/gitslice/gitslice/templates/github-actions-ci")
	if err != nil {
		t.Fatalf("ParseUsesRef: %v", err)
	}
	loaded, err := ResolveTemplate(context.Background(), tree, nil, "gitslice", "commit-1", "tree-main", ref)
	if err != nil {
		t.Fatalf("ResolveTemplate: %v", err)
	}
	if loaded.Automation.Action.Kind != ActionBash || loaded.Automation.Action.Bash == nil || loaded.Automation.Action.Bash.Script != "github-actions-ci.sh" {
		t.Fatalf("unexpected template action: %+v", loaded.Automation.Action)
	}

	// Same-account caller with aliased secret and owned check name.
	caller := Automation{
		On:             []string{EventChangesetMirrored},
		Checks:         []string{"github-ci"},
		Secrets:        []string{"GITHUB_MIRROR_TOKEN"},
		SecretBindings: map[string]string{"GITHUB_TOKEN": "GITHUB_MIRROR_TOKEN"},
		Action: Action{
			Kind: ActionUses,
			Uses: &UsesAction{Ref: "/gitslice/gitslice/templates/github-actions-ci"},
		},
	}
	bound, err := BindTemplate(caller, "gitslice", loaded, nil, nil)
	if err != nil {
		t.Fatalf("BindTemplate same-account: %v", err)
	}
	if len(bound.Automation.Checks) != 1 || bound.Automation.Checks[0] != "github-ci" {
		t.Fatalf("bound.Automation.Checks = %+v, want [github-ci]", bound.Automation.Checks)
	}
	if bound.Automation.SecretBindings["GITHUB_TOKEN"] != "GITHUB_MIRROR_TOKEN" {
		t.Fatalf("secret bindings = %+v", bound.Automation.SecretBindings)
	}
	if bound.Inputs["check_name"] != "github-ci" || bound.Inputs["severity"] != "error" || bound.Inputs["if_no_checks"] != "fail" {
		t.Fatalf("unexpected default inputs: %+v", bound.Inputs)
	}

	// Cross-account caller must allow api.github.com and bind GITHUB_TOKEN.
	crossCaller := Automation{
		On:      []string{EventChangesetMirrored},
		Checks:  []string{"gh-actions"},
		Secrets: []string{"GITHUB_TOKEN"},
		Network: []string{"api.github.com"},
		Action: Action{
			Kind: ActionUses,
			Uses: &UsesAction{
				Ref: "/gitslice/gitslice/templates/github-actions-ci@v0.5.0",
				With: map[string]string{
					"check_name":   "gh-actions",
					"checks":       "test,lint",
					"severity":     "warn",
					"if_no_checks": "pass",
				},
			},
		},
	}
	boundCross, err := BindTemplate(crossCaller, "acme", loaded, nil, nil)
	if err != nil {
		t.Fatalf("BindTemplate cross-account: %v", err)
	}
	if len(boundCross.Automation.Checks) != 1 || boundCross.Automation.Checks[0] != "gh-actions" {
		t.Fatalf("cross bound Checks = %+v", boundCross.Automation.Checks)
	}
	if boundCross.Inputs["checks"] != "test,lint" || boundCross.Inputs["severity"] != "warn" || boundCross.Inputs["if_no_checks"] != "pass" {
		t.Fatalf("cross bound Inputs = %+v", boundCross.Inputs)
	}

	// Missing secret or network host must be rejected.
	noSecret := crossCaller
	noSecret.Secrets = nil
	if _, err := BindTemplate(noSecret, "acme", loaded, nil, nil); err == nil {
		t.Fatal("expected BindTemplate to reject missing GITHUB_TOKEN secret")
	}

	noNetwork := crossCaller
	noNetwork.Network = nil
	if _, err := BindTemplate(noNetwork, "acme", loaded, nil, nil); err == nil {
		t.Fatal("expected BindTemplate to reject missing api.github.com network allowlist")
	}

	// Invalid check_name and repo format must be rejected.
	badCheck := crossCaller
	badCheck.Action.Uses = &UsesAction{
		Ref:  "/gitslice/gitslice/templates/github-actions-ci@v0.5.0",
		With: map[string]string{"check_name": "../bad"},
	}
	if _, err := BindTemplate(badCheck, "acme", loaded, nil, nil); err == nil {
		t.Fatal("expected BindTemplate to reject invalid check_name")
	}

	badRepo := crossCaller
	badRepo.Action.Uses = &UsesAction{
		Ref:  "/gitslice/gitslice/templates/github-actions-ci@v0.5.0",
		With: map[string]string{"repo": "not-a-repo"},
	}
	if _, err := BindTemplate(badRepo, "acme", loaded, nil, nil); err == nil {
		t.Fatal("expected BindTemplate to reject invalid repo override")
	}
}

func TestGitHubActionsCIScriptEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash script test requires unix shell")
	}
	for _, bin := range []string{"bash", "curl", "jq"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available", bin)
		}
	}

	scriptPath, err := filepath.Abs("../../templates/github-actions-ci.sh")
	if err != nil {
		t.Fatal(err)
	}

	// Install a fake gs-auto shim that records every invocation and returns a
	// synthetic check run id JSON object on `check create`.
	shimDir := t.TempDir()
	logPath := filepath.Join(shimDir, "gs-auto.log")
	shimScript := `#!/usr/bin/env bash
printf '%s\n' "$*" >> "$GS_AUTO_LOG"
if [ "$1" = "check" ] && [ "$2" = "create" ]; then
  printf '{"id":"chk_test_123","status":"running"}\n'
fi
`
	if err := os.WriteFile(filepath.Join(shimDir, "gs-auto"), []byte(shimScript), 0o755); err != nil {
		t.Fatal(err)
	}

	runScript := func(t *testing.T, apiURL string, event map[string]any, extraEnv ...string) (string, string, error) {
		t.Helper()
		_ = os.Remove(logPath)
		evBytes, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		evFile := filepath.Join(t.TempDir(), "event.json")
		if err := os.WriteFile(evFile, evBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", scriptPath)
		cmd.Env = append(os.Environ(),
			"PATH="+shimDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"GS_AUTO_LOG="+logPath,
			"GITSLICE_EVENT_FILE="+evFile,
			"GITHUB_API_URL="+apiURL,
			"GITHUB_TOKEN=test-sealed-token",
			"INPUT_POLL_INTERVAL_SECONDS=1",
			"INPUT_STARTUP_TIMEOUT_SECONDS=2",
			"INPUT_TIMEOUT_SECONDS=10",
		)
		cmd.Env = append(cmd.Env, extraEnv...)
		out, runErr := cmd.CombinedOutput()
		logBytes, _ := os.ReadFile(logPath)
		return string(out), string(logBytes), runErr
	}

	baseEvent := map[string]any{
		"event": "changeset.mirrored",
		"mirror": map[string]any{
			"git_sha":    "abcdef1234567890abcdef1234567890abcdef12",
			"ref":        "refs/heads/gitslice/cs-42",
			"remote_url": "https://github.com/acme/demo.git",
			"branch":     "main",
			"owner":      "acme",
			"repo":       "demo",
		},
	}

	t.Run("polls in_progress then passes", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer test-sealed-token" {
				t.Errorf("Authorization header = %q", r.Header.Get("Authorization"))
			}
			if r.URL.Path != "/repos/acme/demo/commits/abcdef1234567890abcdef1234567890abcdef12/check-runs" {
				http.NotFound(w, r)
				return
			}
			n := calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_, _ = fmt.Fprint(w, `{"total_count":2,"check_runs":[{"id":1,"name":"test","status":"in_progress","conclusion":null,"html_url":"https://github.com/acme/demo/runs/1"},{"id":2,"name":"lint","status":"completed","conclusion":"skipped","html_url":"https://github.com/acme/demo/runs/2"}]}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"total_count":2,"check_runs":[{"id":1,"name":"test","status":"completed","conclusion":"success","html_url":"https://github.com/acme/demo/runs/1"},{"id":2,"name":"lint","status":"completed","conclusion":"skipped","html_url":"https://github.com/acme/demo/runs/2"}]}`)
		}))
		defer srv.Close()

		out, callsLog, err := runScript(t, srv.URL, baseEvent)
		if err != nil {
			t.Fatalf("script failed: %v\noutput:\n%s\ngs-auto:\n%s", err, out, callsLog)
		}
		if calls.Load() < 2 {
			t.Fatalf("expected at least 2 polls, got %d", calls.Load())
		}
		if !strings.Contains(callsLog, "check create --name github-ci --status running") {
			t.Fatalf("missing check create in gs-auto log:\n%s", callsLog)
		}
		if !strings.Contains(callsLog, "check update chk_test_123 --status passed --summary GitHub Actions passed (2/2: lint, test)") {
			t.Fatalf("missing passed check update in gs-auto log:\n%s", callsLog)
		}
	})

	t.Run("rerun deduplication and failure blocks submit", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			// "test" failed in id=10 then succeeded on rerun id=20; "lint" failed in id=30.
			_, _ = fmt.Fprint(w, `{"total_count":3,"check_runs":[
				{"id":10,"name":"test","status":"completed","conclusion":"failure","html_url":"https://github.com/acme/demo/runs/10"},
				{"id":20,"name":"test","status":"completed","conclusion":"success","html_url":"https://github.com/acme/demo/runs/20"},
				{"id":30,"name":"lint","status":"completed","conclusion":"failure","html_url":"https://github.com/acme/demo/runs/30"}
			]}`)
		}))
		defer srv.Close()

		out, callsLog, err := runScript(t, srv.URL, baseEvent)
		if err == nil {
			t.Fatalf("expected non-zero exit on failed check\noutput:\n%s\ngs-auto:\n%s", out, callsLog)
		}
		if !strings.Contains(callsLog, "check update chk_test_123 --status failed --summary GitHub Actions failed (1/2 failed: lint [failure]) --details-url https://github.com/acme/demo/runs/30") {
			t.Fatalf("unexpected failure update in gs-auto log:\n%s", callsLog)
		}

		// With INPUT_CHECKS="test", the rerun-passing "test" check suffices and ignores failing "lint".
		out2, callsLog2, err2 := runScript(t, srv.URL, baseEvent, "INPUT_CHECKS=test")
		if err2 != nil {
			t.Fatalf("expected pass when filtering to passing check: %v\noutput:\n%s\ngs-auto:\n%s", err2, out2, callsLog2)
		}
		if !strings.Contains(callsLog2, "check update chk_test_123 --status passed --summary GitHub Actions passed (1/1: test)") {
			t.Fatalf("unexpected filtered pass log:\n%s", callsLog2)
		}

		// With INPUT_SEVERITY=warn, failing check passes Gitslice check with Warning prefix.
		out3, callsLog3, err3 := runScript(t, srv.URL, baseEvent, "INPUT_SEVERITY=warn")
		if err3 != nil {
			t.Fatalf("expected exit 0 in warn mode: %v\noutput:\n%s\ngs-auto:\n%s", err3, out3, callsLog3)
		}
		if !strings.Contains(callsLog3, "check update chk_test_123 --status passed --summary Warning: GitHub Actions failed (1/2 failed: lint [failure])") {
			t.Fatalf("unexpected warn log:\n%s", callsLog3)
		}
	})

	t.Run("no check runs obeys if_no_checks", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"total_count":0,"check_runs":[]}`)
		}))
		defer srv.Close()

		_, callsFail, errFail := runScript(t, srv.URL, baseEvent, "INPUT_STARTUP_TIMEOUT_SECONDS=1", "INPUT_IF_NO_CHECKS=fail")
		if errFail == nil {
			t.Fatalf("expected failure when if_no_checks=fail\ngs-auto:\n%s", callsFail)
		}
		if !strings.Contains(callsFail, "check update chk_test_123 --status failed") {
			t.Fatalf("expected failed check update:\n%s", callsFail)
		}

		outPass, callsPass, errPass := runScript(t, srv.URL, baseEvent, "INPUT_STARTUP_TIMEOUT_SECONDS=1", "INPUT_IF_NO_CHECKS=pass")
		if errPass != nil {
			t.Fatalf("expected pass when if_no_checks=pass: %v\noutput:\n%s\ngs-auto:\n%s", errPass, outPass, callsPass)
		}
		if !strings.Contains(callsPass, "check update chk_test_123 --status passed") {
			t.Fatalf("expected passed check update:\n%s", callsPass)
		}
	})
}

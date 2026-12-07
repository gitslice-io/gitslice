package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/internal/cmd/policy"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestPrintFolderPolicyAndAccountCIRunners(t *testing.T) {
	resp := &corev1.FolderPolicyResponse{
		Folder:            "/acme/web",
		Account:           "acme",
		CommitId:          "commit_123",
		OwnerConfigPath:   "/acme/.gitslice/owners.yaml",
		OwnerSourceFolder: "/acme",
		OwnerRules: []*corev1.FolderOwnerRule{
			{Paths: []string{"**"}, Owners: []string{"alice", "@acme/web"}, Require: 1, RequireHuman: 1},
		},
		Checks: []*corev1.FolderCheckDefinition{
			{Id: "lint", Name: "lint", Folder: "/acme", ConfigPath: "/acme/.gitslice/checks.yaml", Run: "go vet ./...", Required: true},
			{Id: "web/build", Name: "build", Folder: "/acme/web", ConfigPath: "/acme/web/.gitslice/checks.yaml", Run: "npm run build", Required: false},
		},
		Automations: []*corev1.AutomationDefinition{
			{Id: "web/deploy", Name: "deploy", Folder: "/acme/web", On: []string{"push", "manual"}, Action: "http", HttpUrl: "https://hooks.example.com/deploy"},
		},
		Secrets: []*corev1.FolderSecretEntry{
			{Name: "SHARED_KEY", SecretId: "sec_1", SourceFolder: "/acme", Paths: []string{"/acme"}},
			{Name: "WEB_TOKEN", SecretId: "sec_2", SourceFolder: "/acme/web", Paths: []string{"/acme/web"}},
		},
		CanManageSecrets: true,
		CiDaemonIds:      []string{"daemon_1"},
		CiDaemonNames:    []string{"org-ci"},
		Problems: []*corev1.FolderPolicyProblem{
			{Kind: "triggers", Folder: "/acme/web", File: "/acme/web/.gitslice/automations.yaml", Message: "bad syntax"},
		},
	}

	out := policy.FromProto(resp)
	var stdout, stderr bytes.Buffer
	if err := policy.Print(&stdout, &stderr, out); err != nil {
		t.Fatalf("policy.Print: %v", err)
	}
	text := stdout.String()
	for _, want := range []string{
		"folder: /acme/web",
		"source: /acme/.gitslice/owners.yaml",
		"require=1 require_human=1",
		"lint [required, from /acme]",
		"web/build\tnpm run build",
		"web/deploy\ton push,manual\thttp https://hooks.example.com/deploy",
		"SHARED_KEY\t(inherited from /acme)",
		"WEB_TOKEN\t(defined here)",
		"1. org-ci (daemon_1)",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("printFolderPolicy output missing %q:\n%s", want, text)
		}
	}
	if !strings.Contains(stderr.String(), "problem (triggers) /acme/web/.gitslice/automations.yaml: bad syntax") {
		t.Fatalf("stderr missing problem: %q", stderr.String())
	}
}

func TestSecretCreateDefaultsToWorkspaceFolder(t *testing.T) {
	// Outside any workspace, omitting --path returns scope_required.
	tmpOutside := t.TempDir()
	var stdout, stderr bytes.Buffer
	r := Runner{
		Dir:    tmpOutside,
		Stdin:  strings.NewReader("supersecret"),
		Stdout: &stdout,
		Stderr: &stderr,
	}
	err := r.Run(context.Background(), []string{"secret", "create", "MY_TOKEN"})
	if !isUserErrorCode(err, "scope_required") {
		t.Fatalf("secret create outside workspace err = %v, want scope_required", err)
	}

	// Inside a workspace folder (/acme/web), triggerFolder("") resolves /acme/web
	// so secret create without --path defaults to that folder.
	wsRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wsRoot, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, ".gs", "slice.json"), []byte(`{"account":"acme","slice":"home"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(wsRoot, "acme", "web")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	rIn := Runner{Dir: sub}
	folder, err := rIn.workspaceFolder("")
	if err != nil {
		t.Fatalf("workspaceFolder inside workspace: %v", err)
	}
	if folder != "/acme/web" {
		t.Fatalf("folder = %q, want /acme/web", folder)
	}
}

func TestAutomationPromptNonInteractiveChecks(t *testing.T) {
	def := &corev1.AutomationDefinition{
		Id: "infra/deploy",
		Inputs: []*corev1.AutomationInputSpec{
			{Name: "version", Type: "string", Required: true},
		},
		Manual: &corev1.AutomationManualPolicy{
			Confirm: "Deploy to prod?",
		},
	}
	r := Runner{Stdin: strings.NewReader(""), Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	// Missing required input fails non-interactively with invalid_argument.
	if err := r.promptMissingInputsAndConfirm(commandOptions{NonInteractive: true}, def, map[string]string{}, false); !isUserErrorCode(err, "invalid_argument") {
		t.Fatalf("missing input err = %v, want invalid_argument", err)
	}
	// Missing --yes fails non-interactively with confirmation_required.
	if err := r.promptMissingInputsAndConfirm(commandOptions{NonInteractive: true}, def, map[string]string{"version": "v1"}, false); !isUserErrorCode(err, "confirmation_required") {
		t.Fatalf("confirm err = %v, want confirmation_required", err)
	}
	// Passing --yes succeeds.
	if err := r.promptMissingInputsAndConfirm(commandOptions{NonInteractive: true}, def, map[string]string{"version": "v1"}, true); err != nil {
		t.Fatalf("with --yes err = %v", err)
	}
}

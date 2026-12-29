package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/cmd/policy"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestPrintFolderPolicyAndAccountCIRunners(t *testing.T) {
	resp := &corev1.FolderPolicyResponse{
		Folder:            "/acme/web",
		Account:           "acme",
		CommitId:          "commit_123",
		OwnerConfigPath:   "/acme/.gitslice/config.yaml",
		OwnerSourceFolder: "/acme",
		OwnerRules: []*corev1.FolderOwnerRule{
			{Paths: []string{"**"}, Owners: []string{"alice", "@acme/web"}, Require: 1, RequireHuman: 1},
		},
		Checks: []*corev1.FolderCheckDefinition{
			{CheckKey: "lint", Name: "lint", Folder: "/acme", ConfigPath: "/acme/.gitslice/config.yaml", ProducerWorkflowId: "lint", ProducerMode: "workflow", Required: true, InheritedFrom: "/acme"},
			{CheckKey: "web/build", Name: "build", Folder: "/acme/web", ConfigPath: "/acme/web/.gitslice/config.yaml", ProducerWorkflowId: "web/build", ProducerMode: "workflow", Required: false},
		},
		Workflows: []*corev1.WorkflowDefinition{
			{Id: "web/deploy", Name: "deploy", Folder: "/acme/web", On: []string{"push", "manual"}, Action: "http", HttpUrl: "https://hooks.example.com/deploy", Enabled: true},
		},
		Secrets: []*corev1.FolderSecretEntry{
			{Name: "SHARED_KEY", SecretId: "sec_1", SourceFolder: "/acme", Paths: []string{"/acme"}},
			{Name: "WEB_TOKEN", SecretId: "sec_2", SourceFolder: "/acme/web", Paths: []string{"/acme/web"}},
		},
		CanViewSecrets:   true,
		CanManageSecrets: true,
		RunnerIds:        []string{"daemon_1"},
		RunnerNames:      []string{"org-ci"},
		Problems: []*corev1.FolderPolicyProblem{
			{Kind: "workflows", Folder: "/acme/web", File: "/acme/web/.gitslice/workflows/bad.yaml", Message: "bad syntax"},
		},
	}

	out := policy.FromProto(resp)
	var stdout, stderr bytes.Buffer
	if err := policy.Print(&stdout, &stderr, out); err != nil {
		t.Fatalf("policy.Print: %v", err)
	}
	text := stdout.String()
	for _, want := range []string{
		"folder: //acme/web",
		"source: //acme/.gitslice/config.yaml",
		"require=1 require_human=1",
		"lint [required, from //acme]",
		"web/build",
		"web/deploy\ton push,manual\thttp https://hooks.example.com/deploy",
		"SHARED_KEY\t(inherited from //acme)",
		"WEB_TOKEN\t(defined here)",
		"1. org-ci (daemon_1)",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("printFolderPolicy output missing %q:\n%s", want, text)
		}
	}
	if !strings.Contains(stderr.String(), "problem (workflows) /acme/web/.gitslice/workflows/bad.yaml: bad syntax") {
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
	folder, err := clibase.WorkspaceFolder(rIn.cwd(), "")
	if err != nil {
		t.Fatalf("workspaceFolder inside workspace: %v", err)
	}
	if folder != "/acme/web" {
		t.Fatalf("folder = %q, want /acme/web", folder)
	}
}

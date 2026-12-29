package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/internal/cmd/importcmd"
)

func TestParseGitHubRepoSpec(t *testing.T) {
	cases := []struct {
		in        string
		wantOwner string
		wantRepo  string
		wantURL   string
		wantErr   bool
	}{
		{in: "acme/app", wantOwner: "acme", wantRepo: "app", wantURL: "https://github.com/acme/app.git"},
		{in: "https://github.com/acme/app", wantOwner: "acme", wantRepo: "app", wantURL: "https://github.com/acme/app.git"},
		{in: "https://github.com/acme/app.git", wantOwner: "acme", wantRepo: "app", wantURL: "https://github.com/acme/app.git"},
		{in: "https://gitlab.com/acme/app", wantErr: true},
		{in: "just-one-segment", wantErr: true},
		{in: "", wantErr: true},
	}
	for _, tc := range cases {
		owner, repo, cloneURL, err := importcmd.ParseGitHubRepoSpec(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("importcmd.ParseGitHubRepoSpec(%q) expected error, got %s/%s", tc.in, owner, repo)
			}
			continue
		}
		if err != nil {
			t.Fatalf("importcmd.ParseGitHubRepoSpec(%q): %v", tc.in, err)
		}
		if owner != tc.wantOwner || repo != tc.wantRepo || cloneURL != tc.wantURL {
			t.Fatalf("importcmd.ParseGitHubRepoSpec(%q) = (%q, %q, %q), want (%q, %q, %q)", tc.in, owner, repo, cloneURL, tc.wantOwner, tc.wantRepo, tc.wantURL)
		}
	}
}

func TestMigrateGitHubDryRunTextAndJSON(t *testing.T) {
	var stdout, stderr bytes.Buffer
	r := Runner{Home: t.TempDir(), Stdout: &stdout, Stderr: &stderr}
	if err := r.Run(context.Background(), []string{
		"migrate", "github", "acme/payments",
		"--account", "acme",
		"--token-secret", "GH_PAT",
		"--gh-checks", "test,lint",
		"--changeset-ref-prefix", "ci/cs-",
		"--dry-run",
		"--json",
	}); err != nil {
		t.Fatalf("migrate github --dry-run --json: %v\n%s", err, stderr.String())
	}
	var got importcmd.MigrateGitHubResult
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal json: %v\n%s", err, stdout.String())
	}
	if got.Repository != "acme/payments" || got.Slice != "acme/payments" || got.MountPath != "/acme/payments" || !got.DryRun {
		t.Fatalf("unexpected dry-run result: %+v", got)
	}
	if !strings.Contains(got.WorkflowSnippet, `"ci/cs-*"`) {
		t.Fatalf("workflow snippet missing custom prefix:\n%s", got.WorkflowSnippet)
	}
	if !strings.Contains(got.WorkflowFileSnippet, "GITHUB_TOKEN: GH_PAT") || !strings.Contains(got.WorkflowFileSnippet, `checks: "test,lint"`) || !strings.Contains(got.WorkflowFileSnippet, "required: true") {
		t.Fatalf("workflow file snippet missing bindings/checks/required:\n%s", got.WorkflowFileSnippet)
	}

	stdout.Reset()
	stderr.Reset()
	if err := r.Run(context.Background(), []string{
		"migrate", "github", "https://github.com/acme/payments.git",
		"--account", "acme",
		"--dry-run",
	}); err != nil {
		t.Fatalf("migrate github --dry-run text: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "gs slice mirror rm acme/payments") {
		t.Fatalf("expected reversibility note in text output:\n%s", stdout.String())
	}
}

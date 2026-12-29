package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/internal/cmd/workflow"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

func TestWorkflowTopLevelCommandAliasesAndCleanBreak(t *testing.T) {
	// 1. `gs workflow`, `gs wf`, and `gs workflows` work; `gs auto` is removed (v2 clean break).
	for _, alias := range []string{"workflow", "wf", "workflows"} {
		var stdout, stderr bytes.Buffer
		r := Runner{Home: t.TempDir(), Dir: t.TempDir(), Stdout: &stdout, Stderr: &stderr}
		if err := r.Run(context.Background(), []string{alias, "ls", "--help"}); err != nil {
			t.Fatalf("gs %s ls --help failed: %v\nstderr:\n%s", alias, err, stderr.String())
		}
		if !strings.Contains(stdout.String(), "--all") || !strings.Contains(stdout.String(), "--scheduled") {
			t.Fatalf("gs %s ls --help missing catalog flags:\n%s", alias, stdout.String())
		}
	}

	// 2. Do NOT register top-level `gs run`, `gs auto`, or `gs automation`.
	root := (Runner{}).rootCommand()
	for _, cmd := range root.Commands() {
		for _, forbidden := range []string{"run", "auto", "automation", "automations"} {
			if cmd.Name() == forbidden {
				t.Fatalf("unexpected top-level command %q", cmd.Name())
			}
			for _, a := range cmd.Aliases {
				if a == forbidden {
					t.Fatalf("unexpected top-level alias %q on %q", a, cmd.Name())
				}
			}
		}
	}

	// 3. `gs schema` lists `gs wf ls [folder]` as an alias for `gs workflow ls [folder]`.
	doc := runSchemaForTest(t)
	var foundWFAlias bool
	for _, c := range doc.Commands {
		if c.Use == "gs workflow ls [folder]" {
			for _, a := range c.Aliases {
				if a == "gs wf ls [folder]" {
					foundWFAlias = true
				}
			}
		}
	}
	if !foundWFAlias {
		t.Fatal("gs schema missing gs wf ls [folder] alias for gs workflow ls [folder]")
	}
}

func TestWorkflowValidateDiscoversV2ConfigsAndRejectsLegacyAutomations(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()

	writeTestConfigFile(t, root, ".gitslice/config.yaml", `version: 2
checks:
  unit:
    runs_on: pool
    container:
      image: golang:1.24
    run: go test ./...
`)
	writeTestConfigFile(t, root, ".gitslice/workflows/deploy.yaml", `version: 2
name: Deploy Prod
description: Deploy production binary
on:
  manual: {}
runs_on: hosted
bash:
  runtime: base
  script: scripts/deploy.sh
`)
	writeTestConfigFile(t, root, ".gitslice/scripts/deploy.sh", "#!/bin/sh\necho deploy\n")
	writeTestConfigFile(t, root, ".gitslice/workflows/nightly.yml", `version: 2
on:
  schedule:
    cron: "0 3 * * *"
    timezone: UTC
  manual: {}
runs_on: hosted
bash:
  runtime: base
  run: echo nightly
`)

	r, stdout, stderr := newTestValidateRunner(root, home, "", "")
	if err := r.Run(context.Background(), []string{"workflow", "validate", "--offline", "--json"}); err != nil {
		t.Fatalf("gs workflow validate --offline --json failed: %v\nstderr:\n%s\nstdout:\n%s", err, stderr.String(), stdout.String())
	}
	var out workflow.ValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode workflow validate JSON: %v\n%s", err, stdout.String())
	}
	if !out.Valid {
		t.Fatalf("expected valid result, got %+v", out)
	}
	seen := map[string]bool{}
	for _, f := range out.Files {
		seen[f.Path] = true
		if !f.Valid {
			t.Fatalf("file %s invalid: %+v", f.Path, f)
		}
	}
	for _, want := range []string{
		".gitslice/config.yaml",
		".gitslice/workflows/deploy.yaml",
		".gitslice/workflows/nightly.yml",
	} {
		if !seen[want] {
			t.Fatalf("gs workflow validate did not discover %q (discovered: %v)", want, seen)
		}
	}

	// Duplicate ID across config.yaml checks: and workflows/*.yaml fails validation.
	dupRoot := t.TempDir()
	writeTestConfigFile(t, dupRoot, ".gitslice/config.yaml", `version: 2
checks:
  deploy:
    runs_on: pool
    container:
      image: alpine:3
    run: echo from-config
`)
	writeTestConfigFile(t, dupRoot, ".gitslice/workflows/deploy.yaml", `version: 2
on:
  manual: {}
runs_on: hosted
bash:
  runtime: base
  run: echo from-workflow
`)
	rDup, stdoutDup, _ := newTestValidateRunner(dupRoot, home, "", "")
	if err := rDup.Run(context.Background(), []string{"workflow", "validate", "--offline", "--json"}); err == nil {
		t.Fatalf("expected duplicate ID error, got nil; stdout=%s", stdoutDup.String())
	}
	if !strings.Contains(stdoutDup.String(), "duplicate") {
		t.Fatalf("expected duplicate definition diagnostic, got:\n%s", stdoutDup.String())
	}

	// Missing script referenced by workflows/*.yaml is caught relative to .gitslice/.
	missingScriptRoot := t.TempDir()
	writeTestConfigFile(t, missingScriptRoot, ".gitslice/workflows/missing.yaml", `version: 2
on:
  manual: {}
runs_on: hosted
bash:
  runtime: base
  script: scripts/does-not-exist.sh
`)
	rMiss, stdoutMiss, _ := newTestValidateRunner(missingScriptRoot, home, "", "")
	if err := rMiss.Run(context.Background(), []string{"workflow", "validate", "--offline", "--json"}); err == nil {
		t.Fatalf("expected missing script error, got nil; stdout=%s", stdoutMiss.String())
	}
	if !strings.Contains(stdoutMiss.String(), "not found") {
		t.Fatalf("expected missing script diagnostic, got:\n%s", stdoutMiss.String())
	}
}

type fakeWorkflowCompleteGRPCServer struct {
	corev1.UnimplementedAuthServiceServer
	corev1.UnimplementedWorkflowServiceServer

	lastReq *corev1.ListWorkflowsRequest
	defs    []*corev1.WorkflowDefinition
}

func (s *fakeWorkflowCompleteGRPCServer) GetAuthStatus(_ context.Context, _ *corev1.GetAuthStatusRequest) (*corev1.GetAuthStatusResponse, error) {
	return &corev1.GetAuthStatusResponse{
		SubjectId: "user_1",
		Accounts:  []string{"gitslice"},
	}, nil
}

func (s *fakeWorkflowCompleteGRPCServer) ListWorkflows(_ context.Context, req *corev1.ListWorkflowsRequest) (*corev1.ListWorkflowsResponse, error) {
	s.lastReq = req
	return &corev1.ListWorkflowsResponse{Workflows: s.defs}, nil
}

func TestDynamicShellCompletionForWorkflowID(t *testing.T) {
	srv := &fakeWorkflowCompleteGRPCServer{
		defs: []*corev1.WorkflowDefinition{
			{Id: "ops/deploy-vm", Description: "Deploy production VM"},
			{Id: "ops/apply-config", Description: "Apply VM config"},
			{Id: "web/build", Description: "Build web bundle"},
		},
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	corev1.RegisterAuthServiceServer(gs, srv)
	corev1.RegisterWorkflowServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})

	home := t.TempDir()
	cfgDir := filepath.Join(home, ".gitslice")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgBytes, _ := json.Marshal(UserConfig{ServerAddr: lis.Addr().String(), Token: "tok_test"})
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. `gs __complete workflow run ops/` completes manual workflow IDs with descriptions.
	var stdout, stderr bytes.Buffer
	r := Runner{Home: home, Dir: t.TempDir(), Stdout: &stdout, Stderr: &stderr, Insecure: true}
	if err := r.Run(context.Background(), []string{"__complete", "workflow", "run", "ops/"}); err != nil {
		t.Fatalf("__complete workflow run failed: %v\nstderr:\n%s", err, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "ops/deploy-vm\tDeploy production VM") ||
		!strings.Contains(out, "ops/apply-config\tApply VM config") ||
		strings.Contains(out, "web/build") {
		t.Fatalf("unexpected __complete workflow run output:\n%s", out)
	}
	if srv.lastReq == nil || srv.lastReq.GetScope() != "account_catalog" || !srv.lastReq.GetHasManual() {
		t.Fatalf("expected account_catalog has_manual=true query, got %+v", srv.lastReq)
	}

	// 2. Works via `gs wf run` alias as well.
	stdout.Reset()
	stderr.Reset()
	if err := r.Run(context.Background(), []string{"__complete", "wf", "run", "ops/d"}); err != nil {
		t.Fatalf("__complete wf run failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "ops/deploy-vm\tDeploy production VM") {
		t.Fatalf("unexpected __complete wf run output:\n%s", stdout.String())
	}

	// 3. `--workflow` flag completion on `gs workflow runs`.
	stdout.Reset()
	stderr.Reset()
	if err := r.Run(context.Background(), []string{"__complete", "workflow", "runs", "--workflow", "web/"}); err != nil {
		t.Fatalf("__complete workflow runs --workflow failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "web/build\tBuild web bundle") {
		t.Fatalf("unexpected __complete workflow runs --workflow output:\n%s", stdout.String())
	}

	// 4. Unauthenticated / unconfigured home fails silently with empty completions.
	stdout.Reset()
	stderr.Reset()
	rNoAuth := Runner{Home: t.TempDir(), Dir: t.TempDir(), Stdout: &stdout, Stderr: &stderr, Env: map[string]string{}}
	if err := rNoAuth.Run(context.Background(), []string{"__complete", "workflow", "run", "ops/"}); err != nil {
		t.Fatalf("__complete without auth should fail silently, got: %v", err)
	}
	if strings.Contains(stdout.String(), "ops/deploy-vm") {
		t.Fatalf("unexpected completion output without auth:\n%s", stdout.String())
	}
}

func TestHelpWorkflowsDocumentsV2Features(t *testing.T) {
	var stdout, stderr bytes.Buffer
	r := Runner{Home: t.TempDir(), Dir: t.TempDir(), Stdout: &stdout, Stderr: &stderr}
	if err := r.Run(context.Background(), []string{"help", "workflows"}); err != nil {
		t.Fatalf("gs help workflows failed: %v\nstderr:\n%s", err, stderr.String())
	}
	body := stdout.String()
	for _, want := range []string{
		".gitslice/workflows/<name>.yaml",
		"gs workflow ls --all",
		"gs workflow ls --on <trigger>",
		"gs workflow watch",
		"gs workflow validate",
		"gs wf",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("gs help workflows missing %q:\n%s", want, body)
		}
	}
}

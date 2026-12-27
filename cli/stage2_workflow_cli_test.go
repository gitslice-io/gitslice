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

	"gitslice.io/gitslice/cli/internal/cmd/auto"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

func TestWorkflowTopLevelAliasAndNoGenericRunCommand(t *testing.T) {
	// 1. `gs workflow` and `gs workflows` invoke `gs auto` subcommands.
	for _, alias := range []string{"workflow", "workflows"} {
		var stdout, stderr bytes.Buffer
		r := Runner{Home: t.TempDir(), Dir: t.TempDir(), Stdout: &stdout, Stderr: &stderr}
		if err := r.Run(context.Background(), []string{alias, "ls", "--help"}); err != nil {
			t.Fatalf("gs %s ls --help failed: %v\nstderr:\n%s", alias, err, stderr.String())
		}
		if !strings.Contains(stdout.String(), "--all") || !strings.Contains(stdout.String(), "--scheduled") {
			t.Fatalf("gs %s ls --help missing catalog flags:\n%s", alias, stdout.String())
		}
	}

	// 2. Do NOT register a generic top-level `gs run` command.
	root := (Runner{}).rootCommand()
	for _, cmd := range root.Commands() {
		if cmd.Name() == "run" {
			t.Fatalf("unexpected generic top-level command %q", cmd.Name())
		}
		for _, a := range cmd.Aliases {
			if a == "run" {
				t.Fatalf("unexpected generic top-level alias %q on %q", a, cmd.Name())
			}
		}
	}

	// 3. `gs schema` lists `gs workflow ls [folder]` as an alias for `gs auto ls [folder]`.
	doc := runSchemaForTest(t)
	var foundWorkflowAlias bool
	for _, c := range doc.Commands {
		if c.Use == "gs auto ls [folder]" {
			for _, a := range c.Aliases {
				if a == "gs workflow ls [folder]" {
					foundWorkflowAlias = true
				}
			}
		}
	}
	if !foundWorkflowAlias {
		t.Fatal("gs schema missing gs workflow ls [folder] alias for gs auto ls [folder]")
	}
}

func TestAutoValidateDiscoversWorkflowsYAMLAndYML(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()

	writeTestConfigFile(t, root, ".gitslice/config.yaml", `version: 1
checks:
  unit:
    run: go test ./...
`)
	writeTestConfigFile(t, root, ".gitslice/automations/legacy-split.yaml", `version: 1
on: [push]
action:
  bash:
    run: echo split
`)
	writeTestConfigFile(t, root, ".gitslice/workflows/deploy.yaml", `version: 1
display_name: Deploy Prod
description: Deploy production binary
on: [manual]
action:
  bash:
    script: scripts/deploy.sh
`)
	writeTestConfigFile(t, root, ".gitslice/scripts/deploy.sh", "#!/bin/sh\necho deploy\n")
	writeTestConfigFile(t, root, ".gitslice/workflows/nightly.yml", `version: 1
on: [schedule, manual]
schedule:
  cron: "0 3 * * *"
  timezone: UTC
action:
  bash:
    run: echo nightly
`)

	r, stdout, stderr := newTestValidateRunner(root, home, "", "")
	if err := r.Run(context.Background(), []string{"auto", "validate", "--offline", "--json"}); err != nil {
		t.Fatalf("gs auto validate --offline --json failed: %v\nstderr:\n%s\nstdout:\n%s", err, stderr.String(), stdout.String())
	}
	var out auto.ValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode auto validate JSON: %v\n%s", err, stdout.String())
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
		".gitslice/automations/legacy-split.yaml",
		".gitslice/workflows/deploy.yaml",
		".gitslice/workflows/nightly.yml",
	} {
		if !seen[want] {
			t.Fatalf("gs auto validate did not discover %q (discovered: %v)", want, seen)
		}
	}

	// Duplicate ID across config.yaml and workflows/*.yaml fails validation.
	dupRoot := t.TempDir()
	writeTestConfigFile(t, dupRoot, ".gitslice/config.yaml", `version: 1
automations:
  deploy:
    on: [manual]
    action:
      bash:
        run: echo from-config
`)
	writeTestConfigFile(t, dupRoot, ".gitslice/workflows/deploy.yaml", `version: 1
on: [manual]
action:
  bash:
    run: echo from-workflow
`)
	rDup, stdoutDup, _ := newTestValidateRunner(dupRoot, home, "", "")
	if err := rDup.Run(context.Background(), []string{"auto", "validate", "--offline", "--json"}); err == nil {
		t.Fatalf("expected duplicate ID error, got nil; stdout=%s", stdoutDup.String())
	}
	if !strings.Contains(stdoutDup.String(), "duplicate definition") {
		t.Fatalf("expected duplicate definition diagnostic, got:\n%s", stdoutDup.String())
	}

	// Missing script referenced by workflows/*.yaml is caught relative to .gitslice/.
	missingScriptRoot := t.TempDir()
	writeTestConfigFile(t, missingScriptRoot, ".gitslice/workflows/missing.yaml", `version: 1
on: [manual]
action:
  bash:
    script: scripts/does-not-exist.sh
`)
	rMiss, stdoutMiss, _ := newTestValidateRunner(missingScriptRoot, home, "", "")
	if err := rMiss.Run(context.Background(), []string{"auto", "validate", "--offline", "--json"}); err == nil {
		t.Fatalf("expected missing script error, got nil; stdout=%s", stdoutMiss.String())
	}
	if !strings.Contains(stdoutMiss.String(), "not found") {
		t.Fatalf("expected missing script diagnostic, got:\n%s", stdoutMiss.String())
	}
}

type fakeAutoCompleteGRPCServer struct {
	corev1.UnimplementedAuthServiceServer
	corev1.UnimplementedAutomationServiceServer

	lastReq *corev1.ListAutomationsRequest
	defs    []*corev1.AutomationDefinition
}

func (s *fakeAutoCompleteGRPCServer) GetAuthStatus(_ context.Context, _ *corev1.GetAuthStatusRequest) (*corev1.GetAuthStatusResponse, error) {
	return &corev1.GetAuthStatusResponse{
		SubjectId: "user_1",
		Accounts:  []string{"gitslice"},
	}, nil
}

func (s *fakeAutoCompleteGRPCServer) ListAutomations(_ context.Context, req *corev1.ListAutomationsRequest) (*corev1.ListAutomationsResponse, error) {
	s.lastReq = req
	return &corev1.ListAutomationsResponse{Automations: s.defs}, nil
}

func TestDynamicShellCompletionForAutomationID(t *testing.T) {
	srv := &fakeAutoCompleteGRPCServer{
		defs: []*corev1.AutomationDefinition{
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
	corev1.RegisterAutomationServiceServer(gs, srv)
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

	// 1. `gs __complete auto run ops/` completes manual automation IDs with descriptions.
	var stdout, stderr bytes.Buffer
	r := Runner{Home: home, Dir: t.TempDir(), Stdout: &stdout, Stderr: &stderr, Insecure: true}
	if err := r.Run(context.Background(), []string{"__complete", "auto", "run", "ops/"}); err != nil {
		t.Fatalf("__complete auto run failed: %v\nstderr:\n%s", err, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "ops/deploy-vm\tDeploy production VM") ||
		!strings.Contains(out, "ops/apply-config\tApply VM config") ||
		strings.Contains(out, "web/build") {
		t.Fatalf("unexpected __complete auto run output:\n%s", out)
	}
	if srv.lastReq == nil || srv.lastReq.GetScope() != "account_catalog" || !srv.lastReq.GetHasManual() {
		t.Fatalf("expected account_catalog has_manual=true query, got %+v", srv.lastReq)
	}

	// 2. Works via `gs workflow run` alias as well.
	stdout.Reset()
	stderr.Reset()
	if err := r.Run(context.Background(), []string{"__complete", "workflow", "run", "ops/d"}); err != nil {
		t.Fatalf("__complete workflow run failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "ops/deploy-vm\tDeploy production VM") {
		t.Fatalf("unexpected __complete workflow run output:\n%s", stdout.String())
	}

	// 3. `--automation` flag completion on `gs auto runs`.
	stdout.Reset()
	stderr.Reset()
	if err := r.Run(context.Background(), []string{"__complete", "auto", "runs", "--automation", "web/"}); err != nil {
		t.Fatalf("__complete auto runs --automation failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "web/build\tBuild web bundle") {
		t.Fatalf("unexpected __complete auto runs --automation output:\n%s", stdout.String())
	}

	// 4. Unauthenticated / unconfigured home fails silently with empty completions.
	stdout.Reset()
	stderr.Reset()
	rNoAuth := Runner{Home: t.TempDir(), Dir: t.TempDir(), Stdout: &stdout, Stderr: &stderr, Env: map[string]string{}}
	if err := rNoAuth.Run(context.Background(), []string{"__complete", "auto", "run", "ops/"}); err != nil {
		t.Fatalf("__complete without auth should fail silently, got: %v", err)
	}
	if strings.Contains(stdout.String(), "ops/deploy-vm") {
		t.Fatalf("unexpected completion output without auth:\n%s", stdout.String())
	}
}

func TestHelpAutomationsDocumentsStage2Features(t *testing.T) {
	var stdout, stderr bytes.Buffer
	r := Runner{Home: t.TempDir(), Dir: t.TempDir(), Stdout: &stdout, Stderr: &stderr}
	if err := r.Run(context.Background(), []string{"help", "automations"}); err != nil {
		t.Fatalf("gs help automations failed: %v\nstderr:\n%s", err, stderr.String())
	}
	body := stdout.String()
	for _, want := range []string{
		".gitslice/workflows/<name>.yaml",
		"gs auto ls --all",
		"gs auto ls --on <trigger>",
		"gs auto watch",
		"gs auto validate",
		"gs workflow",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("gs help automations missing %q:\n%s", want, body)
		}
	}
}

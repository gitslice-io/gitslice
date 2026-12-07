package automationspec

import (
	"context"
	"testing"
)

type mapTreeReader map[string][]byte

func (m mapTreeReader) ReadFile(_ context.Context, _, p string) ([]byte, error) {
	if data, ok := m[p]; ok {
		return data, nil
	}
	return nil, ErrNotFound
}

func TestFolderDockerfileDefaultAndLocalCIPolicies(t *testing.T) {
	yamlDoc := []byte(`version: 1
defaults:
  required: true
  local_ci: review
automations:
  unit:
    on: [changeset.created, changeset.updated]
    action:
      bash:
        run: go test ./...
  trusted-lint:
    on: [changeset.created, changeset.updated]
    local_ci: trusted
    action:
      bash:
        run: go vet ./...
  hosted-only:
    on: [changeset.created, changeset.updated]
    local_ci: off
    action:
      bash:
        image: alpine:3.20
        run: echo ok
  self-hosted:
    on: [changeset.created, changeset.updated]
    action:
      bash:
        runs_on: ["@acme/runners"]
        run: echo host
`)
	tree := mapTreeReader{
		"/acme/svc/.gitslice/automations.yaml": yamlDoc,
		"/acme/svc/.gitslice/Dockerfile":       []byte("FROM golang:1.24\n"),
	}
	matches, err := ResolveChangesetBash(context.Background(), tree, "", "acme", DefaultRef, []string{"/acme/svc/app.go"})
	if err != nil {
		t.Fatalf("ResolveChangesetBash: %v", err)
	}
	byName := map[string]Automation{}
	for _, m := range matches {
		byName[m.Name] = m.Automation
	}

	// unit inherits local_ci: review and auto-defaults build.dockerfile to .gitslice/Dockerfile.
	unit := byName["unit"]
	if unit.EffectiveLocalCI() != LocalCIReview {
		t.Fatalf("unit EffectiveLocalCI = %q, want %q", unit.EffectiveLocalCI(), LocalCIReview)
	}
	if unit.Action.Bash.Build == nil || unit.Action.Bash.Build.Dockerfile != DockerfileName {
		t.Fatalf("unit Build = %+v, want auto-defaulted %q", unit.Action.Bash.Build, DockerfileName)
	}

	// trusted-lint overrides local_ci to trusted and also gets .gitslice/Dockerfile.
	lint := byName["trusted-lint"]
	if lint.EffectiveLocalCI() != LocalCITrusted {
		t.Fatalf("trusted-lint EffectiveLocalCI = %q, want %q", lint.EffectiveLocalCI(), LocalCITrusted)
	}
	if lint.Action.Bash.Build == nil || lint.Action.Bash.Build.Dockerfile != DockerfileName {
		t.Fatalf("trusted-lint Build = %+v, want auto-defaulted %q", lint.Action.Bash.Build, DockerfileName)
	}

	// hosted-only has explicit image and local_ci: off -> Build stays nil.
	hosted := byName["hosted-only"]
	if hosted.EffectiveLocalCI() != LocalCIOff {
		t.Fatalf("hosted-only EffectiveLocalCI = %q, want %q", hosted.EffectiveLocalCI(), LocalCIOff)
	}
	if hosted.Action.Bash.Build != nil || hosted.Action.Bash.Image != "alpine:3.20" {
		t.Fatalf("hosted-only should keep explicit image, got image=%q build=%+v", hosted.Action.Bash.Image, hosted.Action.Bash.Build)
	}

	// self-hosted has runs_on -> Build stays nil.
	sh := byName["self-hosted"]
	if sh.Action.Bash.Build != nil {
		t.Fatalf("self-hosted runs_on must not auto-default Dockerfile, got %+v", sh.Action.Bash.Build)
	}

	// Invalid local_ci value is rejected.
	if _, err := Parse([]byte("version: 1\ndefaults:\n  local_ci: bogus\nautomations:\n  a:\n    on: [push]\n    action:\n      bash:\n        run: echo ok\n")); err == nil {
		t.Fatal("expected error for invalid defaults.local_ci")
	}
}

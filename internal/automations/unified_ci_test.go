package automations

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/internal/storage"
	"gitslice.io/gitslice/internal/storage/memory"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestParseUnifiedCIAutomations(t *testing.T) {
	t.Run("defaults, services, container build, and implicit required check on action.bash", func(t *testing.T) {
		f, err := Parse([]byte(`
version: 1
defaults:
  runs_on: ["@acme/ci-runners"]
  required: true
  timeout: 20m
  build:
    dockerfile: ci/Dockerfile
    inputs: [go.mod, go.sum]
  env:
    GOFLAGS: "-mod=readonly"
  memory: 4g
  cpus: "2"
services:
  postgres:
    image: postgres:16-alpine
    env:
      POSTGRES_HOST_AUTH_METHOD: trust
    ready: "pg_isready -U postgres -h 127.0.0.1"
    ready_timeout: 45s
automations:
  unit:
    on: [changeset.created, changeset.updated, manual]
    paths: ["**/*.go"]
    action:
      bash:
        run: go test ./...
  e2e:
    on: [changeset.created, changeset.updated]
    action:
      bash:
        services: [postgres]
        env:
          E2E: "1"
        run: go test ./tests/...
  lint-opt:
    on: [changeset.created]
    required: false
    action:
      bash:
        image: golang:1.24
        run: golangci-lint run
  deploy:
    on: [push]
    action:
      bash:
        run: ./deploy.sh
`))
		if err != nil {
			t.Fatalf("Parse() error: %v", err)
		}

		unit := f.Automations["unit"]
		if !unit.Required {
			t.Fatal("unit.Required = false, want true via defaults")
		}
		if !slices.Equal(unit.Checks, []string{"unit"}) {
			t.Fatalf("unit.Checks = %v, want [unit]", unit.Checks)
		}
		if unit.Timeout != 20*time.Minute {
			t.Fatalf("unit.Timeout = %v, want 20m", unit.Timeout)
		}
		if unit.Action.Bash == nil || unit.Action.Bash.Build == nil || unit.Action.Bash.Build.Dockerfile != "ci/Dockerfile" {
			t.Fatalf("unit did not inherit defaults.build: %+v", unit.Action.Bash)
		}
		if unit.Action.Bash.Checkout != BashCheckoutFolder {
			t.Fatalf("unit.Checkout = %q, want folder", unit.Action.Bash.Checkout)
		}
		if unit.Action.Bash.Env["GOFLAGS"] != "-mod=readonly" {
			t.Fatalf("unit.Env = %v, want GOFLAGS inherited", unit.Action.Bash.Env)
		}

		e2e := f.Automations["e2e"]
		if !slices.Equal(e2e.Action.Bash.Services, []string{"postgres"}) {
			t.Fatalf("e2e.Services = %v, want [postgres]", e2e.Action.Bash.Services)
		}
		if svc, ok := e2e.Action.Bash.ServiceSpecs["postgres"]; !ok || svc.Image != "postgres:16-alpine" {
			t.Fatalf("e2e.ServiceSpecs = %+v, want resolved postgres service", e2e.Action.Bash.ServiceSpecs)
		}
		if e2e.Action.Bash.Env["GOFLAGS"] != "-mod=readonly" || e2e.Action.Bash.Env["E2E"] != "1" {
			t.Fatalf("e2e.Env = %v, want merged defaults+local env", e2e.Action.Bash.Env)
		}

		lint := f.Automations["lint-opt"]
		if lint.Required {
			t.Fatal("lint-opt.Required = true, want false (explicit override)")
		}
		if lint.Action.Bash.Image != "golang:1.24" || lint.Action.Bash.Build != nil {
			t.Fatalf("lint-opt image should override defaults.build: image=%q build=%+v", lint.Action.Bash.Image, lint.Action.Bash.Build)
		}

		// Push-only automation should NOT inherit defaults.required.
		deploy := f.Automations["deploy"]
		if deploy.Required {
			t.Fatal("deploy.Required = true, want false for push-only automation")
		}
	})

	t.Run("daemon-backed container bash without runs_on and scalar cache mounts", func(t *testing.T) {
		f, err := Parse([]byte(`
version: 1
defaults:
  required: true
  timeout: "20m"
  build:
    dockerfile: ops/ci/Dockerfile
    inputs: [go.mod, go.sum]
  cache: ["/cache/go-build"]
  env:
    GOFLAGS: "-mod=readonly"
automations:
  test:
    on: [changeset.created, changeset.updated]
    paths: ["**/*.go"]
    action:
      bash:
        run: go test ./...
  deploy-vm:
    on: [push, manual]
    action:
      bash:
        runs_on: ["@acme/prod-vm"]
        checkout: folder
        script: ops/deploy.sh
`))
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}
		testAuto := f.Automations["test"]
		if !testAuto.Required || !testAuto.Action.Bash.UsesDaemonContainer() {
			t.Fatalf("expected required daemon container bash, got required=%v usesDaemon=%v", testAuto.Required, testAuto.Action.Bash.UsesDaemonContainer())
		}
		if len(testAuto.Action.Bash.Cache) != 1 || testAuto.Action.Bash.Cache[0].Paths[0] != "/cache/go-build" {
			t.Fatalf("unexpected scalar cache: %+v", testAuto.Action.Bash.Cache)
		}
		if testAuto.Timeout != 20*time.Minute {
			t.Fatalf("timeout = %v, want 20m", testAuto.Timeout)
		}
		deploy := f.Automations["deploy-vm"]
		if deploy.Required || deploy.Action.Bash.Build != nil || len(deploy.Action.Bash.Cache) != 0 {
			t.Fatalf("explicit runs_on deploy should not inherit container defaults: required=%v build=%+v cache=%+v", deploy.Required, deploy.Action.Bash.Build, deploy.Action.Bash.Cache)
		}
	})

	t.Run("rejects memory without image/build/setup/runs_on", func(t *testing.T) {
		_, err := Parse([]byte(`
version: 1
automations:
  unit:
    on: [changeset.created]
    action:
      bash:
        memory: 2g
        run: go test ./...
`))
		if err == nil || !strings.Contains(err.Error(), "require image, build, setup, or runs_on") {
			t.Fatalf("Parse() error = %v, want error requiring image/build/setup/runs_on", err)
		}
	})

	t.Run("rejects services without image or build", func(t *testing.T) {
		_, err := Parse([]byte(`
version: 1
services:
  postgres:
    image: postgres:16-alpine
automations:
  e2e:
    on: [changeset.created]
    action:
      bash:
        runs_on: ["@acme/ci"]
        services: [postgres]
        run: go test ./...
`))
		if err == nil || !strings.Contains(err.Error(), "requires action.bash.image or action.bash.build") {
			t.Fatalf("Parse() error = %v, want error requiring image or build", err)
		}
	})
}

func TestRequiredForChangesWithImplicitBashCheck(t *testing.T) {
	tree := mapTree{
		"/acme/web/.gitslice/automations.yaml": `
version: 1
automations:
  build:
    on: [changeset.created, changeset.updated]
    required: true
    action:
      bash:
        runtime: node
        run: pnpm build && pnpm test
`,
	}
	got, err := RequiredForChanges(context.Background(), tree, "root", "acme", DefaultRef, []Change{
		{Path: "/acme/web/src/app.tsx", Kind: ChangeModified},
	})
	if err != nil {
		t.Fatalf("RequiredForChanges: %v", err)
	}
	want := []string{"web/build"}
	if !slices.Equal(got, want) {
		t.Fatalf("RequiredForChanges = %v, want %v", got, want)
	}
}

func TestBashAutoProjectedCheckLifecycle(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	sl := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "api"}, []string{"/acme/api"}, "private")
	mem.PutCommitWithFiles("sha256:base", []storage.FileEntry{
		{Path: "/acme/api/main.go", ContentHash: "sha256:h1", Mode: 0o100644, Size: 10},
	}, []string{"/acme/api/main.go"})
	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: sl.Ref,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   "sha256:base",
		Title:          "test unified bash check",
	})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := mem.Changesets.AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
		BaseCommitId: "sha256:base",
		Author:       "user_alice",
	})
	if err != nil {
		t.Fatal(err)
	}

	engine := NewEngine(Stores{
		Automations: mem.Automations,
		Checks:      mem.Checks,
	}, Options{})

	parsed, err := Parse([]byte(`
version: 1
automations:
  unit:
    on: [changeset.created, changeset.updated]
    required: true
    action:
      bash:
        runtime: go
        run: go test ./...
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	specBytes, err := json.Marshal(RunSpec{Name: "unit", Automation: parsed.Automations["unit"]})
	if err != nil {
		t.Fatalf("marshal spec: %v", err)
	}
	created, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "api/unit",
		Folder:       "/acme/api",
		Action:       ActionBash,
		EventID:      "evt_1",
		EventKind:    EventChangesetCreated,
		ChangesetID:  cs.Id,
		PatchsetID:   ps.Id,
		Status:       storage.AutomationRunQueued,
		Spec:         specBytes,
	}})
	if err != nil || len(created) != 1 {
		t.Fatalf("CreateAutomationRuns: %v (%d)", err, len(created))
	}
	run := created[0]

	// 1. Queued projection
	engine.EnsureProjectedChecks(ctx, run)
	runs, err := mem.Checks.ListCheckRuns(ctx, cs.Id, ps.Id)
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListCheckRuns(queued) = %v, err=%v", runs, err)
	}
	if runs[0].GetCheckName() != "api/unit" || runs[0].GetStatus() != "queued" || runs[0].GetAutomationRunId() != run.ID {
		t.Fatalf("projected queued check = %+v", runs[0])
	}

	// 2. Running projection on claim
	engine.MarkProjectedChecksRunning(ctx, run)
	runs, _ = mem.Checks.ListCheckRuns(ctx, cs.Id, ps.Id)
	if runs[0].GetStatus() != "running" {
		t.Fatalf("projected running check status = %q, want running", runs[0].GetStatus())
	}

	// 3. Passed settlement on succeed
	run.Status = storage.AutomationRunSucceeded
	engine.SettleBashChecks(ctx, run)
	runs, _ = mem.Checks.ListCheckRuns(ctx, cs.Id, ps.Id)
	if runs[0].GetStatus() != "passed" || runs[0].GetExitCode() != 0 {
		t.Fatalf("settled check = status=%q exit=%d, want passed/0", runs[0].GetStatus(), runs[0].GetExitCode())
	}
}

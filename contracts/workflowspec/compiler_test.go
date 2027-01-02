package workflowspec

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

type memTree struct {
	files map[string][]byte
	dirs  map[string][]string
}

func (m *memTree) ReadFile(_ context.Context, _, filePath string) ([]byte, error) {
	b, ok := m.files[filePath]
	if !ok {
		return nil, ErrNotFound
	}
	return b, nil
}

func (m *memTree) ListDir(_ context.Context, _, dirPath string) ([]string, error) {
	entries, ok := m.dirs[dirPath]
	if !ok {
		return nil, ErrNotFound
	}
	return entries, nil
}

func TestConfigV2ChecksSugarAndInheritance(t *testing.T) {
	cfgYAML := []byte(`
version: 2
defaults:
  runs_on: pool
  container:
    build:
      dockerfile: .gitslice/Dockerfile
      inputs: [go.mod, go.sum]
  caches:
    - key: "go-build-${{ hashFiles('go.sum') }}"
      restore_keys: ["go-build-"]
      paths: [/cache/go-build]
      share_with_untrusted_read: true
  env:
    GOFLAGS: "-mod=readonly"
    REMOVE_ME: "yes"
  timeout: 20m
  check:
    local_ci: trusted

services:
  postgres:
    image: postgres:16@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
    env:
      POSTGRES_PASSWORD: test
    ready: pg_isready -U postgres

checks:
  gofmt:
    paths: ["**/*.go"]
    env:
      REMOVE_ME: null
      EXTRA: "1"
    run: test -z "$(gofmt -l .)"
  e2e-postgres:
    paths: ["server/**"]
    services: [postgres]
    run: go test -tags=e2e ./server/...
`)

	defaults, services, wfs, probs, err := CompileConfig("acme", "/acme/backend", "/acme/backend/.gitslice/config.yaml", cfgYAML)
	if err != nil {
		t.Fatalf("CompileConfig error: %v", err)
	}
	if len(probs) != 0 {
		t.Fatalf("unexpected problems: %+v", probs)
	}
	if defaults == nil || defaults.LocalCI != LocalCITrusted {
		t.Fatalf("expected defaults.LocalCI=trusted, got %+v", defaults)
	}
	if services["postgres"].ImageDigest == "" {
		t.Fatalf("expected pinned postgres digest to be extracted")
	}

	gofmtWF := wfs["gofmt"]
	if gofmtWF.ID != "backend/gofmt" {
		t.Fatalf("expected canonical ID backend/gofmt, got %q", gofmtWF.ID)
	}
	if _, deleted := gofmtWF.Bash.Env["REMOVE_ME"]; deleted {
		t.Fatalf("expected REMOVE_ME deleted via null override, got %+v", gofmtWF.Bash.Env)
	}
	if gofmtWF.Bash.Env["GOFLAGS"] != "-mod=readonly" || gofmtWF.Bash.Env["EXTRA"] != "1" {
		t.Fatalf("unexpected merged env: %+v", gofmtWF.Bash.Env)
	}
	chk := gofmtWF.Checks["backend/gofmt"]
	if !chk.Required || chk.LocalCI != LocalCITrusted || chk.ProducerMode != ProducerWorkflow {
		t.Fatalf("unexpected compiled check: %+v", chk)
	}

	e2e := wfs["e2e-postgres"]
	if len(e2e.Bash.Container.ResolvedServices) != 1 || e2e.Bash.Container.ResolvedServices["postgres"].Image == "" {
		t.Fatalf("expected resolved postgres service on e2e-postgres, got %+v", e2e.Bash.Container)
	}
}

func TestMonorepoQualifiedCheckIDsNeverCollide(t *testing.T) {
	fID, err := QualifyID("acme", "/acme/frontend", "test")
	if err != nil {
		t.Fatal(err)
	}
	bID, err := QualifyID("acme", "/acme/backend", "test")
	if err != nil {
		t.Fatal(err)
	}
	rID, err := QualifyID("acme", "/acme", "test")
	if err != nil {
		t.Fatal(err)
	}
	if fID != "frontend/test" || bID != "backend/test" || rID != "test" {
		t.Fatalf("unexpected qualified IDs: %q, %q, %q", fID, bID, rID)
	}
}

func TestMultiStepPipelineIndependentStepChecks(t *testing.T) {
	wfYAML := []byte(`
version: 2
name: Full Stack CI
on:
  changeset:
    paths: [app/**, api/**]

checks:
  lint:
    required: true
    from: steps.lint
  security:
    required: true
    from: steps.security

steps:
  - id: lint
    runs_on: hosted
    bash:
      runtime: node
      checkout: folder
      run: pnpm lint
  - id: security
    runs_on: pool
    bash:
      container:
        image: aquasec/trivy:0.58
      checkout: folder
      run: trivy fs --exit-code 1 .
`)
	wf, err := CompileWorkflowFile("acme", "/acme/app", "/acme/app/.gitslice/workflows/ci-pipeline.yaml", "ci-pipeline", wfYAML, nil, nil)
	if err != nil {
		t.Fatalf("CompileWorkflowFile error: %v", err)
	}
	if wf.ExecutorKind != ExecutorSteps || len(wf.Steps) != 2 {
		t.Fatalf("expected 2 steps, got %+v", wf)
	}
	if wf.Checks["app/lint"].ProducerMode != ProducerStep || wf.Checks["app/lint"].ProducerStepID != "lint" {
		t.Fatalf("unexpected lint check: %+v", wf.Checks["app/lint"])
	}
	if wf.Checks["app/security"].ProducerMode != ProducerStep || wf.Checks["app/security"].ProducerStepID != "security" {
		t.Fatalf("unexpected security check: %+v", wf.Checks["app/security"])
	}
}

func TestDeployAndBYOAAgentWorkflows(t *testing.T) {
	deployYAML := []byte(`
version: 2
name: Deploy Server
on:
  push:
    paths: [cmd/server/**]
  manual:
    roles: [admin, writer]
    confirm: "Deploy server to production?"
concurrency:
  group: prod-server
  scope: account
  policy: collapse-queued
retry:
  max_attempts: 1
timeout: 15m
steps:
  - id: build
    runs_on: hosted
    bash:
      runtime: go
      checkout: folder
      run: go build ./cmd/server
  - id: deploy
    runs_on:
      self_hosted: [prod-vm]
      host_exec: true
    bash:
      checkout: none
      run: /opt/app/activate.sh
`)
	wf, err := CompileWorkflowFile("acme", "/acme/srv", "/acme/srv/.gitslice/workflows/deploy.yaml", "deploy", deployYAML, nil, nil)
	if err != nil {
		t.Fatalf("deploy workflow failed: %v", err)
	}
	if wf.Concurrency == nil || wf.Concurrency.Scope != "account" || wf.Concurrency.Policy != "collapse-queued" {
		t.Fatalf("unexpected concurrency: %+v", wf.Concurrency)
	}
	if !wf.Steps[1].RunsOn.HostExec || wf.Steps[1].RunsOn.TrustClass != TrustClassSelfHosted {
		t.Fatalf("unexpected deploy step runs_on: %+v", wf.Steps[1].RunsOn)
	}

	agentYAML := []byte(`
version: 2
name: Auto-Fix Issue
slice: acme/backend
on:
  issue.labeled:
    filter:
      labels: [auto-fix]
      actor_roles: [admin, writer]
  manual:
    roles: [admin, writer]
    require_human: true
inputs:
  issue_id:
    type: string
    required: true
    default: "${{ event.issue.id }}"
timeout: 30m
runs_on:
  self_hosted: [dev-box]
egress: http-gate
network: [api.anthropic.com, api.openai.com]
agent:
  sandbox: container
  image: ghcr.io/acme/dev-agent:v1
  harness: auto
  role: writer
  write_paths: ["src/**"]
  allowed_tools: [read_file, create_changeset]
  max_changesets: 3
  max_turns: 40
  prompt_file: .gitslice/prompts/auto-fix.md
`)
	awf, err := CompileWorkflowFile("acme", "/acme/ops", "/acme/ops/.gitslice/workflows/auto-fix.yaml", "auto-fix", agentYAML, nil, nil)
	if err != nil {
		t.Fatalf("agent workflow failed: %v", err)
	}
	if awf.ExecutorKind != ExecutorAgent || awf.Egress != EgressHTTPGate || len(awf.Agent.AllowedTools) != 2 {
		t.Fatalf("unexpected agent workflow: %+v", awf)
	}
}

func TestValidationRejections(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name: "rejects partial changeset.created-only required check (H6)",
			yaml: `
version: 2
on: [changeset.created]
check: true
runs_on: hosted
bash:
  run: echo hi
`,
			wantErr: "required checks must trigger on 'changeset'",
		},
		{
			name: "rejects push required check (H6)",
			yaml: `
version: 2
on: [push]
check: true
runs_on: hosted
bash:
  run: echo hi
`,
			wantErr: "pre-submit changeset trigger",
		},
		{
			name: "rejects direct workflow.completed self-cycle (H7)",
			yaml: `
version: 2
on:
  workflow.completed:
    workflows: [app/looper]
runs_on: hosted
bash:
  run: echo hi
`,
			wantErr: "direct self-cycle",
		},
		{
			name: "rejects side-effecting retry without allow_side_effects and idempotency (C5)",
			yaml: `
version: 2
on: [push]
retry:
  max_attempts: 2
  on: [network]
http:
  url: https://example.com/hook
`,
			wantErr: "allow_side_effects",
		},
		{
			name: "rejects step exceeding parent egress ceiling (H5)",
			yaml: `
version: 2
on: [push]
egress: offline
steps:
  - id: leak
    egress: direct
    runs_on: hosted
    bash:
      run: curl https://evil.example
`,
			wantErr: "exceeds parent ceiling",
		},
		{
			name: "rejects nested runs_on inside bash (H4)",
			yaml: `
version: 2
on: [push]
bash:
  runs_on: hosted
  run: echo bad
`,
			wantErr: "field runs_on not found",
		},
		{
			name: "rejects legacy action wrapper (H4)",
			yaml: `
version: 2
on: [push]
action:
  bash:
    run: echo bad
`,
			wantErr: "field action not found",
		},
		{
			name: "rejects hosted with container image (C4)",
			yaml: `
version: 2
on: [push]
runs_on: hosted
bash:
  container:
    image: golang:1.24
  run: go test ./...
`,
			wantErr: "cannot be used with runs_on: hosted",
		},
		{
			name: "rejects shorthand schedule without map config (H4)",
			yaml: `
version: 2
on: [schedule]
runs_on: hosted
bash:
  run: echo hi
`,
			wantErr: "requires structured map configuration",
		},
		{
			name: "rejects cache on reveal run without allow_with_reveal (H18)",
			yaml: `
version: 2
on: [push]
secrets: [API_KEY]
reveal: [API_KEY]
runs_on: hosted
bash:
  caches:
    - key: k1
      paths: [/tmp/cache]
  run: echo hi
`,
			wantErr: "allow_with_reveal",
		},
		{
			name: "rejects reuse_on_rebase without dependency_paths (C6)",
			yaml: `
version: 2
on: [changeset]
checks:
  test:
    required: true
    base_sensitive: false
    reuse_on_rebase: true
runs_on: hosted
bash:
  run: echo hi
`,
			wantErr: "dependency_paths",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CompileWorkflowFile("acme", "/acme/app", "/acme/app/.gitslice/workflows/looper.yaml", "looper", []byte(tc.yaml), nil, nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestLoadFolderRejectsLegacyAutomationsDirAndDoesNotAutoWireDockerfile(t *testing.T) {
	tree := &memTree{
		files: map[string][]byte{
			"/acme/app/.gitslice/config.yaml": []byte(`
version: 2
defaults:
  runs_on: pool
  container:
    image: golang:1.24
checks:
  unit:
    run: go test ./...
`),
			"/acme/app/.gitslice/Dockerfile": []byte("FROM golang:1.24\n"),
			"/acme/app/.gitslice/workflows/deploy.yaml": []byte(`
version: 2
on: [manual]
runs_on: hosted
bash:
  runtime: base
  run: echo deploy
`),
		},
		dirs: map[string][]string{
			"/acme/app/.gitslice/automations": {"/acme/app/.gitslice/automations/old.yaml"},
			"/acme/app/.gitslice/workflows":   {"/acme/app/.gitslice/workflows/deploy.yaml"},
		},
	}

	cf, err := LoadFolder(context.Background(), tree, "tree_1", "acme", "/acme/app", ErrNotFound)
	if err != nil {
		t.Fatalf("LoadFolder error: %v", err)
	}
	if len(cf.Problems) != 1 || cf.Problems[0].Code != "legacy_automations_dir" {
		t.Fatalf("expected legacy_automations_dir problem, got %+v", cf.Problems)
	}
	// deploy.yaml does NOT have inherit_defaults: true, so it must NOT inherit defaults container or Dockerfile!
	deploy := cf.Workflows["deploy"]
	if deploy.RunsOn.TrustClass != TrustClassHosted || deploy.Bash.Container != nil {
		t.Fatalf("deploy workflow must not implicitly inherit defaults or Dockerfile: %+v", deploy)
	}
	// unit check uses defaults.container.image and NOT implicit Dockerfile auto-wiring.
	unit := cf.Workflows["unit"]
	if unit.Bash.Container.Build != nil || unit.Bash.Container.Image != "golang:1.24" {
		t.Fatalf("unit check should use explicit defaults.container.image without implicit Dockerfile: %+v", unit.Bash.Container)
	}
}

type fakeTemplateLoader struct {
	sources map[string]*ResolvedTemplateSource
	denied  map[string]error
}

func (f *fakeTemplateLoader) LoadAndAuthorize(_ context.Context, callerAccount, _ string, ref UsesRef) (*ResolvedTemplateSource, error) {
	key := ref.Account + "/" + ref.ID
	if err := f.denied[key]; err != nil {
		return nil, err
	}
	src, ok := f.sources[key]
	if !ok {
		return nil, fmt.Errorf("template %s not found for caller %s", key, callerAccount)
	}
	return src, nil
}

func TestTransitiveTemplatesAndCeilingsAndAuthz(t *testing.T) {
	loader := &fakeTemplateLoader{
		sources: map[string]*ResolvedTemplateSource{
			"acme/templates/outer": {
				CommitID: "sha256:aaaaaaaaaaaaaaaa",
				TreeID:   "tree_outer",
				FilePath: "/acme/templates/outer.yaml",
				YAMLBytes: []byte(`
version: 2
kind: template
secrets: [CLOUD_KEY]
egress: http-gate
network: [api.example.com]
timeout: 10m
uses: //gitslice/templates/inner@sha256:bbbbbbbbbbbbbbbb
`),
			},
			"gitslice/templates/inner": {
				CommitID: "sha256:bbbbbbbbbbbbbbbb",
				TreeID:   "tree_inner",
				FilePath: "/gitslice/templates/inner.yaml",
				YAMLBytes: []byte(`
version: 2
kind: template
secrets: [CLOUD_KEY]
egress: http-gate
network: [api.example.com]
timeout: 5m
runs_on: hosted
bash:
  runtime: cloud
  script: deploy.sh
`),
				ScriptBytes: map[string][]byte{"deploy.sh": []byte("#!/bin/sh\necho ok\n")},
			},
			"acme/templates/cycle-a": {
				CommitID:  "sha256:1111111111111111",
				YAMLBytes: []byte("version: 2\nkind: template\nuses: //acme/templates/cycle-b\n"),
			},
			"acme/templates/cycle-b": {
				CommitID:  "sha256:2222222222222222",
				YAMLBytes: []byte("version: 2\nkind: template\nuses: //acme/templates/cycle-a\n"),
			},
		},
		denied: map[string]error{
			"privateorg/templates/secret": fmt.Errorf("permission denied: private cross-account template"),
		},
	}

	caller := CompiledWorkflow{
		Account:        "acme",
		Folder:         "/acme/srv",
		TimeoutMS:      20 * 60 * 1000,
		Secrets:        []string{"PROD_KEY"},
		SecretBindings: map[string]string{"CLOUD_KEY": "PROD_KEY"},
		Egress:         EgressHTTPGate,
		Network:        []string{"api.example.com"},
	}

	ref, err := ParseUsesRef("//acme/templates/outer")
	if err != nil {
		t.Fatal(err)
	}
	chain, err := ResolveTemplateChain(context.Background(), loader, caller, UsesSpec{Ref: ref})
	if err != nil {
		t.Fatalf("ResolveTemplateChain failed: %v", err)
	}
	if len(chain.Pins) != 2 || chain.EffectiveTimeout != 5*60*1000 || len(chain.Pins[1].ScriptHashes) != 1 {
		t.Fatalf("unexpected resolved chain: %+v", chain)
	}

	// Cycle detection (H8).
	cycRef, _ := ParseUsesRef("//acme/templates/cycle-a")
	if _, err := ResolveTemplateChain(context.Background(), loader, caller, UsesSpec{Ref: cycRef}); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected cycle error, got %v", err)
	}

	// Private cross-account template authz denial (H8).
	privRef, _ := ParseUsesRef("//privateorg/templates/secret@sha256:cccccccccccccccc")
	if _, err := ResolveTemplateChain(context.Background(), loader, caller, UsesSpec{Ref: privRef}); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("expected private template denial, got %v", err)
	}

	// Unpinned cross-account rejection (H8).
	unpinnedRef, _ := ParseUsesRef("//gitslice/templates/inner")
	if _, err := ResolveTemplateChain(context.Background(), loader, caller, UsesSpec{Ref: unpinnedRef}); err == nil || !strings.Contains(err.Error(), "must be pinned") {
		t.Fatalf("expected unpinned cross-account error, got %v", err)
	}
}

func TestDigestsAndEvidenceFingerprint(t *testing.T) {
	a1 := ComputeAuthorityDigest(AuthorityDigestInput{
		RevisionDigest:     "sha256:rev1",
		TargetSliceID:      "slice_1",
		TargetSliceVersion: 2,
		CheckoutScopeHash:  "sha256:scope",
		Secrets:            []string{"S1"},
		Egress:             EgressOffline,
	})
	a2 := ComputeAuthorityDigest(AuthorityDigestInput{
		RevisionDigest:     "sha256:rev1",
		TargetSliceID:      "slice_1",
		TargetSliceVersion: 2,
		CheckoutScopeHash:  "sha256:scope",
		Secrets:            []string{"S1", "S2"},
		Egress:             EgressOffline,
	})
	if a1 == a2 {
		t.Fatalf("authority digest must change when secrets change")
	}

	// Floating service tag without resolved digest disables carryover fingerprint (C6).
	if _, ok := ComputeEvidenceFingerprint(EvidenceFingerprintInput{
		ResultTreeID:           "tree_1",
		ProducerRevisionDigest: "sha256:rev1",
		ContainerSpecDigest:    "sha256:ctr1",
		ServiceImageDigests:    map[string]string{"postgres": ""},
	}); ok {
		t.Fatalf("expected empty service image digest to disable carryover fingerprint")
	}

	fp1, ok := ComputeEvidenceFingerprint(EvidenceFingerprintInput{
		ResultTreeID:           "tree_1",
		BaseCommitID:           "base_1",
		ProducerRevisionDigest: "sha256:rev1",
		ContainerSpecDigest:    "sha256:ctr1",
		ServiceImageDigests:    map[string]string{"postgres": "sha256:pg1"},
		RunnerTrustClass:       TrustClassPool,
	})
	if !ok || !strings.HasPrefix(fp1, "sha256:") {
		t.Fatalf("expected valid evidence fingerprint, got %q (%v)", fp1, ok)
	}
}

func TestComputeRevisionDigestTemplatePinStability(t *testing.T) {
	base := CompiledWorkflow{
		Account:              "gitslice",
		Folder:               "/gitslice/src",
		ID:                   "src/github-ci",
		LocalName:            "github-ci",
		ExecutorKind:         ExecutorWorker,
		Worker:               &WorkerSpec{Entry: "index.js"},
		TemplateSourceFolder: "/gitslice/templates",
		TemplateTreeID:       "tree_commit_1",
		TemplatePins: []TemplatePin{{
			Ref:          "//gitslice/templates/github-actions-ci",
			Account:      "gitslice",
			Folder:       "/gitslice/templates",
			File:         "/gitslice/templates/github-actions-ci.yaml",
			CommitID:     "commit_1",
			TreeID:       "tree_commit_1",
			ContentHash:  "sha256:tpl_yaml_v1",
			ScriptHashes: []string{"index.js=sha256:script_v1"},
		}},
	}
	d1 := ComputeRevisionDigest(&base)

	// Unrelated main commit changes CommitID / TreeID / TemplateTreeID while
	// template YAML ContentHash and ScriptHashes stay identical -> digest MUST match.
	unrelatedCommit := base
	unrelatedCommit.TemplateTreeID = "tree_commit_2"
	unrelatedCommit.TemplatePins = []TemplatePin{{
		Ref:          "//gitslice/templates/github-actions-ci",
		Account:      "gitslice",
		Folder:       "/gitslice/templates",
		File:         "/gitslice/templates/github-actions-ci.yaml",
		CommitID:     "commit_2",
		TreeID:       "tree_commit_2",
		ContentHash:  "sha256:tpl_yaml_v1",
		ScriptHashes: []string{"index.js=sha256:script_v1"},
	}}
	if d2 := ComputeRevisionDigest(&unrelatedCommit); d2 != d1 {
		t.Fatalf("unrelated commit churned revision digest: got %s, want %s", d2, d1)
	}

	// Changing template script hash or YAML content hash MUST invalidate the digest.
	scriptChanged := unrelatedCommit
	scriptChanged.TemplatePins = []TemplatePin{{
		Ref:          "//gitslice/templates/github-actions-ci",
		Account:      "gitslice",
		Folder:       "/gitslice/templates",
		File:         "/gitslice/templates/github-actions-ci.yaml",
		CommitID:     "commit_3",
		TreeID:       "tree_commit_3",
		ContentHash:  "sha256:tpl_yaml_v1",
		ScriptHashes: []string{"index.js=sha256:script_v2"},
	}}
	if d3 := ComputeRevisionDigest(&scriptChanged); d3 == d1 {
		t.Fatalf("template script change must change revision digest, stayed %s", d3)
	}
}

func TestBasicVersion1ConfigBackwardCompatibility(t *testing.T) {
	tree := &memTree{
		files: map[string][]byte{
			"/o8pen/awyesapps/.gitslice/config.yaml":  []byte("version: 1\nmerge:\n  merge_on_submit: true\n"),
			"/o8pen/governed/.gitslice/config.yaml":   []byte("version: 1\nowners:\n  - paths: ['**']\n    owners: ['alice']\n    require: 1\nmerge:\n  merge_on_submit: true\n"),
			"/o8pen/legacyci/.gitslice/config.yaml":   []byte("version: 1\nchecks:\n  unit:\n    run: go test ./...\n"),
			"/o8pen/legacyauto/.gitslice/config.yaml": []byte("version: 1\nautomations:\n  ci:\n    on: [push]\n"),
		},
	}

	// Basic version: 1 merge_on_submit boilerplate must compile cleanly with zero problems.
	cf, err := LoadFolder(context.Background(), tree, "tree_1", "o8pen", "/o8pen/awyesapps", ErrNotFound)
	if err != nil {
		t.Fatalf("LoadFolder(awyesapps): %v", err)
	}
	if len(cf.Problems) != 0 || len(cf.Workflows) != 0 {
		t.Fatalf("expected 0 problems and 0 workflows for basic v1 config, got problems=%+v workflows=%d", cf.Problems, len(cf.Workflows))
	}

	// Basic version: 1 with owners + merge compiles cleanly with zero problems.
	cfGov, err := LoadFolder(context.Background(), tree, "tree_1", "o8pen", "/o8pen/governed", ErrNotFound)
	if err != nil {
		t.Fatalf("LoadFolder(governed): %v", err)
	}
	if len(cfGov.Problems) != 0 || len(cfGov.Workflows) != 0 {
		t.Fatalf("expected 0 problems for governed v1 config, got problems=%+v workflows=%d", cfGov.Problems, len(cfGov.Workflows))
	}

	// Legacy version: 1 with non-empty checks still reports a migration problem.
	cfCI, err := LoadFolder(context.Background(), tree, "tree_1", "o8pen", "/o8pen/legacyci", ErrNotFound)
	if err != nil {
		t.Fatalf("LoadFolder(legacyci): %v", err)
	}
	if len(cfCI.Problems) != 1 || !strings.Contains(cfCI.Problems[0].Message, "version: 2") {
		t.Fatalf("expected migration problem for v1 checks, got %+v", cfCI.Problems)
	}

	// Legacy version: 1 with automations still reports a migration problem.
	cfAuto, err := LoadFolder(context.Background(), tree, "tree_1", "o8pen", "/o8pen/legacyauto", ErrNotFound)
	if err != nil {
		t.Fatalf("LoadFolder(legacyauto): %v", err)
	}
	if len(cfAuto.Problems) != 1 || !strings.Contains(cfAuto.Problems[0].Message, "automations") {
		t.Fatalf("expected migration problem for v1 automations, got %+v", cfAuto.Problems)
	}
}

func TestChangesetReviewCommentEscalatedTriggers(t *testing.T) {
	wfYAML := []byte(`
version: 2
name: Neon Fixer
on:
  changeset.reviewed:
    filter:
      verdicts: [changes_requested]
      severities: [p0, p1]
  changeset.commented:
    filter:
      mentioned: ["neon-fixer"]
  changeset.escalated: {}
runs_on:
  self_hosted: [runner-1]
agent:
  harness: claude
  model: neon-2.5-pro
  prompt: Fix P0/P1 findings
`)
	wf, err := CompileWorkflowFile("acme", "/acme/app", "/acme/app/.gitslice/workflows/neon-fixer.yaml", "neon-fixer", wfYAML, nil, nil)
	if err != nil {
		t.Fatalf("CompileWorkflowFile error: %v", err)
	}
	findTrigger := func(w CompiledWorkflow, event string) *TriggerSpec {
		for i := range w.Triggers {
			if w.Triggers[i].Event == event {
				return &w.Triggers[i]
			}
		}
		return nil
	}
	rev := findTrigger(wf, "changeset.reviewed")
	com := findTrigger(wf, "changeset.commented")
	esc := findTrigger(wf, "changeset.escalated")
	if rev == nil || com == nil || esc == nil {
		t.Fatalf("expected all three triggers populated, got %+v", wf.Triggers)
	}
	if rev.Filter == nil || rev.Filter.ExcludeSelf == nil || !*rev.Filter.ExcludeSelf {
		t.Fatalf("expected ExcludeSelf default true on changeset.reviewed, got %+v", rev.Filter)
	}
	if com.Filter == nil || com.Filter.ExcludeSelf == nil || !*com.Filter.ExcludeSelf {
		t.Fatalf("expected ExcludeSelf default true on changeset.commented, got %+v", com.Filter)
	}
	if len(rev.Filter.Verdicts) != 1 || rev.Filter.Verdicts[0] != "changes_requested" {
		t.Fatalf("unexpected verdicts: %+v", rev.Filter.Verdicts)
	}
	if len(rev.Filter.Severities) != 2 {
		t.Fatalf("unexpected severities: %+v", rev.Filter.Severities)
	}
	if len(com.Filter.Mentioned) != 1 || com.Filter.Mentioned[0] != "neon-fixer" {
		t.Fatalf("unexpected mentioned: %+v", com.Filter.Mentioned)
	}

	// Explicit exclude_self: false must be respected.
	wfAllowSelfYAML := []byte(`
version: 2
name: Self Watcher
on:
  changeset.reviewed:
    filter:
      verdicts: [approved]
      exclude_self: false
runs_on:
  self_hosted: [runner-1]
agent:
  harness: codex
  model: gpt-5.4
  prompt: Observe approval
`)
	wfAllowSelf, err := CompileWorkflowFile("acme", "/acme/app", "/acme/app/.gitslice/workflows/self-watcher.yaml", "self-watcher", wfAllowSelfYAML, nil, nil)
	if err != nil {
		t.Fatalf("CompileWorkflowFile(allowSelf) error: %v", err)
	}
	revAllow := findTrigger(wfAllowSelf, "changeset.reviewed")
	if revAllow == nil || revAllow.Filter == nil || revAllow.Filter.ExcludeSelf == nil || *revAllow.Filter.ExcludeSelf {
		t.Fatalf("expected explicit exclude_self: false to persist, got %+v", revAllow)
	}

	// Invalid verdict or severity must be rejected.
	badVerdictYAML := []byte(`
version: 2
name: Bad Verdict
on:
  changeset.reviewed:
    filter:
      verdicts: [lgtm]
runs_on:
  self_hosted: [runner-1]
agent:
  harness: codex
  prompt: bad
`)
	if _, err := CompileWorkflowFile("acme", "/acme/app", "/acme/app/.gitslice/workflows/bad.yaml", "bad", badVerdictYAML, nil, nil); err == nil {
		t.Fatal("expected invalid verdict to fail compilation")
	}

	badSeverityYAML := []byte(`
version: 2
name: Bad Severity
on:
  changeset.commented:
    filter:
      severities: [blocker]
runs_on:
  self_hosted: [runner-1]
agent:
  harness: codex
  prompt: bad
`)
	if _, err := CompileWorkflowFile("acme", "/acme/app", "/acme/app/.gitslice/workflows/bad2.yaml", "bad2", badSeverityYAML, nil, nil); err == nil {
		t.Fatal("expected invalid severity to fail compilation")
	}
}

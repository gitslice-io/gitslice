package configvalidate

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	configv1 "gitslice.io/gitslice/proto/config/v1"
	configv2 "gitslice.io/gitslice/proto/config/v2"
)

func TestKindHelpers(t *testing.T) {
	wantNames := []string{"config.yaml", "workflows/<name>.yaml", "slices/<slice>.yaml"}
	if got := SupportedConfigNames(); !reflect.DeepEqual(got, wantNames) {
		t.Fatalf("SupportedConfigNames() = %v, want %v", got, wantNames)
	}

	pathCases := []struct {
		path string
		kind configv2.ConfigKind
		ok   bool
	}{
		{".gitslice/config.yaml", configv2.ConfigKind_CONFIG_KIND_CONFIG, true},
		{"/acme/app/.gitslice/config.yaml", configv2.ConfigKind_CONFIG_KIND_CONFIG, true},
		{".gitslice/workflows/ci.yaml", configv2.ConfigKind_CONFIG_KIND_WORKFLOW, true},
		{"/acme/app/.gitslice/workflows/deploy.yml", configv2.ConfigKind_CONFIG_KIND_WORKFLOW, true},
		{"/acme/.gitslice/slices/app.yaml", configv2.ConfigKind_CONFIG_KIND_SLICE, true},
		// Retired legacy v1 paths must NOT match KindFromPath.
		{".gitslice/automations/ci.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{"/acme/app/.gitslice/automations/deploy.yml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{".gitslice/automations.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{"/.gitslice/automations.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{"./.gitslice/checks.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{"/acme/app/.gitslice/agent.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{"/acme/app/.gitslice/cache.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{"/acme/app/.gitslice/hooks.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{"/acme/app/.gitslice/owners.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{`web\.gitslice\merge.yaml`, configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{"workflows.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{"docs/config.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{".gitslice/nested/config.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{".gitslice/workflows/sub/ci.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{".gitslice/unknown.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{"", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
	}
	for _, tc := range pathCases {
		got, ok := KindFromPath(tc.path)
		if ok != tc.ok || got != tc.kind {
			t.Errorf("KindFromPath(%q) = (%v, %v), want (%v, %v)", tc.path, got, ok, tc.kind, tc.ok)
		}
	}

	kindNames := map[configv2.ConfigKind]string{
		configv2.ConfigKind_CONFIG_KIND_CONFIG:      "config",
		configv2.ConfigKind_CONFIG_KIND_WORKFLOW:    "workflow",
		configv2.ConfigKind_CONFIG_KIND_TEMPLATE:    "template",
		configv2.ConfigKind_CONFIG_KIND_SLICE:       "slice",
		configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED: "unknown",
	}
	for k, want := range kindNames {
		if got := KindName(k); got != want {
			t.Errorf("KindName(%v) = %q, want %q", k, got, want)
		}
	}
}

func TestValidateWorkflowsAllExecutionKindsAndProtoRoundTrip(t *testing.T) {
	files := []*configv2.ConfigFileInput{
		{
			Path: "/acme/app/.gitslice/workflows/notify.yaml",
			Content: []byte(`version: 2
on: [push]
secrets: [WEBHOOK_SECRET, SIGN_KEY]
concurrency:
  group: hooks
  scope: workflow
  policy: serial
timeout: 10m
http:
  url: https://hooks.example.com/events
  headers:
    X-Custom: "1"
  sign: SIGN_KEY
  wait_for_callback: true
`),
		},
		{
			Path: "/acme/app/.gitslice/workflows/worker-job.yaml",
			Content: []byte(`version: 2
on: [push]
secrets: [API_KEY]
reveal: [API_KEY, RUN_TOKEN]
network: [api.example.com]
egress: http-gate
retry:
  max_attempts: 2
  on: [network]
  idempotency: key
  allow_side_effects: true
runs_on: hosted
worker:
  entry: ops/worker.mjs
`),
		},
		{
			Path: "/acme/app/.gitslice/workflows/bash-job.yaml",
			Content: []byte(`version: 2
on:
  manual:
    roles: [admin, writer]
    require_human: true
    confirm: "Deploy now?"
inputs:
  env:
    type: choice
    description: Target environment
    required: true
    default: staging
    options: [staging, prod]
  tag:
    type: string
    pattern: "^v[0-9]+$"
secrets: [CLOUD_TOKEN]
network: [api.example.com]
egress: http-gate
timeout: 12m
runs_on: hosted
bash:
  runtime: go
  size: standard-2
  checkout: folder
  include: [shared/lib]
  working_dir: cmd/app
  env:
    GO_ENV: prod
  caches:
    - key: "go-${{ hashFiles('go.sum') }}"
      restore_keys: ["go-"]
      paths: [/go/pkg/mod]
  run: go test ./...
`),
		},
		{
			Path: "/acme/app/.gitslice/workflows/uses-job.yaml",
			Content: []byte(`version: 2
on: [push]
secrets:
  DEPLOY_TOKEN: PROD_DEPLOY_TOKEN
uses: //acme/shared/deploy@v1
with:
  target: prod
`),
		},
		{
			Path: "/acme/app/.gitslice/workflows/pipeline-job.yaml",
			Content: []byte(`version: 2
on: [changeset, manual]
checks:
  build:
    required: true
    from: steps.build
secrets: [BUILD_TOKEN]
reveal: [BUILD_TOKEN]
network: [proxy.golang.org]
egress: http-gate
steps:
  - id: build
    name: Build binary
    if: success
    timeout: 8m
    secrets: [BUILD_TOKEN]
    reveal: [BUILD_TOKEN]
    network: [proxy.golang.org]
    egress: http-gate
    runs_on: hosted
    bash:
      runtime: go
      size: standard-1
      checkout: folder
      run: go build ./...
  - id: agent-rollout
    if: always
    runs_on:
      self_hosted: [prod-vm]
      host_exec: true
    bash:
      checkout: none
      run: echo rollout
`),
		},
	}

	resp := ValidateFiles(files, Options{IncludeParsed: true})
	if !resp.GetValid() || resp.GetErrorCount() != 0 {
		t.Fatalf("expected all workflows valid, got issues: %+v", resp.GetIssues())
	}
	if resp.GetSchemaVersion() != SchemaVersion {
		t.Fatalf("schema_version = %q, want %q", resp.GetSchemaVersion(), SchemaVersion)
	}

	byPath := map[string]*configv2.WorkflowFile{}
	for _, fr := range resp.GetFiles() {
		if fr.GetKind() != configv2.ConfigKind_CONFIG_KIND_WORKFLOW || fr.GetWorkflow() == nil {
			t.Fatalf("expected parsed WorkflowFile for %s, got %+v", fr.GetPath(), fr)
		}
		byPath[fr.GetPath()] = fr.GetWorkflow()
	}

	bashWF := byPath["/acme/app/.gitslice/workflows/bash-job.yaml"]
	if bashWF.GetOn().GetManual() == nil || !bashWF.GetOn().GetManual().GetRequireHuman() {
		t.Fatalf("bash-job manual trigger missing: %+v", bashWF.GetOn())
	}
	if inp := bashWF.GetInputs()["env"]; inp == nil || !inp.GetHasDefault() || inp.GetDefaultValue() != "staging" || !reflect.DeepEqual(inp.GetOptions(), []string{"staging", "prod"}) {
		t.Fatalf("bash-job input env = %+v", inp)
	}
	if bashWF.GetTimeoutMs() != (12 * time.Minute).Milliseconds() {
		t.Fatalf("bash-job timeout_ms = %d", bashWF.GetTimeoutMs())
	}
	if bash := bashWF.GetExecution().GetBash(); bash == nil || bash.GetRuntime() != "go" || len(bash.GetCaches()) != 1 || bash.GetWorkingDir() != "cmd/app" {
		t.Fatalf("bash-job bash = %+v", bash)
	}

	usesWF := byPath["/acme/app/.gitslice/workflows/uses-job.yaml"]
	if usesWF.GetSecretBindings()["DEPLOY_TOKEN"] != "PROD_DEPLOY_TOKEN" {
		t.Fatalf("uses-job secret bindings = %+v", usesWF.GetSecretBindings())
	}
	if uses := usesWF.GetExecution().GetUses(); uses == nil || uses.GetRef() != "//acme/shared/deploy@v1" || uses.GetWith()["target"] != "prod" {
		t.Fatalf("uses-job uses = %+v", uses)
	}

	notifyWF := byPath["/acme/app/.gitslice/workflows/notify.yaml"]
	if h := notifyWF.GetExecution().GetHttp(); h == nil || !h.GetWaitForCallback() || h.GetSign() != "SIGN_KEY" {
		t.Fatalf("notify http = %+v", h)
	}

	pipeWF := byPath["/acme/app/.gitslice/workflows/pipeline-job.yaml"]
	if len(pipeWF.GetSteps()) != 2 {
		t.Fatalf("pipeline-job steps = %+v", pipeWF.GetSteps())
	}
	if chk := pipeWF.GetChecks()["build"]; chk == nil || chk.GetFrom() != "steps.build" || !chk.GetRequired() {
		t.Fatalf("pipeline-job checks.build = %+v", chk)
	}
	if s1 := pipeWF.GetSteps()[1]; s1.GetCondition() != "always" || !s1.GetRunsOn().GetSelfHosted().GetHostExec() {
		t.Fatalf("pipeline-job step 1 = %+v", s1)
	}

	assertProtoRoundTrip(t, resp)
}

func TestValidateConfigDefaultsServicesAndChecksProtoRoundTrip(t *testing.T) {
	src := []byte(`version: 2
defaults:
  runs_on: pool
  timeout: 15m
  container:
    memory: 4g
    cpus: "2"
    build:
      context: .
      dockerfile: ci/Dockerfile
      inputs: [go.mod, go.sum]
      timeout: 20m
    setup: ["echo setup"]
  caches:
    - key: "go-build"
      paths: [/cache/go-build]
      share_with_untrusted_read: true
  env:
    CGO_ENABLED: "0"
  check:
    local_ci: trusted
services:
  postgres:
    image: postgres:16
    env:
      POSTGRES_HOST_AUTH_METHOD: trust
    ready: pg_isready -U postgres
    ready_timeout: 45s
    memory: 1g
checks:
  unit:
    description: Run unit tests
    paths: ["**/*.go"]
    timeout: 10m
    include: ["shared/**"]
    working_dir: pkg
    env:
      RACE: "1"
    run: go test ./...
  e2e:
    description: Run Postgres e2e
    required: false
    container:
      image: golang:1.24
    services: [postgres]
    run: go test ./tests/...
`)

	res := ValidateFile(".gitslice/config.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, src, Options{IncludeParsed: true})
	if !res.GetValid() {
		t.Fatalf("expected valid config.yaml, got issues: %+v", res.GetIssues())
	}
	if !reflect.DeepEqual(res.GetEntries(), []string{"check:e2e", "check:unit"}) || res.GetEntryCount() != 2 {
		t.Fatalf("entries = %v (count=%d)", res.GetEntries(), res.GetEntryCount())
	}
	pb := res.GetConfig()
	if pb == nil || pb.GetVersion() != 2 {
		t.Fatalf("expected parsed v2 ConfigFile proto, got %+v", pb)
	}
	if pb.GetDefaults().GetContainer().GetBuild().GetDockerfile() != "ci/Dockerfile" || pb.GetDefaults().GetContainer().GetBuild().GetTimeoutMs() != (20*time.Minute).Milliseconds() {
		t.Fatalf("defaults.container.build = %+v", pb.GetDefaults().GetContainer().GetBuild())
	}
	if svc := pb.GetServices()["postgres"]; svc == nil || svc.GetReadyTimeoutMs() != (45*time.Second).Milliseconds() || svc.GetMemory() != "1g" {
		t.Fatalf("services[postgres] = %+v", svc)
	}
	if unit := pb.GetChecks()["unit"]; unit == nil || unit.GetEnv()["CGO_ENABLED"] != "0" || unit.GetEnv()["RACE"] != "1" || !unit.GetRequired() || unit.GetLocalCi() != "trusted" {
		t.Fatalf("checks[unit] = %+v", unit)
	}
	if e2e := pb.GetChecks()["e2e"]; e2e == nil || e2e.GetContainer().GetImage() != "golang:1.24" || e2e.GetContainer().GetBuild() != nil || e2e.GetRequired() {
		t.Fatalf("checks[e2e] = %+v", e2e)
	}

	assertProtoRoundTrip(t, pb)
}

func TestValidateOwnersValidAndProtoRoundTrip(t *testing.T) {
	src := []byte(`version: 2
owners:
  - paths: ["api/**", "proto/**"]
    owners: ["@acme/api-team", "Alice"]
    require: 2
    require_human: 1
  - paths: ["**"]
    owners: ["bob"]
`)

	res := ValidateFile("/acme/app/.gitslice/config.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, src, Options{IncludeParsed: true})
	if !res.GetValid() {
		t.Fatalf("expected valid config.yaml owners section, got issues: %+v", res.GetIssues())
	}
	if res.GetEntryCount() != 2 || !reflect.DeepEqual(res.GetEntries(), []string{"owners:api/**, proto/**", "owners:**"}) {
		t.Fatalf("entries = %v (count=%d)", res.GetEntries(), res.GetEntryCount())
	}
	cfg := res.GetConfig()
	if cfg == nil || cfg.GetVersion() != 2 || cfg.GetDir() != "/acme/app" || cfg.GetOwners() == nil || len(cfg.GetOwners().GetRules()) != 2 {
		t.Fatalf("owners proto = %+v", cfg)
	}
	if r0 := cfg.GetOwners().GetRules()[0]; r0.GetRequire() != 2 || r0.GetRequireHuman() != 1 || !reflect.DeepEqual(r0.GetOwners(), []string{"@acme/api-team", "alice"}) {
		t.Fatalf("owners[0] = %+v", r0)
	}
	if r1 := cfg.GetOwners().GetRules()[1]; r1.GetRequire() != 1 || r1.GetRequireHuman() != 0 {
		t.Fatalf("owners[1] = %+v", r1)
	}

	assertProtoRoundTrip(t, cfg)
}

func TestValidateMergeValidAndProtoRoundTrip(t *testing.T) {
	src := []byte(`version: 2
merge:
  rules:
    - paths: ["go.sum", "**/go.sum"]
      merge: union
    - paths: ["**/*.pb.go"]
      merge: newest
    - paths: ["local.lock"]
      merge: ours
    - paths: ["pnpm-lock.yaml"]
      merge: recheck
      recheck: ["lockfile-check"]
      recheck_on_base_change: true
    - paths: ["package-lock.json"]
      merge: regenerate:regen-npm
      command: "npm install --package-lock-only"
    - paths: ["src/smart/**"]
      merge: ast
      recheck: ["web-typecheck"]
      recheck_on_base_change: true
    - paths: ["src/strict/**"]
      merge: line
      recheck: ["web-unit"]
    - paths: ["migrations/**"]
      merge: fail
    - paths: [".agent/status.json"]
      merge: lww
`)

	res := ValidateFile("web/.gitslice/config.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, src, Options{IncludeParsed: true})
	if !res.GetValid() {
		t.Fatalf("expected valid config.yaml merge section, got issues: %+v", res.GetIssues())
	}
	if res.GetEntryCount() != 9 {
		t.Fatalf("entry_count = %d, want 9", res.GetEntryCount())
	}
	cfg := res.GetConfig()
	if cfg == nil || cfg.GetVersion() != 2 || cfg.GetDir() != "/web" || cfg.GetMerge() == nil || len(cfg.GetMerge().GetRules()) != 9 {
		t.Fatalf("merge proto = %+v", cfg)
	}
	pb := cfg.GetMerge()
	wantStrategies := []configv1.MergeStrategy{
		configv1.MergeStrategy_MERGE_STRATEGY_UNION,
		configv1.MergeStrategy_MERGE_STRATEGY_NEWEST,
		configv1.MergeStrategy_MERGE_STRATEGY_OURS,
		configv1.MergeStrategy_MERGE_STRATEGY_RECHECK,
		configv1.MergeStrategy_MERGE_STRATEGY_REGENERATE,
		configv1.MergeStrategy_MERGE_STRATEGY_AST,
		configv1.MergeStrategy_MERGE_STRATEGY_LINE,
		configv1.MergeStrategy_MERGE_STRATEGY_FAIL,
		configv1.MergeStrategy_MERGE_STRATEGY_LWW,
	}
	for i, want := range wantStrategies {
		if got := pb.GetRules()[i].GetMerge(); got != want {
			t.Errorf("rules[%d].merge = %v, want %v", i, got, want)
		}
	}

	assertProtoRoundTrip(t, cfg)
}

func TestValidateErrorClassificationAndLineExtraction(t *testing.T) {
	cases := []struct {
		name     string
		path     string
		content  string
		wantCode string
		wantLine int32
	}{
		{
			name:     "config top-level unknown field",
			path:     ".gitslice/config.yaml",
			content:  "version: 2\nfuture_top: true\nchecks: {}\n",
			wantCode: CodeUnknownField,
			wantLine: 2,
		},
		{
			name:     "config retired automations section",
			path:     ".gitslice/config.yaml",
			content:  "version: 2\nautomations: {}\n",
			wantCode: CodeUnknownField,
			wantLine: 2,
		},
		{
			name:     "config syntax error",
			path:     ".gitslice/config.yaml",
			content:  "version: 2\nchecks: [\n",
			wantCode: CodeSyntaxError,
			wantLine: 2,
		},
		{
			name:     "config legacy version 1 with automations rejected",
			path:     ".gitslice/config.yaml",
			content:  "version: 1\nautomations:\n  ci: {}\n",
			wantCode: CodeSchemaError,
			wantLine: 0,
		},
		{
			name:     "config legacy version 1 with checks rejected",
			path:     ".gitslice/config.yaml",
			content:  "version: 1\nchecks:\n  unit:\n    run: go test ./...\n",
			wantCode: CodeSchemaError,
			wantLine: 0,
		},
		{
			name:     "config bad version schema error",
			path:     ".gitslice/config.yaml",
			content:  "version: 99\nchecks: {}\n",
			wantCode: CodeSchemaError,
			wantLine: 0,
		},
		{
			name:     "legacy automations dir unsupported",
			path:     ".gitslice/automations/ci.yaml",
			content:  "version: 2\non: [push]\nruns_on: hosted\nbash:\n  run: echo hi\n",
			wantCode: CodeUnsupportedConfig,
			wantLine: 0,
		},
		{
			name:     "legacy automations.yaml unsupported",
			path:     ".gitslice/automations.yaml",
			content:  "version: 1\nautomations: {}\n",
			wantCode: CodeUnsupportedConfig,
			wantLine: 0,
		},
		{
			name:     "legacy checks.yaml unsupported",
			path:     ".gitslice/checks.yaml",
			content:  "version: 1\nchecks: {}\n",
			wantCode: CodeUnsupportedConfig,
			wantLine: 0,
		},
		{
			name:     "legacy owners.yaml unsupported",
			path:     ".gitslice/owners.yaml",
			content:  "version: 1\nowners: []\n",
			wantCode: CodeUnsupportedConfig,
			wantLine: 0,
		},
		{
			name:     "owners unknown field in config.yaml",
			path:     ".gitslice/config.yaml",
			content:  "version: 2\nowners:\n  - paths: ['**']\n    owners: ['alice']\n    future_flag: 1\n",
			wantCode: CodeUnknownField,
			wantLine: 3,
		},
		{
			name:     "owners schema error in config.yaml",
			path:     ".gitslice/config.yaml",
			content:  "version: 2\nowners:\n  - paths: ['/abs']\n    owners: ['alice']\n",
			wantCode: CodeSchemaError,
			wantLine: 0,
		},
		{
			name:     "merge unknown field in config.yaml",
			path:     ".gitslice/config.yaml",
			content:  "version: 2\nmerge:\n  - paths: ['go.sum']\n    merge: union\n    extra_field: yes\n",
			wantCode: CodeUnknownField,
			wantLine: 3,
		},
		{
			name:     "merge schema error in config.yaml",
			path:     ".gitslice/config.yaml",
			content:  "version: 2\nmerge:\n  - paths: ['go.sum']\n    merge: bogus\n",
			wantCode: CodeSchemaError,
			wantLine: 0,
		},
		{
			name:     "unsupported path",
			path:     ".gitslice/other.yaml",
			content:  "version: 2\n",
			wantCode: CodeUnsupportedConfig,
			wantLine: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := ValidateFile(tc.path, configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, []byte(tc.content), Options{})
			if res.GetValid() {
				t.Fatalf("expected invalid result for %s", tc.name)
			}
			if len(res.GetIssues()) != 1 {
				t.Fatalf("got %d issues, want 1: %+v", len(res.GetIssues()), res.GetIssues())
			}
			iss := res.GetIssues()[0]
			if iss.GetCode() != tc.wantCode {
				t.Errorf("code = %q, want %q (msg=%q)", iss.GetCode(), tc.wantCode, iss.GetMessage())
			}
			if tc.wantLine > 0 && iss.GetLine() != tc.wantLine {
				t.Errorf("line = %d, want %d (msg=%q)", iss.GetLine(), tc.wantLine, iss.GetMessage())
			}
			if iss.GetSeverity() != configv2.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
				t.Errorf("severity = %v, want ERROR", iss.GetSeverity())
			}
		})
	}
}

func TestPerEntryMultiErrorReporting(t *testing.T) {
	t.Run("checks partial schema errors", func(t *testing.T) {
		src := []byte(`version: 2
checks:
  ci:
    runs_on: pool
    container:
      image: golang:1.25
    run: go test ./...
  lint:
    runs_on: hosted
    run: echo lint
  bad-missing-cmd:
    runs_on: hosted
  bad-local-ci:
    runs_on: hosted
    local_ci: bogus
    run: echo hi
  "bad name":
    runs_on: hosted
    run: echo hi
`)
		res := ValidateFile(".gitslice/config.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, src, Options{IncludeParsed: true})
		if res.GetValid() {
			t.Fatal("expected invalid result")
		}
		if !reflect.DeepEqual(res.GetEntries(), []string{"check:ci", "check:lint"}) || res.GetEntryCount() != 2 {
			t.Fatalf("valid entries = %v (count=%d), want [check:ci check:lint]", res.GetEntries(), res.GetEntryCount())
		}
		if res.GetConfig() == nil || len(res.GetConfig().GetChecks()) != 2 {
			t.Fatalf("expected 2 valid checks in parsed proto, got %+v", res.GetConfig())
		}
		if len(res.GetIssues()) != 3 {
			t.Fatalf("got %d issues, want 3: %+v", len(res.GetIssues()), res.GetIssues())
		}
		byEntry := map[string]*configv2.ValidationIssue{}
		for _, iss := range res.GetIssues() {
			byEntry[iss.GetEntry()] = iss
		}
		for _, bad := range []string{"bad-missing-cmd", "bad-local-ci", "bad name"} {
			if iss := byEntry[bad]; iss == nil || iss.GetCode() != CodeSchemaError {
				t.Errorf("%s issue = %+v, want schema_error", bad, iss)
			}
		}
	})
}

func TestSeverityModes(t *testing.T) {
	files := []*configv2.ConfigFileInput{
		{
			Path: ".gitslice/workflows/bad-event.yaml",
			Content: []byte(`version: 2
on: [bogus.event]
runs_on: hosted
worker:
  entry: a.js
`),
		},
		{
			Path: ".gitslice/workflows/bad-field.yaml",
			Content: []byte(`version: 2
on: [push]
future_flag: true
runs_on: hosted
worker:
  entry: a.js
`),
		},
	}

	errResp := ValidateRequest(&configv2.ValidateConfigRequest{
		Files:    files,
		Severity: configv2.ValidationSeverity_VALIDATION_SEVERITY_ERROR,
	}, false)
	if errResp.GetValid() {
		t.Fatal("ERROR severity: expected Valid == false")
	}
	if errResp.GetErrorCount() != 2 || errResp.GetWarningCount() != 0 {
		t.Fatalf("ERROR severity: counts = (err=%d warn=%d), want (2, 0)", errResp.GetErrorCount(), errResp.GetWarningCount())
	}
	for _, iss := range errResp.GetIssues() {
		if iss.GetSeverity() != configv2.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
			t.Errorf("ERROR severity: issue severity = %v, want ERROR", iss.GetSeverity())
		}
	}

	warnResp := ValidateRequest(&configv2.ValidateConfigRequest{
		Files:    files,
		Severity: configv2.ValidationSeverity_VALIDATION_SEVERITY_WARNING,
	}, false)
	if !warnResp.GetValid() {
		t.Fatalf("WARNING severity: expected Valid == true, got false (issues=%+v)", warnResp.GetIssues())
	}
	if warnResp.GetErrorCount() != 0 || warnResp.GetWarningCount() != 2 {
		t.Fatalf("WARNING severity: counts = (err=%d warn=%d), want (0, 2)", warnResp.GetErrorCount(), warnResp.GetWarningCount())
	}
	for _, f := range warnResp.GetFiles() {
		if !f.GetValid() {
			t.Errorf("WARNING severity: file %s Valid == false, want true", f.GetPath())
		}
	}
	for _, iss := range warnResp.GetIssues() {
		if iss.GetSeverity() != configv2.ValidationSeverity_VALIDATION_SEVERITY_WARNING {
			t.Errorf("WARNING severity: issue severity = %v, want WARNING", iss.GetSeverity())
		}
	}
}

func TestRepositoryConfigFilesValidateAndRoundTrip(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}

	var inputs []*configv2.ConfigFileInput
	err = filepath.WalkDir(repoRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".gs", "node_modules", ".tmp", "bin":
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(repoRoot, p)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		kind, ok := KindFromPath(relSlash)
		if !ok {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		// Skip unmigrated pre-cutover v1 repo config files outside contracts/ until repo config cutover lands.
		if kind == configv2.ConfigKind_CONFIG_KIND_CONFIG && bytes.Contains(data, []byte("\nversion: 1\n")) || bytes.HasPrefix(data, []byte("version: 1\n")) {
			t.Logf("skipping pre-cutover version: 1 repo config %s", relSlash)
			return nil
		}
		inputs = append(inputs, &configv2.ConfigFileInput{
			Path:    relSlash,
			Kind:    kind,
			Content: data,
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}

	if len(inputs) == 0 {
		// Validate a representative full-suite v2 set (config + workflow + template + slice) so round-trip coverage always runs.
		inputs = []*configv2.ConfigFileInput{
			{
				Path: "/acme/app/.gitslice/config.yaml",
				Kind: configv2.ConfigKind_CONFIG_KIND_CONFIG,
				Content: []byte(`version: 2
owners:
  - paths: ["**"]
    owners: ["alice"]
checks:
  unit:
    runs_on: hosted
    run: go test ./...
`),
			},
			{
				Path: "/acme/app/.gitslice/workflows/deploy.yaml",
				Kind: configv2.ConfigKind_CONFIG_KIND_WORKFLOW,
				Content: []byte(`version: 2
on: [push, manual]
runs_on: hosted
bash:
  runtime: go
  checkout: folder
  run: go build ./...
`),
			},
			{
				Path: "/acme/templates/release.yaml",
				Kind: configv2.ConfigKind_CONFIG_KIND_TEMPLATE,
				Content: []byte(`version: 2
kind: template
description: Release template
runs_on: hosted
bash:
  runtime: cloud
  script: release.sh
`),
			},
			{
				Path: "/acme/.gitslice/slices/app.yaml",
				Kind: configv2.ConfigKind_CONFIG_KIND_SLICE,
				Content: []byte(`version: 1
description: App slice
paths:
  - //acme/app
`),
			},
		}
	}

	resp := ValidateFiles(inputs, Options{IncludeParsed: true})
	if !resp.GetValid() || resp.GetErrorCount() != 0 || resp.GetWarningCount() != 0 {
		t.Fatalf("repository config validation failed (valid=%v err=%d warn=%d): %+v",
			resp.GetValid(), resp.GetErrorCount(), resp.GetWarningCount(), resp.GetIssues())
	}
	if resp.GetSchemaVersion() != SchemaVersion {
		t.Fatalf("schema_version = %q, want %q", resp.GetSchemaVersion(), SchemaVersion)
	}
	if len(resp.GetFiles()) != len(inputs) {
		t.Fatalf("validated %d files, want %d", len(resp.GetFiles()), len(inputs))
	}

	for _, f := range resp.GetFiles() {
		if !f.GetValid() {
			t.Errorf("file %s invalid: %+v", f.GetPath(), f.GetIssues())
		}
		switch f.GetKind() {
		case configv2.ConfigKind_CONFIG_KIND_CONFIG:
			if f.GetConfig() == nil {
				t.Errorf("file %s missing parsed ConfigFile", f.GetPath())
				continue
			}
			assertProtoRoundTrip(t, f.GetConfig())
		case configv2.ConfigKind_CONFIG_KIND_WORKFLOW:
			if f.GetWorkflow() == nil {
				t.Errorf("file %s missing parsed WorkflowFile", f.GetPath())
				continue
			}
			assertProtoRoundTrip(t, f.GetWorkflow())
		case configv2.ConfigKind_CONFIG_KIND_TEMPLATE:
			if f.GetTemplate() == nil {
				t.Errorf("file %s missing parsed TemplateFile", f.GetPath())
				continue
			}
			assertProtoRoundTrip(t, f.GetTemplate())
		case configv2.ConfigKind_CONFIG_KIND_SLICE:
			if f.GetSlice() == nil {
				t.Errorf("file %s missing parsed SliceManifestFile", f.GetPath())
				continue
			}
			assertProtoRoundTrip(t, f.GetSlice())
		default:
			t.Errorf("unexpected kind %v for %s", f.GetKind(), f.GetPath())
		}
	}

	assertProtoRoundTrip(t, resp)
}

func TestValidateUnifiedConfigAndWorkflowFiles(t *testing.T) {
	src := []byte(`version: 2
owners:
  require_human_review_for_agents: true
  protect_agent_harness: true
  rules:
    - paths: ["api/**"]
      owners: ["alice", "@acme/api"]
      require: 2
merge:
  merge_on_submit: true
  rules:
    - paths: ["go.sum"]
      merge: union
cache:
  mounts:
    - name: go-build
      mount_path: .cache/go
      key: "go-{{os}}-{{arch}}-{{hash('go.sum')}}"
hooks:
  - name: fmt
    events: [pre-create, pre-modify]
    paths: ["**/*.go"]
    run: "gofmt -w $GS_CHANGED_FILES"
    autofix: true
agent:
  guides: ["docs/arch.md"]
  harnesses: [claude, codex]
  verify:
    - "go test ./..."
  mcp:
    enabled: true
    endpoint: stdio
schemas:
  - paths: ["specs/*.yaml"]
    schema: "schemas/spec.schema.json"
defaults:
  runs_on: pool
  timeout: "15m"
services:
  postgres:
    image: postgres:16
checks:
  unit:
    paths: ["**/*.go"]
    container:
      image: golang:1.25
    run: "go test ./..."
`)
	res := ValidateFile("/acme/app/.gitslice/config.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, src, Options{IncludeParsed: true})
	if !res.GetValid() {
		t.Fatalf("expected valid config.yaml, got issues: %+v", res.GetIssues())
	}
	if res.GetKind() != configv2.ConfigKind_CONFIG_KIND_CONFIG {
		t.Fatalf("Kind = %v, want CONFIG_KIND_CONFIG", res.GetKind())
	}
	cfg := res.GetConfig()
	if cfg == nil {
		t.Fatal("expected parsed ConfigFile proto")
	}
	if cfg.GetOwners() == nil || !cfg.GetOwners().GetProtectAgentHarness() || len(cfg.GetOwners().GetRules()) != 1 {
		t.Fatalf("unexpected OwnersSection: %+v", cfg.GetOwners())
	}
	if cfg.GetMerge() == nil || !cfg.GetMerge().GetMergeOnSubmit() || len(cfg.GetMerge().GetRules()) != 1 {
		t.Fatalf("unexpected MergeSection: %+v", cfg.GetMerge())
	}
	if cfg.GetCache() == nil || len(cfg.GetCache().GetMounts()) != 1 {
		t.Fatalf("unexpected CacheSection: %+v", cfg.GetCache())
	}
	if len(cfg.GetHooks()) != 1 || cfg.GetHooks()[0].GetName() != "fmt" {
		t.Fatalf("unexpected Hooks: %+v", cfg.GetHooks())
	}
	if cfg.GetAgent() == nil || len(cfg.GetAgent().GetGuides()) != 1 {
		t.Fatalf("unexpected AgentSection: %+v", cfg.GetAgent())
	}
	if cfg.GetSchemas() == nil || len(cfg.GetSchemas().GetRules()) != 1 {
		t.Fatalf("unexpected SchemasSection: %+v", cfg.GetSchemas())
	}
	if cfg.GetChecks()["unit"] == nil || !cfg.GetChecks()["unit"].GetRequired() {
		t.Fatalf("unexpected Checks: %+v", cfg.GetChecks())
	}
	assertProtoRoundTrip(t, cfg)

	// Unknown top-level key rejected with CodeUnknownField.
	badTop := ValidateFile(".gitslice/config.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, []byte("version: 2\nbogus_key: 123\n"), Options{})
	if badTop.GetValid() || len(badTop.GetIssues()) == 0 || badTop.GetIssues()[0].GetCode() != CodeUnknownField {
		t.Fatalf("expected unknown_field error, got %+v", badTop.GetIssues())
	}

	// Multiple failing sections are all reported in a single pass.
	multiErr := ValidateFile(".gitslice/config.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, []byte(`version: 2
owners:
  - paths: []
    owners: ["alice"]
merge:
  - paths: ["go.sum"]
    merge: bogus
`), Options{})
	if multiErr.GetValid() || len(multiErr.GetIssues()) != 2 {
		t.Fatalf("expected 2 section issues, got valid=%v issues=%+v", multiErr.GetValid(), multiErr.GetIssues())
	}

	// Standalone workflow file under .gitslice/workflows/*.yaml validates cleanly.
	wfRes := ValidateFile("/acme/app/.gitslice/workflows/deploy.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, []byte(`version: 2
on: [manual]
runs_on:
  self_hosted: [prod-vm]
  host_exec: true
bash:
  run: ./deploy.sh
`), Options{IncludeParsed: true})
	if !wfRes.GetValid() || wfRes.GetKind() != configv2.ConfigKind_CONFIG_KIND_WORKFLOW {
		t.Fatalf("workflow file failed: valid=%v kind=%v issues=%+v", wfRes.GetValid(), wfRes.GetKind(), wfRes.GetIssues())
	}
	if wfRes.GetWorkflow().GetExecution().GetBash().GetRun() != "./deploy.sh" {
		t.Fatalf("unexpected workflow proto: %+v", wfRes.GetWorkflow())
	}
}

func assertProtoRoundTrip(t *testing.T, msg proto.Message) {
	t.Helper()
	wire, err := proto.Marshal(msg)
	if err != nil {
		t.Fatalf("proto.Marshal(%T): %v", msg, err)
	}
	clone := msg.ProtoReflect().New().Interface()
	if err := proto.Unmarshal(wire, clone); err != nil {
		t.Fatalf("proto.Unmarshal(%T): %v", msg, err)
	}
	if !proto.Equal(msg, clone) {
		t.Fatalf("proto round-trip mismatch for %T:\nwant: %v\ngot:  %v", msg, msg, clone)
	}
}

func TestValidateUnknownFieldHints(t *testing.T) {
	cases := []struct {
		name     string
		path     string
		yaml     string
		wantHint string
	}{
		{
			name: "collapse_queued suggests concurrency",
			path: "/acme/app/.gitslice/workflows/test.yaml",
			yaml: `version: 2
on: [changeset]
collapse_queued: true
runs_on: hosted
bash:
  run: echo ok
`,
			wantHint: "use concurrency: { group, scope, policy }",
		},
		{
			name: "runs-on suggests runs_on",
			path: "/acme/app/.gitslice/workflows/test.yaml",
			yaml: `version: 2
on: [manual]
runs-on: hosted
bash:
  run: echo ok
`,
			wantHint: "use runs_on (with underscore)",
		},
		{
			name: "timeout_minutes suggests timeout",
			path: "/acme/app/.gitslice/workflows/test.yaml",
			yaml: `version: 2
on: [manual]
timeout_minutes: 15
runs_on: hosted
bash:
  run: echo ok
`,
			wantHint: `use timeout (e.g. "20m")`,
		},
		{
			name: "v1 action wrapper suggests direct body",
			path: "/acme/app/.gitslice/workflows/test.yaml",
			yaml: `version: 2
on: [manual]
action:
  bash:
    run: echo ok
`,
			wantHint: "without an action: wrapper",
		},
		{
			name: "v1 automations key in config.yaml suggests v2 layout",
			path: "/acme/app/.gitslice/config.yaml",
			yaml: `version: 2
automations: {}
`,
			wantHint: "automations: is retired in v2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := ValidateFile(tc.path, configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, []byte(tc.yaml), Options{})
			if res.GetValid() || len(res.GetIssues()) == 0 {
				t.Fatalf("expected unknown_field error, got valid=%v issues=%+v", res.GetValid(), res.GetIssues())
			}
			got := res.GetIssues()[0]
			if got.GetCode() != CodeUnknownField {
				t.Fatalf("code = %q, want %q (msg=%q)", got.GetCode(), CodeUnknownField, got.GetMessage())
			}
			if !strings.Contains(got.GetMessage(), tc.wantHint) {
				t.Fatalf("message = %q, want hint containing %q", got.GetMessage(), tc.wantHint)
			}
		})
	}
}

func TestBasicVersion1ConfigValidWithAdvisoryWarning(t *testing.T) {
	raw := []byte("version: 1\nowners:\n  - paths: ['**']\n    owners: ['alice']\n    require: 1\nmerge:\n  merge_on_submit: true\n")
	res := ValidateFile("/o8pen/awyesapps/.gitslice/config.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, raw, Options{IncludeParsed: true})
	if !res.GetValid() {
		t.Fatalf("expected basic v1 config to remain valid, got issues=%+v", res.GetIssues())
	}
	if len(res.GetIssues()) != 1 {
		t.Fatalf("expected 1 deprecation warning, got %+v", res.GetIssues())
	}
	iss := res.GetIssues()[0]
	if iss.GetCode() != CodeDeprecatedConfigVersion || iss.GetSeverity() != configv2.ValidationSeverity_VALIDATION_SEVERITY_WARNING {
		t.Fatalf("unexpected issue: %+v", iss)
	}
	if res.GetConfig() == nil || res.GetConfig().GetVersion() != 1 || res.GetConfig().GetOwners() == nil || res.GetConfig().GetMerge() == nil {
		t.Fatalf("expected parsed v1 governance sections preserved, got %+v", res.GetConfig())
	}

	// Governance errors inside basic v1 configs are still caught strictly.
	badGov := []byte("version: 1\nowners:\n  - paths: ['/abs']\n    owners: ['alice']\n")
	badRes := ValidateFile("/o8pen/awyesapps/.gitslice/config.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, badGov, Options{})
	if badRes.GetValid() {
		t.Fatalf("expected invalid owners rule in v1 config to fail validation, got %+v", badRes)
	}
}

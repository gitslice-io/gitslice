package configvalidate

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	configv1 "gitslice.io/gitslice/proto/config/v1"
)

func TestKindHelpers(t *testing.T) {
	wantNames := []string{"agent.yaml", "automations.yaml", "checks.yaml", "hooks.yaml", "owners.yaml", "merge.yaml"}
	if got := SupportedConfigNames(); !reflect.DeepEqual(got, wantNames) {
		t.Fatalf("SupportedConfigNames() = %v, want %v", got, wantNames)
	}

	pathCases := []struct {
		path string
		kind configv1.ConfigKind
		ok   bool
	}{
		{".gitslice/automations.yaml", configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS, true},
		{"/.gitslice/automations.yaml", configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS, true},
		{"./.gitslice/checks.yaml", configv1.ConfigKind_CONFIG_KIND_CHECKS, true},
		{"web/.gitslice/checks.yaml", configv1.ConfigKind_CONFIG_KIND_CHECKS, true},
		{"/acme/app/.gitslice/agent.yaml", configv1.ConfigKind_CONFIG_KIND_AGENT, true},
		{"/acme/app/.gitslice/hooks.yaml", configv1.ConfigKind_CONFIG_KIND_HOOKS, true},
		{"/acme/app/.gitslice/owners.yaml", configv1.ConfigKind_CONFIG_KIND_OWNERS, true},
		{`web\.gitslice\merge.yaml`, configv1.ConfigKind_CONFIG_KIND_MERGE, true},
		{"automations.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{"docs/checks.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{".gitslice/nested/checks.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{".gitslice/unknown.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{"", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
	}
	for _, tc := range pathCases {
		got, ok := KindFromPath(tc.path)
		if ok != tc.ok || got != tc.kind {
			t.Errorf("KindFromPath(%q) = (%v, %v), want (%v, %v)", tc.path, got, ok, tc.kind, tc.ok)
		}
	}

	kindNames := map[configv1.ConfigKind]string{
		configv1.ConfigKind_CONFIG_KIND_AGENT:       "agent",
		configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS: "automations",
		configv1.ConfigKind_CONFIG_KIND_CHECKS:      "checks",
		configv1.ConfigKind_CONFIG_KIND_HOOKS:       "hooks",
		configv1.ConfigKind_CONFIG_KIND_OWNERS:      "owners",
		configv1.ConfigKind_CONFIG_KIND_MERGE:       "merge",
		configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED: "unknown",
	}
	for k, want := range kindNames {
		if got := KindName(k); got != want {
			t.Errorf("KindName(%v) = %q, want %q", k, got, want)
		}
	}
}

func TestValidateAutomationsValidAndProtoRoundTrip(t *testing.T) {
	src := []byte(`version: 1
automations:
  ci:
    description: Run CI checks
    on: [changeset.created, changeset.updated]
    paths: ["**/*.go"]
    changes: [added, modified]
    refs: ["refs/global/main"]
    action:
      check: [unit, lint]
  notify:
    on: [push]
    secrets: [WEBHOOK_SECRET, SIGN_KEY]
    concurrency_group: hooks
    concurrency: serial
    timeout: 10m
    action:
      http:
        url: https://hooks.example.com/events?token=${{ secrets.WEBHOOK_SECRET }}
        headers:
          X-Custom: "1"
        sign: SIGN_KEY
        wait_for_callback: true
  worker-job:
    on: [push]
    secrets: [API_KEY]
    reveal: [API_KEY, RUN_TOKEN]
    network: [api.example.com]
    retry: 2
    action:
      worker: ops/worker.mjs
  bash-job:
    on: [manual]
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
    manual:
      roles: [admin, writer]
      require_human: true
      confirm: "Deploy now?"
    secrets: [CLOUD_TOKEN]
    network: [api.example.com]
    egress: http-gate
    timeout: 12m
    action:
      bash:
        runtime: go
        size: standard-2
        checkout: folder
        include: [shared/lib]
        working_dir: cmd/app
        env:
          GO_ENV: prod
        cache:
          - key: "go-${{ hashFiles('go.sum') }}"
            restore_keys: ["go-"]
            paths: [/go/pkg/mod]
        run: go test ./...
  uses-job:
    on: [push]
    secrets:
      DEPLOY_TOKEN: PROD_DEPLOY_TOKEN
    action:
      uses: /acme/shared/deploy@v1
      with:
        target: prod
  pipeline-job:
    on: [push, manual]
    secrets: [BUILD_TOKEN]
    reveal: [BUILD_TOKEN]
    action:
      steps:
        - id: build
          name: Build binary
          if: success
          timeout: 8m
          secrets: [BUILD_TOKEN]
          reveal: [BUILD_TOKEN]
          network: [proxy.golang.org]
          bash:
            runtime: go
            size: standard-1
            checkout: folder
            run: go build ./...
        - id: agent-rollout
          if: always
          bash:
            runs_on: ["@acme/prod-runners"]
            checkout: none
            run: echo rollout
`)

	res := ValidateFile(".gitslice/automations.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, src, Options{IncludeParsed: true})
	if !res.GetValid() {
		t.Fatalf("expected valid automations file, got issues: %+v", res.GetIssues())
	}
	if res.GetKind() != configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS {
		t.Fatalf("kind = %v, want AUTOMATIONS", res.GetKind())
	}
	wantEntries := []string{"bash-job", "ci", "notify", "pipeline-job", "uses-job", "worker-job"}
	if !reflect.DeepEqual(res.GetEntries(), wantEntries) || res.GetEntryCount() != int32(len(wantEntries)) {
		t.Fatalf("entries = %v (count=%d), want %v", res.GetEntries(), res.GetEntryCount(), wantEntries)
	}

	pb := res.GetAutomations()
	if pb == nil {
		t.Fatal("expected parsed AutomationsFile proto")
	}
	if pb.GetVersion() != 1 {
		t.Fatalf("version = %d, want 1", pb.GetVersion())
	}

	// Spot-check rich fields across all action kinds.
	bashAuto := pb.GetAutomations()["bash-job"]
	if bashAuto == nil || bashAuto.GetManual() == nil || !bashAuto.GetManual().GetRequireHuman() {
		t.Fatalf("bash-job manual policy missing: %+v", bashAuto)
	}
	if inp := bashAuto.GetInputs()["env"]; inp == nil || !inp.GetHasDefault() || inp.GetDefaultValue() != "staging" || !reflect.DeepEqual(inp.GetOptions(), []string{"staging", "prod"}) {
		t.Fatalf("bash-job input env = %+v", inp)
	}
	if bashAuto.GetTimeoutMs() != (12*time.Minute).Milliseconds() || !bashAuto.GetTimeoutExplicit() {
		t.Fatalf("bash-job timeout_ms = %d (explicit=%v)", bashAuto.GetTimeoutMs(), bashAuto.GetTimeoutExplicit())
	}
	if bash := bashAuto.GetAction().GetBash(); bash == nil || bash.GetRuntime() != "go" || len(bash.GetCache()) != 1 || bash.GetWorkingDir() != "cmd/app" {
		t.Fatalf("bash-job action.bash = %+v", bash)
	}

	usesAuto := pb.GetAutomations()["uses-job"]
	if usesAuto == nil || len(usesAuto.GetSecretBindings()) != 1 || usesAuto.GetSecretBindings()[0].GetSlot() != "DEPLOY_TOKEN" || usesAuto.GetSecretBindings()[0].GetSecret() != "PROD_DEPLOY_TOKEN" {
		t.Fatalf("uses-job secret bindings = %+v", usesAuto.GetSecretBindings())
	}
	if uses := usesAuto.GetAction().GetUses(); uses == nil || uses.GetRef() != "/acme/shared/deploy@v1" || uses.GetWith()["target"] != "prod" {
		t.Fatalf("uses-job action.uses = %+v", uses)
	}

	notifyAuto := pb.GetAutomations()["notify"]
	if notifyAuto == nil || notifyAuto.GetAction().GetHttp() == nil || !notifyAuto.GetAction().GetHttp().GetWaitForCallback() || notifyAuto.GetAction().GetHttp().GetSign() != "SIGN_KEY" {
		t.Fatalf("notify action.http = %+v", notifyAuto)
	}

	pipeAuto := pb.GetAutomations()["pipeline-job"]
	if pipeAuto == nil || len(pipeAuto.GetAction().GetSteps()) != 2 {
		t.Fatalf("pipeline-job steps = %+v", pipeAuto)
	}
	if s1 := pipeAuto.GetAction().GetSteps()[1]; s1.GetIfCondition() != "always" || !reflect.DeepEqual(s1.GetAction().GetBash().GetRunsOn(), []string{"@acme/prod-runners"}) {
		t.Fatalf("pipeline-job step 1 = %+v", s1)
	}

	assertProtoRoundTrip(t, pb)
}

func TestValidateChecksValidAndProtoRoundTrip(t *testing.T) {
	src := []byte(`version: 1
defaults:
  timeout: 15m
  started_by: automation
  required: true
  network: true
  memory: 4g
  cpus: "2"
  build:
    context: .
    dockerfile: ci/Dockerfile
    inputs: [go.mod, go.sum]
    timeout: 20m
  setup: ["echo setup"]
  cache: ["/cache/go-build"]
  env:
    CGO_ENABLED: "0"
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
    run: go test ./...
    paths: ["**/*.go"]
    include: ["shared/**"]
    working_dir: pkg
    env:
      RACE: "1"
    timeout: 10m
  e2e:
    description: Run Postgres e2e
    image: golang:1.24
    services: [postgres]
    run: go test ./tests/...
    network: false
    required: false
`)

	res := ValidateFile(".gitslice/checks.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, src, Options{IncludeParsed: true})
	if !res.GetValid() {
		t.Fatalf("expected valid checks file, got issues: %+v", res.GetIssues())
	}
	if !reflect.DeepEqual(res.GetEntries(), []string{"e2e", "unit"}) || res.GetEntryCount() != 2 {
		t.Fatalf("entries = %v (count=%d)", res.GetEntries(), res.GetEntryCount())
	}
	pb := res.GetChecks()
	if pb == nil {
		t.Fatal("expected parsed ChecksFile proto")
	}
	if pb.GetDefaults().GetBuild().GetDockerfile() != "ci/Dockerfile" || pb.GetDefaults().GetBuild().GetTimeoutMs() != (20*time.Minute).Milliseconds() {
		t.Fatalf("defaults.build = %+v", pb.GetDefaults().GetBuild())
	}
	if svc := pb.GetServices()["postgres"]; svc == nil || svc.GetReadyTimeoutMs() != (45*time.Second).Milliseconds() || svc.GetMemory() != "1g" {
		t.Fatalf("services[postgres] = %+v", svc)
	}
	if unit := pb.GetChecks()["unit"]; unit == nil || unit.GetEnv()["CGO_ENABLED"] != "0" || unit.GetEnv()["RACE"] != "1" || !unit.GetRequired() {
		t.Fatalf("checks[unit] = %+v", unit)
	}
	if e2e := pb.GetChecks()["e2e"]; e2e == nil || e2e.GetImage() != "golang:1.24" || e2e.GetBuild() != nil || e2e.GetNetwork() || e2e.GetRequired() {
		t.Fatalf("checks[e2e] = %+v", e2e)
	}

	assertProtoRoundTrip(t, pb)
}

func TestValidateOwnersValidAndProtoRoundTrip(t *testing.T) {
	src := []byte(`version: 1
owners:
  - paths: ["api/**", "proto/**"]
    owners: ["@acme/api-team", "Alice"]
    require: 2
    require_human: 1
  - paths: ["**"]
    owners: ["bob"]
`)

	res := ValidateFile("/acme/app/.gitslice/owners.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, src, Options{IncludeParsed: true})
	if !res.GetValid() {
		t.Fatalf("expected valid owners file, got issues: %+v", res.GetIssues())
	}
	if res.GetEntryCount() != 2 || !reflect.DeepEqual(res.GetEntries(), []string{"api/**, proto/**", "**"}) {
		t.Fatalf("entries = %v (count=%d)", res.GetEntries(), res.GetEntryCount())
	}
	pb := res.GetOwners()
	if pb == nil || pb.GetVersion() != 1 || pb.GetDir() != "/acme/app" || len(pb.GetOwners()) != 2 {
		t.Fatalf("owners proto = %+v", pb)
	}
	if r0 := pb.GetOwners()[0]; r0.GetRequire() != 2 || r0.GetRequireHuman() != 1 || !reflect.DeepEqual(r0.GetOwners(), []string{"@acme/api-team", "alice"}) {
		t.Fatalf("owners[0] = %+v", r0)
	}
	if r1 := pb.GetOwners()[1]; r1.GetRequire() != 1 || r1.GetRequireHuman() != 0 {
		t.Fatalf("owners[1] = %+v", r1)
	}

	assertProtoRoundTrip(t, pb)
}

func TestValidateMergeValidAndProtoRoundTrip(t *testing.T) {
	src := []byte(`version: 1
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
`)

	res := ValidateFile("web/.gitslice/merge.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, src, Options{IncludeParsed: true})
	if !res.GetValid() {
		t.Fatalf("expected valid merge file, got issues: %+v", res.GetIssues())
	}
	if res.GetEntryCount() != 8 {
		t.Fatalf("entry_count = %d, want 8", res.GetEntryCount())
	}
	pb := res.GetMerge()
	if pb == nil || pb.GetVersion() != 1 || pb.GetDir() != "/web" || len(pb.GetRules()) != 8 {
		t.Fatalf("merge proto = %+v", pb)
	}
	wantStrategies := []configv1.MergeStrategy{
		configv1.MergeStrategy_MERGE_STRATEGY_UNION,
		configv1.MergeStrategy_MERGE_STRATEGY_NEWEST,
		configv1.MergeStrategy_MERGE_STRATEGY_OURS,
		configv1.MergeStrategy_MERGE_STRATEGY_RECHECK,
		configv1.MergeStrategy_MERGE_STRATEGY_REGENERATE,
		configv1.MergeStrategy_MERGE_STRATEGY_AST,
		configv1.MergeStrategy_MERGE_STRATEGY_LINE,
		configv1.MergeStrategy_MERGE_STRATEGY_FAIL,
	}
	for i, want := range wantStrategies {
		if got := pb.GetRules()[i].GetMerge(); got != want {
			t.Errorf("rules[%d].merge = %v, want %v", i, got, want)
		}
	}
	if !pb.GetRules()[3].GetRecheckOnBaseChange() || len(pb.GetRules()[3].GetRecheck()) != 1 || pb.GetRules()[3].GetRecheck()[0] != "lockfile-check" {
		t.Errorf("recheck rule proto = %+v", pb.GetRules()[3])
	}
	if pb.GetRules()[4].GetCheck() != "regen-npm" || pb.GetRules()[4].GetCommand() != "npm install --package-lock-only" {
		t.Errorf("regenerate rule proto = %+v", pb.GetRules()[4])
	}
	if !pb.GetRules()[5].GetRecheckOnBaseChange() || len(pb.GetRules()[5].GetRecheck()) != 1 || pb.GetRules()[5].GetRecheck()[0] != "web-typecheck" {
		t.Errorf("ast rule proto = %+v", pb.GetRules()[5])
	}
	if len(pb.GetRules()[6].GetRecheck()) != 1 || pb.GetRules()[6].GetRecheck()[0] != "web-unit" {
		t.Errorf("line rule proto = %+v", pb.GetRules()[6])
	}

	assertProtoRoundTrip(t, pb)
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
			name:     "automations top-level unknown field",
			path:     ".gitslice/automations.yaml",
			content:  "version: 1\nfuture_top: true\nautomations: {}\n",
			wantCode: CodeUnknownField,
			wantLine: 2,
		},
		{
			name:     "automations syntax error",
			path:     ".gitslice/automations.yaml",
			content:  "version: 1\nautomations: [\n",
			wantCode: CodeSyntaxError,
			wantLine: 2,
		},
		{
			name:     "automations bad version schema error",
			path:     ".gitslice/automations.yaml",
			content:  "version: 99\nautomations: {}\n",
			wantCode: CodeSchemaError,
			wantLine: 0,
		},
		{
			name:     "checks unknown field",
			path:     ".gitslice/checks.yaml",
			content:  "version: 1\ndefaults:\n  bogus_opt: true\nchecks: {}\n",
			wantCode: CodeUnknownField,
			wantLine: 3,
		},
		{
			name:     "owners unknown field",
			path:     ".gitslice/owners.yaml",
			content:  "version: 1\nowners:\n  - paths: ['**']\n    owners: ['alice']\n    future_flag: 1\n",
			wantCode: CodeUnknownField,
			wantLine: 5,
		},
		{
			name:     "owners schema error",
			path:     ".gitslice/owners.yaml",
			content:  "version: 1\nowners:\n  - paths: ['/abs']\n    owners: ['alice']\n",
			wantCode: CodeSchemaError,
			wantLine: 0,
		},
		{
			name:     "merge unknown field",
			path:     ".gitslice/merge.yaml",
			content:  "version: 1\nrules:\n  - paths: ['go.sum']\n    merge: union\n    extra_field: yes\n",
			wantCode: CodeUnknownField,
			wantLine: 5,
		},
		{
			name:     "merge schema error",
			path:     ".gitslice/merge.yaml",
			content:  "version: 1\nrules:\n  - paths: ['go.sum']\n    merge: bogus\n",
			wantCode: CodeSchemaError,
			wantLine: 0,
		},
		{
			name:     "merge version schema error",
			path:     ".gitslice/merge.yaml",
			content:  "version: 2\nrules: []\n",
			wantCode: CodeSchemaError,
			wantLine: 0,
		},
		{
			name:     "merge syntax error",
			path:     ".gitslice/merge.yaml",
			content:  "version: 1\nrules:\n  - [\n",
			wantCode: CodeSyntaxError,
			wantLine: 3,
		},
		{
			name:     "unsupported path",
			path:     ".gitslice/other.yaml",
			content:  "version: 1\n",
			wantCode: CodeUnsupportedConfig,
			wantLine: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := ValidateFile(tc.path, configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, []byte(tc.content), Options{})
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
			if iss.GetLine() != tc.wantLine {
				t.Errorf("line = %d, want %d (msg=%q)", iss.GetLine(), tc.wantLine, iss.GetMessage())
			}
			if iss.GetSeverity() != configv1.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
				t.Errorf("severity = %v, want ERROR", iss.GetSeverity())
			}
		})
	}
}

func TestPerEntryMultiErrorReporting(t *testing.T) {
	t.Run("automations partial errors", func(t *testing.T) {
		src := []byte(`version: 1
automations:
  ci:
    on: [changeset.created]
    action:
      check: [unit]
  deploy:
    on: [manual]
    action:
      bash:
        run: echo deploy
  bad-unknown:
    on: [push]
    action:
      bash:
        run: echo hi
        future_bash_opt: true
  bad-event:
    on: [bogus.event]
    action:
      worker: a.js
  "bad name":
    on: [push]
    action:
      worker: a.js
`)
		res := ValidateFile(".gitslice/automations.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, src, Options{IncludeParsed: true})
		if res.GetValid() {
			t.Fatal("expected invalid result")
		}
		if !reflect.DeepEqual(res.GetEntries(), []string{"ci", "deploy"}) || res.GetEntryCount() != 2 {
			t.Fatalf("valid entries = %v (count=%d), want [ci deploy]", res.GetEntries(), res.GetEntryCount())
		}
		if res.GetAutomations() == nil || len(res.GetAutomations().GetAutomations()) != 2 {
			t.Fatalf("expected 2 valid automations in parsed proto, got %+v", res.GetAutomations())
		}
		if len(res.GetIssues()) != 3 {
			t.Fatalf("got %d issues, want 3: %+v", len(res.GetIssues()), res.GetIssues())
		}
		byEntry := map[string]*configv1.ValidationIssue{}
		for _, iss := range res.GetIssues() {
			byEntry[iss.GetEntry()] = iss
		}
		if iss := byEntry["bad-unknown"]; iss == nil || iss.GetCode() != CodeUnknownField || iss.GetLine() <= 0 {
			t.Errorf("bad-unknown issue = %+v, want unknown_field with line > 0", iss)
		}
		if iss := byEntry["bad-event"]; iss == nil || iss.GetCode() != CodeSchemaError {
			t.Errorf("bad-event issue = %+v, want schema_error", iss)
		}
		if iss := byEntry["bad name"]; iss == nil || iss.GetCode() != CodeSchemaError {
			t.Errorf("bad name issue = %+v, want schema_error", iss)
		}
	})

	t.Run("checks partial errors", func(t *testing.T) {
		src := []byte(`version: 1
checks:
  lint:
    run: go vet ./...
  unit:
    run: go test ./...
  bad-unknown:
    run: echo hi
    future_check_opt: true
  bad-build:
    run: echo build
    build:
      dockerfile: Dockerfile
      future_build_opt: 1
  bad-timeout:
    run: echo timeout
    timeout: notaduration
`)
		res := ValidateFile(".gitslice/checks.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, src, Options{IncludeParsed: true})
		if res.GetValid() {
			t.Fatal("expected invalid result")
		}
		if !reflect.DeepEqual(res.GetEntries(), []string{"lint", "unit"}) || res.GetEntryCount() != 2 {
			t.Fatalf("valid entries = %v (count=%d), want [lint unit]", res.GetEntries(), res.GetEntryCount())
		}
		if res.GetChecks() == nil || len(res.GetChecks().GetChecks()) != 2 {
			t.Fatalf("expected 2 valid checks in parsed proto, got %+v", res.GetChecks())
		}
		if len(res.GetIssues()) != 3 {
			t.Fatalf("got %d issues, want 3: %+v", len(res.GetIssues()), res.GetIssues())
		}
		byEntry := map[string]*configv1.ValidationIssue{}
		for _, iss := range res.GetIssues() {
			byEntry[iss.GetEntry()] = iss
		}
		if iss := byEntry["bad-unknown"]; iss == nil || iss.GetCode() != CodeUnknownField || iss.GetLine() <= 0 {
			t.Errorf("bad-unknown issue = %+v, want unknown_field with line > 0", iss)
		}
		if iss := byEntry["bad-build"]; iss == nil || iss.GetCode() != CodeUnknownField || iss.GetLine() <= 0 {
			t.Errorf("bad-build issue = %+v, want unknown_field with line > 0", iss)
		}
		if iss := byEntry["bad-timeout"]; iss == nil || iss.GetCode() != CodeSchemaError {
			t.Errorf("bad-timeout issue = %+v, want schema_error", iss)
		}
	})
}

func TestCrossFileValidation(t *testing.T) {
	t.Run("missing check refs in action.check and steps", func(t *testing.T) {
		files := []*configv1.ConfigFileInput{
			// Intentionally unsorted to verify deterministic path ordering.
			{
				Path: "web/.gitslice/checks.yaml",
				Content: []byte(`version: 1
checks:
  build:
    run: npm run build
  broken-check:
    run: npm test
    timeout: nope
`),
			},
			{
				Path: "web/.gitslice/automations.yaml",
				Content: []byte(`version: 1
automations:
  ci:
    on: [changeset.created]
    action:
      check: [build, broken-check, nonexistent]
  pipe:
    on: [changeset.created]
    action:
      steps:
        - id: run-checks
          check: [build, step-missing]
`),
			},
		}

		resp := ValidateFiles(files, Options{})
		if resp.GetValid() {
			t.Fatal("expected invalid response")
		}
		if resp.GetSchemaVersion() != SchemaVersion {
			t.Fatalf("schema_version = %q, want %q", resp.GetSchemaVersion(), SchemaVersion)
		}
		// Sorted order: automations.yaml before checks.yaml.
		if len(resp.GetFiles()) != 2 || resp.GetFiles()[0].GetPath() != "web/.gitslice/automations.yaml" || resp.GetFiles()[1].GetPath() != "web/.gitslice/checks.yaml" {
			t.Fatalf("files not in deterministic sorted order: %+v", resp.GetFiles())
		}
		// Expect 1 schema_error on checks.yaml (broken-check) + 2 missing_check_ref on automations.yaml
		// (nonexistent and step-missing, NOT broken-check since it is declared in checks.yaml).
		if resp.GetErrorCount() != 3 || resp.GetWarningCount() != 0 || len(resp.GetIssues()) != 3 {
			t.Fatalf("counts = (err=%d warn=%d len=%d), want (3, 0, 3); issues=%+v",
				resp.GetErrorCount(), resp.GetWarningCount(), len(resp.GetIssues()), resp.GetIssues())
		}

		autoRes := resp.GetFiles()[0]
		if autoRes.GetValid() || len(autoRes.GetIssues()) != 2 {
			t.Fatalf("automations result = valid:%v issues:%+v", autoRes.GetValid(), autoRes.GetIssues())
		}
		if autoRes.GetIssues()[0].GetCode() != CodeMissingCheckRef || autoRes.GetIssues()[0].GetEntry() != "ci" || !strings.Contains(autoRes.GetIssues()[0].GetMessage(), `"nonexistent"`) {
			t.Errorf("issue 0 = %+v", autoRes.GetIssues()[0])
		}
		if autoRes.GetIssues()[1].GetCode() != CodeMissingCheckRef || autoRes.GetIssues()[1].GetEntry() != "pipe" || !strings.Contains(autoRes.GetIssues()[1].GetMessage(), `"step-missing"`) {
			t.Errorf("issue 1 = %+v", autoRes.GetIssues()[1])
		}
	})

	t.Run("valid cross-file references pass and folders are isolated", func(t *testing.T) {
		files := []*configv1.ConfigFileInput{
			{
				Path: ".gitslice/checks.yaml",
				Content: []byte(`version: 1
checks:
  unit:
    run: go test ./...
`),
			},
			{
				Path: ".gitslice/automations.yaml",
				Content: []byte(`version: 1
automations:
  ci:
    on: [changeset.created]
    action:
      check: [unit]
`),
			},
			{
				Path: "web/.gitslice/checks.yaml",
				Content: []byte(`version: 1
checks:
  build:
    run: npm run build
`),
			},
			{
				Path: "web/.gitslice/automations.yaml",
				Content: []byte(`version: 1
automations:
  web-ci:
    on: [changeset.created]
    action:
      check: [unit]
`),
			},
		}

		resp := ValidateFiles(files, Options{})
		if resp.GetValid() {
			t.Fatal("expected web/.gitslice/automations.yaml referencing root check 'unit' to fail")
		}
		if resp.GetErrorCount() != 1 {
			t.Fatalf("error_count = %d, want 1; issues=%+v", resp.GetErrorCount(), resp.GetIssues())
		}
		iss := resp.GetIssues()[0]
		if iss.GetPath() != "web/.gitslice/automations.yaml" || iss.GetCode() != CodeMissingCheckRef || iss.GetEntry() != "web-ci" {
			t.Fatalf("unexpected issue: %+v", iss)
		}
	})

	t.Run("unparseable checks.yaml does not emit spurious missing_check_ref", func(t *testing.T) {
		files := []*configv1.ConfigFileInput{
			{
				Path:    ".gitslice/checks.yaml",
				Content: []byte("version: 1\nchecks: [\n"),
			},
			{
				Path: ".gitslice/automations.yaml",
				Content: []byte(`version: 1
automations:
  ci:
    on: [changeset.created]
    action:
      check: [unit]
`),
			},
		}

		resp := ValidateFiles(files, Options{})
		if resp.GetValid() || resp.GetErrorCount() != 1 {
			t.Fatalf("expected exactly 1 syntax error on checks.yaml, got valid=%v issues=%+v", resp.GetValid(), resp.GetIssues())
		}
		if resp.GetIssues()[0].GetCode() != CodeSyntaxError {
			t.Fatalf("expected syntax_error, got %+v", resp.GetIssues()[0])
		}
	})
}

func TestSeverityModes(t *testing.T) {
	files := []*configv1.ConfigFileInput{
		{
			Path: ".gitslice/automations.yaml",
			Content: []byte(`version: 1
automations:
  ci:
    on: [changeset.created]
    action:
      check: [missing]
  bad:
    on: [push]
    future_flag: true
    action:
      worker: a.js
`),
		},
		{
			Path: ".gitslice/checks.yaml",
			Content: []byte(`version: 1
checks:
  unit:
    run: go test ./...
`),
		},
	}

	errResp := ValidateRequest(&configv1.ValidateConfigRequest{
		Files:    files,
		Severity: configv1.ValidationSeverity_VALIDATION_SEVERITY_ERROR,
	}, false)
	if errResp.GetValid() {
		t.Fatal("ERROR severity: expected Valid == false")
	}
	if errResp.GetErrorCount() != 2 || errResp.GetWarningCount() != 0 {
		t.Fatalf("ERROR severity: counts = (err=%d warn=%d), want (2, 0)", errResp.GetErrorCount(), errResp.GetWarningCount())
	}
	for _, iss := range errResp.GetIssues() {
		if iss.GetSeverity() != configv1.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
			t.Errorf("ERROR severity: issue severity = %v, want ERROR", iss.GetSeverity())
		}
	}

	warnResp := ValidateRequest(&configv1.ValidateConfigRequest{
		Files:    files,
		Severity: configv1.ValidationSeverity_VALIDATION_SEVERITY_WARNING,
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
		if iss.GetSeverity() != configv1.ValidationSeverity_VALIDATION_SEVERITY_WARNING {
			t.Errorf("WARNING severity: issue severity = %v, want WARNING", iss.GetSeverity())
		}
	}
}

func TestRepositoryConfigFilesValidateAndRoundTrip(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}

	var inputs []*configv1.ConfigFileInput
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
		inputs = append(inputs, &configv1.ConfigFileInput{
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
		t.Fatalf("found no .gitslice config files under %s", repoRoot)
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
		case configv1.ConfigKind_CONFIG_KIND_AGENT:
			if f.GetAgent() == nil {
				t.Errorf("file %s missing parsed AgentFile", f.GetPath())
				continue
			}
			assertProtoRoundTrip(t, f.GetAgent())
		case configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS:
			if f.GetAutomations() == nil {
				t.Errorf("file %s missing parsed AutomationsFile", f.GetPath())
				continue
			}
			assertProtoRoundTrip(t, f.GetAutomations())
		case configv1.ConfigKind_CONFIG_KIND_CHECKS:
			if f.GetChecks() == nil {
				t.Errorf("file %s missing parsed ChecksFile", f.GetPath())
				continue
			}
			assertProtoRoundTrip(t, f.GetChecks())
		case configv1.ConfigKind_CONFIG_KIND_HOOKS:
			if f.GetHooks() == nil {
				t.Errorf("file %s missing parsed HooksFile", f.GetPath())
				continue
			}
			assertProtoRoundTrip(t, f.GetHooks())
		case configv1.ConfigKind_CONFIG_KIND_OWNERS:
			if f.GetOwners() == nil {
				t.Errorf("file %s missing parsed OwnersFile", f.GetPath())
				continue
			}
			assertProtoRoundTrip(t, f.GetOwners())
		case configv1.ConfigKind_CONFIG_KIND_MERGE:
			if f.GetMerge() == nil {
				t.Errorf("file %s missing parsed MergeFile", f.GetPath())
				continue
			}
			assertProtoRoundTrip(t, f.GetMerge())
		default:
			t.Errorf("unexpected kind %v for %s", f.GetKind(), f.GetPath())
		}
	}

	// Also verify ValidateConfigResponse itself round-trips cleanly via protobuf.
	assertProtoRoundTrip(t, resp)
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

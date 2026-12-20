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
	wantNames := []string{"config.yaml", "slices/<slice>.yaml"}
	if got := SupportedConfigNames(); !reflect.DeepEqual(got, wantNames) {
		t.Fatalf("SupportedConfigNames() = %v, want %v", got, wantNames)
	}

	pathCases := []struct {
		path string
		kind configv1.ConfigKind
		ok   bool
	}{
		{".gitslice/config.yaml", configv1.ConfigKind_CONFIG_KIND_CONFIG, true},
		{"/acme/app/.gitslice/config.yaml", configv1.ConfigKind_CONFIG_KIND_CONFIG, true},
		{".gitslice/automations/ci.yaml", configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS, true},
		{"/acme/app/.gitslice/automations/deploy.yml", configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS, true},
		{"/acme/.gitslice/slices/app.yaml", configv1.ConfigKind_CONFIG_KIND_SLICE, true},
		{".gitslice/automations.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{"/.gitslice/automations.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{"./.gitslice/checks.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{"/acme/app/.gitslice/agent.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{"/acme/app/.gitslice/cache.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{"/acme/app/.gitslice/hooks.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{"/acme/app/.gitslice/owners.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{`web\.gitslice\merge.yaml`, configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{"automations.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{"docs/automations.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{".gitslice/nested/automations.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
		{".gitslice/automations/sub/ci.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false},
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
		configv1.ConfigKind_CONFIG_KIND_CONFIG:      "config",
		configv1.ConfigKind_CONFIG_KIND_AGENT:       "agent",
		configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS: "automations",
		configv1.ConfigKind_CONFIG_KIND_CACHE:       "cache",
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
    required: true
    action:
      bash:
        image: golang:1.25
        run: go test ./...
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
            runs_on: ["prod-vm"]
            checkout: none
            run: echo rollout
`)

	res := ValidateFile(".gitslice/config.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, src, Options{IncludeParsed: true})
	if !res.GetValid() {
		t.Fatalf("expected valid config.yaml automations, got issues: %+v", res.GetIssues())
	}
	if res.GetKind() != configv1.ConfigKind_CONFIG_KIND_CONFIG {
		t.Fatalf("kind = %v, want CONFIG", res.GetKind())
	}
	wantEntries := []string{"automation:bash-job", "automation:ci", "automation:notify", "automation:pipeline-job", "automation:uses-job", "automation:worker-job"}
	if !reflect.DeepEqual(res.GetEntries(), wantEntries) || res.GetEntryCount() != int32(len(wantEntries)) {
		t.Fatalf("entries = %v (count=%d), want %v", res.GetEntries(), res.GetEntryCount(), wantEntries)
	}

	pb := res.GetConfig()
	if pb == nil {
		t.Fatal("expected parsed ConfigFile proto")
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
	if s1 := pipeAuto.GetAction().GetSteps()[1]; s1.GetIfCondition() != "always" || !reflect.DeepEqual(s1.GetAction().GetBash().GetRunsOn(), []string{"prod-vm"}) {
		t.Fatalf("pipeline-job step 1 = %+v", s1)
	}

	assertProtoRoundTrip(t, pb)
}

func TestValidateAutomationsDefaultsAndServicesProtoRoundTrip(t *testing.T) {
	src := []byte(`version: 1
defaults:
  timeout: 15m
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
automations:
  unit:
    description: Run unit tests
    on: [changeset.created, changeset.updated]
    paths: ["**/*.go"]
    timeout: 10m
    action:
      bash:
        run: go test ./...
        include: ["shared/**"]
        working_dir: pkg
        env:
          RACE: "1"
  e2e:
    description: Run Postgres e2e
    on: [changeset.created, changeset.updated]
    required: false
    action:
      bash:
        image: golang:1.24
        services: [postgres]
        run: go test ./tests/...
        network: false
`)

	res := ValidateFile(".gitslice/config.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, src, Options{IncludeParsed: true})
	if !res.GetValid() {
		t.Fatalf("expected valid config.yaml, got issues: %+v", res.GetIssues())
	}
	if !reflect.DeepEqual(res.GetEntries(), []string{"automation:e2e", "automation:unit"}) || res.GetEntryCount() != 2 {
		t.Fatalf("entries = %v (count=%d)", res.GetEntries(), res.GetEntryCount())
	}
	pb := res.GetConfig()
	if pb == nil {
		t.Fatal("expected parsed ConfigFile proto")
	}
	if pb.GetDefaults().GetBuild().GetDockerfile() != "ci/Dockerfile" || pb.GetDefaults().GetBuild().GetTimeoutMs() != (20*time.Minute).Milliseconds() {
		t.Fatalf("defaults.build = %+v", pb.GetDefaults().GetBuild())
	}
	if svc := pb.GetServices()["postgres"]; svc == nil || svc.GetReadyTimeoutMs() != (45*time.Second).Milliseconds() || svc.GetMemory() != "1g" {
		t.Fatalf("services[postgres] = %+v", svc)
	}
	if unit := pb.GetAutomations()["unit"]; unit == nil || unit.GetAction().GetBash().GetEnv()["CGO_ENABLED"] != "0" || unit.GetAction().GetBash().GetEnv()["RACE"] != "1" || !unit.GetRequired() {
		t.Fatalf("automations[unit] = %+v", unit)
	}
	if e2e := pb.GetAutomations()["e2e"]; e2e == nil || e2e.GetAction().GetBash().GetImage() != "golang:1.24" || e2e.GetAction().GetBash().GetBuild() != nil || e2e.GetAction().GetBash().GetContainerNetwork() || e2e.GetRequired() {
		t.Fatalf("automations[e2e] = %+v", e2e)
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

	res := ValidateFile("/acme/app/.gitslice/config.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, src, Options{IncludeParsed: true})
	if !res.GetValid() {
		t.Fatalf("expected valid config.yaml owners section, got issues: %+v", res.GetIssues())
	}
	if res.GetEntryCount() != 2 || !reflect.DeepEqual(res.GetEntries(), []string{"owners:api/**, proto/**", "owners:**"}) {
		t.Fatalf("entries = %v (count=%d)", res.GetEntries(), res.GetEntryCount())
	}
	cfg := res.GetConfig()
	if cfg == nil || cfg.GetVersion() != 1 || cfg.GetDir() != "/acme/app" || cfg.GetOwners() == nil || len(cfg.GetOwners().GetRules()) != 2 {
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
	src := []byte(`version: 1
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

	res := ValidateFile("web/.gitslice/config.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, src, Options{IncludeParsed: true})
	if !res.GetValid() {
		t.Fatalf("expected valid config.yaml merge section, got issues: %+v", res.GetIssues())
	}
	if res.GetEntryCount() != 9 {
		t.Fatalf("entry_count = %d, want 9", res.GetEntryCount())
	}
	cfg := res.GetConfig()
	if cfg == nil || cfg.GetVersion() != 1 || cfg.GetDir() != "/web" || cfg.GetMerge() == nil || len(cfg.GetMerge().GetRules()) != 9 {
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
			content:  "version: 1\nfuture_top: true\nautomations: {}\n",
			wantCode: CodeUnknownField,
			wantLine: 2,
		},
		{
			name:     "config syntax error",
			path:     ".gitslice/config.yaml",
			content:  "version: 1\nautomations: [\n",
			wantCode: CodeSyntaxError,
			wantLine: 2,
		},
		{
			name:     "config bad version schema error",
			path:     ".gitslice/config.yaml",
			content:  "version: 99\nautomations: {}\n",
			wantCode: CodeSchemaError,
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
			content:  "version: 1\nowners:\n  - paths: ['**']\n    owners: ['alice']\n    future_flag: 1\n",
			wantCode: CodeUnknownField,
			wantLine: 3,
		},
		{
			name:     "owners schema error in config.yaml",
			path:     ".gitslice/config.yaml",
			content:  "version: 1\nowners:\n  - paths: ['/abs']\n    owners: ['alice']\n",
			wantCode: CodeSchemaError,
			wantLine: 0,
		},
		{
			name:     "merge unknown field in config.yaml",
			path:     ".gitslice/config.yaml",
			content:  "version: 1\nmerge:\n  - paths: ['go.sum']\n    merge: union\n    extra_field: yes\n",
			wantCode: CodeUnknownField,
			wantLine: 3,
		},
		{
			name:     "merge schema error in config.yaml",
			path:     ".gitslice/config.yaml",
			content:  "version: 1\nmerge:\n  - paths: ['go.sum']\n    merge: bogus\n",
			wantCode: CodeSchemaError,
			wantLine: 0,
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
			if tc.wantLine > 0 && iss.GetLine() != tc.wantLine {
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
      bash:
        image: golang:1.25
        run: go test ./...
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
		res := ValidateFile(".gitslice/config.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, src, Options{IncludeParsed: true})
		if res.GetValid() {
			t.Fatal("expected invalid result")
		}
		if !reflect.DeepEqual(res.GetEntries(), []string{"automation:ci", "automation:deploy"}) || res.GetEntryCount() != 2 {
			t.Fatalf("valid entries = %v (count=%d), want [automation:ci automation:deploy]", res.GetEntries(), res.GetEntryCount())
		}
		if res.GetConfig() == nil || len(res.GetConfig().GetAutomations()) != 2 {
			t.Fatalf("expected 2 valid automations in parsed proto, got %+v", res.GetConfig())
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
}

func TestSeverityModes(t *testing.T) {
	files := []*configv1.ConfigFileInput{
		{
			Path: ".gitslice/config.yaml",
			Content: []byte(`version: 1
automations:
  bad-event:
    on: [bogus.event]
    action:
      worker: a.js
  bad-field:
    on: [push]
    future_flag: true
    action:
      worker: a.js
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
		case configv1.ConfigKind_CONFIG_KIND_SLICE:
			if f.GetSlice() == nil {
				t.Errorf("file %s missing parsed SliceFile", f.GetPath())
				continue
			}
			assertProtoRoundTrip(t, f.GetSlice())
		case configv1.ConfigKind_CONFIG_KIND_CONFIG:
			if f.GetConfig() == nil {
				t.Errorf("file %s missing parsed ConfigFile", f.GetPath())
				continue
			}
			assertProtoRoundTrip(t, f.GetConfig())
		default:
			t.Errorf("unexpected kind %v for %s", f.GetKind(), f.GetPath())
		}
	}

	// Also verify ValidateConfigResponse itself round-trips cleanly via protobuf.
	assertProtoRoundTrip(t, resp)
}

func TestValidateUnifiedConfigAndSplitFiles(t *testing.T) {
	src := []byte(`version: 1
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
  timeout: "15m"
services:
  postgres:
    image: postgres:16
checks:
  unit:
    paths: ["**/*.go"]
    image: golang:1.25
    run: "go test ./..."
automations:
  release:
    on: [manual]
    action:
      bash:
        runs_on: [prod-vm]
        run: "./scripts/release.sh"
`)
	res := ValidateFile("/acme/app/.gitslice/config.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, src, Options{IncludeParsed: true})
	if !res.GetValid() {
		t.Fatalf("expected valid config.yaml, got issues: %+v", res.GetIssues())
	}
	if res.GetKind() != configv1.ConfigKind_CONFIG_KIND_CONFIG {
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
	if cfg.GetAutomations()["release"] == nil {
		t.Fatalf("unexpected Automations: %+v", cfg.GetAutomations())
	}
	assertProtoRoundTrip(t, cfg)

	// Unknown top-level key rejected with CodeUnknownField.
	badTop := ValidateFile(".gitslice/config.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, []byte("version: 1\nbogus_key: 123\n"), Options{})
	if badTop.GetValid() || len(badTop.GetIssues()) == 0 || badTop.GetIssues()[0].GetCode() != CodeUnknownField {
		t.Fatalf("expected unknown_field error, got %+v", badTop.GetIssues())
	}

	// Multiple failing sections are all reported in a single pass.
	multiErr := ValidateFile(".gitslice/config.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, []byte(`version: 1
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

	// Split automation file under .gitslice/automations/*.yaml validates cleanly.
	splitRes := ValidateFile("/acme/app/.gitslice/automations/deploy.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, []byte(`version: 1
on: [manual]
action:
  bash:
    runs_on: [prod-vm]
    run: ./deploy.sh
`), Options{IncludeParsed: true})
	if !splitRes.GetValid() || splitRes.GetKind() != configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS {
		t.Fatalf("split automation file failed: valid=%v kind=%v issues=%+v", splitRes.GetValid(), splitRes.GetKind(), splitRes.GetIssues())
	}
	if splitRes.GetAutomations().GetAutomations()["deploy"] == nil {
		t.Fatalf("expected split automation keyed by filename 'deploy', got %+v", splitRes.GetAutomations())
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
		yaml     string
		wantHint string
	}{
		{
			name: "collapse_queued suggests concurrency",
			yaml: `version: 1
on: [changeset.created]
collapse_queued: true
action:
  bash:
    run: echo ok
`,
			wantHint: "concurrency: cancel-superseded | collapse-queued | serial | parallel",
		},
		{
			name: "runs-on suggests runs_on",
			yaml: `version: 1
on: [manual]
action:
  bash:
    runs-on: [ci]
    run: echo ok
`,
			wantHint: "use runs_on (with underscore)",
		},
		{
			name: "timeout_minutes suggests timeout",
			yaml: `version: 1
on: [manual]
timeout_minutes: 15
action:
  bash:
    run: echo ok
`,
			wantHint: `use timeout (e.g. "20m")`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := ValidateFile("/acme/app/.gitslice/automations/test.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, []byte(tc.yaml), Options{})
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

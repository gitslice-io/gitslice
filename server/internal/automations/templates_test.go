package automations

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestParseUsesRef(t *testing.T) {
	ref, err := ParseUsesRef("/gitslice/std/cloudflare/deploy-worker@v1.2.0")
	if err != nil {
		t.Fatalf("ParseUsesRef tag: %v", err)
	}
	if ref.Account != "gitslice" || ref.Folder != "/gitslice/std/cloudflare" || ref.Name != "deploy-worker" || ref.ID != "std/cloudflare/deploy-worker" || ref.Pin != "v1.2.0" || ref.PinKind != "tag" {
		t.Fatalf("got %+v", ref)
	}

	commitRef, err := ParseUsesRef("/acme/deploy@sha256:abcdef012345")
	if err != nil {
		t.Fatalf("ParseUsesRef commit: %v", err)
	}
	if commitRef.Folder != "/acme" || commitRef.ID != "deploy" || commitRef.PinKind != "commit" {
		t.Fatalf("got %+v", commitRef)
	}

	liveRef, err := ParseUsesRef("/acme/platform/deploy")
	if err != nil {
		t.Fatalf("ParseUsesRef live: %v", err)
	}
	if liveRef.Pin != "" || liveRef.PinKind != "" || liveRef.Folder != "/acme/platform" {
		t.Fatalf("got %+v", liveRef)
	}

	for _, bad := range []string{
		"",
		"acme/foo",
		"/acme",
		"/acme/foo@",
		"/acme/../foo/bar",
		"/acme/foo@sha256:nothex",
		"/acme/.gitslice/deploy",
		"/acme/app/.gitslice/deploy",
		"/acme/templates/deploy.yaml",
	} {
		if _, err := ParseUsesRef(bad); err == nil {
			t.Fatalf("expected ParseUsesRef(%q) to fail", bad)
		}
	}
}

func TestParseStandaloneTemplateUsesAndSteps(t *testing.T) {
	// 1. Valid standalone template YAML file with inputs
	tmplYAML := []byte(`version: 1
description: Deploy a Cloudflare Worker
inputs:
  dir:
    type: string
    default: "."
  env:
    type: choice
    options: [staging, prod]
    required: true
secrets: [CLOUDFLARE_API_TOKEN]
network: [api.cloudflare.com]
timeout: 10m
action:
  bash:
    runtime: node
    checkout: folder
    script: deploy.sh
`)
	tmpl, err := ParseTemplate(tmplYAML)
	if err != nil {
		t.Fatalf("ParseTemplate: %v", err)
	}
	if len(tmpl.Inputs) != 2 || tmpl.Action.Kind != ActionBash || tmpl.Action.Bash.Script != "deploy.sh" {
		t.Fatalf("parsed template = %+v", tmpl)
	}

	// 2. Caller with secret map bindings + action.uses + action.steps
	callerYAML := []byte(`version: 1
automations:
  deploy:
    on: [manual]
    secrets:
      CLOUDFLARE_API_TOKEN: BILLING_CF_TOKEN
    network: [api.cloudflare.com]
    concurrency_group: billing-prod
    timeout: 5m
    action:
      uses: /gitslice/std/cloudflare/deploy-worker@v1.0.0
      with:
        dir: worker
  release:
    on: [manual]
    secrets:
      CLOUDFLARE_API_TOKEN: BILLING_CF_TOKEN
      SLACK_URL: BILLING_SLACK
    network: [api.cloudflare.com, hooks.slack.com]
    action:
      steps:
        - id: deploy
          name: Deploy worker
          uses: /gitslice/std/cloudflare/deploy-worker@v1.0.0
          secrets:
            CLOUDFLARE_API_TOKEN: BILLING_CF_TOKEN
          network: [api.cloudflare.com]
          with:
            dir: worker
            env: prod
        - id: notify
          if: always
          http:
            url: "${{ secrets.SLACK_URL }}"
`)
	callerFile, err := Parse(callerYAML)
	if err != nil {
		t.Fatalf("Parse caller: %v", err)
	}
	dep := callerFile.Automations["deploy"]
	if dep.Action.Kind != ActionUses || dep.SecretBindings["CLOUDFLARE_API_TOKEN"] != "BILLING_CF_TOKEN" || len(dep.Secrets) != 1 || dep.Secrets[0] != "BILLING_CF_TOKEN" {
		t.Fatalf("caller deploy = %+v", dep)
	}
	rel := callerFile.Automations["release"]
	if rel.Action.Kind != ActionSteps || len(rel.Action.Steps) != 2 || rel.Action.Steps[1].If != StepIfAlways {
		t.Fatalf("caller release = %+v", rel)
	}

	// 3. Reject on: [call] in .gitslice/automations.yaml (templates live outside .gitslice/)
	if _, err := Parse([]byte(`version: 1
automations:
  legacy:
    on: [call]
    action:
      bash:
        run: echo hi
`)); err == nil {
		t.Fatal("expected on: [call] in automations.yaml to fail")
	}

	// 4. Reject trigger-only fields (on:, paths:, checks:, uses:, steps:) in standalone templates
	for name, badTmpl := range map[string]string{
		"on field": `version: 1
on: [push]
action:
  bash:
    run: echo hi
`,
		"nested uses": `version: 1
action:
  uses: /acme/other/op
`,
		"nested steps": `version: 1
action:
  steps:
    - id: s1
      bash:
        run: echo hi
`,
	} {
		if _, err := ParseTemplate([]byte(badTmpl)); err == nil {
			t.Fatalf("expected ParseTemplate(%s) to fail", name)
		}
	}

	// 5. Reject step escalating secret not in parent
	if _, err := Parse([]byte(`version: 1
automations:
  bad:
    on: [manual]
    secrets: [A]
    action:
      steps:
        - id: s1
          secrets: [B]
          bash:
            run: echo hi
`)); err == nil {
		t.Fatal("expected step secret escalation to fail")
	}
}

func TestBindTemplateCapabilityCeilingsAndInputs(t *testing.T) {
	tmpl := Automation{
		Secrets: []string{"CF_TOKEN"},
		Network: []string{"api.cloudflare.com"},
		Egress:  EgressHTTPGate,
		Timeout: 10 * time.Minute,
		Inputs: map[string]InputSpec{
			"dir": {Type: InputTypeString, Default: "."},
			"env": {Type: InputTypeChoice, Options: []string{"staging", "prod"}, Required: true},
		},
		Action: Action{
			Kind: ActionBash,
			Bash: &BashAction{Runtime: BashRuntimeNode, Size: BashSizeLite, Checkout: BashCheckoutFolder, Script: "deploy.sh"},
		},
	}

	// Cross-account without network fails closed.
	loadedCross := &LoadedTemplate{
		Ref:        UsesRef{Raw: "/std/cf/deploy@v1.0.0", Account: "std", Folder: "/std/cf", Name: "deploy", ID: "cf/deploy", Pin: "v1.0.0", PinKind: "tag"},
		Automation: tmpl,
		CommitID:   "sha256:11111111",
		RootTreeID: "tree_std",
	}
	callerNoNet := Automation{
		On:             []string{EventManual},
		Secrets:        []string{"MY_CF"},
		SecretBindings: map[string]string{"CF_TOKEN": "MY_CF"},
		Action:         Action{Kind: ActionUses, Uses: &UsesAction{Ref: loadedCross.Ref.Raw, With: map[string]string{"dir": "app"}}},
	}
	if _, err := BindTemplate(callerNoNet, "acme", loadedCross, map[string]string{"env": "prod"}, nil); err == nil || !strings.Contains(err.Error(), "network host api.cloudflare.com") {
		t.Fatalf("cross-account missing network err = %v, want network host error", err)
	}

	// Cross-account with wildcard network + explicit timeout cap + secret remapping succeeds.
	callerOK := callerNoNet
	callerOK.Network = []string{"*.cloudflare.com"}
	callerOK.Timeout = 4 * time.Minute
	callerOK.TimeoutExplicit = true
	bound, err := BindTemplate(callerOK, "acme", loadedCross, map[string]string{"env": "prod"}, nil)
	if err != nil {
		t.Fatalf("BindTemplate valid: %v", err)
	}
	if bound.Automation.Timeout != 4*time.Minute {
		t.Fatalf("timeout = %v, want 4m cap", bound.Automation.Timeout)
	}
	if bound.Inputs["dir"] != "app" || bound.Inputs["env"] != "prod" {
		t.Fatalf("inputs = %+v", bound.Inputs)
	}
	if bound.Automation.SecretBindings["CF_TOKEN"] != "MY_CF" {
		t.Fatalf("secret bindings = %+v", bound.Automation.SecretBindings)
	}

	// Same-account inherits network when caller omits network:.
	loadedSame := &LoadedTemplate{
		Ref:        UsesRef{Raw: "/acme/cf/deploy", Account: "acme", Folder: "/acme/cf", Name: "deploy", ID: "cf/deploy"},
		Automation: tmpl,
		CommitID:   "sha256:22222222",
		RootTreeID: "tree_acme",
	}
	boundSame, err := BindTemplate(callerNoNet, "acme", loadedSame, map[string]string{"env": "staging"}, nil)
	if err != nil {
		t.Fatalf("same-account inherit network: %v", err)
	}
	if len(boundSame.Automation.Network) != 1 || boundSame.Automation.Network[0] != "api.cloudflare.com" {
		t.Fatalf("same-account network = %+v", boundSame.Automation.Network)
	}

	// Template requesting reveal without caller opt-in fails closed.
	loadedReveal := *loadedCross
	loadedReveal.Automation.Reveal = []string{"CF_TOKEN"}
	if _, err := BindTemplate(callerOK, "acme", &loadedReveal, map[string]string{"env": "prod"}, nil); err == nil || !strings.Contains(err.Error(), "reveals secret CF_TOKEN") {
		t.Fatalf("reveal escalation err = %v, want reveal error", err)
	}

	// Template requesting egress: direct without caller opt-in fails closed.
	loadedDirect := *loadedCross
	loadedDirect.Automation.Egress = EgressDirect
	if _, err := BindTemplate(callerOK, "acme", &loadedDirect, map[string]string{"env": "prod"}, nil); err == nil || !strings.Contains(err.Error(), "egress: direct") {
		t.Fatalf("egress escalation err = %v, want egress direct error", err)
	}

	// Cross-account unpinned ref rejected by ResolveTemplate.
	if _, err := ResolveTemplate(context.Background(), mapTree{}, nil, "acme", "sha256:1", "tree_1", UsesRef{
		Raw: "/std/cf/deploy", Account: "std", Folder: "/std/cf", Name: "deploy", ID: "cf/deploy",
	}); err == nil || !strings.Contains(err.Error(), "must be pinned") {
		t.Fatalf("cross-account unpinned err = %v", err)
	}

	// EffectiveInputsForUses auto-inherits unbound template inputs.
	eff := EffectiveInputsForUses(callerOK, tmpl)
	if _, hasDir := eff["dir"]; hasDir {
		t.Fatalf("fixed with.dir should not be prompted at runtime: %+v", eff)
	}
	if _, hasEnv := eff["env"]; !hasEnv {
		t.Fatalf("unbound template input env should inherit: %+v", eff)
	}
}

func TestBindTemplateBashExecutionOverrides(t *testing.T) {
	tmplYAML := []byte(`version: 1
description: CodeIntel SCIP template
inputs:
  setup_command:
    type: string
    default: ""
network: [registry.npmjs.org]
timeout: 15m
action:
  bash:
    runtime: node
    size: standard-1
    checkout: folder
    cache:
      - key: tool-cache-v1
        paths: [.tool-cache]
    script: scripts/codeintel-scip.sh
`)
	tmpl, err := ParseTemplate(tmplYAML)
	if err != nil {
		t.Fatalf("ParseTemplate: %v", err)
	}
	loaded := &LoadedTemplate{
		Ref:        UsesRef{Raw: "//gitslice/automations/codeintel-scip-ts@v2.2.0", Account: "gitslice", Folder: "/gitslice/automations", Name: "codeintel-scip-ts", ID: "automations/codeintel-scip-ts", Pin: "v2.2.0", PinKind: "tag"},
		Automation: tmpl,
		CommitID:   "sha256:abcdef012345",
		RootTreeID: "tree_auto",
	}

	// 1. Hosted caller upgrades size and adds an extra allowed network host.
	callerHostedYAML := []byte(`version: 1
automations:
  codeintel:
    on: [push, manual]
    network: [registry.npmjs.org, extra.example.com]
    action:
      uses: //gitslice/automations/codeintel-scip-ts@v2.2.0
      size: standard-2
      cache:
        - key: pnpm-store
          paths: [.pnpm-store]
`)
	fHosted, err := Parse(callerHostedYAML)
	if err != nil {
		t.Fatalf("Parse hosted caller: %v", err)
	}
	boundHosted, err := BindTemplate(fHosted.Automations["codeintel"], "okou-ai", loaded, nil, nil)
	if err != nil {
		t.Fatalf("BindTemplate hosted: %v", err)
	}
	if boundHosted.Automation.Action.Bash.Size != BashSizeStandard2 {
		t.Fatalf("size = %q, want standard-2", boundHosted.Automation.Action.Bash.Size)
	}
	if len(boundHosted.Automation.Action.Bash.Cache) != 2 {
		t.Fatalf("caches = %+v, want 2 merged caches", boundHosted.Automation.Action.Bash.Cache)
	}
	if len(boundHosted.Automation.Network) != 2 {
		t.Fatalf("network = %+v, want template + caller extra host", boundHosted.Automation.Network)
	}

	// 2. Self-hosted caller overrides runs_on, image, network: true, include, cache, and timeout.
	callerSelfHostedYAML := []byte(`version: 1
automations:
  android-codeintel:
    on: [push, manual]
    timeout: 25m
    action:
      uses: //gitslice/automations/codeintel-scip-ts@v2.2.0
      runs_on: [ci]
      image: ghcr.io/cirruslabs/android-sdk:35
      network: true
      include:
        - /okou-ai/okou/ios/Okou/Resources/Fonts/Geist.ttf
      cache:
        - key: android-sdk
          paths: [.android-sdk, .gradle-home]
      with:
        setup_command: bash scripts/setup-sdk.sh --accept-licenses
`)
	fSelf, err := Parse(callerSelfHostedYAML)
	if err != nil {
		t.Fatalf("Parse self-hosted caller: %v", err)
	}
	boundSelf, err := BindTemplate(fSelf.Automations["android-codeintel"], "okou-ai", loaded, nil, nil)
	if err != nil {
		t.Fatalf("BindTemplate self-hosted: %v", err)
	}
	if boundSelf.Automation.Timeout != 25*time.Minute {
		t.Fatalf("self-hosted timeout = %v, want 25m", boundSelf.Automation.Timeout)
	}
	bash := boundSelf.Automation.Action.Bash
	if bash.Runtime != "" || bash.Size != "" {
		t.Fatalf("expected runtime/size cleared for self-hosted override, got runtime=%q size=%q", bash.Runtime, bash.Size)
	}
	if len(bash.RunsOn) != 1 || bash.RunsOn[0] != "ci" {
		t.Fatalf("runs_on = %+v, want [ci]", bash.RunsOn)
	}
	if bash.Image != "ghcr.io/cirruslabs/android-sdk:35" || !bash.ContainerNetwork {
		t.Fatalf("image=%q container_network=%v", bash.Image, bash.ContainerNetwork)
	}
	if len(bash.Include) != 1 || bash.Include[0] != "/okou-ai/okou/ios/Okou/Resources/Fonts/Geist.ttf" {
		t.Fatalf("include = %+v", bash.Include)
	}
	if len(bash.Cache) != 2 {
		t.Fatalf("cache = %+v, want 2 merged entries", bash.Cache)
	}
	if len(boundSelf.Automation.Network) != 0 || boundSelf.Automation.Egress != "" {
		t.Fatalf("expected hosted network/egress cleared, got net=%+v egress=%q", boundSelf.Automation.Network, boundSelf.Automation.Egress)
	}

	// 3. Self-hosted caller omitting network: true when template requires network fails closed.
	callerNoNetYAML := []byte(`version: 1
automations:
  bad:
    on: [manual]
    action:
      uses: //gitslice/automations/codeintel-scip-ts@v2.2.0
      runs_on: [ci]
      image: ghcr.io/cirruslabs/android-sdk:35
`)
	fNoNet, err := Parse(callerNoNetYAML)
	if err != nil {
		t.Fatalf("Parse no-net caller: %v", err)
	}
	if _, err := BindTemplate(fNoNet.Automations["bad"], "okou-ai", loaded, nil, nil); err == nil || !strings.Contains(err.Error(), "action.network: true") {
		t.Fatalf("expected action.network: true error, got %v", err)
	}

	// 4. Overrides on non-bash templates fail cleanly.
	loadedWorker := &LoadedTemplate{
		Ref: loaded.Ref,
		Automation: Automation{
			Action: Action{Kind: ActionWorker, Worker: "workers/notify.js"},
		},
		CommitID:   loaded.CommitID,
		RootTreeID: loaded.RootTreeID,
	}
	if _, err := BindTemplate(fHosted.Automations["codeintel"], "okou-ai", loadedWorker, nil, nil); err == nil || !strings.Contains(err.Error(), "bash templates only") {
		t.Fatalf("expected bash templates only error, got %v", err)
	}
}

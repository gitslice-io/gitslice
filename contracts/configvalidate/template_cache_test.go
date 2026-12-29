package configvalidate

import (
	"strings"
	"testing"

	configv2 "gitslice.io/gitslice/proto/config/v2"
)

func TestValidateStandaloneTemplateAndCacheRootWarning(t *testing.T) {
	validTmpl := []byte(`version: 2
kind: template
description: Build and test Go service
inputs:
  dir: { type: string, default: "." }
outputs:
  coverage: { description: "Coverage percentage" }
runs_on: hosted
bash:
  runtime: go
  caches:
    - key: go-v2
      paths: [/root/.cache/go-build, .cache/go-mod]
  run: go test ./...
`)
	if !DetectStandaloneTemplate("templates/go-test.yaml", validTmpl) {
		t.Fatal("expected DetectStandaloneTemplate to detect templates/go-test.yaml")
	}
	if DetectStandaloneTemplate(".gitslice/workflows/go-test.yaml", validTmpl) {
		t.Fatal("expected DetectStandaloneTemplate to ignore files under .gitslice/")
	}
	if DetectStandaloneTemplate("templates/v1-legacy.yaml", []byte("version: 1\naction:\n  bash:\n    run: echo hi\n")) {
		t.Fatal("expected DetectStandaloneTemplate to ignore legacy v1 template without kind: template")
	}

	res := ValidateFile("templates/go-test.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, validTmpl, Options{IncludeParsed: true})
	if !res.GetValid() {
		t.Fatalf("expected valid standalone template (warnings only), got issues: %+v", res.GetIssues())
	}
	if res.GetKind() != configv2.ConfigKind_CONFIG_KIND_TEMPLATE {
		t.Fatalf("kind = %v, want CONFIG_KIND_TEMPLATE", res.GetKind())
	}
	if res.GetTemplate() == nil || res.GetTemplate().GetKind() != "template" || res.GetTemplate().GetOutputs()["coverage"] == nil {
		t.Fatalf("unexpected parsed template proto: %+v", res.GetTemplate())
	}
	if len(res.GetIssues()) != 1 || res.GetIssues()[0].GetCode() != CodeUnwritableCachePath || res.GetIssues()[0].GetSeverity() != configv2.ValidationSeverity_VALIDATION_SEVERITY_WARNING {
		t.Fatalf("expected 1 unwritable_cache_path warning, got %+v", res.GetIssues())
	}

	// Standalone template with forbidden on: field fails validation.
	badTmpl := []byte(`version: 2
kind: template
on: [push]
runs_on: hosted
bash:
  run: echo nope
`)
	badRes := ValidateTemplateFile("templates/bad.yaml", badTmpl, Options{})
	if badRes.GetValid() || len(badRes.GetIssues()) == 0 {
		t.Fatalf("expected invalid standalone template with on:, got %+v", badRes)
	}

	// .gitslice/workflows/build.yaml with /root cache path on hosted bash emits warning while staying valid.
	wfYAML := []byte(`version: 2
on: [push]
runs_on: hosted
bash:
  runtime: go
  caches:
    - key: go-v2
      paths: [/root/.cache/go-build]
  run: go build ./...
`)
	wfRes := ValidateFile(".gitslice/workflows/build.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, wfYAML, Options{})
	if !wfRes.GetValid() {
		t.Fatalf("expected valid workflow with warning, got %+v", wfRes.GetIssues())
	}
	foundWarn := false
	for _, iss := range wfRes.GetIssues() {
		if iss.GetCode() == CodeUnwritableCachePath && strings.Contains(iss.GetMessage(), "/root/.cache/go-build") {
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Fatalf("expected unwritable_cache_path warning on workflow, got %+v", wfRes.GetIssues())
	}
}

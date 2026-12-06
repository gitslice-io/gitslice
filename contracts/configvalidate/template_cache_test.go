package configvalidate

import (
	"strings"
	"testing"

	configv1 "gitslice.io/gitslice/proto/config/v1"
)

func TestValidateStandaloneTemplateAndCacheRootWarning(t *testing.T) {
	validTmpl := []byte(`version: 1
description: Build and test Go service
inputs:
  dir: { type: string, default: "." }
action:
  bash:
    runtime: go
    cache:
      - key: go-v1
        paths: [/root/.cache/go-build, .cache/go-mod]
    run: go test ./...
`)
	if !DetectStandaloneTemplate("templates/go-test.yaml", validTmpl) {
		t.Fatal("expected DetectStandaloneTemplate to detect templates/go-test.yaml")
	}
	if DetectStandaloneTemplate(".gitslice/automations.yaml", validTmpl) {
		t.Fatal("expected DetectStandaloneTemplate to ignore files under .gitslice/")
	}

	res := ValidateFile("templates/go-test.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, validTmpl, Options{IncludeParsed: true})
	if !res.GetValid() {
		t.Fatalf("expected valid standalone template (warnings only), got issues: %+v", res.GetIssues())
	}
	if len(res.GetIssues()) != 1 || res.GetIssues()[0].GetCode() != CodeUnwritableCachePath || res.GetIssues()[0].GetSeverity() != configv1.ValidationSeverity_VALIDATION_SEVERITY_WARNING {
		t.Fatalf("expected 1 unwritable_cache_path warning, got %+v", res.GetIssues())
	}

	// Standalone template with forbidden on: field fails validation.
	badTmpl := []byte(`version: 1
on: [push]
action:
  bash:
    run: echo nope
`)
	badRes := ValidateTemplateFile("templates/bad.yaml", badTmpl, Options{})
	if badRes.GetValid() || len(badRes.GetIssues()) == 0 {
		t.Fatalf("expected invalid standalone template with on:, got %+v", badRes)
	}

	// Regular .gitslice/automations.yaml with /root cache path emits warning while staying valid.
	autoYAML := []byte(`version: 1
automations:
  build:
    on: [push]
    action:
      bash:
        runtime: go
        cache:
          - key: go-v1
            paths: [/root/.cache/go-build]
        run: go build ./...
`)
	autoRes := ValidateFile(".gitslice/automations.yaml", configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS, autoYAML, Options{})
	if !autoRes.GetValid() {
		t.Fatalf("expected valid automations.yaml with warning, got %+v", autoRes.GetIssues())
	}
	foundWarn := false
	for _, iss := range autoRes.GetIssues() {
		if iss.GetCode() == CodeUnwritableCachePath && strings.Contains(iss.GetMessage(), "/root/.cache/go-build") {
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Fatalf("expected unwritable_cache_path warning on automations.yaml, got %+v", autoRes.GetIssues())
	}
}

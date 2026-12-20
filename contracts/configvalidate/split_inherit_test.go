package configvalidate

import (
	"testing"

	configv1 "gitslice.io/gitslice/proto/config/v1"
)

func TestValidateFilesSplitInheritsSiblingConfigDefaultsAndServices(t *testing.T) {
	resp := ValidateFiles([]*configv1.ConfigFileInput{
		{
			Path: ".gitslice/config.yaml",
			Content: []byte(`version: 1
defaults:
  runs_on: [ci]
  image: node:22
  checkout: folder
  exclude: [turbo/packages/db/src/migrations/meta]
services:
  postgres:
    image: postgres:16
`),
		},
		{
			Path: ".gitslice/automations/db.yaml",
			Content: []byte(`version: 1
automations:
  test-migrate:
    on: [changeset.created, changeset.updated]
    action:
      bash:
        services: [postgres]
        run: pnpm test:migrate
`),
		},
	}, Options{IncludeParsed: true})
	if !resp.GetValid() || resp.GetErrorCount() != 0 {
		t.Fatalf("ValidateFiles() valid=%v errors=%d issues=%+v", resp.GetValid(), resp.GetErrorCount(), resp.GetIssues())
	}
	if len(resp.GetFiles()) != 2 {
		t.Fatalf("files count = %d, want 2", len(resp.GetFiles()))
	}
	var splitRes *configv1.FileValidationResult
	for _, f := range resp.GetFiles() {
		if f.GetPath() == ".gitslice/automations/db.yaml" {
			splitRes = f
		}
	}
	if splitRes == nil || splitRes.GetAutomations() == nil {
		t.Fatalf("missing parsed split automations result: %+v", splitRes)
	}
	bash := splitRes.GetAutomations().GetAutomations()["test-migrate"].GetAction().GetBash()
	if bash == nil {
		t.Fatal("missing test-migrate bash proto")
	}
	if len(bash.GetExclude()) != 1 || bash.GetExclude()[0] != "turbo/packages/db/src/migrations/meta" {
		t.Fatalf("bash.Exclude = %v, want inherited exclude", bash.GetExclude())
	}
	if len(bash.GetServices()) != 1 || bash.GetServices()[0] != "postgres" {
		t.Fatalf("bash.Services = %v, want [postgres]", bash.GetServices())
	}
}

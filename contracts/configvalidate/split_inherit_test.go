package configvalidate

import (
	"testing"

	configv2 "gitslice.io/gitslice/proto/config/v2"
)

func TestValidateFilesWorkflowInheritsSiblingConfigDefaultsAndServices(t *testing.T) {
	resp := ValidateFiles([]*configv2.ConfigFileInput{
		{
			Path: ".gitslice/config.yaml",
			Content: []byte(`version: 2
defaults:
  runs_on: pool
  container:
    image: node:22
  checkout: folder
  exclude: [turbo/packages/db/src/migrations/meta]
services:
  postgres:
    image: postgres:16
`),
		},
		{
			Path: ".gitslice/workflows/test-migrate.yaml",
			Content: []byte(`version: 2
inherit_defaults: true
on: [changeset]
checks:
  test-migrate:
    required: true
    from: workflow
bash:
  container:
    image: node:22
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
	var wfRes *configv2.FileValidationResult
	for _, f := range resp.GetFiles() {
		if f.GetPath() == ".gitslice/workflows/test-migrate.yaml" {
			wfRes = f
		}
	}
	if wfRes == nil || wfRes.GetWorkflow() == nil {
		t.Fatalf("missing parsed workflow result: %+v", wfRes)
	}
	bash := wfRes.GetWorkflow().GetExecution().GetBash()
	if bash == nil {
		t.Fatal("missing test-migrate bash proto")
	}
	if len(bash.GetExclude()) != 1 || bash.GetExclude()[0] != "turbo/packages/db/src/migrations/meta" {
		t.Fatalf("bash.Exclude = %v, want inherited exclude", bash.GetExclude())
	}
	if len(bash.GetContainer().GetServices()) != 1 || bash.GetContainer().GetServices()[0] != "postgres" {
		t.Fatalf("bash.Container.Services = %v, want [postgres]", bash.GetContainer().GetServices())
	}
}

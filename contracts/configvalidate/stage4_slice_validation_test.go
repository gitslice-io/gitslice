package configvalidate

import (
	"strings"
	"testing"

	configv1 "gitslice.io/gitslice/proto/config/v1"
)

func TestStage4ConfigValidateRejectsInvalidSliceBindings(t *testing.T) {
	cases := []struct {
		name    string
		path    string
		content string
		wantSub string
	}{
		{
			name: "checks with slice",
			path: "/acme/ops/.gitslice/config.yaml",
			content: `version: 1
checks:
  ci:
    slice: acme/checkout
    run: go test ./...
`,
			wantSub: "checks:",
		},
		{
			name: "required automation with slice",
			path: "/acme/ops/.gitslice/config.yaml",
			content: `version: 1
automations:
  gate:
    slice: acme/checkout
    on: [changeset.created]
    required: true
    action:
      bash:
        run: echo ok
`,
			wantSub: "required: true",
		},
		{
			name: "workflow checkout account with slice",
			path: "/acme/ops/.gitslice/workflows/deploy.yaml",
			content: `version: 1
slice: acme/checkout
on: [push]
action:
  bash:
    checkout: account
    run: echo ok
`,
			wantSub: "checkout: account",
		},
		{
			name: "workflow conflicting agent slice",
			path: "/acme/ops/.gitslice/workflows/agent.yaml",
			content: `version: 1
slice: acme/checkout
on: [manual]
action:
  agent:
    runs_on: [agent-box]
    slice: acme/payments
    prompt: "hello"
`,
			wantSub: "conflicts with action.agent.slice",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := ValidateFile(tc.path, configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, []byte(tc.content), Options{})
			if res.GetValid() {
				t.Fatalf("expected invalid validation result for %s", tc.name)
			}
			found := false
			for _, iss := range res.GetIssues() {
				if strings.Contains(iss.GetMessage(), tc.wantSub) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected issue containing %q, got %+v", tc.wantSub, res.GetIssues())
			}
		})
	}
}

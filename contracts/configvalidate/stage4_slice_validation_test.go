package configvalidate

import (
	"strings"
	"testing"

	configv2 "gitslice.io/gitslice/proto/config/v2"
)

func TestStage4ConfigValidateRejectsInvalidSliceBindings(t *testing.T) {
	cases := []struct {
		name    string
		path    string
		content string
		wantSub string
	}{
		{
			name: "checks shorthand rejects slice field",
			path: "/acme/ops/.gitslice/config.yaml",
			content: `version: 2
checks:
  ci:
    slice: acme/checkout
    runs_on: hosted
    run: go test ./...
`,
			wantSub: "field slice not found",
		},
		{
			name: "slice-bound workflow cannot declare checks",
			path: "/acme/ops/.gitslice/workflows/gate.yaml",
			content: `version: 2
slice: acme/checkout
on: [changeset]
checks:
  gate:
    required: true
    from: workflow
runs_on: hosted
bash:
  run: echo ok
`,
			wantSub: "slice-bound workflows cannot declare required patchset checks",
		},
		{
			name: "cross-account slice binding rejected",
			path: "/acme/ops/.gitslice/workflows/deploy.yaml",
			content: `version: 2
slice: other/checkout
on: [push]
runs_on: hosted
bash:
  checkout: folder
  run: echo ok
`,
			wantSub: "crosses account boundary",
		},
		{
			name: "partial pre-submit trigger cannot declare required check",
			path: "/acme/ops/.gitslice/workflows/partial.yaml",
			content: `version: 2
on: [changeset.created]
checks:
  lint:
    required: true
    from: workflow
runs_on: hosted
bash:
  run: echo ok
`,
			wantSub: "required checks must trigger on 'changeset'",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := ValidateFile(tc.path, configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, []byte(tc.content), Options{})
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

package configvalidate

import (
	"os"
	"path/filepath"
	"testing"

	configv1 "gitslice.io/gitslice/proto/config/v1"
)

func TestValidateOwnersAgentGovernancePolicies(t *testing.T) {
	src := []byte(`version: 1
require_human_review_for_agents: true
protect_agent_harness: true
owners:
  - paths: ["api/**"]
    owners: ["@acme/api", "alice"]
    require: 1
    require_human_review_for_agents: true
`)
	res := ValidateFile("/acme/app/.gitslice/owners.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, src, Options{IncludeParsed: true})
	if !res.GetValid() {
		t.Fatalf("expected valid owners.yaml with governance policies, issues: %+v", res.GetIssues())
	}
	parsed := res.GetOwners()
	if parsed == nil {
		t.Fatal("expected parsed OwnersFile proto")
	}
	if !parsed.GetRequireHumanReviewForAgents() {
		t.Fatal("expected parsed RequireHumanReviewForAgents = true")
	}
	if !parsed.GetProtectAgentHarness() {
		t.Fatal("expected parsed ProtectAgentHarness = true")
	}
	if len(parsed.GetOwners()) != 1 || !parsed.GetOwners()[0].GetRequireHumanReviewForAgents() {
		t.Fatalf("expected rule[0].RequireHumanReviewForAgents = true, got %+v", parsed.GetOwners())
	}

	// Governance-only owners.yaml (no owners rules) validates cleanly.
	govOnly := []byte("version: 1\nrequire_human_review_for_agents: true\nprotect_agent_harness: true\n")
	resGov := ValidateFile("/acme/app/.gitslice/owners.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, govOnly, Options{IncludeParsed: true})
	if !resGov.GetValid() || !resGov.GetOwners().GetRequireHumanReviewForAgents() || !resGov.GetOwners().GetProtectAgentHarness() {
		t.Fatalf("expected governance-only owners.yaml to validate cleanly, got %+v", resGov)
	}

	// Invalid types and unknown fields must fail validation.
	badCases := []struct {
		name     string
		yaml     string
		wantCode string
	}{
		{
			name:     "string require_human_review_for_agents",
			yaml:     "version: 1\nrequire_human_review_for_agents: \"yes\"\n",
			wantCode: CodeSyntaxError,
		},
		{
			name:     "number protect_agent_harness",
			yaml:     "version: 1\nprotect_agent_harness: 1\n",
			wantCode: CodeSyntaxError,
		},
		{
			name:     "invalid rule require_human_review_for_agents",
			yaml:     "version: 1\nowners:\n  - paths: [\"api/**\"]\n    owners: [\"alice\"]\n    require_human_review_for_agents: \"true\"\n",
			wantCode: CodeSyntaxError,
		},
		{
			name:     "typo unknown governance key",
			yaml:     "version: 1\nprotect_harness: true\n",
			wantCode: CodeUnknownField,
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			r := ValidateFile("/acme/app/.gitslice/owners.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, []byte(tc.yaml), Options{})
			if r.GetValid() {
				t.Fatalf("expected invalid result for %s", tc.name)
			}
			if len(r.GetIssues()) == 0 {
				t.Fatalf("expected validation issue for %s", tc.name)
			}
			if got := r.GetIssues()[0].GetCode(); got != tc.wantCode {
				t.Fatalf("issue code = %q, want %q (msg: %s)", got, tc.wantCode, r.GetIssues()[0].GetMessage())
			}
		})
	}
}

func TestValidateContextReflectStandaloneTemplate(t *testing.T) {
	p := filepath.Join("..", "..", "automations", "context-reflect.yaml")
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	if !DetectStandaloneTemplate("automations/context-reflect.yaml", data) {
		t.Fatal("expected DetectStandaloneTemplate to recognize automations/context-reflect.yaml")
	}
	res := ValidateFile("automations/context-reflect.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, data, Options{IncludeParsed: true})
	if !res.GetValid() {
		t.Fatalf("expected valid context-reflect.yaml template, issues: %+v", res.GetIssues())
	}
	if res.GetEntryCount() != 1 || len(res.GetEntries()) != 1 || res.GetEntries()[0] != "context-reflect" {
		t.Fatalf("unexpected template entries: %+v", res.GetEntries())
	}
}

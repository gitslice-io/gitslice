package owners

import (
	"reflect"
	"testing"
)

func TestUnifiedConfigParseAndDualReadLookup(t *testing.T) {
	// Sequence shorthand in config.yaml
	seqDoc := []byte(`version: 1
owners:
  - paths: ["api/**"]
    owners: ["alice", "@acme/api"]
    require: 2
hooks: []
`)
	f, present, err := ParseConfig("/acme/app", seqDoc)
	if err != nil || !present || f == nil {
		t.Fatalf("ParseConfig(seq) = (%v, %v, %v)", f, present, err)
	}
	if len(f.Rules) != 1 || f.Rules[0].Require != 2 || !reflect.DeepEqual(f.Rules[0].Owners, []string{"alice", "@acme/api"}) {
		t.Fatalf("unexpected seq rules: %+v", f.Rules)
	}

	// Mapping form with guardrails
	mapDoc := []byte(`version: 1
owners:
  require_human_review_for_agents: true
  protect_agent_harness: true
  rules:
    - paths: ["**"]
      owners: ["slices"]
`)
	fMap, present, err := ParseConfig("/acme/app", mapDoc)
	if err != nil || !present || fMap == nil {
		t.Fatalf("ParseConfig(map) = (%v, %v, %v)", fMap, present, err)
	}
	if !fMap.RequireHumanReviewForAgents || !fMap.ProtectAgentHarness || len(fMap.Rules) != 1 {
		t.Fatalf("unexpected map file: %+v", fMap)
	}
	if !fMap.IsProtectedAgentHarness("/acme/app/.gitslice/config.yaml") {
		t.Fatal("expected .gitslice/config.yaml to be protected when protect_agent_harness is true")
	}
	if !fMap.IsProtectedAgentHarness("/acme/app/.gitslice/automations/deploy.yaml") {
		t.Fatal("expected .gitslice/automations/*.yaml to be protected when protect_agent_harness is true")
	}

	// Absent owners section returns present=false
	fNone, present, err := ParseConfig("/acme/app", []byte("version: 1\nhooks: []\n"))
	if err != nil || present || fNone != nil {
		t.Fatalf("ParseConfig(absent) = (%v, %v, %v), want (nil, false, nil)", fNone, present, err)
	}

	// Dual-read Lookup prefers config.yaml over legacy owners.yaml in same dir, falls back in unmigrated dirs.
	files := map[string]string{
		"/acme/.gitslice/owners.yaml":     "version: 1\nowners:\n  - paths: [\"**\"]\n    owners: [\"legacy-root\"]\n",
		"/acme/app/.gitslice/config.yaml": "version: 1\nowners:\n  - paths: [\"**\"]\n    owners: [\"unified-app\"]\n",
		"/acme/app/.gitslice/owners.yaml": "version: 1\nowners:\n  - paths: [\"**\"]\n    owners: [\"shadowed-legacy\"]\n",
	}
	read := func(p string) ([]byte, bool, error) {
		v, ok := files[p]
		return []byte(v), ok, nil
	}

	m, ok, err := LookupMatch("/acme/app/main.go", read)
	if err != nil || !ok || m.ConfigPath != "/acme/app/.gitslice/config.yaml" || !reflect.DeepEqual(m.Rule.Owners, []string{"unified-app"}) {
		t.Fatalf("LookupMatch(unified) = (%+v, %v, %v)", m, ok, err)
	}
	m2, ok, err := LookupMatch("/acme/lib/main.go", read)
	if err != nil || !ok || m2.ConfigPath != "/acme/.gitslice/owners.yaml" || !reflect.DeepEqual(m2.Rule.Owners, []string{"legacy-root"}) {
		t.Fatalf("LookupMatch(legacy fallback) = (%+v, %v, %v)", m2, ok, err)
	}
}

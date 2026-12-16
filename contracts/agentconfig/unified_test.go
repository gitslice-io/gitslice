package agentconfig

import (
	"context"
	"testing"
)

func TestUnifiedConfigParseAndDualReadResolver(t *testing.T) {
	doc := []byte(`version: 1
agent:
  guides: ["docs/arch.md"]
  harnesses: [claude, codex]
  verify:
    - name: test
      run: "go test ./..."
  mcp:
    enabled: true
    endpoint: stdio
`)
	f, present, err := ParseConfig("/acme/app", doc)
	if err != nil || !present || f == nil || len(f.Guides) != 1 || f.MCP == nil || !f.MCP.Enabled {
		t.Fatalf("ParseConfig = (%+v, %v, %v)", f, present, err)
	}

	if fNone, ok, err := ParseConfig("/acme/app", []byte("version: 1\nowners: []\n")); err != nil || ok || fNone != nil {
		t.Fatalf("ParseConfig(absent) = (%+v, %v, %v)", fNone, ok, err)
	}

	files := map[string]string{
		"/acme/app/.gitslice/config.yaml": string(doc),
		"/acme/.gitslice/agent.yaml":      "version: 1\nguides: [\"ROOT.md\"]\n",
	}
	resolver := NewResolver(func(_ context.Context, _, p string) ([]byte, bool, error) {
		v, ok := files[p]
		return []byte(v), ok, nil
	})
	cfgPath, got, ok, err := resolver.Nearest(context.Background(), "t1", "acme", "/acme/app/main.go")
	if err != nil || !ok || cfgPath != "/acme/app/.gitslice/config.yaml" || got.Guides[0] != "docs/arch.md" {
		t.Fatalf("Nearest(unified) = (%q, %+v, %v, %v)", cfgPath, got, ok, err)
	}
	cfgPath2, got2, ok, err := resolver.Nearest(context.Background(), "t1", "acme", "/acme/other/main.go")
	if err != nil || !ok || cfgPath2 != "/acme/.gitslice/agent.yaml" || got2.Guides[0] != "ROOT.md" {
		t.Fatalf("Nearest(legacy) = (%q, %+v, %v, %v)", cfgPath2, got2, ok, err)
	}
}

package fileschema

import (
	"context"
	"testing"
)

func TestUnifiedConfigParseAndDualReadResolver(t *testing.T) {
	seqDoc := []byte(`version: 1
schemas:
  - paths: ["specs/*.yaml"]
    schema: "schemas/spec.schema.json"
`)
	cfg, present, err := ParseUnifiedConfig(seqDoc)
	if err != nil || !present || cfg == nil || len(cfg.Rules) != 1 || cfg.Rules[0].Schema != "schemas/spec.schema.json" {
		t.Fatalf("ParseUnifiedConfig(seq) = (%+v, %v, %v)", cfg, present, err)
	}

	mapDoc := []byte(`version: 1
schemas:
  rules:
    - paths: ["docs/*.md"]
      frontmatter_schema: "schemas/doc.schema.json"
`)
	cfgMap, present, err := ParseUnifiedConfig(mapDoc)
	if err != nil || !present || cfgMap == nil || len(cfgMap.Rules) != 1 || cfgMap.Rules[0].FrontmatterSchema != "schemas/doc.schema.json" {
		t.Fatalf("ParseUnifiedConfig(map) = (%+v, %v, %v)", cfgMap, present, err)
	}

	if fNone, ok, err := ParseUnifiedConfig([]byte("version: 1\nowners: []\n")); err != nil || ok || fNone != nil {
		t.Fatalf("ParseUnifiedConfig(absent) = (%+v, %v, %v)", fNone, ok, err)
	}

	files := map[string]string{
		"/acme/app/.gitslice/config.yaml": string(seqDoc),
		"/acme/.gitslice/schemas.yaml":    "version: 1\nrules:\n  - paths: [\"*.json\"]\n    schema: \"root.schema.json\"\n",
	}
	resolver := NewResolver(func(_ context.Context, _, p string) ([]byte, bool, error) {
		v, ok := files[p]
		return []byte(v), ok, nil
	})
	cfgPath, got, ok, err := resolver.Nearest(context.Background(), "t1", "acme", "/acme/app/specs/a.yaml")
	if err != nil || !ok || cfgPath != "/acme/app/.gitslice/config.yaml" || got.Rules[0].Schema != "schemas/spec.schema.json" {
		t.Fatalf("Nearest(unified) = (%q, %+v, %v, %v)", cfgPath, got, ok, err)
	}
	cfgPath2, got2, ok, err := resolver.Nearest(context.Background(), "t1", "acme", "/acme/other/a.json")
	if err != nil || !ok || cfgPath2 != "/acme/.gitslice/schemas.yaml" || got2.Rules[0].Schema != "root.schema.json" {
		t.Fatalf("Nearest(legacy) = (%q, %+v, %v, %v)", cfgPath2, got2, ok, err)
	}
}

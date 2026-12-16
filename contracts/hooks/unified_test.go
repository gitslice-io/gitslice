package hooks

import (
	"context"
	"testing"
)

func TestUnifiedConfigParseAndDualReadResolver(t *testing.T) {
	doc := []byte(`version: 1
hooks:
  - name: format-go
    events: [pre-create, pre-modify]
    paths: ["**/*.go"]
    run: "gofmt -w $GS_CHANGED_FILES"
    autofix: true
`)
	f, present, err := ParseConfig("/acme/app", doc)
	if err != nil || !present || f == nil || len(f.Hooks) != 1 || f.Hooks[0].Name != "format-go" {
		t.Fatalf("ParseConfig(seq) = (%+v, %v, %v)", f, present, err)
	}

	if fNone, ok, err := ParseConfig("/acme/app", []byte("version: 1\nowners: []\n")); err != nil || ok || fNone != nil {
		t.Fatalf("ParseConfig(absent) = (%+v, %v, %v)", fNone, ok, err)
	}

	files := map[string]string{
		"/acme/.gitslice/hooks.yaml":      "version: 1\nhooks:\n  - name: legacy-root\n    run: true\n",
		"/acme/app/.gitslice/config.yaml": string(doc),
	}
	resolver := NewResolver(func(_ context.Context, _, p string) ([]byte, bool, error) {
		v, ok := files[p]
		return []byte(v), ok, nil
	})
	cfgPath, got, ok, err := resolver.Nearest(context.Background(), "t1", "acme", "/acme/app/main.go")
	if err != nil || !ok || cfgPath != "/acme/app/.gitslice/config.yaml" || got.Hooks[0].Name != "format-go" {
		t.Fatalf("Nearest(unified) = (%q, %+v, %v, %v)", cfgPath, got, ok, err)
	}
	cfgPath2, got2, ok, err := resolver.Nearest(context.Background(), "t1", "acme", "/acme/other/main.go")
	if err != nil || !ok || cfgPath2 != "/acme/.gitslice/hooks.yaml" || got2.Hooks[0].Name != "legacy-root" {
		t.Fatalf("Nearest(legacy) = (%q, %+v, %v, %v)", cfgPath2, got2, ok, err)
	}
}

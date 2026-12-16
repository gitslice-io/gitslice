package cachecfg

import (
	"context"
	"testing"
)

func TestUnifiedConfigParseAndDualReadLookup(t *testing.T) {
	seqDoc := []byte(`version: 1
cache:
  - name: cargo
    mount_path: target
    key: "rust-{{os}}-{{arch}}"
`)
	f, present, err := ParseConfig("/acme/app", seqDoc)
	if err != nil || !present || f == nil || len(f.Mounts) != 1 || f.Mounts[0].Name != "cargo" {
		t.Fatalf("ParseConfig(seq) = (%+v, %v, %v)", f, present, err)
	}

	mapDoc := []byte(`version: 1
cache:
  mounts:
    - name: node
      mount_path: node_modules
      key: "node-{{os}}-{{arch}}"
`)
	fMap, present, err := ParseConfig("/acme/app", mapDoc)
	if err != nil || !present || fMap == nil || len(fMap.Mounts) != 1 || fMap.Mounts[0].Name != "node" {
		t.Fatalf("ParseConfig(map) = (%+v, %v, %v)", fMap, present, err)
	}

	if fNone, ok, err := ParseConfig("/acme/app", []byte("version: 1\nhooks: []\n")); err != nil || ok || fNone != nil {
		t.Fatalf("ParseConfig(absent) = (%+v, %v, %v)", fNone, ok, err)
	}

	files := map[string]string{
		"/acme/app/.gitslice/config.yaml": string(mapDoc),
		"/acme/app/.gitslice/cache.yaml":  "version: 1\nmounts:\n  - name: legacy\n    mount_path: target\n    key: k\n",
	}
	resolver := NewResolver(func(_ context.Context, _, p string) ([]byte, bool, error) {
		v, ok := files[p]
		return []byte(v), ok, nil
	})
	got, ok, err := LookupWithResolver(context.Background(), resolver, "t1", "acme", "/acme/app/src/index.ts")
	if err != nil || !ok || len(got.Mounts) != 1 || got.Mounts[0].Name != "node" {
		t.Fatalf("LookupWithResolver(unified precedence) = (%+v, %v, %v)", got, ok, err)
	}
}

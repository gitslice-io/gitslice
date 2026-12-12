package configvalidate

import (
	"reflect"
	"testing"

	configv1 "gitslice.io/gitslice/proto/config/v1"
)

func TestValidateCacheConfigValidAndProto(t *testing.T) {
	src := []byte(`version: 1
mounts:
  - name: cargo-target
    mount_path: target
    key: "rust-{{os}}-{{arch}}-{{hash('Cargo.lock')}}"
    fallback_keys:
      - "rust-{{os}}-{{arch}}-"
    retention: 7d
    max_snapshots: 20
    write_on: [pass, manual]
  - name: node-modules
    mount_path: node_modules
    key: "pnpm-{{os}}-{{arch}}-{{hash('pnpm-lock.yaml')}}"
    fallback_keys:
      - "pnpm-{{os}}-{{arch}}-"
    retention: 14d
    max_snapshots: 10
`)

	res := ValidateFile("/acme/app/.gitslice/cache.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, src, Options{
		IncludeParsed: true,
	})
	if !res.GetValid() {
		t.Fatalf("expected valid cache.yaml, got issues: %+v", res.GetIssues())
	}
	if res.GetKind() != configv1.ConfigKind_CONFIG_KIND_CACHE {
		t.Fatalf("kind = %v, want CONFIG_KIND_CACHE", res.GetKind())
	}
	if !reflect.DeepEqual(res.GetEntries(), []string{"cargo-target", "node-modules"}) {
		t.Fatalf("entries = %v, want [cargo-target node-modules]", res.GetEntries())
	}
	parsed := res.GetCache()
	if parsed == nil || parsed.GetVersion() != 1 || parsed.GetDir() != "/acme/app" || len(parsed.GetMounts()) != 2 {
		t.Fatalf("unexpected parsed CacheFile: %+v", parsed)
	}
	m0 := parsed.GetMounts()[0]
	if m0.GetName() != "cargo-target" || m0.GetMountPath() != "target" || m0.GetRetentionSeconds() != 7*24*3600 || m0.GetMaxSnapshots() != 20 {
		t.Fatalf("unexpected first mount proto: %+v", m0)
	}
	if !reflect.DeepEqual(m0.GetWriteOn(), []string{"pass", "manual"}) {
		t.Fatalf("first mount write_on = %v", m0.GetWriteOn())
	}
}

func TestValidateCacheConfigInvalid(t *testing.T) {
	bad := []byte(`version: 1
mounts:
  - name: bad
    mount_path: ../escape
    key: "rust-{{os}}"
`)
	res := ValidateFile(".gitslice/cache.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, bad, Options{})
	if res.GetValid() {
		t.Fatal("expected invalid cache.yaml with path traversal")
	}
	if len(res.GetIssues()) != 1 || res.GetIssues()[0].GetCode() != CodeSchemaError {
		t.Fatalf("unexpected issues: %+v", res.GetIssues())
	}

	unknownField := []byte(`version: 1
mounts:
  - name: bad
    mount_path: target
    key: "rust-{{os}}"
    bogus: 123
`)
	res2 := ValidateFile(".gitslice/cache.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, unknownField, Options{})
	if res2.GetValid() {
		t.Fatal("expected invalid cache.yaml with unknown field")
	}
	if len(res2.GetIssues()) != 1 || res2.GetIssues()[0].GetCode() != CodeUnknownField {
		t.Fatalf("unexpected unknown field issues: %+v", res2.GetIssues())
	}
}

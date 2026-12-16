package cachecfg

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseValidRFC45ExampleAndDefaults(t *testing.T) {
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
    mount_path: web/node_modules/
    key: "pnpm-{{os}}-{{arch}}-{{hash(\"web/pnpm-lock.yaml\")}}"
    fallback_keys:
      - "pnpm-{{os}}-{{arch}}-"
    retention: 14d
    max_snapshots: 10

  - name: defaults-only
    mount_path: .cache/go
    key: "go-{{os}}-{{arch}}-{{hash('go.sum')}}"
`)
	f, err := Parse("/acme/app", src)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if f.Version != 1 || f.Dir != "/acme/app" || len(f.Mounts) != 3 {
		t.Fatalf("unexpected parsed file: %+v", f)
	}

	m0, ok := f.MountByName("cargo-target")
	if !ok {
		t.Fatalf("MountByName(cargo-target) not found")
	}
	if m0.MountPath != "target" || m0.Retention != 7*24*time.Hour || m0.MaxSnapshots != 20 {
		t.Fatalf("unexpected cargo-target mount: %+v", m0)
	}
	if !m0.AllowsWriteOn(WriteOnPass) || !m0.AllowsWriteOn(WriteOnManual) {
		t.Fatalf("expected cargo-target write_on [pass, manual], got %v", m0.WriteOn)
	}

	m1, ok := f.MountByName("node-modules")
	if !ok {
		t.Fatalf("MountByName(node-modules) not found")
	}
	if m1.MountPath != "web/node_modules" {
		t.Fatalf("MountPath = %q, want web/node_modules", m1.MountPath)
	}
	if m1.Retention != 14*24*time.Hour || m1.MaxSnapshots != 10 {
		t.Fatalf("unexpected node-modules mount: %+v", m1)
	}
	if !reflect.DeepEqual(m1.WriteOn, []WriteOn{WriteOnPass, WriteOnManual}) {
		t.Fatalf("default write_on = %v, want [pass manual]", m1.WriteOn)
	}
	if got := m1.ReferencedHashPaths(); !reflect.DeepEqual(got, []string{"web/pnpm-lock.yaml"}) {
		t.Fatalf("ReferencedHashPaths = %v", got)
	}

	m2, ok := f.MountByName("defaults-only")
	if !ok {
		t.Fatalf("MountByName(defaults-only) not found")
	}
	if m2.Retention != DefaultRetention {
		t.Fatalf("default retention = %v, want %v", m2.Retention, DefaultRetention)
	}
	if m2.MaxSnapshots != DefaultMaxSnapshots {
		t.Fatalf("default max_snapshots = %d, want %d", m2.MaxSnapshots, DefaultMaxSnapshots)
	}
}

func TestParseValidationErrors(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name:    "empty",
			yaml:    "   \n",
			wantErr: "empty config file",
		},
		{
			name:    "wrong version",
			yaml:    "version: 2\nmounts:\n  - name: a\n    mount_path: target\n    key: k\n",
			wantErr: "version must be 1",
		},
		{
			name:    "unknown field",
			yaml:    "version: 1\nextra: true\nmounts:\n  - name: a\n    mount_path: target\n    key: k\n",
			wantErr: "field extra not found",
		},
		{
			name:    "no mounts",
			yaml:    "version: 1\nmounts: []\n",
			wantErr: "at least one mount",
		},
		{
			name:    "duplicate mount name",
			yaml:    "version: 1\nmounts:\n  - name: target\n    mount_path: target\n    key: k1\n  - name: TARGET\n    mount_path: dist\n    key: k2\n",
			wantErr: "duplicate mount name",
		},
		{
			name:    "absolute mount path",
			yaml:    "version: 1\nmounts:\n  - name: a\n    mount_path: /etc/passwd\n    key: k\n",
			wantErr: "workspace-relative",
		},
		{
			name:    "windows drive mount path",
			yaml:    "version: 1\nmounts:\n  - name: a\n    mount_path: C:/target\n    key: k\n",
			wantErr: "workspace-relative",
		},
		{
			name:    "parent traversal mount path",
			yaml:    "version: 1\nmounts:\n  - name: a\n    mount_path: ../outside\n    key: k\n",
			wantErr: "traversal",
		},
		{
			name:    "mid traversal mount path",
			yaml:    "version: 1\nmounts:\n  - name: a\n    mount_path: foo/../bar\n    key: k\n",
			wantErr: "traversal",
		},
		{
			name:    "dot mount path",
			yaml:    "version: 1\nmounts:\n  - name: a\n    mount_path: .\n    key: k\n",
			wantErr: "traversal",
		},
		{
			name:    "backslash mount path",
			yaml:    "version: 1\nmounts:\n  - name: a\n    mount_path: foo\\bar\n    key: k\n",
			wantErr: "forward slashes",
		},
		{
			name:    "reserved .git mount path",
			yaml:    "version: 1\nmounts:\n  - name: a\n    mount_path: .git/objects\n    key: k\n",
			wantErr: "reserved directory",
		},
		{
			name:    "reserved .gitslice mount path",
			yaml:    "version: 1\nmounts:\n  - name: a\n    mount_path: .gitslice\n    key: k\n",
			wantErr: "reserved directory",
		},
		{
			name:    "overlapping mount paths",
			yaml:    "version: 1\nmounts:\n  - name: a\n    mount_path: target\n    key: k1\n  - name: b\n    mount_path: target/debug\n    key: k2\n",
			wantErr: "overlaps",
		},
		{
			name:    "invalid retention negative",
			yaml:    "version: 1\nmounts:\n  - name: a\n    mount_path: target\n    key: k\n    retention: -5h\n",
			wantErr: "must be positive",
		},
		{
			name:    "invalid retention zero",
			yaml:    "version: 1\nmounts:\n  - name: a\n    mount_path: target\n    key: k\n    retention: 0s\n",
			wantErr: "must be positive",
		},
		{
			name:    "invalid retention exceeds max",
			yaml:    "version: 1\nmounts:\n  - name: a\n    mount_path: target\n    key: k\n    retention: 400d\n",
			wantErr: "exceeds maximum",
		},
		{
			name:    "invalid max_snapshots zero",
			yaml:    "version: 1\nmounts:\n  - name: a\n    mount_path: target\n    key: k\n    max_snapshots: 0\n",
			wantErr: "max_snapshots must be between",
		},
		{
			name:    "invalid write_on value",
			yaml:    "version: 1\nmounts:\n  - name: a\n    mount_path: target\n    key: k\n    write_on: [pass, always]\n",
			wantErr: "subset of [pass, manual]",
		},
		{
			name:    "unsupported secret template expr",
			yaml:    "version: 1\nmounts:\n  - name: a\n    mount_path: target\n    key: \"rust-{{env('SECRET')}}\"\n",
			wantErr: "unsupported template expression",
		},
		{
			name:    "unclosed template expr",
			yaml:    "version: 1\nmounts:\n  - name: a\n    mount_path: target\n    key: \"rust-{{os\"\n",
			wantErr: "unclosed",
		},
		{
			name:    "hash path traversal",
			yaml:    "version: 1\nmounts:\n  - name: a\n    mount_path: target\n    key: \"rust-{{hash('../Cargo.lock')}}\"\n",
			wantErr: "traversal",
		},
		{
			name:    "hash absolute path",
			yaml:    "version: 1\nmounts:\n  - name: a\n    mount_path: target\n    key: \"rust-{{hash('/etc/hosts')}}\"\n",
			wantErr: "workspace-relative",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse("/acme/app", []byte(tc.yaml))
			if err == nil {
				t.Fatalf("Parse succeeded, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Parse error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestExpandKeyDeterministic(t *testing.T) {
	ctx := KeyContext{
		OS:   "linux",
		Arch: "amd64",
		FileHashes: map[string]string{
			"Cargo.lock":         "deadbeef01",
			"web/pnpm-lock.yaml": "cafebabe02",
		},
	}
	got, err := ExpandKey("rust-{{os}}-{{arch}}-{{hash('Cargo.lock')}}", ctx)
	if err != nil {
		t.Fatalf("ExpandKey: %v", err)
	}
	if want := "rust-linux-amd64-deadbeef01"; got != want {
		t.Fatalf("ExpandKey = %q, want %q", got, want)
	}

	// Deterministic across repeated calls and with whitespace inside braces.
	got2, err := ExpandKey("rust-{{ os }}-{{ arch }}-{{ hash(\"web/pnpm-lock.yaml\") }}", ctx)
	if err != nil {
		t.Fatalf("ExpandKey(spaced): %v", err)
	}
	if want := "rust-linux-amd64-cafebabe02"; got2 != want {
		t.Fatalf("ExpandKey(spaced) = %q, want %q", got2, want)
	}

	// Missing hash returns error.
	if _, err := ExpandKey("rust-{{hash('missing.lock')}}", ctx); err == nil {
		t.Fatal("expected error for missing file hash")
	}

	// Missing OS returns error.
	if _, err := ExpandKey("rust-{{os}}", KeyContext{Arch: "amd64"}); err == nil {
		t.Fatal("expected error for empty OS")
	}

	// Invalid characters in substituted value rejected.
	if _, err := ExpandKey("rust-{{os}}", KeyContext{OS: "linux\npoison"}); err == nil {
		t.Fatal("expected error for newline in OS")
	}
}

func TestParseDuration(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"30m", 30 * time.Minute},
		{"24h", 24 * time.Hour},
		{"7d", 7 * 24 * time.Hour},
		{"1d12h", 36 * time.Hour},
		{"2w", 14 * 24 * time.Hour},
		{"1w2d3h", (9*24 + 3) * time.Hour},
	}
	for _, tc := range cases {
		got, err := ParseDuration(tc.in)
		if err != nil {
			t.Fatalf("ParseDuration(%q): %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("ParseDuration(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestResolverLookup(t *testing.T) {
	cfg := []byte("version: 1\ncache:\n  mounts:\n    - name: cargo\n      mount_path: target\n      key: rust-{{os}}-{{arch}}\n")
	resolver := NewResolver(func(_ context.Context, _, p string) ([]byte, bool, error) {
		if p == "/acme/app/.gitslice/config.yaml" {
			return cfg, true, nil
		}
		return nil, false, nil
	})
	f, ok, err := LookupWithResolver(context.Background(), resolver, "tree1", "acme", "/acme/app/crates/foo/Cargo.toml")
	if err != nil || !ok || f == nil {
		t.Fatalf("LookupWithResolver = (%v, %v, %v), want found", f, ok, err)
	}
	if f.Dir != "/acme/app" || len(f.Mounts) != 1 || f.Mounts[0].Name != "cargo" {
		t.Fatalf("unexpected resolved file: %+v", f)
	}
}

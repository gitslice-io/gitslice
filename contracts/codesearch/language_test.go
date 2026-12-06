package codesearch

import "testing"

func TestDetectLanguage(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{"/acme/app/main.go", "Go"},
		{"/acme/app/go.mod", "Go"},
		{"/acme/app/web/App.tsx", "TypeScript"},
		{"/acme/app/web/index.mjs", "JavaScript"},
		{"/acme/app/scripts/run.py", "Python"},
		{"/acme/app/crates/lib.rs", "Rust"},
		{"/acme/app/proto/core.proto", "Protobuf"},
		{"/acme/app/Dockerfile.ci", "Dockerfile"},
		{"/acme/app/Makefile", "Makefile"},
		{"/acme/app/unknown.xyz", "Other"},
	}
	for _, tc := range cases {
		if got := DetectLanguage(tc.path); got != tc.want {
			t.Errorf("DetectLanguage(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestIsGuideFile(t *testing.T) {
	yes := []string{
		"/acme/AGENTS.md",
		"/acme/sub/CLAUDE.md",
		"/acme/README.md",
		"/acme/readme.md",
		"/acme/.gitslice/checks.yaml",
		"/acme/sub/.gitslice/hooks.yaml",
	}
	for _, p := range yes {
		if !IsGuideFile(p) {
			t.Errorf("IsGuideFile(%q) = false, want true", p)
		}
	}
	no := []string{
		"/acme/main.go",
		"/acme/docs/guide.md",
		"/acme/.gitslice-backup/foo.yaml",
	}
	for _, p := range no {
		if IsGuideFile(p) {
			t.Errorf("IsGuideFile(%q) = true, want false", p)
		}
	}
}

func TestDefaultIgnoreAndBinaryDetection(t *testing.T) {
	if !IsDefaultIgnoredPath("node_modules/react/index.js") {
		t.Error("expected node_modules path to be ignored")
	}
	if !IsDefaultIgnoredPath("web/dist/bundle.min.js") {
		t.Error("expected dist/min.js to be ignored")
	}
	if !IsDefaultIgnoredPath("pnpm-lock.yaml") {
		t.Error("expected pnpm-lock.yaml to be ignored")
	}
	if IsDefaultIgnoredPath("internal/mcpserver/tools.go") {
		t.Error("unexpected ignore on normal Go file")
	}
	if !IsLikelyBinaryPath("/acme/logo.png") || !IsLikelyBinaryPath("/acme/app.wasm") {
		t.Error("expected binary extension detection")
	}
	if IsLikelyBinaryPath("/acme/main.go") || IsLikelyBinaryPath("/acme/icon.svg") {
		t.Error("expected text files not marked binary")
	}
}

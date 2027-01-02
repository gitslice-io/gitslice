package typescript_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"gitslice.io/gitslice/build/cache"
	"gitslice.io/gitslice/build/engine"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
	"gitslice.io/gitslice/build/lang/typescript"
	"gitslice.io/gitslice/build/workspace"
)

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestTypeScriptRealToolchainSoundness(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("npm not installed")
	}
	ws := t.TempDir()
	writeFile(t, ws, "packages/lib/package.json", `{"name":"local-lib","version":"1.0.0"}`)
	writeFile(t, ws, "packages/lib/index.js", `module.exports = { factor: () => 2 };`+"\n")
	writeFile(t, ws, "packages/app/package.json", `{
  "name": "local-app",
  "version": "1.0.0",
  "dependencies": { "local-lib": "file:../lib" },
  "scripts": { "test": "node --test" }
}`)
	writeFile(t, ws, "packages/app/helper.cjs", `module.exports = { offset: 1 };`+"\n")
	writeFile(t, ws, "packages/app/cfg.json", `{"want": 5}`+"\n")
	writeFile(t, ws, "packages/app/app.test.js", `const test = require('node:test');
const assert = require('node:assert/strict');
const lib = require('../lib/index.js');
const helper = require('./helper.cjs');
const cfg = require('./cfg.json');
test('all js inputs', () => {
  assert.equal(lib.factor() * 2 + helper.offset, cfg.want);
});
`)

	reg := lang.NewRegistry(typescript.New())
	store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatal(err)
	}
	eng := engine.New(reg, workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	run := func() *engine.RunResult {
		t.Helper()
		res, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "local",
			Languages:     []string{"ts"},
			Tier:          1,
			Strict:        true,
		})
		if err != nil {
			t.Fatalf("RunBuild: %v", err)
		}
		return res
	}

	if s := run(); s.Report.Summary.Status != "passed" {
		t.Fatalf("initial JS build failed: %+v", s.Report)
	}

	// 1. Mutate .cjs file -> MUST fail.
	writeFile(t, ws, "packages/app/helper.cjs", `module.exports = { offset: 99 };`+"\n")
	if s := run(); s.Report.Summary.Status == "passed" {
		t.Fatalf("FALSE PASS after mutating helper.cjs: %+v", s.Report)
	}
	writeFile(t, ws, "packages/app/helper.cjs", `module.exports = { offset: 1 };`+"\n")

	// 2. Mutate cfg.json -> MUST fail.
	writeFile(t, ws, "packages/app/cfg.json", `{"want": 999}`+"\n")
	if s := run(); s.Report.Summary.Status == "passed" {
		t.Fatalf("FALSE PASS after mutating cfg.json: %+v", s.Report)
	}
	writeFile(t, ws, "packages/app/cfg.json", `{"want": 5}`+"\n")

	// 3. Mutate pure-JS workspace dep packages/lib/index.js -> MUST fail.
	writeFile(t, ws, "packages/lib/index.js", `module.exports = { factor: () => 99 };`+"\n")
	if s := run(); s.Report.Summary.Status == "passed" {
		t.Fatalf("FALSE PASS after mutating pure-JS workspace dep: %+v", s.Report)
	}
}

func TestInvalidTestScriptsWithSources(t *testing.T) {
	for _, raw := range []string{`{"scripts":{"test":42}}`, `{"scripts":{"test:spec":[]}}`, `{"scripts":null}`} {
		t.Run(raw, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, root, "web/package.json", raw)
			writeFile(t, root, "web/index.js", "module.exports = 1\n")
			store, err := cache.OpenDiskStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			eng := engine.New(lang.NewRegistry(typescript.New()), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
			r, err := eng.RunBuild(context.Background(), engine.RunOptions{
				WorkspaceRoot: root, Account: "demo", Tier: 1, Strict: true,
				Kinds: []graph.TargetKind{graph.KindTest}, AffectedOnly: true, ChangedPaths: []string{"web/index.js"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if r.Plan.ByAddr["//demo/web:manifest"] == nil || r.Report.Summary.Status != "failed" || r.Report.Summary.RequiredChecks != 1 {
				t.Fatalf("invalid test definition escaped validation: %+v", r.Report.Summary)
			}
		})
	}
}

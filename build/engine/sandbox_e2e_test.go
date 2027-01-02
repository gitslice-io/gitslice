package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"gitslice.io/gitslice/build/cache"
	"gitslice.io/gitslice/build/engine"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/lang/all"
	"gitslice.io/gitslice/build/workspace"
)

func TestGitsliceNative_SandboxStrictRuntimeReuseAndIsolation(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}

	parent := t.TempDir()
	ws := filepath.Join(parent, "slice")
	if err := os.MkdirAll(filepath.Join(ws, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "host_secret.txt"), []byte("host-only"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module example.com/sbdemo\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "app", "data.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "app", "app_test.go"), []byte(`package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHermeticInSandbox(t *testing.T) {
	raw, err := os.ReadFile("data.txt")
	if err != nil {
		t.Fatalf("read data.txt: %v", err)
	}
	if strings.TrimSpace(string(raw)) != "v1" {
		t.Fatalf("expected v1, got %q", string(raw))
	}
	// Workspace must be read-only inside the kernel sandbox.
	if err := os.WriteFile("mutated.txt", []byte("bad"), 0o644); err == nil {
		t.Fatal("expected read-only workspace to reject mutation")
	}
	// Sibling file outside the slice must be invisible inside the sandbox.
	if _, err := os.Stat(filepath.Join("..", "..", "host_secret.txt")); err == nil {
		t.Fatal("expected host_secret.txt outside slice to be invisible")
	}
	// Ephemeral scratch temp dir must be writable.
	if err := os.WriteFile(filepath.Join(t.TempDir(), "scratch.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatalf("write temp scratch: %v", err)
	}
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	cacheDir := filepath.Join(parent, "cache")
	store, err := cache.OpenDiskStore(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	sb := buildexec.NewSandboxExecutor()
	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, sb)

	// Run 1: strict sandboxed run executes live and caches verified isolated result.
	res1, err := eng.RunBuild(context.Background(), engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        true,
		Patterns:      []string{"//demo/app:test"},
	})
	if err != nil {
		t.Fatalf("Run 1 error: %v", err)
	}
	if res1.Report.Summary.Status != "passed" || res1.Report.Summary.Coverage != "full" {
		t.Fatalf("Run 1 expected passed/full, got %+v", res1.Report.Summary)
	}
	if res1.Settings == nil || !res1.Settings.FilesystemIsolated || res1.Settings.IsolationPolicy != buildexec.IsolationPolicyLinuxSandboxV4 {
		t.Fatalf("Run 1 expected FilesystemIsolated=true and policy=%q in Settings, got %+v", buildexec.IsolationPolicyLinuxSandboxV4, res1.Settings)
	}
	if res1.Report.Summary.TargetsExecuted != 1 {
		t.Fatalf("Run 1 expected 1 executed target, got %d", res1.Report.Summary.TargetsExecuted)
	}

	// Run 2: unchanged slice gets strict verified exact_hit WITHOUT strace!
	res2, err := eng.RunBuild(context.Background(), engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        true,
		Patterns:      []string{"//demo/app:test"},
	})
	if err != nil {
		t.Fatalf("Run 2 error: %v", err)
	}
	if res2.Report.Summary.Status != "passed" || res2.Report.Summary.Coverage != "full" {
		t.Fatalf("Run 2 expected passed/full, got %+v", res2.Report.Summary)
	}
	if res2.Report.Summary.TargetsCached != 1 || res2.Report.Summary.TargetsExecuted != 0 {
		t.Fatalf("Run 2 expected 1 cached / 0 executed, got cached=%d exec=%d handles=%+v",
			res2.Report.Summary.TargetsCached, res2.Report.Summary.TargetsExecuted, res2.Report.ActionHandles)
	}
	if res2.Report.Summary.VerifiedChecks != res2.Report.Summary.RequiredChecks {
		t.Fatalf("Run 2 expected all required checks verified: %+v", res2.Report.Summary)
	}

	// Run 3: edit runtime fixture data.txt -> invalidates whole-workspace snapshot -> re-executes and fails!
	if err := os.WriteFile(filepath.Join(ws, "app", "data.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res3, err := eng.RunBuild(context.Background(), engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        true,
		Patterns:      []string{"//demo/app:test"},
	})
	if err != nil {
		t.Fatalf("Run 3 error: %v", err)
	}
	if res3.Report.Summary.Status != "failed" || res3.Report.Summary.TargetsExecuted != 1 {
		t.Fatalf("Run 3 expected failed after editing data.txt, got %+v", res3.Report.Summary)
	}
}

func TestGitsliceNative_EscapingSymlinkFailsClosed(t *testing.T) {
	parent := t.TempDir()
	ws := filepath.Join(parent, "slice")
	if err := os.MkdirAll(filepath.Join(ws, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	extGo := filepath.Join(parent, "ext.go")
	if err := os.WriteFile(extGo, []byte("package pkg\nfunc Val() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module example.com/sym\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../ext.go", filepath.Join(ws, "pkg", "link.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "pkg", "pkg_test.go"), []byte("package pkg\nimport \"testing\"\nfunc TestVal(t *testing.T) { if Val() != 1 { t.Fatal(\"bad\") } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	store := cache.NewMemoryStore()
	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})

	// With EnforceSliceBoundary: true, the escaping symlink must disable caching (fail closed).
	res1, err := eng.RunBuild(context.Background(), engine.RunOptions{
		WorkspaceRoot:        ws,
		Account:              "demo",
		Scope:                "main",
		Tier:                 0,
		Strict:               true,
		EnforceSliceBoundary: true,
		Patterns:             []string{"//demo/pkg:vet"},
	})
	if err != nil {
		t.Fatalf("Run 1 error: %v", err)
	}
	if res1.Report.Summary.Status != "passed" || res1.Report.Summary.TargetsExecuted != 1 {
		t.Fatalf("Run 1 expected passed/executed=1, got %+v", res1.Report.Summary)
	}

	// Mutate external file outside slice -> Run 2 MUST re-execute (never reuse stale cache) and fail compilation!
	if err := os.WriteFile(extGo, []byte("package pkg\nfunc Val() string { return \"broken\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := eng.RunBuild(context.Background(), engine.RunOptions{
		WorkspaceRoot:        ws,
		Account:              "demo",
		Scope:                "main",
		Tier:                 0,
		Strict:               true,
		EnforceSliceBoundary: true,
		Patterns:             []string{"//demo/pkg:vet"},
	})
	if err != nil {
		t.Fatalf("Run 2 error: %v", err)
	}
	if res2.Report.Summary.TargetsCached != 0 || res2.Report.Summary.TargetsExecuted != 1 {
		t.Fatalf("Run 2 expected escaping symlink to bypass cache and re-execute, got %+v", res2.Report.Summary)
	}
}

func TestGitsliceNative_SandboxRejectsUnisolatedCacheAndSupportsTraceDeps(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}

	parent := t.TempDir()
	ws := filepath.Join(parent, "slice")
	if err := os.MkdirAll(filepath.Join(ws, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module example.com/sbtrace\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "app", "msg.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "app", "unrelated.txt"), []byte("ignore-me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "app", "app_test.go"), []byte(`package app
import (
	"os"
	"strings"
	"testing"
)
func TestMsg(t *testing.T) {
	raw, err := os.ReadFile("msg.txt")
	if err != nil || strings.TrimSpace(string(raw)) != "hello" {
		t.Fatalf("unexpected msg: %q %v", string(raw), err)
	}
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	cacheDir := filepath.Join(parent, "cache")
	store, err := cache.OpenDiskStore(cacheDir)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Populate cache with an unisolated LocalExecutor run.
	localEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	rLocal, err := localEng.RunBuild(context.Background(), engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        true,
		Patterns:      []string{"//demo/app:test"},
	})
	if err != nil || rLocal.Report.Summary.Status != "passed" {
		t.Fatalf("unisolated run failed: err=%v summary=%+v", err, rLocal.Report.Summary)
	}

	// 2. SandboxExecutor strict run MUST reject the unisolated cache entry and execute inside sandbox.
	sb := buildexec.NewSandboxExecutor()
	sbEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, sb)

	rSB1, err := sbEng.RunBuild(context.Background(), engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        true,
		Patterns:      []string{"//demo/app:test"},
	})
	if err != nil || rSB1.Report.Summary.Status != "passed" || rSB1.Report.Summary.TargetsExecuted != 1 {
		t.Fatalf("expected sandbox run 1 to reject unisolated cache and execute, err=%v summary=%+v", err, rSB1.Report.Summary)
	}

	// 3. SandboxExecutor strict run 2 gets verified exact_hit.
	rSB2, err := sbEng.RunBuild(context.Background(), engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        true,
		Patterns:      []string{"//demo/app:test"},
	})
	if err != nil || rSB2.Report.Summary.Status != "passed" || rSB2.Report.Summary.Coverage != "full" || rSB2.Report.Summary.TargetsCached != 1 {
		t.Fatalf("expected sandbox run 2 strict exact_hit, err=%v summary=%+v", err, rSB2.Report.Summary)
	}
}

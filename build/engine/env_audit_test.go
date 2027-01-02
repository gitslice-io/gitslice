package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/build/cache"
	"gitslice.io/gitslice/build/engine"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
	"gitslice.io/gitslice/build/lang/all"
	"gitslice.io/gitslice/build/workspace"
)

const (
	engineEnvAuditBegin = "ENGINE_ENV_AUDIT_BEGIN"
	engineEnvAuditEnd   = "ENGINE_ENV_AUDIT_END"
)

// TestEngineEnvAuditHelperProcess is spawned directly by Engine + LocalExecutor
// to inspect the exact execve environment of a CacheStrict planned action.
func TestEngineEnvAuditHelperProcess(t *testing.T) {
	dump := false
	for i, arg := range os.Args {
		if arg == "--" && i+1 < len(os.Args) && os.Args[i+1] == "engine-dump-env" {
			dump = true
			break
		}
	}
	if !dump {
		return
	}
	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	raw, err := json.Marshal(envMap)
	if err != nil {
		fmt.Fprintf(os.Stderr, "marshal env: %v\n", err)
		os.Exit(2)
	}
	fmt.Printf("%s\n%s\n%s\n", engineEnvAuditBegin, string(raw), engineEnvAuditEnd)
	os.Exit(0)
}

type envAuditProbePlugin struct {
	lang.BasePlugin
	argv []string
}

func (p envAuditProbePlugin) Name() string { return "envprobe" }
func (p envAuditProbePlugin) Discover(ctx lang.DiscoverContext, g *graph.Graph) error {
	return g.AddTarget(&graph.Target{
		Address:           (graph.Address{Account: ctx.Account, Dir: "probe", Name: "test"}).Canonical(),
		Language:          "envprobe",
		Kind:              graph.KindTest,
		Dir:               "probe",
		Command:           append([]string(nil), p.argv...),
		Env:               map[string]string{"GOWORK": "off", "GOFLAGS": "-buildvcs=false"},
		Inputs:            []string{"probe/probe.txt"},
		Toolchain:         "envprobe:1",
		Platform:          "linux/amd64",
		CacheMode:         graph.CacheStrict,
		InputCompleteness: graph.InputsToolchainStatic,
		EarlyCutoff:       false,
		Required:          true,
	})
}

func parseEngineDumpedEnv(t *testing.T, output string) map[string]string {
	t.Helper()
	start := strings.Index(output, engineEnvAuditBegin+"\n")
	if start < 0 {
		t.Fatalf("missing %s marker in action output:\n%s", engineEnvAuditBegin, output)
	}
	rest := output[start+len(engineEnvAuditBegin)+1:]
	end := strings.Index(rest, "\n"+engineEnvAuditEnd)
	if end < 0 {
		t.Fatalf("missing %s marker in action output:\n%s", engineEnvAuditEnd, output)
	}
	var env map[string]string
	if err := json.Unmarshal([]byte(rest[:end]), &env); err != nil {
		t.Fatalf("unmarshal child env JSON: %v\nraw=%s", err, rest[:end])
	}
	return env
}

func auditChildEnvStrictly(
	t *testing.T,
	label string,
	childEnv map[string]string,
	keyInputsEnv map[string]string,
	untrackedPoison map[string]string,
	toolchainAddedAllowed map[string]bool,
	allowGoTestPathPrepend bool,
) {
	t.Helper()
	pathMatches := func(want, got string) bool {
		if want == got {
			return true
		}
		if allowGoTestPathPrepend && want != "" && strings.HasSuffix(got, string(os.PathListSeparator)+want) {
			return true
		}
		return false
	}
	for k := range untrackedPoison {
		if got, leaked := childEnv[k]; leaked {
			t.Errorf("%s: untracked poisoned host var %s=%q leaked into child", label, k, got)
		}
	}
	for k, got := range childEnv {
		if toolchainAddedAllowed[k] {
			continue
		}
		isTracked := graph.IsTrackedBuildEnvVar(k)
		isRuntime := graph.IsRuntimeHostEnvVar(k)
		if isTracked && isRuntime {
			t.Errorf("%s: env var %s is in BOTH TrackedBuildEnvVars and RuntimeHostEnvVars", label, k)
		}
		if !isTracked && !isRuntime {
			t.Errorf("%s: untracked/unallowlisted env var %s=%q visible in child process (not in TrackedBuildEnvVars or RuntimeHostEnvVars)", label, k, got)
			continue
		}
		if isTracked {
			want, ok := keyInputsEnv[k]
			if !ok {
				t.Errorf("%s: tracked env var %s=%q visible to child but absent from ActionKeyInputs.Env", label, k, got)
			} else if (k == "PATH" && !pathMatches(want, got)) || (k != "PATH" && want != got) {
				t.Errorf("%s: tracked env var %s value mismatch: child=%q ActionKeyInputs.Env=%q", label, k, got, want)
			}
		}
	}
	for k, want := range keyInputsEnv {
		got, ok := childEnv[k]
		if !ok || (k == "PATH" && !pathMatches(want, got)) || (k != "PATH" && got != want) {
			t.Errorf("%s: ActionKeyInputs.Env[%s]=%q missing or mismatched in child (%q, present=%v)", label, k, want, got, ok)
		}
	}
}

// TestEnvAudit_LiveSubprocessIsolation verifies end-to-end through Engine +
// LocalExecutor that isolated CacheStrict actions:
//  1. Never leak untracked ambient host environment variables.
//  2. Expose ONLY variables that are either in TrackedBuildEnvVars (and present
//     with identical values in ActionKeyInputs.Env) or in RuntimeHostEnvVars
//     (and strictly disjoint from TrackedBuildEnvVars).
//  3. Invalidate warm caches when any tracked host variable changes, while
//     preserving 100% cache hits when untracked ambient variables mutate.
func TestEnvAudit_LiveSubprocessIsolation(t *testing.T) {
	untrackedPoison := map[string]string{
		"POISON_AMBIENT_ONE":    "leak-1",
		"POISON_AMBIENT_TWO":    "leak-2",
		"AWS_SECRET_ACCESS_KEY": "fake-aws-key",
		"TERM":                  "xterm-256color",
		"SSH_AUTH_SOCK":         "/tmp/fake-agent.sock",
		"LD_PRELOAD":            "/tmp/fake-preload.so",
		"PYTHONPATH":            "/tmp/fake-pythonpath",
		"GOPROXY":               "https://poison.invalid",
		"GOMAXPROCS":            "77",
	}
	trackedHost := map[string]string{
		"NODE_ENV":         "development",
		"LC_ALL":           "C",
		"CPATH":            "/opt/audit-cpath-a",
		"CGO_ENABLED":      "0",
		"CGO_CFLAGS":       "-DAUDIT=1",
		"GODEBUG":          "gctrace=0",
		"GOENV":            "off",
		"GRADLE_USER_HOME": "/tmp/engine-audit-gradle-home",
		"SHELL":            "/bin/sh",
		"TZ":               "UTC",
		"PYTHONHASHSEED":   "7",
		"XDG_CONFIG_HOME":  "/tmp/engine-audit-xdg-config",
		"XDG_DATA_HOME":    "/tmp/engine-audit-xdg-data",
	}
	runtimeHost := map[string]string{
		"XDG_CACHE_HOME": "/tmp/engine-audit-xdg-cache",
	}

	for k, v := range untrackedPoison {
		t.Setenv(k, v)
	}
	for k, v := range trackedHost {
		t.Setenv(k, v)
	}
	for k, v := range runtimeHost {
		t.Setenv(k, v)
	}

	t.Run("engine_planned_action_direct_execve_audit", func(t *testing.T) {
		ws := t.TempDir()
		writeFile(t, ws, "probe/probe.txt", "hello")
		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		reg := lang.NewRegistry()
		reg.Register(envAuditProbePlugin{
			argv: []string{os.Args[0], "-test.run=^TestEngineEnvAuditHelperProcess$", "--", "engine-dump-env"},
		})

		eng := engine.New(reg, workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		res, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          1,
			Strict:        true,
		})
		if err != nil || res.Report.Summary.Status != "passed" {
			t.Fatalf("probe RunBuild failed: err=%v summary=%+v", err, res.Report.Summary)
		}
		pa := res.Plan.ByAddr["//demo/probe:test"]
		if pa == nil {
			t.Fatal("missing //demo/probe:test in plan")
		}
		cached, ok := store.Lookup("main", pa.ActionKey)
		if !ok {
			t.Fatalf("missing cached ActionResult for %s", pa.ActionKey)
		}
		childEnv := parseEngineDumpedEnv(t, cached.RawLog)
		auditChildEnvStrictly(t, "direct-engine-execve", childEnv, pa.KeyInputs.Env, untrackedPoison, nil, false)

		// Mutating untracked ambient poison MUST remain a 100% cache hit.
		t.Setenv("POISON_AMBIENT_ONE", "mutated-untracked")
		t.Setenv("TERM", "dumb")
		resWarm, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          1,
			Strict:        true,
		})
		if err != nil || resWarm.Report.Summary.TargetsExecuted != 0 || resWarm.Report.Summary.TargetsCached != 1 {
			t.Fatalf("mutating untracked host var should preserve exact cache hit, err=%v summary=%+v", err, resWarm.Report.Summary)
		}

		// Mutating a tracked host var MUST miss cache and pass the new value to child.
		t.Setenv("NODE_ENV", "production")
		resMiss, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          1,
			Strict:        true,
		})
		if err != nil || resMiss.Report.Summary.TargetsExecuted != 1 {
			t.Fatalf("mutating tracked NODE_ENV must miss cache, err=%v summary=%+v", err, resMiss.Report.Summary)
		}
		pa2 := resMiss.Plan.ByAddr["//demo/probe:test"]
		if pa2.ActionKey == pa.ActionKey {
			t.Fatalf("ActionKey did not change when tracked host NODE_ENV changed")
		}
		cached2, ok := store.Lookup("main", pa2.ActionKey)
		if !ok {
			t.Fatalf("missing cached ActionResult for updated key %s", pa2.ActionKey)
		}
		childEnv2 := parseEngineDumpedEnv(t, cached2.RawLog)
		auditChildEnvStrictly(t, "direct-engine-execve-after-NODE_ENV", childEnv2, pa2.KeyInputs.Env, untrackedPoison, nil, false)
		if childEnv2["NODE_ENV"] != "production" {
			t.Fatalf("expected child NODE_ENV=production, got %q", childEnv2["NODE_ENV"])
		}
	})

	t.Run("real_go_test_single_and_multi_module_batched_audit", func(t *testing.T) {
		ws := t.TempDir()
		outDir := t.TempDir()
		dumpSingle := filepath.Join(outDir, "single.json")
		dumpBatchA := filepath.Join(outDir, "batchA.json")
		dumpBatchB := filepath.Join(outDir, "batchB.json")

		envDumpTest := func(pkg, dumpPath string) string {
			return fmt.Sprintf(`package %s

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestDumpEnv(t *testing.T) {
	m := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(%q, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}
`, pkg, dumpPath)
		}

		// Two modules so wave 2 has >= 2 units (exercising both single-action and
		// multi-package Go BatchStrategy with waveConc > 1).
		writeFile(t, ws, "mod1/go.mod", "module example.com/mod1\n\ngo 1.24\n")
		writeFile(t, ws, "mod1/single/s.go", "package single\n\nfunc OK() bool { return true }\n")
		writeFile(t, ws, "mod1/single/s_test.go", envDumpTest("single", dumpSingle))

		writeFile(t, ws, "mod2/go.mod", "module example.com/mod2\n\ngo 1.24\n")
		writeFile(t, ws, "mod2/a/a.go", "package a\n\nfunc OK() bool { return true }\n")
		writeFile(t, ws, "mod2/a/a_test.go", envDumpTest("a", dumpBatchA))
		writeFile(t, ws, "mod2/b/b.go", "package b\n\nfunc OK() bool { return true }\n")
		writeFile(t, ws, "mod2/b/b_test.go", envDumpTest("b", dumpBatchB))

		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		res, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          1,
			Strict:        true,
			Concurrency:   4,
		})
		if err != nil || res.Report.Summary.Status != "passed" {
			t.Fatalf("go test audit build failed: err=%v summary=%+v diags=%+v", err, res.Report.Summary, res.Report.RootDiagnostics)
		}

		readDump := func(path string) map[string]string {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read env dump %s: %v", path, err)
			}
			var m map[string]string
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatalf("unmarshal %s: %v", path, err)
			}
			return m
		}

		// `go test` itself sets PWD (and prepends <GOROOT>/bin to PATH) when launching the compiled test binary.
		goTestToolchainAllowed := map[string]bool{"PWD": true}

		for _, tc := range []struct {
			label  string
			target string
			dump   string
		}{
			{"go-single", "//demo/mod1/single:test", dumpSingle},
			{"go-batch-a", "//demo/mod2/a:test", dumpBatchA},
			{"go-batch-b", "//demo/mod2/b:test", dumpBatchB},
		} {
			pa := res.Plan.ByAddr[tc.target]
			if pa == nil {
				t.Fatalf("missing target %s in plan", tc.target)
			}
			childEnv := readDump(tc.dump)
			auditChildEnvStrictly(t, tc.label, childEnv, pa.KeyInputs.Env, untrackedPoison, goTestToolchainAllowed, true)
		}
	})
}

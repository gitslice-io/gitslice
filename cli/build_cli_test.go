package cli_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli"
	buildcmd "gitslice.io/gitslice/cli/internal/cmd/build"
	"gitslice.io/gitslice/cli/internal/workspace"
)

func writeDemoFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestBuildVerifyGraphExplainCLI(t *testing.T) {
	ws := t.TempDir()
	cacheDir := t.TempDir()

	writeDemoFile(t, ws, "go.mod", "module example.com/clibuild\n\ngo 1.24\n")
	writeDemoFile(t, ws, "mathx/mathx.go", "package mathx\n\nfunc Add(a, b int) int { return a + b }\n")
	writeDemoFile(t, ws, "mathx/mathx_test.go", "package mathx\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(2, 3) != 5 { t.Fatal(\"bad\") }\n}\n")
	writeDemoFile(t, ws, "svc/svc.go", "package svc\n\nimport \"example.com/clibuild/mathx\"\n\nfunc Run() int { return mathx.Add(1, 2) }\n")

	runGS := func(args ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		r := cli.Runner{
			Stdout: &stdout,
			Stderr: &stderr,
			Dir:    ws,
			Home:   t.TempDir(),
			Env: map[string]string{
				"PATH":                   os.Getenv("PATH"),
				"HOME":                   os.Getenv("HOME"),
				"GOPATH":                 os.Getenv("GOPATH"),
				"GOCACHE":                os.Getenv("GOCACHE"),
				"GOMODCACHE":             os.Getenv("GOMODCACHE"),
				"GS_DISABLE_SELF_UPDATE": "1",
				"GS_NO_UPDATE_CHECK":     "1",
				"GS_BUILD_CACHE_DIR":     cacheDir,
			},
		}
		err := r.Run(context.Background(), args)
		return stdout.String(), err
	}

	// 1. Cold `gs build --json`
	out1, err := runGS("build", "--json")
	if err != nil {
		t.Fatalf("gs build --json failed: %v\n%s", err, out1)
	}
	var runOut1 buildcmd.RunOutput
	if err := json.Unmarshal([]byte(out1), &runOut1); err != nil {
		t.Fatalf("unmarshal RunOutput: %v\n%s", err, out1)
	}
	if runOut1.Report.Summary.Status != "passed" || runOut1.Report.Summary.TargetsExecuted != 3 {
		t.Fatalf("unexpected cold build summary: %+v", runOut1.Report.Summary)
	}

	// 2. Warm no-op `gs build --json` -> 100% cached!
	out2, err := runGS("build", "--json")
	if err != nil {
		t.Fatalf("warm gs build failed: %v", err)
	}
	var runOut2 buildcmd.RunOutput
	if err := json.Unmarshal([]byte(out2), &runOut2); err != nil {
		t.Fatalf("unmarshal warm RunOutput: %v", err)
	}
	if runOut2.Report.Summary.TargetsExecuted != 0 || runOut2.Report.Summary.TargetsCached != 3 {
		t.Fatalf("expected 3 cached, 0 executed, got %+v", runOut2.Report.Summary)
	}

	// 3. Internal edit in mathx -> `gs verify --tier 0 --changed mathx/mathx.go --json`
	writeDemoFile(t, ws, "mathx/mathx.go", "package mathx\n\nfunc Add(a, b int) int {\n\t// body edit\n\treturn b + a\n}\n")
	out3, err := runGS("verify", "--tier", "0", "--changed", "mathx/mathx.go", "--json")
	if err != nil {
		t.Fatalf("gs verify failed: %v\n%s", err, out3)
	}
	var runOut3 buildcmd.RunOutput
	if err := json.Unmarshal([]byte(out3), &runOut3); err != nil {
		t.Fatalf("unmarshal verify RunOutput: %v", err)
	}
	if runOut3.Report.Summary.TargetsExecuted != 2 || runOut3.Report.Summary.Coverage != "full" {
		t.Fatalf("expected 2 executed (mathx:vet, app:vet) with full coverage, got %+v", runOut3.Report.Summary)
	}

	// 4. `gs verify --strict` enforces full transitive verification (coverage=full, 0 omitted checks)
	outStrict, err := runGS("verify", "--strict", "--changed", "mathx/mathx.go", "--json")
	if err != nil {
		t.Fatalf("gs verify --strict failed: %v\n%s", err, outStrict)
	}
	var runStrict buildcmd.RunOutput
	if err := json.Unmarshal([]byte(outStrict), &runStrict); err != nil {
		t.Fatalf("unmarshal strict RunOutput: %v\n%s", err, outStrict)
	}
	if !runStrict.Strict || runStrict.Report.Summary.Coverage != "full" || len(runStrict.Report.Summary.OmittedChecks) != 0 {
		t.Fatalf("expected strict full coverage with 0 omitted checks, got strict=%v summary=%+v",
			runStrict.Strict, runStrict.Report.Summary)
	}

	// 5. `gs test --json` (unisolated) uses a distinct key from the sandboxed strict
	// run: run once to seed the unisolated entry, then verify a repeat unisolated
	// hit reports partial coverage, while `gs test --strict --json` verifies full
	// test coverage with 0 omitted checks.
	if seedOut, serr := runGS("test", "--json"); serr != nil {
		t.Fatalf("seed gs test --json failed: %v\n%s", serr, seedOut)
	}
	testOut, err := runGS("test", "--json")
	if err != nil {
		t.Fatalf("gs test --json failed: %v\n%s", err, testOut)
	}
	var runTest buildcmd.RunOutput
	if err := json.Unmarshal([]byte(testOut), &runTest); err != nil {
		t.Fatalf("unmarshal test RunOutput: %v\n%s", err, testOut)
	}
	if runTest.Report.Summary.Status != "passed" || runTest.Report.Summary.Coverage != "partial" {
		t.Fatalf("expected speculative unisolated gs test cache hit to report partial coverage, got summary=%+v", runTest.Report.Summary)
	}
	testStrictOut, err := runGS("test", "--strict", "--json")
	if err != nil {
		t.Fatalf("gs test --strict --json failed: %v\n%s", err, testStrictOut)
	}
	var runTestStrict buildcmd.RunOutput
	if err := json.Unmarshal([]byte(testStrictOut), &runTestStrict); err != nil {
		t.Fatalf("unmarshal strict test RunOutput: %v\n%s", err, testStrictOut)
	}
	if runTestStrict.Report.Summary.Coverage != "full" || len(runTestStrict.Report.Summary.OmittedChecks) != 0 {
		t.Fatalf("expected gs test --strict full coverage with 0 omitted checks, got summary=%+v", runTestStrict.Report.Summary)
	}

	// 6. `gs build explain <action-id> --json` reports coverage, evidence, reuse policy, and artifact_dir
	if len(runOut3.Report.ActionHandles) == 0 {
		t.Fatalf("expected action handles in runOut3")
	}
	actID := runOut3.Report.ActionHandles[0].ActionID
	explainOut, err := runGS("build", "explain", actID, "--json")
	if err != nil {
		t.Fatalf("gs build explain failed: %v\n%s", err, explainOut)
	}
	for _, want := range []string{`"coverage"`, `"evidence"`, `"reuse_code"`, `"reuse_reason"`, `"artifact_dir"`} {
		if !bytes.Contains([]byte(explainOut), []byte(want)) {
			t.Fatalf("expected %s in explain output: %s", want, explainOut)
		}
	}

	// 6b. `gs build artifacts <action-id> --json` reads human-readable SUMMARY.md and inputs.json
	artOut, err := runGS("build", "artifacts", actID, "--json")
	if err != nil {
		t.Fatalf("gs build artifacts failed: %v\n%s", err, artOut)
	}
	var artRes buildcmd.ArtifactsOutput
	if err := json.Unmarshal([]byte(artOut), &artRes); err != nil {
		t.Fatalf("unmarshal ArtifactsOutput: %v\n%s", err, artOut)
	}
	if artRes.SelectedFile != "SUMMARY.md" || !bytes.Contains([]byte(artRes.Content), []byte("PASS")) || len(artRes.Files) < 4 {
		t.Fatalf("unexpected ArtifactsOutput: %+v", artRes)
	}
	artInputsOut, err := runGS("build", "artifacts", actID, "--file", "inputs.json", "--json")
	if err != nil {
		t.Fatalf("gs build artifacts --file inputs.json failed: %v\n%s", err, artInputsOut)
	}
	var artInputs buildcmd.ArtifactsOutput
	if err := json.Unmarshal([]byte(artInputsOut), &artInputs); err != nil {
		t.Fatalf("unmarshal inputs.json ArtifactsOutput: %v\n%s", err, artInputsOut)
	}
	if !bytes.Contains([]byte(artInputs.Content), []byte(`"input_files"`)) {
		t.Fatalf("expected input_files inside inputs.json artifact: %s", artInputs.Content)
	}

	// 7. `gs build graph --json` reports required_checks
	graphOut, err := runGS("build", "graph", "--json")
	if err != nil {
		t.Fatalf("gs build graph failed: %v", err)
	}
	var gRes buildcmd.GraphOutput
	if err := json.Unmarshal([]byte(graphOut), &gRes); err != nil {
		t.Fatalf("unmarshal GraphOutput: %v", err)
	}
	if gRes.Summary.Total != 3 || len(gRes.RequiredChecks) != 3 {
		t.Fatalf("expected 3 total targets and 3 required checks in graph, got %+v (required=%v)", gRes.Summary, gRes.RequiredChecks)
	}

	// 8. `gs build stats --json`
	statsOut, err := runGS("build", "stats", "--json")
	if err != nil {
		t.Fatalf("gs build stats failed: %v", err)
	}
	if !bytes.Contains([]byte(statsOut), []byte(`"action_count"`)) {
		t.Fatalf("unexpected stats output: %s", statsOut)
	}
}

func TestBuildCLITrackedHostEnvInvalidation(t *testing.T) {
	ws := t.TempDir()
	cacheDir := t.TempDir()

	writeDemoFile(t, ws, "go.mod", "module example.com/clienv\n\ngo 1.24\n")
	writeDemoFile(t, ws, "p/p.go", "package p\n\nimport \"os\"\n\nfunc Env() string { return os.Getenv(\"NODE_ENV\") }\n")
	writeDemoFile(t, ws, "p/p_test.go", "package p\n\nimport \"testing\"\n\nfunc TestEnv(t *testing.T) {\n\tif Env() != \"development\" { t.Fatalf(\"got %q\", Env()) }\n}\n")

	runGSWithNodeEnv := func(nodeEnv string, args ...string) (string, error) {
		t.Setenv("NODE_ENV", nodeEnv)
		var stdout, stderr bytes.Buffer
		r := cli.Runner{
			Stdout: &stdout,
			Stderr: &stderr,
			Dir:    ws,
			Home:   t.TempDir(),
			Env: map[string]string{
				"PATH":                   os.Getenv("PATH"),
				"HOME":                   os.Getenv("HOME"),
				"GOPATH":                 os.Getenv("GOPATH"),
				"GOCACHE":                os.Getenv("GOCACHE"),
				"GOMODCACHE":             os.Getenv("GOMODCACHE"),
				"NODE_ENV":               nodeEnv,
				"GS_DISABLE_SELF_UPDATE": "1",
				"GS_NO_UPDATE_CHECK":     "1",
				"GS_BUILD_CACHE_DIR":     cacheDir,
			},
		}
		err := r.Run(context.Background(), args)
		return stdout.String(), err
	}

	out1, err := runGSWithNodeEnv("development", "verify", "--strict", "--affected=false", "--json")
	if err != nil {
		t.Fatalf("seed strict verify failed: %v\n%s", err, out1)
	}

	out2, err := runGSWithNodeEnv("production", "verify", "--strict", "--affected=false", "--json")
	if err == nil {
		t.Fatalf("expected strict verify to invalidate cache and fail when host NODE_ENV changed:\n%s", out2)
	}
	var runOut2 buildcmd.RunOutput
	if jerr := json.Unmarshal([]byte(out2), &runOut2); jerr != nil {
		t.Fatalf("unmarshal failed run output: %v\n%s", jerr, out2)
	}
	if runOut2.Report.Summary.TargetsFailed == 0 || runOut2.Report.Summary.TargetsExecuted == 0 {
		t.Fatalf("expected re-execution and failure on changed NODE_ENV, got %+v", runOut2.Report.Summary)
	}
}

func TestBuildCLIStrictVerifyFailClosedAndIsolation(t *testing.T) {
	runGit := func(t *testing.T, dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}

	runGSIn := func(dir, home, cacheDir string, extraEnv map[string]string, args ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		env := map[string]string{
			"PATH":                   os.Getenv("PATH"),
			"HOME":                   os.Getenv("HOME"),
			"GOPATH":                 os.Getenv("GOPATH"),
			"GOCACHE":                os.Getenv("GOCACHE"),
			"GOMODCACHE":             os.Getenv("GOMODCACHE"),
			"GS_DISABLE_SELF_UPDATE": "1",
			"GS_NO_UPDATE_CHECK":     "1",
		}
		if cacheDir != "" {
			env["GS_BUILD_CACHE_DIR"] = cacheDir
		}
		for k, v := range extraEnv {
			env[k] = v
		}
		r := cli.Runner{
			Stdout: &stdout,
			Stderr: &stderr,
			Dir:    dir,
			Home:   home,
			Env:    env,
		}
		err := r.Run(context.Background(), args)
		return stdout.String(), err
	}

	t.Run("plain_dir_failing_test_verify_strict_exits_nonzero", func(t *testing.T) {
		ws := t.TempDir()
		writeDemoFile(t, ws, "go.mod", "module example.com/plainfail\n\ngo 1.24\n")
		writeDemoFile(t, ws, "p/p.go", "package p\n\nfunc V() int { return 0 }\n")
		writeDemoFile(t, ws, "p/p_test.go", "package p\n\nimport \"testing\"\n\nfunc TestV(t *testing.T) { t.Fatal(\"fail\") }\n")

		out, err := runGSIn(ws, t.TempDir(), t.TempDir(), nil, "verify", "--strict", "--json")
		if err == nil {
			t.Fatalf("expected gs verify --strict in plain dir with failing test to fail, got:\n%s", out)
		}
		var parsed buildcmd.RunOutput
		if json.Unmarshal([]byte(out), &parsed) == nil {
			for _, h := range parsed.Report.ActionHandles {
				for _, dc := range h.DecisionChain {
					if strings.HasPrefix(dc, "sandbox-gocache[") {
						t.Logf("%s: %s", h.Target, dc)
					}
				}
			}
		}
	})

	t.Run("gitslice_subdir_and_corrupt_base_snapshot_verify_strict_exits_nonzero", func(t *testing.T) {
		ws := t.TempDir()
		goMod := "module example.com/subfail\n\ngo 1.24\n"
		subGo := "package sub\n\nfunc V() int { return 1 }\n"
		subTest := "package sub\n\nimport \"testing\"\n\nfunc TestV(t *testing.T) { if V() != 1 { t.Fatal(\"bad\") } }\n"
		writeDemoFile(t, ws, "go.mod", goMod)
		writeDemoFile(t, ws, "sub/s.go", subGo)
		writeDemoFile(t, ws, "sub/s_test.go", subTest)

		if err := os.MkdirAll(filepath.Join(ws, ".gs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := workspace.WriteJSONFile(filepath.Join(ws, ".gs", "slice.json"), workspace.Config{
			Account:      "local",
			Slice:        "local/subfail",
			SliceID:      "slice_subfail",
			BaseCommitID: "commit_001",
		}, 0o644); err != nil {
			t.Fatal(err)
		}
		hashOf := func(s string) string {
			sum := sha256.Sum256([]byte(s))
			return hex.EncodeToString(sum[:])
		}
		if err := workspace.WriteBaseSnapshot(ws, workspace.BaseSnapshot{
			CommitID: "commit_001",
			Files: map[string]workspace.BaseSnapshotFile{
				"/go.mod":        {Path: "/go.mod", RelPath: "go.mod", ContentHash: hashOf(goMod), Mode: 0o100644, Size: int64(len(goMod))},
				"/sub/s.go":      {Path: "/sub/s.go", RelPath: "sub/s.go", ContentHash: hashOf(subGo), Mode: 0o100644, Size: int64(len(subGo))},
				"/sub/s_test.go": {Path: "/sub/s_test.go", RelPath: "sub/s_test.go", ContentHash: hashOf(subTest), Mode: 0o100644, Size: int64(len(subTest))},
			},
		}); err != nil {
			t.Fatal(err)
		}

		cacheDir := t.TempDir()
		if out, err := runGSIn(ws, t.TempDir(), cacheDir, nil, "build", "--strict", "--json"); err != nil {
			t.Fatalf("seed build failed: %v\n%s", err, out)
		}

		// Dirty edit inside sub/, invoke gs verify --strict from sub/ (resolves .gs/ root!).
		writeDemoFile(t, ws, "sub/s.go", "package sub\n\nfunc V() int { return 999 }\n")
		if out, err := runGSIn(filepath.Join(ws, "sub"), t.TempDir(), cacheDir, nil, "verify", "--strict", "--json"); err == nil {
			t.Fatalf("expected gs verify --strict from gitslice subdir to fail on dirty test, got:\n%s", out)
		}

		// Corrupt .gs/base_snapshot.bin -> must still fail closed and detect failing test!
		if err := os.WriteFile(filepath.Join(ws, ".gs", "base_snapshot.bin"), []byte("corrupt-snapshot"), 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := runGSIn(ws, t.TempDir(), cacheDir, nil, "verify", "--strict", "--json"); err == nil {
			t.Fatalf("expected gs verify --strict with corrupt .gs/base_snapshot.bin to fail closed, got:\n%s", out)
		}
	})

	t.Run("default_affected_strict_catches_tracked_env_change_and_rejects_bad_lang_or_pattern", func(t *testing.T) {
		ws := t.TempDir()
		cacheDir := t.TempDir()
		writeDemoFile(t, ws, "go.mod", "module example.com/envaff\n\ngo 1.24\n")
		writeDemoFile(t, ws, "p/p.go", "package p\n\nimport \"os\"\n\nfunc Mode() string { return os.Getenv(\"NODE_ENV\") }\n")
		writeDemoFile(t, ws, "p/p_test.go", "package p\n\nimport \"testing\"\n\nfunc TestMode(t *testing.T) { if Mode() != \"development\" { t.Fatalf(\"got %q\", Mode()) } }\n")
		runGit(t, ws, "init", "-q")
		runGit(t, ws, "add", ".")
		runGit(t, ws, "commit", "-q", "-m", "init")

		t.Setenv("NODE_ENV", "development")
		if out, err := runGSIn(ws, t.TempDir(), cacheDir, map[string]string{"NODE_ENV": "development"}, "build", "--strict", "--json"); err != nil {
			t.Fatalf("seed failed: %v\n%s", err, out)
		}

		// Default `gs verify --strict` (--affected=true) with changed NODE_ENV and 0 file diffs MUST FAIL!
		t.Setenv("NODE_ENV", "production")
		if out, err := runGSIn(ws, t.TempDir(), cacheDir, map[string]string{"NODE_ENV": "production"}, "verify", "--strict", "--json"); err == nil {
			t.Fatalf("expected default gs verify --strict to fail on tracked host env change, got:\n%s", out)
		}

		// Unknown --lang and unmatched explicit pattern MUST error.
		if out, err := runGSIn(ws, t.TempDir(), cacheDir, nil, "build", "--lang", "nosuchlang", "--json"); err == nil {
			t.Fatalf("expected error on unknown --lang, got:\n%s", out)
		}
		if out, err := runGSIn(ws, t.TempDir(), cacheDir, nil, "build", "//local/doesnotexist", "--json"); err == nil {
			t.Fatalf("expected error on unmatched explicit pattern, got:\n%s", out)
		}
	})

	t.Run("separate_non_gs_repos_get_isolated_default_cache_namespaces", func(t *testing.T) {
		sharedHome := t.TempDir()
		ws1 := t.TempDir()
		ws2 := t.TempDir()
		writeDemoFile(t, ws1, "go.mod", "module example.com/repo1\n\ngo 1.24\n")
		writeDemoFile(t, ws1, "p/p.go", "package p\n\nfunc V() int { return 1 }\n")
		writeDemoFile(t, ws2, "go.mod", "module example.com/repo2\n\ngo 1.24\n")
		writeDemoFile(t, ws2, "p/p.go", "package p\n\nfunc V() int { return 2 }\n")

		if out, err := runGSIn(ws1, sharedHome, "", nil, "build", "--tier", "0", "--json"); err != nil {
			t.Fatalf("repo1 build failed: %v\n%s", err, out)
		}
		if out, err := runGSIn(ws2, sharedHome, "", nil, "build", "--tier", "0", "--json"); err != nil {
			t.Fatalf("repo2 build failed: %v\n%s", err, out)
		}
		stats1, err := runGSIn(ws1, sharedHome, "", nil, "build", "stats", "--json")
		if err != nil {
			t.Fatalf("repo1 stats failed: %v", err)
		}
		stats2, err := runGSIn(ws2, sharedHome, "", nil, "build", "stats", "--json")
		if err != nil {
			t.Fatalf("repo2 stats failed: %v", err)
		}
		var s1, s2 struct {
			Root string `json:"root"`
		}
		_ = json.Unmarshal([]byte(stats1), &s1)
		_ = json.Unmarshal([]byte(stats2), &s2)
		if s1.Root == "" || s2.Root == "" || s1.Root == s2.Root {
			t.Fatalf("expected isolated default cache roots for separate non-.gs repos, got repo1=%q repo2=%q", s1.Root, s2.Root)
		}
	})

	t.Run("nocache_drift_lib_dep_drift_cold_strict_monotonicity_and_SHELL_tracking", func(t *testing.T) {
		ws := t.TempDir()
		cacheDir := t.TempDir()
		writeDemoFile(t, ws, ".gitignore", "c/gen.go\n")
		writeDemoFile(t, ws, "go.mod", "module example.com/reattackcli\n\ngo 1.24\n")
		writeDemoFile(t, ws, "a/a.go", "package a\n\nfunc A() int { return 1 }\n")
		writeDemoFile(t, ws, "a/a_test.go", "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { if A() != 1 { t.Fatal(\"bad\") } }\n")
		writeDemoFile(t, ws, "c/c.go", "package c\n\nfunc Wrap() int { return GenVal() }\n")
		writeDemoFile(t, ws, "c/gen.go", "package c\n\nfunc GenVal() int { return 1 }\n")
		writeDemoFile(t, ws, "b/b_test.go", "package b\n\nimport (\n\t\"os\"\n\t\"testing\"\n\t\"example.com/reattackcli/c\"\n)\n\nfunc TestB(t *testing.T) {\n\tif c.Wrap() != 1 { t.Fatalf(\"got %d\", c.Wrap()) }\n\tif os.Getenv(\"SHELL\") != \"/bin/sh\" { t.Fatalf(\"shell=%q\", os.Getenv(\"SHELL\")) }\n}\n")
		runGit(t, ws, "init", "-q")
		runGit(t, ws, "add", ".")
		runGit(t, ws, "commit", "-q", "-m", "init")

		// 1. Cold-cache monotonicity (#25.3): break gitignored c/gen.go, edit unrelated a/a.go ->
		// cold `gs verify --strict` MUST widen to unverified b and FAIL!
		writeDemoFile(t, ws, "c/gen.go", "package c\n\nfunc GenVal() int { return 999 }\n")
		writeDemoFile(t, ws, "a/a.go", "package a\n\n// harmless comment\nfunc A() int { return 1 }\n")
		t.Setenv("SHELL", "/bin/sh")
		if out, err := runGSIn(ws, t.TempDir(), cacheDir, map[string]string{"SHELL": "/bin/sh"}, "verify", "--strict", "--json"); err == nil {
			t.Fatalf("cold-cache gs verify --strict with dirty unrelated file must widen and fail, got:\n%s", out)
		}

		// Restore c/gen.go and seed clean warm cache on main.
		writeDemoFile(t, ws, "c/gen.go", "package c\n\nfunc GenVal() int { return 1 }\n")
		writeDemoFile(t, ws, "a/a.go", "package a\n\nfunc A() int { return 1 }\n")
		if out, err := runGSIn(ws, t.TempDir(), cacheDir, map[string]string{"SHELL": "/bin/sh"}, "build", "--strict", "--json"); err != nil {
			t.Fatalf("seed build failed: %v\n%s", err, out)
		}

		// 2. Break gitignored c/gen.go + edit unrelated a/a.go:
		//    - `gs verify --strict --no-cache` MUST still detect drift and FAIL (#25.1)!
		//    - `gs test --affected --strict` MUST propagate c:vet drift to b:test and FAIL (#25.2)!
		writeDemoFile(t, ws, "c/gen.go", "package c\n\nfunc GenVal() int { return 999 }\n")
		writeDemoFile(t, ws, "a/a.go", "package a\n\n// touch a\nfunc A() int { return 1 }\n")
		if out, err := runGSIn(ws, t.TempDir(), cacheDir, map[string]string{"SHELL": "/bin/sh"}, "verify", "--strict", "--no-cache", "--json"); err == nil {
			t.Fatalf("gs verify --strict --no-cache must detect gitignored drift and fail, got:\n%s", out)
		}
		if out, err := runGSIn(ws, t.TempDir(), cacheDir, map[string]string{"SHELL": "/bin/sh"}, "test", "--affected", "--strict", "--json"); err == nil {
			t.Fatalf("gs test --affected --strict must propagate library c:vet drift to b:test and fail, got:\n%s", out)
		}

		// 3. Clean tree + non-strict `gs verify --no-cache` with broken gitignored c/gen.go MUST FAIL (#25.4)!
		writeDemoFile(t, ws, "a/a.go", "package a\n\nfunc A() int { return 1 }\n")
		if out, err := runGSIn(ws, t.TempDir(), cacheDir, map[string]string{"SHELL": "/bin/sh"}, "verify", "--no-cache", "--json"); err == nil {
			t.Fatalf("non-strict gs verify --no-cache on clean tree with drifted input must fail, got:\n%s", out)
		}

		// 4. Restore c/gen.go, mutate SHELL=/bin/bash -> warm `gs build --strict` MUST invalidate and FAIL (#25.5/#24 D3)!
		writeDemoFile(t, ws, "c/gen.go", "package c\n\nfunc GenVal() int { return 1 }\n")
		t.Setenv("SHELL", "/bin/bash")
		if out, err := runGSIn(ws, t.TempDir(), cacheDir, map[string]string{"SHELL": "/bin/bash"}, "build", "--strict", "--json"); err == nil {
			t.Fatalf("warm gs build --strict must invalidate and fail when SHELL changes, got:\n%s", out)
		}
	})
}

func TestBuildCLILastReplayAndSharedCacheWorkspaceIsolation(t *testing.T) {
	runGSIn := func(dir, cacheDir string, args ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		r := cli.Runner{
			Stdout: &stdout,
			Stderr: &stderr,
			Dir:    dir,
			Home:   t.TempDir(),
			Env: map[string]string{
				"PATH":                   os.Getenv("PATH"),
				"HOME":                   os.Getenv("HOME"),
				"GOPATH":                 os.Getenv("GOPATH"),
				"GOCACHE":                os.Getenv("GOCACHE"),
				"GOMODCACHE":             os.Getenv("GOMODCACHE"),
				"GS_DISABLE_SELF_UPDATE": "1",
				"GS_NO_UPDATE_CHECK":     "1",
				"GS_BUILD_CACHE_DIR":     cacheDir,
			},
		}
		err := r.Run(context.Background(), args)
		return stdout.String(), err
	}

	sharedCache := t.TempDir()
	wsDemo := t.TempDir()
	wsOther := t.TempDir()

	writeDemoFile(t, wsDemo, "go.mod", "module example.com/demo\n\ngo 1.24\n")
	writeDemoFile(t, wsDemo, "p/p.go", "package p\n\nfunc V() int { return 1 }\n")
	writeDemoFile(t, wsDemo, "p/p_test.go", "package p\n\nimport \"testing\"\n\nfunc TestV(t *testing.T) { if V() != 1 { t.Fatal(\"bad\") } }\n")

	writeDemoFile(t, wsOther, "go.mod", "module example.com/other\n\ngo 1.24\n")
	writeDemoFile(t, wsOther, "q/q.go", "package q\n\nfunc Q() int { return 2 }\n")
	writeDemoFile(t, wsOther, "q/q_test.go", "package q\n\nimport \"testing\"\n\nfunc TestQ(t *testing.T) { if Q() != 2 { t.Fatal(\"bad\") } }\n")

	// 1. `--last` must replay the SAVED run's settings (tier=0, strict=false), NOT current invocation flags (--strict).
	outTier0, err := runGSIn(wsDemo, sharedCache, "verify", "--tier", "0", "--json")
	if err != nil {
		t.Fatalf("gs verify --tier 0 failed: %v\n%s", err, outTier0)
	}
	outLast, err := runGSIn(wsDemo, sharedCache, "verify", "--last", "--strict", "--tier", "2", "--json")
	if err != nil {
		t.Fatalf("gs verify --last failed: %v\n%s", err, outLast)
	}
	var lastParsed buildcmd.RunOutput
	if err := json.Unmarshal([]byte(outLast), &lastParsed); err != nil {
		t.Fatalf("unmarshal --last output: %v\n%s", err, outLast)
	}
	if lastParsed.Tier != 0 || lastParsed.Strict || !lastParsed.AffectedOnly {
		t.Fatalf("--last must preserve saved run settings (tier=0, strict=false, affected=true), got tier=%d strict=%v affected=%v",
			lastParsed.Tier, lastParsed.Strict, lastParsed.AffectedOnly)
	}

	// 2. Shared GS_BUILD_CACHE_DIR must isolate `--last` and `--failed` between workspaces.
	// Break wsDemo so its last run is a failure.
	writeDemoFile(t, wsDemo, "p/p.go", "package p\n\nfunc V() int { return 999 }\n")
	if _, err := runGSIn(wsDemo, sharedCache, "test", "--json"); err == nil {
		t.Fatal("expected wsDemo gs test to fail")
	}
	// Run a passing build in wsOther sharing the exact same GS_BUILD_CACHE_DIR.
	if outOther, err := runGSIn(wsOther, sharedCache, "test", "--json"); err != nil {
		t.Fatalf("wsOther gs test failed: %v\n%s", err, outOther)
	}

	// Back in wsDemo, `--last` must still show wsDemo's failed run (not wsOther's passing run).
	outDemoLast, err := runGSIn(wsDemo, sharedCache, "test", "--last", "--json")
	if err == nil {
		t.Fatalf("expected wsDemo --last to return its failed report, got success:\n%s", outDemoLast)
	}
	var demoLast buildcmd.RunOutput
	if jerr := json.Unmarshal([]byte(outDemoLast), &demoLast); jerr != nil {
		t.Fatalf("unmarshal demoLast: %v\n%s", jerr, outDemoLast)
	}
	if demoLast.Report.Summary.Status != "failed" || demoLast.Workspace != wsDemo {
		t.Fatalf("wsDemo --last was overwritten by wsOther: status=%q workspace=%q want=%q",
			demoLast.Report.Summary.Status, demoLast.Workspace, wsDemo)
	}

	// And wsOther `--last` must still show wsOther's passing run.
	outOtherLast, err := runGSIn(wsOther, sharedCache, "test", "--last", "--json")
	if err != nil {
		t.Fatalf("wsOther --last failed: %v\n%s", err, outOtherLast)
	}
	var otherLast buildcmd.RunOutput
	if jerr := json.Unmarshal([]byte(outOtherLast), &otherLast); jerr != nil {
		t.Fatalf("unmarshal otherLast: %v\n%s", jerr, outOtherLast)
	}
	if otherLast.Report.Summary.Status != "passed" || otherLast.Workspace != wsOther {
		t.Fatalf("wsOther --last mismatch: status=%q workspace=%q", otherLast.Report.Summary.Status, otherLast.Workspace)
	}

	// Fix wsDemo and run `--failed`: it must re-run wsDemo's previously failing target (//local/p:test) and pass!
	writeDemoFile(t, wsDemo, "p/p.go", "package p\n\nfunc V() int { return 1 }\n")
	outFailed, err := runGSIn(wsDemo, sharedCache, "test", "--failed", "--json")
	if err != nil {
		t.Fatalf("wsDemo --failed after fix should pass: %v\n%s", err, outFailed)
	}
	var failedParsed buildcmd.RunOutput
	if err := json.Unmarshal([]byte(outFailed), &failedParsed); err != nil {
		t.Fatalf("unmarshal --failed: %v\n%s", err, outFailed)
	}
	if failedParsed.Report.Summary.TargetsSelected != 1 || len(failedParsed.Report.ActionHandles) != 1 || failedParsed.Report.ActionHandles[0].Target != "//local/p:test" {
		t.Fatalf("wsDemo --failed did not target wsDemo's previously failed //local/p:test: %+v", failedParsed.Report.ActionHandles)
	}

	// 3. Content-addressed ActionResults remain shared across workspaces with the same cache dir.
	wsOtherClone := t.TempDir()
	writeDemoFile(t, wsOtherClone, "go.mod", "module example.com/other\n\ngo 1.24\n")
	writeDemoFile(t, wsOtherClone, "q/q.go", "package q\n\nfunc Q() int { return 2 }\n")
	writeDemoFile(t, wsOtherClone, "q/q_test.go", "package q\n\nimport \"testing\"\n\nfunc TestQ(t *testing.T) { if Q() != 2 { t.Fatal(\"bad\") } }\n")
	outClone, err := runGSIn(wsOtherClone, sharedCache, "test", "--json")
	if err != nil {
		t.Fatalf("wsOtherClone gs test failed: %v\n%s", err, outClone)
	}
	var cloneParsed buildcmd.RunOutput
	if err := json.Unmarshal([]byte(outClone), &cloneParsed); err != nil {
		t.Fatalf("unmarshal clone output: %v\n%s", err, outClone)
	}
	if cloneParsed.Report.Summary.TargetsCached != 1 || cloneParsed.Report.Summary.TargetsExecuted != 0 {
		t.Fatalf("expected shared CAS hit across workspaces, got %+v", cloneParsed.Report.Summary)
	}
}

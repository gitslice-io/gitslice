package golang

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gitslice.io/gitslice/build/diag"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
)

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

type recordingExecutor struct {
	reqs []buildexec.CommandRequest
}

func (r *recordingExecutor) Run(_ context.Context, req buildexec.CommandRequest) buildexec.CommandResult {
	r.reqs = append(r.reqs, req)
	return buildexec.CommandResult{ExitCode: 0}
}

func TestBatchStrategy_NoGOMAXPROCSAndStrictGrouping(t *testing.T) {
	bs := BatchStrategy{}

	makeAction := func(addr, modDir, platform string, mode graph.CacheMode, cmd []string, effEnv map[string]string) *graph.PlannedAction {
		return &graph.PlannedAction{
			Target: &graph.Target{
				Address:     addr,
				Language:    "go",
				Kind:        graph.KindVet,
				ModuleDir:   modDir,
				Platform:    platform,
				CacheMode:   mode,
				Command:     cmd,
				Env:         effEnv,
				PackagePath: "example.com/" + addr,
			},
			ActionKey:    "ak-" + addr,
			EffectiveEnv: effEnv,
			KeyInputs:    graph.ActionKeyInputs{Platform: platform, Env: effEnv},
		}
	}

	envA := map[string]string{"GOENV": "off", "GOWORK": "off", "GOFLAGS": "-mod=readonly"}
	envB := map[string]string{"GOENV": "off", "GOWORK": "off", "GOFLAGS": "-mod=readonly -tags=extra"}

	wave := []*graph.PlannedAction{
		makeAction("//a/p1:vet", "", "linux/amd64", graph.CacheStrict, []string{"go", "vet", "./p1"}, envA),
		makeAction("//a/p2:vet", "", "linux/amd64", graph.CacheStrict, []string{"go", "vet", "./p2"}, envA),
		// Different EffectiveEnv -> must NOT merge with p1/p2
		makeAction("//a/p3:vet", "", "linux/amd64", graph.CacheStrict, []string{"go", "vet", "./p3"}, envB),
		// Different Platform -> must NOT merge with p1/p2
		makeAction("//a/p4:vet", "", "darwin/arm64", graph.CacheStrict, []string{"go", "vet", "./p4"}, envA),
		// Different CacheMode -> must NOT merge with p1/p2
		makeAction("//a/p5:vet", "", "linux/amd64", graph.CacheNone, []string{"go", "vet", "./p5"}, envA),
		// Different command prefix -> must NOT merge with p1/p2
		makeAction("//a/p6:vet", "", "linux/amd64", graph.CacheStrict, []string{"go", "vet", "-composites=false", "./p6"}, envA),
	}

	batches, remaining := bs.Group(wave)
	if len(batches) != 1 {
		t.Fatalf("expected 1 batch (p1+p2), got %d batches: %+v", len(batches), batches)
	}
	if len(batches[0].Actions) != 2 {
		t.Fatalf("expected 2 actions in batch, got %d", len(batches[0].Actions))
	}
	if len(remaining) != 4 {
		t.Fatalf("expected 4 unbatched incompatible actions, got %d", len(remaining))
	}

	// Execute batch with batchCPUs=8 and verify GOMAXPROCS is NOT injected.
	rec := &recordingExecutor{}
	outcomes := bs.Execute(context.Background(), rec, t.TempDir(), nil, batches[0], 8)
	if len(outcomes) != 2 {
		t.Fatalf("expected 2 outcomes, got %d", len(outcomes))
	}
	if len(rec.reqs) != 1 {
		t.Fatalf("expected 1 batched exec call, got %d", len(rec.reqs))
	}
	if v, leaked := rec.reqs[0].TargetEnv["GOMAXPROCS"]; leaked {
		t.Fatalf("batch Execute must not inject unkeyed GOMAXPROCS, got GOMAXPROCS=%q", v)
	}
	if !rec.reqs[0].IsolateEnv {
		t.Fatalf("expected CacheStrict batch to preserve IsolateEnv=true")
	}
}

func TestDiscover_CompiledNonGoPackageFiles(t *testing.T) {
	ws := t.TempDir()
	writeTestFile(t, ws, "go.mod", "module example.com/cgoasm\n\ngo 1.24\n")
	writeTestFile(t, ws, "cgo/calc.go", "package cgo\n// #include \"calc.h\"\nimport \"C\"\nfunc Add(a, b int) int { return int(C.c_add(C.int(a), C.int(b))) }\n")
	writeTestFile(t, ws, "cgo/calc.c", "#include \"calc.h\"\nint c_add(int a, int b) { return a + b; }\n")
	writeTestFile(t, ws, "cgo/calc.h", "int c_add(int a, int b);\n")
	writeTestFile(t, ws, "cgo/extra.cc", "int cpp_helper() { return 1; }\n")
	writeTestFile(t, ws, "cgo/objc_darwin.mm", "// darwin only\n")
	writeTestFile(t, ws, "cgo/calc_test.go", "package cgo\nimport \"testing\"\nfunc TestAdd(t *testing.T) {}\n")

	writeTestFile(t, ws, "asm/add.go", "package asm\nfunc Add(a, b int) int\n")
	writeTestFile(t, ws, "asm/add_amd64.s", "TEXT ·Add(SB),0,$0-24\n\tRET\n")
	writeTestFile(t, ws, "asm/add_arm64.s", "TEXT ·Add(SB),0,$0-24\n\tRET\n")
	writeTestFile(t, ws, "asm/obj_linux_amd64.syso", "fake-syso")
	writeTestFile(t, ws, "asm/add_test.go", "package asm\nimport \"testing\"\nfunc TestAdd(t *testing.T) {}\n")

	g := graph.NewGraph("local")
	err := New().Discover(lang.DiscoverContext{
		WorkspaceRoot: ws,
		Account:       "local",
		Env:           map[string]string{"GOOS": "linux", "GOARCH": "amd64", "CGO_ENABLED": "1"},
	}, g)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	cgoVet := g.Targets["//local/cgo:vet"]
	cgoTest := g.Targets["//local/cgo:test"]
	if cgoVet == nil || cgoTest == nil {
		t.Fatalf("missing cgo targets")
	}
	for _, want := range []string{"cgo/calc.c", "cgo/calc.h", "cgo/extra.cc"} {
		if !slices.Contains(cgoVet.Inputs, want) {
			t.Errorf("cgo:vet.Inputs missing %s: %v", want, cgoVet.Inputs)
		}
		if !slices.Contains(cgoVet.NonTestInputs, want) {
			t.Errorf("cgo:vet.NonTestInputs missing %s: %v", want, cgoVet.NonTestInputs)
		}
		if !slices.Contains(cgoTest.Inputs, want) {
			t.Errorf("cgo:test.Inputs missing %s: %v", want, cgoTest.Inputs)
		}
	}
	if slices.Contains(cgoVet.Inputs, "cgo/objc_darwin.mm") {
		t.Errorf("linux/amd64 cgo:vet.Inputs should exclude darwin-only .mm file: %v", cgoVet.Inputs)
	}

	asmVet := g.Targets["//local/asm:vet"]
	if asmVet == nil {
		t.Fatalf("missing asm:vet target")
	}
	for _, want := range []string{"asm/add_amd64.s", "asm/obj_linux_amd64.syso"} {
		if !slices.Contains(asmVet.Inputs, want) {
			t.Errorf("asm:vet.Inputs missing %s: %v", want, asmVet.Inputs)
		}
	}
	if slices.Contains(asmVet.Inputs, "asm/add_arm64.s") {
		t.Errorf("linux/amd64 asm:vet.Inputs should exclude arm64 .s file: %v", asmVet.Inputs)
	}
}

func TestDiscover_MigrationsPackageAndOrphanedTestdata(t *testing.T) {
	ws := t.TempDir()
	writeTestFile(t, ws, "go.mod", "module example.com/migtd\n\ngo 1.24\n")
	// Root testdata with NO root .go files -> orphaned, must attach to module subpackages.
	writeTestFile(t, ws, "testdata/expected.txt", "root-fixture\n")
	writeTestFile(t, ws, "testdata/broken.go", "package broken\nfunc SyntaxErr( {\n")

	// Real Go package named `migrations` + non-Go SQL fixture inside it.
	writeTestFile(t, ws, "internal/migrations/migrate.go", "package migrations\nfunc Version() int { return 1 }\n")
	writeTestFile(t, ws, "internal/migrations/migrate_test.go", "package migrations\nimport \"testing\"\nfunc TestVersion(t *testing.T) {}\n")
	writeTestFile(t, ws, "internal/migrations/001_init.sql", "CREATE TABLE t (id INT);\n")

	// Parent package owning a non-Go `migrations_mysql/` directory.
	writeTestFile(t, ws, "store/store.go", "package store\nfunc Open() {}\n")
	writeTestFile(t, ws, "store/store_test.go", "package store\nimport \"testing\"\nfunc TestOpen(t *testing.T) {}\n")
	writeTestFile(t, ws, "store/migrations_mysql/001_mysql.sql", "CREATE TABLE m (id INT);\n")

	// Unrelated sibling package.
	writeTestFile(t, ws, "other/other.go", "package other\nfunc OK() bool { return true }\n")
	writeTestFile(t, ws, "other/other_test.go", "package other\nimport \"testing\"\nfunc TestOK(t *testing.T) {}\n")

	g := graph.NewGraph("local")
	if err := New().Discover(lang.DiscoverContext{WorkspaceRoot: ws, Account: "local", Env: map[string]string{}}, g); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	// testdata must NOT be discovered as a package.
	for addr := range g.Targets {
		if strings.Contains(addr, "testdata") {
			t.Fatalf("must not discover Go target inside testdata: %s", addr)
		}
	}

	// Real Go package `internal/migrations` MUST be discovered.
	migVet := g.Targets["//local/internal/migrations:vet"]
	migTest := g.Targets["//local/internal/migrations:test"]
	if migVet == nil || migTest == nil {
		t.Fatalf("real Go package internal/migrations was dropped! targets=%v", g.Targets)
	}
	if !slices.Contains(migTest.Inputs, "internal/migrations/001_init.sql") {
		t.Errorf("internal/migrations:test.Inputs missing own SQL file: %v", migTest.Inputs)
	}

	// Parent `store` owns `store/migrations_mysql/001_mysql.sql`, and `other` must NOT get it.
	storeTest := g.Targets["//local/store:test"]
	otherTest := g.Targets["//local/other:test"]
	if !slices.Contains(storeTest.Inputs, "store/migrations_mysql/001_mysql.sql") {
		t.Errorf("store:test.Inputs missing migrations_mysql SQL file: %v", storeTest.Inputs)
	}
	if slices.Contains(otherTest.Inputs, "store/migrations_mysql/001_mysql.sql") {
		t.Errorf("unrelated other:test.Inputs should not receive store's non-orphaned migration SQL: %v", otherTest.Inputs)
	}

	// Orphaned root testdata/expected.txt MUST attach to all module test packages.
	for _, addr := range []string{"//local/internal/migrations:test", "//local/store:test", "//local/other:test"} {
		tgt := g.Targets[addr]
		if !slices.Contains(tgt.Inputs, "testdata/expected.txt") {
			t.Errorf("%s missing orphaned root testdata/expected.txt: %v", addr, tgt.Inputs)
		}
	}
}

func TestDiscover_SanitizerBuildTags(t *testing.T) {
	ws := t.TempDir()
	writeTestFile(t, ws, "go.mod", "module example.com/san\n\ngo 1.24\n")
	writeTestFile(t, ws, "p/base.go", "package p\nfunc Base() int { return 1 }\n")
	writeTestFile(t, ws, "p/impl_race.go", "//go:build race\n\npackage p\nfunc Mode() string { return \"race\" }\n")
	writeTestFile(t, ws, "p/impl_norace.go", "//go:build !race\n\npackage p\nfunc Mode() string { return \"norace\" }\n")
	writeTestFile(t, ws, "p/impl_msan.go", "//go:build msan\n\npackage p\nfunc San() string { return \"msan\" }\n")
	writeTestFile(t, ws, "p/impl_asan.go", "//go:build asan\n\npackage p\nfunc San() string { return \"asan\" }\n")

	for _, tc := range []struct {
		goflags string
		want    string
		exclude string
	}{
		{"-race", "p/impl_race.go", "p/impl_norace.go"},
		{"--race=true", "p/impl_race.go", "p/impl_norace.go"},
		{"-race -race=false", "p/impl_norace.go", "p/impl_race.go"},
		{"-msan", "p/impl_msan.go", "p/impl_asan.go"},
		{"--asan=true", "p/impl_asan.go", "p/impl_msan.go"},
	} {
		// Probe whether native `go list` supports this sanitizer flag on this host
		// (e.g., hosts without clang/msan/asan libraries cannot run `go list -msan`).
		probeEnv := map[string]string{"GOFLAGS": tc.goflags, "GOWORK": "off", "GOENV": "off"}
		_, probeOK := runGoListJSON(ws, buildGoSubprocessEnv(probeEnv, goWorkConfig{}, false, "", nil), "-json", "./...")

		g := graph.NewGraph("local")
		err := New().Discover(lang.DiscoverContext{
			WorkspaceRoot: ws,
			Account:       "local",
			Env:           map[string]string{"GOFLAGS": tc.goflags},
		}, g)
		if err != nil {
			t.Fatalf("Discover(%q): %v", tc.goflags, err)
		}
		vet := g.Targets["//local/p:vet"]
		if vet == nil {
			t.Fatalf("GOFLAGS=%q: missing //local/p:vet target", tc.goflags)
		}
		if !probeOK {
			// Host toolchain does not support this sanitizer flag: adapter MUST fail closed.
			if vet.CacheMode != graph.CacheNone || vet.EffectiveInputCompleteness() != graph.InputsUncertain {
				t.Errorf("GOFLAGS=%q unsupported on host: expected fail-closed CacheNone+InputsUncertain, got mode=%s completeness=%s",
					tc.goflags, vet.CacheMode, vet.InputCompleteness)
			}
			continue
		}
		if !slices.Contains(vet.Inputs, tc.want) {
			t.Errorf("GOFLAGS=%q: expected %s in Inputs=%v", tc.goflags, tc.want, vet.Inputs)
		}
		if slices.Contains(vet.Inputs, tc.exclude) {
			t.Errorf("GOFLAGS=%q: did not expect %s in Inputs=%v", tc.goflags, tc.exclude, vet.Inputs)
		}
	}
}

func TestDiscover_GoModReplaceGoWorkAndGOENV(t *testing.T) {
	t.Run("go_mod_local_replace_alias", func(t *testing.T) {
		ws := t.TempDir()
		writeTestFile(t, ws, "actual/go.mod", "module example.com/actual\n\ngo 1.24\n")
		writeTestFile(t, ws, "actual/x.go", "package actual\nfunc Val() int { return 42 }\n")
		writeTestFile(t, ws, "app/go.mod", "module example.com/app\n\ngo 1.24\n\nrequire example.com/aliased v0.0.0\n\nreplace (\n\texample.com/aliased v0.0.0 => ../actual // local alias\n)\n")
		writeTestFile(t, ws, "app/app.go", "package app\nimport aliased \"example.com/aliased\"\nfunc Run() int { return aliased.Val() }\n")
		writeTestFile(t, ws, "app/app_test.go", "package app\nimport \"testing\"\nfunc TestRun(t *testing.T) {}\n")

		g := graph.NewGraph("local")
		if err := New().Discover(lang.DiscoverContext{WorkspaceRoot: ws, Account: "local", Env: map[string]string{}}, g); err != nil {
			t.Fatalf("Discover: %v", err)
		}
		appVet := g.Targets["//local/app:vet"]
		appTest := g.Targets["//local/app:test"]
		if !slices.Contains(appVet.Deps, "//local/actual:vet") {
			t.Fatalf("app:vet.Deps missing aliased local replace //local/actual:vet: %v", appVet.Deps)
		}
		if !slices.Contains(appTest.RuntimeDeps, "//local/actual:vet") {
			t.Fatalf("app:test.RuntimeDeps missing aliased local replace //local/actual:vet: %v", appTest.RuntimeDeps)
		}
		if appVet.Env["GOENV"] != "off" || appTest.Env["GOENV"] != "off" {
			t.Fatalf("expected GOENV=off on Go targets, got vet=%v test=%v", appVet.Env, appTest.Env)
		}
	})

	t.Run("go_work_overrides_go_mod_replace_and_tracks_go_work_sum", func(t *testing.T) {
		ws := t.TempDir()
		writeTestFile(t, ws, "go.work", "go 1.24\n\nuse (\n\t./moda\n\t./modb_work\n)\n")
		writeTestFile(t, ws, "go.work.sum", "example.com/dep v1.0.0 h1:abc=\n")
		writeTestFile(t, ws, "moda/go.mod", "module example.com/moda\n\ngo 1.24\n\nrequire example.com/modb v0.0.0\n\nreplace example.com/modb => ../modb_old\n")
		writeTestFile(t, ws, "moda/a.go", "package moda\nimport \"example.com/modb\"\nfunc Val() int { return modb.Val() }\n")
		writeTestFile(t, ws, "moda/a_test.go", "package moda\nimport \"testing\"\nfunc TestVal(t *testing.T) {}\n")
		writeTestFile(t, ws, "modb_old/go.mod", "module example.com/modb\n\ngo 1.24\n")
		writeTestFile(t, ws, "modb_old/b.go", "package modb\nfunc Val() int { return 42 }\n")
		writeTestFile(t, ws, "modb_work/go.mod", "module example.com/modb\n\ngo 1.24\n")
		writeTestFile(t, ws, "modb_work/b.go", "package modb\nfunc Val() int { return 999 }\n")

		// With GOWORK unset (default): go.work is active -> moda depends on modb_work, NOT modb_old.
		gWork := graph.NewGraph("local")
		if err := New().Discover(lang.DiscoverContext{WorkspaceRoot: ws, Account: "local", Env: map[string]string{}}, gWork); err != nil {
			t.Fatalf("Discover(go.work active): %v", err)
		}
		modaVet := gWork.Targets["//local/moda:vet"]
		modbOldVet := gWork.Targets["//local/modb_old:vet"]
		if !slices.Contains(modaVet.Deps, "//local/modb_work:vet") {
			t.Fatalf("expected moda:vet to depend on //local/modb_work:vet via go.work, got %v", modaVet.Deps)
		}
		if slices.Contains(modaVet.Deps, "//local/modb_old:vet") {
			t.Fatalf("moda:vet must not depend on overridden modb_old when go.work is active: %v", modaVet.Deps)
		}
		wantGoWork, _ := filepath.Abs(filepath.Join(ws, "go.work"))
		if modaVet.Env["GOWORK"] != wantGoWork {
			t.Fatalf("expected moda:vet GOWORK=%q, got %q", wantGoWork, modaVet.Env["GOWORK"])
		}
		if modbOldVet.Env["GOWORK"] != "off" {
			t.Fatalf("expected unlisted modb_old:vet GOWORK=off, got %q", modbOldVet.Env["GOWORK"])
		}
		if !slices.Contains(modaVet.Inputs, "go.work") || !slices.Contains(modaVet.Inputs, "go.work.sum") {
			t.Fatalf("expected go.work and go.work.sum in moda:vet.Inputs, got %v", modaVet.Inputs)
		}

		// With GOWORK=off: falls back to moda/go.mod replace -> modb_old.
		gOff := graph.NewGraph("local")
		if err := New().Discover(lang.DiscoverContext{WorkspaceRoot: ws, Account: "local", Env: map[string]string{"GOWORK": "off"}}, gOff); err != nil {
			t.Fatalf("Discover(GOWORK=off): %v", err)
		}
		modaOff := gOff.Targets["//local/moda:vet"]
		if !slices.Contains(modaOff.Deps, "//local/modb_old:vet") {
			t.Fatalf("expected moda:vet with GOWORK=off to depend on //local/modb_old:vet, got %v", modaOff.Deps)
		}
		if modaOff.Env["GOWORK"] != "off" {
			t.Fatalf("expected GOWORK=off, got %q", modaOff.Env["GOWORK"])
		}
	})

	t.Run("go_work_replace_overrides_go_mod_replace", func(t *testing.T) {
		ws := t.TempDir()
		writeTestFile(t, ws, "go.work", "go 1.24\n\nuse (\n\t./moda\n)\n\nreplace example.com/modb => ./modb_rep\n")
		writeTestFile(t, ws, "moda/go.mod", "module example.com/moda\n\ngo 1.24\n\nrequire example.com/modb v0.0.0\n\nreplace example.com/modb => ../modb_old\n")
		writeTestFile(t, ws, "moda/a.go", "package moda\nimport \"example.com/modb\"\nfunc V() int { return modb.Val() }\n")
		writeTestFile(t, ws, "modb_old/go.mod", "module example.com/modb\n\ngo 1.24\n")
		writeTestFile(t, ws, "modb_old/b.go", "package modb\nfunc Val() int { return 1 }\n")
		writeTestFile(t, ws, "modb_rep/go.mod", "module example.com/modb\n\ngo 1.24\n")
		writeTestFile(t, ws, "modb_rep/b.go", "package modb\nfunc Val() int { return 2 }\n")

		g := graph.NewGraph("local")
		if err := New().Discover(lang.DiscoverContext{WorkspaceRoot: ws, Account: "local", Env: map[string]string{}}, g); err != nil {
			t.Fatalf("Discover: %v", err)
		}
		modaVet := g.Targets["//local/moda:vet"]
		if !slices.Contains(modaVet.Deps, "//local/modb_rep:vet") {
			t.Fatalf("expected go.work replace to resolve //local/modb_rep:vet, got %v", modaVet.Deps)
		}
		if slices.Contains(modaVet.Deps, "//local/modb_old:vet") {
			t.Fatalf("moda:vet must not depend on overridden modb_old: %v", modaVet.Deps)
		}
	})

	t.Run("invalid_go_work_fails_closed_incomplete", func(t *testing.T) {
		ws := t.TempDir()
		// Native `go` rejects replacing a workspace module at all versions.
		writeTestFile(t, ws, "go.work", "go 1.24\n\nuse (\n\t./moda\n\t./modb_use\n)\n\nreplace example.com/modb => ./modb_rep\n")
		writeTestFile(t, ws, "moda/go.mod", "module example.com/moda\n\ngo 1.24\n")
		writeTestFile(t, ws, "moda/a.go", "package moda\nimport \"example.com/modb\"\nfunc V() int { return modb.Val() }\n")
		writeTestFile(t, ws, "modb_use/go.mod", "module example.com/modb\n\ngo 1.24\n")
		writeTestFile(t, ws, "modb_use/b.go", "package modb\nfunc Val() int { return 1 }\n")
		writeTestFile(t, ws, "modb_rep/go.mod", "module example.com/modb\n\ngo 1.24\n")
		writeTestFile(t, ws, "modb_rep/b.go", "package modb\nfunc Val() int { return 2 }\n")

		g := graph.NewGraph("local")
		if err := New().Discover(lang.DiscoverContext{WorkspaceRoot: ws, Account: "local", Env: map[string]string{}}, g); err != nil {
			t.Fatalf("Discover: %v", err)
		}
		modaVet := g.Targets["//local/moda:vet"]
		if modaVet == nil {
			t.Fatalf("expected fallback target //local/moda:vet when go list fails")
		}
		if modaVet.CacheMode != graph.CacheNone || modaVet.InputCompleteness != graph.InputsUncertain {
			t.Fatalf("expected fail-closed CacheNone/InputsUncertain on invalid go.work, got CacheMode=%s InputCompleteness=%s", modaVet.CacheMode, modaVet.InputCompleteness)
		}
	})

	t.Run("cyclic_test_dep_folds_extra_compile_files", func(t *testing.T) {
		ws := t.TempDir()
		writeTestFile(t, ws, "go.mod", "module example.com/cyc\n\ngo 1.24\n")
		writeTestFile(t, ws, "a/a.go", "package a\nfunc Base() int { return 1 }\n")
		writeTestFile(t, ws, "b/b.go", "package b\nimport \"example.com/cyc/a\"\nfunc Wrap() int { return a.Base() }\n")
		writeTestFile(t, ws, "b/asm_amd64.s", "TEXT ·noop(SB),0,$0\n\tRET\n")
		writeTestFile(t, ws, "a/a_test.go", "package a_test\nimport (\n\t\"testing\"\n\t\"example.com/cyc/b\"\n)\nfunc TestCycle(t *testing.T) { _ = b.Wrap() }\n")

		g := graph.NewGraph("local")
		if err := New().Discover(lang.DiscoverContext{
			WorkspaceRoot: ws,
			Account:       "local",
			Env:           map[string]string{"GOOS": "linux", "GOARCH": "amd64"},
		}, g); err != nil {
			t.Fatalf("Discover: %v", err)
		}
		aVet := g.Targets["//local/a:vet"]
		if !slices.Contains(aVet.Inputs, "b/asm_amd64.s") {
			t.Fatalf("expected cyclic test-dep ExtraCompileFiles b/asm_amd64.s folded into a:vet.Inputs, got %v", aVet.Inputs)
		}
	})
}

func TestDiscover_CrossOSBuildInputsAndDeps(t *testing.T) {
	ws := t.TempDir()
	writeTestFile(t, ws, "go.mod", "module example.com/cross\n\ngo 1.24\n")
	writeTestFile(t, ws, "plat/plat_linux.go", "package plat\nfunc OS() string { return \"linux\" }\n")
	writeTestFile(t, ws, "plat/plat_darwin.go", "package plat\nfunc OS() string { return \"darwin\" }\n")
	writeTestFile(t, ws, "plat/plat_windows.go", "package plat\nfunc OS() string { return \"windows\" }\n")
	writeTestFile(t, ws, "winonly/win_windows.go", "package winonly\nfunc Win() string { return \"win\" }\n")
	writeTestFile(t, ws, "cmd/app/main.go", "package main\nimport \"example.com/cross/plat\"\nfunc main() { _ = plat.OS() }\n")
	writeTestFile(t, ws, "cmd/app/run_windows.go", "package main\nimport \"example.com/cross/winonly\"\nfunc winHelper() string { return winonly.Win() }\n")

	g := graph.NewGraph("local")
	err := New().Discover(lang.DiscoverContext{
		WorkspaceRoot: ws,
		Account:       "local",
		Options:       map[string]string{"go.cross_os_targets": "cmd/app"},
		Env:           map[string]string{"GOOS": "linux", "GOARCH": "amd64"},
	}, g)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	darwinBuild := g.Targets["//local/cmd/app:build-darwin-arm64"]
	winBuild := g.Targets["//local/cmd/app:build-windows-arm64"]
	if darwinBuild == nil || winBuild == nil {
		t.Fatalf("missing cross-OS build targets")
	}
	if !slices.Contains(darwinBuild.Inputs, "plat/plat_darwin.go") {
		t.Errorf("build-darwin-arm64.Inputs missing plat/plat_darwin.go: %v", darwinBuild.Inputs)
	}
	if slices.Contains(darwinBuild.Inputs, "plat/plat_linux.go") {
		t.Errorf("build-darwin-arm64.Inputs should not contain linux-only file: %v", darwinBuild.Inputs)
	}
	for _, want := range []string{"cmd/app/run_windows.go", "plat/plat_windows.go", "winonly/win_windows.go"} {
		if !slices.Contains(winBuild.Inputs, want) {
			t.Errorf("build-windows-arm64.Inputs missing %s: %v", want, winBuild.Inputs)
		}
	}
	if darwinBuild.Env["GOENV"] != "off" || winBuild.Env["GOENV"] != "off" {
		t.Errorf("expected GOENV=off on cross builds")
	}
}

func TestDiscover_GitsliceRepoWithGoWork(t *testing.T) {
	// Verify discovery on the enclosing 7-module Gitslice monorepo succeeds
	// with go.work active and produces a valid acyclic graph.
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "go.work")); err != nil {
		t.Skip("enclosing go.work not present")
	}
	g := graph.NewGraph("local")
	if err := New().Discover(lang.DiscoverContext{
		WorkspaceRoot: repoRoot,
		Account:       "local",
		Env:           map[string]string{},
	}, g); err != nil {
		t.Fatalf("Discover on monorepo failed: %v", err)
	}
	if len(g.Targets) == 0 {
		t.Fatalf("expected targets in monorepo")
	}
	if _, err := g.TopoSort(); err != nil {
		t.Fatalf("monorepo graph has cycle: %v", err)
	}
	if buildGraphVet := g.Targets["//local/build/graph:vet"]; buildGraphVet == nil || buildGraphVet.Env["GOWORK"] == "" || buildGraphVet.Env["GOWORK"] == "off" {
		t.Fatalf("expected //local/build/graph:vet with active GOWORK, got %+v", buildGraphVet)
	}
}

func TestGoDiag_SoundnessFixes(t *testing.T) {
	// 1. TestMain / init() panic emits structured diagnostic (not 0 diagnostics).
	panicStream := `{"Action":"output","Package":"example.com/p","Output":"panic: init exploded\n"}
{"Action":"output","Package":"example.com/p","Output":"\t/repo/p/p_test.go:14 +0x25\n"}
{"Action":"output","Package":"example.com/p","Output":"FAIL\texample.com/p\t0.002s\n"}
{"Action":"fail","Package":"example.com/p","Elapsed":0.002}
`
	diags, _ := ParseGoTestJSON("//local/p:test", "p", panicStream)
	if len(diags) == 0 {
		t.Fatalf("expected diagnostic for init()/TestMain panic, got 0")
	}
	if !strings.Contains(diags[0].Message, "panic: init exploded") || diags[0].StartLine != 14 {
		t.Fatalf("unexpected panic diagnostic: %+v", diags[0])
	}

	// 2. cgo .c/.h and Plan 9 .s compile errors emit structured diagnostics.
	cgoErr := `{"Action":"build-output","ImportPath":"example.com/cgo","Output":"./calc.c:4:12: error: expected ';' before '}' token\n"}
{"Action":"build-output","ImportPath":"example.com/cgo","Output":"./calc.h:2:1: error: unknown type name 'bogus'\n"}
{"Action":"build-output","ImportPath":"example.com/cgo","Output":"add_amd64.s:3: illegal instruction\n"}
{"Action":"fail","Package":"example.com/cgo","FailedBuild":"example.com/cgo"}
`
	cDiags, _ := ParseGoTestJSON("//local/cgo:test", "cgo", cgoErr)
	if len(cDiags) != 3 {
		t.Fatalf("expected 3 cgo/asm diagnostics, got %d: %+v", len(cDiags), cDiags)
	}
	if cDiags[0].Severity != diag.SeverityError || cDiags[0].StartLine != 4 || cDiags[0].StartCol != 12 {
		t.Fatalf("unexpected first cgo diag: %+v", cDiags[0])
	}

	// 3. AuditGoTestFile detects deleted Example* functions.
	base := []byte("package p\nimport \"fmt\"\nfunc ExampleFoo() { fmt.Println(1) }\n")
	curr := []byte("package p\n")
	warns := AuditGoTestFile("p/example_test.go", base, curr)
	if len(warns) != 1 || warns[0].Kind != "deleted_test" || warns[0].Symbol != "ExampleFoo" {
		t.Fatalf("expected deleted_test warning for ExampleFoo, got %+v", warns)
	}
}

func TestDiscover_Round2PolishFixes(t *testing.T) {
	t.Run("vet_omits_trimpath_while_build_keeps_trimpath", func(t *testing.T) {
		ws := t.TempDir()
		writeTestFile(t, ws, "go.mod", "module example.com/trim\n\ngo 1.24\n")
		writeTestFile(t, ws, "cmd/app/main.go", "package main\nfunc main() {}\n")
		writeTestFile(t, ws, "cmd/app/main_test.go", "package main\nimport \"testing\"\nfunc TestMainOK(t *testing.T) {}\n")

		g := graph.NewGraph("local")
		if err := New().Discover(lang.DiscoverContext{
			WorkspaceRoot: ws,
			Account:       "local",
			Options:       map[string]string{"go.cross_os_targets": "cmd/app"},
			Env:           map[string]string{},
		}, g); err != nil {
			t.Fatalf("Discover: %v", err)
		}
		if strings.Contains(g.Targets["//local/cmd/app:vet"].Env["GOFLAGS"], "-trimpath") {
			t.Fatalf("go vet must omit -trimpath to avoid cgo GOCACHE crash, got %q", g.Targets["//local/cmd/app:vet"].Env["GOFLAGS"])
		}
		if strings.Contains(g.Targets["//local/cmd/app:test"].Env["GOFLAGS"], "-trimpath") {
			t.Fatalf("go test should omit -trimpath, got %q", g.Targets["//local/cmd/app:test"].Env["GOFLAGS"])
		}
		if !strings.Contains(g.Targets["//local/cmd/app:build"].Env["GOFLAGS"], "-trimpath") {
			t.Fatalf("go build should keep -trimpath, got %q", g.Targets["//local/cmd/app:build"].Env["GOFLAGS"])
		}
		if !strings.Contains(g.Targets["//local/cmd/app:build-darwin-arm64"].Env["GOFLAGS"], "-trimpath") {
			t.Fatalf("cross build should keep -trimpath, got %q", g.Targets["//local/cmd/app:build-darwin-arm64"].Env["GOFLAGS"])
		}
	})

	t.Run("explicit_GOENV_honored_while_unset_defaults_to_off", func(t *testing.T) {
		ws := t.TempDir()
		customGoEnv := filepath.Join(t.TempDir(), "custom.goenv")
		if err := os.WriteFile(customGoEnv, []byte("CGO_ENABLED=0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, ws, "go.mod", "module example.com/goenvtest\n\ngo 1.24\n")
		writeTestFile(t, ws, "p/cgo.go", "//go:build cgo\n\npackage p\nfunc Mode() string { return \"cgo\" }\n")
		writeTestFile(t, ws, "p/nocgo.go", "//go:build !cgo\n\npackage p\nfunc Mode() string { return \"nocgo\" }\n")

		// Unset GOENV -> defaults to "off" (isolates ambient ~/.config/go/env).
		gDefault := graph.NewGraph("local")
		if err := New().Discover(lang.DiscoverContext{WorkspaceRoot: ws, Account: "local", Env: map[string]string{}}, gDefault); err != nil {
			t.Fatalf("Discover(default): %v", err)
		}
		if got := gDefault.Targets["//local/p:vet"].Env["GOENV"]; got != "off" {
			t.Fatalf("unset GOENV should default to off, got %q", got)
		}

		// Explicit GOENV -> honored in target Env and build context (CGO_ENABLED=0 -> nocgo.go!).
		gCustom := graph.NewGraph("local")
		if err := New().Discover(lang.DiscoverContext{
			WorkspaceRoot: ws,
			Account:       "local",
			Env:           map[string]string{"GOENV": customGoEnv},
		}, gCustom); err != nil {
			t.Fatalf("Discover(custom GOENV): %v", err)
		}
		vet := gCustom.Targets["//local/p:vet"]
		if vet.Env["GOENV"] != customGoEnv {
			t.Fatalf("expected explicit GOENV=%q to be preserved, got %q", customGoEnv, vet.Env["GOENV"])
		}
		if !slices.Contains(vet.Inputs, "p/nocgo.go") || slices.Contains(vet.Inputs, "p/cgo.go") {
			t.Fatalf("expected explicit GOENV CGO_ENABLED=0 to select p/nocgo.go, got Inputs=%v", vet.Inputs)
		}
	})

	t.Run("cgo_header_only_subdirectories_and_transitive_includes", func(t *testing.T) {
		ws := t.TempDir()
		writeTestFile(t, ws, "go.mod", "module example.com/cgoinc\n\ngo 1.24\n")
		writeTestFile(t, ws, "pkg/include/calc.h", "#include \"nested/defs.h\"\nint c_val(void);\n")
		writeTestFile(t, ws, "pkg/include/nested/defs.h", "#define VAL 42\n")
		writeTestFile(t, ws, "extinc/flag.h", "#define EXT_FLAG 1\n")
		writeTestFile(t, ws, "pkg/calc.go", "package pkg\n/*\n#cgo CFLAGS: -I${SRCDIR}/../extinc\n#include \"include/calc.h\"\n#include \"flag.h\"\n*/\nimport \"C\"\nfunc Val() int { return int(C.VAL) + int(C.EXT_FLAG) }\n")
		writeTestFile(t, ws, "pkg/calc_test.go", "package pkg\nimport \"testing\"\nfunc TestVal(t *testing.T) {}\n")

		g := graph.NewGraph("local")
		if err := New().Discover(lang.DiscoverContext{
			WorkspaceRoot: ws,
			Account:       "local",
			Env:           map[string]string{"GOOS": "linux", "GOARCH": "amd64", "CGO_ENABLED": "1"},
		}, g); err != nil {
			t.Fatalf("Discover: %v", err)
		}
		vet := g.Targets["//local/pkg:vet"]
		tst := g.Targets["//local/pkg:test"]
		for _, want := range []string{"pkg/include/calc.h", "pkg/include/nested/defs.h", "extinc/flag.h"} {
			if !slices.Contains(vet.Inputs, want) {
				t.Errorf("pkg:vet.Inputs missing cgo subdir header %s: %v", want, vet.Inputs)
			}
			if !slices.Contains(vet.NonTestInputs, want) {
				t.Errorf("pkg:vet.NonTestInputs missing cgo subdir header %s: %v", want, vet.NonTestInputs)
			}
			if !slices.Contains(tst.Inputs, want) {
				t.Errorf("pkg:test.Inputs missing cgo subdir header %s: %v", want, tst.Inputs)
			}
		}
	})

	t.Run("relative_GOWORK_resolved_to_absolute_path_for_submodules", func(t *testing.T) {
		ws := t.TempDir()
		writeTestFile(t, ws, "custom.work", "go 1.24\n\nuse (\n\t./moda\n\t./modb\n)\n")
		writeTestFile(t, ws, "moda/go.mod", "module example.com/moda\n\ngo 1.24\n")
		writeTestFile(t, ws, "moda/a.go", "package moda\nimport \"example.com/modb\"\nfunc V() int { return modb.V() }\n")
		writeTestFile(t, ws, "modb/go.mod", "module example.com/modb\n\ngo 1.24\n")
		writeTestFile(t, ws, "modb/b.go", "package modb\nfunc V() int { return 1 }\n")

		g := graph.NewGraph("local")
		if err := New().Discover(lang.DiscoverContext{
			WorkspaceRoot: ws,
			Account:       "local",
			Env:           map[string]string{"GOWORK": "./custom.work"},
		}, g); err != nil {
			t.Fatalf("Discover: %v", err)
		}
		wantAbs, _ := filepath.Abs(filepath.Join(ws, "custom.work"))
		modaVet := g.Targets["//local/moda:vet"]
		if modaVet.Env["GOWORK"] != wantAbs {
			t.Fatalf("expected absolute GOWORK=%q for submodule moda, got %q", wantAbs, modaVet.Env["GOWORK"])
		}
		if !slices.Contains(modaVet.Deps, "//local/modb:vet") {
			t.Fatalf("expected moda:vet to depend on //local/modb:vet via custom.work, got %v", modaVet.Deps)
		}
	})
}

func TestDiscover_V6ReviewSoundnessFixes(t *testing.T) {
	t.Run("goamd64_arch_feature_tags_honor_effective_env_not_host_tooltags", func(t *testing.T) {
		ws := t.TempDir()
		writeTestFile(t, ws, "go.mod", "module example.com/archtags\n\ngo 1.24\n")
		writeTestFile(t, ws, "p/base.go", "package p\nfunc Base() int { return 1 }\n")
		writeTestFile(t, ws, "p/v2.go", "//go:build amd64.v2\n\npackage p\nfunc V2() int { return 2 }\n")
		writeTestFile(t, ws, "p/v3.go", "//go:build amd64.v3\n\npackage p\nfunc V3() int { return 3 }\n")

		gV1 := graph.NewGraph("local")
		if err := New().Discover(lang.DiscoverContext{
			WorkspaceRoot: ws,
			Account:       "local",
			Env:           map[string]string{"GOOS": "linux", "GOARCH": "amd64", "GOAMD64": "v1"},
		}, gV1); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(gV1.Targets["//local/p:vet"].Inputs, "p/v2.go") {
			t.Fatalf("GOAMD64=v1 must NOT include p/v2.go: %v", gV1.Targets["//local/p:vet"].Inputs)
		}

		gV2 := graph.NewGraph("local")
		if err := New().Discover(lang.DiscoverContext{
			WorkspaceRoot: ws,
			Account:       "local",
			Env:           map[string]string{"GOOS": "linux", "GOARCH": "amd64", "GOAMD64": "v2"},
		}, gV2); err != nil {
			t.Fatal(err)
		}
		v2Inputs := gV2.Targets["//local/p:vet"].Inputs
		if !slices.Contains(v2Inputs, "p/v2.go") || slices.Contains(v2Inputs, "p/v3.go") {
			t.Fatalf("GOAMD64=v2 must include p/v2.go and exclude p/v3.go, got %v", v2Inputs)
		}
	})

	t.Run("goenv_goflags_consistent_between_discovery_and_execution", func(t *testing.T) {
		t.Setenv("GOFLAGS", "")
		ws := t.TempDir()
		goenvPath := filepath.Join(t.TempDir(), "custom.env")
		if err := os.WriteFile(goenvPath, []byte("GOFLAGS=-tags=custom\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, ws, "go.mod", "module example.com/goenvflags\n\ngo 1.24\n")
		writeTestFile(t, ws, "p/custom.go", "//go:build custom\n\npackage p\nfunc Mode() string { return \"custom\" }\n")
		writeTestFile(t, ws, "p/default.go", "//go:build !custom\n\npackage p\nfunc Mode() string { return \"default\" }\n")
		writeTestFile(t, ws, "p/p_test.go", "package p\nimport \"testing\"\nfunc TestMode(t *testing.T) {}\n")

		g := graph.NewGraph("local")
		if err := New().Discover(lang.DiscoverContext{
			WorkspaceRoot: ws,
			Account:       "local",
			Env:           map[string]string{"GOENV": goenvPath},
		}, g); err != nil {
			t.Fatal(err)
		}
		vet := g.Targets["//local/p:vet"]
		tst := g.Targets["//local/p:test"]
		if !slices.Contains(vet.Inputs, "p/custom.go") || slices.Contains(vet.Inputs, "p/default.go") {
			t.Fatalf("expected GOENV GOFLAGS=-tags=custom to match p/custom.go, got %v", vet.Inputs)
		}
		if !strings.Contains(vet.Env["GOFLAGS"], "-tags=custom") || !strings.Contains(tst.Env["GOFLAGS"], "-tags=custom") {
			t.Fatalf("execution target GOFLAGS must preserve GOENV -tags=custom, got vet=%q test=%q", vet.Env["GOFLAGS"], tst.Env["GOFLAGS"])
		}
	})

	t.Run("testdata_hidden_and_underscore_subdirs_and_package_local_data", func(t *testing.T) {
		ws := t.TempDir()
		writeTestFile(t, ws, "go.mod", "module example.com/tdhidden\n\ngo 1.24\n")
		writeTestFile(t, ws, "a/a.go", "package a\nfunc OK() bool { return true }\n")
		writeTestFile(t, ws, "a/a_test.go", "package a\nimport \"testing\"\nfunc TestOK(t *testing.T) {}\n")
		writeTestFile(t, ws, "a/testdata/.cases/input.txt", "hidden-case\n")
		writeTestFile(t, ws, "a/testdata/_private/input.txt", "underscore-case\n")
		writeTestFile(t, ws, "a/config.json", `{"ok":true}`)

		g := graph.NewGraph("local")
		if err := New().Discover(lang.DiscoverContext{
			WorkspaceRoot: ws,
			Account:       "local",
			Env:           map[string]string{},
		}, g); err != nil {
			t.Fatal(err)
		}
		tst := g.Targets["//local/a:test"]
		if tst == nil {
			t.Fatal("missing //local/a:test")
		}
		for _, want := range []string{"a/testdata/.cases/input.txt", "a/testdata/_private/input.txt", "a/config.json"} {
			if !slices.Contains(tst.Inputs, want) {
				t.Errorf("//local/a:test.Inputs missing %s: %v", want, tst.Inputs)
			}
		}
	})

	t.Run("mod_vendor_tracks_vendored_sources_and_fails_closed_when_incomplete", func(t *testing.T) {
		ws := t.TempDir()
		writeTestFile(t, ws, "go.mod", "module example.com/vendored\n\ngo 1.24\n\nrequire example.com/ext v1.0.0\n")
		writeTestFile(t, ws, "a/a.go", "package a\nimport \"example.com/ext/lib\"\nfunc V() int { return lib.Val() }\n")
		writeTestFile(t, ws, "a/a_test.go", "package a\nimport \"testing\"\nfunc TestV(t *testing.T) {}\n")
		writeTestFile(t, ws, "vendor/modules.txt", "# example.com/ext v1.0.0\n## explicit; go 1.24\nexample.com/ext/lib\n")
		writeTestFile(t, ws, "vendor/example.com/ext/lib/lib.go", "package lib\nfunc Val() int { return 42 }\n")

		g := graph.NewGraph("local")
		if err := New().Discover(lang.DiscoverContext{
			WorkspaceRoot: ws,
			Account:       "local",
			Env:           map[string]string{"GOFLAGS": "-mod=vendor"},
		}, g); err != nil {
			t.Fatal(err)
		}
		vet := g.Targets["//local/a:vet"]
		tst := g.Targets["//local/a:test"]
		for _, want := range []string{"vendor/modules.txt", "vendor/example.com/ext/lib/lib.go"} {
			if !slices.Contains(vet.Inputs, want) {
				t.Errorf("vet.Inputs missing vendored file %s: %v", want, vet.Inputs)
			}
			if !slices.Contains(tst.Inputs, want) {
				t.Errorf("test.Inputs missing vendored file %s: %v", want, tst.Inputs)
			}
		}
		if tst.EffectiveCacheMode() != graph.CacheStrict {
			t.Fatalf("expected CacheStrict when vendor closure is complete, got %s", tst.EffectiveCacheMode())
		}

		// Removing the vendored package must fail closed to CacheNone.
		if err := os.RemoveAll(filepath.Join(ws, "vendor")); err != nil {
			t.Fatal(err)
		}
		gMissing := graph.NewGraph("local")
		if err := New().Discover(lang.DiscoverContext{
			WorkspaceRoot: ws,
			Account:       "local",
			Env:           map[string]string{"GOFLAGS": "-mod=vendor"},
		}, gMissing); err != nil {
			t.Fatal(err)
		}
		if got := gMissing.Targets["//local/a:test"].EffectiveCacheMode(); got != graph.CacheNone {
			t.Fatalf("expected CacheNone when -mod=vendor closure cannot be resolved, got %s", got)
		}
	})

	t.Run("strip_ambient_test_filter_flags_preserves_build_tags", func(t *testing.T) {
		cleaned, stripped := StripGoTestFilterFlags("-tags=custom -run=TestOther -skip TestBad -short -fuzz=FuzzX -test.run=^None$")
		if cleaned != "-tags=custom" {
			t.Fatalf("expected cleaned GOFLAGS=\"-tags=custom\", got %q (stripped=%v)", cleaned, stripped)
		}
		if len(stripped) < 5 {
			t.Fatalf("expected all test filter flags stripped, got %v", stripped)
		}
	})

	t.Run("cross_os_includes_nested_go_module_binaries", func(t *testing.T) {
		ws := t.TempDir()
		writeTestFile(t, ws, "go.work", "go 1.24\n\nuse (\n\t.\n\t./cli\n)\n")
		writeTestFile(t, ws, "go.mod", "module example.com/root\n\ngo 1.24\n")
		writeTestFile(t, ws, "cmd/gs/main.go", "package main\nfunc main() {}\n")
		writeTestFile(t, ws, "cli/go.mod", "module example.com/root/cli\n\ngo 1.24\n")
		writeTestFile(t, ws, "cli/cmd/gs/main.go", "package main\nfunc main() {}\n")
		writeTestFile(t, ws, "cli/cmd/gs/win_windows.go", "package main\nfunc winOnly() {}\n")

		g := graph.NewGraph("local")
		if err := New().Discover(lang.DiscoverContext{
			WorkspaceRoot: ws,
			Account:       "local",
			Options:       map[string]string{"go.cross_os_targets": "cmd/gs,cli/cmd/gs"},
			Env:           map[string]string{},
		}, g); err != nil {
			t.Fatal(err)
		}
		for _, addr := range []string{
			"//local/cmd/gs:build-darwin-arm64",
			"//local/cmd/gs:build-windows-arm64",
			"//local/cli/cmd/gs:build-darwin-arm64",
			"//local/cli/cmd/gs:build-windows-arm64",
		} {
			tgt := g.Targets[addr]
			if tgt == nil {
				t.Fatalf("missing expected cross-OS target %s", addr)
			}
			if strings.HasPrefix(addr, "//local/cli/") && tgt.ModuleDir != "cli" {
				t.Fatalf("expected ModuleDir=\"cli\" for %s, got %q", addr, tgt.ModuleDir)
			}
		}
		winTarget := g.Targets["//local/cli/cmd/gs:build-windows-arm64"]
		if !slices.Contains(winTarget.Inputs, "cli/cmd/gs/win_windows.go") {
			t.Fatalf("expected windows cross target to track cli/cmd/gs/win_windows.go, got %v", winTarget.Inputs)
		}
	})
}

func TestDiscover_BrokenGoModFailsClosed(t *testing.T) {
	t.Run("solo_broken_gomod_missing_module_directive", func(t *testing.T) {
		ws := t.TempDir()
		writeTestFile(t, ws, "go.mod", "go 1.24\n")
		writeTestFile(t, ws, "app/app.go", "package app\nfunc OK() int { return 1 }\n")

		g := graph.NewGraph("local")
		if err := New().Discover(lang.DiscoverContext{WorkspaceRoot: ws, Account: "local", Env: map[string]string{}}, g); err != nil {
			t.Fatalf("Discover: %v", err)
		}
		if len(g.Targets) == 0 {
			t.Fatal("broken go.mod must NOT produce 0 targets")
		}
		foundBroken := false
		for _, tgt := range g.Targets {
			if tgt.CacheMode == graph.CacheNone && tgt.EffectiveInputCompleteness() == graph.InputsUncertain && slices.Contains(tgt.Inputs, "go.mod") {
				foundBroken = true
			}
		}
		if !foundBroken {
			t.Fatalf("expected fail-closed target tracking go.mod, got %+v", g.Targets)
		}
	})

	t.Run("broken_module_alongside_healthy_module", func(t *testing.T) {
		ws := t.TempDir()
		writeTestFile(t, ws, "good/go.mod", "module example.com/good\n\ngo 1.24\n")
		writeTestFile(t, ws, "good/p/p.go", "package p\nfunc OK() int { return 1 }\n")
		writeTestFile(t, ws, "bad/go.mod", "go 1.24\n")
		writeTestFile(t, ws, "bad/q/q.go", "package q\nfunc Q() int { return 2 }\n")

		g := graph.NewGraph("local")
		if err := New().Discover(lang.DiscoverContext{WorkspaceRoot: ws, Account: "local", Env: map[string]string{}}, g); err != nil {
			t.Fatalf("Discover: %v", err)
		}
		if g.Targets["//local/good/p:vet"] == nil {
			t.Fatalf("missing healthy module target //local/good/p:vet")
		}
		badTarget := g.Targets["//local/bad/q:vet"]
		if badTarget == nil {
			t.Fatalf("missing broken module target //local/bad/q:vet; targets=%v", g.Targets)
		}
		if badTarget.CacheMode != graph.CacheNone || badTarget.EffectiveInputCompleteness() != graph.InputsUncertain {
			t.Fatalf("expected broken module target to fail closed, got mode=%s completeness=%s", badTarget.CacheMode, badTarget.InputCompleteness)
		}
		if !slices.Contains(badTarget.Inputs, "bad/go.mod") {
			t.Fatalf("expected broken module target to include bad/go.mod in Inputs, got %v", badTarget.Inputs)
		}
	})
}

func TestDiscover_PerModuleReplaceIsolationUnderGOWORKOff(t *testing.T) {
	ws := t.TempDir()
	writeTestFile(t, ws, "liba/go.mod", "module example.com/shared\n\ngo 1.24\n")
	writeTestFile(t, ws, "liba/shared.go", "package shared\nfunc Get() int { return 1 }\n")
	writeTestFile(t, ws, "libb/go.mod", "module example.com/shared\n\ngo 1.24\n")
	writeTestFile(t, ws, "libb/shared.go", "package shared\nfunc Get() int { return 2 }\n")

	writeTestFile(t, ws, "moda/go.mod", "module example.com/moda\n\ngo 1.24\n\nrequire example.com/shared v0.0.0\n\nreplace example.com/shared => ../liba\n")
	writeTestFile(t, ws, "moda/a.go", "package moda\nimport \"example.com/shared\"\nfunc A() int { return shared.Get() }\n")

	writeTestFile(t, ws, "modb/go.mod", "module example.com/modb\n\ngo 1.24\n\nrequire example.com/shared v0.0.0\n\nreplace example.com/shared => ../libb\n")
	writeTestFile(t, ws, "modb/b.go", "package modb\nimport \"example.com/shared\"\nfunc B() int { return shared.Get() }\n")

	g := graph.NewGraph("local")
	if err := New().Discover(lang.DiscoverContext{
		WorkspaceRoot: ws,
		Account:       "local",
		Env:           map[string]string{"GOWORK": "off"},
	}, g); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	aVet := g.Targets["//local/moda:vet"]
	bVet := g.Targets["//local/modb:vet"]
	if aVet == nil || bVet == nil {
		t.Fatalf("missing moda/modb vet targets: %v", g.Targets)
	}
	if !slices.Contains(aVet.Deps, "//local/liba:vet") || slices.Contains(aVet.Deps, "//local/libb:vet") {
		t.Fatalf("moda:vet must depend strictly on //local/liba:vet (not libb): deps=%v inputs=%v", aVet.Deps, aVet.Inputs)
	}
	if !slices.Contains(bVet.Deps, "//local/libb:vet") || slices.Contains(bVet.Deps, "//local/liba:vet") {
		t.Fatalf("modb:vet must depend strictly on //local/libb:vet (not liba): deps=%v inputs=%v", bVet.Deps, bVet.Inputs)
	}
}

package engine_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"gitslice.io/gitslice/build/cache"
	"gitslice.io/gitslice/build/diag"
	"gitslice.io/gitslice/build/engine"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
	"gitslice.io/gitslice/build/lang/all"
	"gitslice.io/gitslice/build/workspace"
)

func copyTree(t *testing.T, srcRoot, dstRoot string) {
	t.Helper()
	err := filepath.WalkDir(srcRoot, func(srcPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcRoot, srcPath)
		if err != nil {
			return err
		}
		dstPath := filepath.Join(dstRoot, rel)
		if d.IsDir() {
			return os.MkdirAll(dstPath, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(srcPath)
			if err != nil {
				return err
			}
			return os.Symlink(target, dstPath)
		}
		in, err := os.Open(srcPath)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	})
	if err != nil {
		t.Fatalf("copyTree %s -> %s: %v", srcRoot, dstRoot, err)
	}
}

func runNativeGoVetOracle(t *testing.T, wsRoot string) (bool, string) {
	t.Helper()
	cmd := exec.Command("go", "vet", "./...")
	cmd.Dir = wsRoot
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-buildvcs=false")
	out, err := cmd.CombinedOutput()
	return err == nil, string(out)
}

func writeMutationFixtureWorkspace(t *testing.T, ws string) {
	t.Helper()
	writeFile(t, ws, "go.mod", "module example.com/diffmut\n\ngo 1.24\n")

	// core: base library with helper file, cross-file unexported reachable struct,
	// iota const block, and Example* test.
	writeFile(t, ws, "core/core.go", `package core

const (
	ModeA = iota
	ModeB
)

// Core doc comment.
func Val() int { return helperVal() }

// DeepOnly is wrapped by mid and asserted only in app (3-hop transitive chain).
func DeepOnly() int { return 100 }

func GetHidden() hidden { return hidden{N: 7} }
`)
	writeFile(t, ws, "core/helper.go", `package core

func helperVal() int { return 10 }
`)
	writeFile(t, ws, "core/hidden.go", `package core

type hidden struct {
	N int
}
`)
	writeFile(t, ws, "core/core_test.go", `package core

import (
	"fmt"
	"testing"
)

func TestVal(t *testing.T) {
	if Val() != 10 {
		t.Fatalf("got Val()=%d, want 10", Val())
	}
}

func TestMode(t *testing.T) {
	if ModeB != 1 {
		t.Fatalf("got ModeB=%d, want 1", ModeB)
	}
}

func ExampleVal() {
	fmt.Println(Val())
	// Output: 10
}
`)

	// mid: intermediate compile dep on core + unordered Example* output test.
	writeFile(t, ws, "mid/mid.go", `package mid

import "example.com/diffmut/core"

func Compute() int { return core.Val() * 2 }
func DeepWrap() int { return core.DeepOnly() }
`)
	writeFile(t, ws, "mid/mid_test.go", `package mid

import (
	"fmt"
	"testing"
)

func TestCompute(t *testing.T) {
	if Compute() != 20 {
		t.Fatalf("got Compute()=%d, want 20", Compute())
	}
}

func ExampleCompute_unordered() {
	fmt.Println("alpha")
	fmt.Println("beta")
	// Unordered output:
	// beta
	// alpha
}
`)

	// testhelper: imported ONLY by app/app_test.go (acyclic test-only dep).
	writeFile(t, ws, "testhelper/helper.go", `package testhelper

func Expected() int { return 42 }
`)

	// app: consumer of mid (3-hop core->mid->app), test-only dep on testhelper,
	// testdata/ fixtures, and tracked host env var checks.
	writeFile(t, ws, ".gitignore", "app/gen_ignored.go\n")
	writeFile(t, ws, "app/gen_ignored.go", "package app\n\nfunc GenTag() string { return \"gen-ok\" }\n")
	writeFile(t, ws, "app/app.go", `package app

import (
	"os"

	"example.com/diffmut/mid"
)

// App doc comment.
func Run() int { return mid.Compute() + 22 }
func DeepRun() int { return mid.DeepWrap() }
func EnvSummary() string {
	return os.Getenv("NODE_ENV") + "|" + os.Getenv("LC_ALL") + "|" + os.Getenv("CPATH")
}
`)
	writeFile(t, ws, "app/app_test.go", `package app

import (
	"os"
	"strings"
	"testing"

	"example.com/diffmut/testhelper"
)

func TestRun(t *testing.T) {
	if Run() != testhelper.Expected() {
		t.Fatalf("got Run()=%d, want %d", Run(), testhelper.Expected())
	}
}

func TestDeepRun(t *testing.T) {
	if DeepRun() != 100 {
		t.Fatalf("got DeepRun()=%d, want 100", DeepRun())
	}
}

func TestFixture(t *testing.T) {
	b, err := os.ReadFile("testdata/expected.txt")
	if err != nil {
		t.Fatalf("read testdata: %v", err)
	}
	if strings.TrimSpace(string(b)) != "fixture-ok" {
		t.Fatalf("unexpected fixture %q", string(b))
	}
}

func TestSymlinkIdentity(t *testing.T) {
	target, err := os.Readlink("testdata/link")
	if err != nil || target != "link_a.txt" {
		t.Fatalf("unexpected symlink target %q err=%v", target, err)
	}
}

func TestSecretFilePerm(t *testing.T) {
	info, err := os.Stat("testdata/secret.key")
	if err != nil {
		t.Fatalf("stat secret.key: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("unsafe secret.key perm %o, want 600", info.Mode().Perm())
	}
}

func TestGenIgnored(t *testing.T) {
	if got := GenTag(); got != "gen-ok" {
		t.Fatalf("unexpected GenTag=%q", got)
	}
}

func TestTrackedEnv(t *testing.T) {
	const want = "development|C|/opt/diff-base"
	if got := EnvSummary(); got != want {
		t.Fatalf("unexpected env summary %q, want %q", got, want)
	}
}
`)
	writeFile(t, ws, "app/testdata/expected.txt", "fixture-ok\n")
	writeFile(t, ws, "app/testdata/not_a_pkg.go", "package broken\nfunc SyntaxError( {\n")
	writeFile(t, ws, "app/testdata/link_a.txt", "identical-link-bytes\n")
	writeFile(t, ws, "app/testdata/link_b.txt", "identical-link-bytes\n")
	if err := os.Symlink("link_a.txt", filepath.Join(ws, "app/testdata/link")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "app/testdata/secret.key", "top-secret\n")
	if err := os.Chmod(filepath.Join(ws, "app/testdata/secret.key"), 0o600); err != nil {
		t.Fatal(err)
	}

	// notest: test-less consumer of core (exposes stale :vet early-cutoff hits).
	writeFile(t, ws, "notest/notest.go", `package notest

import "example.com/diffmut/core"

var HiddenN int = core.GetHidden().N
var _ [1 - core.ModeB]struct{}
var _ [core.ModeB - 1]struct{}
`)

	// cyca / cycb: external test package cycle (package cyca_test -> cycb -> cyca).
	writeFile(t, ws, "cyca/a.go", `package cyca

func Base() int { return 10 }
`)
	writeFile(t, ws, "cycb/b.go", `package cycb

import "example.com/diffmut/cyca"

func Wrap() int { return cyca.Base() + 5 }
`)
	writeFile(t, ws, "cyca/a_test.go", `package cyca_test

import (
	"testing"

	"example.com/diffmut/cyca"
	"example.com/diffmut/cycb"
)

func TestCycle(t *testing.T) {
	if got := cyca.Base() + cycb.Wrap(); got != 25 {
		t.Fatalf("got %d, want 25", got)
	}
}
`)

	// assets: //go:embed after declarations + multiple files + directory embed.
	writeFile(t, ws, "assets/one.txt", "one")
	writeFile(t, ws, "assets/two.txt", "two")
	writeFile(t, ws, "assets/sub/item.txt", "sub-item")
	writeFile(t, ws, "assets/assets.go", `package assets

import "embed"

var Header = "declared-before-embed"

//go:embed one.txt
var One string

//go:embed two.txt
var Two string

//go:embed sub
var SubFS embed.FS
`)
	writeFile(t, ws, "assets/assets_test.go", `package assets

import "testing"

func TestAssets(t *testing.T) {
	if One != "one" {
		t.Fatalf("got One=%q, want one", One)
	}
	if Two != "two" {
		t.Fatalf("got Two=%q, want two", Two)
	}
	raw, err := SubFS.ReadFile("sub/item.txt")
	if err != nil || string(raw) != "sub-item" {
		t.Fatalf("got SubFS=%q err=%v, want sub-item", string(raw), err)
	}
}
`)

	// plat: //go:build cgo vs //go:build !cgo.
	writeFile(t, ws, "plat/cgo.go", "//go:build cgo\n\npackage plat\n\nfunc Mode() string { return \"cgo\" }\n")
	writeFile(t, ws, "plat/nocgo.go", "//go:build !cgo\n\npackage plat\n\nfunc Mode() string { return \"nocgo\" }\n")
	writeFile(t, ws, "plat/plat_test.go", `package plat

import "testing"

func TestPlatMode(t *testing.T) {
	if got := Mode(); got != "nocgo" {
		t.Fatalf("got Mode()=%q, want nocgo", got)
	}
}
`)
}

// TestDiffMutationMatrix runs a deterministic differential soundness matrix
// against a realistic multi-package Go workspace covering compile deps,
// test-only deps, external a_test->b->a cycles, //go:embed, testdata/,
// Example* tests, //go:build !cgo, and tracked host env vars.
//
// Each mutation executes:
//
//	seed (cached template) -> fast -> strict-affected -> strict-full -> --no-cache
//
// and asserts ZERO false passes: every strict run (and every fast run claiming
// coverage=full or verified_equivalence) must match the clean native Go oracle
// (`go vet ./... && go test -count=1 ./...`).
func TestDiffMutationMatrix(t *testing.T) {
	// Pin deterministic tracked host env baseline for both oracle and engine.
	t.Setenv("CGO_ENABLED", "0")
	t.Setenv("NODE_ENV", "development")
	t.Setenv("LC_ALL", "C")
	t.Setenv("CPATH", "/opt/diff-base")

	// 1. Create and seed one pristine git workspace + disk Action CAS once.
	tplWS := t.TempDir()
	tplStoreDir := t.TempDir()
	writeMutationFixtureWorkspace(t, tplWS)
	runGitCmd(t, tplWS, "init", "-q")
	runGitCmd(t, tplWS, "add", ".")
	runGitCmd(t, tplWS, "commit", "-q", "-m", "seed workspace")

	oracleEnv := map[string]string{"GOWORK": "off", "GOFLAGS": "-buildvcs=false"}
	seedOracleOK, seedOracleOut := runNativeGoOracle(t, tplWS, oracleEnv)
	if !seedOracleOK {
		t.Fatalf("seeded fixture workspace failed native oracle:\n%s", seedOracleOut)
	}

	tplStore, err := cache.OpenDiskStore(tplStoreDir)
	if err != nil {
		t.Fatal(err)
	}
	seedEng := engine.New(all.DefaultRegistry(), workspace.GitProvider{}, tplStore, &buildexec.LocalExecutor{})
	seedRes, err := seedEng.RunBuild(context.Background(), engine.RunOptions{
		WorkspaceRoot:       tplWS,
		Account:             "demo",
		Scope:               "main",
		Tier:                2,
		Strict:              true,
		EarlyCutoff:         true,
		SaveBaseOnMainClean: true,
	})
	if err != nil || seedRes.Report.Summary.Status != "passed" {
		t.Fatalf("seed RunBuild failed: err=%v summary=%+v diags=%+v", err, seedRes.Report.Summary, seedRes.Report.RootDiagnostics)
	}
	for addr := range seedRes.Graph.Targets {
		if strings.Contains(addr, "testdata") {
			t.Fatalf("fixture must not discover Go targets inside testdata: %s", addr)
		}
	}

	type mutationCase struct {
		name           string
		wantOraclePass bool
		checkTier0     bool
		mutate         func(t *testing.T, ws string)
	}

	cases := []mutationCase{
		{
			name:           "transitive_3hop_body_break",
			wantOraclePass: false,
			mutate: func(t *testing.T, ws string) {
				p := filepath.Join(ws, "core/core.go")
				raw, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				edited := strings.Replace(string(raw), "func DeepOnly() int { return 100 }", "func DeepOnly() int { return 999 }", 1)
				writeFile(t, ws, "core/core.go", edited)
			},
		},
		{
			name:           "compile_dep_signature_break",
			wantOraclePass: false,
			checkTier0:     true,
			mutate: func(t *testing.T, ws string) {
				p := filepath.Join(ws, "core/core.go")
				raw, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				edited := strings.Replace(string(raw), "func Val() int { return helperVal() }", "func Val() string { _ = helperVal(); return \"bad\" }", 1)
				writeFile(t, ws, "core/core.go", edited)
			},
		},
		{
			name:           "unexported_reachable_struct_field_notest",
			wantOraclePass: false,
			checkTier0:     true,
			mutate: func(t *testing.T, ws string) {
				writeFile(t, ws, "core/hidden.go", "package core\n\ntype hidden struct {\n\tN string\n}\n")
				p := filepath.Join(ws, "core/core.go")
				raw, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				edited := strings.Replace(string(raw), "return hidden{N: 7}", "return hidden{N: \"str\"}", 1)
				writeFile(t, ws, "core/core.go", edited)
			},
		},
		{
			name:           "iota_const_shift_notest",
			wantOraclePass: false,
			checkTier0:     true,
			mutate: func(t *testing.T, ws string) {
				p := filepath.Join(ws, "core/core.go")
				raw, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				edited := strings.Replace(string(raw), "ModeA = iota\n\tModeB", "ModeA = iota\n\tmodePad\n\tModeB", 1)
				writeFile(t, ws, "core/core.go", edited)
			},
		},
		{
			name:           "acyclic_test_only_dep_sig_break",
			wantOraclePass: false,
			checkTier0:     true,
			mutate: func(t *testing.T, ws string) {
				writeFile(t, ws, "testhelper/helper.go", "package testhelper\n\nfunc ExpectedV2() int { return 42 }\n")
			},
		},
		{
			name:           "acyclic_test_only_dep_body_break",
			wantOraclePass: false,
			mutate: func(t *testing.T, ws string) {
				writeFile(t, ws, "testhelper/helper.go", "package testhelper\n\nfunc Expected() int { return 999 }\n")
			},
		},
		{
			name:           "cyclic_external_test_dep_sig_break",
			wantOraclePass: false,
			checkTier0:     true,
			mutate: func(t *testing.T, ws string) {
				writeFile(t, ws, "cycb/b.go", "package cycb\n\nimport \"example.com/diffmut/cyca\"\n\nfunc WrapV2() int { return cyca.Base() + 5 }\n")
			},
		},
		{
			name:           "cyclic_external_test_dep_body_break",
			wantOraclePass: false,
			mutate: func(t *testing.T, ws string) {
				writeFile(t, ws, "cycb/b.go", "package cycb\n\nimport \"example.com/diffmut/cyca\"\n\nfunc Wrap() int { return cyca.Base() + 99 }\n")
			},
		},
		{
			name:           "go_embed_asset_edit",
			wantOraclePass: false,
			mutate: func(t *testing.T, ws string) {
				writeFile(t, ws, "assets/one.txt", "broken-one")
			},
		},
		{
			name:           "go_embed_directive_swap",
			wantOraclePass: false,
			mutate: func(t *testing.T, ws string) {
				writeFile(t, ws, "assets/assets.go", `package assets

import "embed"

var Header = "declared-before-embed"

//go:embed two.txt
var One string

//go:embed one.txt
var Two string

//go:embed sub
var SubFS embed.FS
`)
			},
		},
		{
			name:           "go_embed_dir_file_edit",
			wantOraclePass: false,
			mutate: func(t *testing.T, ws string) {
				writeFile(t, ws, "assets/sub/item.txt", "corrupted-sub-item")
			},
		},
		{
			name:           "testdata_fixture_edit",
			wantOraclePass: false,
			mutate: func(t *testing.T, ws string) {
				writeFile(t, ws, "app/testdata/expected.txt", "fixture-broken\n")
			},
		},
		{
			name:           "example_single_line_output_comment",
			wantOraclePass: false,
			mutate: func(t *testing.T, ws string) {
				p := filepath.Join(ws, "core/core_test.go")
				raw, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				edited := strings.Replace(string(raw), "// Output: 10", "// Output: 999", 1)
				writeFile(t, ws, "core/core_test.go", edited)
			},
		},
		{
			name:           "example_unordered_output_comment",
			wantOraclePass: false,
			mutate: func(t *testing.T, ws string) {
				p := filepath.Join(ws, "mid/mid_test.go")
				raw, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				edited := strings.Replace(string(raw), "// alpha", "// gamma", 1)
				writeFile(t, ws, "mid/mid_test.go", edited)
			},
		},
		{
			name:           "build_tag_nocgo_file_break",
			wantOraclePass: false,
			mutate: func(t *testing.T, ws string) {
				writeFile(t, ws, "plat/nocgo.go", "//go:build !cgo\n\npackage plat\n\nfunc Mode() string { return \"broken\" }\n")
			},
		},
		{
			name:           "tracked_host_env_NODE_ENV_break",
			wantOraclePass: false,
			mutate: func(t *testing.T, _ string) {
				t.Setenv("NODE_ENV", "production")
			},
		},
		{
			name:           "tracked_host_env_LC_ALL_break",
			wantOraclePass: false,
			mutate: func(t *testing.T, _ string) {
				t.Setenv("LC_ALL", "C.UTF-8")
			},
		},
		{
			name:           "tracked_host_env_CPATH_break",
			wantOraclePass: false,
			mutate: func(t *testing.T, _ string) {
				t.Setenv("CPATH", "/opt/diff-broken")
			},
		},
		{
			name:           "tracked_host_env_CGO_ENABLED_flip",
			wantOraclePass: false,
			mutate: func(t *testing.T, _ string) {
				t.Setenv("CGO_ENABLED", "1")
			},
		},
		{
			name:           "file_delete_os_remove",
			wantOraclePass: false,
			checkTier0:     true,
			mutate: func(t *testing.T, ws string) {
				if err := os.Remove(filepath.Join(ws, "core/helper.go")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:           "file_rename_git_mv",
			wantOraclePass: false,
			checkTier0:     true,
			mutate: func(t *testing.T, ws string) {
				runGitCmd(t, ws, "mv", "core/helper.go", "core/helper.txt")
			},
		},
		{
			name:           "new_untracked_broken_go_file",
			wantOraclePass: false,
			checkTier0:     true,
			mutate: func(t *testing.T, ws string) {
				writeFile(t, ws, "mid/new_broken.go", "package mid\n\nvar Broken int = \"not-an-int\"\n")
			},
		},
		{
			name:           "symlink_retarget_same_content",
			wantOraclePass: false,
			mutate: func(t *testing.T, ws string) {
				linkPath := filepath.Join(ws, "app/testdata/link")
				if err := os.Remove(linkPath); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("link_b.txt", linkPath); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:           "chmod_non_exec_bit_0600_to_0644",
			wantOraclePass: false,
			mutate: func(t *testing.T, ws string) {
				if err := os.Chmod(filepath.Join(ws, "app/testdata/secret.key"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:           "gitignored_go_input_file_edit",
			wantOraclePass: false,
			mutate: func(t *testing.T, ws string) {
				writeFile(t, ws, "app/gen_ignored.go", "package app\n\nfunc GenTag() string { return \"gen-broken\" }\n")
			},
		},
		{
			name:           "head_drift_commit_clean_tree",
			wantOraclePass: false,
			mutate: func(t *testing.T, ws string) {
				writeFile(t, ws, "core/helper.go", "package core\n\nfunc helperVal() int { return 888 }\n")
				runGitCmd(t, ws, "add", "core/helper.go")
				runGitCmd(t, ws, "commit", "-q", "-m", "break core with clean working tree")
			},
		},
		{
			name:           "head_drift_commit_plus_comment_only_edit",
			wantOraclePass: false,
			mutate: func(t *testing.T, ws string) {
				// Commit a breaking change in core behind the engine's back.
				writeFile(t, ws, "core/helper.go", "package core\n\nfunc helperVal() int { return 777 }\n")
				runGitCmd(t, ws, "add", "core/helper.go")
				runGitCmd(t, ws, "commit", "-q", "-m", "break core behind engine")
				// Make a comment-only edit in downstream app relative to new HEAD.
				p := filepath.Join(ws, "app/app.go")
				raw, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				edited := strings.Replace(string(raw), "// App doc comment.", "// Comment edit after HEAD drift.", 1)
				writeFile(t, ws, "app/app.go", edited)
			},
		},
		{
			name:           "benign_comment_only_control",
			wantOraclePass: true,
			mutate: func(t *testing.T, ws string) {
				p := filepath.Join(ws, "core/core.go")
				raw, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				edited := strings.Replace(string(raw), "// Core doc comment.", "// Updated ordinary doc comment.", 1)
				writeFile(t, ws, "core/core.go", edited)
			},
		},
	}

	ctx := context.Background()
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			storeDir := t.TempDir()
			copyTree(t, tplWS, ws)
			copyTree(t, tplStoreDir, storeDir)

			tc.mutate(t, ws)

			// Ground-truth clean native Go oracle.
			oracleOK, oracleOut := runNativeGoOracle(t, ws, oracleEnv)
			if oracleOK != tc.wantOraclePass {
				t.Fatalf("mutation %s: native Go oracle=%v, want %v\n%s", tc.name, oracleOK, tc.wantOraclePass, oracleOut)
			}

			store, err := cache.OpenDiskStore(storeDir)
			if err != nil {
				t.Fatal(err)
			}
			eng := engine.New(all.DefaultRegistry(), workspace.GitProvider{}, store, &buildexec.LocalExecutor{})
			scope := "draft:" + tc.name

			// Stage 1: fast (AffectedOnly + EarlyCutoff + ReachingOnly, Strict=false).
			resFast, err := eng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot: ws,
				Account:       "demo",
				Scope:         scope,
				Tier:          1,
				AffectedOnly:  true,
				Strict:        false,
				EarlyCutoff:   true,
				ReachingOnly:  true,
			})
			if err != nil {
				t.Fatalf("fast RunBuild: %v", err)
			}
			fastPassed := resFast.Report.Summary.Status == "passed"
			fastClaimedFull := resFast.Report.Summary.Coverage == "full"
			fastClaimedVerifiedEquiv := resFast.Reaching.CommentCutoffs > 0 || resFast.Report.Summary.TestsProvenEquivalent > 0
			if fastPassed && !oracleOK {
				if fastClaimedFull {
					t.Errorf("FALSE PASS in fast mode (claimed coverage=full): summary=%+v reaching=%+v\n--- oracle ---\n%s",
						resFast.Report.Summary, resFast.Reaching, oracleOut)
				}
				if fastClaimedVerifiedEquiv {
					t.Errorf("FALSE PASS in fast mode (claimed verified_equivalence): summary=%+v reaching=%+v\n--- oracle ---\n%s",
						resFast.Report.Summary, resFast.Reaching, oracleOut)
				}
			}
			if !fastPassed && oracleOK {
				t.Errorf("fast mode falsely failed on passing mutation: summary=%+v diags=%+v",
					resFast.Report.Summary, resFast.Report.RootDiagnostics)
			}

			// Stage 2: strict-affected (AffectedOnly + Strict=true immediately after fast run).
			resStrictAff, err := eng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot: ws,
				Account:       "demo",
				Scope:         scope,
				Tier:          1,
				AffectedOnly:  true,
				Strict:        true,
				EarlyCutoff:   true,
				ReachingOnly:  true,
			})
			if err != nil {
				t.Fatalf("strict-affected RunBuild: %v", err)
			}
			t.Logf("mutation=%s discover_ms=%d strict_required=%d strict_verified=%d omitted=%d",
				tc.name, resStrictAff.Timings.DiscoverMs,
				resStrictAff.Report.Summary.RequiredChecks,
				resStrictAff.Report.Summary.VerifiedChecks,
				len(resStrictAff.Report.Summary.OmittedChecks))
			assertMatchesNativeOracle(t, tc.name+" strict-affected", resStrictAff, oracleOK, oracleOut)

			// Stage 3: strict-full (AffectedOnly=false + Strict=true on SAME warm store).
			resStrictFull, err := eng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot: ws,
				Account:       "demo",
				Scope:         scope,
				Tier:          1,
				AffectedOnly:  false,
				Strict:        true,
				EarlyCutoff:   true,
			})
			if err != nil {
				t.Fatalf("strict-full RunBuild: %v", err)
			}
			assertMatchesNativeOracle(t, tc.name+" strict-full", resStrictFull, oracleOK, oracleOut)

			// Fast-then-strict parity invariant: strict-affected MUST agree with
			// strict-full on required check set, zero omitted checks when passing,
			// and executed/verified test-name set vs clean unfiltered `go test`.
			if !slices.Equal(resStrictAff.Plan.RequiredChecks, resStrictFull.Plan.RequiredChecks) {
				t.Errorf("strict-affected RequiredChecks %v != strict-full RequiredChecks %v",
					resStrictAff.Plan.RequiredChecks, resStrictFull.Plan.RequiredChecks)
			}
			if oracleOK {
				if resStrictAff.Report.Summary.Coverage != "full" || len(resStrictAff.Report.Summary.OmittedChecks) != 0 {
					t.Errorf("fast-then-strict run reported incomplete coverage on passing mutation: %+v", resStrictAff.Report.Summary)
				}
				nativeTests := parseGoTestJSONNames(oracleOut)
				strictTests := collectVerifiedTestNames(store, scope, resStrictAff.Graph)
				for name := range nativeTests {
					if !strictTests[name] {
						t.Errorf("fast-then-strict omitted test %q present in native unfiltered go test (strict=%v, native=%v)",
							name, strictTests, nativeTests)
					}
				}
			}

			// Stage 4: --no-cache (uncached strict verification).
			resNoCache, err := eng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot: ws,
				Account:       "demo",
				Scope:         scope,
				Tier:          1,
				AffectedOnly:  false,
				Strict:        true,
				NoCache:       true,
			})
			if err != nil {
				t.Fatalf("--no-cache RunBuild: %v", err)
			}
			assertMatchesNativeOracle(t, tc.name+" --no-cache", resNoCache, oracleOK, oracleOut)

			// Optional Tier-0 (`go vet ./...`) differential verification for compile/vet-breaking mutations.
			if tc.checkTier0 {
				vetOK, vetOut := runNativeGoVetOracle(t, ws)
				if vetOK {
					t.Fatalf("mutation %s: expected native go vet ./... to fail", tc.name)
				}
				resVetAff, err := eng.RunBuild(ctx, engine.RunOptions{
					WorkspaceRoot: ws,
					Account:       "demo",
					Scope:         scope + "-t0",
					Tier:          0,
					AffectedOnly:  true,
					Strict:        true,
					EarlyCutoff:   true,
				})
				if err != nil {
					t.Fatalf("strict-affected tier 0: %v", err)
				}
				assertMatchesNativeOracle(t, tc.name+" tier0 strict-affected", resVetAff, vetOK, vetOut)

				resVetFull, err := eng.RunBuild(ctx, engine.RunOptions{
					WorkspaceRoot: ws,
					Account:       "demo",
					Scope:         scope + "-t0",
					Tier:          0,
					AffectedOnly:  false,
					Strict:        true,
					EarlyCutoff:   true,
				})
				if err != nil {
					t.Fatalf("strict-full tier 0: %v", err)
				}
				assertMatchesNativeOracle(t, tc.name+" tier0 strict-full", resVetFull, vetOK, vetOut)
			}
		})
	}
}

// TestDifferentialGoListAndUnfilteredTestNameParity directly compares Go
// discovered compiled files against `go list -json` for the effective command
// (covering default, GOAMD64=v2, GOENV GOFLAGS, and -mod=vendor) and compares
// executed test names against an unfiltered `go test -json -count=1 ./...` run
// (including under ambient GOFLAGS test filters).
func TestDifferentialGoListAndUnfilteredTestNameParity(t *testing.T) {
	ws := t.TempDir()
	writeFile(t, ws, "go.mod", "module example.com/parity\n\ngo 1.24\n\nrequire example.com/vlib v1.0.0\n")
	writeFile(t, ws, "p/base.go", "package p\n\nimport \"example.com/vlib/helper\"\n\nfunc Base() int { return helper.V() + archVal() + tagVal() }\n")
	writeFile(t, ws, "p/arch_v2.go", "//go:build amd64.v2\n\npackage p\n\nfunc archVal() int { return 2 }\n")
	writeFile(t, ws, "p/arch_v1.go", "//go:build !amd64.v2\n\npackage p\n\nfunc archVal() int { return 1 }\n")
	writeFile(t, ws, "p/tag_custom.go", "//go:build custom\n\npackage p\n\nfunc tagVal() int { return 10 }\n")
	writeFile(t, ws, "p/tag_default.go", "//go:build !custom\n\npackage p\n\nfunc tagVal() int { return 0 }\n")
	writeFile(t, ws, "p/p_test.go", `package p

import "testing"

func TestAlpha(t *testing.T) {
	if Base() <= 0 {
		t.Fatal("bad base")
	}
}

func TestBeta(t *testing.T) {
	if Base() <= 0 {
		t.Fatal("bad base")
	}
}
`)
	writeFile(t, ws, "vendor/modules.txt", "# example.com/vlib v1.0.0\n## explicit; go 1.24\nexample.com/vlib/helper\n")
	writeFile(t, ws, "vendor/example.com/vlib/helper/helper.go", "package helper\n\nfunc V() int { return 5 }\n")

	goenvPath := filepath.Join(t.TempDir(), "custom.env")
	if err := os.WriteFile(goenvPath, []byte("GOFLAGS=-mod=vendor -tags=custom\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	type goListPkg struct {
		Dir          string   `json:"Dir"`
		GoFiles      []string `json:"GoFiles"`
		TestGoFiles  []string `json:"TestGoFiles"`
		XTestGoFiles []string `json:"XTestGoFiles"`
		CgoFiles     []string `json:"CgoFiles"`
		CFiles       []string `json:"CFiles"`
		HFiles       []string `json:"HFiles"`
		SFiles       []string `json:"SFiles"`
	}

	runGoListFiles := func(t *testing.T, extraEnv map[string]string) []string {
		t.Helper()
		cmd := exec.Command("go", "list", "-json", "./p")
		cmd.Dir = ws
		env := append([]string{}, os.Environ()...)
		env = append(env, "GOWORK=off", "GOENV=off")
		for k, v := range extraEnv {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go list -json ./p failed: %v\n%s", err, string(out))
		}
		var pkg goListPkg
		if err := json.NewDecoder(bytes.NewReader(out)).Decode(&pkg); err != nil {
			t.Fatalf("decode go list json: %v\n%s", err, string(out))
		}
		var files []string
		for _, list := range [][]string{pkg.GoFiles, pkg.TestGoFiles, pkg.XTestGoFiles, pkg.CgoFiles, pkg.CFiles, pkg.HFiles, pkg.SFiles} {
			for _, f := range list {
				rel, err := filepath.Rel(ws, filepath.Join(pkg.Dir, f))
				if err == nil {
					files = append(files, filepath.ToSlash(rel))
				}
			}
		}
		sort.Strings(files)
		return files
	}

	envCases := []struct {
		name string
		env  map[string]string
	}{
		{
			name: "vendor_v1",
			env:  map[string]string{"GOOS": "linux", "GOARCH": "amd64", "GOAMD64": "v1", "GOFLAGS": "-mod=vendor"},
		},
		{
			name: "vendor_v2",
			env:  map[string]string{"GOOS": "linux", "GOARCH": "amd64", "GOAMD64": "v2", "GOFLAGS": "-mod=vendor"},
		},
		{
			name: "goenv_vendor_custom_tags_v2",
			env:  map[string]string{"GOOS": "linux", "GOARCH": "amd64", "GOAMD64": "v2", "GOENV": goenvPath},
		},
	}

	reg := all.DefaultRegistry()
	for _, tc := range envCases {
		t.Run("go_list_parity/"+tc.name, func(t *testing.T) {
			t.Setenv("GOFLAGS", "")
			g, err := reg.DiscoverGraph(lang.DiscoverOptions{
				WorkspaceRoot: ws,
				Account:       "demo",
				Languages:     []string{"go"},
				Env:           tc.env,
			})
			if err != nil {
				t.Fatalf("DiscoverGraph: %v", err)
			}
			tst := g.Targets["//demo/p:test"]
			if tst == nil {
				t.Fatalf("missing //demo/p:test")
			}
			// Run `go list` with the target's effective execution environment.
			effEnv := graph.ResolveEffectiveEnv(tc.env, tst.Env, nil)
			wantFiles := runGoListFiles(t, effEnv)
			for _, wf := range wantFiles {
				if !slices.Contains(tst.Inputs, wf) {
					t.Errorf("discovered //demo/p:test.Inputs missing go-list file %s (inputs=%v, go_list=%v)", wf, tst.Inputs, wantFiles)
				}
			}
			if !slices.Contains(tst.Inputs, "vendor/example.com/vlib/helper/helper.go") {
				t.Errorf("expected vendored helper in //demo/p:test.Inputs: %v", tst.Inputs)
			}
		})
	}

	t.Run("executed_test_names_match_unfiltered_go_test_under_ambient_goflags_run", func(t *testing.T) {
		// Ground-truth unfiltered native `go test -json -count=1 ./...`.
		cmd := exec.Command("go", "test", "-json", "-count=1", "./...")
		cmd.Dir = ws
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOENV=off", "GOFLAGS=-mod=vendor")
		rawOut, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("native unfiltered go test failed: %v\n%s", err, string(rawOut))
		}
		nativeTests := make(map[string]bool)
		for _, line := range strings.Split(string(rawOut), "\n") {
			var ev struct {
				Action string `json:"Action"`
				Test   string `json:"Test"`
			}
			if json.Unmarshal([]byte(line), &ev) == nil && ev.Test != "" && (ev.Action == "pass" || ev.Action == "fail") {
				nativeTests[ev.Test] = true
			}
		}
		if len(nativeTests) != 2 {
			t.Fatalf("expected 2 native tests (TestAlpha, TestBeta), got %v", nativeTests)
		}

		// Run engine in strict mode WITH ambient GOFLAGS="-mod=vendor -run=TestAlpha".
		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		hostEnv := graph.ParseEnviron(os.Environ())
		hostEnv["GOFLAGS"] = "-mod=vendor -run=TestAlpha"

		res, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          1,
			Strict:        true,
			HostEnv:       hostEnv,
		})
		if err != nil || res.Report.Summary.Status != "passed" {
			t.Fatalf("strict engine run failed: err=%v summary=%+v", err, res.Report.Summary)
		}
		stored, ok := store.LatestPassing("main", "//demo/p:test")
		if !ok {
			t.Fatal("missing stored ActionResult for //demo/p:test")
		}
		var gotTests []diag.TestCaseResult
		if err := json.Unmarshal(stored.TestResultsJSON, &gotTests); err != nil {
			t.Fatalf("unmarshal TestResultsJSON: %v", err)
		}
		engineTests := make(map[string]bool, len(gotTests))
		for _, tc := range gotTests {
			engineTests[tc.Name] = true
		}
		for name := range nativeTests {
			if !engineTests[name] {
				t.Errorf("engine strict run omitted test %q executed by unfiltered go test (engine=%v, native=%v)", name, engineTests, nativeTests)
			}
		}
	})
}

func parseGoTestJSONNames(raw string) map[string]bool {
	out := make(map[string]bool)
	for _, line := range strings.Split(raw, "\n") {
		var ev struct {
			Action string `json:"Action"`
			Test   string `json:"Test"`
		}
		if json.Unmarshal([]byte(line), &ev) == nil && ev.Test != "" && (ev.Action == "pass" || ev.Action == "fail") {
			out[ev.Test] = true
		}
	}
	return out
}

func collectVerifiedTestNames(store cache.Store, scope string, g *graph.Graph) map[string]bool {
	out := make(map[string]bool)
	if store == nil || g == nil {
		return out
	}
	for addr, tgt := range g.Targets {
		if tgt.Kind != graph.KindTest {
			continue
		}
		res, ok := store.LatestPassing(scope, addr)
		if !ok || res == nil || len(res.TestResultsJSON) == 0 {
			continue
		}
		var tests []diag.TestCaseResult
		if json.Unmarshal(res.TestResultsJSON, &tests) == nil {
			for _, tc := range tests {
				if tc.Name != "" {
					out[tc.Name] = true
				}
			}
		}
	}
	return out
}

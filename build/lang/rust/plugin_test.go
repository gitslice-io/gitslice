package rust_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"gitslice.io/gitslice/build/cache"
	"gitslice.io/gitslice/build/engine"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/lang"
	"gitslice.io/gitslice/build/lang/rust"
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

func TestRustRealToolchainSoundness(t *testing.T) {
	if _, err := exec.LookPath("cargo"); err != nil {
		t.Skip("cargo not installed")
	}
	ws := t.TempDir()
	writeFile(t, ws, "Cargo.toml", `[workspace]
members = ["dep", "app"]
resolver = "2"

[workspace.dependencies]
dep = { path = "dep" }

[profile.test]
overflow-checks = true
`)
	writeFile(t, ws, "dep/Cargo.toml", `[package]
name = "dep"
version = "0.1.0"
edition = "2021"

[dev-dependencies]
app = { path = "../app" }
`)
	writeFile(t, ws, "dep/src/lib.rs", `pub fn val() -> u8 { 200 }
#[cfg(test)]
mod tests {
    #[test]
    fn uses_dev_dep() {
        assert_eq!(app::check_magic(), "42");
    }
}
`)
	writeFile(t, ws, "app/Cargo.toml", `[package]
name = "app"
version = "0.1.0"
edition = "2021"

[dependencies]
dep = { workspace = true }
`)
	writeFile(t, ws, "app/data.txt", "expected-data")
	writeFile(t, ws, "app/magic.txt", "42")
	writeFile(t, ws, "app/build.rs", `use std::fs;
fn main() {
    println!("cargo:rerun-if-changed=magic.txt");
    let v = fs::read_to_string("magic.txt").unwrap();
    println!("cargo:rustc-env=MAGIC_VAL={}", v.trim());
}
`)
	writeFile(t, ws, "app/src/lib.rs", `pub const DATA: &str = include_str!("../data.txt");
pub fn check_magic() -> &'static str { env!("MAGIC_VAL") }
pub fn combined() -> u8 { dep::val() }

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn all_inputs_match() {
        assert_eq!(DATA, "expected-data");
        assert_eq!(check_magic(), "42");
        assert_eq!(combined(), 200);
    }
}
`)

	// Pre-generate Cargo.lock so Cargo doesn't mutate it between runs.
	cmd := exec.Command("cargo", "generate-lockfile")
	cmd.Dir = ws
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cargo generate-lockfile: %v\n%s", err, out)
	}

	reg := lang.NewRegistry(rust.New())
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
			Languages:     []string{"rust"},
			Tier:          1,
			Strict:        true,
		})
		if err != nil {
			t.Fatalf("RunBuild: %v", err)
		}
		return res
	}

	s0 := run()
	if s0.Report.Summary.Status != "passed" {
		t.Fatalf("initial rust strict build failed: %+v", s0.Report)
	}

	// Verify dev-dependency cycle is acyclic and only in RuntimeDeps.
	if slices.Contains(s0.Graph.Targets["//local/dep:cargo-check"].Deps, "//local/app:cargo-check") {
		t.Fatalf("dep:cargo-check.Deps must not include dev-dep app:cargo-check")
	}
	if !slices.Contains(s0.Graph.Targets["//local/dep:cargo-test"].RuntimeDeps, "//local/app:cargo-check") {
		t.Fatalf("dep:cargo-test.RuntimeDeps missing dev-dep app:cargo-check")
	}

	// 1. Mutate workspace-inherited dep/src/lib.rs -> MUST fail.
	writeFile(t, ws, "dep/src/lib.rs", `pub fn val() -> u8 { 199 }
#[cfg(test)]
mod tests {
    #[test]
    fn uses_dev_dep() {
        assert_eq!(app::check_magic(), "42");
    }
}
`)
	if s1 := run(); s1.Report.Summary.Status == "passed" {
		t.Fatalf("FALSE PASS after mutating workspace=true dep/src/lib.rs: %+v", s1.Report)
	}
	writeFile(t, ws, "dep/src/lib.rs", `pub fn val() -> u8 { 200 }
#[cfg(test)]
mod tests {
    #[test]
    fn uses_dev_dep() {
        assert_eq!(app::check_magic(), "42");
    }
}
`)

	// 2. Mutate include_str!("../data.txt") -> MUST fail.
	writeFile(t, ws, "app/data.txt", "broken-data")
	if s2 := run(); s2.Report.Summary.Status == "passed" {
		t.Fatalf("FALSE PASS after mutating include_str! data.txt: %+v", s2.Report)
	}
	writeFile(t, ws, "app/data.txt", "expected-data")

	// 3. Mutate build.rs rerun-if-changed=magic.txt -> MUST fail.
	writeFile(t, ws, "app/magic.txt", "999")
	if s3 := run(); s3.Report.Summary.Status == "passed" {
		t.Fatalf("FALSE PASS after mutating build.rs magic.txt: %+v", s3.Report)
	}
	writeFile(t, ws, "app/magic.txt", "42")

	// 4. Mutate virtual workspace root Cargo.toml [profile.test] -> MUST miss cache (#8.8).
	writeFile(t, ws, "Cargo.toml", `[workspace]
members = ["dep", "app"]
resolver = "2"

[workspace.dependencies]
dep = { path = "dep" }

[profile.test]
overflow-checks = false
`)
	s4 := run()
	if s4.Report.Summary.Status != "passed" || s4.Report.Summary.TargetsExecuted == 0 {
		t.Fatalf("expected virtual workspace root Cargo.toml edit to miss cache and re-execute: %+v", s4.Report)
	}
}

func TestRustBuildRsDefaultRuleAndMultilineIncludeStr(t *testing.T) {
	if _, err := exec.LookPath("cargo"); err != nil {
		t.Skip("cargo not installed")
	}
	ws := t.TempDir()
	writeFile(t, ws, "Cargo.toml", `[package]
name = "raw_build"
version = "0.1.0"
edition = "2021"
`)
	writeFile(t, ws, "raw_stamp.txt", "ok")
	writeFile(t, ws, "multi.txt", "multi-ok")
	// build.rs intentionally emits NO cargo:rerun-if-changed= directive (Cargo default rule: all crate files).
	writeFile(t, ws, "build.rs", `use std::fs;
fn main() {
    let s = fs::read_to_string("raw_stamp.txt").unwrap();
    assert_eq!(s.trim(), "ok", "raw_stamp broken: {}", s.trim());
}
`)
	// rustfmt-style multiline include_str! with trailing comma.
	writeFile(t, ws, "src/lib.rs", `pub const MULTI: &str = include_str!(
    "../multi.txt",
);

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn checks_multiline_include() {
        assert_eq!(MULTI, "multi-ok");
    }
}
`)
	cmd := exec.Command("cargo", "generate-lockfile")
	cmd.Dir = ws
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cargo generate-lockfile: %v\n%s", err, out)
	}

	reg := lang.NewRegistry(rust.New())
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
			Languages:     []string{"rust"},
			Tier:          1,
			Strict:        true,
		})
		if err != nil {
			t.Fatalf("RunBuild: %v", err)
		}
		return res
	}

	if s0 := run(); s0.Report.Summary.Status != "passed" {
		t.Fatalf("initial rust build failed: %+v", s0.Report)
	}

	// #24 D2: Mutate raw_stamp.txt read by build.rs without rerun-if-changed -> MUST fail.
	writeFile(t, ws, "raw_stamp.txt", "BROKEN")
	if s1 := run(); s1.Report.Summary.Status == "passed" {
		t.Fatalf("FALSE PASS after mutating raw_stamp.txt with build.rs lacking rerun-if-changed (#24 D2): %+v", s1.Report)
	}
	writeFile(t, ws, "raw_stamp.txt", "ok")

	// #26.2: Mutate multi.txt referenced by multiline include_str!(...,) -> MUST fail.
	writeFile(t, ws, "multi.txt", "BROKEN")
	if s2 := run(); s2.Report.Summary.Status == "passed" {
		t.Fatalf("FALSE PASS after mutating multiline include_str! multi.txt (#26.2): %+v", s2.Report)
	}
}

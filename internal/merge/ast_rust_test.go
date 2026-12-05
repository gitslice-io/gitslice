package merge

import (
	"strings"
	"testing"

	"gitslice.io/gitslice/core/diffutil"
)

func TestTryAutoMergeRustConcurrentUses(t *testing.T) {
	base := `use std::collections::HashMap;
use std::io::Read;

pub fn greet(name: &str) -> String {
    format!("hi {}", name)
}

pub fn helper() -> usize {
    1
}
`
	ours := `use std::collections::{HashMap, HashSet};
use std::io::Read;

pub fn greet(name: &str) -> String {
    format!("hello {}", name.trim())
}

pub fn helper() -> usize {
    1
}
`
	theirs := `use std::collections::HashMap;
use std::io::{self, Read, Write};

pub fn greet(name: &str) -> String {
    format!("hi {}", name)
}

pub fn helper() -> usize {
    42
}
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge to conflict on Rust use statements")
	}

	got, ok := TryAutoMerge("src/lib.rs", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected Rust AST merge to cleanly merge concurrent use blocks + distinct functions")
	}
	out := string(got)
	for _, want := range []string{
		"use std::collections::{HashMap, HashSet};",
		"use std::io::{self, Read, Write};",
		`format!("hello {}", name.trim())`,
		"42",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged Rust missing %q:\n%s", want, out)
		}
	}

	// Idempotence check.
	if again, ok := TryAutoMerge("src/lib.rs", []byte(base), got, []byte(theirs)); !ok || string(again) != out {
		t.Fatalf("expected idempotent Rust merge, ok=%v:\n%s", ok, string(again))
	}
}

func TestTryAutoMergeRustConcurrentTopLevelItemsAndLexerEdgeCases(t *testing.T) {
	base := `//! Crate-level docs.
#![allow(dead_code)]

use std::fmt;

/// A 2D point.
#[derive(Debug, Clone)]
pub struct Point {
    pub x: i32,
    pub y: i32,
}

impl Point {
    pub const fn origin() -> Self {
        Self { x: 0, y: 0 }
    }
}
`
	ours := `//! Crate-level docs.
#![allow(dead_code)]

use std::fmt;
use std::str::FromStr;

/// A 2D point.
#[derive(Debug, Clone)]
pub struct Point {
    pub x: i32,
    pub y: i32,
}

impl Point {
    pub const fn origin() -> Self {
        Self { x: 0, y: 0 }
    }
}

/// Formats a point with lifetimes, raw strings, char literals, and nested comments.
/* outer /* nested { comment */ still comment */
pub async fn describe<'a>(label: &'a str) -> &'a str {
    let _raw = r#"fn fake_fn() { "#;
    let _ch = '{';
    let _esc = '\'';
    let _bytes = b"abc\"def";
    label
}

pub const MAX_POINTS: usize = 1024;
`
	theirs := `//! Crate-level docs.
#![allow(dead_code)]

use std::fmt;
use std::hash::Hash;

/// A 2D point.
#[derive(Debug, Clone)]
pub struct Point {
    pub x: i32,
    pub y: i32,
}

impl Point {
    pub const fn origin() -> Self {
        Self { x: 0, y: 0 }
    }
}

impl fmt::Display for Point {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "({}, {})", self.x, self.y)
    }
}

pub enum Axis {
    X,
    Y,
}

pub type Coord = i32;
pub static DEFAULT_LABEL: &str = "pt";
pub unsafe fn raw_ptr_noop() {}
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge to conflict on concurrent EOF Rust items")
	}

	got, ok := TryAutoMerge("src/point.rs", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected Rust AST merge to cleanly merge concurrent top-level items")
	}
	out := string(got)
	for _, want := range []string{
		"//! Crate-level docs.",
		"#![allow(dead_code)]",
		"use std::fmt;",
		"use std::hash::Hash;",
		"use std::str::FromStr;",
		"impl fmt::Display for Point",
		"pub enum Axis",
		"pub type Coord = i32;",
		"pub static DEFAULT_LABEL",
		"pub unsafe fn raw_ptr_noop()",
		"pub async fn describe<'a>",
		"pub const MAX_POINTS: usize = 1024;",
		`r#"fn fake_fn() { "#`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged Rust missing %q:\n%s", want, out)
		}
	}

	// Idempotence check.
	if again, ok := TryAutoMerge("src/point.rs", []byte(base), []byte(ours), got); !ok || string(again) != out {
		t.Fatalf("expected idempotent Rust merge, ok=%v:\n%s", ok, string(again))
	}
}

func TestTryAutoMergeRustDeduplicatesIdenticalEOFAddition(t *testing.T) {
	base := "fn base_fn() {}\n"
	ours := "fn base_fn() {}\n\nfn shared() -> i32 { 7 }\n\nfn ours_only() {}\n"
	theirs := "fn base_fn() {}\n\nfn shared() -> i32 { 7 }\n\nfn theirs_only() {}\n"

	got, ok := TryAutoMerge("dedup.rs", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected clean merge when both sides added identical shared() + distinct fns")
	}
	out := string(got)
	if strings.Count(out, "fn shared()") != 1 {
		t.Fatalf("expected shared() once, got:\n%s", out)
	}
	if !strings.Contains(out, "fn ours_only()") || !strings.Contains(out, "fn theirs_only()") {
		t.Fatalf("missing distinct functions:\n%s", out)
	}
}

func TestTryAutoMergeRustFailSafeCases(t *testing.T) {
	t.Run("same function modified differently", func(t *testing.T) {
		base := "fn calc(x: i32) -> i32 {\n    x + 1\n}\n"
		ours := "fn calc(x: i32) -> i32 {\n    x + 2\n}\n"
		theirs := "fn calc(x: i32) -> i32 {\n    x * 3\n}\n"
		if got, ok := TryAutoMerge("calc.rs", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe, got:\n%s", string(got))
		}
	})

	t.Run("same impl block modified differently", func(t *testing.T) {
		base := "struct S;\nimpl S {\n    fn a(&self) -> i32 { 1 }\n}\n"
		ours := "struct S;\nimpl S {\n    fn a(&self) -> i32 { 2 }\n}\n"
		theirs := "struct S;\nimpl S {\n    fn a(&self) -> i32 { 3 }\n}\n"
		if got, ok := TryAutoMerge("impl.rs", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on same impl edit, got:\n%s", string(got))
		}
	})

	t.Run("duplicate impl blocks in same file fail safe", func(t *testing.T) {
		base := "struct S;\nimpl S { fn a(&self) {} }\nimpl S { fn b(&self) {} }\n"
		ours := base + "\nfn c() {}\n"
		theirs := base + "\nfn d() {}\n"
		if got, ok := TryAutoMerge("dup_impl.rs", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on duplicate impl keys, got:\n%s", string(got))
		}
	})

	t.Run("use alias collision fails safe", func(t *testing.T) {
		base := "use std::io::Read;\n\nfn main() {}\n"
		ours := "use std::io::Read;\nuse crate::a::Error as AppErr;\n\nfn main() {}\n"
		theirs := "use std::io::Read;\nuse crate::b::Error as AppErr;\n\nfn main() {}\n"
		if got, ok := TryAutoMerge("alias.rs", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on alias collision, got:\n%s", string(got))
		}
	})

	t.Run("use same path different alias fails safe", func(t *testing.T) {
		base := "fn main() {}\n"
		ours := "use std::fmt::Result as FmtRes;\n\nfn main() {}\n"
		theirs := "use std::fmt::Result as FormatResult;\n\nfn main() {}\n"
		if got, ok := TryAutoMerge("alias2.rs", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on conflicting alias for same path, got:\n%s", string(got))
		}
	})

	t.Run("glob import conflicts fail safe", func(t *testing.T) {
		base := "fn main() {}\n"
		ours := "use std::io::prelude::*;\n\nfn main() {}\n"
		theirs := "use std::io::prelude::Read;\n\nfn main() {}\n"
		if got, ok := TryAutoMerge("glob1.rs", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on glob vs member conflict, got:\n%s", string(got))
		}

		ours2 := "use crate::a::*;\n\nfn main() {}\n"
		theirs2 := "use crate::b::*;\n\nfn main() {}\n"
		if got, ok := TryAutoMerge("glob2.rs", []byte(base), []byte(ours2), []byte(theirs2)); ok {
			t.Fatalf("expected fail-safe on concurrent glob imports, got:\n%s", string(got))
		}
	})

	t.Run("cfg-attributed use overlap fails safe", func(t *testing.T) {
		base := "use std::io::Read;\n\nfn main() {}\n"
		ours := "use std::io::Read;\n#[cfg(unix)]\nuse std::os::unix::fs::PermissionsExt;\n\nfn main() {}\n"
		theirs := "use std::io::Read;\n#[cfg(windows)]\nuse std::os::windows::fs::MetadataExt;\n\nfn main() {}\n"
		if got, ok := TryAutoMerge("cfg.rs", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on concurrent #[cfg] use edits, got:\n%s", string(got))
		}
	})

	t.Run("macro invocation modified on both sides fails safe", func(t *testing.T) {
		base := "define_routes!(a, b);\n\nfn keep() {}\n"
		ours := "define_routes!(a, b, c);\n\nfn keep() {}\n"
		theirs := "define_routes!(a, b, d);\n\nfn keep() {}\n"
		if got, ok := TryAutoMerge("macro.rs", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on concurrent macro invocation edit, got:\n%s", string(got))
		}
	})

	t.Run("delete vs modify same item fails safe", func(t *testing.T) {
		base := "fn keep() {}\n\nfn old() -> i32 { 1 }\n"
		ours := "fn keep() {}\n"
		theirs := "fn keep() {}\n\nfn old() -> i32 { 2 }\n"
		if got, ok := TryAutoMerge("delmod.rs", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on delete vs modify, got:\n%s", string(got))
		}
	})

	t.Run("syntax errors fail safe", func(t *testing.T) {
		base := "fn a() {}\n"
		theirs := "fn a() {}\n\nfn b() {}\n"

		cases := []struct {
			name string
			ours string
		}{
			{"unclosed brace", "fn a() {\n"},
			{"unclosed nested block comment", "/* outer /* inner */\nfn a() {}\n"},
			{"unclosed raw string", "fn a() { let _ = r#\"abc; }\n"},
			{"interleaved use after fn", "fn a() {}\nuse std::io::Read;\n"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got, ok := TryAutoMerge("broken.rs", []byte(base), []byte(tc.ours), []byte(theirs)); ok {
					t.Fatalf("expected fail-safe on %s, got:\n%s", tc.name, string(got))
				}
			})
		}
	})

	t.Run("floating unattached comment between items fails safe in stage 2", func(t *testing.T) {
		base := "fn a() {}\n\n// Floating section comment\n\nfn b() {}\n"
		ours := base + "\nfn c() {}\n"
		theirs := base + "\nfn d() {}\n"
		if got, ok := TryAutoMerge("float.rs", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on floating comment in stage 2, got:\n%s", string(got))
		}
	})
}

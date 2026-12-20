package codeintel

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func assertSameExportHash(t *testing.T, filePath, oldSrc, newSrc string) {
	t.Helper()
	h1, ok1 := ComputeFileExportHash(filePath, []byte(oldSrc))
	h2, ok2 := ComputeFileExportHash(filePath, []byte(newSrc))
	if !ok1 || !ok2 {
		t.Fatalf("%s: expected supported=true, got ok1=%v ok2=%v", filePath, ok1, ok2)
	}
	if !strings.HasPrefix(h1, "sha256:") || len(h1) != len("sha256:")+64 {
		t.Fatalf("%s: unexpected hash format %q", filePath, h1)
	}
	if h1 != h2 {
		t.Fatalf("%s: expected identical export hash for internal-only edit, got %s != %s", filePath, h1, h2)
	}
}

func assertDifferentExportHash(t *testing.T, filePath, oldSrc, newSrc string) {
	t.Helper()
	h1, ok1 := ComputeFileExportHash(filePath, []byte(oldSrc))
	h2, ok2 := ComputeFileExportHash(filePath, []byte(newSrc))
	if !ok1 || !ok2 {
		t.Fatalf("%s: expected supported=true, got ok1=%v ok2=%v", filePath, ok1, ok2)
	}
	if h1 == h2 {
		t.Fatalf("%s: expected different export hash for API change, got identical %s", filePath, h1)
	}
}

func TestComputeFileExportHash_Go(t *testing.T) {
	base := `package svc

import (
	"context"
)

type Config struct {
	Host string ` + "`json:\"host\"`" + `
	port int
}

const (
	ModeFast = iota
	ModeSafe
)

var DefaultTimeout int = 10
var InferredDefault = "v1"

func New(ctx context.Context, cfg Config) (*Config, error) {
	return &cfg, nil
}

func helper(x int) int { return x + 1 }
`

	// Body-only, comment, whitespace, body-only import, private helper, private field, and typed var init edits.
	internalEdit := `// Package comment changed.
package svc

import (
	"context"
	"fmt"
)

// Reformatted and reordered declarations.
func helper(x int, y string) string {
	return fmt.Sprintf("%d:%s", x, y)
}

func New(
	ctx context.Context,
	cfg Config,
) (*Config, error) {
	// Implementation completely rewritten.
	_ = helper(42, "ok")
	return nil, fmt.Errorf("boom")
}

var DefaultTimeout int = 999
var InferredDefault = "v1"

const (
	ModeFast = iota
	ModeSafe
)

type Config struct {
	Host   string ` + "`json:\"host\"`" + `
	port   int64
	secret string
}
`
	assertSameExportHash(t, "/repo/svc/svc.go", base, internalEdit)

	// Exported signature change.
	assertDifferentExportHash(t, "/repo/svc/svc.go", base, strings.Replace(base, "(*Config, error)", "(*Config, int, error)", 1))
	// Exported struct field tag change.
	assertDifferentExportHash(t, "/repo/svc/svc.go", base, strings.Replace(base, `json:"host"`, `json:"hostname"`, 1))
	// Exported struct field added.
	assertDifferentExportHash(t, "/repo/svc/svc.go", base, strings.Replace(base, "port int", "Port int", 1))
	// Iota const block change (inserting unexported const shifts ModeSafe!).
	assertDifferentExportHash(t, "/repo/svc/svc.go", base, strings.Replace(base, "ModeFast = iota", "hidden = iota\n\tModeFast", 1))
	// Inferred exported var initializer change.
	assertDifferentExportHash(t, "/repo/svc/svc.go", base, strings.Replace(base, `var InferredDefault = "v1"`, `var InferredDefault = 123`, 1))

	// Import path change for an alias referenced in an exported signature.
	impV1 := "package p\nimport \"example.com/v1/foo\"\nfunc Run(x foo.T) {}\n"
	impV2 := "package p\nimport \"example.com/v2/foo\"\nfunc Run(x foo.T) {}\n"
	assertDifferentExportHash(t, "/repo/p/p.go", impV1, impV2)

	// Syntax error fails closed.
	if _, ok := ComputeFileExportHash("/repo/p/broken.go", []byte("package p\nfunc Broken( {")); ok {
		t.Fatalf("expected broken Go file to return supported=false")
	}
}

func TestComputeFileExportHash_TypeScript(t *testing.T) {
	base := `
export interface User {
  id: string;
  name: string;
}

export type Role = "admin" | "member";

export enum Status {
  Active = 1,
  Disabled = 2,
}

export const TIMEOUT_MS: number = 5000;
export const INFERRED_VER = "1.0";

export function greet(u: User): string {
  const re = /hello{1,2}\/\/world/g;
  const msg = ` + "`hi ${u.name} {not a block}`" + `;
  return re.test(msg) ? msg : "";
}

export class Client {
  public readonly endpoint: string = "https://a";
  private secret: string = "x";
  #token = "abc";

  public async fetchUser(id: string): Promise<User> {
    return this.load(id);
  }

  private load(id: string): Promise<User> {
    return Promise.resolve({ id, name: this.secret + this.#token });
  }
}

function localHelper(x: number): number {
  return x * 2;
}

export { localHelper };
`

	internalEdit := `
// Added docs and changed implementation bodies + private members + typed const value.
export interface User { id: string; name: string; }
export type Role = "admin" | "member";
export enum Status { Active = 1, Disabled = 2 }
export const TIMEOUT_MS: number = 99999;
export const INFERRED_VER = "1.0";

function privateOnly(a: string): void {
  console.log(a);
}

export function greet(u: User): string {
  privateOnly(u.id);
  /* multiline comment with { braces } */
  return "changed body";
}

export class Client {
  public readonly endpoint: string = "https://different-default";
  private secret: number = 42;
  #token = "xyz";
  #extraPrivate() { return 1; }

  public async fetchUser(id: string): Promise<User> {
    return { id, name: "rewritten" };
  }
}

function localHelper(x: number): number {
  return x + 100;
}

export { localHelper };
`
	assertSameExportHash(t, "/repo/web/client.ts", base, internalEdit)
	assertSameExportHash(t, "/repo/web/App.tsx",
		`export function App({ title }: { title: string }): JSX.Element { return <div>{title}</div>; }`,
		`export function App({ title }: { title: string }): JSX.Element { /* edit */ return <section>{title}!</section>; }`,
	)

	// Exported function return type change.
	assertDifferentExportHash(t, "/repo/web/client.ts", base, strings.Replace(base, "greet(u: User): string", "greet(u: User): number", 1))
	// Exported interface change.
	assertDifferentExportHash(t, "/repo/web/client.ts", base, strings.Replace(base, "name: string;", "name: string;\n  email?: string;", 1))
	// Exported enum change.
	assertDifferentExportHash(t, "/repo/web/client.ts", base, strings.Replace(base, "Disabled = 2,", "Disabled = 2,\n  Pending = 3,", 1))
	// Inferred const value change (fail-closed!).
	assertDifferentExportHash(t, "/repo/web/client.ts", base, strings.Replace(base, `INFERRED_VER = "1.0"`, `INFERRED_VER = 2`, 1))
	// Re-exported local helper signature change.
	assertDifferentExportHash(t, "/repo/web/client.ts", base, strings.Replace(base, "function localHelper(x: number): number", "function localHelper(x: string): string", 1))
	// Re-export statement change.
	assertDifferentExportHash(t, "/repo/web/index.ts", `export * from "./a";`, `export * from "./b";`)
}

func TestComputeFileExportHash_Kotlin(t *testing.T) {
	base := `
package com.example.core

data class User(val id: String, val age: Int)

enum class Mode {
    FAST,
    SAFE;

    fun label(): String {
        return name.lowercase()
    }
}

class Service(private val secret: String) {
    init {
        println("init")
    }

    val timeout: Int = 5

    fun compute(x: Int): Int {
        return helper(x)
    }

    fun doubled(x: Int): Int = x * 2

    fun inferred(x: Int) = x + 1

    private fun helper(x: Int): Int = x + 10
}
`

	internalEdit := `
package com.example.core

/* outer /* nested */ comment */
data class User(val id: String, val age: Int)

enum class Mode {
    FAST,
    SAFE;

    fun label(): String {
        return "changed body"
    }
}

class Service(private val secret: String) {
    init {
        println("different init")
    }

    val timeout: Int = 999

    fun compute(x: Int): Int {
        val y = helper2(x)
        return y * 3
    }

    fun doubled(x: Int): Int = x + x

    fun inferred(x: Int) = x + 1

    private fun helper2(x: Int): Int = x - 1
}
`
	assertSameExportHash(t, "/repo/app/Service.kt", base, internalEdit)

	// Data class constructor field change.
	assertDifferentExportHash(t, "/repo/app/Service.kt", base, strings.Replace(base, "val age: Int", "val age: Long", 1))
	// Public method signature change.
	assertDifferentExportHash(t, "/repo/app/Service.kt", base, strings.Replace(base, "fun compute(x: Int): Int", "fun compute(x: Int): Long", 1))
	// Inferred expression-body function change (fail-closed!).
	assertDifferentExportHash(t, "/repo/app/Service.kt", base, strings.Replace(base, "fun inferred(x: Int) = x + 1", `fun inferred(x: Int) = "str"`, 1))
	// Enum constant added.
	assertDifferentExportHash(t, "/repo/app/Service.kt", base, strings.Replace(base, "SAFE;", "SAFE, TURBO;", 1))
}

func TestComputeFileExportHash_Java(t *testing.T) {
	base := `
package com.example;

public class Calculator {
    public static final int VERSION = 1;
    public int counter = 0;
    private int hidden = 1;

    static {
        System.out.println("init");
    }

    public int add(int a, int b) {
        return addInternal(a, b);
    }

    private int addInternal(int a, int b) {
        return a + b + hidden;
    }
}
`

	internalEdit := `
package com.example;

// Updated docs
public class Calculator {
    public static final int VERSION = 1;
    public int counter = 42;
    private String completelyDifferent = "ok";

    static {
        System.out.println("changed static init");
    }

    public int add(int a, int b) {
        return a + b;
    }
}
`
	assertSameExportHash(t, "/repo/src/Calculator.java", base, internalEdit)

	// Public method signature change.
	assertDifferentExportHash(t, "/repo/src/Calculator.java", base, strings.Replace(base, "public int add(int a, int b)", "public long add(int a, int b)", 1))
	// Compile-time constant change.
	assertDifferentExportHash(t, "/repo/src/Calculator.java", base, strings.Replace(base, "VERSION = 1;", "VERSION = 2;", 1))
}

func TestComputeFileExportHash_Rust(t *testing.T) {
	base := `
pub struct Engine {
    pub name: String,
    retries: usize,
}

pub enum State {
    Ready,
    Running,
}

pub const MAX_JOBS: usize = 8;
pub static DEFAULT_NAME: &str = "a";

pub fn run<'a>(s: &'a str) -> usize {
    let raw = r#"// { not a comment or brace }"#;
    helper(s) + raw.len()
}

impl Engine {
    pub fn start(&self) -> bool {
        self.internal()
    }

    fn internal(&self) -> bool {
        true
    }
}

fn helper(s: &str) -> usize {
    s.len()
}
`

	internalEdit := `
/* nested /* comment */ */
pub struct Engine {
    pub name: String,
    retries: u64,
    extra_priv: bool,
}

pub enum State {
    Ready,
    Running,
}

pub const MAX_JOBS: usize = 8;
pub static DEFAULT_NAME: &str = "changed_static_value";

pub fn run<'a>(s: &'a str) -> usize {
    0
}

impl Engine {
    pub fn start(&self) -> bool {
        false
    }

    fn totally_new_private(&mut self) {}
}
`
	assertSameExportHash(t, "/repo/crates/core/src/lib.rs", base, internalEdit)

	// Public fn return type change.
	assertDifferentExportHash(t, "/repo/crates/core/src/lib.rs", base, strings.Replace(base, "-> usize {", "-> u64 {", 1))
	// Public struct field change.
	assertDifferentExportHash(t, "/repo/crates/core/src/lib.rs", base, strings.Replace(base, "pub name: String,", "pub name: &'static str,", 1))
	// Public enum variant change.
	assertDifferentExportHash(t, "/repo/crates/core/src/lib.rs", base, strings.Replace(base, "Running,", "Running,\n    Stopped,", 1))
	// Public const value change.
	assertDifferentExportHash(t, "/repo/crates/core/src/lib.rs", base, strings.Replace(base, "MAX_JOBS: usize = 8;", "MAX_JOBS: usize = 16;", 1))
}

func TestComputeFileExportHash_Python(t *testing.T) {
	base := `
"""Module docstring."""

__all__ = ["Client", "fetch"]

class Client:
    """Client docs."""
    timeout: int = 10

    def __init__(self, url: str) -> None:
        self._url = url

    def get(self, path: str) -> bytes:
        return self._send(path)

    def _send(self, path: str) -> bytes:
        return b""

def fetch(url: str, retries: int = 3) -> str:
    """Fetch helper."""
    return _internal(url)

def _internal(u: str) -> str:
    return u
`

	internalEdit := `
"""Updated module docstring."""
# Added comment

__all__ = ["Client", "fetch"]

def _internal_v2(u: str, extra: int) -> str:
    return u * extra

class Client:
    """Different docs."""
    timeout: int = 999

    def __init__(self, url: str) -> None:
        self._url = url.strip()

    def get(self, path: str) -> bytes:
        # Completely new body
        return b"ok"

def fetch(
    url: str,
    retries: int = 3,
) -> str:
    return "changed"
`
	assertSameExportHash(t, "/repo/py/client.py", base, internalEdit)

	// Public function signature change.
	assertDifferentExportHash(t, "/repo/py/client.py", base, strings.Replace(base, "-> str:", "-> bytes:", 1))
	// Class method signature change.
	assertDifferentExportHash(t, "/repo/py/client.py", base, strings.Replace(base, "def get(self, path: str) -> bytes:", "def get(self, path: str, headers: dict) -> bytes:", 1))
	// __all__ change.
	assertDifferentExportHash(t, "/repo/py/client.py", base, strings.Replace(base, `["Client", "fetch"]`, `["Client"]`, 1))
}

func TestComputeFileExportHash_Swift(t *testing.T) {
	base := `
import Foundation

public struct Config {
    public let host: String
    public private(set) var retries: Int = 3
    private var secret: String = "x"

    public var label: String {
        return "\(host):\(retries)"
    }

    public func connect(timeout: Double) throws -> Bool {
        return helper(timeout)
    }

    private func helper(_ t: Double) -> Bool {
        return t > 0
    }
}

fileprivate func localOnly() {}
`

	internalEdit := `
import Foundation
import os.log

// Updated doc comment
public struct Config {
    public let host: String
    public private(set) var retries: Int = 99
    private var secret: Int = 123

    public var label: String {
        let s = "recomputed"
        return s
    }

    public func connect(timeout: Double) throws -> Bool {
        return true
    }
}
`
	assertSameExportHash(t, "/repo/ios/Config.swift", base, internalEdit)

	// Public method signature change.
	assertDifferentExportHash(t, "/repo/ios/Config.swift", base, strings.Replace(base, "throws -> Bool", "async throws -> Bool", 1))
	// Public private(set) property type change.
	assertDifferentExportHash(t, "/repo/ios/Config.swift", base, strings.Replace(base, "var retries: Int = 3", "var retries: UInt = 3", 1))
}

func TestComputeFileExportHash_UnsupportedAndLimits(t *testing.T) {
	unsupported := []string{
		"/repo/package.json",
		"/repo/tsconfig.json",
		"/repo/tsconfig.app.json",
		"/repo/go.mod",
		"/repo/go.sum",
		"/repo/Cargo.toml",
		"/repo/build.gradle",
		"/repo/build.gradle.kts",
		"/repo/settings.gradle.kts",
		"/repo/gradle/libs.versions.toml",
		"/repo/proto/api.proto",
		"/repo/config.yaml",
		"/repo/Package.swift",
		"/repo/build.rs",
		"/repo/setup.py",
	}
	for _, p := range unsupported {
		if h, ok := ComputeFileExportHash(p, []byte(`{"name":"x"}`)); ok || h != "" {
			t.Fatalf("ComputeFileExportHash(%s) = (%q, %v), want (\"\", false)", p, h, ok)
		}
	}

	// Oversized Go file (>2 MiB) fails closed.
	oversized := append([]byte("package big\n// "), bytes.Repeat([]byte("a"), maxExportFingerprintBytes+1)...)
	if h, ok := ComputeFileExportHash("/repo/big.go", oversized); ok || h != "" {
		t.Fatalf("ComputeFileExportHash(oversized) = (%q, %v), want (\"\", false)", h, ok)
	}
}

func TestClassifyChangedFiles(t *testing.T) {
	oldFiles := map[string][]byte{
		"/repo/a.go":             []byte("package p\nfunc Foo() int { return 1 }\n"),
		"/repo/b.go":             []byte("package p\nfunc Bar() int { return 1 }\n"),
		"/repo/same.go":          []byte("package p\nfunc Same() {}\n"),
		"/repo/package.json":     []byte(`{"name":"a","version":"1.0.0"}`),
		"/repo/build.gradle.kts": []byte(`plugins { kotlin("jvm") }`),
		"/repo/deleted.go":       []byte("package p\nfunc Gone() {}\n"),
	}
	newFiles := map[string][]byte{
		"/repo/a.go":             []byte("package p\nfunc Foo() int { return 2 }\n"),      // body-only
		"/repo/b.go":             []byte("package p\nfunc Bar(x int) int { return x }\n"), // API changed
		"/repo/same.go":          []byte("package p\nfunc Same() {}\n"),                   // identical
		"/repo/package.json":     []byte(`{"name":"a","version":"1.0.1"}`),                // unsupported config
		"/repo/build.gradle.kts": []byte(`plugins { kotlin("jvm") version "2.0" }`),       // unsupported gradle
		"/repo/added.go":         []byte("package p\nfunc Added() {}\n"),                  // newly added
	}

	changed := []string{
		"/repo/b.go",
		"/repo/a.go",
		"/repo/same.go",
		"/repo/package.json",
		"/repo/build.gradle.kts",
		"/repo/added.go",
		"/repo/deleted.go",
		"/repo/a.go", // duplicate path should be deduplicated
	}

	got := ClassifyChangedFiles(
		changed,
		func(p string) ([]byte, bool) { b, ok := oldFiles[p]; return b, ok },
		func(p string) ([]byte, bool) { b, ok := newFiles[p]; return b, ok },
	)

	wantChanged := []string{
		"/repo/added.go",
		"/repo/b.go",
		"/repo/build.gradle.kts",
		"/repo/deleted.go",
		"/repo/package.json",
	}
	wantUnchanged := []string{
		"/repo/a.go",
		"/repo/same.go",
	}
	if !reflect.DeepEqual(got.APIChangedPaths, wantChanged) {
		t.Fatalf("APIChangedPaths = %v, want %v", got.APIChangedPaths, wantChanged)
	}
	if !reflect.DeepEqual(got.APIUnchangedPaths, wantUnchanged) {
		t.Fatalf("APIUnchangedPaths = %v, want %v", got.APIUnchangedPaths, wantUnchanged)
	}

	// Empty input returns non-nil slices.
	empty := ClassifyChangedFiles(nil, nil, nil)
	if empty.APIChangedPaths == nil || empty.APIUnchangedPaths == nil {
		t.Fatalf("expected non-nil empty slices, got %+v", empty)
	}
}

func BenchmarkComputeFileExportHash_Go(b *testing.B) {
	src := []byte(`package bench
import "context"
type Service struct { Name string; count int }
func (s *Service) Handle(ctx context.Context, id string) (int, error) {
	sum := 0
	for i := 0; i < 100; i++ { sum += i }
	return sum, nil
}
`)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := ComputeFileExportHash("/repo/bench.go", src); !ok {
			b.Fatal("expected supported=true")
		}
	}
}

func BenchmarkComputeFileExportHash_TS(b *testing.B) {
	src := []byte(`
export interface Item { id: string; count: number; }
export class Store {
  private items: Item[] = [];
  public add(item: Item): number { this.items.push(item); return this.items.length; }
}
export function summarize(items: Item[]): number { return items.reduce((a, b) => a + b.count, 0); }
`)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := ComputeFileExportHash("/repo/store.ts", src); !ok {
			b.Fatal("expected supported=true")
		}
	}
}

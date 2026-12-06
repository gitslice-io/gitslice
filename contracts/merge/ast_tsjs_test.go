package merge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/core/diffutil"
)

func TestTryAutoMergeTSConcurrentImportsAndNamedSpecifiers(t *testing.T) {
	base := `import { alpha } from './utils';
import type { BaseConfig } from './types';
import './polyfill';

export function run(x: number): number {
  return alpha(x);
}

export function helper(): number {
  return 1;
}
`
	ours := `import { alpha, beta } from './utils';
import type { BaseConfig, ExtraConfig } from './types';
import './polyfill';
import { format } from './fmt';

export function run(x: number): number {
  return format(alpha(x), beta(x));
}

export function helper(): number {
  return 1;
}
`
	theirs := `import { alpha, gamma } from './utils';
import type { BaseConfig, ThemeConfig } from './types';
import './polyfill';
import * as path from 'node:path';

export function run(x: number): number {
  return alpha(x);
}

export function helper(): number {
  return path.sep.length;
}
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict on concurrent TS import edits")
	}

	got, ok := TryAutoMerge("/acme/web/app.ts", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected TS structural auto-merge to succeed")
	}
	out := string(got)
	for _, want := range []string{
		"import { alpha, beta, gamma } from './utils';",
		"import type { BaseConfig, ExtraConfig, ThemeConfig } from './types';",
		"import './polyfill';",
		"import * as path from 'node:path';",
		"import { format } from './fmt';",
		"return format(alpha(x), beta(x));",
		"return path.sep.length;",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged TS missing %q:\n%s", want, out)
		}
	}
	// Side-effect import must remain before newly added trailing imports.
	if strings.Index(out, "import './polyfill';") > strings.Index(out, "import * as path") {
		t.Fatalf("side-effect import order broken:\n%s", out)
	}
}

func TestTryAutoMergeTSMultilineImportsDefaultAndDirectives(t *testing.T) {
	base := `"use client";

import React, {
  useState,
} from "react";
import { type User, loadUser } from "./api";

export function Profile() {
  const [n] = useState(0);
  return loadUser(n);
}
`
	ours := `"use client";

import React, {
  useMemo,
  useState,
} from "react";
import { type User, type Role, loadUser } from "./api";

export function Profile() {
  const [n] = useState(0);
  return useMemo(() => loadUser(n), [n]);
}
`
	theirs := `"use client";

import React, {
  useEffect,
  useState,
} from "react";
import { type User, loadUser, saveUser } from "./api";

export function Profile() {
  const [n] = useState(0);
  return loadUser(n);
}

export function extra() {
  return saveUser();
}
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict")
	}

	got, ok := TryAutoMerge("/acme/web/Profile.tsx", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected TSX structural auto-merge to succeed")
	}
	out := string(got)
	if !strings.HasPrefix(out, "\"use client\";\n") {
		t.Fatalf("expected 'use client' directive preserved at top:\n%s", out)
	}
	for _, want := range []string{
		"import React, {\n",
		"  useEffect,\n",
		"  useMemo,\n",
		"  useState,\n",
		`} from "react";`,
		"type Role",
		"type User",
		"loadUser",
		"saveUser",
		"export function extra()",
		"useMemo(() => loadUser(n), [n])",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged TSX missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergeTSConcurrentEOFDeclarationsAndBarrelExports(t *testing.T) {
	base := `import { base } from './base';

/** Greets a user. */
export function greet(name: string): string {
  return base(name);
}

export interface Options {
  verbose: boolean;
}
`
	ours := `import { base } from './base';
import { format } from './fmt';

/** Greets a user. */
export function greet(name: string): string {
  return base(name);
}

export interface Options {
  verbose: boolean;
}

/** Formats a title with template interpolation. */
export async function renderTitle(name: string): Promise<string> {
  return format(` + "`" + `Hello ${name}: ${` + "`" + `nested ${ { k: 1 }.k }` + "`" + `}` + "`" + `);
}

export type Status =
  | 'open'
  | 'closed'

export const enum Mode {
  Fast = 1,
  Safe = 2,
}
`
	theirs := `import { base } from './base';
import { logger } from './log';

/** Greets a user. */
export function greet(name: string): string {
  return base(name);
}

export interface Options {
  verbose: boolean;
}

// Service manages background tasks.
export class TaskService {
  run(input: string): boolean {
    const ratio = 10 / 2 / 5;
    return /task\/[a-z/]+/gi.test(input) && ratio > 0;
  }
}

export const DEFAULT_TIMEOUT = 5000;
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict for concurrent EOF declarations")
	}

	got, ok := TryAutoMerge("/acme/web/service.ts", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected TS Stage 2 declaration merge to succeed")
	}
	out := string(got)
	for _, want := range []string{
		"import { format } from './fmt';",
		"import { logger } from './log';",
		"/** Greets a user. */",
		"/** Formats a title with template interpolation. */",
		"export async function renderTitle(",
		"export type Status =",
		"export const enum Mode",
		"// Service manages background tasks.",
		"export class TaskService",
		"export const DEFAULT_TIMEOUT = 5000;",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged TS missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergeTSBarrelExportsAndSpecMerge(t *testing.T) {
	base := `export { alpha } from './alpha';
export * from './common';
`
	ours := `export { alpha, beta } from './alpha';
export * from './common';
export { oursThing } from './ours';
`
	theirs := `export { alpha, gamma } from './alpha';
export * from './common';
export { theirsThing } from './theirs';
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict on barrel file")
	}

	got, ok := TryAutoMerge("/acme/web/index.ts", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected TS barrel export merge to succeed")
	}
	out := string(got)
	for _, want := range []string{
		"export { alpha, beta, gamma } from './alpha';",
		"export * from './common';",
		"export { theirsThing } from './theirs';",
		"export { oursThing } from './ours';",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged barrel file missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergeTSXJSXTextApostrophesAndGenericArrows(t *testing.T) {
	base := `import React from 'react';

export const identity = <T extends object>(x: T): T => x;

export function Header() {
  return (
    <>
      <h1>Welcome</h1>
    </>
  );
}
`
	ours := `import React from 'react';

export const identity = <T extends object>(x: T): T => x;

export function Header() {
  return (
    <>
      <h1>Welcome</h1>
    </>
  );
}

export function Banner({ user }: { user: string }) {
  return (
    <div className="banner">
      <p>It's 1 / 2 of {user}'s quota!</p>
      <Icon name="check" />
    </div>
  );
}
`
	theirs := `import React from 'react';

export const identity = <T extends object>(x: T): T => x;

export function Header() {
  return (
    <>
      <h1>Welcome</h1>
    </>
  );
}

export const wrap = <T,>(v: T) => <List<T> items={[v]} />;
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict on TSX EOF additions")
	}

	got, ok := TryAutoMerge("/acme/web/Banner.tsx", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected TSX auto-merge with JSX apostrophes and generics to succeed")
	}
	out := string(got)
	for _, want := range []string{
		"It's 1 / 2 of {user}'s quota!",
		"export function Banner(",
		"export const wrap = <T,>(v: T) => <List<T> items={[v]} />;",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged TSX missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergeTSValueAndTypeSameNameAndExtensions(t *testing.T) {
	base := `export const User = { id: '1' };
export type User = typeof User;
`
	ours := `export const User = { id: '1' };
export type User = typeof User;

export const oursFn = () => 1;
`
	theirs := `export const User = { id: '1' };
export type User = typeof User;

export const theirsFn = () => 2;
`
	for _, ext := range []string{".ts", ".tsx", ".mts", ".cts"} {
		got, ok := TryAutoMerge("/acme/mod"+ext, []byte(base), []byte(ours), []byte(theirs))
		if !ok {
			t.Fatalf("expected clean merge for %s", ext)
		}
		if !strings.Contains(string(got), "oursFn") || !strings.Contains(string(got), "theirsFn") {
			t.Fatalf("merged %s missing additions:\n%s", ext, string(got))
		}
	}

	// Plain JS extensions (.js, .jsx, .mjs, .cjs)
	jsBase := "import { a } from './a.js';\n\nexport function base() { return a(); }\n"
	jsOurs := "import { a, b } from './a.js';\n\nexport function base() { return a(); }\n\nexport function ours() { return b(); }\n"
	jsTheirs := "import { a, c } from './a.js';\n\nexport function base() { return a(); }\n\nexport function theirs() { return c(); }\n"
	for _, ext := range []string{".js", ".jsx", ".mjs", ".cjs"} {
		got, ok := TryAutoMerge("/acme/mod"+ext, []byte(jsBase), []byte(jsOurs), []byte(jsTheirs))
		if !ok {
			t.Fatalf("expected clean merge for %s", ext)
		}
		out := string(got)
		if !strings.Contains(out, "{ a, b, c }") || !strings.Contains(out, "function ours()") || !strings.Contains(out, "function theirs()") {
			t.Fatalf("merged %s unexpected:\n%s", ext, out)
		}
	}
}

func TestTryAutoMergeTSBaseWithoutImportsAndDeduplication(t *testing.T) {
	base := `export function base() {
  return 1;
}
`
	ours := `import { a } from './a';

export function base() {
  return 1;
}

export function shared() {
  return a();
}

export function oursOnly() {
  return 2;
}
`
	theirs := `import { b } from './b';

export function base() {
  return 1;
}

export function shared() {
  return a();
}

export function theirsOnly() {
  return 3;
}
`
	got, ok := TryAutoMerge("noimports.ts", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected clean merge when base had no imports and both added identical shared()")
	}
	out := string(got)
	if strings.Count(out, "export function shared()") != 1 {
		t.Fatalf("expected shared() exactly once:\n%s", out)
	}
	for _, want := range []string{"import { a } from './a';", "import { b } from './b';", "oursOnly", "theirsOnly"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergeTSFailSafeCases(t *testing.T) {
	t.Run("same function body edited differently", func(t *testing.T) {
		base := "export function calc(x: number) {\n  return x + 1;\n}\n"
		ours := "export function calc(x: number) {\n  return x + 2;\n}\n"
		theirs := "export function calc(x: number) {\n  return x * 3;\n}\n"
		if got, ok := TryAutoMerge("calc.ts", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe, got:\n%s", string(got))
		}
	})

	t.Run("same symbol added differently at EOF", func(t *testing.T) {
		base := "export function a() { return 1; }\n"
		ours := "export function a() { return 1; }\n\nexport function dup() { return 2; }\n"
		theirs := "export function a() { return 1; }\n\nexport const dup = () => 3;\n"
		if got, ok := TryAutoMerge("dup.ts", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on value namespace collision, got:\n%s", string(got))
		}
	})

	t.Run("conflicting export default", func(t *testing.T) {
		base := "export const a = 1;\n"
		ours := "export const a = 1;\n\nexport default function one() { return 1; }\n"
		theirs := "export const a = 1;\n\nexport default class Two {}\n"
		if got, ok := TryAutoMerge("def.ts", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on duplicate export default, got:\n%s", string(got))
		}
	})

	t.Run("conflicting default import names for same module", func(t *testing.T) {
		base := "export const a = 1;\n"
		ours := "import Foo from './mod';\n\nexport const a = 1;\nexport const x = Foo;\n"
		theirs := "import Bar from './mod';\n\nexport const a = 1;\nexport const y = Bar;\n"
		if got, ok := TryAutoMerge("imp.ts", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on conflicting default import, got:\n%s", string(got))
		}
	})

	t.Run("conflicting namespace import names for same module", func(t *testing.T) {
		base := "export const a = 1;\n"
		ours := "import * as A from './mod';\n\nexport const a = 1;\nexport const x = A;\n"
		theirs := "import * as B from './mod';\n\nexport const a = 1;\nexport const y = B;\n"
		if got, ok := TryAutoMerge("ns.ts", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on conflicting namespace import, got:\n%s", string(got))
		}
	})

	t.Run("conflicting alias for same imported specifier", func(t *testing.T) {
		base := "import { a } from './mod';\n\nexport const x = a;\n"
		ours := "import { a, b as b1 } from './mod';\n\nexport const x = a;\nexport const y = b1;\n"
		theirs := "import { a, b as b2 } from './mod';\n\nexport const x = a;\nexport const z = b2;\n"
		if got, ok := TryAutoMerge("alias.ts", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on conflicting specifier alias, got:\n%s", string(got))
		}
	})

	t.Run("same local binding from two different modules", func(t *testing.T) {
		base := "export const x = 1;\n"
		ours := "import { Foo } from './a';\n\nexport const x = 1;\nexport const y = Foo;\n"
		theirs := "import { Foo } from './b';\n\nexport const x = 1;\nexport const z = Foo;\n"
		if got, ok := TryAutoMerge("local.ts", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on duplicate local import binding, got:\n%s", string(got))
		}
	})

	t.Run("comment inside edited import specifier list fails safe", func(t *testing.T) {
		base := "import {\n  // important\n  a,\n} from './mod';\n\nexport const x = a;\n"
		ours := "import {\n  // important\n  a,\n  b,\n} from './mod';\n\nexport const x = a;\nexport const y = b;\n"
		theirs := "import {\n  // important\n  a,\n  c,\n} from './mod';\n\nexport const x = a;\nexport const z = c;\n"
		if got, ok := TryAutoMerge("impcmt.ts", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on comment inside edited import specifiers, got:\n%s", string(got))
		}
	})

	t.Run("unbalanced braces fail safe", func(t *testing.T) {
		base := "export function a() { return 1; }\n"
		ours := "export function a() { return 1;\n"
		theirs := "export function a() { return 1; }\n\nexport function b() { return 2; }\n"
		if got, ok := TryAutoMerge("broken.ts", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on unbalanced braces, got:\n%s", string(got))
		}
	})

	t.Run("unterminated template literal fails safe", func(t *testing.T) {
		base := "export const a = 1;\n"
		ours := "export const a = 1;\nexport const b = `unterminated\n"
		theirs := "export const a = 1;\nexport const c = 2;\n"
		if got, ok := TryAutoMerge("tpl.ts", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on unterminated template literal, got:\n%s", string(got))
		}
	})

	t.Run("unclosed JSX tag fails safe", func(t *testing.T) {
		base := "export function A() { return <div />; }\n"
		ours := "export function A() { return <div />; }\nexport function B() { return <div><span></div>; }\n"
		theirs := "export function A() { return <div />; }\nexport function C() { return <span />; }\n"
		if got, ok := TryAutoMerge("jsx.tsx", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on mismatched JSX tag, got:\n%s", string(got))
		}
	})

	t.Run("floating inter-declaration comment fails safe in Stage 2", func(t *testing.T) {
		base := "export const a = 1;\n\n// Floating banner\n\nexport const b = 2;\n"
		ours := "export const a = 1;\n\n// Floating banner\n\nexport const b = 2;\nexport const c = 3;\n"
		theirs := "export const a = 1;\n\n// Floating banner\n\nexport const b = 2;\nexport const d = 4;\n"
		if got, ok := TryAutoMerge("float.ts", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on floating inter-declaration comment, got:\n%s", string(got))
		}
	})

	t.Run("delete vs modify same declaration fails safe", func(t *testing.T) {
		base := "export function keep() {}\n\nexport function old() { return 1; }\n"
		ours := "export function keep() {}\n"
		theirs := "export function keep() {}\n\nexport function old() { return 2; }\n"
		if got, ok := TryAutoMerge("delmod.ts", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on delete vs modify, got:\n%s", string(got))
		}
	})

	t.Run("interleaved import after code fails safe", func(t *testing.T) {
		base := "export const a = 1;\nimport { b } from './b';\n"
		ours := "export const a = 1;\nimport { b, c } from './b';\n"
		theirs := "export const a = 1;\nimport { b, d } from './b';\n"
		if got, ok := TryAutoMerge("interleaved.ts", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on interleaved import, got:\n%s", string(got))
		}
	})

	t.Run("multiple declarations on one line fails safe in Stage 2", func(t *testing.T) {
		base := "export const a = 1; export const b = 2;\n"
		ours := "export const a = 1; export const b = 2;\nexport const c = 3;\n"
		theirs := "export const a = 1; export const b = 2;\nexport const d = 4;\n"
		if got, ok := TryAutoMerge("sameline.ts", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on same-line multi-declarations, got:\n%s", string(got))
		}
	})
}

func TestTryAutoMergeTSObjectReturnTypesGenericConstraintsAndCRLF(t *testing.T) {
	base := "export function pick<T extends { id: string }>(x: T): { id: string } {\r\n  return { id: x.id };\r\n}\r\n"
	ours := "export function pick<T extends { id: string }>(x: T): { id: string } {\r\n  return { id: x.id };\r\n}\r\n\r\nexport class Box<T extends { key: string }> {\r\n  value!: T;\r\n}\r\n"
	theirs := "export function pick<T extends { id: string }>(x: T): { id: string } {\r\n  return { id: x.id };\r\n}\r\n\r\nexport interface Named<T extends { name: string }> {\r\n  item: T;\r\n}\r\n"

	got, ok := TryAutoMerge("/acme/web/generics.ts", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected clean merge for TS object return types and generic brace constraints")
	}
	out := string(got)
	if !strings.Contains(out, "\r\n") {
		t.Fatalf("expected CRLF line endings preserved:\n%q", out)
	}
	for _, want := range []string{"export function pick<T extends { id: string }>", "export class Box<T extends { key: string }>", "export interface Named<T extends { name: string }>"} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged TS missing %q:\n%s", want, out)
		}
	}
}

func TestParseRealRepoTSAndTSXFiles(t *testing.T) {
	webSrc := filepath.Join("..", "..", "web", "src")
	if _, err := os.Stat(webSrc); err != nil {
		t.Skipf("web/src not present: %v", err)
	}
	lexed := 0
	parsed := 0
	var lexFailures []string
	var parseFailures []string
	err := filepath.WalkDir(webSrc, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "gen" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(p))
		if ext != ".ts" && ext != ".tsx" {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		norm, ok := tsPyNormalizeLineEndings(data)
		if !ok {
			lexFailures = append(lexFailures, p+": bad line endings")
			return nil
		}
		if _, _, ok := lexTSJS(string(norm), isTSJSXExt(p)); !ok {
			lexFailures = append(lexFailures, p)
			return nil
		}
		lexed++
		base := filepath.Base(p)
		if strings.Contains(base, ".test.") || strings.Contains(base, ".gen.") {
			return nil
		}
		if _, ok := parseTSFileForMerge(p, norm); !ok {
			parseFailures = append(parseFailures, p)
			return nil
		}
		parsed++
		return nil
	})
	if err != nil {
		t.Fatalf("walk web/src: %v", err)
	}
	if lexed == 0 || parsed == 0 {
		t.Fatalf("expected real TS/TSX files under web/src, got lexed=%d parsed=%d", lexed, parsed)
	}
	if len(lexFailures) > 0 {
		t.Fatalf("failed to lex %d/%d real repo TS/TSX files: %v", len(lexFailures), lexed+len(lexFailures), lexFailures)
	}
	if len(parseFailures) > 0 {
		t.Fatalf("failed to parse %d/%d real repo non-test TS/TSX files: %v", len(parseFailures), parsed+len(parseFailures), parseFailures)
	}
}

func TestTryAutoMergeTSJSClassAndInterfaceSiblingMembers(t *testing.T) {
	t.Run("TypeScript class sibling methods (eval scenario)", func(t *testing.T) {
		base := `export class ApiClient {
  constructor(private readonly baseUrl: string) {}

  healthUrl(): string {
    return this.baseUrl + "/health";
  }
}
`
		ours := `export class ApiClient {
  constructor(private readonly baseUrl: string) {}

  healthUrl(): string {
    return this.baseUrl + "/health";
  }

  usersUrl(): string {
    return this.baseUrl + "/users";
  }
}
`
		theirs := `export class ApiClient {
  constructor(private readonly baseUrl: string) {}

  healthUrl(): string {
    return this.baseUrl + "/health";
  }

  metricsUrl(): string {
    return this.baseUrl + "/metrics";
  }
}
`
		got, ok := TryAutoMerge("src/client/api.ts", []byte(base), []byte(ours), []byte(theirs))
		if !ok {
			t.Fatal("expected TS class sibling methods to auto-merge cleanly")
		}
		out := string(got)
		for _, want := range []string{"constructor(private readonly baseUrl: string)", "healthUrl(): string", "usersUrl(): string", "metricsUrl(): string"} {
			if !strings.Contains(out, want) {
				t.Fatalf("merged TS class missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("JavaScript class sibling methods named get/set/has (eval scenario)", func(t *testing.T) {
		base := `export class MemoryStore {
  constructor() {
    this.map = new Map();
  }

  get(key) {
    return this.map.get(key);
  }
}
`
		ours := `export class MemoryStore {
  constructor() {
    this.map = new Map();
  }

  get(key) {
    return this.map.get(key);
  }

  set(key, value) {
    this.map.set(key, value);
  }
}
`
		theirs := `export class MemoryStore {
  constructor() {
    this.map = new Map();
  }

  get(key) {
    return this.map.get(key);
  }

  has(key) {
    return this.map.has(key);
  }
}
`
		got, ok := TryAutoMerge("lib/store.js", []byte(base), []byte(ours), []byte(theirs))
		if !ok {
			t.Fatal("expected JS class sibling methods to auto-merge cleanly")
		}
		out := string(got)
		for _, want := range []string{"get(key)", "set(key, value)", "has(key)"} {
			if !strings.Contains(out, want) {
				t.Fatalf("merged JS class missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("getters, setters, static, private #, async, and arrow fields merge cleanly", func(t *testing.T) {
		base := `export class Service {
  #secret = "base";

  get secret(): string {
    return this.#secret;
  }
}
`
		ours := `export class Service {
  #secret = "base";

  get secret(): string {
    return this.#secret;
  }

  set secret(val: string) {
    this.#secret = val;
  }

  static async ping(): Promise<boolean> {
    return true;
  }
}
`
		theirs := `export class Service {
  #secret = "base";

  get secret(): string {
    return this.#secret;
  }

  readonly onEvent = (id: string): void => {
    console.log(id);
  };
}
`
		got, ok := TryAutoMerge("svc.ts", []byte(base), []byte(ours), []byte(theirs))
		if !ok {
			t.Fatal("expected TS class getter/setter/static/arrow members to merge cleanly")
		}
		out := string(got)
		for _, want := range []string{"get secret()", "set secret(val: string)", "static async ping()", "readonly onEvent = (id: string): void =>"} {
			if !strings.Contains(out, want) {
				t.Fatalf("merged TS class missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("TypeScript interface sibling properties merge cleanly", func(t *testing.T) {
		base := `export interface User {
  id: string;
  email: string;
}
`
		ours := `export interface User {
  id: string;
  email: string;
  displayName?: string;
}
`
		theirs := `export interface User {
  id: string;
  email: string;
  role: "admin" | "member";
}
`
		got, ok := TryAutoMerge("types.ts", []byte(base), []byte(ours), []byte(theirs))
		if !ok {
			t.Fatal("expected TS interface sibling members to merge cleanly")
		}
		out := string(got)
		for _, want := range []string{"displayName?: string;", `role: "admin" | "member";`} {
			if !strings.Contains(out, want) {
				t.Fatalf("merged TS interface missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("same method edited differently fails safe", func(t *testing.T) {
		base := `export class Pricing {
  withTax(amount: number): number {
    return amount * 1.05;
  }
}
`
		ours := `export class Pricing {
  withTax(amount: number): number {
    return amount * 1.08;
  }
}
`
		theirs := `export class Pricing {
  withTax(amount: number): number {
    return amount * 1.10;
  }
}
`
		if got, ok := TryAutoMerge("pricing.ts", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on same TS method edit, got:\n%s", string(got))
		}
	})

	t.Run("duplicate method name added by both sides fails safe", func(t *testing.T) {
		base := `export class C {
  a() { return 1; }
}
`
		ours := `export class C {
  a() { return 1; }
  b() { return 2; }
}
`
		theirs := `export class C {
  a() { return 1; }
  b() { return 3; }
}
`
		if got, ok := TryAutoMerge("dup.ts", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on duplicate TS method name, got:\n%s", string(got))
		}
	})

	t.Run("floating comment inside class fails safe", func(t *testing.T) {
		base := `export class C {
  a() { return 1; }

  // Floating section banner

  b() { return 2; }
}
`
		ours := strings.Replace(base, "  b() { return 2; }", "  b() { return 2; }\n  c() { return 3; }", 1)
		theirs := strings.Replace(base, "  b() { return 2; }", "  b() { return 2; }\n  d() { return 4; }", 1)
		if got, ok := TryAutoMerge("float.ts", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on floating comment inside TS class, got:\n%s", string(got))
		}
	})
}

package merge

import (
	"strings"
	"testing"
)

func TestLiteralMerge_Go_MapLiteralInFunc(t *testing.T) {
	base := `package routes

func DefaultHeaders() map[string]string {
	return map[string]string{
		"Content-Type": "application/json",
		"X-App":        "gitslice",
	}
}
`
	ours := `package routes

func DefaultHeaders() map[string]string {
	return map[string]string{
		"Content-Type": "application/json",
		"X-App":        "gitslice",
		"X-Region":     "us-west-2",
	}
}
`
	theirs := `package routes

func DefaultHeaders() map[string]string {
	return map[string]string{
		"Content-Type": "application/json",
		"X-App":        "gitslice",
		"X-Trace":      "enabled",
	}
}
`
	merged, ok := TryAutoMerge("pkg/routes/registry.go", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatalf("expected clean Go map literal auto-merge")
	}
	got := string(merged)
	for _, want := range []string{`"Content-Type": "application/json"`, `"X-App":`, `"gitslice"`, `"X-Trace":`, `"enabled"`, `"X-Region":`, `"us-west-2"`} {
		if !strings.Contains(got, want) {
			t.Errorf("merged Go output missing %q:\n%s", want, got)
		}
	}
}

func TestLiteralMerge_Go_KeyedStructAndMethod(t *testing.T) {
	base := `package cfg

type Options struct {
	Host    string
	Port    int
	Timeout int
	TLS     bool
}

func (o Options) WithDefaults() Options {
	return Options{
		Host: "localhost",
		Port: 8080,
	}
}
`
	ours := `package cfg

type Options struct {
	Host    string
	Port    int
	Timeout int
	TLS     bool
}

func (o Options) WithDefaults() Options {
	return Options{
		Host:    "localhost",
		Port:    8080,
		Timeout: 30,
	}
}
`
	theirs := `package cfg

type Options struct {
	Host    string
	Port    int
	Timeout int
	TLS     bool
}

func (o Options) WithDefaults() Options {
	return Options{
		Host: "localhost",
		Port: 8080,
		TLS:  true,
	}
}
`
	merged, ok := TryAutoMerge("pkg/cfg/options.go", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatalf("expected clean Go keyed struct literal auto-merge")
	}
	got := string(merged)
	for _, want := range []string{"Host:", "Port:", "Timeout: 30", "TLS:     true"} {
		if !strings.Contains(got, want) {
			t.Errorf("merged Go struct output missing %q:\n%s", want, got)
		}
	}
}

func TestLiteralMerge_Go_EmptyMapAndModifyDelete(t *testing.T) {
	base := `package p

func Labels() map[string]string {
	return map[string]string{}
}
`
	ours := `package p

func Labels() map[string]string {
	return map[string]string{
		"env": "prod",
	}
}
`
	theirs := `package p

func Labels() map[string]string {
	return map[string]string{
		"tier": "api",
	}
}
`
	merged, ok := TryAutoMerge("labels.go", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatalf("expected clean Go empty-base map literal auto-merge")
	}
	got := string(merged)
	if !strings.Contains(got, `"env":  "prod"`) || !strings.Contains(got, `"tier": "api"`) {
		t.Fatalf("unexpected merged Go empty map:\n%s", got)
	}

	// One side deletes an unmodified key while the other modifies a distinct key.
	base2 := `package p

func Labels() map[string]string {
	return map[string]string{
		"a": "1",
		"b": "2",
	}
}
`
	ours2 := `package p

func Labels() map[string]string {
	return map[string]string{
		"b": "2",
	}
}
`
	theirs2 := `package p

func Labels() map[string]string {
	return map[string]string{
		"a": "1",
		"b": "20",
	}
}
`
	merged2, ok := TryAutoMerge("labels.go", []byte(base2), []byte(ours2), []byte(theirs2))
	if !ok {
		t.Fatalf("expected clean Go delete+distinct-modify merge")
	}
	got2 := string(merged2)
	if strings.Contains(got2, `"a"`) || !strings.Contains(got2, `"b": "20"`) {
		t.Fatalf("unexpected merged Go delete+modify output:\n%s", got2)
	}
}

func TestLiteralMerge_TS_ObjectLiteralInFunc(t *testing.T) {
	base := `export function defaultOptions() {
  return {
    timeoutMs: 5000,
    retries: 2,
  };
}
`
	ours := `export function defaultOptions() {
  return {
    timeoutMs: 5000,
    retries: 2,
    keepAlive: true,
  };
}
`
	theirs := `export function defaultOptions() {
  return {
    timeoutMs: 5000,
    retries: 2,
    compression: "gzip",
  };
}
`
	merged, ok := TryAutoMerge("src/config/options.ts", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatalf("expected clean TS object literal auto-merge")
	}
	got := string(merged)
	for _, want := range []string{"timeoutMs: 5000,", "retries: 2,", `compression: "gzip",`, "keepAlive: true,"} {
		if !strings.Contains(got, want) {
			t.Errorf("merged TS output missing %q:\n%s", want, got)
		}
	}
}

func TestLiteralMerge_TS_ConstArrowAndClassMethodAndReturnType(t *testing.T) {
	// Concise arrow returning object literal: () => ({ ... })
	baseArrow := `export const buildConfig = () => ({
  host: "localhost",
  port: 3000,
});
`
	oursArrow := `export const buildConfig = () => ({
  host: "localhost",
  port: 3000,
  tls: true,
});
`
	theirsArrow := `export const buildConfig = () => ({
  host: "localhost",
  port: 3000,
  "x-mode": "strict",
});
`
	mergedArrow, ok := TryAutoMerge("src/config.ts", []byte(baseArrow), []byte(oursArrow), []byte(theirsArrow))
	if !ok {
		t.Fatalf("expected clean TS concise arrow object literal merge")
	}
	gotArrow := string(mergedArrow)
	if !strings.Contains(gotArrow, "tls: true,") || !strings.Contains(gotArrow, `"x-mode": "strict",`) {
		t.Fatalf("unexpected TS arrow merge output:\n%s", gotArrow)
	}

	// Class method with explicit object return type annotation.
	baseMethod := `export class Client {
  defaults(): { timeoutMs: number; retries: number } {
    return {
      timeoutMs: 5000,
      retries: 2,
    };
  }
}
`
	oursMethod := `export class Client {
  defaults(): { timeoutMs: number; retries: number } {
    return {
      timeoutMs: 5000,
      retries: 2,
      keepAlive: true,
    };
  }
}
`
	theirsMethod := `export class Client {
  defaults(): { timeoutMs: number; retries: number } {
    return {
      timeoutMs: 5000,
      retries: 2,
      compression: "gzip",
    };
  }
}
`
	mergedMethod, ok := TryAutoMerge("src/client.ts", []byte(baseMethod), []byte(oursMethod), []byte(theirsMethod))
	if !ok {
		t.Fatalf("expected clean TS class method object literal merge")
	}
	gotMethod := string(mergedMethod)
	if !strings.Contains(gotMethod, "keepAlive: true,") || !strings.Contains(gotMethod, `compression: "gzip",`) {
		t.Fatalf("unexpected TS method merge output:\n%s", gotMethod)
	}
}

func TestLiteralMerge_Py_DictLiteralInFuncAndClassMethod(t *testing.T) {
	base := `def build_defaults() -> dict:
    return {
        "timeout": 30,
        "retries": 3,
    }
`
	ours := `def build_defaults() -> dict:
    return {
        "timeout": 30,
        "retries": 3,
        "pool_size": 16,
    }
`
	theirs := `def build_defaults() -> dict:
    return {
        "timeout": 30,
        "retries": 3,
        "keepalive": True,
    }
`
	merged, ok := TryAutoMerge("app/settings.py", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatalf("expected clean Python dict literal auto-merge")
	}
	got := string(merged)
	for _, want := range []string{`"timeout": 30,`, `"retries": 3,`, `"keepalive": True,`, `"pool_size": 16,`} {
		if !strings.Contains(got, want) {
			t.Errorf("merged Python output missing %q:\n%s", want, got)
		}
	}

	// Class method + int/bool/None static keys.
	baseCls := `class Settings:
    async def defaults(self) -> dict:
        return {
            1: "one",
            False: "off",
        }
`
	oursCls := `class Settings:
    async def defaults(self) -> dict:
        return {
            1: "one",
            False: "off",
            2: "two",
        }
`
	theirsCls := `class Settings:
    async def defaults(self) -> dict:
        return {
            1: "one",
            False: "off",
            None: "unset",
        }
`
	mergedCls, ok := TryAutoMerge("app/settings.py", []byte(baseCls), []byte(oursCls), []byte(theirsCls))
	if !ok {
		t.Fatalf("expected clean Python class method dict literal merge")
	}
	gotCls := string(mergedCls)
	if !strings.Contains(gotCls, `2: "two",`) || !strings.Contains(gotCls, `None: "unset",`) {
		t.Fatalf("unexpected Python class method merge output:\n%s", gotCls)
	}
}

func TestLiteralMerge_FailSafeHazards(t *testing.T) {
	cases := []struct {
		name     string
		filePath string
		base     string
		ours     string
		theirs   string
	}{
		// ---------- Same-key value conflicts ----------
		{
			name:     "go_same_key_value_conflict",
			filePath: "a.go",
			base: `package p

func Headers() map[string]string {
	return map[string]string{
		"X-App": "v1",
	}
}
`,
			ours: `package p

func Headers() map[string]string {
	return map[string]string{
		"X-App": "v2",
	}
}
`,
			theirs: `package p

func Headers() map[string]string {
	return map[string]string{
		"X-App": "v3",
	}
}
`,
		},
		{
			name:     "go_concurrent_same_key_addition_conflict",
			filePath: "a.go",
			base: `package p

func Headers() map[string]string {
	return map[string]string{
		"X-App": "v1",
	}
}
`,
			ours: `package p

func Headers() map[string]string {
	return map[string]string{
		"X-App":    "v1",
		"X-Region": "us-east-1",
	}
}
`,
			theirs: `package p

func Headers() map[string]string {
	return map[string]string{
		"X-App":    "v1",
		"X-Region": "eu-west-1",
	}
}
`,
		},
		{
			name:     "ts_same_key_ident_vs_string_conflict",
			filePath: "opts.ts",
			base: `export function opts() {
  return {
    timeoutMs: 5000,
  };
}
`,
			ours: `export function opts() {
  return {
    timeoutMs: 5000,
    retries: 3,
  };
}
`,
			theirs: `export function opts() {
  return {
    timeoutMs: 5000,
    "retries": 5,
  };
}
`,
		},
		{
			name:     "py_same_key_quote_style_conflict",
			filePath: "cfg.py",
			base: `def cfg():
    return {
        "timeout": 30,
    }
`,
			ours: `def cfg():
    return {
        "timeout": 30,
        "mode": "fast",
    }
`,
			theirs: `def cfg():
    return {
        "timeout": 30,
        'mode': "safe",
    }
`,
		},
		{
			name:     "py_true_vs_one_key_collision",
			filePath: "cfg.py",
			base: `def cfg():
    return {
        "a": 1,
    }
`,
			ours: `def cfg():
    return {
        "a": 1,
        1: "int",
    }
`,
			theirs: `def cfg():
    return {
        "a": 1,
        True: "bool",
    }
`,
		},

		// ---------- Delete-vs-modify clashes ----------
		{
			name:     "go_delete_vs_modify",
			filePath: "a.go",
			base: `package p

func Headers() map[string]string {
	return map[string]string{
		"Content-Type": "application/json",
		"X-App":        "v1",
	}
}
`,
			ours: `package p

func Headers() map[string]string {
	return map[string]string{
		"Content-Type": "application/json",
	}
}
`,
			theirs: `package p

func Headers() map[string]string {
	return map[string]string{
		"Content-Type": "application/json",
		"X-App":        "v2",
	}
}
`,
		},
		{
			name:     "ts_delete_vs_modify",
			filePath: "opts.ts",
			base: `export function opts() {
  return {
    timeoutMs: 5000,
    retries: 2,
  };
}
`,
			ours: `export function opts() {
  return {
    timeoutMs: 5000,
  };
}
`,
			theirs: `export function opts() {
  return {
    timeoutMs: 5000,
    retries: 5,
  };
}
`,
		},
		{
			name:     "py_delete_vs_modify",
			filePath: "cfg.py",
			base: `def cfg():
    return {
        "timeout": 30,
        "retries": 3,
    }
`,
			ours: `def cfg():
    return {
        "timeout": 30,
    }
`,
			theirs: `def cfg():
    return {
        "timeout": 30,
        "retries": 10,
    }
`,
		},

		// ---------- Spread / unpack operators ----------
		{
			name:     "ts_spread_operator",
			filePath: "opts.ts",
			base: `export function opts(extra: Record<string, unknown>) {
  return {
    timeoutMs: 5000,
    ...extra,
  };
}
`,
			ours: `export function opts(extra: Record<string, unknown>) {
  return {
    timeoutMs: 5000,
    ...extra,
    keepAlive: true,
  };
}
`,
			theirs: `export function opts(extra: Record<string, unknown>) {
  return {
    timeoutMs: 5000,
    ...extra,
    retries: 2,
  };
}
`,
		},
		{
			name:     "py_double_star_unpack",
			filePath: "cfg.py",
			base: `def cfg(extra: dict) -> dict:
    return {
        "timeout": 30,
        **extra,
    }
`,
			ours: `def cfg(extra: dict) -> dict:
    return {
        "timeout": 30,
        **extra,
        "pool": 8,
    }
`,
			theirs: `def cfg(extra: dict) -> dict:
    return {
        "timeout": 30,
        **extra,
        "retries": 3,
    }
`,
		},

		// ---------- Computed / dynamic keys ----------
		{
			name:     "go_dynamic_key_call",
			filePath: "a.go",
			base: `package p

func Headers() map[string]string {
	return map[string]string{
		"Content-Type": "application/json",
	}
}
`,
			ours: `package p

func Headers() map[string]string {
	return map[string]string{
		"Content-Type": "application/json",
		getKey():       "val",
	}
}
`,
			theirs: `package p

func Headers() map[string]string {
	return map[string]string{
		"Content-Type": "application/json",
		"X-Trace":      "1",
	}
}
`,
		},
		{
			name:     "ts_computed_key",
			filePath: "opts.ts",
			base: `export function opts(k: string) {
  return {
    timeoutMs: 5000,
  };
}
`,
			ours: `export function opts(k: string) {
  return {
    timeoutMs: 5000,
    [k]: true,
  };
}
`,
			theirs: `export function opts(k: string) {
  return {
    timeoutMs: 5000,
    retries: 2,
  };
}
`,
		},
		{
			name:     "py_dynamic_var_key",
			filePath: "cfg.py",
			base: `def cfg(k: str) -> dict:
    return {
        "timeout": 30,
    }
`,
			ours: `def cfg(k: str) -> dict:
    return {
        "timeout": 30,
        k: 1,
    }
`,
			theirs: `def cfg(k: str) -> dict:
    return {
        "timeout": 30,
        "retries": 3,
    }
`,
		},
		{
			name:     "py_fstring_key",
			filePath: "cfg.py",
			base: `def cfg(p: str) -> dict:
    return {
        "timeout": 30,
    }
`,
			ours: `def cfg(p: str) -> dict:
    return {
        "timeout": 30,
        f"{p}_key": 1,
    }
`,
			theirs: `def cfg(p: str) -> dict:
    return {
        "timeout": 30,
        "retries": 3,
    }
`,
		},

		// ---------- Unkeyed slices/arrays, sets, comprehensions, getters ----------
		{
			name:     "go_slice_literal_rejected",
			filePath: "a.go",
			base: `package p

func Items() []string {
	return []string{
		"a",
		"b",
	}
}
`,
			ours: `package p

func Items() []string {
	return []string{
		"a",
		"b",
		"c",
	}
}
`,
			theirs: `package p

func Items() []string {
	return []string{
		"a",
		"b",
		"d",
	}
}
`,
		},
		{
			name:     "go_unkeyed_struct_rejected",
			filePath: "a.go",
			base: `package p

func Pair() Point {
	return Point{1, 2}
}
`,
			ours: `package p

func Pair() Point {
	return Point{1, 3}
}
`,
			theirs: `package p

func Pair() Point {
	return Point{2, 2}
}
`,
		},
		{
			name:     "ts_getter_property_rejected",
			filePath: "opts.ts",
			base: `export function opts() {
  return {
    timeoutMs: 5000,
    get label() { return "a"; },
  };
}
`,
			ours: `export function opts() {
  return {
    timeoutMs: 5000,
    get label() { return "a"; },
    keepAlive: true,
  };
}
`,
			theirs: `export function opts() {
  return {
    timeoutMs: 5000,
    get label() { return "a"; },
    retries: 2,
  };
}
`,
		},
		{
			name:     "py_set_literal_rejected",
			filePath: "cfg.py",
			base: `def flags():
    return {
        "a",
        "b",
    }
`,
			ours: `def flags():
    return {
        "a",
        "b",
        "c",
    }
`,
			theirs: `def flags():
    return {
        "a",
        "b",
        "d",
    }
`,
		},
		{
			name:     "py_dict_comprehension_rejected",
			filePath: "cfg.py",
			base: `def build(xs):
    return {x: x for x in xs}
`,
			ours: `def build(xs):
    return {x: x + 1 for x in xs}
`,
			theirs: `def build(xs):
    return {x: x * 2 for x in xs}
`,
		},

		// ---------- Concurrent non-literal statement edits in same function ----------
		{
			name:     "go_non_literal_stmt_edit_with_literal",
			filePath: "a.go",
			base: `package p

func Headers() map[string]string {
	v := "default"
	return map[string]string{
		"X-App": v,
	}
}
`,
			ours: `package p

func Headers() map[string]string {
	v := "ours"
	return map[string]string{
		"X-App":    v,
		"X-Region": "us-west-2",
	}
}
`,
			theirs: `package p

func Headers() map[string]string {
	v := "default"
	return map[string]string{
		"X-App":   v,
		"X-Trace": "1",
	}
}
`,
		},
		{
			name:     "ts_non_literal_stmt_edit_with_literal",
			filePath: "opts.ts",
			base: `export function opts() {
  const baseTimeout = 5000;
  return {
    timeoutMs: baseTimeout,
  };
}
`,
			ours: `export function opts() {
  const baseTimeout = 8000;
  return {
    timeoutMs: baseTimeout,
    keepAlive: true,
  };
}
`,
			theirs: `export function opts() {
  const baseTimeout = 5000;
  return {
    timeoutMs: baseTimeout,
    retries: 2,
  };
}
`,
		},
		{
			name:     "py_non_literal_stmt_edit_with_literal",
			filePath: "cfg.py",
			base: `def build_defaults() -> dict:
    base_timeout = 30
    return {
        "timeout": base_timeout,
    }
`,
			ours: `def build_defaults() -> dict:
    base_timeout = 60
    return {
        "timeout": base_timeout,
        "pool_size": 16,
    }
`,
			theirs: `def build_defaults() -> dict:
    base_timeout = 30
    return {
        "timeout": base_timeout,
        "keepalive": True,
    }
`,
		},

		// ---------- Inner comments & duplicate keys ----------
		{
			name:     "go_inner_comment_rejected",
			filePath: "a.go",
			base: `package p

func Headers() map[string]string {
	return map[string]string{
		// important header
		"Content-Type": "application/json",
	}
}
`,
			ours: `package p

func Headers() map[string]string {
	return map[string]string{
		// important header
		"Content-Type": "application/json",
		"X-Region":     "us-west-2",
	}
}
`,
			theirs: `package p

func Headers() map[string]string {
	return map[string]string{
		// important header
		"Content-Type": "application/json",
		"X-Trace":      "1",
	}
}
`,
		},
		{
			name:     "ts_inner_comment_rejected",
			filePath: "opts.ts",
			base: `export function opts() {
  return {
    // keep low
    timeoutMs: 5000,
  };
}
`,
			ours: `export function opts() {
  return {
    // keep low
    timeoutMs: 5000,
    keepAlive: true,
  };
}
`,
			theirs: `export function opts() {
  return {
    // keep low
    timeoutMs: 5000,
    retries: 2,
  };
}
`,
		},
		{
			name:     "py_inner_comment_rejected",
			filePath: "cfg.py",
			base: `def cfg():
    return {
        # default timeout
        "timeout": 30,
    }
`,
			ours: `def cfg():
    return {
        # default timeout
        "timeout": 30,
        "pool": 8,
    }
`,
			theirs: `def cfg():
    return {
        # default timeout
        "timeout": 30,
        "retries": 3,
    }
`,
		},

		// ---------- Duplicate keys, key reordering, and multi-literal edits ----------
		{
			name:     "go_duplicate_key_in_literal_rejected",
			filePath: "a.go",
			base: `package p

func Headers() map[string]string {
	return map[string]string{
		"a": "1",
		"a": "2",
	}
}
`,
			ours: `package p

func Headers() map[string]string {
	return map[string]string{
		"a": "1",
		"a": "2",
		"b": "3",
	}
}
`,
			theirs: `package p

func Headers() map[string]string {
	return map[string]string{
		"a": "1",
		"a": "2",
		"c": "4",
	}
}
`,
		},
		{
			name:     "ts_duplicate_key_in_literal_rejected",
			filePath: "opts.ts",
			base: `export function opts() {
  return {
    a: 1,
    "a": 2,
  };
}
`,
			ours: `export function opts() {
  return {
    a: 1,
    "a": 2,
    b: 3,
  };
}
`,
			theirs: `export function opts() {
  return {
    a: 1,
    "a": 2,
    c: 4,
  };
}
`,
		},
		{
			name:     "py_reordered_base_keys_rejected",
			filePath: "cfg.py",
			base: `def cfg():
    return {
        "a": 1,
        "b": 2,
    }
`,
			ours: `def cfg():
    return {
        "b": 2,
        "a": 1,
        "c": 3,
    }
`,
			theirs: `def cfg():
    return {
        "a": 1,
        "b": 2,
        "d": 4,
    }
`,
		},
		{
			name:     "go_two_different_literals_edited_in_same_func_rejected",
			filePath: "a.go",
			base: `package p

func Pair() (map[string]int, map[string]int) {
	a := map[string]int{"x": 1}
	b := map[string]int{"y": 2}
	return a, b
}
`,
			ours: `package p

func Pair() (map[string]int, map[string]int) {
	a := map[string]int{"x": 1, "x2": 10}
	b := map[string]int{"y": 2}
	return a, b
}
`,
			theirs: `package p

func Pair() (map[string]int, map[string]int) {
	a := map[string]int{"x": 1}
	b := map[string]int{"y": 2, "y2": 20}
	return a, b
}
`,
		},
		{
			name:     "ts_non_func_top_level_const_object_not_matched",
			filePath: "opts.ts",
			base: `export const OPTIONS = {
  timeoutMs: 5000,
  retries: 2,
};
`,
			ours: `export const OPTIONS = {
  timeoutMs: 5000,
  retries: 2,
  keepAlive: true,
};
`,
			theirs: `export const OPTIONS = {
  timeoutMs: 5000,
  retries: 2,
  compression: "gzip",
};
`,
		},
		{
			name:     "go_int_hex_key_collision",
			filePath: "a.go",
			base: `package p

func Codes() map[int]string {
	return map[int]string{
		1: "one",
	}
}
`,
			ours: `package p

func Codes() map[int]string {
	return map[int]string{
		1:  "one",
		16: "dec",
	}
}
`,
			theirs: `package p

func Codes() map[int]string {
	return map[int]string{
		1:    "one",
		0x10: "hex",
	}
}
`,
		},
		{
			name:     "go_int_underscore_key_collision",
			filePath: "a.go",
			base: `package p

func Limits() map[int]string {
	return map[int]string{
		1: "one",
	}
}
`,
			ours: `package p

func Limits() map[int]string {
	return map[int]string{
		1:    "one",
		1000: "plain",
	}
}
`,
			theirs: `package p

func Limits() map[int]string {
	return map[int]string{
		1:     "one",
		1_000: "grouped",
	}
}
`,
		},
		{
			name:     "go_rune_escape_key_collision",
			filePath: "a.go",
			base: `package p

func Chars() map[rune]string {
	return map[rune]string{
		'b': "bee",
	}
}
`,
			ours: `package p

func Chars() map[rune]string {
	return map[rune]string{
		'b': "bee",
		'a': "char",
	}
}
`,
			theirs: `package p

func Chars() map[rune]string {
	return map[rune]string{
		'b':    "bee",
		'\x61': "hex",
	}
}
`,
		},
		{
			name:     "go_float_map_key_rejected",
			filePath: "a.go",
			base: `package p

func Weights() map[float64]string {
	return map[float64]string{
		0.5: "half",
	}
}
`,
			ours: `package p

func Weights() map[float64]string {
	return map[float64]string{
		0.5: "half",
		1.0: "one",
	}
}
`,
			theirs: `package p

func Weights() map[float64]string {
	return map[float64]string{
		0.5:  "half",
		1.00: "one-again",
	}
}
`,
		},
		{
			name:     "ts_typed_destructuring_param_rejected",
			filePath: "handler.ts",
			base: `export function makeHandler() {
  return ({ a }: Props) => a;
}
`,
			ours: `export function makeHandler() {
  return ({ a, b }: Props) => a;
}
`,
			theirs: `export function makeHandler() {
  return ({ a, c }: Props) => a;
}
`,
		},

		// ---------- Exact corpus same-func-body hazards MUST still conflict ----------
		{
			name:     "haz_go_same_func_body",
			filePath: "pkg/calc/rate.go",
			base: `package calc

func Scale(x int) int {
	return x * 2
}
`,
			ours: `package calc

func Scale(x int) int {
	return x * 3
}
`,
			theirs: `package calc

func Scale(x int) int {
	return x * 5
}
`,
		},
		{
			name:     "haz_ts_same_method_body",
			filePath: "src/calc/pricing.ts",
			base: `export class Pricing {
  withTax(amount: number): number {
    return amount * 1.05;
  }
}
`,
			ours: `export class Pricing {
  withTax(amount: number): number {
    return amount * 1.08;
  }
}
`,
			theirs: `export class Pricing {
  withTax(amount: number): number {
    return amount * 1.10;
  }
}
`,
		},
		{
			name:     "haz_py_same_func_body",
			filePath: "app/quota.py",
			base: `def max_requests(tier: str) -> int:
    return 100 if tier == "free" else 1000
`,
			ours: `def max_requests(tier: str) -> int:
    return 250 if tier == "free" else 2000
`,
			theirs: `def max_requests(tier: str) -> int:
    return 50 if tier == "free" else 5000
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			merged, ok := TryAutoMerge(tc.filePath, []byte(tc.base), []byte(tc.ours), []byte(tc.theirs))
			if ok {
				t.Fatalf("expected fail-safe conflict for %s, but got clean merge:\n%s", tc.name, string(merged))
			}
		})
	}
}

func TestLiteralMerge_ConcurrentImportsAndLiteral(t *testing.T) {
	base := `package routes

import (
	"fmt"
)

func DefaultHeaders() map[string]string {
	return map[string]string{
		"X-App": fmt.Sprintf("v%d", 1),
	}
}
`
	ours := `package routes

import (
	"fmt"
	"os"
)

func DefaultHeaders() map[string]string {
	return map[string]string{
		"X-App":    fmt.Sprintf("v%d", 1),
		"X-Region": os.Getenv("REGION"),
	}
}
`
	theirs := `package routes

import (
	"fmt"
	"time"
)

func DefaultHeaders() map[string]string {
	return map[string]string{
		"X-App":   fmt.Sprintf("v%d", 1),
		"X-Clock": time.RFC3339,
	}
}
`
	merged, ok := TryAutoMerge("pkg/routes/headers.go", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatalf("expected clean Go merge with concurrent imports + map literal")
	}
	got := string(merged)
	for _, want := range []string{`"os"`, `"time"`, `"X-Region":`, `"X-Clock":`} {
		if !strings.Contains(got, want) {
			t.Errorf("merged Go output missing %q:\n%s", want, got)
		}
	}
}

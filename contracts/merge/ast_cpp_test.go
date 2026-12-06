package merge

import (
	"strings"
	"testing"

	"gitslice.io/gitslice/core/diffutil"
)

func TestTryAutoMergeCppIncludesAndPragmaOnce(t *testing.T) {
	base := `#pragma once

#include <string>
#include <vector>

#define MAX_ITEMS 64

int count_items(const std::vector<std::string>& items);
int total_size(const std::vector<std::string>& items);
`
	ours := `#pragma once

#include <map>
#include <string>
#include <vector>

#define MAX_ITEMS 64

int count_items(const std::vector<std::string>& items);
int total_size(const std::vector<std::string>& items); // updated
`
	theirs := `#pragma once

#include <set>
#include <string>
#include <vector>

#define MAX_ITEMS 128

int count_items(const std::vector<std::string>& items);
int total_size(const std::vector<std::string>& items);
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge to conflict on #include lines")
	}

	got, ok := TryAutoMerge("include/items.hpp", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected C++ Stage 1 merge to cleanly merge #includes and non-overlapping body with #pragma once and #define")
	}
	out := string(got)
	for _, want := range []string{
		"#pragma once",
		"#include <map>",
		"#include <set>",
		"#include <string>",
		"#include <vector>",
		"#define MAX_ITEMS 128",
		"// updated",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged C++ missing %q:\n%s", want, out)
		}
	}

	// Idempotence check.
	if again, ok := TryAutoMerge("include/items.hpp", []byte(base), got, []byte(theirs)); !ok || string(again) != out {
		t.Fatalf("expected idempotent C++ Stage 1 merge, ok=%v:\n%s", ok, string(again))
	}
}

func TestTryAutoMergeCppOuterIncludeGuardAndTopLevelDecls(t *testing.T) {
	base := `// Math helpers header.
#ifndef ACME_MATH_H
#define ACME_MATH_H

#include <stdint.h>

typedef int64_t i64;

struct Vec2 {
    int x;
    int y;
};

int add(int a, int b);

#endif // ACME_MATH_H
`
	ours := `// Math helpers header.
#ifndef ACME_MATH_H
#define ACME_MATH_H

#include <stdbool.h>
#include <stdint.h>

typedef int64_t i64;

struct Vec2 {
    int x;
    int y;
};

int add(int a, int b);

typedef void (*MathCallback)(int result);

int sub(int a, int b);

#endif // ACME_MATH_H
`
	theirs := `// Math helpers header.
#ifndef ACME_MATH_H
#define ACME_MATH_H

#include <stddef.h>
#include <stdint.h>

typedef int64_t i64;

struct Vec2 {
    int x;
    int y;
};

int add(int a, int b);

struct Vec3 {
    int x;
    int y;
    int z;
};

int mul(int a, int b);

#endif // ACME_MATH_H
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge to conflict inside outer header guard")
	}

	got, ok := TryAutoMerge("include/math.h", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected C/C++ merge to cleanly merge inside outer #ifndef/#define/#endif include guard")
	}
	out := string(got)
	for _, want := range []string{
		"#ifndef ACME_MATH_H",
		"#define ACME_MATH_H",
		"#include <stdbool.h>",
		"#include <stddef.h>",
		"#include <stdint.h>",
		"typedef void (*MathCallback)(int result);",
		"struct Vec3",
		"int sub(int a, int b);",
		"int mul(int a, int b);",
		"#endif // ACME_MATH_H",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged C header missing %q:\n%s", want, out)
		}
	}

	// Idempotence check.
	if again, ok := TryAutoMerge("include/math.h", []byte(base), []byte(ours), got); !ok || string(again) != out {
		t.Fatalf("expected idempotent C header merge, ok=%v:\n%s", ok, string(again))
	}
}

func TestTryAutoMergeCppNamespaceOverloadsAndRawStrings(t *testing.T) {
	base := `#include <string>

namespace calc {

using Number = double;

int compute(int x) {
    return x + 1;
}

}
`
	ours := `#include <string>
#include <vector>

namespace calc {

using Number = double;

int compute(int x) {
    return x + 1;
}

// Overloaded compute for double with raw string and C++14 digit separator.
double compute(double x) {
    int big = 1'000'000;
    const char* raw = R"delim( int fake() { )delim";
    (void)raw;
    return x + big;
}

}
`
	theirs := `#include <cmath>
#include <string>

namespace calc {

using Number = double;

int compute(int x) {
    return x + 1;
}

enum class Mode { Fast, Exact };

std::string format_num(int x) {
    return std::to_string(x);
}

}
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge to conflict inside namespace")
	}

	got, ok := TryAutoMerge("src/calc.cpp", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected C++ merge to cleanly merge overloaded functions and enum inside namespace")
	}
	out := string(got)
	for _, want := range []string{
		"#include <cmath>",
		"#include <string>",
		"#include <vector>",
		"double compute(double x)",
		`R"delim( int fake() { )delim"`,
		"1'000'000",
		"enum class Mode { Fast, Exact };",
		"std::string format_num(int x)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged C++ missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergeCppIfNotDefinedGuardAndUnnamedParamPrototypes(t *testing.T) {
	base := `#if !defined(FOO_API_H)
#define FOO_API_H

struct Foo;
struct Bar;

void handle(struct Foo);

#endif
`
	ours := `#if !defined(FOO_API_H)
#define FOO_API_H

struct Foo;
struct Bar;

void handle(struct Foo);
void handle(struct Bar);

#endif
`
	theirs := `#if !defined(FOO_API_H)
#define FOO_API_H

struct Foo;
struct Bar;

void handle(struct Foo);
void inspect(const Foo);

#endif
`
	got, ok := TryAutoMerge("api.hpp", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected merge inside #if !defined guard with unnamed struct/const param prototypes to succeed")
	}
	out := string(got)
	for _, want := range []string{
		"#if !defined(FOO_API_H)",
		"void handle(struct Foo);",
		"void handle(struct Bar);",
		"void inspect(const Foo);",
		"#endif",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged header missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergeCppFailSafeCases(t *testing.T) {
	t.Run("ifdef inside modified include block fails safe", func(t *testing.T) {
		base := `#include <stdio.h>
#ifdef _WIN32
#include <windows.h>
#endif
#include <stdlib.h>

int main(void) { return 0; }
`
		ours := `#include <stdio.h>
#include <string.h>
#ifdef _WIN32
#include <windows.h>
#endif
#include <stdlib.h>

int main(void) { return 0; }
`
		theirs := `#include <stdio.h>
#ifdef _WIN32
#include <windows.h>
#include <winsock2.h>
#endif
#include <stdlib.h>

int main(void) { return 0; }
`
		if got, ok := TryAutoMerge("win.c", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe when #ifdef is inside modified include block, got:\n%s", string(got))
		}
	})

	t.Run("define before includes fails safe when include region modified on both sides", func(t *testing.T) {
		base := `#define _GNU_SOURCE
#include <stdio.h>

int main(void) { return 0; }
`
		ours := `#define _GNU_SOURCE
#include <stdio.h>
#include <stdlib.h>

int main(void) { return 0; }
`
		theirs := `#define _GNU_SOURCE
#include <stdio.h>
#include <string.h>

int main(void) { return 0; }
`
		if got, ok := TryAutoMerge("gnu.c", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe when #define precedes modified includes, got:\n%s", string(got))
		}
	})

	t.Run("pragma inside modified include block fails safe", func(t *testing.T) {
		base := `#include <stdio.h>
#pragma pack(push, 1)
#include "wire.h"

int main(void) { return 0; }
`
		ours := `#include <stdio.h>
#include <stdint.h>
#pragma pack(push, 1)
#include "wire.h"

int main(void) { return 0; }
`
		theirs := `#include <stdio.h>
#pragma pack(push, 1)
#include "wire.h"
#include "extra.h"

int main(void) { return 0; }
`
		if got, ok := TryAutoMerge("pack.c", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe when #pragma is inside modified include block, got:\n%s", string(got))
		}
	})

	t.Run("preprocessor conditional inside stage 2 decl body fails safe", func(t *testing.T) {
		base := `int a(void) { return 1; }
#ifdef EXTRA
int extra(void) { return 2; }
#endif
`
		ours := base + "\nint b(void) { return 3; }\n"
		theirs := base + "\nint c(void) { return 4; }\n"
		if got, ok := TryAutoMerge("cond.c", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on preprocessor conditional in stage 2 decls, got:\n%s", string(got))
		}
	})

	t.Run("same function signature modified differently fails safe (including param rename)", func(t *testing.T) {
		base := "int add(int a, int b) {\n    return a + b;\n}\n"
		ours := "int add(int x, int y) {\n    return x + y + 1;\n}\n"
		theirs := "int add(int a, int b) {\n    return a * b;\n}\n"
		if got, ok := TryAutoMerge("add.cc", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on same function signature conflict, got:\n%s", string(got))
		}
	})

	t.Run("void vs empty parameter list same signature conflicts", func(t *testing.T) {
		base := "int init(void) { return 0; }\n"
		ours := "int init(void) { return 0; }\n\nint ping(void) { return 1; }\n"
		theirs := "int init(void) { return 0; }\n\nint ping() { return 2; }\n"
		if got, ok := TryAutoMerge("void.c", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on ping(void) vs ping() collision, got:\n%s", string(got))
		}
	})

	t.Run("unbalanced syntax and unclosed raw string fail safe", func(t *testing.T) {
		base := "int a() { return 1; }\n"
		theirs := "int a() { return 1; }\n\nint b() { return 2; }\n"

		cases := []struct {
			name string
			ours string
		}{
			{"unclosed brace", "int a() { return 1;\n"},
			{"unclosed raw string", "const char* s = R\"tag(abc)other\";\nint a() { return 1; }\n"},
			{"unclosed block comment", "/* unclosed\nint a() { return 1; }\n"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got, ok := TryAutoMerge("broken.cpp", []byte(base), []byte(tc.ours), []byte(theirs)); ok {
					t.Fatalf("expected fail-safe on %s, got:\n%s", tc.name, string(got))
				}
			})
		}
	})

	t.Run("delete vs modify same function fails safe", func(t *testing.T) {
		base := "int keep(void) { return 0; }\n\nint old(void) { return 1; }\n"
		ours := "int keep(void) { return 0; }\n"
		theirs := "int keep(void) { return 0; }\n\nint old(void) { return 2; }\n"
		if got, ok := TryAutoMerge("delmod.c", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on delete vs modify, got:\n%s", string(got))
		}
	})
}

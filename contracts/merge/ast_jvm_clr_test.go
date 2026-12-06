package merge

import (
	"strings"
	"testing"

	"gitslice.io/gitslice/core/diffutil"
)

func TestTryAutoMergeJavaConcurrentImportsAndClassMembers(t *testing.T) {
	base := `package com.acme.app;

import java.util.List;
import static java.util.Objects.requireNonNull;

/**
 * Handles user operations.
 */
public class UserService {
    private final String tenant;

    public UserService(String tenant) {
        this.tenant = requireNonNull(tenant);
    }

    public String find(int id) {
        return tenant + ":" + id;
    }
}
`
	ours := `package com.acme.app;

import java.util.List;
import java.util.Map;
import static java.util.Objects.requireNonNull;

/**
 * Handles user operations.
 */
public class UserService {
    private final String tenant;
    private int retries = 3;

    public UserService(String tenant) {
        this.tenant = requireNonNull(tenant);
    }

    public String find(int id) {
        return tenant + ":" + id;
    }

    /** Overloaded lookup by email with Java text block. */
    @SuppressWarnings("unused")
    public String find(String email) {
        String sql = """
                SELECT * FROM users { not a block }
                WHERE email = ?
                """;
        return sql + email + '{';
    }
}
`
	theirs := `package com.acme.app;

import java.util.List;
import java.util.Set;
import static java.util.Collections.emptyList;
import static java.util.Objects.requireNonNull;

/**
 * Handles user operations.
 */
public class UserService {
    private final String tenant;

    public UserService(String tenant) {
        this.tenant = requireNonNull(tenant);
    }

    public UserService() {
        this("default");
    }

    public String find(int id) {
        return tenant + ":" + id;
    }

    public List<String> listAll() {
        return emptyList();
    }

    public static class Stats {
        public int count;
    }
}
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge to conflict on Java imports and class EOF members")
	}

	got, ok := TryAutoMerge("src/main/java/com/acme/app/UserService.java", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected Java AST merge to merge concurrent imports and distinct class members")
	}
	out := string(got)
	for _, want := range []string{
		"package com.acme.app;",
		"import java.util.List;",
		"import java.util.Map;",
		"import java.util.Set;",
		"import static java.util.Collections.emptyList;",
		"import static java.util.Objects.requireNonNull;",
		"private int retries = 3;",
		"public UserService()",
		"public String find(int id)",
		"public String find(String email)",
		"public List<String> listAll()",
		"public static class Stats",
		"SELECT * FROM users { not a block }",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged Java missing %q:\n%s", want, out)
		}
	}

	// Idempotence check.
	if again, ok := TryAutoMerge("UserService.java", []byte(base), got, []byte(theirs)); !ok || string(again) != out {
		t.Fatalf("expected idempotent Java merge, ok=%v:\n%s", ok, string(again))
	}
}

func TestTryAutoMergeJavaEnumAndDistinctTopLevelTypes(t *testing.T) {
	base := `package com.acme;

public enum Status {
    OK,
    ERROR;

    public boolean isOk() {
        return this == OK;
    }
}
`
	ours := `package com.acme;

public enum Status {
    OK,
    ERROR;

    public boolean isOk() {
        return this == OK;
    }

    public boolean isError() {
        return this == ERROR;
    }
}

record Alpha(int a) {}
`
	theirs := `package com.acme;

public enum Status {
    OK,
    ERROR;

    public boolean isOk() {
        return this == OK;
    }

    public String label() {
        return name().toLowerCase();
    }
}

interface Beta {
    void run();
}
`
	got, ok := TryAutoMerge("Status.java", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected Java AST merge to merge enum methods and distinct top-level types")
	}
	out := string(got)
	for _, want := range []string{
		"public boolean isError()",
		"public String label()",
		"record Alpha(int a)",
		"interface Beta",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged Java missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergeJavaFailSafeCases(t *testing.T) {
	t.Run("same method body modified differently (even with renamed param)", func(t *testing.T) {
		base := "package p;\nclass A {\n    int calc(int x) {\n        return x + 1;\n    }\n}\n"
		ours := "package p;\nclass A {\n    int calc(int value) {\n        return value + 2;\n    }\n}\n"
		theirs := "package p;\nclass A {\n    int calc(int x) {\n        return x * 3;\n    }\n}\n"
		if got, ok := TryAutoMerge("A.java", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on same method signature edit, got:\n%s", string(got))
		}
	})

	t.Run("static initializer block conflict fails safe", func(t *testing.T) {
		base := "package p;\nclass A {\n    static {\n        System.out.println(\"init\");\n    }\n}\n"
		ours := "package p;\nclass A {\n    static {\n        System.out.println(\"ours\");\n    }\n}\n"
		theirs := "package p;\nclass A {\n    static {\n        System.out.println(\"theirs\");\n    }\n}\n"
		if got, ok := TryAutoMerge("Init.java", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on static initializer conflict, got:\n%s", string(got))
		}
	})

	t.Run("multiple static initializer blocks fail safe", func(t *testing.T) {
		base := "package p;\nclass A {\n    static { int a = 1; }\n    static { int b = 2; }\n}\n"
		ours := "package p;\nclass A {\n    static { int a = 1; }\n    static { int b = 2; }\n    void f() {}\n}\n"
		theirs := "package p;\nclass A {\n    static { int a = 1; }\n    static { int b = 2; }\n    void g() {}\n}\n"
		if got, ok := TryAutoMerge("MultiInit.java", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on ambiguous multiple static initializers, got:\n%s", string(got))
		}
	})

	t.Run("import simple-name collision fails safe", func(t *testing.T) {
		base := "package p;\nimport java.util.List;\nclass A {}\n"
		ours := "package p;\nimport java.util.List;\nimport java.util.Date;\nclass A {}\n"
		theirs := "package p;\nimport java.util.List;\nimport java.sql.Date;\nclass A {}\n"
		if got, ok := TryAutoMerge("Date.java", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on simple-name import collision, got:\n%s", string(got))
		}
	})

	t.Run("wildcard import conflict fails safe", func(t *testing.T) {
		base := "package p;\nclass A {}\n"
		ours := "package p;\nimport java.util.*;\nclass A {}\n"
		theirs := "package p;\nimport java.util.List;\nclass A {}\n"
		if got, ok := TryAutoMerge("Wild.java", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on wildcard vs explicit import conflict, got:\n%s", string(got))
		}
	})

	t.Run("both sides modify enum constants fails safe", func(t *testing.T) {
		base := "package p;\nenum E { A, B; }\n"
		ours := "package p;\nenum E { A, B, C; }\n"
		theirs := "package p;\nenum E { A, B, D; }\n"
		if got, ok := TryAutoMerge("E.java", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on concurrent enum constant edit, got:\n%s", string(got))
		}
	})

	t.Run("generic erasure and varargs collisions fail safe", func(t *testing.T) {
		base := "package p;\nimport java.util.List;\nclass A {\n    void keep() {}\n}\n"
		ours := "package p;\nimport java.util.List;\nclass A {\n    void keep() {}\n    void run(List<String> xs) {}\n}\n"
		theirs := "package p;\nimport java.util.List;\nclass A {\n    void keep() {}\n    void run(List<Integer> ys) {}\n}\n"
		if got, ok := TryAutoMerge("Erase.java", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on JVM generic erasure collision, got:\n%s", string(got))
		}

		oursV := "package p;\nclass A {\n    void keep() {}\n    void log(String... args) {}\n}\n"
		theirsV := "package p;\nclass A {\n    void keep() {}\n    void log(String[] args) {}\n}\n"
		if got, ok := TryAutoMerge("Varargs.java", []byte("package p;\nclass A {\n    void keep() {}\n}\n"), []byte(oursV), []byte(theirsV)); ok {
			t.Fatalf("expected fail-safe on varargs vs array collision, got:\n%s", string(got))
		}
	})

	t.Run("syntax error fails safe", func(t *testing.T) {
		base := "package p;\nclass A { void a() {} }\n"
		ours := "package p;\nclass A { void a() { }\n" // missing class closing brace
		theirs := "package p;\nclass A { void a() {} void b() {} }\n"
		if got, ok := TryAutoMerge("Broken.java", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on unbalanced braces, got:\n%s", string(got))
		}
	})
}

func TestTryAutoMergeCSharpUsingsNamespaceAndClassMembers(t *testing.T) {
	base := `#nullable enable

using System;
using System.Collections.Generic;

namespace Acme.Billing
{
    public class InvoiceService
    {
        private readonly string _currency;

        public InvoiceService(string currency)
        {
            _currency = currency;
        }

        public string Format(int cents)
        {
            return $"{cents} {_currency}";
        }
    }
}
`
	ours := `#nullable enable

global using System.Threading.Tasks;
using System;
using System.Collections.Generic;
using System.Linq;

namespace Acme.Billing
{
    public class InvoiceService
    {
        private readonly string _currency;
        public string Currency => _currency;

        public InvoiceService(string currency)
        {
            _currency = currency;
        }

        public string Format(int cents)
        {
            return $"{cents} {_currency}";
        }

        /// <summary>Formats with verbatim and raw strings.</summary>
        public string Format(decimal amount)
        {
            var path = @"C:\data\""quotes""\{notBrace}";
            var raw = """
                { "currency": "USD" }
                """;
            return $"{amount} {path} {raw}";
        }
    }
}
`
	theirs := `#nullable enable

using System;
using System.Collections.Generic;
using static System.Math;

namespace Acme.Billing
{
    public class InvoiceService
    {
        private readonly string _currency;

        public InvoiceService(string currency)
        {
            _currency = currency;
        }

        public string Format(int cents)
        {
            return $"{cents} {_currency}";
        }

        public int MaxCents { get; set; } = 10000;

        public int Clamp(int value)
        {
            return Max(0, value);
        }
    }

    public record InvoiceId(string Value);
}
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge to conflict on C# usings and class members")
	}

	got, ok := TryAutoMerge("src/InvoiceService.cs", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected C# AST merge to merge usings, namespace types, and distinct class members")
	}
	out := string(got)
	for _, want := range []string{
		"#nullable enable",
		"global using System.Threading.Tasks;",
		"using System;",
		"using System.Collections.Generic;",
		"using System.Linq;",
		"using static System.Math;",
		"public string Currency => _currency;",
		"public int MaxCents { get; set; } = 10000;",
		"public string Format(int cents)",
		"public string Format(decimal amount)",
		"public int Clamp(int value)",
		"public record InvoiceId(string Value);",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged C# missing %q:\n%s", want, out)
		}
	}

	// Verify Stage 2 class-member merge directly when both sides add adjacent
	// members inside the same class (guaranteed line-level conflict inside body).
	bodyBase := `namespace Acme.Billing
{
    public class Calculator
    {
        public int Add(int a, int b) => a + b;
    }
}
`
	bodyOurs := `namespace Acme.Billing
{
    public class Calculator
    {
        public int Add(int a, int b) => a + b;
        public int Sub(int a, int b) => a - b;
    }
}
`
	bodyTheirs := `namespace Acme.Billing
{
    public class Calculator
    {
        public int Add(int a, int b) => a + b;
        public int Mul(int a, int b) => a * b;
    }
}
`
	if _, clean := diffutil.Merge3([]byte(bodyBase), []byte(bodyOurs), []byte(bodyTheirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict on adjacent C# class members")
	}
	gotBody, ok := TryAutoMerge("Calculator.cs", []byte(bodyBase), []byte(bodyOurs), []byte(bodyTheirs))
	if !ok {
		t.Fatal("expected Stage 2 C# class member merge to succeed")
	}
	outBody := string(gotBody)
	for _, want := range []string{
		"public int Add(int a, int b) => a + b;",
		"public int Sub(int a, int b) => a - b;",
		"public int Mul(int a, int b) => a * b;",
	} {
		if !strings.Contains(outBody, want) {
			t.Fatalf("merged C# class missing %q:\n%s", want, outBody)
		}
	}
	// Idempotence check on Stage 2 output.
	if again, ok := TryAutoMerge("Calculator.cs", []byte(bodyBase), gotBody, []byte(bodyTheirs)); !ok || string(again) != outBody {
		t.Fatalf("expected idempotent C# Stage 2 merge, ok=%v\n--- FIRST ---\n%s\n--- SECOND ---\n%s", ok, outBody, string(again))
	}
	if again, ok := TryAutoMerge("Calculator.cs", []byte(bodyBase), []byte(bodyOurs), gotBody); !ok || string(again) != outBody {
		t.Fatalf("expected idempotent C# Stage 2 merge (theirs=merged), ok=%v\n--- FIRST ---\n%s\n--- SECOND ---\n%s", ok, outBody, string(again))
	}
}

func TestTryAutoMergeCSharpFileScopedNamespace(t *testing.T) {
	base := `using System;

namespace Acme.Core;

public struct Point
{
    public int X { get; init; }
}
`
	ours := `using System;
using System.Text;

namespace Acme.Core;

public struct Point
{
    public int X { get; init; }
    public int Y { get; init; }
}
`
	theirs := `using System;
using System.IO;

namespace Acme.Core;

public struct Point
{
    public int X { get; init; }

    public int DistSq() => X * X;
}
`
	got, ok := TryAutoMerge("Point.cs", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected C# file-scoped namespace merge to succeed")
	}
	out := string(got)
	for _, want := range []string{
		"using System.IO;",
		"using System.Text;",
		"namespace Acme.Core;",
		"public int Y { get; init; }",
		"public int DistSq() => X * X;",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged C# missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergeCSharpFailSafeCases(t *testing.T) {
	t.Run("preprocessor #if inside modified using block fails safe", func(t *testing.T) {
		base := `using System;
#if DEBUG
using System.Diagnostics;
#endif

namespace App;
public class A {}
`
		ours := `using System;
using System.Linq;
#if DEBUG
using System.Diagnostics;
#endif

namespace App;
public class A {}
`
		theirs := `using System;
#if DEBUG
using System.Diagnostics;
using System.IO;
#endif

namespace App;
public class A {}
`
		if got, ok := TryAutoMerge("PreprocUsing.cs", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe when #if is inside modified using block, got:\n%s", string(got))
		}
	})

	t.Run("#region inside modified using block fails safe", func(t *testing.T) {
		base := `#region Usings
using System;
#endregion

namespace App;
public class A {}
`
		ours := `#region Usings
using System;
using System.Linq;
#endregion

namespace App;
public class A {}
`
		theirs := `#region Usings
using System;
using System.Text;
#endregion

namespace App;
public class A {}
`
		if got, ok := TryAutoMerge("RegionUsing.cs", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe when #region is inside modified using block, got:\n%s", string(got))
		}
	})

	t.Run("preprocessor #if inside modified class body fails safe", func(t *testing.T) {
		base := `namespace App;
public class A
{
#if DEBUG
    public void Log() {}
#endif
}
`
		ours := `namespace App;
public class A
{
#if DEBUG
    public void Log() {}
#endif
    public void Ours() {}
}
`
		theirs := `namespace App;
public class A
{
#if DEBUG
    public void Log() {}
#endif
    public void Theirs() {}
}
`
		if got, ok := TryAutoMerge("PreprocBody.cs", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe when #if is inside modified class body, got:\n%s", string(got))
		}
	})

	t.Run("same method edited differently fails safe", func(t *testing.T) {
		base := "namespace App;\npublic class A {\n    public int Run(int x) => x + 1;\n}\n"
		ours := "namespace App;\npublic class A {\n    public int Run(int value) => value + 2;\n}\n"
		theirs := "namespace App;\npublic class A {\n    public int Run(int x) => x * 3;\n}\n"
		if got, ok := TryAutoMerge("SameMethod.cs", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on same method edit, got:\n%s", string(got))
		}
	})

	t.Run("using alias collision fails safe", func(t *testing.T) {
		base := "using System;\nnamespace App;\npublic class A {}\n"
		ours := "using System;\nusing Foo = Bar.Baz;\nnamespace App;\npublic class A {}\n"
		theirs := "using System;\nusing Foo = Qux.Baz;\nnamespace App;\npublic class A {}\n"
		if got, ok := TryAutoMerge("Alias.cs", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on using alias collision, got:\n%s", string(got))
		}
	})

	t.Run("ref vs out overload collision fails safe", func(t *testing.T) {
		base := "namespace App;\npublic class A {\n    public void Keep() {}\n}\n"
		ours := "namespace App;\npublic class A {\n    public void Keep() {}\n    public void Swap(ref int x) {}\n}\n"
		theirs := "namespace App;\npublic class A {\n    public void Keep() {}\n    public void Swap(out int x) { x = 0; }\n}\n"
		if got, ok := TryAutoMerge("RefOut.cs", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on C# ref vs out overload collision, got:\n%s", string(got))
		}
	})

	t.Run("enum concurrent edit fails safe", func(t *testing.T) {
		base := "namespace App;\npublic enum Mode { A, B }\n"
		ours := "namespace App;\npublic enum Mode { A, B, C }\n"
		theirs := "namespace App;\npublic enum Mode { A, B, D }\n"
		if got, ok := TryAutoMerge("Mode.cs", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on concurrent enum edit, got:\n%s", string(got))
		}
	})
}

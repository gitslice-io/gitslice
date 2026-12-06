package merge

import (
	"strings"
	"testing"

	"gitslice.io/gitslice/core/diffutil"
)

func TestTryAutoMergeGoConcurrentImports(t *testing.T) {
	base := `package app

import (
	"fmt"
	"os"
)

func Greet(name string) string {
	_ = os.Args
	return fmt.Sprintf("hi %s", name)
}
`
	ours := `package app

import (
	"fmt"
	"os"
	"strings"
)

func Greet(name string) string {
	_ = os.Args
	return fmt.Sprintf("hi %s", strings.TrimSpace(name))
}
`
	theirs := `package app

import (
	"bytes"
	"fmt"
)

func Greet(name string) string {
	_ = bytes.Buffer{}
	return fmt.Sprintf("hi %s", name)
}
`
	// Verify that line merge conflicts (so our fallback is actually exercised).
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge to conflict on concurrent import/body edits")
	}

	// Same-function body conflict: ours and theirs both modified Greet differently,
	// so AST merge MUST fail safe!
	if got, ok := TryAutoMerge("/acme/app/greet.go", []byte(base), []byte(ours), []byte(theirs)); ok {
		t.Fatalf("expected fail-safe on same-function body conflict, got:\n%s", string(got))
	}

	// Now test concurrent import additions + removals with non-overlapping body edits!
	baseWithHelper := base + "\nfunc Helper() {}\n"
	oursCleanBody := `package app

import (
	"fmt"
	"strings"
)

func Greet(name string) string {
	return fmt.Sprintf("hi %s", strings.TrimSpace(name))
}

func Helper() {}
`
	theirsCleanBody := `package app

import (
	"fmt"
	"os"
	"strconv"
)

func Greet(name string) string {
	_ = os.Args
	return fmt.Sprintf("hi %s", name)
}

func Helper() {
	_ = strconv.Itoa(1)
}
`
	if _, clean := diffutil.Merge3([]byte(baseWithHelper), []byte(oursCleanBody), []byte(theirsCleanBody), "ours", "theirs"); clean {
		t.Fatal("expected line merge to conflict on imports")
	}

	got, ok := TryAutoMerge("/acme/app/greet.go", []byte(baseWithHelper), []byte(oursCleanBody), []byte(theirsCleanBody))
	if !ok {
		t.Fatal("expected Go AST merge to succeed for concurrent imports + distinct functions")
	}
	out := string(got)
	if !strings.Contains(out, `"fmt"`) || !strings.Contains(out, `"strconv"`) || !strings.Contains(out, `"strings"`) {
		t.Fatalf("merged imports missing expected packages:\n%s", out)
	}
	if strings.Contains(out, `"os"`) {
		t.Fatalf("merged imports should have dropped \"os\" removed by ours:\n%s", out)
	}
	if !strings.Contains(out, "strings.TrimSpace(name)") || !strings.Contains(out, "_ = strconv.Itoa(1)") {
		t.Fatalf("merged bodies missing edits:\n%s", out)
	}
}

func TestTryAutoMergeGoConcurrentEOFFunctionsAndDecls(t *testing.T) {
	base := `package svc

import "fmt"

// Server handles requests.
type Server struct {
	Name string
}

func (s *Server) Ping() string {
	return fmt.Sprintf("pong:%s", s.Name)
}
`
	ours := `package svc

import (
	"fmt"
	"strings"
)

// Server handles requests.
type Server struct {
	Name string
}

func (s *Server) Ping() string {
	return fmt.Sprintf("pong:%s", s.Name)
}

// Upper returns an uppercased server name.
func (s *Server) Upper() string {
	return strings.ToUpper(s.Name)
}

const DefaultPort = 8080
`
	theirs := `package svc

import (
	"fmt"
	"net/http"
)

// Server handles requests.
type Server struct {
	Name string
}

func (s *Server) Ping() string {
	return fmt.Sprintf("pong:%s", s.Name)
}

type Metrics struct {
	Hits int
}

// Health responds with HTTP 200.
func (s *Server) Health(w http.ResponseWriter) {
	w.WriteHeader(http.StatusOK)
}
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict for concurrent EOF additions")
	}

	got, ok := TryAutoMerge("/acme/svc/server.go", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected Go AST merge to cleanly merge concurrent EOF declarations")
	}
	out := string(got)
	for _, want := range []string{
		`"fmt"`,
		`"net/http"`,
		`"strings"`,
		"type Metrics struct",
		"func (s *Server) Health(",
		"// Upper returns an uppercased server name.",
		"func (s *Server) Upper()",
		"const DefaultPort = 8080",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged Go file missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergeGoFailSafeCases(t *testing.T) {
	t.Run("same function body modified differently", func(t *testing.T) {
		base := "package p\n\nfunc Calc(x int) int {\n\treturn x + 1\n}\n"
		ours := "package p\n\nfunc Calc(x int) int {\n\treturn x + 2\n}\n"
		theirs := "package p\n\nfunc Calc(x int) int {\n\treturn x * 3\n}\n"
		if got, ok := TryAutoMerge("calc.go", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict fallback, got:\n%s", string(got))
		}
	})

	t.Run("same new function name added differently at EOF", func(t *testing.T) {
		base := "package p\n\nfunc A() {}\n"
		ours := "package p\n\nfunc A() {}\n\nfunc Helper() int { return 1 }\n"
		theirs := "package p\n\nfunc A() {}\n\nfunc Helper() int { return 2 }\n"
		if got, ok := TryAutoMerge("dup.go", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict fallback on duplicate new func name, got:\n%s", string(got))
		}
	})

	t.Run("pointer vs value receiver same method name conflicts", func(t *testing.T) {
		base := "package p\n\ntype S struct{}\n"
		ours := "package p\n\ntype S struct{}\n\nfunc (s *S) Run() {}\n"
		theirs := "package p\n\ntype S struct{}\n\nfunc (s S) Run() {}\n"
		if got, ok := TryAutoMerge("recv.go", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict fallback on pointer vs value receiver clash, got:\n%s", string(got))
		}
	})

	t.Run("conflicting import alias", func(t *testing.T) {
		base := "package p\n\nfunc A() {}\n"
		ours := "package p\n\nimport a \"example.com/pkg\"\n\nvar _ = a.X\nfunc A() {}\n"
		theirs := "package p\n\nimport b \"example.com/pkg\"\n\nvar _ = b.X\nfunc A() {}\n"
		if got, ok := TryAutoMerge("alias.go", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict fallback on conflicting import alias, got:\n%s", string(got))
		}
	})

	t.Run("syntax error falls back safely", func(t *testing.T) {
		base := "package p\n\nfunc A() {}\n"
		ours := "package p\n\nfunc A() {\n" // missing closing brace
		theirs := "package p\n\nfunc A() {}\n\nfunc B() {}\n"
		if got, ok := TryAutoMerge("broken.go", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict fallback on syntax error, got:\n%s", string(got))
		}
	})

	t.Run("cgo import falls back safely", func(t *testing.T) {
		base := "package p\n\n/*\n#include <stdlib.h>\n*/\nimport \"C\"\n\nfunc A() {}\n"
		ours := "package p\n\n/*\n#include <stdlib.h>\n*/\nimport \"C\"\nimport \"fmt\"\n\nfunc A() {}\nfunc B() { fmt.Println() }\n"
		theirs := "package p\n\n/*\n#include <stdlib.h>\n*/\nimport \"C\"\nimport \"os\"\n\nfunc A() {}\nfunc D() { _ = os.Args }\n"
		if got, ok := TryAutoMerge("cgo.go", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict fallback on cgo import, got:\n%s", string(got))
		}
	})

	t.Run("delete vs modify same decl conflicts", func(t *testing.T) {
		base := "package p\n\nfunc Keep() {}\n\nfunc Old() int { return 1 }\n"
		ours := "package p\n\nfunc Keep() {}\n"
		theirs := "package p\n\nfunc Keep() {}\n\nfunc Old() int { return 2 }\n"
		if got, ok := TryAutoMerge("delmod.go", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict fallback on delete vs modify, got:\n%s", string(got))
		}
	})
}

func TestTryAutoMergeGoDeduplicatesIdenticalEOFAdditionAndImports(t *testing.T) {
	base := "package p\n\nimport \"fmt\"\n\nfunc A() { fmt.Println() }\n"
	ours := "package p\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc A() { fmt.Println() }\n\nfunc Shared() string { return strings.TrimSpace(\"x\") }\nfunc OursOnly() {}\n"
	theirs := "package p\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc A() { fmt.Println() }\n\nfunc Shared() string { return strings.TrimSpace(\"x\") }\nfunc TheirsOnly() {}\n"

	got, ok := TryAutoMerge("dedup.go", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected clean merge when both sides added identical Shared() plus distinct funcs")
	}
	out := string(got)
	if strings.Count(out, "func Shared()") != 1 {
		t.Fatalf("expected Shared() exactly once, got:\n%s", out)
	}
	if !strings.Contains(out, "func OursOnly()") || !strings.Contains(out, "func TheirsOnly()") {
		t.Fatalf("expected both distinct additions in output:\n%s", out)
	}
}

func TestTryAutoMergeGoBaseWithoutImports(t *testing.T) {
	base := `package p

// A is the base function.
func A() int {
	return 1
}
`
	ours := `package p

import "strings"

// A is the base function.
func A() int {
	return 1
}

func Ours(s string) string {
	return strings.TrimSpace(s)
}
`
	theirs := `package p

import "strconv"

// A is the base function.
func A() int {
	return 1
}

func Theirs(n int) string {
	return strconv.Itoa(n)
}
`
	got, ok := TryAutoMerge("/acme/p/noimports.go", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected Go AST merge to succeed when base had no imports")
	}
	out := string(got)
	for _, want := range []string{`"strconv"`, `"strings"`, "// A is the base function.", "func Ours(", "func Theirs("} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged Go missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergeGoRejectsNonAdjacentDuplicateFunc(t *testing.T) {
	base := `package util

func One() int {
	return 1
}

func Two() int {
	return 2
}

func Three() int {
	return 3
}

func Four() int {
	return 4
}
`
	ours := `package util

func Helper() int {
	return 10
}

func One() int {
	return 1
}

func Two() int {
	return 2
}

func Three() int {
	return 3
}

func Four() int {
	return 4
}
`
	theirs := `package util

func One() int {
	return 1
}

func Two() int {
	return 2
}

func Three() int {
	return 3
}

func Four() int {
	return 4
}

func Helper() int {
	return 20
}
`
	if got, ok := TryAutoMerge("pkg/util/helpers.go", []byte(base), []byte(ours), []byte(theirs)); ok {
		t.Fatalf("expected TryAutoMerge to reject non-adjacent duplicate Go func Helper(), got:\n%s", string(got))
	}
}

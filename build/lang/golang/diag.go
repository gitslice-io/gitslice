package golang

import (
	"bufio"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"strconv"
	"strings"

	"gitslice.io/gitslice/build/diag"
)

var (
	goLineColRe    = regexp.MustCompile(`^\s*([^\s:]+\.(?:go|c|cc|cpp|cxx|h|hh|hpp|hxx|m|mm|s|S|sx)):(\d+)(?::(\d+))?:\s*(.+)$`)
	goStackFrameRe = regexp.MustCompile(`^\s*([^\s:]+\.go):(\d+)(?:\s|$)`)
)

type goTestEvent struct {
	Action      string  `json:"Action"`
	Package     string  `json:"Package"`
	ImportPath  string  `json:"ImportPath"`
	FailedBuild string  `json:"FailedBuild"`
	Test        string  `json:"Test"`
	Elapsed     float64 `json:"Elapsed"`
	Output      string  `json:"Output"`
}

// ParseGoTestJSON parses `go test -json` event streams into structured
// TestCaseResults and error Diagnostics (including compile, cgo, and
// TestMain/init() panic failures).
func ParseGoTestJSON(target, targetDir, raw string) ([]diag.Diagnostic, []diag.TestCaseResult) {
	var (
		diags       []diag.Diagnostic
		tests       []diag.TestCaseResult
		testOutputs = map[string]*strings.Builder{}
		pkgOutputs  = map[string]*strings.Builder{}
		nonJSON     strings.Builder
	)

	sc := bufio.NewScanner(strings.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !strings.HasPrefix(trimmed, "{") {
			nonJSON.WriteString(line)
			nonJSON.WriteByte('\n')
			continue
		}
		var ev goTestEvent
		if err := json.Unmarshal([]byte(trimmed), &ev); err != nil {
			nonJSON.WriteString(line)
			nonJSON.WriteByte('\n')
			continue
		}
		key := ev.Package + "::" + ev.Test
		switch ev.Action {
		case "build-output":
			if ev.Output != "" {
				nonJSON.WriteString(ev.Output)
				if !strings.HasSuffix(ev.Output, "\n") {
					nonJSON.WriteByte('\n')
				}
			}
		case "output":
			if ev.Test != "" {
				b := testOutputs[key]
				if b == nil {
					b = &strings.Builder{}
					testOutputs[key] = b
				}
				b.WriteString(ev.Output)
			} else if ev.Package != "" {
				b := pkgOutputs[ev.Package]
				if b == nil {
					b = &strings.Builder{}
					pkgOutputs[ev.Package] = b
				}
				b.WriteString(ev.Output)
			}
		case "pass", "fail", "skip":
			if ev.Test == "" {
				if ev.Action == "fail" && pkgOutputs[ev.Package] != nil {
					pkgOut := pkgOutputs[ev.Package].String()
					pkgDiags := ParseGoCompiler(target, targetDir, "compile", pkgOut)
					if len(pkgDiags) > 0 {
						diags = append(diags, pkgDiags...)
					} else if d, ok := extractPkgFailureDiagnostic(target, targetDir, pkgOut); ok {
						diags = append(diags, d)
					}
				}
				continue
			}
			out := ""
			if b := testOutputs[key]; b != nil {
				out = strings.TrimSpace(b.String())
			}
			tests = append(tests, diag.TestCaseResult{
				Target:     target,
				Package:    ev.Package,
				Name:       ev.Test,
				Outcome:    ev.Action,
				ElapsedSec: ev.Elapsed,
				Output:     diag.TruncateText(out, 2048),
			})
			if ev.Action == "fail" {
				diags = append(diags, extractTestFailureDiagnostic(target, targetDir, ev.Test, out))
			}
		}
	}
	if nonJSON.Len() > 0 {
		diags = append(diags, ParseGoCompiler(target, targetDir, "compile", nonJSON.String())...)
	}
	return diags, tests
}

func extractPkgFailureDiagnostic(target, targetDir, output string) (diag.Diagnostic, bool) {
	if strings.TrimSpace(output) == "" {
		return diag.Diagnostic{}, false
	}
	d := diag.Diagnostic{
		Target:   target,
		Severity: diag.SeverityError,
		Category: "test",
	}
	lines := strings.Split(output, "\n")
	panicLine := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "panic:") || strings.HasPrefix(trimmed, "fatal error:") {
			d.Message = diag.TruncateText(trimmed, 240)
			panicLine = i
			break
		}
	}
	if panicLine >= 0 {
		for _, line := range lines[panicLine+1:] {
			if m := goStackFrameRe.FindStringSubmatch(line); m != nil {
				p := m[1]
				if strings.Contains(p, "/runtime/") || strings.Contains(p, "/testing/") {
					continue
				}
				d.Path = diag.JoinTargetPath(targetDir, p)
				d.StartLine, _ = strconv.Atoi(m[2])
				break
			}
		}
		return d, true
	}
	fallbackMsg := ""
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "=== RUN") || strings.HasPrefix(t, "--- FAIL:") || strings.HasPrefix(t, "PASS") {
			continue
		}
		if fallbackMsg == "" {
			fallbackMsg = diag.TruncateText(t, 240)
		}
		if !strings.HasPrefix(t, "FAIL\t") && !strings.HasPrefix(t, "FAIL ") && !strings.HasPrefix(t, "exit status ") {
			d.Message = diag.TruncateText(t, 240)
			return d, true
		}
	}
	if fallbackMsg != "" {
		d.Message = fallbackMsg
		return d, true
	}
	return diag.Diagnostic{}, false
}

func extractTestFailureDiagnostic(target, targetDir, testName, output string) diag.Diagnostic {
	d := diag.Diagnostic{
		Target:   target,
		Severity: diag.SeverityError,
		Category: "test",
		TestName: testName,
		Message:  "test failed: " + testName,
	}
	for _, line := range strings.Split(output, "\n") {
		if m := goLineColRe.FindStringSubmatch(line); m != nil {
			d.Path = diag.JoinTargetPath(targetDir, m[1])
			d.StartLine, _ = strconv.Atoi(m[2])
			if m[3] != "" {
				d.StartCol, _ = strconv.Atoi(m[3])
			}
			d.Message = strings.TrimSpace(m[4])
			return d
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "panic:") || strings.HasPrefix(trimmed, "fatal error:") {
			d.Message = trimmed
			return d
		}
	}
	lines := strings.Split(strings.TrimSpace(output), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		t := strings.TrimSpace(lines[i])
		if t != "" && !strings.HasPrefix(t, "--- FAIL:") && !strings.HasPrefix(t, "=== RUN") {
			d.Message = diag.TruncateText(t, 240)
			break
		}
	}
	return d
}

// ParseGoCompiler extracts file:line:col diagnostics from `go build`, `go vet`,
// cgo C/C++/Obj-C compilers, and Plan 9 / GNU assemblers.
func ParseGoCompiler(target, targetDir, category, raw string) []diag.Diagnostic {
	cat := category
	if cat == "go-vet" {
		cat = "vet"
	} else if cat == "go-build" || cat == "" {
		cat = "compile"
	}
	var out []diag.Diagnostic
	seen := make(map[string]bool)
	for _, line := range strings.Split(raw, "\n") {
		m := goLineColRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		p := diag.JoinTargetPath(targetDir, m[1])
		ln, _ := strconv.Atoi(m[2])
		col, _ := strconv.Atoi(m[3])
		msg := strings.TrimSpace(m[4])
		key := p + ":" + m[2] + ":" + m[3] + ":" + msg
		if seen[key] {
			continue
		}
		seen[key] = true
		sev := diag.SeverityError
		lowerMsg := strings.ToLower(msg)
		if strings.HasPrefix(lowerMsg, "warning:") {
			sev = diag.SeverityWarning
		} else if strings.HasPrefix(lowerMsg, "note:") {
			sev = diag.SeverityNotice
		}
		out = append(out, diag.Diagnostic{
			Target:    target,
			Severity:  sev,
			Category:  cat,
			Path:      p,
			StartLine: ln,
			StartCol:  col,
			Message:   msg,
		})
	}
	return out
}

// AuditGoTestFile detects deleted Go test/fuzz/benchmark/example functions and
// newly introduced t.Skip/Skipf/SkipNow calls via go/parser AST inspection.
func AuditGoTestFile(filePath string, baseBytes, currBytes []byte) []diag.AttestationWarning {
	if !strings.HasSuffix(filePath, "_test.go") || len(baseBytes) == 0 {
		return nil
	}
	oldSum, okOld := parseGoTestSummary(filePath, baseBytes)
	newSum, okNew := parseGoTestSummary(filePath, currBytes)
	if !okOld || !okNew {
		return nil
	}
	var out []diag.AttestationWarning
	for name, oldSkips := range oldSum {
		newSkips, exists := newSum[name]
		if !exists {
			out = append(out, diag.AttestationWarning{
				Kind:    "deleted_test",
				Path:    filePath,
				Symbol:  name,
				Message: "test function deleted: " + name,
			})
			continue
		}
		if newSkips > oldSkips {
			out = append(out, diag.AttestationWarning{
				Kind:    "added_skip",
				Path:    filePath,
				Symbol:  name,
				Message: "new t.Skip/Skipf/SkipNow added inside " + name,
			})
		}
	}
	return out
}

func parseGoTestSummary(filePath string, src []byte) (map[string]int, bool) {
	if len(src) == 0 {
		return map[string]int{}, true
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filePath, src, parser.SkipObjectResolution)
	if err != nil || file == nil {
		return nil, false
	}
	res := make(map[string]int)
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name == nil {
			continue
		}
		name := fn.Name.Name
		if !strings.HasPrefix(name, "Test") && !strings.HasPrefix(name, "Fuzz") && !strings.HasPrefix(name, "Benchmark") && !strings.HasPrefix(name, "Example") {
			continue
		}
		skips := 0
		if fn.Body != nil {
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel == nil {
					return true
				}
				switch sel.Sel.Name {
				case "Skip", "Skipf", "SkipNow":
					skips++
				}
				return true
			})
		}
		res[name] = skips
	}
	return res, true
}

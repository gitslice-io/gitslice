package diag

import (
	"bufio"
	"encoding/json"
	"fmt"
	"strings"
)

type goTestEvidenceEvent struct {
	Action  string `json:"Action"`
	Package string `json:"Package"`
	Test    string `json:"Test"`
	Output  string `json:"Output"`
}

// ValidateGoTestExecutionEvidence verifies that a `go test -json` invocation
// exiting with code 0 actually produced positive JSON execution evidence for
// pkgPath (rejecting suppressed execution such as `GOFLAGS=-n` or
// `GOFLAGS=-exec=echo`).
func ValidateGoTestExecutionEvidence(pkgPath, rawOut string, tests []TestCaseResult) (bool, string) {
	sawPkgPassOrSkip := false
	sawNoTestsMarker := false
	sawPassBanner := false

	sc := bufio.NewScanner(strings.NewReader(rawOut))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		trimmed := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(trimmed, "{") {
			continue
		}
		var ev goTestEvidenceEvent
		if json.Unmarshal([]byte(trimmed), &ev) != nil {
			continue
		}
		if pkgPath != "" && ev.Package != pkgPath {
			continue
		}
		if ev.Test == "" && (ev.Action == "pass" || ev.Action == "skip") {
			sawPkgPassOrSkip = true
		}
		if ev.Action == "output" {
			out := ev.Output
			if strings.Contains(out, "[no tests to run]") || strings.Contains(out, "[no test files]") || strings.Contains(out, "testing: warning: no tests to run") {
				sawNoTestsMarker = true
			}
			if strings.TrimSpace(out) == "PASS" {
				sawPassBanner = true
			}
		}
	}

	if !sawPkgPassOrSkip {
		return false, fmt.Sprintf("go test produced no JSON package execution result for %q (execution may have been suppressed by GOFLAGS such as -n or -c)", pkgPath)
	}
	if len(tests) == 0 && !sawNoTestsMarker && !sawPassBanner {
		return false, fmt.Sprintf("go test reported pass for %q with zero test events and no PASS/no-tests execution evidence (execution may have been intercepted by -exec)", pkgPath)
	}
	return true, ""
}

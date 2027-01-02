// Package python implements the self-contained Python ecosystem plugin.
package python

import (
	"regexp"
	"strings"

	"gitslice.io/gitslice/build/diag"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
)

// Plugin implements lang.Plugin for Python.
type Plugin struct {
	lang.BasePlugin
}

func New() Plugin { return Plugin{} }

func (Plugin) Name() string      { return "python" }
func (Plugin) Aliases() []string { return []string{"py"} }
func (Plugin) Capabilities() lang.Capabilities {
	return lang.Capabilities{
		Discovery:   lang.PrecisionHeuristic,
		RuntimeDeps: lang.PrecisionHeuristic,
	}
}

func (Plugin) Discover(ctx lang.DiscoverContext, g *graph.Graph) error {
	return discoverPythonTargets(ctx.WorkspaceRoot, ctx.Account, ctx.Env, g)
}

func (Plugin) DiagnosticFormats() map[string]diag.ParserFunc {
	return map[string]diag.ParserFunc{
		"pytest": ParsePytest,
	}
}

func (Plugin) SuppressionRules() map[string][]diag.SuppressionRule {
	return map[string][]diag.SuppressionRule{
		".py": {
			{Token: "# type: ignore", Label: "# type: ignore"},
			{Token: "# noqa", Label: "# noqa"},
			{Token: "@pytest.mark.skip", Label: "@pytest.mark.skip"},
		},
	}
}

var pytestFailRe = regexp.MustCompile(`^FAILED\s+([^\s:]+)::(\S+)(?:\s+-\s+(.+))?$`)

// ParsePytest parses pytest summary failure lines.
func ParsePytest(target, targetDir, raw string) ([]diag.Diagnostic, []diag.TestCaseResult) {
	var (
		diags []diag.Diagnostic
		tests []diag.TestCaseResult
	)
	for _, line := range strings.Split(raw, "\n") {
		if m := pytestFailRe.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			msg := strings.TrimSpace(m[3])
			if msg == "" {
				msg = "pytest failed: " + m[2]
			}
			diags = append(diags, diag.Diagnostic{
				Target:   target,
				Severity: diag.SeverityError,
				Category: "test",
				Path:     diag.JoinTargetPath(targetDir, m[1]),
				TestName: m[2],
				Message:  msg,
			})
			tests = append(tests, diag.TestCaseResult{
				Target:  target,
				Name:    m[2],
				Outcome: "fail",
				Output:  msg,
			})
		}
	}
	return diags, tests
}

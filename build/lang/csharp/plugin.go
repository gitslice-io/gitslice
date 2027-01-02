// Package csharp implements the self-contained C#/.NET ecosystem plugin.
package csharp

import (
	"regexp"
	"strconv"
	"strings"

	"gitslice.io/gitslice/build/diag"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
)

// Plugin implements lang.Plugin for C# / .NET.
type Plugin struct {
	lang.BasePlugin
}

func New() Plugin { return Plugin{} }

func (Plugin) Name() string      { return "csharp" }
func (Plugin) Aliases() []string { return []string{"cs", "dotnet", "c#"} }
func (Plugin) Capabilities() lang.Capabilities {
	return lang.Capabilities{
		Discovery:   lang.PrecisionHeuristic,
		RuntimeDeps: lang.PrecisionHeuristic,
	}
}

func (Plugin) Discover(ctx lang.DiscoverContext, g *graph.Graph) error {
	return discoverCSharpTargets(ctx.WorkspaceRoot, ctx.Account, ctx.Env, g)
}

func (Plugin) DiagnosticFormats() map[string]diag.ParserFunc {
	p := func(target, targetDir, raw string) ([]diag.Diagnostic, []diag.TestCaseResult) {
		return ParseMSBuild(target, targetDir, raw), nil
	}
	return map[string]diag.ParserFunc{
		"msbuild": p,
		"dotnet":  p,
		"csharp":  p,
	}
}

func (Plugin) FallbackParsers() []diag.ParserFunc {
	return []diag.ParserFunc{
		func(target, targetDir, raw string) ([]diag.Diagnostic, []diag.TestCaseResult) {
			return ParseMSBuild(target, targetDir, raw), nil
		},
	}
}

func (Plugin) SuppressionRules() map[string][]diag.SuppressionRule {
	return map[string][]diag.SuppressionRule{
		".cs": {
			{Token: "#pragma warning disable", Label: "#pragma warning disable"},
			{Token: "[SuppressMessage", Label: "[SuppressMessage]"},
			{Token: "Skip =", Label: "xUnit Skip"},
		},
	}
}

var msbuildDiagRe = regexp.MustCompile(`^\s*([^\s(]+)\((\d+),(\d+)\):\s*(error|warning)\s+([A-Z]+\d+):\s*(.+?)(?:\s+\[[^\]]+\])?$`)

// ParseMSBuild parses dotnet / C# compiler diagnostics.
func ParseMSBuild(target, targetDir, raw string) []diag.Diagnostic {
	var out []diag.Diagnostic
	for _, line := range strings.Split(raw, "\n") {
		m := msbuildDiagRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		sev := diag.SeverityError
		if m[4] == "warning" {
			sev = diag.SeverityWarning
		}
		ln, _ := strconv.Atoi(m[2])
		col, _ := strconv.Atoi(m[3])
		out = append(out, diag.Diagnostic{
			Target:    target,
			Severity:  sev,
			Category:  "compile",
			Code:      m[5],
			Path:      diag.JoinTargetPath(targetDir, m[1]),
			StartLine: ln,
			StartCol:  col,
			Message:   strings.TrimSpace(m[6]),
		})
	}
	return out
}

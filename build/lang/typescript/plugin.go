// Package typescript implements the self-contained TypeScript/JavaScript ecosystem plugin.
package typescript

import (
	"regexp"
	"strconv"
	"strings"

	"gitslice.io/gitslice/build/diag"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
)

// Plugin implements lang.Plugin for TypeScript and JavaScript.
type Plugin struct {
	lang.BasePlugin
}

func New() Plugin { return Plugin{} }

func (Plugin) Name() string { return "ts" }
func (Plugin) Aliases() []string {
	return []string{"js", "typescript", "javascript", "node"}
}
func (Plugin) Capabilities() lang.Capabilities {
	return lang.Capabilities{
		Discovery:   lang.PrecisionHeuristic,
		RuntimeDeps: lang.PrecisionHeuristic,
	}
}

func (Plugin) Discover(ctx lang.DiscoverContext, g *graph.Graph) error {
	return discoverTypeScriptTargets(ctx.WorkspaceRoot, ctx.Account, ctx.Env, g)
}

func (Plugin) DiagnosticFormats() map[string]diag.ParserFunc {
	return map[string]diag.ParserFunc{
		"tsc": func(target, targetDir, raw string) ([]diag.Diagnostic, []diag.TestCaseResult) {
			return ParseTSC(target, targetDir, raw), nil
		},
	}
}

func (Plugin) SuppressionRules() map[string][]diag.SuppressionRule {
	tsRules := []diag.SuppressionRule{
		{Token: "@ts-ignore", Label: "@ts-ignore"},
		{Token: "@ts-expect-error", Label: "@ts-expect-error"},
		{Token: "@ts-nocheck", Label: "@ts-nocheck"},
		{Token: "eslint-disable", Label: "eslint-disable"},
		{Token: ".skip(", Label: "test .skip("},
	}
	jsRules := []diag.SuppressionRule{
		{Token: "eslint-disable", Label: "eslint-disable"},
		{Token: ".skip(", Label: "test .skip("},
	}
	return map[string][]diag.SuppressionRule{
		".ts":  tsRules,
		".tsx": tsRules,
		".mts": tsRules,
		".cts": tsRules,
		".js":  jsRules,
		".jsx": jsRules,
		".mjs": jsRules,
		".cjs": jsRules,
	}
}

var tscDiagRe = regexp.MustCompile(`^\s*([^\s(]+)\((\d+),(\d+)\):\s*(error|warning)\s+(TS\d+):\s*(.+)$`)

// ParseTSC parses TypeScript `tsc --pretty false` output lines.
func ParseTSC(target, targetDir, raw string) []diag.Diagnostic {
	var out []diag.Diagnostic
	for _, line := range strings.Split(raw, "\n") {
		m := tscDiagRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		ln, _ := strconv.Atoi(m[2])
		col, _ := strconv.Atoi(m[3])
		sev := diag.SeverityError
		if m[4] == "warning" {
			sev = diag.SeverityWarning
		}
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

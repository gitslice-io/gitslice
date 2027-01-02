// Package jvm implements the self-contained Java & Kotlin (Gradle / Maven) plugin.
package jvm

import (
	"regexp"
	"strconv"
	"strings"

	"gitslice.io/gitslice/build/diag"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
)

// Plugin implements lang.Plugin for Java and Kotlin.
type Plugin struct {
	lang.BasePlugin
}

func New() Plugin { return Plugin{} }

func (Plugin) Name() string { return "jvm" }
func (Plugin) Aliases() []string {
	return []string{"java", "kotlin", "kt", "gradle", "maven"}
}
func (Plugin) Capabilities() lang.Capabilities {
	return lang.Capabilities{
		Discovery:   lang.PrecisionHeuristic,
		RuntimeDeps: lang.PrecisionHeuristic,
	}
}

func (Plugin) Discover(ctx lang.DiscoverContext, g *graph.Graph) error {
	return discoverJVMTargets(ctx.WorkspaceRoot, ctx.Account, ctx.Env, g)
}

func (Plugin) DiagnosticFormats() map[string]diag.ParserFunc {
	p := func(target, targetDir, raw string) ([]diag.Diagnostic, []diag.TestCaseResult) {
		return ParseJVM(target, targetDir, raw), nil
	}
	return map[string]diag.ParserFunc{
		"jvm":     p,
		"javac":   p,
		"kotlinc": p,
		"gradle":  p,
		"maven":   p,
	}
}

func (Plugin) SuppressionRules() map[string][]diag.SuppressionRule {
	return map[string][]diag.SuppressionRule{
		".java": {
			{Token: "@SuppressWarnings", Label: "@SuppressWarnings"},
			{Token: "@Disabled", Label: "@Disabled"},
			{Token: "@Ignore", Label: "@Ignore"},
		},
		".kt": {
			{Token: "@Suppress(", Label: "@Suppress(...)"},
			{Token: "@Disabled", Label: "@Disabled"},
			{Token: "@Ignore", Label: "@Ignore"},
		},
	}
}

var kotlincDiagRe = regexp.MustCompile(`^\s*([ew]):\s*(?:file://)?([^\s:]+):(\d+)(?::(\d+))?\s+(.+)$`)

// ParseJVM parses javac and kotlinc compiler output.
func ParseJVM(target, targetDir, raw string) []diag.Diagnostic {
	out := diag.ParseCFamilyDiagnostics(target, targetDir, raw)
	for _, line := range strings.Split(raw, "\n") {
		m := kotlincDiagRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		sev := diag.SeverityError
		if m[1] == "w" {
			sev = diag.SeverityWarning
		}
		ln, _ := strconv.Atoi(m[3])
		col, _ := strconv.Atoi(m[4])
		out = append(out, diag.Diagnostic{
			Target:    target,
			Severity:  sev,
			Category:  "compile",
			Path:      diag.JoinTargetPath(targetDir, m[2]),
			StartLine: ln,
			StartCol:  col,
			Message:   strings.TrimSpace(m[5]),
		})
	}
	return out
}

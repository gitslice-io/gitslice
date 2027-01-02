// Package cc implements the self-contained C/C++ (CMake/Meson) ecosystem plugin.
package cc

import (
	"gitslice.io/gitslice/build/diag"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
)

// Plugin implements lang.Plugin for C and C++.
type Plugin struct {
	lang.BasePlugin
}

func New() Plugin { return Plugin{} }

func (Plugin) Name() string      { return "cc" }
func (Plugin) Aliases() []string { return []string{"c", "cpp", "c++", "cxx", "cmake"} }
func (Plugin) Capabilities() lang.Capabilities {
	return lang.Capabilities{
		Discovery:   lang.PrecisionHeuristic,
		RuntimeDeps: lang.PrecisionHeuristic,
	}
}

func (Plugin) Discover(ctx lang.DiscoverContext, g *graph.Graph) error {
	return discoverCCTargets(ctx.WorkspaceRoot, ctx.Account, ctx.Env, ctx.Options, g)
}

func (Plugin) DiagnosticFormats() map[string]diag.ParserFunc {
	p := func(target, targetDir, raw string) ([]diag.Diagnostic, []diag.TestCaseResult) {
		return diag.ParseCFamilyDiagnostics(target, targetDir, raw), nil
	}
	return map[string]diag.ParserFunc{
		"gcc":   p,
		"clang": p,
		"cc":    p,
	}
}

func (Plugin) SuppressionRules() map[string][]diag.SuppressionRule {
	return map[string][]diag.SuppressionRule{
		".cpp": {
			{Token: "NOLINT", Label: "NOLINT"},
			{Token: "DISABLED_", Label: "GTest DISABLED_"},
			{Token: "#pragma GCC diagnostic ignored", Label: "#pragma GCC diagnostic ignored"},
		},
		".cc": {
			{Token: "NOLINT", Label: "NOLINT"},
			{Token: "DISABLED_", Label: "GTest DISABLED_"},
		},
		".c": {
			{Token: "NOLINT", Label: "NOLINT"},
		},
	}
}

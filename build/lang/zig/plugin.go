// Package zig implements the self-contained Zig ecosystem plugin.
package zig

import (
	"gitslice.io/gitslice/build/diag"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
)

// Plugin implements lang.Plugin for Zig.
type Plugin struct {
	lang.BasePlugin
}

func New() Plugin { return Plugin{} }

func (Plugin) Name() string { return "zig" }
func (Plugin) Capabilities() lang.Capabilities {
	return lang.Capabilities{
		Discovery:   lang.PrecisionHeuristic,
		RuntimeDeps: lang.PrecisionHeuristic,
	}
}

func (Plugin) Discover(ctx lang.DiscoverContext, g *graph.Graph) error {
	return discoverZigTargets(ctx.WorkspaceRoot, ctx.Account, ctx.Env, g)
}

func (Plugin) DiagnosticFormats() map[string]diag.ParserFunc {
	return map[string]diag.ParserFunc{
		"zig": func(target, targetDir, raw string) ([]diag.Diagnostic, []diag.TestCaseResult) {
			return diag.ParseCFamilyDiagnostics(target, targetDir, raw), nil
		},
	}
}

func (Plugin) SuppressionRules() map[string][]diag.SuppressionRule {
	return map[string][]diag.SuppressionRule{
		".zig": {
			{Token: "error.SkipZigTest", Label: "error.SkipZigTest"},
		},
	}
}

// Package golang implements the Go ecosystem orchestrator plugin: native
// `go list -e -deps -test -json` discovery, `go test -json` / compiler
// diagnostic parsing, spec-integrity auditing, and multi-package wave batching.
package golang

import (
	"strings"

	"gitslice.io/gitslice/build/diag"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
	"gitslice.io/gitslice/build/lang/langutil"
)

// Plugin implements lang.Plugin for Go.
type Plugin struct {
	lang.BasePlugin
}

// New returns the Go language plugin.
func New() Plugin { return Plugin{} }

func (Plugin) Name() string      { return "go" }
func (Plugin) Aliases() []string { return []string{"golang"} }
func (Plugin) Capabilities() lang.Capabilities {
	return lang.Capabilities{
		Discovery:   lang.PrecisionExact,
		RuntimeDeps: lang.PrecisionConservative,
	}
}

func (Plugin) Discover(ctx lang.DiscoverContext, g *graph.Graph) error {
	goVer := langutil.DetectToolVersionInEnv(ctx.Env, "go-unknown", "go", "version")
	crossTargets := make(map[string]bool)
	if raw := strings.TrimSpace(ctx.Options["go.cross_os_targets"]); raw != "" {
		for _, item := range strings.Split(raw, ",") {
			if p := strings.TrimSpace(item); p != "" {
				crossTargets[p] = true
			}
		}
	}
	traceDeps := strings.EqualFold(strings.TrimSpace(ctx.Options["trace_deps"]), "true")
	return discoverGoTargets(ctx.WorkspaceRoot, ctx.Account, goVer, crossTargets, traceDeps, ctx.Env, g)
}

func (Plugin) DiagnosticFormats() map[string]diag.ParserFunc {
	return map[string]diag.ParserFunc{
		"go-test-json": ParseGoTestJSON,
		"go-vet": func(target, targetDir, raw string) ([]diag.Diagnostic, []diag.TestCaseResult) {
			return ParseGoCompiler(target, targetDir, "go-vet", raw), nil
		},
		"go-build": func(target, targetDir, raw string) ([]diag.Diagnostic, []diag.TestCaseResult) {
			return ParseGoCompiler(target, targetDir, "go-build", raw), nil
		},
	}
}

func (Plugin) FallbackParsers() []diag.ParserFunc {
	return []diag.ParserFunc{
		func(target, targetDir, raw string) ([]diag.Diagnostic, []diag.TestCaseResult) {
			return ParseGoCompiler(target, targetDir, "compile", raw), nil
		},
	}
}

func (Plugin) SuppressionRules() map[string][]diag.SuppressionRule {
	return map[string][]diag.SuppressionRule{
		".go": {
			{Token: "//nolint", Label: "//nolint"},
			{Token: "// nolint", Label: "//nolint"},
		},
	}
}

func (Plugin) FileAuditors() []diag.FileAuditor {
	return []diag.FileAuditor{AuditGoTestFile}
}

func (Plugin) BatchStrategy() buildexec.BatchStrategy {
	return BatchStrategy{}
}

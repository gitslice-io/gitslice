// Package lang defines the LanguagePlugin interface and Registry for
// orchestrating native language toolchains: manifest/toolchain target
// discovery, native diagnostic parsing, spec-integrity auditing, and optional
// multi-action batching — without custom language parsers.
package lang

import (
	"gitslice.io/gitslice/build/diag"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
)

// DiscoverContext carries workspace identity and optional ecosystem-specific
// configuration to a Plugin's Discover method without hardcoding repository
// details in the generic engine.
type DiscoverContext struct {
	WorkspaceRoot string
	Account       string
	// Options holds optional plugin-scoped settings, e.g.:
	//   "go.cross_os_targets": "cmd/gs,cli/cmd/gs"
	//   "go.cross_os_platforms": "darwin/arm64,windows/arm64"
	//   "cache_dir": "/path/to/cache"
	Options map[string]string
	// Env holds the effective tracked build environment (e.g. GOOS, GOARCH,
	// CGO_ENABLED, GOFLAGS) so native toolchain discovery matches execution.
	Env map[string]string
}

// Precision rates how sound a plugin's target discovery is for a capability.
// Strict verification relies on native toolchain queries (PrecisionExact /
// PrecisionConservative) or live dependency tracing before trusting reuse.
type Precision string

const (
	PrecisionExact        Precision = "exact"
	PrecisionConservative Precision = "conservative"
	PrecisionHeuristic    Precision = "heuristic"
	PrecisionUnsupported  Precision = "unsupported"
)

// Capabilities declares per-capability precision for a Plugin.
type Capabilities struct {
	Discovery   Precision `json:"discovery"`
	RuntimeDeps Precision `json:"runtime_deps"`
}

// Plugin encapsulates native toolchain orchestration for one programming
// language ecosystem. Adding a new language requires only implementing Plugin
// in a new package under build/lang/<ecosystem> and registering it.
type Plugin interface {
	// Name returns the canonical ecosystem key (e.g. "go", "rust", "ts", "jvm").
	Name() string
	// Aliases returns alternate CLI `--lang` names accepted for this plugin.
	Aliases() []string
	// Capabilities declares discovery and runtime dependency precision so
	// build/engine applies one uniform soundness policy across all plugins.
	Capabilities() Capabilities
	// Discover queries the native toolchain or workspace manifests and adds
	// targets/edges to g.
	Discover(ctx DiscoverContext, g *graph.Graph) error
	// DiagnosticFormats maps target.DiagnosticsFormat names to parsers.
	DiagnosticFormats() map[string]diag.ParserFunc
	// FallbackParsers returns heuristic parsers tried when a target format is generic.
	FallbackParsers() []diag.ParserFunc
	// SuppressionRules maps file extensions to skip/suppression audit tokens.
	SuppressionRules() map[string][]diag.SuppressionRule
	// FileAuditors returns optional spec-integrity auditors.
	FileAuditors() []diag.FileAuditor
	// BatchStrategy returns an optional multi-action wave batching strategy.
	BatchStrategy() buildexec.BatchStrategy
}

// BasePlugin provides empty default implementations for optional Plugin hooks
// so lightweight plugins (e.g. Protobuf) only override what they support.
type BasePlugin struct{}

func (BasePlugin) Aliases() []string { return nil }
func (BasePlugin) Capabilities() Capabilities {
	return Capabilities{
		Discovery:   PrecisionHeuristic,
		RuntimeDeps: PrecisionHeuristic,
	}
}
func (BasePlugin) DiagnosticFormats() map[string]diag.ParserFunc       { return nil }
func (BasePlugin) FallbackParsers() []diag.ParserFunc                  { return nil }
func (BasePlugin) SuppressionRules() map[string][]diag.SuppressionRule { return nil }
func (BasePlugin) FileAuditors() []diag.FileAuditor                    { return nil }
func (BasePlugin) BatchStrategy() buildexec.BatchStrategy              { return nil }

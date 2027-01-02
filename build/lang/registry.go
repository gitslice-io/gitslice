package lang

import (
	"fmt"
	"sort"
	"strings"

	"gitslice.io/gitslice/build/diag"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
)

// DiscoverOptions configures polyglot target discovery via a Registry.
type DiscoverOptions struct {
	WorkspaceRoot string
	Account       string
	// Languages optionally restricts discovery to matching plugin names/aliases.
	// Empty discovers all registered plugins.
	Languages []string
	// Options forwards plugin-specific discovery settings.
	Options map[string]string
	// Env forwards effective tracked build environment variables to plugins.
	Env map[string]string
}

// Registry aggregates registered LanguagePlugins and compiles them into
// Diagnostics and BatchStrategy registries.
type Registry struct {
	plugins     []Plugin
	byName      map[string]Plugin
	aliasToName map[string]string

	diagnostics *diag.Registry
	batchers    map[string]buildexec.BatchStrategy
}

// NewRegistry builds a Registry from the given Plugins.
func NewRegistry(plugins ...Plugin) *Registry {
	r := &Registry{
		byName:      make(map[string]Plugin),
		aliasToName: make(map[string]string),
		diagnostics: diag.NewRegistry(),
		batchers:    make(map[string]buildexec.BatchStrategy),
	}
	for _, p := range plugins {
		r.Register(p)
	}
	return r
}

// Register adds a Plugin and wires its diagnostic, audit, and batch hooks into
// the derived subsystem registries.
func (r *Registry) Register(p Plugin) {
	if r == nil || p == nil {
		return
	}
	name := strings.ToLower(strings.TrimSpace(p.Name()))
	if name == "" {
		return
	}
	if _, exists := r.byName[name]; !exists {
		r.plugins = append(r.plugins, p)
	}
	r.byName[name] = p
	r.aliasToName[name] = name
	for _, alias := range p.Aliases() {
		a := strings.ToLower(strings.TrimSpace(alias))
		if a != "" {
			r.aliasToName[a] = name
		}
	}
	for fmtName, fn := range p.DiagnosticFormats() {
		r.diagnostics.RegisterParser(fmtName, fn)
	}
	for _, fb := range p.FallbackParsers() {
		r.diagnostics.RegisterFallbackParser(fb)
	}
	for ext, rules := range p.SuppressionRules() {
		r.diagnostics.RegisterSuppressionRules(ext, rules)
	}
	for _, aud := range p.FileAuditors() {
		r.diagnostics.RegisterFileAuditor(aud)
	}
	if bs := p.BatchStrategy(); bs != nil {
		r.batchers[strings.ToLower(strings.TrimSpace(bs.Language()))] = bs
	}
}

// CapabilitiesFor returns the declared precision for langName (accepting
// canonical names or aliases), defaulting to heuristic when no plugin matches.
func (r *Registry) CapabilitiesFor(langName string) Capabilities {
	if r == nil {
		return BasePlugin{}.Capabilities()
	}
	key := strings.ToLower(strings.TrimSpace(langName))
	if canon, ok := r.aliasToName[key]; ok {
		if p, ok := r.byName[canon]; ok {
			return p.Capabilities()
		}
	}
	return BasePlugin{}.Capabilities()
}

// Plugins returns all registered plugins in registration order.
func (r *Registry) Plugins() []Plugin {
	if r == nil {
		return nil
	}
	return append([]Plugin(nil), r.plugins...)
}

// Diagnostics returns the compiled diagnostics & spec-audit Registry.
func (r *Registry) Diagnostics() *diag.Registry {
	if r == nil {
		return diag.NewRegistry()
	}
	return r.diagnostics
}

// BatchStrategies returns all registered multi-action BatchStrategies.
func (r *Registry) BatchStrategies() []buildexec.BatchStrategy {
	if r == nil || len(r.batchers) == 0 {
		return nil
	}
	var out []buildexec.BatchStrategy
	for _, p := range r.plugins {
		if bs := p.BatchStrategy(); bs != nil {
			out = append(out, bs)
		}
	}
	return out
}

// DiscoverGraph invokes every enabled Plugin's Discover method to build a
// canonical polyglot DAG without requiring manual BUILD files.
func (r *Registry) DiscoverGraph(opts DiscoverOptions) (*graph.Graph, error) {
	account := strings.TrimSpace(opts.Account)
	if account == "" {
		account = "local"
	}
	g := graph.NewGraph(account)
	if r == nil {
		return g, nil
	}

	var enabled map[string]bool
	if len(opts.Languages) > 0 {
		enabled = make(map[string]bool, len(opts.Languages))
		var unknown []string
		for _, raw := range opts.Languages {
			key := strings.ToLower(strings.TrimSpace(raw))
			if key == "" {
				continue
			}
			if canonical, ok := r.aliasToName[key]; ok {
				enabled[canonical] = true
			} else {
				unknown = append(unknown, strings.TrimSpace(raw))
			}
		}
		if len(unknown) > 0 {
			sort.Strings(unknown)
			return nil, fmt.Errorf("unknown language(s): %s", strings.Join(unknown, ", "))
		}
		if len(enabled) == 0 {
			enabled = nil
		}
	}

	dctx := DiscoverContext{
		WorkspaceRoot: opts.WorkspaceRoot,
		Account:       account,
		Options:       opts.Options,
		Env:           opts.Env,
	}
	for _, p := range r.plugins {
		name := strings.ToLower(strings.TrimSpace(p.Name()))
		if enabled != nil && !enabled[name] {
			continue
		}
		if err := p.Discover(dctx, g); err != nil {
			return nil, err
		}
	}
	if err := g.Validate(); err != nil {
		return nil, err
	}
	return g, nil
}

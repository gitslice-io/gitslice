// Package owners reads .gitslice/owners.yaml: path-level review ownership
// inside an account or slice (design/36_multi_agent_collaboration.md section 5).
//
//	version: 1
//	owners:
//	  - paths: ["api/**"]
//	    owners: ["@acme/api-agents", "alice"]
//	  - paths: ["web/**"]
//	    owners: ["web-agent", "bob"]
//	    require: 1
//
// Patterns are doublestar globs relative to the folder that holds .gitslice.
// The nearest file above a path decides, and in it the first rule that matches.
// Rules are always read from the target ref's landed commit tree, so a change
// cannot set the rules of its own review.
package owners

import (
	"bytes"
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/contracts/model"
	"gopkg.in/yaml.v3"
)

// ConfigName is the owners file inside a folder's .gitslice directory.
const ConfigName = ".gitslice/owners.yaml"

// AgentModelPolicy constants define how an approving agent's canonical model
// family is matched against the changeset's author model families.
const (
	AgentModelPolicyAny             = "any"
	AgentModelPolicySameFamily      = "same_family"
	AgentModelPolicyDifferentFamily = "different_family"
	AgentModelPolicySpecificFamily  = "specific_family"
)

// AgentApprovalPolicy configures distinct non-author agent approval gates,
// optionally constrained by canonical model family (e.g. openai, anthropic, google).
type AgentApprovalPolicy struct {
	Require                   int
	ModelPolicy               string
	ModelFamilies             []string
	RequireTrustedAttestation bool
}

// AgentHarnessPatterns lists the relative doublestar globs automatically
// protected when protect_agent_harness: true is enabled in .gitslice/owners.yaml.
// It covers agent instruction guides, multi-harness skill/config directories
// (Claude Code, Codex, Antigravity/AGY, Gemini, OpenCode, Pi), and Gitslice
// agent/governance config files.
var AgentHarnessPatterns = []string{
	"AGENTS.md",
	"**/AGENTS.md",
	"CLAUDE.md",
	"**/CLAUDE.md",
	".claude",
	".claude/**",
	"**/.claude",
	"**/.claude/**",
	".agents",
	".agents/**",
	"**/.agents",
	"**/.agents/**",
	".codex",
	".codex/**",
	"**/.codex",
	"**/.codex/**",
	".agent",
	".agent/**",
	"**/.agent",
	"**/.agent/**",
	".gemini",
	".gemini/**",
	"**/.gemini",
	"**/.gemini/**",
	".opencode",
	".opencode/**",
	"**/.opencode",
	"**/.opencode/**",
	".pi",
	".pi/**",
	"**/.pi",
	"**/.pi/**",
	".gitslice/hooks.yaml",
	"**/.gitslice/hooks.yaml",
	".gitslice/automations.yaml",
	"**/.gitslice/automations.yaml",
	".gitslice/automations/**",
	"**/.gitslice/automations/**",
	".gitslice/owners.yaml",
	"**/.gitslice/owners.yaml",
	".gitslice/agent.yaml",
	"**/.gitslice/agent.yaml",
	".gitslice/config.yaml",
	"**/.gitslice/config.yaml",
	".gitslice/workflows/**",
	"**/.gitslice/workflows/**",
}

// Rule is one entry of an owners file.
type Rule struct {
	Paths                       []string
	Owners                      []string
	Require                     int
	RequireHuman                int
	RequireHumanReviewForAgents bool
	AgentApproval               *AgentApprovalPolicy
	RequireResolvedP0P1         bool
	BlockOnChangesRequested     bool
}

// File is a parsed owners file, for the folder Dir (such as //acme/app or
// //acme; stored internally as /acme/app or /acme).
type File struct {
	Dir                         string
	Rules                       []Rule
	RequireHumanReviewForAgents bool
	ProtectAgentHarness         bool
	AgentApproval               *AgentApprovalPolicy
	RequireResolvedP0P1         bool
	BlockOnChangesRequested     bool
}

// MatchResult identifies the config file and rule within it that matched a path.
type MatchResult struct {
	ConfigPath string
	RuleIndex  int
	Rule       Rule
}

type strictBool bool

func (b *strictBool) UnmarshalYAML(value *yaml.Node) error {
	if value == nil || value.Kind != yaml.ScalarNode || value.ShortTag() != "!!bool" {
		if value != nil && value.Line > 0 {
			return fmt.Errorf("yaml: line %d: cannot unmarshal %s into bool (expected true or false)", value.Line, value.ShortTag())
		}
		return fmt.Errorf("yaml: cannot unmarshal into bool (expected true or false)")
	}
	var out bool
	if err := value.Decode(&out); err != nil {
		return err
	}
	*b = strictBool(out)
	return nil
}

type rawAgentApprovalPolicy struct {
	Require                   *int       `yaml:"require"`
	ModelPolicy               string     `yaml:"model_policy"`
	ModelFamilies             []string   `yaml:"model_families"`
	RequireTrustedAttestation strictBool `yaml:"require_trusted_attestation"`
}

type rawRule struct {
	Paths                       []string                `yaml:"paths"`
	Owners                      []string                `yaml:"owners"`
	Require                     *int                    `yaml:"require"`
	RequireHuman                *int                    `yaml:"require_human"`
	RequireHumanReviewForAgents strictBool              `yaml:"require_human_review_for_agents"`
	AgentApproval               *rawAgentApprovalPolicy `yaml:"agent_approval"`
	RequireAgentApprovals       *int                    `yaml:"require_agent_approvals"`
	RequireResolvedP0P1         strictBool              `yaml:"require_resolved_p0_p1"`
	BlockOnChangesRequested     strictBool              `yaml:"block_on_changes_requested"`
}

type rawFile struct {
	Version                     int                     `yaml:"version"`
	RequireHumanReviewForAgents strictBool              `yaml:"require_human_review_for_agents"`
	ProtectAgentHarness         strictBool              `yaml:"protect_agent_harness"`
	AgentApproval               *rawAgentApprovalPolicy `yaml:"agent_approval"`
	RequireAgentApprovals       *int                    `yaml:"require_agent_approvals"`
	RequireResolvedP0P1         strictBool              `yaml:"require_resolved_p0_p1"`
	BlockOnChangesRequested     strictBool              `yaml:"block_on_changes_requested"`
	Owners                      []rawRule               `yaml:"owners"`
}

type rawUnifiedSection struct {
	RequireHumanReviewForAgents strictBool              `yaml:"require_human_review_for_agents"`
	ProtectAgentHarness         strictBool              `yaml:"protect_agent_harness"`
	AgentApproval               *rawAgentApprovalPolicy `yaml:"agent_approval"`
	RequireAgentApprovals       *int                    `yaml:"require_agent_approvals"`
	RequireResolvedP0P1         strictBool              `yaml:"require_resolved_p0_p1"`
	BlockOnChangesRequested     strictBool              `yaml:"block_on_changes_requested"`
	Rules                       []rawRule               `yaml:"rules"`
	Owners                      []rawRule               `yaml:"owners"`
}

// Parse reads the legacy .gitslice/owners.yaml file of folder dir (such as
// //acme/app or //acme; internally /acme/app or /acme).
func Parse(dir string, data []byte) (*File, error) {
	cleanDir := normalizeDir(dir)
	cfgLabel := strings.TrimSuffix(cleanDir, "/") + "/" + ConfigName

	var raw rawFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("%s: %w", cfgLabel, err)
	}
	if raw.Version != 1 {
		return nil, fmt.Errorf("%s: version must be 1", cfgLabel)
	}
	agentApproval, err := parseAgentApprovalPolicy(cfgLabel, "", raw.AgentApproval, raw.RequireAgentApprovals)
	if err != nil {
		return nil, err
	}
	return buildFile(cleanDir, cfgLabel, buildFileOptions{
		requireHumanReviewForAgents: bool(raw.RequireHumanReviewForAgents),
		protectAgentHarness:         bool(raw.ProtectAgentHarness),
		agentApproval:               agentApproval,
		requireResolvedP0P1:         bool(raw.RequireResolvedP0P1),
		blockOnChangesRequested:     bool(raw.BlockOnChangesRequested),
	}, raw.Owners)
}

// ParseConfig extracts and validates the owners section from a unified
// .gitslice/config.yaml document for folder dir. It returns (nil, false, nil)
// when the owners section is absent.
func ParseConfig(dir string, data []byte) (*File, bool, error) {
	env, err := gitslicecfg.ParseUnifiedEnvelope(data)
	if err != nil {
		return nil, false, err
	}
	if env.Owners == nil {
		return nil, false, nil
	}
	f, err := ParseUnifiedNode(dir, env.Owners)
	if err != nil {
		return nil, false, err
	}
	return f, true, nil
}

// ParseConfigForRead extracts the owners section from a landed .gitslice/config.yaml,
// tolerating legacy version: 1 files so existing repositories remain governed while
// migrating to version: 2.
func ParseConfigForRead(dir string, data []byte) (*File, bool, error) {
	env, err := gitslicecfg.ParseUnifiedEnvelopeForRead(data)
	if err != nil {
		return nil, false, err
	}
	if env.Owners == nil {
		return nil, false, nil
	}
	f, err := ParseUnifiedNode(dir, env.Owners)
	if err != nil {
		return nil, false, err
	}
	return f, true, nil
}

// ParseUnifiedNode parses the raw YAML node of the top-level "owners" section
// inside .gitslice/config.yaml. Accepts either a sequence of owner rules or a
// mapping with optional guardrails and rules/owners list.
func ParseUnifiedNode(dir string, node *yaml.Node) (*File, error) {
	cleanDir := normalizeDir(dir)
	cfgLabel := strings.TrimSuffix(cleanDir, "/") + "/" + gitslicecfg.UnifiedConfigPath

	resolved, err := gitslicecfg.CloneNodeWithoutAliases(node)
	if err != nil {
		return nil, fmt.Errorf("%s: owners: %w", cfgLabel, err)
	}
	if resolved == nil || resolved.Kind == 0 {
		return buildFile(cleanDir, cfgLabel, buildFileOptions{}, nil)
	}
	switch resolved.Kind {
	case yaml.SequenceNode:
		var rules []rawRule
		if err := gitslicecfg.DecodeNodeStrict(resolved, &rules); err != nil {
			return nil, fmt.Errorf("%s: owners: %w", cfgLabel, err)
		}
		return buildFile(cleanDir, cfgLabel, buildFileOptions{}, rules)
	case yaml.MappingNode:
		var sec rawUnifiedSection
		if err := gitslicecfg.DecodeNodeStrict(resolved, &sec); err != nil {
			return nil, fmt.Errorf("%s: owners: %w", cfgLabel, err)
		}
		if len(sec.Rules) > 0 && len(sec.Owners) > 0 {
			return nil, fmt.Errorf("%s: owners: cannot specify both rules and owners", cfgLabel)
		}
		rules := sec.Rules
		if rules == nil {
			rules = sec.Owners
		}
		agentApproval, err := parseAgentApprovalPolicy(cfgLabel, "owners", sec.AgentApproval, sec.RequireAgentApprovals)
		if err != nil {
			return nil, err
		}
		return buildFile(cleanDir, cfgLabel, buildFileOptions{
			requireHumanReviewForAgents: bool(sec.RequireHumanReviewForAgents),
			protectAgentHarness:         bool(sec.ProtectAgentHarness),
			agentApproval:               agentApproval,
			requireResolvedP0P1:         bool(sec.RequireResolvedP0P1),
			blockOnChangesRequested:     bool(sec.BlockOnChangesRequested),
		}, rules)
	default:
		return nil, fmt.Errorf("%s: owners must be a list of rules or a mapping", cfgLabel)
	}
}

// ParseFile parses the owners section from a unified .gitslice/config.yaml.
func ParseFile(configPath string, data []byte) (*File, bool, error) {
	if !gitslicecfg.IsUnifiedConfigPath(configPath) {
		return nil, false, fmt.Errorf("unsupported owners config path %q (use %s)", configPath, gitslicecfg.UnifiedConfigPath)
	}
	dir := gitslicecfg.ConfigDir(configPath, gitslicecfg.UnifiedConfigName)
	return ParseConfig(dir, data)
}

// IsConfigPath reports whether p is a unified .gitslice/config.yaml path.
func IsConfigPath(p string) bool {
	return gitslicecfg.IsUnifiedConfigPath(p)
}

type buildFileOptions struct {
	requireHumanReviewForAgents bool
	protectAgentHarness         bool
	agentApproval               *AgentApprovalPolicy
	requireResolvedP0P1         bool
	blockOnChangesRequested     bool
}

func parseAgentApprovalPolicy(cfgLabel, scope string, raw *rawAgentApprovalPolicy, shorthand *int) (*AgentApprovalPolicy, error) {
	prefix := cfgLabel
	if scope != "" {
		prefix = cfgLabel + ": " + scope
	}
	if raw != nil && shorthand != nil {
		return nil, fmt.Errorf("%s: cannot specify both agent_approval and require_agent_approvals", prefix)
	}
	if shorthand != nil {
		if *shorthand < 0 {
			return nil, fmt.Errorf("%s: require_agent_approvals must not be negative", prefix)
		}
		if *shorthand == 0 {
			return nil, nil
		}
		return &AgentApprovalPolicy{
			Require:     *shorthand,
			ModelPolicy: AgentModelPolicyAny,
		}, nil
	}
	if raw == nil {
		return nil, nil
	}
	req := 1
	if raw.Require != nil {
		if *raw.Require < 0 {
			return nil, fmt.Errorf("%s: agent_approval.require must not be negative", prefix)
		}
		req = *raw.Require
	}
	policy := strings.ToLower(strings.TrimSpace(raw.ModelPolicy))
	if policy == "" {
		policy = AgentModelPolicyAny
	}
	switch policy {
	case AgentModelPolicyAny, AgentModelPolicySameFamily, AgentModelPolicyDifferentFamily, AgentModelPolicySpecificFamily:
	default:
		return nil, fmt.Errorf("%s: agent_approval.model_policy %q must be one of any, same_family, different_family, specific_family", prefix, raw.ModelPolicy)
	}
	var families []string
	seen := make(map[string]struct{}, len(raw.ModelFamilies))
	for _, rawFam := range raw.ModelFamilies {
		trimmed := strings.ToLower(strings.TrimSpace(rawFam))
		if !model.IsValidModelFamilyToken(trimmed) {
			return nil, fmt.Errorf("%s: agent_approval.model_families contains invalid family %q", prefix, rawFam)
		}
		norm := model.NormalizeModelFamily(trimmed)
		if !model.IsValidModelFamilyToken(norm) {
			return nil, fmt.Errorf("%s: agent_approval.model_families contains invalid family %q", prefix, rawFam)
		}
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		families = append(families, norm)
	}
	if policy == AgentModelPolicySpecificFamily && len(families) == 0 {
		return nil, fmt.Errorf("%s: agent_approval.model_families is required when model_policy is specific_family", prefix)
	}
	if policy != AgentModelPolicySpecificFamily && len(families) > 0 {
		return nil, fmt.Errorf("%s: agent_approval.model_families is only allowed when model_policy is specific_family", prefix)
	}
	return &AgentApprovalPolicy{
		Require:                   req,
		ModelPolicy:               policy,
		ModelFamilies:             families,
		RequireTrustedAttestation: bool(raw.RequireTrustedAttestation),
	}, nil
}

func buildFile(cleanDir, cfgLabel string, opts buildFileOptions, rawRules []rawRule) (*File, error) {
	out := &File{
		Dir:                         cleanDir,
		RequireHumanReviewForAgents: opts.requireHumanReviewForAgents,
		ProtectAgentHarness:         opts.protectAgentHarness,
		AgentApproval:               opts.agentApproval,
		RequireResolvedP0P1:         opts.requireResolvedP0P1,
		BlockOnChangesRequested:     opts.blockOnChangesRequested,
	}
	for i, r := range rawRules {
		if len(r.Paths) == 0 {
			return nil, fmt.Errorf("%s: rule %d: paths is required", cfgLabel, i+1)
		}
		cleanPaths := make([]string, 0, len(r.Paths))
		for _, rawPattern := range r.Paths {
			p := strings.TrimSpace(rawPattern)
			if p == "" {
				return nil, fmt.Errorf("%s: rule %d: paths must not contain empty patterns", cfgLabel, i+1)
			}
			if strings.ContainsAny(p, "\r\n\x00") {
				return nil, fmt.Errorf("%s: rule %d: pattern %q contains control characters", cfgLabel, i+1, rawPattern)
			}
			if strings.HasPrefix(p, "/") {
				return nil, fmt.Errorf("%s: rule %d: invalid pattern %q (must be relative, without leading /)", cfgLabel, i+1, rawPattern)
			}
			if strings.Contains(p, "..") {
				return nil, fmt.Errorf("%s: rule %d: invalid pattern %q (must not contain ..)", cfgLabel, i+1, rawPattern)
			}
			if !doublestar.ValidatePattern(p) {
				return nil, fmt.Errorf("%s: rule %d: invalid pattern %q", cfgLabel, i+1, rawPattern)
			}
			cleanPaths = append(cleanPaths, p)
		}

		agentApproval, err := parseAgentApprovalPolicy(cfgLabel, fmt.Sprintf("rule %d", i+1), r.AgentApproval, r.RequireAgentApprovals)
		if err != nil {
			return nil, err
		}
		hasNonOwnerGate := agentApproval != nil || bool(r.RequireResolvedP0P1) || bool(r.BlockOnChangesRequested)

		if len(r.Owners) == 0 && !hasNonOwnerGate {
			return nil, fmt.Errorf("%s: rule %d: owners is required", cfgLabel, i+1)
		}
		cleanOwners := make([]string, 0, len(r.Owners))
		seenOwners := make(map[string]struct{}, len(r.Owners))
		for _, rawOwner := range r.Owners {
			o := strings.ToLower(strings.TrimSpace(rawOwner))
			if o == "" {
				return nil, fmt.Errorf("%s: rule %d: owners must not contain empty entries", cfgLabel, i+1)
			}
			if _, ok := seenOwners[o]; ok {
				continue
			}
			seenOwners[o] = struct{}{}
			cleanOwners = append(cleanOwners, o)
		}

		req := 1
		if len(cleanOwners) == 0 {
			req = 0
		}
		if r.Require != nil {
			if *r.Require < 0 {
				return nil, fmt.Errorf("%s: rule %d: require must not be negative", cfgLabel, i+1)
			}
			req = *r.Require
		}
		reqHuman := 0
		if r.RequireHuman != nil {
			if *r.RequireHuman < 0 {
				return nil, fmt.Errorf("%s: rule %d: require_human must not be negative", cfgLabel, i+1)
			}
			reqHuman = *r.RequireHuman
		}
		if len(cleanOwners) == 0 && (req > 0 || reqHuman > 0 || bool(r.RequireHumanReviewForAgents)) {
			return nil, fmt.Errorf("%s: rule %d: owners is required when require, require_human, or require_human_review_for_agents is set", cfgLabel, i+1)
		}

		out.Rules = append(out.Rules, Rule{
			Paths:                       cleanPaths,
			Owners:                      cleanOwners,
			Require:                     req,
			RequireHuman:                reqHuman,
			RequireHumanReviewForAgents: bool(r.RequireHumanReviewForAgents),
			AgentApproval:               agentApproval,
			RequireResolvedP0P1:         bool(r.RequireResolvedP0P1),
			BlockOnChangesRequested:     bool(r.BlockOnChangesRequested),
		})
	}
	return out, nil
}

// Match returns the first rule matching p (an absolute path inside f.Dir).
func (f *File) Match(p string) (Rule, bool) {
	rule, _, ok := f.MatchIndex(p)
	return rule, ok
}

// MatchIndex returns the first rule matching p and its zero-based index in
// f.Rules.
func (f *File) MatchIndex(p string) (Rule, int, bool) {
	if f == nil {
		return Rule{}, -1, false
	}
	cleaned, ok := normalizeFilePath(p)
	if !ok {
		return Rule{}, -1, false
	}
	dir := strings.TrimSuffix(normalizeDir(f.Dir), "/") + "/"
	if !strings.HasPrefix(cleaned, dir) {
		return Rule{}, -1, false
	}
	rel := strings.TrimPrefix(cleaned, dir)
	if rel == "" {
		return Rule{}, -1, false
	}
	for idx, rule := range f.Rules {
		for _, pattern := range rule.Paths {
			if matched, _ := doublestar.Match(pattern, rel); matched {
				return rule, idx, true
			}
		}
	}
	return Rule{}, -1, false
}

// IsAgentHarnessPath reports whether relPath (relative to an owners.yaml folder)
// matches any built-in agent harness protection pattern. Matching is
// case-insensitive so variants like claude.md, Agents.MD, or .Claude/... cannot
// bypass protection on case-insensitive filesystems (macOS/Windows).
func IsAgentHarnessPath(relPath string) bool {
	rel := strings.ToLower(strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(relPath), "\\", "/"), "/"))
	if rel == "" {
		return false
	}
	for _, pattern := range AgentHarnessPatterns {
		if matched, _ := doublestar.Match(strings.ToLower(pattern), rel); matched {
			return true
		}
	}
	return false
}

// IsProtectedAgentHarness reports whether f enables protect_agent_harness and
// p (an absolute path inside f.Dir) matches a protected agent harness path.
func (f *File) IsProtectedAgentHarness(p string) bool {
	if f == nil || !f.ProtectAgentHarness {
		return false
	}
	cleaned, ok := normalizeFilePath(p)
	if !ok {
		return false
	}
	dir := strings.TrimSuffix(normalizeDir(f.Dir), "/") + "/"
	if !strings.HasPrefix(cleaned, dir) {
		return false
	}
	rel := strings.TrimPrefix(cleaned, dir)
	return IsAgentHarnessPath(rel)
}

// ConfigPaths returns the unified config files that could apply to filePath,
// nearest first, walking up to //<account>/.gitslice/config.yaml.
func ConfigPaths(filePath string) []string {
	return gitslicecfg.UnifiedConfigPaths("", filePath)
}

// NewResolver creates a memoized Resolver[*File] that resolves the owners
// section strictly from .gitslice/config.yaml.
func NewResolver(read gitslicecfg.ReadConfigFunc) *gitslicecfg.Resolver[*File] {
	return gitslicecfg.NewSectionResolver(read, ParseConfigForRead)
}

// LookupMatchWithResolver finds the nearest owners file in treeID via resolver
// and returns the matching rule within it (if any).
func LookupMatchWithResolver(ctx context.Context, resolver *gitslicecfg.Resolver[*File], treeID, account, p string) (MatchResult, bool, error) {
	cfgPath, f, exists, err := resolver.Nearest(ctx, treeID, account, p)
	if err != nil || !exists {
		return MatchResult{}, false, err
	}
	rule, idx, matched := f.MatchIndex(p)
	if !matched {
		return MatchResult{}, false, nil
	}
	return MatchResult{
		ConfigPath: cfgPath,
		RuleIndex:  idx,
		Rule:       rule,
	}, true, nil
}

// Lookup finds the owner rule for p. read returns an owners file's content at
// the landed base (ok false when there is none). The nearest file that exists
// decides; a path it has no rule for has none.
func Lookup(p string, read func(configPath string) (data []byte, ok bool, err error)) (Rule, bool, error) {
	m, ok, err := LookupMatch(p, read)
	if err != nil || !ok {
		return Rule{}, false, err
	}
	return m.Rule, true, nil
}

// LookupMatch is like Lookup, returning the config path and rule index of the
// matching rule.
func LookupMatch(p string, read func(configPath string) (data []byte, ok bool, err error)) (MatchResult, bool, error) {
	resolver := NewResolver(func(_ context.Context, _, cfg string) ([]byte, bool, error) {
		return read(cfg)
	})
	return LookupMatchWithResolver(context.Background(), resolver, "", "", p)
}

// ParseGroupRef parses an owner entry of the form "@account/name". It returns
// ("", "", false) when owner is a plain username or malformed.
func ParseGroupRef(owner string) (account, name string, ok bool) {
	owner = strings.ToLower(strings.TrimSpace(owner))
	if !strings.HasPrefix(owner, "@") {
		return "", "", false
	}
	rest := strings.TrimPrefix(owner, "@")
	account, name, found := strings.Cut(rest, "/")
	if !found || account == "" || name == "" || strings.Contains(name, "/") {
		return "", "", false
	}
	return account, name, true
}

func normalizeDir(dir string) string {
	dir = strings.TrimSpace(strings.ReplaceAll(dir, "\\", "/"))
	if dir == "" || dir == "/" {
		return "/"
	}
	return path.Clean("/" + strings.TrimPrefix(dir, "/"))
}

func normalizeFilePath(p string) (string, bool) {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if p == "" {
		return "", false
	}
	cleaned := path.Clean("/" + strings.TrimPrefix(p, "/"))
	if cleaned == "/" || cleaned == "." {
		return "", false
	}
	return cleaned, true
}

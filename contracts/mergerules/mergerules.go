// Package mergerules reads .gitslice/merge.yaml: how a path both a change
// and the new base changed is merged or verified, and which hot files require
// re-checking when they move on the base (fb_3fc4; design/07_conflict_resolution.md).
//
//	version: 1
//	rules:
//	  - paths: ["go.sum", "**/go.sum"]
//	    merge: union
//	  - paths: ["**/pnpm-lock.yaml"]
//	    merge: recheck
//	    recheck: ["lockfile-check"]
//	  - paths: ["**/package-lock.json"]
//	    merge: regenerate
//	    check: "regen-lockfile"
//	    command: "npm install --package-lock-only"
//	    recheck_on_base_change: true
//	  - paths: ["**/*.pb.go"]
//	    merge: newest
//
// Patterns are doublestar globs relative to the folder that holds .gitslice.
// The file nearest the path wins, and in it the first rule that matches.
// Rules are always read from the new base, which has landed, so a change
// cannot set the rules of its own merge.
package mergerules

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gopkg.in/yaml.v3"
)

// Strategy is how a conflicting or hot path is resolved.
type Strategy string

const (
	// AST runs 3-way line merge with AST/structural auto-merge fallback
	// (internal/merge.TryAutoMerge), which is also the implicit default when
	// no rule matches. Optional recheck and recheck_on_base_change fields may
	// require verification checks after merges.
	AST Strategy = "ast"
	// Line runs strict 3-way text merge only, explicitly disabling
	// AST/structural auto-merge for matching paths or an entire folder.
	Line Strategy = "line"
	// Fail never auto-merges when both sides modified the path (not even a
	// clean 3-way line merge), always emitting a conflict.
	Fail Strategy = "fail"
	// Union keeps the lines either side added and drops the lines either
	// side removed (go.sum, other line sets).
	Union Strategy = "union"
	// Newest takes the new base's version: the one that landed last
	// (lockfiles, generated files).
	Newest Strategy = "newest"
	// Ours keeps the change's version when a 3-way text merge conflicts.
	Ours Strategy = "ours"
	// LWW (last-writer-wins) always takes the incoming writer's operation
	// (write or delete) without 3-way merging, so text, binary, add/add, and
	// modify/delete races on matching paths never emit conflicts.
	LWW Strategy = "lww"
	// Recheck never blindly trusts a clean 3-way text merge: overlapping
	// edits still conflict, and even a clean text merge requires verification
	// checks to pass on the post-merge tree before submitting.
	Recheck Strategy = "recheck"
	// Regenerate never trusts a 3-way text merge (even a textually clean one):
	// it starts from the new base's version and regenerates the path via the
	// rule's configured check (on CI) and/or command (locally in gs sync).
	Regenerate Strategy = "regenerate"
)

// ConfigName is the rules file inside a folder's .gitslice directory.
const ConfigName = ".gitslice/merge.yaml"

// Rule is one entry of a rules file.
type Rule struct {
	Paths               []string
	Strategy            Strategy
	Recheck             []string
	Command             string
	Check               string
	RecheckOnBaseChange bool
}

// MatchedRule pairs a matched Rule with the folder Dir whose .gitslice/merge.yaml
// defined it.
type MatchedRule struct {
	Dir  string
	Rule Rule
}

// File is a parsed rules file, for the folder Dir.
type File struct {
	Dir           string
	MergeOnSubmit *bool
	Rules         []Rule
}

type rawRule struct {
	Paths               []string `yaml:"paths"`
	Merge               string   `yaml:"merge"`
	Recheck             []string `yaml:"recheck"`
	Command             string   `yaml:"command"`
	Check               string   `yaml:"check"`
	RecheckOnBaseChange bool     `yaml:"recheck_on_base_change"`
}

type rawFile struct {
	Version       int       `yaml:"version"`
	MergeOnSubmit *bool     `yaml:"merge_on_submit"`
	Rules         []rawRule `yaml:"rules"`
}

type rawUnifiedSection struct {
	MergeOnSubmit *bool     `yaml:"merge_on_submit"`
	Rules         []rawRule `yaml:"rules"`
}

// Parse reads the legacy .gitslice/merge.yaml file of folder dir (such as
// //acme/app; internally /acme/app).
func Parse(dir string, data []byte) (*File, error) {
	var raw rawFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("%s/%s: %w", strings.TrimSuffix(dir, "/"), ConfigName, err)
	}
	if raw.Version != 1 {
		return nil, fmt.Errorf("%s/%s: version must be 1", strings.TrimSuffix(dir, "/"), ConfigName)
	}
	return buildFile(dir, raw.MergeOnSubmit, raw.Rules)
}

// ParseConfig extracts and validates the merge section from a unified
// .gitslice/config.yaml document for folder dir. Returns (nil, false, nil)
// when the merge section is absent.
func ParseConfig(dir string, data []byte) (*File, bool, error) {
	env, err := gitslicecfg.ParseUnifiedEnvelope(data)
	if err != nil {
		return nil, false, err
	}
	if env.Merge == nil {
		return nil, false, nil
	}
	f, err := ParseUnifiedNode(dir, env.Merge)
	if err != nil {
		return nil, false, err
	}
	return f, true, nil
}

// ParseConfigForRead extracts the merge section from a landed .gitslice/config.yaml,
// tolerating legacy version: 1 files so existing repositories can submit version: 2 migrations.
func ParseConfigForRead(dir string, data []byte) (*File, bool, error) {
	env, err := gitslicecfg.ParseUnifiedEnvelopeForRead(data)
	if err != nil {
		return nil, false, err
	}
	if env.Merge == nil {
		return nil, false, nil
	}
	f, err := ParseUnifiedNode(dir, env.Merge)
	if err != nil {
		return nil, false, err
	}
	return f, true, nil
}

// ParseUnifiedNode parses the raw YAML node of the top-level "merge" section
// inside .gitslice/config.yaml. Accepts either a mapping with merge_on_submit
// and rules, or a bare sequence of merge rules.
func ParseUnifiedNode(dir string, node *yaml.Node) (*File, error) {
	cfgLabel := strings.TrimSuffix(dir, "/") + "/" + gitslicecfg.UnifiedConfigPath
	resolved, err := gitslicecfg.CloneNodeWithoutAliases(node)
	if err != nil {
		return nil, fmt.Errorf("%s: merge: %w", cfgLabel, err)
	}
	if resolved == nil || resolved.Kind == 0 {
		return buildFile(dir, nil, nil)
	}
	switch resolved.Kind {
	case yaml.SequenceNode:
		var rules []rawRule
		if err := gitslicecfg.DecodeNodeStrict(resolved, &rules); err != nil {
			return nil, fmt.Errorf("%s: merge: %w", cfgLabel, err)
		}
		return buildFile(dir, nil, rules)
	case yaml.MappingNode:
		var sec rawUnifiedSection
		if err := gitslicecfg.DecodeNodeStrict(resolved, &sec); err != nil {
			return nil, fmt.Errorf("%s: merge: %w", cfgLabel, err)
		}
		return buildFile(dir, sec.MergeOnSubmit, sec.Rules)
	default:
		return nil, fmt.Errorf("%s: merge must be a mapping or list of rules", cfgLabel)
	}
}

// ParseFile parses the merge section from a unified .gitslice/config.yaml.
func ParseFile(configPath string, data []byte) (*File, bool, error) {
	if !gitslicecfg.IsUnifiedConfigPath(configPath) {
		return nil, false, fmt.Errorf("unsupported merge config path %q (use %s)", configPath, gitslicecfg.UnifiedConfigPath)
	}
	dir := gitslicecfg.ConfigDir(configPath, gitslicecfg.UnifiedConfigName)
	return ParseConfig(dir, data)
}

// IsConfigPath reports whether p is a unified .gitslice/config.yaml path.
func IsConfigPath(p string) bool {
	return gitslicecfg.IsUnifiedConfigPath(p)
}

func buildFile(dir string, mergeOnSubmit *bool, rawRules []rawRule) (*File, error) {
	out := &File{Dir: dir}
	if mergeOnSubmit != nil {
		v := *mergeOnSubmit
		out.MergeOnSubmit = &v
	}
	for i, r := range rawRules {
		if len(r.Paths) == 0 {
			return nil, fmt.Errorf("rule %d: paths is required", i+1)
		}
		for _, p := range r.Paths {
			if !doublestar.ValidatePattern(p) || strings.HasPrefix(p, "/") {
				return nil, fmt.Errorf("rule %d: invalid pattern %q (relative globs such as **/go.sum)", i+1, p)
			}
		}
		mergeRaw := strings.TrimSpace(r.Merge)
		cmd := strings.TrimSpace(r.Command)
		chk := strings.TrimSpace(r.Check)
		if strings.ContainsRune(cmd, '\x00') {
			return nil, fmt.Errorf("rule %d: command contains NUL byte", i+1)
		}

		var s Strategy
		switch {
		case mergeRaw == string(AST):
			s = AST
		case mergeRaw == string(Line):
			s = Line
		case mergeRaw == string(Fail):
			s = Fail
		case mergeRaw == string(Union):
			s = Union
		case mergeRaw == string(Newest):
			s = Newest
		case mergeRaw == string(Ours):
			s = Ours
		case mergeRaw == string(LWW):
			s = LWW
		case mergeRaw == string(Recheck):
			s = Recheck
		case mergeRaw == string(Regenerate):
			s = Regenerate
		case strings.HasPrefix(mergeRaw, string(Regenerate)+":"):
			s = Regenerate
			inlineCheck := strings.TrimSpace(strings.TrimPrefix(mergeRaw, string(Regenerate)+":"))
			if inlineCheck == "" {
				return nil, fmt.Errorf("rule %d: merge %q must name a check after regenerate:", i+1, r.Merge)
			}
			if chk != "" && chk != inlineCheck {
				return nil, fmt.Errorf("rule %d: merge %q conflicts with check %q", i+1, r.Merge, chk)
			}
			chk = inlineCheck
		default:
			return nil, fmt.Errorf("rule %d: merge must be ast, line, fail, union, newest, ours, lww, recheck, regenerate, or regenerate:<check>, not %q", i+1, r.Merge)
		}

		if s == Regenerate {
			if cmd == "" && chk == "" {
				return nil, fmt.Errorf("rule %d: merge regenerate requires command, check, or merge: regenerate:<check>", i+1)
			}
		} else {
			if cmd != "" {
				return nil, fmt.Errorf("rule %d: command is only supported with merge: regenerate", i+1)
			}
			if chk != "" {
				return nil, fmt.Errorf("rule %d: check is only supported with merge: regenerate (use recheck: [...] for verification checks)", i+1)
			}
		}

		var recheck []string
		seenRecheck := map[string]struct{}{}
		for _, name := range r.Recheck {
			name = strings.TrimSpace(name)
			if name == "" {
				return nil, fmt.Errorf("rule %d: recheck entries must be non-empty check names", i+1)
			}
			if _, dup := seenRecheck[name]; dup {
				continue
			}
			seenRecheck[name] = struct{}{}
			recheck = append(recheck, name)
		}

		out.Rules = append(out.Rules, Rule{
			Paths:               r.Paths,
			Strategy:            s,
			Recheck:             recheck,
			Command:             cmd,
			Check:               chk,
			RecheckOnBaseChange: r.RecheckOnBaseChange,
		})
	}
	return out, nil
}

// Match returns the strategy of the first rule matching p (an absolute
// slice path inside f.Dir).
func (f *File) Match(p string) (Strategy, bool) {
	rule, ok := f.MatchRule(p)
	if !ok {
		return "", false
	}
	return rule.Strategy, true
}

// MatchRule returns the first rule matching p (an absolute slice path inside
// f.Dir).
func (f *File) MatchRule(p string) (Rule, bool) {
	if f == nil {
		return Rule{}, false
	}
	dir := strings.TrimSuffix(f.Dir, "/") + "/"
	if !strings.HasPrefix(p, dir) {
		return Rule{}, false
	}
	rel := strings.TrimPrefix(p, dir)
	for _, rule := range f.Rules {
		if rule.MatchesRel(rel) {
			return rule, true
		}
	}
	return Rule{}, false
}

// MatchesRel reports whether rel (relative to the rule file's Dir) matches any
// glob in r.Paths.
func (r Rule) MatchesRel(rel string) bool {
	for _, pattern := range r.Paths {
		if ok, _ := doublestar.Match(pattern, rel); ok {
			return true
		}
	}
	return false
}

// HasBaseChangeRecheck reports whether any rule in f sets
// recheck_on_base_change: true.
func (f *File) HasBaseChangeRecheck() bool {
	if f == nil {
		return false
	}
	for _, r := range f.Rules {
		if r.RecheckOnBaseChange {
			return true
		}
	}
	return false
}

// MatchBaseChangeRecheck returns the winning rule in f for p when that rule
// sets recheck_on_base_change: true (first matching rule wins).
func (f *File) MatchBaseChangeRecheck(p string) (Rule, bool) {
	rule, ok := f.MatchRule(p)
	if !ok || !rule.RecheckOnBaseChange {
		return Rule{}, false
	}
	return rule, true
}

// ConfigPaths returns the unified config files that could apply to p, nearest first,
// bounded at //<account>/.gitslice/config.yaml.
func ConfigPaths(p string) []string {
	return gitslicecfg.UnifiedConfigPaths("", p)
}

// NewResolver creates a memoized Resolver[*File] that resolves the merge
// section strictly from .gitslice/config.yaml.
func NewResolver(read gitslicecfg.ReadConfigFunc) *gitslicecfg.Resolver[*File] {
	return gitslicecfg.NewSectionResolver(read, ParseConfigForRead)
}

// LookupWithResolver finds the nearest merge rules file in treeID via resolver
// and returns the strategy matching p (if any).
func LookupWithResolver(ctx context.Context, resolver *gitslicecfg.Resolver[*File], treeID, account, p string) (Strategy, bool, error) {
	m, ok, err := LookupRuleWithResolver(ctx, resolver, treeID, account, p)
	if err != nil || !ok {
		return "", false, err
	}
	return m.Rule.Strategy, true, nil
}

// LookupRuleWithResolver finds the nearest merge rules file in treeID via
// resolver and returns the full matched rule and owning Dir for p (if any).
func LookupRuleWithResolver(ctx context.Context, resolver *gitslicecfg.Resolver[*File], treeID, account, p string) (MatchedRule, bool, error) {
	_, f, exists, err := resolver.Nearest(ctx, treeID, account, p)
	if err != nil || !exists {
		return MatchedRule{}, false, err
	}
	r, matched := f.MatchRule(p)
	if !matched {
		return MatchedRule{}, false, nil
	}
	return MatchedRule{Dir: f.Dir, Rule: r}, true, nil
}

// LookupMergeOnSubmitWithResolver walks candidate folders above p
// (nearest-first, bounded at //<account>), checking .gitslice/config.yaml first
// with legacy .gitslice/merge.yaml fallback, and returns the first explicit
// merge_on_submit setting. ok is false when no ancestor sets merge_on_submit.
func LookupMergeOnSubmitWithResolver(ctx context.Context, resolver *gitslicecfg.Resolver[*File], treeID, account, p string) (enabled bool, ok bool, err error) {
	if resolver == nil {
		return false, false, nil
	}
	for _, dir := range gitslicecfg.FolderSpine(account, p) {
		_, f, exists, loadErr := resolver.ResolveInDir(ctx, treeID, dir)
		if loadErr != nil {
			return false, false, loadErr
		}
		if exists && f != nil && f.MergeOnSubmit != nil {
			return *f.MergeOnSubmit, true, nil
		}
	}
	return false, false, nil
}

// Lookup finds the strategy for p. read returns a rules file's content at
// the new base (ok false when there is none). The nearest file that exists
// decides; a path it has no rule for has none.
func Lookup(p string, read func(configPath string) (data []byte, ok bool, err error)) (Strategy, bool, error) {
	m, ok, err := LookupRule(p, read)
	if err != nil || !ok {
		return "", false, err
	}
	return m.Rule.Strategy, true, nil
}

// LookupRule finds the full matched rule and owning Dir for p.
func LookupRule(p string, read func(configPath string) (data []byte, ok bool, err error)) (MatchedRule, bool, error) {
	resolver := NewResolver(func(_ context.Context, _, cfg string) ([]byte, bool, error) {
		return read(cfg)
	})
	return LookupRuleWithResolver(context.Background(), resolver, "", "", p)
}

// MergeUnion merges three versions of a line set: the new base's lines in
// its order, without the lines the change removed, followed by the lines the
// change added that the new base does not have.
func MergeUnion(base, ours, theirs []byte) []byte {
	baseLines, oursLines, theirsLines := splitLines(base), splitLines(ours), splitLines(theirs)
	inBase := set(baseLines)
	inOurs := set(oursLines)
	inTheirs := set(theirsLines)
	var out []string
	seen := map[string]bool{}
	for _, l := range theirsLines {
		if inBase[l] && !inOurs[l] {
			continue // removed by the change
		}
		if !seen[l] {
			out = append(out, l)
			seen[l] = true
		}
	}
	for _, l := range oursLines {
		if !inBase[l] && !inTheirs[l] && !seen[l] {
			out = append(out, l)
			seen[l] = true
		}
	}
	if len(out) == 0 {
		return []byte{}
	}
	return []byte(strings.Join(out, "\n") + "\n")
}

func splitLines(data []byte) []string {
	text := strings.TrimRight(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func set(lines []string) map[string]bool {
	out := make(map[string]bool, len(lines))
	for _, l := range lines {
		out[l] = true
	}
	return out
}

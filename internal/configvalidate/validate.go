// Package configvalidate validates .gitslice/ configuration files against the
// canonical parsers and proto/config/v1 schemas.
package configvalidate

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gitslice.io/gitslice/internal/agentconfig"
	"gitslice.io/gitslice/internal/automationspec"
	"gitslice.io/gitslice/internal/checks"
	"gitslice.io/gitslice/internal/hooks"
	"gitslice.io/gitslice/internal/mergerules"
	"gitslice.io/gitslice/internal/owners"
	configv1 "gitslice.io/gitslice/proto/config/v1"
	"gopkg.in/yaml.v3"
)

// SchemaVersion is the canonical config schema version reported in responses.
const SchemaVersion = "v1"

// Validation issue codes.
const (
	CodeUnknownField        = "unknown_field"
	CodeSyntaxError         = "syntax_error"
	CodeSchemaError         = "schema_error"
	CodeMissingCheckRef     = "missing_check_ref"
	CodeUnsupportedConfig   = "unsupported_config"
	CodeUnwritableCachePath = "unwritable_cache_path"
)

var (
	unknownFieldPattern = regexp.MustCompile(`field .+ not found in type `)
	yamlErrorPattern    = regexp.MustCompile(`(^|\s)yaml:`)
	yamlLinePattern     = regexp.MustCompile(`\bline (\d+):`)
)

// Options controls validation severity and parsed proto attachment.
type Options struct {
	// Severity sets the severity assigned to discovered validation issues.
	// Defaults to VALIDATION_SEVERITY_ERROR when unspecified. When set to
	// VALIDATION_SEVERITY_WARNING, issues are downgraded to warnings so Valid
	// stays true while WarningCount > 0 and all issues are preserved.
	Severity configv1.ValidationSeverity

	// IncludeParsed attaches the converted proto/config/v1 message to each
	// FileValidationResult when parsing yields a usable document.
	IncludeParsed bool
}

// SupportedConfigNames returns the supported file names inside a .gitslice/ directory.
func SupportedConfigNames() []string {
	return []string{
		"agent.yaml",
		"automations.yaml",
		"checks.yaml",
		"hooks.yaml",
		"owners.yaml",
		"merge.yaml",
	}
}

// KindFromPath detects the ConfigKind of a .gitslice/<name> path.
func KindFromPath(p string) (configv1.ConfigKind, bool) {
	cleaned := cleanSlashPath(p)
	if cleaned == "" || cleaned == "." || cleaned == "/" {
		return configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false
	}
	if path.Base(path.Dir(cleaned)) != ".gitslice" {
		return configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false
	}
	switch path.Base(cleaned) {
	case "agent.yaml":
		return configv1.ConfigKind_CONFIG_KIND_AGENT, true
	case "automations.yaml":
		return configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS, true
	case "checks.yaml":
		return configv1.ConfigKind_CONFIG_KIND_CHECKS, true
	case "hooks.yaml":
		return configv1.ConfigKind_CONFIG_KIND_HOOKS, true
	case "owners.yaml":
		return configv1.ConfigKind_CONFIG_KIND_OWNERS, true
	case "merge.yaml":
		return configv1.ConfigKind_CONFIG_KIND_MERGE, true
	default:
		return configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false
	}
}

// KindName returns the short lowercase name for a ConfigKind.
func KindName(k configv1.ConfigKind) string {
	switch k {
	case configv1.ConfigKind_CONFIG_KIND_AGENT:
		return "agent"
	case configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS:
		return "automations"
	case configv1.ConfigKind_CONFIG_KIND_CHECKS:
		return "checks"
	case configv1.ConfigKind_CONFIG_KIND_HOOKS:
		return "hooks"
	case configv1.ConfigKind_CONFIG_KIND_OWNERS:
		return "owners"
	case configv1.ConfigKind_CONFIG_KIND_MERGE:
		return "merge"
	default:
		return "unknown"
	}
}

// ValidateFile validates a single configuration file. If kind is
// CONFIG_KIND_UNSPECIFIED, the kind is auto-detected from path.
func ValidateFile(p string, kind configv1.ConfigKind, data []byte, opts Options) *configv1.FileValidationResult {
	res, _, _ := validateFileInternal(p, kind, data, opts)
	return res
}

// ValidateRequest validates all files in a ValidateConfigRequest.
func ValidateRequest(req *configv1.ValidateConfigRequest, includeParsed bool) *configv1.ValidateConfigResponse {
	if req == nil {
		return ValidateFiles(nil, Options{IncludeParsed: includeParsed})
	}
	return ValidateFiles(req.GetFiles(), Options{
		Severity:      req.GetSeverity(),
		IncludeParsed: includeParsed,
	})
}

// ValidateFiles validates every supplied configuration file in deterministic
// sorted-path order and runs cross-file checks within each folder.
func ValidateFiles(files []*configv1.ConfigFileInput, opts Options) *configv1.ValidateConfigResponse {
	sev := effectiveSeverity(opts.Severity)

	ordered := make([]*configv1.ConfigFileInput, 0, len(files))
	for _, f := range files {
		if f != nil {
			ordered = append(ordered, f)
		}
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].GetPath() < ordered[j].GetPath()
	})

	type folderBundle struct {
		autoResult   *configv1.FileValidationResult
		autoFile     *automationspec.File
		checksPath   string
		checksFile   *checks.File
		checksParsed bool
	}

	results := make([]*configv1.FileValidationResult, 0, len(ordered))
	folders := make(map[string]*folderBundle)
	var folderOrder []string
	ensureFolder := func(dir string) *folderBundle {
		b, ok := folders[dir]
		if !ok {
			b = &folderBundle{}
			folders[dir] = b
			folderOrder = append(folderOrder, dir)
		}
		return b
	}

	for _, input := range ordered {
		res, autoFile, checksFile := validateFileInternal(input.GetPath(), input.GetKind(), input.GetContent(), opts)
		results = append(results, res)

		dir := folderFromConfigPath(input.GetPath())
		switch res.GetKind() {
		case configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS:
			if autoFile != nil {
				b := ensureFolder(dir)
				b.autoResult = res
				b.autoFile = autoFile
			}
		case configv1.ConfigKind_CONFIG_KIND_CHECKS:
			if checksFile != nil {
				b := ensureFolder(dir)
				b.checksPath = input.GetPath()
				b.checksFile = checksFile
				b.checksParsed = true
			}
		}
	}

	// Cross-file validation: within each folder containing both automations.yaml
	// and checks.yaml, ensure every action.check (and step check) reference in
	// automations.yaml exists in that folder's checks.yaml.
	sort.Strings(folderOrder)
	for _, dir := range folderOrder {
		b := folders[dir]
		if b.autoFile == nil || !b.checksParsed || b.checksFile == nil {
			continue
		}
		knownChecks := make(map[string]bool, len(b.checksFile.Checks)+len(b.checksFile.Problems))
		for name := range b.checksFile.Checks {
			knownChecks[name] = true
		}
		for _, prob := range b.checksFile.Problems {
			if prob.Name != "" {
				knownChecks[prob.Name] = true
			}
		}

		autoNames := make([]string, 0, len(b.autoFile.Automations))
		for name := range b.autoFile.Automations {
			autoNames = append(autoNames, name)
		}
		sort.Strings(autoNames)

		for _, autoName := range autoNames {
			auto := b.autoFile.Automations[autoName]
			missingRefs := collectMissingCheckRefs(auto.Action, knownChecks)
			for _, ref := range missingRefs {
				msg := fmt.Sprintf("automation %s references check %q, which is not defined in %s", autoName, ref.checkName, b.checksPath)
				if ref.stepID != "" {
					msg = fmt.Sprintf("automation %s step %s references check %q, which is not defined in %s", autoName, ref.stepID, ref.checkName, b.checksPath)
				}
				issue := &configv1.ValidationIssue{
					Path:     b.autoResult.GetPath(),
					Kind:     configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS,
					Entry:    autoName,
					Code:     CodeMissingCheckRef,
					Severity: sev,
					Message:  msg,
				}
				b.autoResult.Issues = append(b.autoResult.Issues, issue)
				if sev == configv1.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
					b.autoResult.Valid = false
				}
			}
		}
	}

	resp := &configv1.ValidateConfigResponse{
		SchemaVersion: SchemaVersion,
		Files:         results,
	}
	for _, res := range results {
		for _, issue := range res.GetIssues() {
			resp.Issues = append(resp.Issues, issue)
			switch issue.GetSeverity() {
			case configv1.ValidationSeverity_VALIDATION_SEVERITY_WARNING:
				resp.WarningCount++
			default:
				resp.ErrorCount++
			}
		}
	}
	resp.Valid = resp.ErrorCount == 0
	return resp
}

type missingCheckRef struct {
	checkName string
	stepID    string
}

func collectMissingCheckRefs(act automationspec.Action, knownChecks map[string]bool) []missingCheckRef {
	var missing []missingCheckRef
	seen := make(map[string]bool)
	record := func(checkName, stepID string) {
		if knownChecks[checkName] || seen[checkName] {
			return
		}
		seen[checkName] = true
		missing = append(missing, missingCheckRef{checkName: checkName, stepID: stepID})
	}
	for _, name := range act.Check {
		record(name, "")
	}
	for _, step := range act.Steps {
		for _, name := range step.Action.Check {
			record(name, step.ID)
		}
	}
	return missing
}

// DetectStandaloneTemplate reports whether p and data look like a standalone
// reusable automation template YAML file outside .gitslice/ (top-level version
// and action keys, without automations/checks/owners/rules).
func DetectStandaloneTemplate(p string, data []byte) bool {
	cleaned := cleanSlashPath(p)
	if cleaned == "" || cleaned == "." || cleaned == "/" {
		return false
	}
	ext := strings.ToLower(path.Ext(cleaned))
	if ext != ".yaml" && ext != ".yml" {
		return false
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == ".gitslice" {
			return false
		}
	}
	var top map[string]any
	if err := yaml.Unmarshal(data, &top); err != nil || len(top) == 0 {
		return false
	}
	if _, hasVersion := top["version"]; !hasVersion {
		return false
	}
	if _, hasAction := top["action"]; !hasAction {
		return false
	}
	for _, nonTemplate := range []string{"automations", "checks", "hooks", "owners", "rules"} {
		if _, exists := top[nonTemplate]; exists {
			return false
		}
	}
	return true
}

// ValidateTemplateFile validates a standalone reusable automation template YAML
// file outside .gitslice/.
func ValidateTemplateFile(p string, data []byte, opts Options) *configv1.FileValidationResult {
	sev := effectiveSeverity(opts.Severity)
	res := &configv1.FileValidationResult{
		Path:  p,
		Kind:  configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS,
		Valid: true,
	}
	name := strings.TrimSuffix(path.Base(cleanSlashPath(p)), path.Ext(cleanSlashPath(p)))
	if name == "" || name == "." || name == "/" {
		name = "template"
	}
	tmpl, err := automationspec.ParseTemplate(data)
	if err != nil {
		res.Issues = append(res.Issues, &configv1.ValidationIssue{
			Path:     p,
			Kind:     configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS,
			Entry:    name,
			Code:     classifyErrorCode(err.Error()),
			Severity: sev,
			Message:  err.Error(),
			Line:     extractLine(err.Error()),
		})
		if sev == configv1.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
			res.Valid = false
		}
		return res
	}
	res.Entries = []string{name}
	res.EntryCount = 1
	checkBashCacheWarnings(p, configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS, name, tmpl, res)
	if opts.IncludeParsed {
		res.Parsed = &configv1.FileValidationResult_Automations{
			Automations: AutomationsToProto(&automationspec.File{
				Version:     1,
				Automations: map[string]automationspec.Automation{name: tmpl},
			}),
		}
	}
	return res
}

func checkBashCacheWarnings(p string, kind configv1.ConfigKind, entry string, auto automationspec.Automation, res *configv1.FileValidationResult) {
	checkBash := func(prefix string, b *automationspec.BashAction) {
		if b == nil || len(b.RunsOn) > 0 {
			return
		}
		for _, c := range b.Cache {
			for _, cp := range c.Paths {
				cleaned := path.Clean(strings.TrimSpace(cp))
				if cleaned == "/root" || strings.HasPrefix(cleaned, "/root/") {
					res.Issues = append(res.Issues, &configv1.ValidationIssue{
						Path:     p,
						Kind:     kind,
						Entry:    entry,
						Code:     CodeUnwritableCachePath,
						Severity: configv1.ValidationSeverity_VALIDATION_SEVERITY_WARNING,
						Message:  fmt.Sprintf("%s: cache path %q is under /root, which is not writable by the container runner user (HOME=/home/runner); use a workspace-relative path such as .cache/... or /home/runner/.cache/...", prefix, cp),
					})
				}
			}
		}
	}
	checkBash("automation "+entry, auto.Action.Bash)
	for _, st := range auto.Action.Steps {
		checkBash(fmt.Sprintf("automation %s: step %s", entry, st.ID), st.Action.Bash)
	}
}

func validateFileInternal(p string, kind configv1.ConfigKind, data []byte, opts Options) (*configv1.FileValidationResult, *automationspec.File, *checks.File) {
	sev := effectiveSeverity(opts.Severity)
	if kind == configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED {
		if detected, ok := KindFromPath(p); ok {
			kind = detected
		} else if DetectStandaloneTemplate(p, data) {
			return ValidateTemplateFile(p, data, opts), nil, nil
		}
	}

	res := &configv1.FileValidationResult{
		Path:  p,
		Kind:  kind,
		Valid: true,
	}

	addIssue := func(entry, msg string) {
		issue := &configv1.ValidationIssue{
			Path:     p,
			Kind:     kind,
			Entry:    entry,
			Code:     classifyErrorCode(msg),
			Severity: sev,
			Message:  msg,
			Line:     extractLine(msg),
		}
		res.Issues = append(res.Issues, issue)
		if sev == configv1.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
			res.Valid = false
		}
	}

	switch kind {
	case configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS:
		parsed, problems, err := automationspec.ParsePartial(data)
		if err != nil {
			addIssue("", err.Error())
			return res, nil, nil
		}
		for _, prob := range problems {
			addIssue(prob.Name, prob.Message)
		}
		if parsed != nil {
			entries := make([]string, 0, len(parsed.Automations))
			for name := range parsed.Automations {
				entries = append(entries, name)
			}
			sort.Strings(entries)
			for _, name := range entries {
				checkBashCacheWarnings(p, kind, name, parsed.Automations[name], res)
			}
			res.Entries = entries
			res.EntryCount = int32(len(entries))
			if opts.IncludeParsed {
				res.Parsed = &configv1.FileValidationResult_Automations{
					Automations: AutomationsToProto(parsed),
				}
			}
		}
		return res, parsed, nil

	case configv1.ConfigKind_CONFIG_KIND_CHECKS:
		parsed, problems, err := checks.ParsePartial(data)
		if err != nil {
			addIssue("", err.Error())
			return res, nil, nil
		}
		for _, prob := range problems {
			addIssue(prob.Name, prob.Message)
		}
		if parsed != nil {
			entries := make([]string, 0, len(parsed.Checks))
			for name := range parsed.Checks {
				entries = append(entries, name)
			}
			sort.Strings(entries)
			res.Entries = entries
			res.EntryCount = int32(len(entries))
			if opts.IncludeParsed {
				res.Parsed = &configv1.FileValidationResult_Checks{
					Checks: ChecksToProto(parsed),
				}
			}
		}
		return res, nil, parsed

	case configv1.ConfigKind_CONFIG_KIND_OWNERS:
		folder := folderFromConfigPath(p)
		parsed, err := owners.Parse(folder, data)
		if err != nil {
			addIssue("", err.Error())
			return res, nil, nil
		}
		if parsed != nil {
			entries := make([]string, 0, len(parsed.Rules))
			for _, rule := range parsed.Rules {
				entries = append(entries, strings.Join(rule.Paths, ", "))
			}
			res.Entries = entries
			res.EntryCount = int32(len(entries))
			if opts.IncludeParsed {
				res.Parsed = &configv1.FileValidationResult_Owners{
					Owners: OwnersToProto(parsed),
				}
			}
		}
		return res, nil, nil

	case configv1.ConfigKind_CONFIG_KIND_MERGE:
		folder := folderFromConfigPath(p)
		parsed, err := mergerules.Parse(folder, data)
		if err != nil {
			addIssue("", err.Error())
			return res, nil, nil
		}
		if parsed != nil {
			entries := make([]string, 0, len(parsed.Rules))
			for _, rule := range parsed.Rules {
				entries = append(entries, strings.Join(rule.Paths, ", "))
			}
			res.Entries = entries
			res.EntryCount = int32(len(entries))
			if opts.IncludeParsed {
				res.Parsed = &configv1.FileValidationResult_Merge{
					Merge: MergeToProto(parsed),
				}
			}
		}
		return res, nil, nil

	case configv1.ConfigKind_CONFIG_KIND_HOOKS:
		folder := folderFromConfigPath(p)
		parsed, err := hooks.Parse(folder, data)
		if err != nil {
			addIssue("", err.Error())
			return res, nil, nil
		}
		if parsed != nil {
			entries := make([]string, 0, len(parsed.Hooks))
			for _, h := range parsed.Hooks {
				entries = append(entries, h.Name)
			}
			res.Entries = entries
			res.EntryCount = int32(len(entries))
			if opts.IncludeParsed {
				res.Parsed = &configv1.FileValidationResult_Hooks{
					Hooks: HooksToProto(parsed),
				}
			}
		}
		return res, nil, nil

	case configv1.ConfigKind_CONFIG_KIND_AGENT:
		folder := folderFromConfigPath(p)
		parsed, err := agentconfig.Parse(folder, data)
		if err != nil {
			addIssue("", err.Error())
			return res, nil, nil
		}
		if parsed != nil {
			var entries []string
			for _, g := range parsed.Guides {
				entries = append(entries, "guide:"+g)
			}
			for _, v := range parsed.Verify {
				label := v.Name
				if label == "" {
					label = v.Run
				}
				entries = append(entries, "verify:"+label)
			}
			for _, s := range parsed.Skills {
				entries = append(entries, "skill:"+s)
			}
			for _, h := range parsed.Harnesses {
				entries = append(entries, "harness:"+h)
			}
			if parsed.MCP != nil {
				entries = append(entries, "mcp")
			}
			res.Entries = entries
			res.EntryCount = int32(len(entries))
			if opts.IncludeParsed {
				res.Parsed = &configv1.FileValidationResult_Agent{
					Agent: AgentToProto(parsed),
				}
			}
		}
		return res, nil, nil

	default:
		issue := &configv1.ValidationIssue{
			Path:     p,
			Kind:     kind,
			Code:     CodeUnsupportedConfig,
			Severity: sev,
			Message:  fmt.Sprintf("unsupported config file %q (supported under .gitslice/: %s)", p, strings.Join(SupportedConfigNames(), ", ")),
		}
		res.Issues = append(res.Issues, issue)
		if sev == configv1.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
			res.Valid = false
		}
		return res, nil, nil
	}
}

func effectiveSeverity(s configv1.ValidationSeverity) configv1.ValidationSeverity {
	if s == configv1.ValidationSeverity_VALIDATION_SEVERITY_WARNING {
		return configv1.ValidationSeverity_VALIDATION_SEVERITY_WARNING
	}
	return configv1.ValidationSeverity_VALIDATION_SEVERITY_ERROR
}

func classifyErrorCode(msg string) string {
	if unknownFieldPattern.MatchString(msg) {
		return CodeUnknownField
	}
	lower := strings.ToLower(msg)
	if yamlErrorPattern.MatchString(lower) ||
		strings.Contains(lower, "unmarshal") ||
		strings.Contains(lower, "yaml alias") ||
		strings.Contains(lower, "yaml node count") ||
		strings.HasSuffix(msg, ": EOF") ||
		strings.TrimSpace(msg) == "EOF" {
		return CodeSyntaxError
	}
	return CodeSchemaError
}

func extractLine(msg string) int32 {
	m := yamlLinePattern.FindStringSubmatch(msg)
	if len(m) != 2 {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n <= 0 {
		return 0
	}
	return int32(n)
}

func cleanSlashPath(p string) string {
	trimmed := strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if trimmed == "" {
		return ""
	}
	return path.Clean(trimmed)
}

func folderFromConfigPath(p string) string {
	cleaned := cleanSlashPath(p)
	if cleaned == "" || cleaned == "." || cleaned == "/" {
		return "/"
	}
	parent := path.Dir(cleaned)
	if path.Base(parent) == ".gitslice" {
		folder := path.Dir(parent)
		if folder == "." || folder == "/" || folder == "" {
			return "/"
		}
		return "/" + strings.TrimPrefix(folder, "/")
	}
	if parent == "." || parent == "/" || parent == "" {
		return "/"
	}
	return "/" + strings.TrimPrefix(parent, "/")
}

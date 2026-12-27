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

	"gitslice.io/gitslice/contracts/agentconfig"
	"gitslice.io/gitslice/contracts/automationspec"
	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/contracts/fileschema"
	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/contracts/hooks"
	"gitslice.io/gitslice/contracts/mergerules"
	"gitslice.io/gitslice/contracts/owners"
	"gitslice.io/gitslice/contracts/slicemanifest"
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
		"config.yaml",
		"slices/<slice>.yaml",
	}
}

// KindFromPath detects the ConfigKind of a supported .gitslice/ config path.
func KindFromPath(p string) (configv1.ConfigKind, bool) {
	cleaned := cleanSlashPath(p)
	if cleaned == "" || cleaned == "." || cleaned == "/" {
		return configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false
	}
	if slicemanifest.IsManifestPath(cleaned) {
		return configv1.ConfigKind_CONFIG_KIND_SLICE, true
	}
	if gitslicecfg.IsAutomationSplitPath(cleaned) || gitslicecfg.IsWorkflowPath(cleaned) {
		return configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS, true
	}
	if path.Base(path.Dir(cleaned)) != ".gitslice" {
		return configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false
	}
	if path.Base(cleaned) == "config.yaml" {
		return configv1.ConfigKind_CONFIG_KIND_CONFIG, true
	}
	return configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false
}

// KindName returns the short lowercase name for a ConfigKind.
func KindName(k configv1.ConfigKind) string {
	switch k {
	case configv1.ConfigKind_CONFIG_KIND_CONFIG:
		return "config"
	case configv1.ConfigKind_CONFIG_KIND_AGENT:
		return "agent"
	case configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS:
		return "automations"
	case configv1.ConfigKind_CONFIG_KIND_CACHE:
		return "cache"
	case configv1.ConfigKind_CONFIG_KIND_HOOKS:
		return "hooks"
	case configv1.ConfigKind_CONFIG_KIND_OWNERS:
		return "owners"
	case configv1.ConfigKind_CONFIG_KIND_MERGE:
		return "merge"
	case configv1.ConfigKind_CONFIG_KIND_SLICE:
		return "slice"
	default:
		return "unknown"
	}
}

// ValidateFile validates a single configuration file. If kind is
// CONFIG_KIND_UNSPECIFIED, the kind is auto-detected from path.
func ValidateFile(p string, kind configv1.ConfigKind, data []byte, opts Options) *configv1.FileValidationResult {
	return validateFileInternalWithBase(p, kind, data, opts, nil)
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
// sorted-path order.
func ValidateFiles(files []*configv1.ConfigFileInput, opts Options) *configv1.ValidateConfigResponse {
	ordered := make([]*configv1.ConfigFileInput, 0, len(files))
	for _, f := range files {
		if f != nil {
			ordered = append(ordered, f)
		}
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].GetPath() < ordered[j].GetPath()
	})

	// Pre-extract defaults and services from each folder's .gitslice/config.yaml
	// so sibling .gitslice/automations/*.yaml split files can reference shared
	// services and inherit folder-level defaults.
	baseByFolder := map[string]*automationspec.File{}
	for _, input := range ordered {
		kind := input.GetKind()
		if kind == configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED {
			if detected, ok := KindFromPath(input.GetPath()); ok {
				kind = detected
			}
		}
		if kind != configv1.ConfigKind_CONFIG_KIND_CONFIG {
			continue
		}
		if parsed, _, present, perr := automationspec.ParseConfigPartial(input.GetContent()); perr == nil && present && parsed != nil {
			baseByFolder[gitsliceFolderKey(input.GetPath())] = parsed
		}
	}

	results := make([]*configv1.FileValidationResult, 0, len(ordered))
	// Track automation/workflow IDs per folder across config.yaml,
	// automations/*.yaml, and workflows/*.yaml to catch cross-file duplicates.
	folderDefs := map[string]map[string]string{}
	sev := effectiveSeverity(opts.Severity)
	for _, input := range ordered {
		folderKey := gitsliceFolderKey(input.GetPath())
		res := validateFileInternalWithBase(input.GetPath(), input.GetKind(), input.GetContent(), opts, baseByFolder[folderKey])
		var localNames []string
		switch res.GetKind() {
		case configv1.ConfigKind_CONFIG_KIND_CONFIG:
			for _, e := range res.GetEntries() {
				if name, ok := strings.CutPrefix(e, "check:"); ok {
					localNames = append(localNames, name)
				} else if name, ok := strings.CutPrefix(e, "automation:"); ok {
					localNames = append(localNames, name)
				}
			}
		case configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS:
			localNames = append(localNames, res.GetEntries()...)
		}
		if len(localNames) > 0 {
			defs := folderDefs[folderKey]
			if defs == nil {
				defs = map[string]string{}
				folderDefs[folderKey] = defs
			}
			for _, name := range localNames {
				if prevPath, dup := defs[name]; dup {
					res.Issues = append(res.Issues, &configv1.ValidationIssue{
						Path:     input.GetPath(),
						Kind:     res.GetKind(),
						Entry:    name,
						Code:     CodeSchemaError,
						Severity: sev,
						Message:  fmt.Sprintf("automation %s: duplicate definition in %s and %s; disabled until resolved", name, prevPath, input.GetPath()),
					})
					if sev == configv1.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
						res.Valid = false
					}
				} else {
					defs[name] = input.GetPath()
				}
			}
		}
		results = append(results, res)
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

func gitsliceFolderKey(p string) string {
	cleaned := cleanSlashPath(p)
	if gitslicecfg.IsAutomationSplitPath(cleaned) || gitslicecfg.IsWorkflowPath(cleaned) {
		return folderFromConfigPath(path.Dir(cleaned))
	}
	return folderFromConfigPath(cleaned)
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
	for _, nonTemplate := range []string{"automations", "checks", "hooks", "mounts", "owners", "rules", "merge", "cache", "agent", "schemas"} {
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
		msg := err.Error()
		code := classifyErrorCode(msg)
		if code == CodeUnknownField {
			msg = annotateUnknownFieldMessage(msg)
		}
		res.Issues = append(res.Issues, &configv1.ValidationIssue{
			Path:     p,
			Kind:     configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS,
			Entry:    name,
			Code:     code,
			Severity: sev,
			Message:  msg,
			Line:     extractLine(msg),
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

func validateFileInternalWithBase(p string, kind configv1.ConfigKind, data []byte, opts Options, base *automationspec.File) *configv1.FileValidationResult {
	sev := effectiveSeverity(opts.Severity)
	if kind == configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED {
		if detected, ok := KindFromPath(p); ok {
			kind = detected
		} else if DetectStandaloneTemplate(p, data) {
			return ValidateTemplateFile(p, data, opts)
		}
	}

	res := &configv1.FileValidationResult{
		Path:  p,
		Kind:  kind,
		Valid: true,
	}

	addIssue := func(entry, msg string) {
		code := classifyErrorCode(msg)
		if code == CodeUnknownField {
			msg = annotateUnknownFieldMessage(msg)
		}
		issue := &configv1.ValidationIssue{
			Path:     p,
			Kind:     kind,
			Entry:    entry,
			Code:     code,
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
	case configv1.ConfigKind_CONFIG_KIND_CONFIG:
		env, err := gitslicecfg.ParseUnifiedEnvelope(data)
		if err != nil {
			addIssue("", err.Error())
			return res
		}
		folder := folderFromConfigPath(p)
		cfgProto := &configv1.ConfigFile{
			Version: 1,
			Dir:     folder,
		}
		var entries []string

		if env.Owners != nil {
			parsed, perr := owners.ParseUnifiedNode(folder, env.Owners)
			if perr != nil {
				addIssue(gitslicecfg.SectionOwners, perr.Error())
			} else if parsed != nil {
				cfgProto.Owners = OwnersSectionToProto(parsed)
				if len(parsed.Rules) == 0 {
					entries = append(entries, "owners")
				} else {
					for _, rule := range parsed.Rules {
						entries = append(entries, "owners:"+strings.Join(rule.Paths, ", "))
					}
				}
			}
		}

		if env.Merge != nil {
			parsed, perr := mergerules.ParseUnifiedNode(folder, env.Merge)
			if perr != nil {
				addIssue(gitslicecfg.SectionMerge, perr.Error())
			} else if parsed != nil {
				cfgProto.Merge = MergeSectionToProto(parsed)
				if parsed.MergeOnSubmit != nil {
					entries = append(entries, fmt.Sprintf("merge:merge_on_submit=%t", *parsed.MergeOnSubmit))
				}
				for _, rule := range parsed.Rules {
					entries = append(entries, "merge:"+strings.Join(rule.Paths, ", "))
				}
			}
		}

		if env.Cache != nil {
			parsed, perr := cachecfg.ParseUnifiedNode(folder, env.Cache)
			if perr != nil {
				addIssue(gitslicecfg.SectionCache, perr.Error())
			} else if parsed != nil {
				cfgProto.Cache = CacheSectionToProto(parsed)
				for _, m := range parsed.Mounts {
					entries = append(entries, "cache:"+m.Name)
				}
			}
		}

		if env.Hooks != nil {
			parsed, perr := hooks.ParseUnifiedNode(folder, env.Hooks)
			if perr != nil {
				addIssue(gitslicecfg.SectionHooks, perr.Error())
			} else if parsed != nil {
				cfgProto.Hooks = HooksToProto(parsed).GetHooks()
				for _, h := range parsed.Hooks {
					entries = append(entries, "hook:"+h.Name)
				}
			}
		}

		if env.Agent != nil {
			parsed, perr := agentconfig.ParseUnifiedNode(folder, env.Agent)
			if perr != nil {
				addIssue(gitslicecfg.SectionAgent, perr.Error())
			} else if parsed != nil {
				cfgProto.Agent = AgentSectionToProto(parsed)
				for _, g := range parsed.Guides {
					entries = append(entries, "agent:guide:"+g)
				}
				for _, v := range parsed.Verify {
					label := v.Name
					if label == "" {
						label = v.Run
					}
					entries = append(entries, "agent:verify:"+label)
				}
				for _, s := range parsed.Skills {
					entries = append(entries, "agent:skill:"+s)
				}
				for _, h := range parsed.Harnesses {
					entries = append(entries, "agent:harness:"+h)
				}
				if parsed.MCP != nil {
					entries = append(entries, "agent:mcp")
				}
			}
		}

		if env.Schemas != nil {
			parsed, perr := fileschema.ParseUnifiedNode(env.Schemas)
			if perr != nil {
				addIssue(gitslicecfg.SectionSchemas, perr.Error())
			} else if parsed != nil {
				cfgProto.Schemas = SchemasSectionToProto(parsed)
				for _, rule := range parsed.Rules {
					entries = append(entries, "schema:"+strings.Join(rule.Paths, ", "))
				}
			}
		}

		parsedAuto, checkNames, probs, autoPresent, autoErr := automationspec.ParseUnifiedSectionsSplit(
			env.Defaults, env.Services, env.Checks, env.Automations,
		)
		if autoErr != nil {
			addIssue(gitslicecfg.SectionAutomations, autoErr.Error())
		} else if autoPresent {
			for _, prob := range probs {
				addIssue(prob.Name, prob.Message)
			}
			if parsedAuto != nil {
				cfgProto.Defaults = automationDefaultsToProto(parsedAuto.Defaults)
				cfgProto.Services = servicesToProto(parsedAuto.Services)
				var sortedChecks, sortedAutos []string
				for name := range parsedAuto.Automations {
					if checkNames[name] {
						sortedChecks = append(sortedChecks, name)
					} else {
						sortedAutos = append(sortedAutos, name)
					}
				}
				sort.Strings(sortedChecks)
				sort.Strings(sortedAutos)
				if len(sortedChecks) > 0 {
					cfgProto.Checks = make(map[string]*configv1.Automation, len(sortedChecks))
					for _, name := range sortedChecks {
						auto := parsedAuto.Automations[name]
						checkBashCacheWarnings(p, kind, name, auto, res)
						entries = append(entries, "check:"+name)
						cfgProto.Checks[name] = automationToProto(auto)
					}
				}
				if len(sortedAutos) > 0 {
					cfgProto.Automations = make(map[string]*configv1.Automation, len(sortedAutos))
					for _, name := range sortedAutos {
						auto := parsedAuto.Automations[name]
						checkBashCacheWarnings(p, kind, name, auto, res)
						entries = append(entries, "automation:"+name)
						cfgProto.Automations[name] = automationToProto(auto)
					}
				}
			}
		}

		res.Entries = entries
		res.EntryCount = int32(len(entries))
		if opts.IncludeParsed {
			res.Parsed = &configv1.FileValidationResult_Config{
				Config: cfgProto,
			}
		}
		return res

	case configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS:
		var (
			parsed   *automationspec.File
			problems []automationspec.AutomationProblem
			err      error
		)
		switch {
		case gitslicecfg.IsAutomationSplitPath(p):
			parsed, problems, err = automationspec.ParseSplitPartialWithBase(gitslicecfg.AutomationSplitName(p), data, base)
		case gitslicecfg.IsWorkflowPath(p):
			parsed, problems, err = automationspec.ParseWorkflowPartial(gitslicecfg.WorkflowName(p), data)
		default:
			return unsupportedConfigResult(res, p, kind, sev)
		}
		if err != nil {
			addIssue("", err.Error())
			return res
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
		return res

	case configv1.ConfigKind_CONFIG_KIND_SLICE:
		cleaned := cleanSlashPath(p)
		acct, slug, ok := slicemanifest.ParseManifestPath(cleaned)
		if !ok {
			slug = strings.ToLower(strings.TrimSuffix(path.Base(cleaned), ".yaml"))
		}
		parsed, err := slicemanifest.Parse(acct, slug, data)
		if err != nil {
			addIssue("", err.Error())
			return res
		}
		if parsed != nil {
			entries := make([]string, 0, len(parsed.Paths)+1)
			entries = append(entries, parsed.Paths...)
			if parsed.Mirror != nil {
				entries = append(entries, "mirror:"+parsed.Mirror.URL)
			}
			res.Entries = entries
			res.EntryCount = int32(len(entries))
			if opts.IncludeParsed {
				res.Parsed = &configv1.FileValidationResult_Slice{
					Slice: SliceManifestToProto(parsed),
				}
			}
		}
		return res

	default:
		return unsupportedConfigResult(res, p, kind, sev)
	}
}

func unsupportedConfigResult(res *configv1.FileValidationResult, p string, kind configv1.ConfigKind, sev configv1.ValidationSeverity) *configv1.FileValidationResult {
	msg := fmt.Sprintf("unsupported config file %q (supported under .gitslice/: %s, automations/*.yaml, workflows/*.yaml)", p, strings.Join(SupportedConfigNames(), ", "))
	if IsLegacyStandaloneConfigPath(p) {
		msg = fmt.Sprintf("legacy standalone config file %q is no longer supported; consolidate into .gitslice/config.yaml (supported under .gitslice/: %s, automations/*.yaml, workflows/*.yaml)", p, strings.Join(SupportedConfigNames(), ", "))
	}
	issue := &configv1.ValidationIssue{
		Path:     p,
		Kind:     kind,
		Code:     CodeUnsupportedConfig,
		Severity: sev,
		Message:  msg,
	}
	res.Issues = append(res.Issues, issue)
	if sev == configv1.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
		res.Valid = false
	}
	return res
}

// IsLegacyStandaloneConfigPath reports whether p names a retired standalone
// .gitslice/{automations,checks,owners,merge,cache,hooks,agent,schemas}.yaml file.
func IsLegacyStandaloneConfigPath(p string) bool {
	cleaned := cleanSlashPath(p)
	if path.Base(path.Dir(cleaned)) != ".gitslice" {
		return false
	}
	switch path.Base(cleaned) {
	case "automations.yaml", "checks.yaml", "owners.yaml", "merge.yaml", "cache.yaml", "hooks.yaml", "agent.yaml", "schemas.yaml":
		return true
	default:
		return false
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

var unknownFieldDetailPattern = regexp.MustCompile(`field ([^\s]+) not found in type ([^\s;,\n]+)`)

func annotateUnknownFieldMessage(msg string) string {
	matches := unknownFieldDetailPattern.FindStringSubmatch(msg)
	if len(matches) != 3 {
		return msg
	}
	field := strings.ToLower(strings.Trim(matches[1], `"'`))
	typeName := strings.ToLower(strings.Trim(matches[2], `"'`))
	hint := unknownFieldHint(field, typeName)
	if hint == "" || strings.Contains(msg, hint) {
		return msg
	}
	return msg + " (" + hint + ")"
}

func unknownFieldHint(field, typeName string) string {
	switch field {
	case "collapse_queued", "collapse-queued", "cancel_in_progress", "cancel-in-progress", "cancel_superseded", "cancel-superseded", "serial":
		return "hint: use concurrency: cancel-superseded | collapse-queued | serial | parallel"
	case "runs-on":
		return "hint: use runs_on (with underscore)"
	case "working-dir", "working_directory", "workdir":
		return "hint: use working_dir"
	case "timeout_minutes", "timeout-minutes":
		return "hint: use timeout (e.g. \"20m\")"
	case "needs", "depends_on", "depends-on":
		return "hint: compose sequential stages with action.steps"
	case "if":
		if strings.Contains(typeName, "rawautomation") {
			return "hint: use paths/changes filters at automation level, or step-level if:"
		}
	}
	return ""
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

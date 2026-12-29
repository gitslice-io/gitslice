// Package configvalidate validates v2 .gitslice/ configuration files,
// standalone workflows, reusable templates, and slice manifests against the
// canonical parsers and proto/config/v2 schemas.
package configvalidate

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gitslice.io/gitslice/contracts/agentconfig"
	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/contracts/fileschema"
	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/contracts/hooks"
	"gitslice.io/gitslice/contracts/mergerules"
	"gitslice.io/gitslice/contracts/owners"
	"gitslice.io/gitslice/contracts/slicemanifest"
	"gitslice.io/gitslice/contracts/workflowspec"
	configv2 "gitslice.io/gitslice/proto/config/v2"
	"gopkg.in/yaml.v3"
)

// SchemaVersion is the canonical config schema version reported in responses.
const SchemaVersion = "v2"

// Validation issue codes.
const (
	CodeUnknownField            = "unknown_field"
	CodeSyntaxError             = "syntax_error"
	CodeSchemaError             = "schema_error"
	CodeUnsupportedConfig       = "unsupported_config"
	CodeUnwritableCachePath     = "unwritable_cache_path"
	CodeDeprecatedConfigVersion = "deprecated_config_version"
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
	Severity configv2.ValidationSeverity

	// IncludeParsed attaches the converted proto/config/v2 message to each
	// FileValidationResult when parsing yields a usable document.
	IncludeParsed bool
}

type folderWorkflowBase struct {
	defaults *workflowspec.WorkflowDefaults
	services map[string]workflowspec.ServiceSpec
}

// SupportedConfigNames returns the supported file names inside a .gitslice/ directory.
func SupportedConfigNames() []string {
	return []string{
		"config.yaml",
		"workflows/<name>.yaml",
		"slices/<slice>.yaml",
	}
}

// KindFromPath detects the ConfigKind of a supported .gitslice/ config path.
func KindFromPath(p string) (configv2.ConfigKind, bool) {
	cleaned := cleanSlashPath(p)
	if cleaned == "" || cleaned == "." || cleaned == "/" {
		return configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false
	}
	if slicemanifest.IsManifestPath(cleaned) {
		return configv2.ConfigKind_CONFIG_KIND_SLICE, true
	}
	if gitslicecfg.IsWorkflowPath(cleaned) {
		return configv2.ConfigKind_CONFIG_KIND_WORKFLOW, true
	}
	if path.Base(path.Dir(cleaned)) != ".gitslice" {
		return configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false
	}
	if path.Base(cleaned) == "config.yaml" {
		return configv2.ConfigKind_CONFIG_KIND_CONFIG, true
	}
	return configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false
}

// KindName returns the short lowercase name for a ConfigKind.
func KindName(k configv2.ConfigKind) string {
	switch k {
	case configv2.ConfigKind_CONFIG_KIND_CONFIG:
		return "config"
	case configv2.ConfigKind_CONFIG_KIND_WORKFLOW:
		return "workflow"
	case configv2.ConfigKind_CONFIG_KIND_TEMPLATE:
		return "template"
	case configv2.ConfigKind_CONFIG_KIND_SLICE:
		return "slice"
	default:
		return "unknown"
	}
}

// ValidateFile validates a single configuration file. If kind is
// CONFIG_KIND_UNSPECIFIED, the kind is auto-detected from path (or from file
// contents for standalone v2 templates outside .gitslice/).
func ValidateFile(p string, kind configv2.ConfigKind, data []byte, opts Options) *configv2.FileValidationResult {
	return validateFileInternalWithBase(p, kind, data, opts, nil)
}

// ValidateRequest validates all files in a ValidateConfigRequest.
func ValidateRequest(req *configv2.ValidateConfigRequest, includeParsed bool) *configv2.ValidateConfigResponse {
	if req == nil {
		return ValidateFiles(nil, Options{IncludeParsed: includeParsed})
	}
	return ValidateFiles(req.GetFiles(), Options{
		Severity:      req.GetSeverity(),
		IncludeParsed: includeParsed,
	})
}

// ValidateFiles validates every supplied configuration file in deterministic
// sorted-path order, resolving sibling config.yaml defaults/services for
// .gitslice/workflows/*.yaml and catching cross-file duplicate workflow/check IDs.
func ValidateFiles(files []*configv2.ConfigFileInput, opts Options) *configv2.ValidateConfigResponse {
	ordered := make([]*configv2.ConfigFileInput, 0, len(files))
	for _, f := range files {
		if f != nil {
			ordered = append(ordered, f)
		}
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].GetPath() < ordered[j].GetPath()
	})

	// Pre-extract defaults and services from each folder's .gitslice/config.yaml
	// so sibling .gitslice/workflows/*.yaml files can reference shared services
	// and opt into folder defaults via inherit_defaults: true.
	baseByFolder := map[string]*folderWorkflowBase{}
	for _, input := range ordered {
		kind := input.GetKind()
		if kind == configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED {
			if detected, ok := KindFromPath(input.GetPath()); ok {
				kind = detected
			}
		}
		if kind != configv2.ConfigKind_CONFIG_KIND_CONFIG {
			continue
		}
		acct, folder := compileTargetForPath(input.GetPath(), input.GetContent())
		defs, svcs, _, _, perr := workflowspec.CompileConfig(acct, folder, input.GetPath(), input.GetContent())
		if perr == nil && (defs != nil || len(svcs) > 0) {
			baseByFolder[gitsliceFolderKey(input.GetPath())] = &folderWorkflowBase{
				defaults: defs,
				services: svcs,
			}
		}
	}

	results := make([]*configv2.FileValidationResult, 0, len(ordered))
	// Track workflow IDs and declared check IDs per folder across config.yaml
	// and workflows/*.yaml to catch cross-file duplicates.
	folderWorkflows := map[string]map[string]string{}
	folderChecks := map[string]map[string]string{}
	sev := effectiveSeverity(opts.Severity)

	for _, input := range ordered {
		folderKey := gitsliceFolderKey(input.GetPath())
		res, wfNames, checkNames := validateFileDetailed(input.GetPath(), input.GetKind(), input.GetContent(), opts, baseByFolder[folderKey])
		reportedDupWF := map[string]bool{}

		if len(wfNames) > 0 {
			defs := folderWorkflows[folderKey]
			if defs == nil {
				defs = map[string]string{}
				folderWorkflows[folderKey] = defs
			}
			for _, name := range wfNames {
				if prevPath, dup := defs[name]; dup {
					reportedDupWF[name] = true
					res.Issues = append(res.Issues, &configv2.ValidationIssue{
						Path:     input.GetPath(),
						Kind:     res.GetKind(),
						Entry:    name,
						Code:     CodeSchemaError,
						Severity: sev,
						Message:  fmt.Sprintf("workflow %s: duplicate definition in %s and %s; disabled until resolved", name, prevPath, input.GetPath()),
					})
					if sev == configv2.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
						res.Valid = false
					}
				} else {
					defs[name] = input.GetPath()
				}
			}
		}

		if len(checkNames) > 0 {
			cdefs := folderChecks[folderKey]
			if cdefs == nil {
				cdefs = map[string]string{}
				folderChecks[folderKey] = cdefs
			}
			for _, cname := range checkNames {
				if prevPath, dup := cdefs[cname]; dup && prevPath != input.GetPath() {
					if !reportedDupWF[cname] {
						res.Issues = append(res.Issues, &configv2.ValidationIssue{
							Path:     input.GetPath(),
							Kind:     res.GetKind(),
							Entry:    cname,
							Code:     CodeSchemaError,
							Severity: sev,
							Message:  fmt.Sprintf("check %s: duplicate check producer in %s and %s; each check must have a single authorized producer", cname, prevPath, input.GetPath()),
						})
						if sev == configv2.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
							res.Valid = false
						}
					}
				} else if !dup {
					cdefs[cname] = input.GetPath()
				}
			}
		}

		results = append(results, res)
	}

	resp := &configv2.ValidateConfigResponse{
		SchemaVersion: SchemaVersion,
		Files:         results,
	}
	for _, res := range results {
		for _, issue := range res.GetIssues() {
			resp.Issues = append(resp.Issues, issue)
			switch issue.GetSeverity() {
			case configv2.ValidationSeverity_VALIDATION_SEVERITY_WARNING:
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
	if gitslicecfg.IsWorkflowPath(cleaned) {
		return folderFromConfigPath(path.Dir(cleaned))
	}
	return folderFromConfigPath(cleaned)
}

// DetectStandaloneTemplate reports whether p and data look like a standalone v2
// reusable template YAML file outside .gitslice/ (version: 2 and kind: template).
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
	var top struct {
		Version int    `yaml:"version"`
		Kind    string `yaml:"kind"`
	}
	if err := yaml.Unmarshal(data, &top); err != nil {
		return false
	}
	return top.Version == workflowspec.SchemaVersionV2 && strings.TrimSpace(top.Kind) == "template"
}

// ValidateTemplateFile validates a standalone v2 reusable template YAML file
// outside .gitslice/.
func ValidateTemplateFile(p string, data []byte, opts Options) *configv2.FileValidationResult {
	sev := effectiveSeverity(opts.Severity)
	res := &configv2.FileValidationResult{
		Path:  p,
		Kind:  configv2.ConfigKind_CONFIG_KIND_TEMPLATE,
		Valid: true,
	}
	name := strings.TrimSuffix(path.Base(cleanSlashPath(p)), path.Ext(cleanSlashPath(p)))
	if name == "" || name == "." || name == "/" {
		name = "template"
	}
	tmpl, err := workflowspec.ParseTemplate(data)
	if err != nil {
		msg := err.Error()
		code := classifyErrorCode(msg)
		if code == CodeUnknownField {
			msg = annotateUnknownFieldMessage(msg)
		}
		res.Issues = append(res.Issues, &configv2.ValidationIssue{
			Path:     p,
			Kind:     configv2.ConfigKind_CONFIG_KIND_TEMPLATE,
			Entry:    name,
			Code:     code,
			Severity: sev,
			Message:  msg,
			Line:     extractLine(msg),
		})
		if sev == configv2.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
			res.Valid = false
		}
		return res
	}
	res.Entries = []string{name}
	res.EntryCount = 1
	checkBashCacheWarnings(p, configv2.ConfigKind_CONFIG_KIND_TEMPLATE, name, "template "+name, tmpl.RunsOn, tmpl.Bash, res)
	if opts.IncludeParsed {
		res.Parsed = &configv2.FileValidationResult_Template{
			Template: TemplateToProto(tmpl),
		}
	}
	return res
}

func checkWorkflowCacheWarnings(p string, kind configv2.ConfigKind, entry string, wf workflowspec.CompiledWorkflow, res *configv2.FileValidationResult) {
	checkBashCacheWarnings(p, kind, entry, "workflow "+entry, wf.RunsOn, wf.Bash, res)
	for _, st := range wf.Steps {
		checkBashCacheWarnings(p, kind, entry, fmt.Sprintf("workflow %s: step %s", entry, st.ID), st.RunsOn, st.Bash, res)
	}
}

func checkBashCacheWarnings(p string, kind configv2.ConfigKind, entry, prefix string, runsOn *workflowspec.RunsOn, b *workflowspec.BashSpec, res *configv2.FileValidationResult) {
	if b == nil {
		return
	}
	if runsOn != nil && runsOn.TrustClass != workflowspec.TrustClassHosted {
		return
	}
	for _, c := range b.Caches {
		for _, cp := range c.Paths {
			cleaned := path.Clean(strings.TrimSpace(cp))
			if cleaned == "/root" || strings.HasPrefix(cleaned, "/root/") {
				res.Issues = append(res.Issues, &configv2.ValidationIssue{
					Path:     p,
					Kind:     kind,
					Entry:    entry,
					Code:     CodeUnwritableCachePath,
					Severity: configv2.ValidationSeverity_VALIDATION_SEVERITY_WARNING,
					Message:  fmt.Sprintf("%s: cache path %q is under /root, which is not writable by the hosted container runner user (HOME=/home/runner); use a workspace-relative path such as .cache/... or /home/runner/.cache/...", prefix, cp),
				})
			}
		}
	}
}

func validateFileInternalWithBase(p string, kind configv2.ConfigKind, data []byte, opts Options, base *folderWorkflowBase) *configv2.FileValidationResult {
	res, _, _ := validateFileDetailed(p, kind, data, opts, base)
	return res
}

func validateFileDetailed(p string, kind configv2.ConfigKind, data []byte, opts Options, base *folderWorkflowBase) (*configv2.FileValidationResult, []string, []string) {
	sev := effectiveSeverity(opts.Severity)
	if kind == configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED {
		if detected, ok := KindFromPath(p); ok {
			kind = detected
		} else if DetectStandaloneTemplate(p, data) {
			return ValidateTemplateFile(p, data, opts), nil, nil
		}
	}
	if kind == configv2.ConfigKind_CONFIG_KIND_TEMPLATE {
		return ValidateTemplateFile(p, data, opts), nil, nil
	}

	res := &configv2.FileValidationResult{
		Path:  p,
		Kind:  kind,
		Valid: true,
	}

	addIssue := func(entry, msg string) {
		code := classifyErrorCode(msg)
		if code == CodeUnknownField {
			msg = annotateUnknownFieldMessage(msg)
		}
		issue := &configv2.ValidationIssue{
			Path:     p,
			Kind:     kind,
			Entry:    entry,
			Code:     code,
			Severity: sev,
			Message:  msg,
			Line:     extractLine(msg),
		}
		res.Issues = append(res.Issues, issue)
		if sev == configv2.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
			res.Valid = false
		}
	}

	switch kind {
	case configv2.ConfigKind_CONFIG_KIND_CONFIG:
		env, err := gitslicecfg.ParseUnifiedEnvelope(data)
		if err != nil {
			addIssue("", err.Error())
			return res, nil, nil
		}
		folder := folderFromConfigPath(p)
		cfgProto := &configv2.ConfigFile{
			Version: int32(env.Version),
			Dir:     folder,
		}
		if env.Version == 1 {
			res.Issues = append(res.Issues, &configv2.ValidationIssue{
				Path:     p,
				Kind:     kind,
				Code:     CodeDeprecatedConfigVersion,
				Severity: configv2.ValidationSeverity_VALIDATION_SEVERITY_WARNING,
				Message:  ".gitslice/config.yaml uses legacy version: 1; update to version: 2 (run 'gs validate --migrate' to upgrade automatically)",
			})
		}
		var entries []string
		var wfNames []string
		var checkNames []string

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

		if env.Defaults != nil || env.Services != nil || env.Checks != nil {
			acct, compFolder := compileTargetForPath(p, data)
			defs, svcs, checksWFs, probs, cerr := workflowspec.CompileConfig(acct, compFolder, p, data)
			if cerr != nil {
				addIssue(gitslicecfg.SectionChecks, cerr.Error())
			} else {
				for _, prob := range probs {
					addIssue(prob.Name, prob.Message)
				}
				cfgProto.Defaults = WorkflowDefaultsToProto(defs)
				cfgProto.Services = ServicesToProto(svcs)
				if len(checksWFs) > 0 {
					sortedChecks := make([]string, 0, len(checksWFs))
					for name := range checksWFs {
						sortedChecks = append(sortedChecks, name)
					}
					sort.Strings(sortedChecks)
					cfgProto.Checks = make(map[string]*configv2.CheckShorthand, len(sortedChecks))
					for _, name := range sortedChecks {
						wf := checksWFs[name]
						checkWorkflowCacheWarnings(p, kind, name, wf, res)
						entries = append(entries, "check:"+name)
						wfNames = append(wfNames, name)
						checkNames = append(checkNames, name)
						cfgProto.Checks[name] = CheckShorthandToProto(wf)
					}
				}
			}
		}

		res.Entries = entries
		res.EntryCount = int32(len(entries))
		if opts.IncludeParsed {
			res.Parsed = &configv2.FileValidationResult_Config{
				Config: cfgProto,
			}
		}
		return res, wfNames, checkNames

	case configv2.ConfigKind_CONFIG_KIND_WORKFLOW:
		if !gitslicecfg.IsWorkflowPath(p) {
			return unsupportedConfigResult(res, p, kind, sev), nil, nil
		}
		localName := gitslicecfg.WorkflowName(p)
		acct, compFolder := compileTargetForPath(p, data)
		var defs *workflowspec.WorkflowDefaults
		var svcs map[string]workflowspec.ServiceSpec
		if base != nil {
			defs = base.defaults
			svcs = base.services
		}
		wf, err := workflowspec.CompileWorkflowFile(acct, compFolder, p, localName, data, defs, svcs)
		if err != nil {
			addIssue(localName, err.Error())
			return res, nil, nil
		}
		checkWorkflowCacheWarnings(p, kind, localName, wf, res)
		res.Entries = []string{localName}
		res.EntryCount = 1
		if opts.IncludeParsed {
			res.Parsed = &configv2.FileValidationResult_Workflow{
				Workflow: WorkflowToProto(&wf),
			}
		}
		var checkNames []string
		for _, chk := range wf.Checks {
			if chk.LocalName != "" {
				checkNames = append(checkNames, chk.LocalName)
			}
		}
		sort.Strings(checkNames)
		return res, []string{localName}, checkNames

	case configv2.ConfigKind_CONFIG_KIND_SLICE:
		cleaned := cleanSlashPath(p)
		acct, slug, ok := slicemanifest.ParseManifestPath(cleaned)
		if !ok {
			slug = strings.ToLower(strings.TrimSuffix(path.Base(cleaned), ".yaml"))
		}
		parsed, err := slicemanifest.Parse(acct, slug, data)
		if err != nil {
			addIssue("", err.Error())
			return res, nil, nil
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
				res.Parsed = &configv2.FileValidationResult_Slice{
					Slice: SliceManifestToProto(parsed),
				}
			}
		}
		return res, nil, nil

	default:
		return unsupportedConfigResult(res, p, kind, sev), nil, nil
	}
}

func unsupportedConfigResult(res *configv2.FileValidationResult, p string, kind configv2.ConfigKind, sev configv2.ValidationSeverity) *configv2.FileValidationResult {
	var msg string
	switch {
	case IsLegacyAutomationsPath(p):
		msg = fmt.Sprintf("legacy .gitslice/automations/ file %q is retired in v2; migrate to version: 2 .gitslice/workflows/<name>.yaml (supported under .gitslice/: %s)", p, strings.Join(SupportedConfigNames(), ", "))
	case IsLegacyStandaloneConfigPath(p):
		msg = fmt.Sprintf("legacy standalone config file %q is no longer supported; migrate to version: 2 .gitslice/config.yaml and .gitslice/workflows/<name>.yaml (supported under .gitslice/: %s)", p, strings.Join(SupportedConfigNames(), ", "))
	default:
		msg = fmt.Sprintf("unsupported config file %q (supported under .gitslice/: %s)", p, strings.Join(SupportedConfigNames(), ", "))
	}
	issue := &configv2.ValidationIssue{
		Path:     p,
		Kind:     kind,
		Code:     CodeUnsupportedConfig,
		Severity: sev,
		Message:  msg,
	}
	res.Issues = append(res.Issues, issue)
	if sev == configv2.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
		res.Valid = false
	}
	return res
}

// IsLegacyAutomationsPath reports whether p points into the retired
// .gitslice/automations/ directory.
func IsLegacyAutomationsPath(p string) bool {
	cleaned := cleanSlashPath(p)
	if cleaned == "" || cleaned == "." || cleaned == "/" {
		return false
	}
	segs := strings.Split(cleaned, "/")
	for i := 0; i+1 < len(segs); i++ {
		if segs[i] == ".gitslice" && segs[i+1] == "automations" {
			return true
		}
	}
	return false
}

// IsLegacyStandaloneConfigPath reports whether p names a retired v1 standalone
// .gitslice/{automations,checks,owners,merge,cache,hooks,agent,schemas}.yaml
// file or a retired .gitslice/automations/*.yaml file.
func IsLegacyStandaloneConfigPath(p string) bool {
	if IsLegacyAutomationsPath(p) {
		return true
	}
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

// compileTargetForPath resolves the (account, canonicalFolder) pair passed to
// workflowspec.CompileConfig / CompileWorkflowFile. Canonical depot paths such
// as "/acme/ops/.gitslice/workflows/ci.yaml" enforce account "acme" strictly.
// Workspace-relative paths without a leading "/" (such as ".gitslice/config.yaml")
// infer a matching account from an optional top-level slice: handle or fall back
// to a synthetic "_local" root so offline relative validation succeeds cleanly.
func compileTargetForPath(p string, data []byte) (string, string) {
	trimmed := strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	isAbsolute := strings.HasPrefix(trimmed, "/")
	cleaned := cleanSlashPath(trimmed)
	if strings.HasPrefix(cleaned, "//") {
		cleaned = "/" + strings.TrimPrefix(cleaned, "//")
		isAbsolute = true
	}

	var dir string
	switch {
	case gitslicecfg.IsWorkflowPath(cleaned):
		dir = gitslicecfg.WorkflowDir(cleaned)
	case gitslicecfg.IsUnifiedConfigPath(cleaned):
		dir = gitslicecfg.ConfigDir(cleaned, gitslicecfg.UnifiedConfigName)
	default:
		dir = folderFromConfigPath(cleaned)
	}

	if isAbsolute {
		norm := strings.TrimRight(dir, "/")
		if norm != "" && norm != "/" {
			if acct, canon, err := workflowspec.NormalizeFolder(norm); err == nil {
				return acct, canon
			}
		}
	}

	// Relative path (e.g. ".gitslice/config.yaml" or "web/.gitslice/workflows/ci.yaml").
	acct := inferRelativeAccount(data)
	relDir := strings.Trim(dir, "/")
	if relDir == "" || relDir == "." {
		return acct, "/" + acct
	}
	return acct, "/" + acct + "/" + relDir
}

func inferRelativeAccount(data []byte) string {
	var hint struct {
		Slice string `yaml:"slice"`
	}
	if err := yaml.Unmarshal(data, &hint); err == nil {
		if s := strings.TrimSpace(hint.Slice); s != "" {
			if acct, _, ok := strings.Cut(s, "/"); ok && acct != "" {
				return acct
			}
		}
	}
	return "_local"
}

func effectiveSeverity(s configv2.ValidationSeverity) configv2.ValidationSeverity {
	if s == configv2.ValidationSeverity_VALIDATION_SEVERITY_WARNING {
		return configv2.ValidationSeverity_VALIDATION_SEVERITY_WARNING
	}
	return configv2.ValidationSeverity_VALIDATION_SEVERITY_ERROR
}

func classifyErrorCode(msg string) string {
	if unknownFieldPattern.MatchString(msg) {
		return CodeUnknownField
	}
	lower := strings.ToLower(msg)
	if yamlErrorPattern.MatchString(lower) ||
		strings.Contains(lower, "unmarshal") ||
		strings.Contains(lower, "yaml alias") ||
		strings.Contains(lower, "yaml aliases") ||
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
		return "hint: use concurrency: { group, scope, policy } (policy: cancel-superseded | collapse-queued | serial | parallel)"
	case "runs-on":
		return "hint: use runs_on (with underscore)"
	case "working-dir", "working_directory", "workdir":
		return "hint: use working_dir"
	case "timeout_minutes", "timeout-minutes":
		return "hint: use timeout (e.g. \"20m\")"
	case "needs", "depends_on", "depends-on":
		return "hint: compose sequential stages with steps:"
	case "action":
		return "hint: v2 places bash/worker/http/agent/uses/steps directly on the workflow or step without an action: wrapper"
	case "automations":
		return "hint: automations: is retired in v2; define CI checks under checks: in .gitslice/config.yaml and full workflows in .gitslice/workflows/<name>.yaml"
	case "if":
		if strings.Contains(typeName, "rawworkflowfile") {
			return "hint: use paths/changes/filter at workflow level, or step-level if:"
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

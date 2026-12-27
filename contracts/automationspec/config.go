package automationspec

import (
	"bytes"
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"gitslice.io/gitslice/contracts/checks"
	"gitslice.io/gitslice/contracts/gitslicecfg"
)

// rawCheck decodes one entry under top-level checks: in .gitslice/config.yaml
// (or a split automation file). It accepts all standard Automation fields plus
// top-level bash shorthand (run/script/image/build/runs_on/etc.) and defaults
// on: [changeset.created, changeset.updated] and required: true when omitted.
type rawCheck struct {
	Enabled          *bool                   `yaml:"enabled"`
	DisplayName      string                  `yaml:"display_name"`
	Description      string                  `yaml:"description"`
	Slice            string                  `yaml:"slice"`
	On               []string                `yaml:"on"`
	Paths            []string                `yaml:"paths"`
	Changes          []string                `yaml:"changes"`
	Refs             []string                `yaml:"refs"`
	Filter           *rawEventFilter         `yaml:"filter"`
	Schedule         *rawScheduleSpec        `yaml:"schedule"`
	Webhook          *rawInboundWebhookSpec  `yaml:"webhook"`
	Inputs           map[string]rawInputSpec `yaml:"inputs"`
	Manual           *rawManualPolicy        `yaml:"manual"`
	Secrets          rawSecrets              `yaml:"secrets"`
	Reveal           []string                `yaml:"reveal"`
	Network          yaml.Node               `yaml:"network"`
	Egress           string                  `yaml:"egress"`
	Checks           []string                `yaml:"checks"`
	Required         *bool                   `yaml:"required"`
	LocalCI          string                  `yaml:"local_ci"`
	Concurrency      string                  `yaml:"concurrency"`
	ConcurrencyGroup string                  `yaml:"concurrency_group"`
	Timeout          string                  `yaml:"timeout"`
	Retry            *int                    `yaml:"retry"`
	Action           *rawAction              `yaml:"action"`

	// Bash shorthand fields (mutually exclusive with action:).
	Run        string             `yaml:"run"`
	Script     string             `yaml:"script"`
	Runtime    string             `yaml:"runtime"`
	Size       string             `yaml:"size"`
	Checkout   string             `yaml:"checkout"`
	Include    []string           `yaml:"include"`
	Exclude    []string           `yaml:"exclude"`
	WorkingDir string             `yaml:"working_dir"`
	Env        map[string]string  `yaml:"env"`
	Cache      []rawBashCacheSpec `yaml:"cache"`
	RunsOn     rawRunsOn          `yaml:"runs_on"`
	Image      string             `yaml:"image"`
	Build      *checks.RawBuild   `yaml:"build"`
	Setup      []string           `yaml:"setup"`
	Services   []string           `yaml:"services"`
	Memory     string             `yaml:"memory"`
	CPUs       string             `yaml:"cpus"`
}

func (c *rawCheck) hasBashShorthand() bool {
	return strings.TrimSpace(c.Run) != "" ||
		strings.TrimSpace(c.Script) != "" ||
		strings.TrimSpace(c.Runtime) != "" ||
		strings.TrimSpace(c.Size) != "" ||
		strings.TrimSpace(c.Checkout) != "" ||
		len(c.Include) > 0 ||
		len(c.Exclude) > 0 ||
		strings.TrimSpace(c.WorkingDir) != "" ||
		len(c.Env) > 0 ||
		len(c.Cache) > 0 ||
		len(c.RunsOn) > 0 ||
		strings.TrimSpace(c.Image) != "" ||
		c.Build != nil ||
		len(c.Setup) > 0 ||
		len(c.Services) > 0 ||
		strings.TrimSpace(c.Memory) != "" ||
		strings.TrimSpace(c.CPUs) != ""
}

func (c *rawCheck) toRawAutomation(defaults *Defaults) (rawAutomation, error) {
	return c.toRawAutomationWithDefaults(defaults, true)
}

func (c *rawCheck) toRawAutomationWithDefaults(defaults *Defaults, applyCheckDefaults bool) (rawAutomation, error) {
	var autoNetwork []string
	var bashNetwork *bool
	if gitslicecfg.NodeIsPresent(&c.Network) {
		resolved, err := gitslicecfg.CloneNodeWithoutAliases(&c.Network)
		if err != nil {
			return rawAutomation{}, fmt.Errorf("network: %w", err)
		}
		switch {
		case resolved.Kind == yaml.ScalarNode && resolved.Tag == "!!bool":
			var b bool
			if err := resolved.Decode(&b); err != nil {
				return rawAutomation{}, fmt.Errorf("network: %w", err)
			}
			bashNetwork = &b
		case resolved.Kind == yaml.SequenceNode:
			if err := gitslicecfg.DecodeNodeStrict(resolved, &autoNetwork); err != nil {
				return rawAutomation{}, fmt.Errorf("network: %w", err)
			}
		default:
			return rawAutomation{}, fmt.Errorf("network must be a boolean or list of allowed hosts")
		}
	}

	action := c.Action
	hasBash := c.hasBashShorthand() || bashNetwork != nil
	if action != nil && hasBash {
		return rawAutomation{}, fmt.Errorf("cannot combine top-level bash shorthand (run/script/image/etc.) with action")
	}
	if action == nil && hasBash {
		action = &rawAction{
			Bash: &rawBashAction{
				Run:        c.Run,
				Script:     c.Script,
				Runtime:    c.Runtime,
				Size:       c.Size,
				Checkout:   c.Checkout,
				Include:    c.Include,
				Exclude:    c.Exclude,
				WorkingDir: c.WorkingDir,
				Env:        c.Env,
				Cache:      c.Cache,
				RunsOn:     c.RunsOn,
				Image:      c.Image,
				Build:      c.Build,
				Setup:      c.Setup,
				Services:   c.Services,
				Memory:     c.Memory,
				CPUs:       c.CPUs,
				Network:    bashNetwork,
			},
		}
	}

	on := c.On
	required := c.Required
	if applyCheckDefaults {
		if len(on) == 0 {
			on = []string{EventChangesetCreated, EventChangesetUpdated}
		}
		if required == nil && (defaults == nil || defaults.Required == nil) {
			t := true
			required = &t
		}
	}

	return rawAutomation{
		Enabled:          c.Enabled,
		DisplayName:      c.DisplayName,
		Description:      c.Description,
		Slice:            c.Slice,
		On:               on,
		Paths:            c.Paths,
		Changes:          c.Changes,
		Refs:             c.Refs,
		Filter:           c.Filter,
		Schedule:         c.Schedule,
		Webhook:          c.Webhook,
		Inputs:           c.Inputs,
		Manual:           c.Manual,
		Secrets:          c.Secrets,
		Reveal:           c.Reveal,
		Network:          autoNetwork,
		Egress:           c.Egress,
		Checks:           c.Checks,
		Required:         required,
		LocalCI:          c.LocalCI,
		Concurrency:      c.Concurrency,
		ConcurrencyGroup: c.ConcurrencyGroup,
		Timeout:          c.Timeout,
		Retry:            c.Retry,
		Action:           action,
	}, nil
}

// ParseConfigPartial extracts and validates defaults, services, checks, and
// automations from a unified .gitslice/config.yaml file. Returns
// (nil, nil, false, nil) when none of those sections are declared.
func ParseConfigPartial(data []byte) (*File, []AutomationProblem, bool, error) {
	env, err := gitslicecfg.ParseUnifiedEnvelope(data)
	if err != nil {
		return nil, nil, false, &ParseError{Message: err.Error()}
	}
	return ParseUnifiedSections(env.Defaults, env.Services, env.Checks, env.Automations)
}

// ParseConfig strictly parses the automation/check sections from a unified
// .gitslice/config.yaml document. Returns (nil, false, nil) when absent.
func ParseConfig(data []byte) (*File, bool, error) {
	out, problems, present, err := ParseConfigPartial(data)
	if err != nil || !present {
		return nil, present, err
	}
	if len(problems) > 0 {
		return nil, true, &ParseError{Message: problems[0].Message}
	}
	return out, true, nil
}

// ParseUnifiedSections parses the raw YAML nodes for defaults, services,
// checks, and automations from a .gitslice/config.yaml envelope into a *File.
func ParseUnifiedSections(defaultsNode, servicesNode, checksNode, automationsNode *yaml.Node) (*File, []AutomationProblem, bool, error) {
	file, _, problems, present, err := ParseUnifiedSectionsSplit(defaultsNode, servicesNode, checksNode, automationsNode)
	return file, problems, present, err
}

// ParseUnifiedSectionsSplit is like ParseUnifiedSections, and also returns the
// set of automation IDs that originated from the checks: section so callers
// such as configvalidate can distinguish checks from automations.
func ParseUnifiedSectionsSplit(defaultsNode, servicesNode, checksNode, automationsNode *yaml.Node) (*File, map[string]bool, []AutomationProblem, bool, error) {
	return parseUnifiedSectionsSplitWithBase(defaultsNode, servicesNode, checksNode, automationsNode, nil, nil)
}

func parseUnifiedSectionsSplitWithBase(defaultsNode, servicesNode, checksNode, automationsNode *yaml.Node, baseDefaults *Defaults, baseServices map[string]checks.Service) (*File, map[string]bool, []AutomationProblem, bool, error) {
	if !gitslicecfg.NodeIsPresent(defaultsNode) &&
		!gitslicecfg.NodeIsPresent(servicesNode) &&
		!gitslicecfg.NodeIsPresent(checksNode) &&
		!gitslicecfg.NodeIsPresent(automationsNode) {
		return nil, nil, nil, false, nil
	}

	var rawServices map[string]checks.RawService
	if gitslicecfg.NodeIsPresent(servicesNode) {
		if err := gitslicecfg.DecodeNodeStrict(servicesNode, &rawServices); err != nil {
			return nil, nil, nil, true, &ParseError{Message: fmt.Sprintf("services: %v", err)}
		}
	}
	localServices, err := checks.ParseServices(rawServices)
	if err != nil {
		return nil, nil, nil, true, &ParseError{Message: err.Error()}
	}
	services := mergeServicesMap(baseServices, localServices)

	var rawDef *rawDefaults
	if gitslicecfg.NodeIsPresent(defaultsNode) {
		var rd rawDefaults
		if err := gitslicecfg.DecodeNodeStrict(defaultsNode, &rd); err != nil {
			return nil, nil, nil, true, &ParseError{Message: fmt.Sprintf("defaults: %v", err)}
		}
		rawDef = &rd
	}
	localDefaults, err := parseDefaultsSpec(rawDef, services)
	if err != nil {
		return nil, nil, nil, true, &ParseError{Message: err.Error()}
	}
	defaults := mergeDefaults(baseDefaults, localDefaults)

	var rawChecks map[string]yaml.Node
	if gitslicecfg.NodeIsPresent(checksNode) {
		if err := decodeMapOfNodes(checksNode, &rawChecks); err != nil {
			return nil, nil, nil, true, &ParseError{Message: fmt.Sprintf("checks: %v", err)}
		}
	}

	var rawAutos map[string]yaml.Node
	if gitslicecfg.NodeIsPresent(automationsNode) {
		if err := decodeMapOfNodes(automationsNode, &rawAutos); err != nil {
			return nil, nil, nil, true, &ParseError{Message: fmt.Sprintf("automations: %v", err)}
		}
	}

	out := &File{
		Version:     1,
		Defaults:    defaults,
		Services:    services,
		Automations: make(map[string]Automation, len(rawChecks)+len(rawAutos)),
	}
	checkNames := make(map[string]bool, len(rawChecks))
	var problems []AutomationProblem

	// Parse checks: section.
	if len(rawChecks) > 0 {
		names := sortedNodeKeys(rawChecks)
		for _, name := range names {
			if !localNamePattern.MatchString(name) {
				problems = append(problems, AutomationProblem{
					Name:    name,
					Message: fmt.Sprintf("check %q: names use letters, digits, _ and -", name),
				})
				continue
			}
			node := rawChecks[name]
			var rc rawCheck
			if err := gitslicecfg.DecodeNodeStrict(&node, &rc); err != nil {
				problems = append(problems, AutomationProblem{
					Name:    name,
					Message: fmt.Sprintf("check %s: %v", name, err),
				})
				continue
			}
			if strings.TrimSpace(rc.Slice) != "" {
				problems = append(problems, AutomationProblem{
					Name:    name,
					Message: fmt.Sprintf("check %s: slice %q is not supported on checks: definitions; slice-bound required checks are deferred until unified obligation resolution (define a non-required workflow under automations: or .gitslice/workflows/*.yaml instead)", name, strings.TrimSpace(rc.Slice)),
				})
				continue
			}
			rawAuto, err := rc.toRawAutomation(defaults)
			if err != nil {
				problems = append(problems, AutomationProblem{
					Name:    name,
					Message: fmt.Sprintf("check %s: %v", name, err),
				})
				continue
			}
			trigger, err := parseAutomation(name, rawAuto, defaults, services)
			if err != nil {
				problems = append(problems, AutomationProblem{
					Name:    name,
					Message: fmt.Sprintf("check %s: %v", name, err),
				})
				continue
			}
			trigger.SourceOrigin = SourceOriginChecks
			out.Automations[name] = trigger
			checkNames[name] = true
		}
	}

	// Parse automations: section.
	if len(rawAutos) > 0 {
		names := sortedNodeKeys(rawAutos)
		for _, name := range names {
			if !localNamePattern.MatchString(name) {
				problems = append(problems, AutomationProblem{
					Name:    name,
					Message: fmt.Sprintf("automation %q: names use letters, digits, _ and -", name),
				})
				continue
			}
			if checkNames[name] {
				delete(out.Automations, name)
				delete(checkNames, name)
				problems = append(problems, AutomationProblem{
					Name:    name,
					Message: fmt.Sprintf("automation %s: duplicates check %q in the same config; disabled until resolved", name, name),
				})
				continue
			}
			node := rawAutos[name]
			var rawAuto rawAutomation
			if err := gitslicecfg.DecodeNodeStrict(&node, &rawAuto); err != nil {
				problems = append(problems, AutomationProblem{
					Name:    name,
					Message: fmt.Sprintf("automation %s: %v", name, err),
				})
				continue
			}
			trigger, err := parseAutomation(name, rawAuto, defaults, services)
			if err != nil {
				problems = append(problems, AutomationProblem{
					Name:    name,
					Message: fmt.Sprintf("automation %s: %v", name, err),
				})
				continue
			}
			trigger.SourceOrigin = SourceOriginAutomations
			out.Automations[name] = trigger
		}
	}

	return out, checkNames, problems, true, nil
}

type rawSplitMultiFile struct {
	Version     *int      `yaml:"version"`
	Defaults    yaml.Node `yaml:"defaults"`
	Services    yaml.Node `yaml:"services"`
	Checks      yaml.Node `yaml:"checks"`
	Automations yaml.Node `yaml:"automations"`
}

// ParseSplitPartial parses a split automation file under
// .gitslice/automations/<name>.yaml. It accepts either:
//  1. A multi-automation file (version: 1 with automations: and/or checks:, plus
//     optional defaults:/services:), or
//  2. A single-automation file (version: 1 with on:/action: or check shorthand),
//     registered under defaultName (the file stem without extension).
func ParseSplitPartial(defaultName string, data []byte) (*File, []AutomationProblem, error) {
	return ParseSplitPartialWithBase(defaultName, data, nil)
}

// ParseSplitPartialWithBase parses a split automation file under
// .gitslice/automations/<name>.yaml while inheriting optional folder-level
// defaults and services from the sibling .gitslice/config.yaml.
func ParseSplitPartialWithBase(defaultName string, data []byte, base *File) (*File, []AutomationProblem, error) {
	var baseDefaults *Defaults
	var baseServices map[string]checks.Service
	if base != nil {
		baseDefaults = base.Defaults
		baseServices = base.Services
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil, &ParseError{Message: "empty automation split file"}
	}
	var top map[string]yaml.Node
	if err := yaml.Unmarshal(data, &top); err != nil {
		return nil, nil, &ParseError{Message: fmt.Sprintf("parse split automation yaml: %v", err)}
	}
	if _, hasAuto := top["automations"]; hasAuto || hasAnyKey(top, "checks", "defaults", "services") {
		var raw rawSplitMultiFile
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(&raw); err != nil {
			return nil, nil, &ParseError{Message: fmt.Sprintf("parse split automation yaml: %v", err)}
		}
		if raw.Version == nil {
			return nil, nil, &ParseError{Message: "version is required"}
		}
		if *raw.Version != 1 {
			return nil, nil, &ParseError{Message: fmt.Sprintf("unsupported version %d", *raw.Version)}
		}
		file, _, problems, _, err := parseUnifiedSectionsSplitWithBase(&raw.Defaults, &raw.Services, &raw.Checks, &raw.Automations, baseDefaults, baseServices)
		return file, problems, err
	}

	// Single-automation split file named after defaultName.
	name := strings.TrimSpace(defaultName)
	if !localNamePattern.MatchString(name) {
		return nil, nil, &ParseError{Message: fmt.Sprintf("automation %q: names use letters, digits, _ and -", name)}
	}
	type rawSingleSplit struct {
		Version *int `yaml:"version"`
		rawCheck
	}
	var raw rawSingleSplit
	// Unmarshal into version + rawCheck via two-pass strict check by stripping version.
	var docNode yaml.Node
	if err := yaml.Unmarshal(data, &docNode); err != nil {
		return nil, nil, &ParseError{Message: fmt.Sprintf("parse split automation yaml: %v", err)}
	}
	if docNode.Kind != yaml.DocumentNode || len(docNode.Content) == 0 || docNode.Content[0].Kind != yaml.MappingNode {
		return nil, nil, &ParseError{Message: "split automation file must be a YAML mapping"}
	}
	mapping := docNode.Content[0]
	filtered := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	var versionNode *yaml.Node
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		k := mapping.Content[i]
		v := mapping.Content[i+1]
		if k.Value == "version" {
			versionNode = v
			continue
		}
		filtered.Content = append(filtered.Content, k, v)
	}
	if versionNode == nil {
		return nil, nil, &ParseError{Message: "version is required"}
	}
	var ver int
	if err := versionNode.Decode(&ver); err != nil {
		return nil, nil, &ParseError{Message: fmt.Sprintf("version: %v", err)}
	}
	if ver != 1 {
		return nil, nil, &ParseError{Message: fmt.Sprintf("unsupported version %d", ver)}
	}
	raw.Version = &ver
	if err := gitslicecfg.DecodeNodeStrict(filtered, &raw.rawCheck); err != nil {
		return nil, nil, &ParseError{Message: fmt.Sprintf("automation %s: %v", name, err)}
	}
	// Unlike checks:, a single-automation split file requires explicit on: unless bash shorthand without action is used?
	// Keep strict Automation semantics when action: is set (on is required, required defaults to false).
	var rawAuto rawAutomation
	if raw.rawCheck.Action != nil && !raw.rawCheck.hasBashShorthand() {
		if err := gitslicecfg.DecodeNodeStrict(filtered, &rawAuto); err != nil {
			return nil, nil, &ParseError{Message: fmt.Sprintf("automation %s: %v", name, err)}
		}
	} else {
		var convErr error
		rawAuto, convErr = raw.rawCheck.toRawAutomation(baseDefaults)
		if convErr != nil {
			return nil, nil, &ParseError{Message: fmt.Sprintf("automation %s: %v", name, convErr)}
		}
	}
	out := &File{
		Version:     1,
		Automations: make(map[string]Automation, 1),
	}
	trigger, err := parseAutomation(name, rawAuto, baseDefaults, baseServices)
	if err != nil {
		return out, []AutomationProblem{{Name: name, Message: fmt.Sprintf("automation %s: %v", name, err)}}, nil
	}
	trigger.SourceOrigin = SourceOriginAutomations
	out.Automations[name] = trigger
	return out, nil, nil
}

// ParseWorkflowPartial parses a self-contained standalone workflow file under
// .gitslice/workflows/<name>.yaml (or .yml). Standalone workflows define
// exactly one workflow registered under defaultName (the filename stem), never
// inherit sibling .gitslice/config.yaml defaults/services or neighboring
// .gitslice/Dockerfile, and record SourceOrigin = SourceOriginWorkflowFile.
func ParseWorkflowPartial(defaultName string, data []byte) (*File, []AutomationProblem, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil, &ParseError{Message: "empty workflow file"}
	}
	name := strings.TrimSpace(defaultName)
	if !localNamePattern.MatchString(name) {
		return nil, nil, &ParseError{Message: fmt.Sprintf("workflow %q: names use letters, digits, _ and -", name)}
	}
	var docNode yaml.Node
	if err := yaml.Unmarshal(data, &docNode); err != nil {
		return nil, nil, &ParseError{Message: fmt.Sprintf("parse workflow yaml: %v", err)}
	}
	if docNode.Kind != yaml.DocumentNode || len(docNode.Content) == 0 || docNode.Content[0].Kind != yaml.MappingNode {
		return nil, nil, &ParseError{Message: "workflow file must be a YAML mapping"}
	}
	mapping := docNode.Content[0]
	filtered := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	var versionNode, servicesNode *yaml.Node
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		k := mapping.Content[i]
		v := mapping.Content[i+1]
		switch k.Value {
		case "version":
			versionNode = v
		case "services":
			servicesNode = v
		case "automations", "checks", "defaults":
			return nil, nil, &ParseError{Message: fmt.Sprintf("standalone workflow file must define a single workflow (do not declare top-level %s)", k.Value)}
		default:
			filtered.Content = append(filtered.Content, k, v)
		}
	}
	if versionNode == nil {
		return nil, nil, &ParseError{Message: "version is required"}
	}
	var ver int
	if err := versionNode.Decode(&ver); err != nil {
		return nil, nil, &ParseError{Message: fmt.Sprintf("version: %v", err)}
	}
	if ver != 1 {
		return nil, nil, &ParseError{Message: fmt.Sprintf("unsupported version %d", ver)}
	}

	var services map[string]checks.Service
	if gitslicecfg.NodeIsPresent(servicesNode) {
		var rawServices map[string]checks.RawService
		if err := gitslicecfg.DecodeNodeStrict(servicesNode, &rawServices); err != nil {
			return nil, nil, &ParseError{Message: fmt.Sprintf("services: %v", err)}
		}
		var err error
		services, err = checks.ParseServices(rawServices)
		if err != nil {
			return nil, nil, &ParseError{Message: err.Error()}
		}
	}

	var rc rawCheck
	if err := gitslicecfg.DecodeNodeStrict(filtered, &rc); err != nil {
		return nil, nil, &ParseError{Message: fmt.Sprintf("workflow %s: %v", name, err)}
	}
	var rawAuto rawAutomation
	if rc.Action != nil && !rc.hasBashShorthand() {
		if err := gitslicecfg.DecodeNodeStrict(filtered, &rawAuto); err != nil {
			return nil, nil, &ParseError{Message: fmt.Sprintf("workflow %s: %v", name, err)}
		}
	} else {
		var convErr error
		rawAuto, convErr = rc.toRawAutomationWithDefaults(nil, false)
		if convErr != nil {
			return nil, nil, &ParseError{Message: fmt.Sprintf("workflow %s: %v", name, convErr)}
		}
	}
	out := &File{
		Version:     1,
		Services:    services,
		Automations: make(map[string]Automation, 1),
	}
	trigger, err := parseAutomation(name, rawAuto, nil, services)
	if err != nil {
		return out, []AutomationProblem{{Name: name, Message: fmt.Sprintf("workflow %s: %v", name, err)}}, nil
	}
	trigger.SourceOrigin = SourceOriginWorkflowFile
	out.Automations[name] = trigger
	return out, nil, nil
}

// ParseWorkflow strictly parses a standalone workflow file under .gitslice/workflows/<name>.yaml.
func ParseWorkflow(defaultName string, data []byte) (*File, error) {
	out, problems, err := ParseWorkflowPartial(defaultName, data)
	if err != nil {
		return nil, err
	}
	if len(problems) > 0 {
		return nil, &ParseError{Message: problems[0].Message}
	}
	return out, nil
}

// ParseSplit strictly parses a split automation file under .gitslice/automations/<name>.yaml.
func ParseSplit(defaultName string, data []byte) (*File, error) {
	out, problems, err := ParseSplitPartial(defaultName, data)
	if err != nil {
		return nil, err
	}
	if len(problems) > 0 {
		return nil, &ParseError{Message: problems[0].Message}
	}
	return out, nil
}

// ParseFilePartial parses automations from a unified .gitslice/config.yaml,
// a split .gitslice/automations/<name>.yaml, or a standalone
// .gitslice/workflows/<name>.yaml based on configPath.
func ParseFilePartial(configPath string, data []byte) (*File, []AutomationProblem, bool, error) {
	if gitslicecfg.IsUnifiedConfigPath(configPath) {
		return ParseConfigPartial(data)
	}
	if gitslicecfg.IsAutomationSplitPath(configPath) {
		f, probs, err := ParseSplitPartial(gitslicecfg.AutomationSplitName(configPath), data)
		return f, probs, err == nil, err
	}
	if gitslicecfg.IsWorkflowPath(configPath) {
		f, probs, err := ParseWorkflowPartial(gitslicecfg.WorkflowName(configPath), data)
		return f, probs, err == nil, err
	}
	return nil, nil, false, &ParseError{Message: fmt.Sprintf("unsupported automation config path %q (use .gitslice/config.yaml, .gitslice/automations/*.yaml, or .gitslice/workflows/*.yaml)", configPath)}
}

// MergeFiles combines a base *File (such as from .gitslice/config.yaml) with
// one or more additional *File values (such as .gitslice/automations/*.yaml or
// .gitslice/workflows/*.yaml files). Duplicate automation IDs are disabled
// (removed from the merged result) and reported as actionable problems.
func MergeFiles(base *File, extras ...*File) (*File, []AutomationProblem) {
	out := &File{
		Version:     1,
		Automations: make(map[string]Automation),
	}
	seen := make(map[string]bool)
	disabled := make(map[string]bool)
	if base != nil {
		out.Defaults = base.Defaults
		if len(base.Services) > 0 {
			out.Services = make(map[string]checks.Service, len(base.Services))
			for k, v := range base.Services {
				out.Services[k] = v
			}
		}
		for k, v := range base.Automations {
			out.Automations[k] = v
			seen[k] = true
		}
	}
	var problems []AutomationProblem
	for _, extra := range extras {
		if extra == nil {
			continue
		}
		names := make([]string, 0, len(extra.Automations))
		for name := range extra.Automations {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if seen[name] {
				if !disabled[name] {
					delete(out.Automations, name)
					disabled[name] = true
				}
				problems = append(problems, AutomationProblem{
					Name:    name,
					Message: fmt.Sprintf("automation %s: duplicate definition across config/split/workflow files; disabled until resolved", name),
				})
				continue
			}
			seen[name] = true
			out.Automations[name] = extra.Automations[name]
		}
	}
	return out, problems
}

// IsConfigPath reports whether p is a unified .gitslice/config.yaml, a split
// .gitslice/automations/<name>.yaml, or a standalone
// .gitslice/workflows/<name>.yaml path.
func IsConfigPath(p string) bool {
	return gitslicecfg.IsUnifiedConfigPath(p) ||
		gitslicecfg.IsAutomationSplitPath(p) ||
		gitslicecfg.IsWorkflowPath(p)
}

func decodeMapOfNodes(n *yaml.Node, dst *map[string]yaml.Node) error {
	resolved, err := gitslicecfg.CloneNodeWithoutAliases(n)
	if err != nil {
		return err
	}
	if resolved == nil || resolved.Kind == 0 {
		return nil
	}
	if resolved.Kind != yaml.MappingNode {
		return fmt.Errorf("expected a YAML mapping")
	}
	out := make(map[string]yaml.Node, len(resolved.Content)/2)
	for i := 0; i+1 < len(resolved.Content); i += 2 {
		k := resolved.Content[i]
		v := resolved.Content[i+1]
		out[k.Value] = *v
	}
	*dst = out
	return nil
}

func sortedNodeKeys(m map[string]yaml.Node) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func hasAnyKey(m map[string]yaml.Node, keys ...string) bool {
	for _, k := range keys {
		if _, ok := m[k]; ok {
			return true
		}
	}
	return false
}

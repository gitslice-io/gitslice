package workflowspec

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gopkg.in/yaml.v3"
)

// TreeReader reads files from an immutable repository tree.
type TreeReader interface {
	ReadFile(ctx context.Context, rootTreeID, filePath string) ([]byte, error)
}

// DirLister optionally lists directory entries in an immutable repository tree.
type DirLister interface {
	ListDir(ctx context.Context, rootTreeID, dirPath string) ([]string, error)
}

// CompileConfig parses .gitslice/config.yaml (version: 2, or basic version: 1
// configs without legacy checks/automations) and returns its folder defaults,
// validated sidecar services, and desugared checks: workflows.
func CompileConfig(account, folder, configFile string, data []byte) (*WorkflowDefaults, map[string]ServiceSpec, map[string]CompiledWorkflow, []FolderProblem, error) {
	acct, canonFolder, err := NormalizeFolder(folder)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if account == "" {
		account = acct
	}
	// Preserve YAML alias rejection before envelope inspection.
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("invalid YAML: %w", err)
	}
	if err := rejectAliases(&doc); err != nil {
		return nil, nil, nil, nil, err
	}
	// Accept basic version: 1 config.yaml files (owners/merge/cache/hooks/agent/schemas
	// with no checks/automations) without producing workflow errors or blocking submits.
	if env, envErr := gitslicecfg.ParseUnifiedEnvelope(data); envErr == nil && env.Version == 1 {
		return nil, nil, nil, nil, nil
	}
	var raw rawConfigFile
	if err := decodeStrictYAML(data, &raw); err != nil {
		// Surface the clearer migration error when a version: 1 config has
		// legacy checks or automations (e.g. automations: or checks sequence).
		if _, envErr := gitslicecfg.ParseUnifiedEnvelope(data); envErr != nil && strings.Contains(envErr.Error(), "version 1") {
			return nil, nil, nil, nil, envErr
		}
		return nil, nil, nil, nil, err
	}
	if raw.Version != SchemaVersionV2 {
		if raw.Version == 1 {
			return nil, nil, nil, nil, fmt.Errorf("config.yaml version 1 with checks or automations is not supported; migrate to version: %d", SchemaVersionV2)
		}
		return nil, nil, nil, nil, fmt.Errorf("config.yaml version must be %d (got %d)", SchemaVersionV2, raw.Version)
	}

	services := map[string]ServiceSpec{}
	if len(raw.Services) > 0 {
		names := make([]string, 0, len(raw.Services))
		for k := range raw.Services {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			rs := raw.Services[k]
			rtMS, derr := parseDurationMS(rs.ReadyTimeout, "services."+k+".ready_timeout", 0)
			if derr != nil {
				return nil, nil, nil, nil, derr
			}
			svc, serr := ValidateServiceSpec(k, ServiceSpec{
				Name:           k,
				Image:          rs.Image,
				Env:            rs.Env,
				Ready:          rs.Ready,
				ReadyTimeoutMS: rtMS,
				Memory:         rs.Memory,
			})
			if serr != nil {
				return nil, nil, nil, nil, serr
			}
			services[k] = svc
		}
	}

	var defaults *WorkflowDefaults
	if raw.Defaults != nil {
		d, derr := compileDefaults(raw.Defaults, account, services)
		if derr != nil {
			return nil, nil, nil, nil, derr
		}
		defaults = d
	}

	workflows := map[string]CompiledWorkflow{}
	var problems []FolderProblem
	if len(raw.Checks) > 0 {
		names := make([]string, 0, len(raw.Checks))
		for k := range raw.Checks {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, localName := range names {
			wf, werr := desugarCheckShorthand(account, canonFolder, configFile, localName, raw.Checks[localName], defaults, services)
			if werr != nil {
				problems = append(problems, FolderProblem{
					Folder:  canonFolder,
					File:    configFile,
					Name:    localName,
					Code:    "invalid_check",
					Message: werr.Error(),
				})
				continue
			}
			workflows[localName] = wf
		}
	}
	return defaults, services, workflows, problems, nil
}

func compileDefaults(raw *rawWorkflowDefaults, account string, services map[string]ServiceSpec) (*WorkflowDefaults, error) {
	d := &WorkflowDefaults{
		Runtime:         strings.TrimSpace(raw.Runtime),
		Size:            strings.TrimSpace(raw.Size),
		Checkout:        strings.TrimSpace(raw.Checkout),
		Include:         cloneStrings(raw.Include),
		Exclude:         cloneStrings(raw.Exclude),
		WorkingDir:      strings.TrimSpace(raw.WorkingDir),
		WarmCaches:      cloneStrings(raw.WarmCaches),
		ServicesCatalog: services,
	}
	if raw.RunsOn.Set {
		ro := raw.RunsOn.Value
		if err := ValidateRunsOn(&ro, account); err != nil {
			return nil, fmt.Errorf("defaults.%w", err)
		}
		d.RunsOn = &ro
	}
	if raw.Container != nil {
		c, err := compileContainerSpec(raw.Container, services, "defaults.container")
		if err != nil {
			return nil, err
		}
		d.Container = c
	}
	if raw.Env.Set {
		d.Env = map[string]string{}
		for k, v := range raw.Env.Values {
			if err := validateEnvPair("defaults.env", k, v, false); err != nil {
				return nil, err
			}
			d.Env[k] = v
		}
	}
	if len(raw.Caches) > 0 {
		caches := convertCaches(raw.Caches)
		if err := ValidateCacheSpecs(caches, false); err != nil {
			return nil, fmt.Errorf("defaults.%w", err)
		}
		d.Caches = caches
	}
	if raw.Timeout != "" {
		ms, err := parseDurationMS(raw.Timeout, "defaults.timeout", 0)
		if err != nil {
			return nil, err
		}
		d.TimeoutMS = ms
	}
	if raw.Check != nil {
		d.HasExplicitCheck = true
		if raw.Check.LocalCI != "" {
			lci, err := parseLocalCIPolicy(raw.Check.LocalCI, "defaults.check.local_ci")
			if err != nil {
				return nil, err
			}
			d.LocalCI = lci
		}
		d.BaseSensitive = raw.Check.BaseSensitive
		d.ReuseOnRebase = raw.Check.ReuseOnRebase
	}
	return d, nil
}

func desugarCheckShorthand(account, folder, configFile, localName string, raw rawCheckShorthand, defaults *WorkflowDefaults, services map[string]ServiceSpec) (CompiledWorkflow, error) {
	if err := ValidateLocalName(localName); err != nil {
		return CompiledWorkflow{}, err
	}
	id, err := QualifyID(account, folder, localName)
	if err != nil {
		return CompiledWorkflow{}, err
	}
	enabled := true
	if raw.Enabled != nil {
		enabled = *raw.Enabled
	}
	required := true
	if raw.Required != nil {
		required = *raw.Required
	}
	localCI := LocalCIReview
	if defaults != nil && defaults.LocalCI != "" {
		localCI = defaults.LocalCI
	}
	if raw.LocalCI != "" {
		lci, err := parseLocalCIPolicy(raw.LocalCI, "checks."+localName+".local_ci")
		if err != nil {
			return CompiledWorkflow{}, err
		}
		localCI = lci
	}
	baseSensitive := true
	if defaults != nil && defaults.BaseSensitive != nil {
		baseSensitive = *defaults.BaseSensitive
	}
	if raw.BaseSensitive != nil {
		baseSensitive = *raw.BaseSensitive
	}
	reuseOnRebase := false
	if defaults != nil && defaults.ReuseOnRebase != nil {
		reuseOnRebase = *defaults.ReuseOnRebase
	}
	if raw.ReuseOnRebase != nil {
		reuseOnRebase = *raw.ReuseOnRebase
	}
	if reuseOnRebase && (baseSensitive || len(raw.DependencyPaths) == 0) {
		return CompiledWorkflow{}, fmt.Errorf("checks.%s: reuse_on_rebase: true requires base_sensitive: false and explicit non-empty dependency_paths", localName)
	}

	secrets, bindings, err := parseSecretListAndBindings(raw.Secrets)
	if err != nil {
		return CompiledWorkflow{}, fmt.Errorf("checks.%s: %w", localName, err)
	}
	reveal, err := validateReveal(raw.Reveal, secrets, "checks."+localName)
	if err != nil {
		return CompiledWorkflow{}, err
	}
	egress, network, err := ValidateEgressAndNetwork(EgressMode(strings.TrimSpace(raw.Egress)), raw.Network)
	if err != nil {
		return CompiledWorkflow{}, fmt.Errorf("checks.%s: %w", localName, err)
	}

	// Merge placement and container/bash execution from defaults (explicit per-field rules H5).
	var runsOn *RunsOn
	if raw.RunsOn.Set {
		ro := raw.RunsOn.Value
		runsOn = &ro
	} else if defaults != nil && defaults.RunsOn != nil {
		ro := *defaults.RunsOn
		runsOn = &ro
	} else {
		runsOn = &RunsOn{TrustClass: TrustClassPool}
	}
	if err := ValidateRunsOn(runsOn, account); err != nil {
		return CompiledWorkflow{}, fmt.Errorf("checks.%s: %w", localName, err)
	}

	var container *ContainerSpec
	if raw.Container != nil {
		c, err := compileContainerSpec(raw.Container, services, "checks."+localName+".container")
		if err != nil {
			return CompiledWorkflow{}, err
		}
		container = c
	} else if defaults != nil && defaults.Container != nil && runsOn.TrustClass != TrustClassHosted {
		cp := cloneContainerSpec(defaults.Container)
		container = &cp
	}
	if raw.Services != nil {
		if container == nil {
			container = &ContainerSpec{}
		}
		resolved, err := resolveNamedServices(*raw.Services, services, "checks."+localName)
		if err != nil {
			return CompiledWorkflow{}, err
		}
		container.Services = cloneStrings(*raw.Services)
		container.ResolvedServices = resolved
	}

	bash, err := compileBashSpec(&rawBashSpec{
		Run:               raw.Run,
		Script:            raw.Script,
		Checkout:          "folder",
		Include:           raw.Include,
		Exclude:           raw.Exclude,
		WorkingDir:        raw.WorkingDir,
		Env:               raw.Env,
		DependencyPaths:   raw.DependencyPaths,
		InvalidationPaths: raw.InvalidationPaths,
	}, defaults, container, raw.Caches, raw.WarmCaches, runsOn, len(reveal) > 0, services, "checks."+localName)
	if err != nil {
		return CompiledWorkflow{}, err
	}

	timeoutMS := DefaultTimeout.Milliseconds()
	if defaults != nil && defaults.TimeoutMS > 0 {
		timeoutMS = defaults.TimeoutMS
	}
	if raw.Timeout != "" {
		ms, err := parseDurationMS(raw.Timeout, "checks."+localName+".timeout", DefaultTimeout)
		if err != nil {
			return CompiledWorkflow{}, err
		}
		timeoutMS = ms
	}

	var rawRetry RetrySpec
	if raw.Retry != nil {
		rawRetry = RetrySpec{
			MaxAttempts:      raw.Retry.MaxAttempts,
			On:               cloneStrings(raw.Retry.On),
			Idempotency:      raw.Retry.Idempotency,
			AllowSideEffects: raw.Retry.AllowSideEffects,
		}
	}
	retry, err := ValidateRetryPolicy(rawRetry, ExecutorBash, runsOn, egress, true)
	if err != nil {
		return CompiledWorkflow{}, fmt.Errorf("checks.%s: %w", localName, err)
	}

	wf := CompiledWorkflow{
		Account:         account,
		Folder:          folder,
		ID:              id,
		LocalName:       localName,
		SourceOrigin:    "checks_sugar",
		ConfigFile:      configFile,
		Name:            strings.TrimSpace(raw.Name),
		Description:     strings.TrimSpace(raw.Description),
		Enabled:         enabled,
		InheritDefaults: true,
		Triggers: []TriggerSpec{{
			Event:   "changeset",
			Class:   TriggerClassPreSubmitComplete,
			Paths:   cloneStrings(raw.Paths),
			Changes: cloneStrings(raw.Changes),
			Filter:  convertEventFilter(raw.Filter),
		}},
		Checks: map[string]CompiledCheck{
			id: {
				Key:               id,
				LocalName:         localName,
				DisplayName:       strings.TrimSpace(raw.Name),
				Required:          required,
				ProducerMode:      ProducerWorkflow,
				LocalCI:           localCI,
				BaseSensitive:     baseSensitive,
				ReuseOnRebase:     reuseOnRebase,
				DependencyPaths:   cloneStrings(raw.DependencyPaths),
				InvalidationPaths: cloneStrings(raw.InvalidationPaths),
			},
		},
		Retry:          retry,
		TimeoutMS:      timeoutMS,
		Secrets:        secrets,
		SecretBindings: bindings,
		Reveal:         reveal,
		Network:        network,
		Egress:         egress,
		RunsOn:         runsOn,
		ExecutorKind:   ExecutorBash,
		Bash:           bash,
	}
	wf.RevisionDigest = ComputeRevisionDigest(&wf)
	return wf, nil
}

// CompileWorkflowFile parses and compiles one standalone .gitslice/workflows/<name>.yaml file (v2).
func CompileWorkflowFile(account, folder, configFile, localName string, data []byte, defaults *WorkflowDefaults, services map[string]ServiceSpec) (CompiledWorkflow, error) {
	if err := ValidateLocalName(localName); err != nil {
		return CompiledWorkflow{}, err
	}
	acct, canonFolder, err := NormalizeFolder(folder)
	if err != nil {
		return CompiledWorkflow{}, err
	}
	if account == "" {
		account = acct
	}
	id, err := QualifyID(account, canonFolder, localName)
	if err != nil {
		return CompiledWorkflow{}, err
	}

	var raw rawWorkflowFile
	if err := decodeStrictYAML(data, &raw); err != nil {
		return CompiledWorkflow{}, err
	}
	if raw.Version != SchemaVersionV2 {
		return CompiledWorkflow{}, fmt.Errorf("workflow %s: version must be %d (got %d)", localName, SchemaVersionV2, raw.Version)
	}
	if len(raw.Description) > MaxDescriptionBytes {
		return CompiledWorkflow{}, fmt.Errorf("workflow %s: description exceeds %d bytes", localName, MaxDescriptionBytes)
	}
	sliceHandle, err := ValidateSliceHandle(raw.Slice, account)
	if err != nil {
		return CompiledWorkflow{}, fmt.Errorf("workflow %s: %w", localName, err)
	}
	enabled := true
	if raw.Enabled != nil {
		enabled = *raw.Enabled
	}

	// Intersect shared filters with each trigger (H6).
	sharedFilter := convertEventFilter(raw.Filter)
	triggers := make([]TriggerSpec, 0, len(raw.On.Specs))
	isPreSubmit := false
	for _, ts := range raw.On.Specs {
		ts.Paths = IntersectStringLists(raw.Paths, ts.Paths)
		ts.Changes = IntersectStringLists(raw.Changes, ts.Changes)
		ts.Refs = IntersectStringLists(raw.Refs, ts.Refs)
		ts.Filter = IntersectEventFilters(sharedFilter, ts.Filter)
		if err := ValidateEventFilter(ts.Filter); err != nil {
			return CompiledWorkflow{}, fmt.Errorf("workflow %s: on.%s: %w", localName, ts.Event, err)
		}
		if (ts.Event == "changeset.reviewed" || ts.Event == "changeset.commented") && (ts.Filter == nil || ts.Filter.ExcludeSelf == nil) {
			if ts.Filter == nil {
				ts.Filter = &EventFilter{}
			}
			v := true
			ts.Filter.ExcludeSelf = &v
		}
		if ts.Class == TriggerClassPreSubmitComplete || ts.Class == TriggerClassPreSubmitPartial {
			isPreSubmit = true
		}
		triggers = append(triggers, ts)
	}
	if err := ValidateNoDirectCompletionCycle(id, triggers); err != nil {
		return CompiledWorkflow{}, err
	}

	inputs, err := parseInputs(raw.Inputs)
	if err != nil {
		return CompiledWorkflow{}, fmt.Errorf("workflow %s: %w", localName, err)
	}
	secrets, bindings, err := parseSecretListAndBindings(raw.Secrets)
	if err != nil {
		return CompiledWorkflow{}, fmt.Errorf("workflow %s: %w", localName, err)
	}
	reveal, err := validateReveal(raw.Reveal, secrets, "workflow "+localName)
	if err != nil {
		return CompiledWorkflow{}, err
	}
	egress, network, err := ValidateEgressAndNetwork(EgressMode(strings.TrimSpace(raw.Egress)), raw.Network)
	if err != nil {
		return CompiledWorkflow{}, fmt.Errorf("workflow %s: %w", localName, err)
	}
	caps, err := ValidateCapabilities(raw.Capabilities)
	if err != nil {
		return CompiledWorkflow{}, fmt.Errorf("workflow %s: %w", localName, err)
	}

	var effDefaults *WorkflowDefaults
	if raw.InheritDefaults {
		effDefaults = defaults
	}

	timeoutMS := DefaultTimeout.Milliseconds()
	if effDefaults != nil && effDefaults.TimeoutMS > 0 {
		timeoutMS = effDefaults.TimeoutMS
	}
	if raw.Timeout != "" {
		ms, err := parseDurationMS(raw.Timeout, "workflow "+localName+".timeout", DefaultTimeout)
		if err != nil {
			return CompiledWorkflow{}, err
		}
		timeoutMS = ms
	}

	// Exactly one execution body must be specified.
	bodyCount := 0
	if raw.Bash != nil {
		bodyCount++
	}
	if raw.Worker != nil {
		bodyCount++
	}
	if raw.HTTP != nil {
		bodyCount++
	}
	if raw.Agent != nil {
		bodyCount++
	}
	if strings.TrimSpace(raw.Uses) != "" {
		bodyCount++
	}
	if len(raw.Steps) > 0 {
		bodyCount++
	}
	if bodyCount != 1 {
		return CompiledWorkflow{}, fmt.Errorf("workflow %s: must specify exactly one of bash, worker, http, agent, uses, or steps (got %d)", localName, bodyCount)
	}

	var runsOn *RunsOn
	if raw.RunsOn.Set {
		ro := raw.RunsOn.Value
		if err := ValidateRunsOn(&ro, account); err != nil {
			return CompiledWorkflow{}, fmt.Errorf("workflow %s: %w", localName, err)
		}
		runsOn = &ro
	} else if effDefaults != nil && effDefaults.RunsOn != nil && len(raw.Steps) == 0 {
		ro := *effDefaults.RunsOn
		runsOn = &ro
	}

	wf := CompiledWorkflow{
		Account:         account,
		Folder:          canonFolder,
		ID:              id,
		LocalName:       localName,
		SourceOrigin:    "workflow_file",
		ConfigFile:      configFile,
		Name:            strings.TrimSpace(raw.Name),
		Description:     strings.TrimSpace(raw.Description),
		Slice:           sliceHandle,
		Enabled:         enabled,
		InheritDefaults: raw.InheritDefaults,
		Triggers:        triggers,
		Inputs:          inputs,
		TimeoutMS:       timeoutMS,
		Secrets:         secrets,
		SecretBindings:  bindings,
		Reveal:          reveal,
		Network:         network,
		Egress:          egress,
		Capabilities:    caps,
		RunsOn:          runsOn,
	}
	if raw.Concurrency.Set {
		cc := raw.Concurrency.Value
		wf.Concurrency = &cc
	}

	stepIDs := map[string]bool{}
	switch {
	case raw.Bash != nil:
		wf.ExecutorKind = ExecutorBash
		if wf.RunsOn == nil {
			if raw.Bash.Container != nil {
				wf.RunsOn = &RunsOn{TrustClass: TrustClassPool}
			} else {
				wf.RunsOn = &RunsOn{TrustClass: TrustClassHosted}
			}
		}
		var cSpec *ContainerSpec
		if raw.Bash.Container != nil {
			c, err := compileContainerSpec(raw.Bash.Container, services, "workflow "+localName+".bash.container")
			if err != nil {
				return CompiledWorkflow{}, err
			}
			cSpec = c
		} else if effDefaults != nil && effDefaults.Container != nil && wf.RunsOn.TrustClass != TrustClassHosted {
			cp := cloneContainerSpec(effDefaults.Container)
			cSpec = &cp
		}
		b, err := compileBashSpec(raw.Bash, effDefaults, cSpec, nil, nil, wf.RunsOn, len(reveal) > 0, services, "workflow "+localName+".bash")
		if err != nil {
			return CompiledWorkflow{}, err
		}
		wf.Bash = b

	case raw.Worker != nil:
		wf.ExecutorKind = ExecutorWorker
		if wf.RunsOn != nil && wf.RunsOn.TrustClass != TrustClassHosted {
			return CompiledWorkflow{}, fmt.Errorf("workflow %s: worker execution requires runs_on: hosted", localName)
		}
		wf.RunsOn = &RunsOn{TrustClass: TrustClassHosted}
		entry, err := ValidateRelativePath(raw.Worker.Entry, "worker.entry")
		if err != nil {
			return CompiledWorkflow{}, fmt.Errorf("workflow %s: %w", localName, err)
		}
		wf.Worker = &WorkerSpec{Entry: entry}

	case raw.HTTP != nil:
		wf.ExecutorKind = ExecutorHTTP
		if wf.RunsOn != nil {
			return CompiledWorkflow{}, fmt.Errorf("workflow %s: http execution runs on the server and does not take runs_on", localName)
		}
		hs, err := compileHTTPSpec(raw.HTTP, secrets, "workflow "+localName+".http")
		if err != nil {
			return CompiledWorkflow{}, err
		}
		wf.HTTP = hs

	case raw.Agent != nil:
		wf.ExecutorKind = ExecutorAgent
		if wf.RunsOn == nil || wf.RunsOn.TrustClass != TrustClassSelfHosted {
			return CompiledWorkflow{}, fmt.Errorf("workflow %s: agent execution requires runs_on: { self_hosted: [...] }", localName)
		}
		as, err := compileAgentSpec(raw.Agent, "workflow "+localName+".agent")
		if err != nil {
			return CompiledWorkflow{}, err
		}
		wf.Agent = as

	case strings.TrimSpace(raw.Uses) != "":
		wf.ExecutorKind = ExecutorUses
		us, err := compileUsesSpec(raw.Uses, raw.With, "workflow "+localName)
		if err != nil {
			return CompiledWorkflow{}, err
		}
		wf.Uses = us

	case len(raw.Steps) > 0:
		wf.ExecutorKind = ExecutorSteps
		if len(raw.Steps) > MaxSteps {
			return CompiledWorkflow{}, fmt.Errorf("workflow %s: steps exceeds max %d", localName, MaxSteps)
		}
		steps := make([]CompiledStep, 0, len(raw.Steps))
		for idx, rs := range raw.Steps {
			cs, err := compileStep(idx, rs, account, wf, effDefaults, services, isPreSubmit)
			if err != nil {
				return CompiledWorkflow{}, fmt.Errorf("workflow %s: %w", localName, err)
			}
			if stepIDs[cs.ID] {
				return CompiledWorkflow{}, fmt.Errorf("workflow %s: duplicate step id %q", localName, cs.ID)
			}
			stepIDs[cs.ID] = true
			steps = append(steps, cs)
		}
		wf.Steps = steps
	}

	// Checks declaration (single-check shorthand check: true OR explicit checks: map).
	if raw.Check != nil && len(raw.Checks) > 0 {
		return CompiledWorkflow{}, fmt.Errorf("workflow %s: cannot set both check: and checks:", localName)
	}
	checksMap := map[string]CompiledCheck{}
	if raw.Check != nil && *raw.Check {
		checksMap[id] = CompiledCheck{
			Key:           id,
			LocalName:     localName,
			DisplayName:   wf.Name,
			Required:      true,
			ProducerMode:  ProducerWorkflow,
			LocalCI:       defaultLocalCI(effDefaults),
			BaseSensitive: true,
		}
	}
	if len(raw.Checks) > 0 {
		cNames := make([]string, 0, len(raw.Checks))
		for k := range raw.Checks {
			cNames = append(cNames, k)
		}
		sort.Strings(cNames)
		for _, cn := range cNames {
			cc, err := compileCheckDeclaration(account, canonFolder, cn, raw.Checks[cn], effDefaults, wf.ExecutorKind, stepIDs)
			if err != nil {
				return CompiledWorkflow{}, fmt.Errorf("workflow %s: %w", localName, err)
			}
			checksMap[cc.Key] = cc
		}
	}
	if len(checksMap) > 0 {
		if sliceHandle != "" {
			return CompiledWorkflow{}, fmt.Errorf("workflow %s: slice-bound workflows cannot declare required patchset checks", localName)
		}
		if err := ValidateMandatoryGateCoverage(triggers, checksMap); err != nil {
			return CompiledWorkflow{}, fmt.Errorf("workflow %s: %w", localName, err)
		}
		wf.Checks = checksMap
	}

	var rawRetry RetrySpec
	if raw.Retry != nil {
		rawRetry = RetrySpec{
			MaxAttempts:      raw.Retry.MaxAttempts,
			On:               cloneStrings(raw.Retry.On),
			Idempotency:      raw.Retry.Idempotency,
			AllowSideEffects: raw.Retry.AllowSideEffects,
		}
	}
	retry, err := ValidateRetryPolicy(rawRetry, wf.ExecutorKind, wf.RunsOn, wf.Egress, isPreSubmit)
	if err != nil {
		return CompiledWorkflow{}, fmt.Errorf("workflow %s: %w", localName, err)
	}
	wf.Retry = retry
	wf.RevisionDigest = ComputeRevisionDigest(&wf)
	return wf, nil
}

func compileCheckDeclaration(account, folder, localName string, raw rawCheckDecl, defaults *WorkflowDefaults, kind ExecutorKind, stepIDs map[string]bool) (CompiledCheck, error) {
	key, err := QualifyID(account, folder, localName)
	if err != nil {
		return CompiledCheck{}, fmt.Errorf("checks.%s: %w", localName, err)
	}
	required := true
	if raw.Required != nil {
		required = *raw.Required
	}
	from := strings.TrimSpace(raw.From)
	if from == "" {
		from = "workflow"
	}
	var mode CheckProducerMode
	var stepID string
	switch {
	case from == "workflow":
		mode = ProducerWorkflow
	case from == "explicit":
		mode = ProducerExplicit
	case strings.HasPrefix(from, "steps."):
		if kind != ExecutorSteps {
			return CompiledCheck{}, fmt.Errorf("checks.%s.from=%q requires a multi-step workflow", localName, from)
		}
		stepID = strings.TrimPrefix(from, "steps.")
		if !stepIDs[stepID] {
			return CompiledCheck{}, fmt.Errorf("checks.%s.from=%q references unknown step %q", localName, from, stepID)
		}
		mode = ProducerStep
	default:
		return CompiledCheck{}, fmt.Errorf("checks.%s.from %q must be 'workflow', 'explicit', or 'steps.<id>'", localName, from)
	}
	localCI := defaultLocalCI(defaults)
	if raw.LocalCI != "" {
		lci, err := parseLocalCIPolicy(raw.LocalCI, "checks."+localName+".local_ci")
		if err != nil {
			return CompiledCheck{}, err
		}
		localCI = lci
	}
	baseSensitive := true
	if raw.BaseSensitive != nil {
		baseSensitive = *raw.BaseSensitive
	}
	reuseOnRebase := false
	if raw.ReuseOnRebase != nil {
		reuseOnRebase = *raw.ReuseOnRebase
	}
	if reuseOnRebase && (baseSensitive || len(raw.DependencyPaths) == 0) {
		return CompiledCheck{}, fmt.Errorf("checks.%s: reuse_on_rebase: true requires base_sensitive: false and explicit non-empty dependency_paths", localName)
	}
	return CompiledCheck{
		Key:               key,
		LocalName:         localName,
		DisplayName:       strings.TrimSpace(raw.DisplayName),
		Required:          required,
		ProducerMode:      mode,
		ProducerStepID:    stepID,
		LocalCI:           localCI,
		BaseSensitive:     baseSensitive,
		ReuseOnRebase:     reuseOnRebase,
		DependencyPaths:   cloneStrings(raw.DependencyPaths),
		InvalidationPaths: cloneStrings(raw.InvalidationPaths),
	}, nil
}

func compileStep(idx int, raw rawStepSpec, account string, parent CompiledWorkflow, defaults *WorkflowDefaults, services map[string]ServiceSpec, isPreSubmit bool) (CompiledStep, error) {
	stepID := strings.TrimSpace(raw.ID)
	if !stepIDPattern.MatchString(stepID) {
		return CompiledStep{}, fmt.Errorf("steps[%d].id %q must match ^[a-z][a-z0-9_-]{0,63}$", idx, raw.ID)
	}
	cond := strings.TrimSpace(raw.If)
	if cond == "" {
		cond = "success"
	}
	switch cond {
	case "success", "failure", "always":
	default:
		return CompiledStep{}, fmt.Errorf("steps.%s.if %q must be success, failure, or always", stepID, cond)
	}

	stepSecrets, _, err := parseSecretListAndBindings(raw.Secrets)
	if err != nil {
		return CompiledStep{}, fmt.Errorf("steps.%s: %w", stepID, err)
	}
	if len(stepSecrets) == 0 {
		stepSecrets = cloneStrings(parent.Secrets)
	}
	stepReveal := cloneStrings(raw.Reveal)
	if len(stepReveal) == 0 {
		stepReveal = cloneStrings(parent.Reveal)
	}
	stepEgress := EgressMode(strings.TrimSpace(raw.Egress))
	stepNet := cloneStrings(raw.Network)
	if stepEgress == "" && len(stepNet) == 0 {
		stepEgress = parent.Egress
		stepNet = cloneStrings(parent.Network)
	} else {
		stepEgress, stepNet, err = ValidateEgressAndNetwork(stepEgress, stepNet)
		if err != nil {
			return CompiledStep{}, fmt.Errorf("steps.%s: %w", stepID, err)
		}
	}
	stepCaps := cloneStrings(parent.Capabilities)
	if len(raw.Capabilities) > 0 {
		stepCaps, err = ValidateCapabilities(raw.Capabilities)
		if err != nil {
			return CompiledStep{}, fmt.Errorf("steps.%s: %w", stepID, err)
		}
	}
	stepTimeoutMS := parent.TimeoutMS
	if raw.Timeout != "" {
		ms, err := parseDurationMS(raw.Timeout, "steps."+stepID+".timeout", 0)
		if err != nil {
			return CompiledStep{}, err
		}
		stepTimeoutMS = ms
	}
	// Enforce parent-to-child permission ceiling (H5).
	effTimeout, err := ValidatePermissionCeiling(
		parent.Secrets, stepSecrets,
		parent.Reveal, stepReveal,
		parent.Network, stepNet,
		parent.Egress, stepEgress,
		parent.Capabilities, stepCaps,
		parent.TimeoutMS, stepTimeoutMS,
		"steps."+stepID,
	)
	if err != nil {
		return CompiledStep{}, err
	}

	var runsOn *RunsOn
	if raw.RunsOn.Set {
		ro := raw.RunsOn.Value
		if err := ValidateRunsOn(&ro, account); err != nil {
			return CompiledStep{}, fmt.Errorf("steps.%s: %w", stepID, err)
		}
		runsOn = &ro
	} else if parent.RunsOn != nil {
		ro := *parent.RunsOn
		runsOn = &ro
	}

	bodyCount := 0
	if raw.Bash != nil {
		bodyCount++
	}
	if raw.Worker != nil {
		bodyCount++
	}
	if raw.HTTP != nil {
		bodyCount++
	}
	if raw.Agent != nil {
		bodyCount++
	}
	if strings.TrimSpace(raw.Uses) != "" {
		bodyCount++
	}
	if bodyCount != 1 {
		return CompiledStep{}, fmt.Errorf("steps.%s: must specify exactly one of bash, worker, http, agent, or uses", stepID)
	}

	step := CompiledStep{
		ID:              stepID,
		Name:            strings.TrimSpace(raw.Name),
		Condition:       cond,
		ContinueOnError: raw.ContinueOnError,
		TimeoutMS:       effTimeout,
		RunsOn:          runsOn,
		Secrets:         stepSecrets,
		Reveal:          stepReveal,
		Network:         stepNet,
		Egress:          stepEgress,
		Capabilities:    stepCaps,
	}

	switch {
	case raw.Bash != nil:
		step.ExecutorKind = ExecutorBash
		if step.RunsOn == nil {
			if raw.Bash.Container != nil {
				step.RunsOn = &RunsOn{TrustClass: TrustClassPool}
			} else {
				step.RunsOn = &RunsOn{TrustClass: TrustClassHosted}
			}
		}
		var cSpec *ContainerSpec
		if raw.Bash.Container != nil {
			c, err := compileContainerSpec(raw.Bash.Container, services, "steps."+stepID+".bash.container")
			if err != nil {
				return CompiledStep{}, err
			}
			cSpec = c
		}
		b, err := compileBashSpec(raw.Bash, defaults, cSpec, nil, nil, step.RunsOn, len(stepReveal) > 0, services, "steps."+stepID+".bash")
		if err != nil {
			return CompiledStep{}, err
		}
		step.Bash = b
	case raw.Worker != nil:
		step.ExecutorKind = ExecutorWorker
		step.RunsOn = &RunsOn{TrustClass: TrustClassHosted}
		entry, err := ValidateRelativePath(raw.Worker.Entry, "steps."+stepID+".worker.entry")
		if err != nil {
			return CompiledStep{}, err
		}
		step.Worker = &WorkerSpec{Entry: entry}
	case raw.HTTP != nil:
		step.ExecutorKind = ExecutorHTTP
		hs, err := compileHTTPSpec(raw.HTTP, stepSecrets, "steps."+stepID+".http")
		if err != nil {
			return CompiledStep{}, err
		}
		step.HTTP = hs
	case raw.Agent != nil:
		step.ExecutorKind = ExecutorAgent
		if step.RunsOn == nil || step.RunsOn.TrustClass != TrustClassSelfHosted {
			return CompiledStep{}, fmt.Errorf("steps.%s: agent execution requires runs_on: { self_hosted: [...] }", stepID)
		}
		as, err := compileAgentSpec(raw.Agent, "steps."+stepID+".agent")
		if err != nil {
			return CompiledStep{}, err
		}
		step.Agent = as
	case strings.TrimSpace(raw.Uses) != "":
		step.ExecutorKind = ExecutorUses
		us, err := compileUsesSpec(raw.Uses, raw.With, "steps."+stepID)
		if err != nil {
			return CompiledStep{}, err
		}
		step.Uses = us
	}

	var rawRetry RetrySpec
	if raw.Retry != nil {
		rawRetry = RetrySpec{
			MaxAttempts:      raw.Retry.MaxAttempts,
			On:               cloneStrings(raw.Retry.On),
			Idempotency:      raw.Retry.Idempotency,
			AllowSideEffects: raw.Retry.AllowSideEffects,
		}
	}
	retry, err := ValidateRetryPolicy(rawRetry, step.ExecutorKind, step.RunsOn, step.Egress, isPreSubmit)
	if err != nil {
		return CompiledStep{}, fmt.Errorf("steps.%s: %w", stepID, err)
	}
	step.Retry = retry
	return step, nil
}

func compileContainerSpec(raw *rawContainerSpec, services map[string]ServiceSpec, prefix string) (*ContainerSpec, error) {
	hasImg := strings.TrimSpace(raw.Image) != ""
	hasBuild := raw.Build != nil
	if hasImg && hasBuild {
		return nil, fmt.Errorf("%s: image and build are mutually exclusive", prefix)
	}
	c := &ContainerSpec{
		Image:              strings.TrimSpace(raw.Image),
		Setup:              cloneStrings(raw.Setup),
		Services:           cloneStrings(raw.Services),
		Memory:             strings.TrimSpace(raw.Memory),
		CPUs:               strings.TrimSpace(raw.CPUs),
		RegistryAuthSecret: strings.TrimSpace(raw.RegistryAuthSecret),
	}
	if hasImg {
		if err := validateOCIImage(c.Image, prefix+".image"); err != nil {
			return nil, err
		}
	}
	if hasBuild {
		df, err := ValidateRelativePath(raw.Build.Dockerfile, prefix+".build.dockerfile")
		if err != nil {
			return nil, err
		}
		ctxDir := strings.TrimSpace(raw.Build.Context)
		if ctxDir == "" {
			ctxDir = "."
		}
		btMS, err := parseDurationMS(raw.Build.Timeout, prefix+".build.timeout", 30*time.Minute)
		if err != nil {
			return nil, err
		}
		c.Build = &BuildSpec{
			Context:    ctxDir,
			Dockerfile: df,
			Inputs:     cloneStrings(raw.Build.Inputs),
			TimeoutMS:  btMS,
		}
	}
	if c.Memory != "" {
		if err := validateMemory(c.Memory, prefix+".memory"); err != nil {
			return nil, err
		}
	}
	if c.CPUs != "" {
		if err := validateCPUs(c.CPUs, prefix+".cpus"); err != nil {
			return nil, err
		}
	}
	if c.RegistryAuthSecret != "" && !secretNamePattern.MatchString(c.RegistryAuthSecret) {
		return nil, fmt.Errorf("%s.registry_auth_secret %q is invalid", prefix, c.RegistryAuthSecret)
	}
	if len(c.Services) > 0 {
		resolved, err := resolveNamedServices(c.Services, services, prefix)
		if err != nil {
			return nil, err
		}
		c.ResolvedServices = resolved
	}
	return c, nil
}

func resolveNamedServices(names []string, catalog map[string]ServiceSpec, prefix string) (map[string]ServiceSpec, error) {
	if len(names) == 0 {
		return nil, nil
	}
	out := make(map[string]ServiceSpec, len(names))
	for _, name := range names {
		svc, ok := catalog[name]
		if !ok {
			return nil, fmt.Errorf("%s.services: unknown service %q (declare it under services: in .gitslice/config.yaml)", prefix, name)
		}
		out[name] = svc
	}
	return out, nil
}

func compileBashSpec(raw *rawBashSpec, defaults *WorkflowDefaults, container *ContainerSpec, overrideCaches *[]rawCacheSpec, overrideWarmCaches *[]string, runsOn *RunsOn, hasReveal bool, services map[string]ServiceSpec, prefix string) (*BashSpec, error) {
	hasRun := strings.TrimSpace(raw.Run) != ""
	hasScript := strings.TrimSpace(raw.Script) != ""
	if hasRun == hasScript {
		return nil, fmt.Errorf("%s: specify exactly one of run or script", prefix)
	}
	if len(raw.Run) > MaxScriptBytes {
		return nil, fmt.Errorf("%s.run exceeds %d bytes", prefix, MaxScriptBytes)
	}
	scriptPath := ""
	if hasScript {
		sp, err := ValidateRelativePath(raw.Script, prefix+".script")
		if err != nil {
			return nil, err
		}
		scriptPath = sp
	}

	runtimeName := strings.TrimSpace(raw.Runtime)
	sizeName := strings.TrimSpace(raw.Size)
	if runsOn != nil && runsOn.TrustClass == TrustClassHosted {
		if container != nil {
			return nil, fmt.Errorf("%s: container (image/build/services) cannot be used with runs_on: hosted; use runs_on: pool or self_hosted", prefix)
		}
		if runtimeName == "" && defaults != nil && defaults.Runtime != "" {
			runtimeName = defaults.Runtime
		}
		if runtimeName == "" {
			runtimeName = "base"
		}
		switch runtimeName {
		case "base", "node", "python", "go", "cloud":
		default:
			return nil, fmt.Errorf("%s.runtime %q must be base, node, python, go, or cloud", prefix, runtimeName)
		}
		if sizeName == "" && defaults != nil && defaults.Size != "" {
			sizeName = defaults.Size
		}
		if sizeName == "" {
			sizeName = "lite"
		}
		switch sizeName {
		case "lite", "basic", "standard-1", "standard-2":
		default:
			return nil, fmt.Errorf("%s.size %q must be lite, basic, standard-1, or standard-2", prefix, sizeName)
		}
	} else {
		if runtimeName != "" || sizeName != "" {
			return nil, fmt.Errorf("%s: hosted runtime/size cannot be set when runs_on is %q", prefix, runsOn.TrustClass)
		}
		if runsOn != nil && runsOn.TrustClass == TrustClassPool && (container == nil || (container.Image == "" && container.Build == nil)) {
			return nil, fmt.Errorf("%s: runs_on: pool requires container.image or container.build", prefix)
		}
	}

	checkout := strings.TrimSpace(raw.Checkout)
	if checkout == "" && defaults != nil && defaults.Checkout != "" {
		checkout = defaults.Checkout
	}
	if checkout == "" {
		checkout = "none"
	}
	switch checkout {
	case "none", "folder", "account":
	default:
		return nil, fmt.Errorf("%s.checkout %q must be none, folder, or account", prefix, checkout)
	}

	workDir := strings.TrimSpace(raw.WorkingDir)
	if workDir == "" && defaults != nil && defaults.WorkingDir != "" {
		workDir = defaults.WorkingDir
	}
	if workDir == "" {
		workDir = "."
	}

	// Per-field env merge with explicit null deletion (H5).
	env := map[string]string{}
	if defaults != nil {
		for k, v := range defaults.Env {
			env[k] = v
		}
	}
	if raw.Env.Set {
		for k := range raw.Env.Deletes {
			delete(env, k)
		}
		for k, v := range raw.Env.Values {
			if err := validateEnvPair(prefix+".env", k, v, true); err != nil {
				return nil, err
			}
			env[k] = v
		}
	}
	if len(env) == 0 {
		env = nil
	}

	var caches []CacheSpec
	if overrideCaches != nil {
		caches = convertCaches(*overrideCaches)
	} else if len(raw.Caches) > 0 {
		caches = convertCaches(raw.Caches)
	} else if defaults != nil && len(defaults.Caches) > 0 {
		caches = append([]CacheSpec(nil), defaults.Caches...)
	}
	if err := ValidateCacheSpecs(caches, hasReveal); err != nil {
		return nil, fmt.Errorf("%s: %w", prefix, err)
	}

	var warmCaches []string
	if overrideWarmCaches != nil {
		warmCaches = cloneStrings(*overrideWarmCaches)
	} else if len(raw.WarmCaches) > 0 {
		warmCaches = cloneStrings(raw.WarmCaches)
	} else if defaults != nil && len(defaults.WarmCaches) > 0 {
		warmCaches = cloneStrings(defaults.WarmCaches)
	}

	inc := cloneStrings(raw.Include)
	if len(inc) == 0 && defaults != nil {
		inc = cloneStrings(defaults.Include)
	}
	exc := cloneStrings(raw.Exclude)
	if len(exc) == 0 && defaults != nil {
		exc = cloneStrings(defaults.Exclude)
	}

	_ = services
	return &BashSpec{
		Run:               raw.Run,
		Script:            scriptPath,
		Runtime:           runtimeName,
		Size:              sizeName,
		Container:         container,
		Checkout:          checkout,
		Include:           inc,
		Exclude:           exc,
		WorkingDir:        workDir,
		Env:               env,
		Caches:            caches,
		WarmCaches:        warmCaches,
		DependencyPaths:   cloneStrings(raw.DependencyPaths),
		InvalidationPaths: cloneStrings(raw.InvalidationPaths),
	}, nil
}

func compileHTTPSpec(raw *rawHTTPSpec, secrets []string, prefix string) (*HTTPSpec, error) {
	u := strings.TrimSpace(raw.URL)
	if u == "" || !strings.HasPrefix(u, "https://") {
		return nil, fmt.Errorf("%s.url must start with https://", prefix)
	}
	sign := strings.TrimSpace(raw.Sign)
	if sign != "" {
		if err := ensureSubset([]string{sign}, secrets, prefix+".sign"); err != nil {
			return nil, err
		}
	}
	return &HTTPSpec{
		URL:             u,
		Headers:         raw.Headers,
		Sign:            sign,
		WaitForCallback: raw.WaitForCallback,
	}, nil
}

func compileAgentSpec(raw *rawAgentSpec, prefix string) (*AgentSpec, error) {
	hasPrompt := strings.TrimSpace(raw.Prompt) != ""
	hasFile := strings.TrimSpace(raw.PromptFile) != ""
	if hasPrompt == hasFile {
		return nil, fmt.Errorf("%s: specify exactly one of prompt or prompt_file", prefix)
	}
	if len(raw.Prompt) > MaxPromptBytes {
		return nil, fmt.Errorf("%s.prompt exceeds %d bytes", prefix, MaxPromptBytes)
	}
	promptFile := ""
	if hasFile {
		pf, err := ValidateRelativePath(raw.PromptFile, prefix+".prompt_file")
		if err != nil {
			return nil, err
		}
		promptFile = pf
	}
	harness := strings.TrimSpace(raw.Harness)
	if harness == "" {
		harness = "auto"
	}
	switch harness {
	case "auto", "claude", "codex", "opencode", "agy", "custom":
	default:
		return nil, fmt.Errorf("%s.harness %q is invalid", prefix, harness)
	}
	role := strings.TrimSpace(raw.Role)
	if role == "" {
		role = "writer"
	}
	switch role {
	case "reader", "contributor", "writer":
	default:
		return nil, fmt.Errorf("%s.role %q must be reader, contributor, or writer (admin is forbidden)", prefix, role)
	}
	sandbox := strings.TrimSpace(raw.Sandbox)
	if sandbox == "" {
		sandbox = "container"
	}
	switch sandbox {
	case "container", "host":
	default:
		return nil, fmt.Errorf("%s.sandbox %q must be container or host", prefix, sandbox)
	}
	maxCS := raw.MaxChangesets
	if maxCS == 0 {
		maxCS = 3
	}
	if maxCS < 1 || maxCS > 20 {
		return nil, fmt.Errorf("%s.max_changesets must be 1..20", prefix)
	}
	maxTurns := raw.MaxTurns
	if maxTurns == 0 {
		maxTurns = 40
	}
	if maxTurns < 1 || maxTurns > 200 {
		return nil, fmt.Errorf("%s.max_turns must be 1..200", prefix)
	}
	allowedTools := cloneStrings(raw.AllowedTools)
	if len(allowedTools) == 0 {
		// Default least-privilege MCP tool allowlist (H20).
		allowedTools = []string{"read_file", "list_directory", "search", "codebase_map", "search_code", "find_symbols", "go_to_definition", "symbol_hover", "find_references", "history", "blame", "validate_changeset", "get_changeset", "create_changeset", "update_changeset"}
	}
	return &AgentSpec{
		Harness:               harness,
		Model:                 strings.TrimSpace(raw.Model),
		Role:                  role,
		WritePaths:            cloneStrings(raw.WritePaths),
		AllowedTools:          allowedTools,
		MaxChangesets:         maxCS,
		MaxTurns:              maxTurns,
		Prompt:                raw.Prompt,
		PromptFile:            promptFile,
		AllowUntrustedTrigger: raw.AllowUntrustedTrigger,
		Sandbox:               sandbox,
		Image:                 strings.TrimSpace(raw.Image),
		WarmCache:             raw.WarmCache,
		Env:                   raw.Env,
	}, nil
}

func compileUsesSpec(rawRef string, rawWith map[string]any, prefix string) (*UsesSpec, error) {
	ref, err := ParseUsesRef(rawRef)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", prefix, err)
	}
	with := map[string]string{}
	if len(rawWith) > 0 {
		keys := make([]string, 0, len(rawWith))
		for k := range rawWith {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if !inputNamePattern.MatchString(k) {
				return nil, fmt.Errorf("%s.with.%q: invalid input name", prefix, k)
			}
			val := ""
			if rawWith[k] != nil {
				val = fmt.Sprint(rawWith[k])
			}
			if len(val) > MaxInputValueBytes {
				return nil, fmt.Errorf("%s.with.%s exceeds %d bytes", prefix, k, MaxInputValueBytes)
			}
			with[k] = val
		}
	}
	return &UsesSpec{Ref: ref, With: with}, nil
}

func parseLocalCIPolicy(raw, field string) (LocalCIPolicy, error) {
	switch LocalCIPolicy(strings.TrimSpace(raw)) {
	case LocalCIReview:
		return LocalCIReview, nil
	case LocalCITrusted:
		return LocalCITrusted, nil
	case LocalCIOff:
		return LocalCIOff, nil
	default:
		return "", fmt.Errorf("%s %q must be review, trusted, or off", field, raw)
	}
}

func defaultLocalCI(defaults *WorkflowDefaults) LocalCIPolicy {
	if defaults != nil && defaults.LocalCI != "" {
		return defaults.LocalCI
	}
	return LocalCIReview
}

func validateReveal(reveal, secrets []string, prefix string) ([]string, error) {
	if len(reveal) == 0 {
		return nil, nil
	}
	allowed := make(map[string]bool, len(secrets)+1)
	for _, s := range secrets {
		allowed[s] = true
	}
	allowed["RUN_TOKEN"] = true
	out := make([]string, 0, len(reveal))
	seen := map[string]bool{}
	for _, r := range reveal {
		r = strings.TrimSpace(r)
		if !allowed[r] {
			return nil, fmt.Errorf("%s.reveal: %q must be declared in secrets: (or RUN_TOKEN)", prefix, r)
		}
		if !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	sort.Strings(out)
	return out, nil
}

func convertCaches(raw []rawCacheSpec) []CacheSpec {
	out := make([]CacheSpec, 0, len(raw))
	for _, r := range raw {
		out = append(out, CacheSpec{
			Key:                    strings.TrimSpace(r.Key),
			RestoreKeys:            cloneStrings(r.RestoreKeys),
			Paths:                  cloneStrings(r.Paths),
			ShareWithUntrustedRead: r.ShareWithUntrustedRead,
			AllowWithReveal:        r.AllowWithReveal,
		})
	}
	return out
}

func cloneContainerSpec(in *ContainerSpec) ContainerSpec {
	cp := *in
	if in.Build != nil {
		b := *in.Build
		b.Inputs = cloneStrings(in.Build.Inputs)
		cp.Build = &b
	}
	cp.Setup = cloneStrings(in.Setup)
	cp.Services = cloneStrings(in.Services)
	if len(in.ResolvedServices) > 0 {
		cp.ResolvedServices = make(map[string]ServiceSpec, len(in.ResolvedServices))
		for k, v := range in.ResolvedServices {
			cp.ResolvedServices[k] = v
		}
	}
	return cp
}

// LoadFolder compiles all v2 workflow definitions in a folder:
//  1. <folder>/.gitslice/config.yaml (defaults, services, and checks: sugar)
//  2. <folder>/.gitslice/workflows/*.{yaml,yml} (full workflows)
//
// Legacy .gitslice/automations/*.yaml files are rejected with a deterministic diagnostic,
// and implicit .gitslice/Dockerfile auto-wiring is never performed.
func LoadFolder(ctx context.Context, tree TreeReader, rootTreeID, account, folder string, notFoundErr error) (*CompiledFolder, error) {
	acct, canonFolder, err := NormalizeFolder(folder)
	if err != nil {
		return nil, err
	}
	if account == "" {
		account = acct
	}
	isNotFound := func(err error) bool {
		if err == nil {
			return false
		}
		return errors.Is(err, ErrNotFound) || (notFoundErr != nil && errors.Is(err, notFoundErr))
	}

	out := &CompiledFolder{
		Account:   account,
		Folder:    canonFolder,
		Workflows: map[string]CompiledWorkflow{},
	}
	seenFile := map[string]string{}
	disabled := map[string]bool{}

	addWF := func(wf CompiledWorkflow) {
		if prev, dup := seenFile[wf.LocalName]; dup {
			if !disabled[wf.LocalName] {
				delete(out.Workflows, wf.LocalName)
				disabled[wf.LocalName] = true
			}
			out.Problems = append(out.Problems, FolderProblem{
				Folder:  canonFolder,
				File:    wf.ConfigFile,
				Name:    wf.LocalName,
				Code:    "duplicate_id",
				Message: fmt.Sprintf("workflow %s: duplicate definition in %s and %s; disabled until resolved", wf.ID, prev, wf.ConfigFile),
			})
			return
		}
		seenFile[wf.LocalName] = wf.ConfigFile
		out.Workflows[wf.LocalName] = wf
	}

	// 1. .gitslice/config.yaml
	cfgPath := canonFolder + "/.gitslice/config.yaml"
	cfgBytes, err := tree.ReadFile(ctx, rootTreeID, cfgPath)
	if err == nil {
		out.Found = true
		defs, svcs, wfs, probs, cerr := CompileConfig(account, canonFolder, cfgPath, cfgBytes)
		if cerr != nil {
			out.Problems = append(out.Problems, FolderProblem{
				Folder:  canonFolder,
				File:    cfgPath,
				Code:    "config_invalid",
				Message: cerr.Error(),
			})
		} else {
			out.Defaults = defs
			out.Services = svcs
			out.Problems = append(out.Problems, probs...)
			names := make([]string, 0, len(wfs))
			for k := range wfs {
				names = append(names, k)
			}
			sort.Strings(names)
			for _, k := range names {
				addWF(wfs[k])
			}
		}
	} else if !isNotFound(err) {
		return nil, fmt.Errorf("read %s: %w", cfgPath, err)
	}

	// 2. .gitslice/workflows/*.{yaml,yml} & reject legacy .gitslice/automations/*
	if lister, ok := tree.(DirLister); ok {
		legacyDir := canonFolder + "/.gitslice/automations"
		if legacyEntries, lerr := lister.ListDir(ctx, rootTreeID, legacyDir); lerr == nil && len(legacyEntries) > 0 {
			out.Found = true
			sort.Strings(legacyEntries)
			for _, p := range legacyEntries {
				out.Problems = append(out.Problems, FolderProblem{
					Folder:  canonFolder,
					File:    p,
					Code:    "legacy_automations_dir",
					Message: ".gitslice/automations/ is retired in v2; move workflow definitions to .gitslice/workflows/*.yaml",
				})
			}
		} else if lerr != nil && !isNotFound(lerr) {
			return nil, fmt.Errorf("list %s: %w", legacyDir, lerr)
		}

		wfDir := canonFolder + "/.gitslice/workflows"
		entries, lerr := lister.ListDir(ctx, rootTreeID, wfDir)
		if lerr != nil && !isNotFound(lerr) {
			return nil, fmt.Errorf("list %s: %w", wfDir, lerr)
		}
		sort.Strings(entries)
		for _, p := range entries {
			base := path.Base(p)
			var localName string
			switch {
			case strings.HasSuffix(base, ".yaml"):
				localName = strings.TrimSuffix(base, ".yaml")
			case strings.HasSuffix(base, ".yml"):
				localName = strings.TrimSuffix(base, ".yml")
			default:
				continue
			}
			data, rerr := tree.ReadFile(ctx, rootTreeID, p)
			if isNotFound(rerr) {
				continue
			}
			if rerr != nil {
				return nil, fmt.Errorf("read %s: %w", p, rerr)
			}
			out.Found = true
			wf, werr := CompileWorkflowFile(account, canonFolder, p, localName, data, out.Defaults, out.Services)
			if werr != nil {
				out.Problems = append(out.Problems, FolderProblem{
					Folder:  canonFolder,
					File:    p,
					Name:    localName,
					Code:    "workflow_invalid",
					Message: werr.Error(),
				})
				continue
			}
			addWF(wf)
		}
	}

	return out, nil
}

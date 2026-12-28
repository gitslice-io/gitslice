package workflowspec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"sort"
	"strings"
)

type rawTemplateFile struct {
	Version      int                     `yaml:"version"`
	Kind         string                  `yaml:"kind"`
	Name         string                  `yaml:"name"`
	Description  string                  `yaml:"description"`
	Inputs       map[string]rawInputSpec `yaml:"inputs"`
	Outputs      map[string]OutputSpec   `yaml:"outputs"`
	Secrets      []string                `yaml:"secrets"`
	Reveal       []string                `yaml:"reveal"`
	Network      []string                `yaml:"network"`
	Egress       string                  `yaml:"egress"`
	Capabilities []string                `yaml:"capabilities"`
	Timeout      string                  `yaml:"timeout"`
	Retry        *rawRetryConfig         `yaml:"retry"`
	RunsOn       rawRunsOn               `yaml:"runs_on"`
	Bash         *rawBashSpec            `yaml:"bash"`
	Worker       *rawWorkerSpec          `yaml:"worker"`
	HTTP         *rawHTTPSpec            `yaml:"http"`
	Agent        *rawAgentSpec           `yaml:"agent"`
	Uses         string                  `yaml:"uses"`
	With         map[string]any          `yaml:"with"`
}

// ParseUsesRef parses //<account>[/<dir>...]/<name>[@<tag>|@sha256:<commit>].
func ParseUsesRef(raw string) (UsesRef, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return UsesRef{}, fmt.Errorf("uses reference is empty")
	}
	pathPart := trimmed
	pin := ""
	if at := strings.LastIndex(trimmed, "@"); at >= 0 {
		pathPart = trimmed[:at]
		pin = strings.TrimSpace(trimmed[at+1:])
		if pin == "" {
			return UsesRef{}, fmt.Errorf("uses %q: empty version pin after @", raw)
		}
	}
	if strings.HasPrefix(pathPart, "//") {
		pathPart = "/" + strings.TrimPrefix(pathPart, "//")
	}
	if !strings.HasPrefix(pathPart, "/") {
		return UsesRef{}, fmt.Errorf("uses %q: must start with //<account>/...", raw)
	}
	if strings.Contains(pathPart, "..") {
		return UsesRef{}, fmt.Errorf("uses %q: must not contain '..'", raw)
	}
	cleaned := path.Clean(pathPart)
	segs := strings.Split(strings.TrimPrefix(cleaned, "/"), "/")
	if len(segs) < 2 {
		return UsesRef{}, fmt.Errorf("uses %q: expected //<account>[/<dir>]/<name>", raw)
	}
	for _, seg := range segs {
		if seg == ".gitslice" {
			return UsesRef{}, fmt.Errorf("uses %q: templates must live outside .gitslice/", raw)
		}
	}
	account := segs[0]
	name := segs[len(segs)-1]
	if err := ValidateLocalName(name); err != nil {
		return UsesRef{}, fmt.Errorf("uses %q: invalid template name %q (omit .yaml extension)", raw, name)
	}
	folder := "/" + strings.Join(segs[:len(segs)-1], "/")
	id := strings.Join(segs[1:], "/")

	pinKind := ""
	if pin != "" {
		if strings.HasPrefix(pin, "sha256:") {
			if !commitPinPattern.MatchString(pin) {
				return UsesRef{}, fmt.Errorf("uses %q: invalid commit pin %q", raw, pin)
			}
			pinKind = "commit"
		} else {
			if !tagPinPattern.MatchString(pin) || strings.Contains(pin, "..") {
				return UsesRef{}, fmt.Errorf("uses %q: invalid tag pin %q", raw, pin)
			}
			pinKind = "tag"
		}
	}
	return UsesRef{
		Raw:     trimmed,
		Account: account,
		Folder:  folder,
		Name:    name,
		ID:      id,
		Pin:     pin,
		PinKind: pinKind,
	}, nil
}

// ParseTemplate parses a standalone v2 reusable template file (version: 2, kind: template).
func ParseTemplate(data []byte) (*CompiledTemplate, error) {
	var raw rawTemplateFile
	if err := decodeStrictYAML(data, &raw); err != nil {
		return nil, err
	}
	if raw.Version != SchemaVersionV2 {
		return nil, fmt.Errorf("template version must be %d (got %d)", SchemaVersionV2, raw.Version)
	}
	if strings.TrimSpace(raw.Kind) != "template" {
		return nil, fmt.Errorf("template must declare kind: template (got %q)", raw.Kind)
	}
	inputs, err := parseInputs(raw.Inputs)
	if err != nil {
		return nil, err
	}
	for outKey := range raw.Outputs {
		if !ValidOutputKey(outKey) {
			return nil, fmt.Errorf("outputs.%q: invalid output key", outKey)
		}
	}
	secrets, _, err := parseSecretListAndBindings(rawSecrets{List: raw.Secrets})
	if err != nil {
		return nil, err
	}
	reveal, err := validateReveal(raw.Reveal, secrets, "template")
	if err != nil {
		return nil, err
	}
	egress, network, err := ValidateEgressAndNetwork(EgressMode(strings.TrimSpace(raw.Egress)), raw.Network)
	if err != nil {
		return nil, err
	}
	caps, err := ValidateCapabilities(raw.Capabilities)
	if err != nil {
		return nil, err
	}
	timeoutMS, err := parseDurationMS(raw.Timeout, "template.timeout", DefaultTimeout)
	if err != nil {
		return nil, err
	}
	var runsOn *RunsOn
	if raw.RunsOn.Set {
		ro := raw.RunsOn.Value
		if err := ValidateRunsOn(&ro, ""); err != nil {
			return nil, err
		}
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
		return nil, fmt.Errorf("template must specify exactly one of bash, worker, http, agent, or uses (got %d)", bodyCount)
	}

	tpl := &CompiledTemplate{
		Version:      raw.Version,
		Kind:         "template",
		Name:         strings.TrimSpace(raw.Name),
		Description:  strings.TrimSpace(raw.Description),
		Inputs:       inputs,
		Outputs:      raw.Outputs,
		Secrets:      secrets,
		Reveal:       reveal,
		Network:      network,
		Egress:       egress,
		Capabilities: caps,
		TimeoutMS:    timeoutMS,
		RunsOn:       runsOn,
	}

	switch {
	case raw.Bash != nil:
		tpl.ExecutorKind = ExecutorBash
		if tpl.RunsOn == nil {
			if raw.Bash.Container != nil {
				tpl.RunsOn = &RunsOn{TrustClass: TrustClassPool}
			} else {
				tpl.RunsOn = &RunsOn{TrustClass: TrustClassHosted}
			}
		}
		var cSpec *ContainerSpec
		if raw.Bash.Container != nil {
			c, err := compileContainerSpec(raw.Bash.Container, nil, "template.bash.container")
			if err != nil {
				return nil, err
			}
			cSpec = c
		}
		b, err := compileBashSpec(raw.Bash, nil, cSpec, nil, nil, tpl.RunsOn, len(reveal) > 0, nil, "template.bash")
		if err != nil {
			return nil, err
		}
		tpl.Bash = b
	case raw.Worker != nil:
		tpl.ExecutorKind = ExecutorWorker
		tpl.RunsOn = &RunsOn{TrustClass: TrustClassHosted}
		entry, err := ValidateRelativePath(raw.Worker.Entry, "template.worker.entry")
		if err != nil {
			return nil, err
		}
		tpl.Worker = &WorkerSpec{Entry: entry}
	case raw.HTTP != nil:
		tpl.ExecutorKind = ExecutorHTTP
		hs, err := compileHTTPSpec(raw.HTTP, secrets, "template.http")
		if err != nil {
			return nil, err
		}
		tpl.HTTP = hs
	case raw.Agent != nil:
		tpl.ExecutorKind = ExecutorAgent
		if tpl.RunsOn == nil || tpl.RunsOn.TrustClass != TrustClassSelfHosted {
			return nil, fmt.Errorf("template agent execution requires runs_on: { self_hosted: [...] }")
		}
		as, err := compileAgentSpec(raw.Agent, "template.agent")
		if err != nil {
			return nil, err
		}
		tpl.Agent = as
	case strings.TrimSpace(raw.Uses) != "":
		tpl.ExecutorKind = ExecutorUses
		us, err := compileUsesSpec(raw.Uses, raw.With, "template")
		if err != nil {
			return nil, err
		}
		tpl.Uses = us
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
	retry, err := ValidateRetryPolicy(rawRetry, tpl.ExecutorKind, tpl.RunsOn, tpl.Egress, false)
	if err != nil {
		return nil, err
	}
	tpl.Retry = retry
	return tpl, nil
}

// ResolvedTemplateSource is returned by TemplateLoader for one hop of transitive resolution.
type ResolvedTemplateSource struct {
	CommitID    string
	TreeID      string
	FilePath    string
	YAMLBytes   []byte
	ScriptBytes map[string][]byte // relative script/worker/prompt file hashes inside template folder
}

// TemplateLoader loads and authorizes a template reference at compile or invocation time (H8).
type TemplateLoader interface {
	// LoadAndAuthorize resolves ref for callerAccount/callerFolder, enforcing:
	//  - same-account read containment
	//  - cross-account public slice or explicit cross-account grant + immutable pin
	LoadAndAuthorize(ctx context.Context, callerAccount, callerFolder string, ref UsesRef) (*ResolvedTemplateSource, error)
}

// ResolvedTemplateChain holds the final leaf template and all transitive pins.
type ResolvedTemplateChain struct {
	Leaf             *CompiledTemplate
	LeafSourceFolder string
	LeafTreeID       string
	Pins             []TemplatePin
	EffectiveTimeout int64
}

// ResolveTemplateChain transitively resolves uses: references up to MaxTemplateDepth (4),
// enforcing cycle detection, per-hop access authorization (H8), and caller-bounded
// security ceilings across the entire call graph.
func ResolveTemplateChain(ctx context.Context, loader TemplateLoader, caller CompiledWorkflow, rootUses UsesSpec) (*ResolvedTemplateChain, error) {
	if loader == nil {
		return nil, fmt.Errorf("template loader is nil")
	}
	// Map caller secret slots to the set of declared slot names.
	callerSecretSlots := make([]string, 0, len(caller.Secrets)+len(caller.SecretBindings))
	if len(caller.SecretBindings) > 0 {
		for slot := range caller.SecretBindings {
			callerSecretSlots = append(callerSecretSlots, slot)
		}
	} else {
		callerSecretSlots = append(callerSecretSlots, caller.Secrets...)
	}
	sort.Strings(callerSecretSlots)

	callerRevealSlots := make([]string, 0, len(caller.Reveal))
	if len(caller.SecretBindings) > 0 {
		revSet := make(map[string]bool, len(caller.Reveal))
		for _, r := range caller.Reveal {
			revSet[r] = true
		}
		for slot, callerSecret := range caller.SecretBindings {
			if revSet[callerSecret] {
				callerRevealSlots = append(callerRevealSlots, slot)
			}
		}
		if revSet["RUN_TOKEN"] {
			callerRevealSlots = append(callerRevealSlots, "RUN_TOKEN")
		}
	} else {
		callerRevealSlots = append(callerRevealSlots, caller.Reveal...)
	}
	sort.Strings(callerRevealSlots)

	visited := map[string]bool{}
	var pins []TemplatePin
	curRef := rootUses.Ref
	curCallerAcct := caller.Account
	curCallerFolder := caller.Folder
	effTimeout := caller.TimeoutMS

	for depth := 1; depth <= MaxTemplateDepth; depth++ {
		if curRef.Account != curCallerAcct && curRef.Pin == "" {
			return nil, fmt.Errorf("uses %q: cross-account template references must be pinned with @sha256:<commit> or an immutable @<tag>", curRef.Raw)
		}
		visitKey := curRef.Account + ":" + curRef.ID + "@" + curRef.Pin
		if visited[visitKey] {
			return nil, fmt.Errorf("uses %q: transitive template cycle detected", curRef.Raw)
		}
		visited[visitKey] = true

		src, err := loader.LoadAndAuthorize(ctx, curCallerAcct, curCallerFolder, curRef)
		if err != nil {
			return nil, fmt.Errorf("uses %q: %w", curRef.Raw, err)
		}
		tpl, err := ParseTemplate(src.YAMLBytes)
		if err != nil {
			return nil, fmt.Errorf("uses %q: %w", curRef.Raw, err)
		}

		// Enforce caller-bounded security ceilings at every transitive hop (H8).
		effTimeout, err = ValidatePermissionCeiling(
			callerSecretSlots, tpl.Secrets,
			callerRevealSlots, tpl.Reveal,
			caller.Network, tpl.Network,
			caller.Egress, tpl.Egress,
			caller.Capabilities, tpl.Capabilities,
			effTimeout, tpl.TimeoutMS,
			fmt.Sprintf("template %s", curRef.Raw),
		)
		if err != nil {
			return nil, err
		}

		var scriptHashes []string
		if len(src.ScriptBytes) > 0 {
			sKeys := make([]string, 0, len(src.ScriptBytes))
			for k := range src.ScriptBytes {
				sKeys = append(sKeys, k)
			}
			sort.Strings(sKeys)
			for _, k := range sKeys {
				h := sha256.Sum256(src.ScriptBytes[k])
				scriptHashes = append(scriptHashes, k+"=sha256:"+hex.EncodeToString(h[:]))
			}
		}
		contentSum := sha256.Sum256(src.YAMLBytes)
		pins = append(pins, TemplatePin{
			Ref:          curRef.Raw,
			Account:      curRef.Account,
			Folder:       curRef.Folder,
			File:         src.FilePath,
			CommitID:     src.CommitID,
			TreeID:       src.TreeID,
			ContentHash:  "sha256:" + hex.EncodeToString(contentSum[:]),
			ScriptHashes: scriptHashes,
		})

		if tpl.ExecutorKind != ExecutorUses {
			return &ResolvedTemplateChain{
				Leaf:             tpl,
				LeafSourceFolder: curRef.Folder,
				LeafTreeID:       src.TreeID,
				Pins:             pins,
				EffectiveTimeout: effTimeout,
			}, nil
		}
		if depth == MaxTemplateDepth {
			return nil, fmt.Errorf("uses %q: transitive template nesting exceeds max depth %d", curRef.Raw, MaxTemplateDepth)
		}
		curCallerAcct = curRef.Account
		curCallerFolder = curRef.Folder
		curRef = tpl.Uses.Ref
	}
	return nil, fmt.Errorf("uses %q: exceeded max template depth %d", rootUses.Ref.Raw, MaxTemplateDepth)
}

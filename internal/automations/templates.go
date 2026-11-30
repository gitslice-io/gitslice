package automations

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"gitslice.io/gitslice/internal/storage"
)

// ResolvedTemplateTree identifies the concrete commit and root tree of a
// resolved template reference.
type ResolvedTemplateTree struct {
	CommitID      string
	RootTreeID    string
	ResolvedRef   string
	AvailableTags []string
}

// TemplateLookup resolves a UsesRef to a commit/tree and checks caller access.
type TemplateLookup interface {
	ResolveTemplateTree(ctx context.Context, callerAccount, callerCommitID, callerRootTreeID string, ref UsesRef) (*ResolvedTemplateTree, error)
}

// LoadedTemplate is a parsed on:[call] automation template loaded from a tree.
type LoadedTemplate struct {
	Ref           UsesRef
	Automation    Automation
	CommitID      string
	RootTreeID    string
	ResolvedRef   string
	AvailableTags []string
}

// ResolvedCall is a concrete executable automation produced by binding a
// caller's action.uses (and capability ceilings) against a LoadedTemplate.
type ResolvedCall struct {
	Automation       Automation
	Inputs           map[string]string
	TemplateID       string
	TemplateFolder   string
	TemplateCommitID string
	TemplateTreeID   string
}

var (
	inputExprPattern      = regexp.MustCompile(`\$\{\{\s*inputs\.([A-Za-z_][A-Za-z0-9_-]*)\s*\}\}`)
	stepOutputExprPattern = regexp.MustCompile(`\$\{\{\s*steps\.([A-Za-z0-9_-]+)\.outputs\.([A-Za-z_][A-Za-z0-9_-]*)\s*\}\}`)
)

// ResolveTemplate loads and validates an on:[call] automation template from its
// pinned commit/tag (or caller's live tree for same-account unpinned refs).
func ResolveTemplate(ctx context.Context, tree TreeReader, lookup TemplateLookup, callerAccount, callerCommitID, callerRootTreeID string, ref UsesRef) (*LoadedTemplate, error) {
	if ref.Account != callerAccount && ref.Pin == "" {
		return nil, fmt.Errorf("%w: cross-account uses %s must be pinned with @<tag> or @sha256:<commit>", storage.ErrInvalid, ref.Raw)
	}
	var resolved *ResolvedTemplateTree
	if lookup != nil {
		var err error
		resolved, err = lookup.ResolveTemplateTree(ctx, callerAccount, callerCommitID, callerRootTreeID, ref)
		if err != nil {
			return nil, err
		}
	} else {
		if ref.Account != callerAccount || ref.Pin != "" {
			return nil, fmt.Errorf("%w: template resolution for %s is not configured", storage.ErrInvalid, ref.Raw)
		}
		resolved = &ResolvedTemplateTree{
			CommitID:    callerCommitID,
			RootTreeID:  callerRootTreeID,
			ResolvedRef: "live",
		}
	}
	if resolved == nil || resolved.RootTreeID == "" {
		return nil, fmt.Errorf("%w: template %s has no tree", storage.ErrNotFound, ref.Raw)
	}
	path := ref.Folder + "/" + FileName
	data, err := tree.ReadFile(ctx, resolved.RootTreeID, path)
	if errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf("%w: template %s: %s not found at %s", storage.ErrNotFound, ref.Raw, path, resolved.ResolvedRef)
	}
	if err != nil {
		return nil, err
	}
	file, parseProblems, err := ParsePartial(data)
	if err != nil {
		return nil, fmt.Errorf("%w: template %s (%s): %v", storage.ErrInvalid, ref.Raw, path, err)
	}
	for _, p := range parseProblems {
		if p.Name == ref.Name {
			return nil, fmt.Errorf("%w: template %s (%s): %s", storage.ErrInvalid, ref.Raw, path, p.Message)
		}
	}
	tmpl, ok := file.Automations[ref.Name]
	if !ok {
		return nil, fmt.Errorf("%w: template %s: automation %q not found in %s", storage.ErrNotFound, ref.Raw, ref.Name, path)
	}
	if !contains(tmpl.On, EventCall) {
		return nil, fmt.Errorf("%w: template %s is not reusable (add call to its on: list)", storage.ErrInvalid, ref.Raw)
	}
	if tmpl.Action.Kind == ActionUses || tmpl.Action.Kind == ActionSteps {
		return nil, fmt.Errorf("%w: template %s cannot nest uses/steps actions", storage.ErrInvalid, ref.Raw)
	}
	return &LoadedTemplate{
		Ref:           ref,
		Automation:    tmpl,
		CommitID:      resolved.CommitID,
		RootTreeID:    resolved.RootTreeID,
		ResolvedRef:   resolved.ResolvedRef,
		AvailableTags: resolved.AvailableTags,
	}, nil
}

// EffectiveInputsForUses merges caller-declared inputs with unbound template
// inputs so CLI and Web UI prompt for everything the template still needs.
func EffectiveInputsForUses(caller Automation, tmpl Automation) map[string]InputSpec {
	if len(caller.Inputs) == 0 && len(tmpl.Inputs) == 0 {
		return nil
	}
	out := make(map[string]InputSpec, len(caller.Inputs)+len(tmpl.Inputs))
	for k, v := range caller.Inputs {
		out[k] = v
	}
	var fixed map[string]string
	if caller.Action.Uses != nil {
		fixed = caller.Action.Uses.With
	}
	for k, v := range tmpl.Inputs {
		if _, alreadySet := fixed[k]; alreadySet {
			continue
		}
		if _, overridden := out[k]; overridden {
			continue
		}
		out[k] = v
	}
	return out
}

// BindTemplate checks caller-bounded capability ceilings (secrets, reveal,
// network, egress, timeout), interpolates action.with + runtime inputs, and
// produces a concrete Automation ready to execute.
func BindTemplate(caller Automation, callerAccount string, loaded *LoadedTemplate, runtimeInputs map[string]string, stepOutputs map[string]map[string]string) (ResolvedCall, error) {
	tmpl := loaded.Automation
	sameAccount := loaded.Ref.Account == callerAccount

	// 1. Secrets: map every template slot to an explicitly granted caller secret.
	effectiveSecrets := make([]string, 0, len(tmpl.Secrets))
	effectiveBindings := make(map[string]string, len(tmpl.Secrets))
	for _, slot := range tmpl.Secrets {
		callerSecret := ""
		if caller.SecretBindings != nil {
			callerSecret = caller.SecretBindings[slot]
		}
		if callerSecret == "" && contains(caller.Secrets, slot) {
			callerSecret = slot
		}
		if callerSecret == "" {
			return ResolvedCall{}, fmt.Errorf("%w: template %s requires secret %s; bind it in secrets:", storage.ErrInvalid, loaded.Ref.Raw, slot)
		}
		effectiveBindings[slot] = callerSecret
		effectiveSecrets = appendUnique(effectiveSecrets, callerSecret)
	}

	// 2. Reveal ceiling: caller must explicitly allow revealing any secret the template reveals.
	effectiveReveal := make([]string, 0, len(tmpl.Reveal))
	for _, slot := range tmpl.Reveal {
		callerSecret := effectiveBindings[slot]
		if slot == RunTokenSecret {
			if !contains(caller.Reveal, RunTokenSecret) {
				return ResolvedCall{}, fmt.Errorf("%w: template %s reveals %s; caller must explicitly allow it in reveal:", storage.ErrInvalid, loaded.Ref.Raw, RunTokenSecret)
			}
			effectiveReveal = appendUnique(effectiveReveal, RunTokenSecret)
			continue
		}
		if !contains(caller.Reveal, slot) && (callerSecret == "" || !contains(caller.Reveal, callerSecret)) {
			return ResolvedCall{}, fmt.Errorf("%w: template %s reveals secret %s; caller must explicitly allow it in reveal:", storage.ErrInvalid, loaded.Ref.Raw, slot)
		}
		effectiveReveal = appendUnique(effectiveReveal, slot)
	}

	// 3. Network ceiling: cross-account callers must explicitly allow every host
	// the template contacts; same-account callers may omit network: to inherit.
	var effectiveNetwork []string
	if len(tmpl.Network) > 0 {
		if sameAccount && len(caller.Network) == 0 {
			effectiveNetwork = append([]string(nil), tmpl.Network...)
		} else {
			for _, host := range tmpl.Network {
				if !hostCoveredBy(host, caller.Network) {
					return ResolvedCall{}, fmt.Errorf("%w: template %s requires network host %s; allow it in network:", storage.ErrInvalid, loaded.Ref.Raw, host)
				}
				effectiveNetwork = appendUnique(effectiveNetwork, host)
			}
		}
	}

	// 4. Egress ceiling: template cannot escalate to egress: direct without caller opt-in.
	effectiveEgress := tmpl.Egress
	if effectiveEgress == EgressDirect && caller.Egress != EgressDirect {
		return ResolvedCall{}, fmt.Errorf("%w: template %s requires egress: direct; caller must explicitly set egress: direct", storage.ErrInvalid, loaded.Ref.Raw)
	}

	// 5. Timeout ceiling: cap by caller timeout when explicitly specified.
	effectiveTimeout := tmpl.Timeout
	if caller.TimeoutExplicit && caller.Timeout > 0 && (effectiveTimeout == 0 || caller.Timeout < effectiveTimeout) {
		effectiveTimeout = caller.Timeout
	}

	// 6. Inputs: interpolate action.with (${{ inputs.X }} and ${{ steps.ID.outputs.K }}),
	// merge unbound runtime inputs, and validate against template InputSpecs.
	mergedInputs := map[string]string{}
	if caller.Action.Uses != nil {
		for k, v := range caller.Action.Uses.With {
			mergedInputs[k] = InterpolateExpressions(v, runtimeInputs, stepOutputs)
		}
	}
	for k, v := range runtimeInputs {
		if _, set := mergedInputs[k]; !set {
			mergedInputs[k] = v
		}
	}
	validatedInputs, err := ValidateInputs(tmpl.Inputs, mergedInputs)
	if err != nil {
		return ResolvedCall{}, fmt.Errorf("%w: template %s: %v", storage.ErrInvalid, loaded.Ref.Raw, err)
	}

	// 7. Build concrete executable Automation.
	resolved := tmpl
	resolved.On = caller.On
	resolved.Manual = caller.Manual
	resolved.Checks = append([]string(nil), caller.Checks...)
	resolved.Concurrency = caller.Concurrency
	resolved.ConcurrencyGroup = caller.ConcurrencyGroup
	resolved.Secrets = effectiveSecrets
	resolved.SecretBindings = effectiveBindings
	resolved.Reveal = effectiveReveal
	resolved.Network = effectiveNetwork
	resolved.Egress = effectiveEgress
	resolved.Timeout = effectiveTimeout
	if caller.Retry > 0 {
		resolved.Retry = caller.Retry
	}
	if resolved.Action.Kind == ActionHTTP && resolved.Action.HTTP != nil {
		// Remap ${{ secrets.SLOT }} in template HTTP URL/headers to caller secret names.
		httpCopy := *resolved.Action.HTTP
		httpCopy.URL = remapSecretRefs(httpCopy.URL, effectiveBindings)
		if len(httpCopy.Headers) > 0 {
			headers := make(map[string]string, len(httpCopy.Headers))
			for k, v := range httpCopy.Headers {
				headers[k] = remapSecretRefs(v, effectiveBindings)
			}
			httpCopy.Headers = headers
		}
		if httpCopy.Sign != "" && effectiveBindings[httpCopy.Sign] != "" {
			httpCopy.Sign = effectiveBindings[httpCopy.Sign]
		}
		resolved.Action.HTTP = &httpCopy
	}

	return ResolvedCall{
		Automation:       resolved,
		Inputs:           validatedInputs,
		TemplateID:       "/" + loaded.Ref.Account + "/" + loaded.Ref.ID,
		TemplateFolder:   loaded.Ref.Folder,
		TemplateCommitID: loaded.CommitID,
		TemplateTreeID:   loaded.RootTreeID,
	}, nil
}

// InterpolateExpressions replaces ${{ inputs.<name> }} and
// ${{ steps.<id>.outputs.<key> }} expressions in text.
func InterpolateExpressions(text string, inputs map[string]string, stepOutputs map[string]map[string]string) string {
	if !strings.Contains(text, "${{") {
		return text
	}
	out := inputExprPattern.ReplaceAllStringFunc(text, func(m string) string {
		sub := inputExprPattern.FindStringSubmatch(m)
		if len(sub) < 2 {
			return m
		}
		if v, ok := inputs[sub[1]]; ok {
			return v
		}
		return ""
	})
	out = stepOutputExprPattern.ReplaceAllStringFunc(out, func(m string) string {
		sub := stepOutputExprPattern.FindStringSubmatch(m)
		if len(sub) < 3 {
			return m
		}
		if stepMap := stepOutputs[sub[1]]; stepMap != nil {
			if v, ok := stepMap[sub[2]]; ok {
				return v
			}
		}
		return ""
	})
	return out
}

package automationspec

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/checks"
	"gitslice.io/gitslice/contracts/gitslicecfg"
	gspaths "gitslice.io/gitslice/core/paths"
	"gopkg.in/yaml.v3"
)

// UsesRef is a parsed action.uses reference:
// //<account>[/<dir>...]/<name>[@<tag>|@sha256:<hex>] (single-slash
// /<account>/... is also accepted) pointing to the standalone template file
// //<account>[/<dir>...]/<name>.yaml outside .gitslice/.
type UsesRef struct {
	Raw     string
	Account string
	Folder  string // internal canonical folder holding <name>.yaml
	Name    string // template file base name (without .yaml)
	ID      string // "<rel>/<name>" relative to account root (or "<name>" at root)
	Pin     string // "", tag name, or "sha256:<hex>"
	PinKind string // "", "tag", or "commit"
}

var (
	commitPinPattern = regexp.MustCompile(`^sha256:[0-9a-f]{8,64}$`)
	tagPinPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
	outputKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,63}$`)
)

// MaxRunOutputs bounds the number and total size of named outputs per run.
const (
	MaxRunOutputs      = 32
	MaxRunOutputBytes  = 4 << 10
	MaxRunOutputsTotal = 16 << 10
)

// ValidOutputKey reports whether key is a valid output name.
func ValidOutputKey(key string) bool {
	return outputKeyPattern.MatchString(strings.TrimSpace(key))
}

// ParseUsesRef parses //<account>[/<dir>...]/<name>[@<tag>|@sha256:<hex>]
// (also accepting single-slash /<account>/... for backward compatibility).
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
	if !strings.HasPrefix(pathPart, "/") {
		return UsesRef{}, fmt.Errorf("uses %q: must start with //<account>/... (or /<account>/...)", raw)
	}
	if strings.Contains(pathPart, "..") {
		return UsesRef{}, fmt.Errorf("uses %q: must not contain ..", raw)
	}
	clean, err := gspaths.CanonicalPrefix(pathPart)
	if err != nil {
		return UsesRef{}, fmt.Errorf("uses %q: %v", raw, err)
	}
	segs := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	if len(segs) < 2 {
		return UsesRef{}, fmt.Errorf("uses %q: expected //<account>[/<folder>]/<name>", raw)
	}
	for _, seg := range segs {
		if seg == ".gitslice" {
			return UsesRef{}, fmt.Errorf("uses %q: automation templates must live outside .gitslice/", raw)
		}
	}
	account := segs[0]
	name := segs[len(segs)-1]
	if !localNamePattern.MatchString(name) {
		if strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml") {
			return UsesRef{}, fmt.Errorf("uses %q: invalid template name %q (omit the .yaml extension)", raw, name)
		}
		return UsesRef{}, fmt.Errorf("uses %q: invalid template name %q", raw, name)
	}
	folder := "/" + strings.Join(segs[:len(segs)-1], "/")
	id := name
	if len(segs) > 2 {
		id = strings.Join(segs[1:], "/")
	}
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

func parseSecretSpecs(raw rawSecrets) ([]string, map[string]string, error) {
	if len(raw.Bindings) > 0 {
		slots := make([]string, 0, len(raw.Bindings))
		for slot := range raw.Bindings {
			slots = append(slots, slot)
		}
		sort.Strings(slots)
		var secrets []string
		bindings := make(map[string]string, len(raw.Bindings))
		for _, slot := range slots {
			callerSecret := strings.TrimSpace(raw.Bindings[slot])
			if !secretNamePattern.MatchString(slot) {
				return nil, nil, fmt.Errorf("secret slot %q must match ^[A-Z_][A-Z0-9_]*$", slot)
			}
			if !secretNamePattern.MatchString(callerSecret) {
				return nil, nil, fmt.Errorf("secret name %q must match ^[A-Z_][A-Z0-9_]*$", callerSecret)
			}
			bindings[slot] = callerSecret
			secrets = appendUnique(secrets, callerSecret)
		}
		return secrets, bindings, nil
	}
	var secrets []string
	for _, name := range raw.List {
		if !secretNamePattern.MatchString(name) {
			return nil, nil, fmt.Errorf("secret name %q must match ^[A-Z_][A-Z0-9_]*$", name)
		}
		secrets = appendUnique(secrets, name)
	}
	return secrets, nil, nil
}

type rawUsesOverrides struct {
	Size             string
	RunsOn           rawRunsOn
	Image            string
	Include          []string
	Exclude          []string
	Cache            []rawBashCacheSpec
	ContainerNetwork *bool
}

func (o rawUsesOverrides) hasAny() bool {
	return strings.TrimSpace(o.Size) != "" || len(o.RunsOn) > 0 || strings.TrimSpace(o.Image) != "" || len(o.Include) > 0 || len(o.Exclude) > 0 || len(o.Cache) > 0 || o.ContainerNetwork != nil
}

func parseUsesAction(rawRef string, rawWith map[string]any, ov rawUsesOverrides, netHosts []string, egress string) (*UsesAction, error) {
	ref, err := ParseUsesRef(rawRef)
	if err != nil {
		return nil, err
	}
	with := map[string]string{}
	if len(rawWith) > 0 {
		keys := make([]string, 0, len(rawWith))
		for k := range rawWith {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			name := strings.TrimSpace(k)
			if !inputNamePattern.MatchString(name) {
				return nil, fmt.Errorf("action.with key %q must match ^[a-zA-Z_][a-zA-Z0-9_-]*$", k)
			}
			val := fmt.Sprint(rawWith[k])
			if rawWith[k] == nil {
				val = ""
			}
			if len(val) > MaxInputValueBytes {
				return nil, fmt.Errorf("action.with.%s exceeds %d bytes", name, MaxInputValueBytes)
			}
			with[name] = val
		}
	}

	size := strings.ToLower(strings.TrimSpace(ov.Size))
	if size != "" {
		switch size {
		case BashSizeLite, BashSizeBasic, BashSizeStandard1, BashSizeStandard2:
		default:
			return nil, fmt.Errorf("action.size %q (use lite, basic, standard-1 or standard-2)", ov.Size)
		}
	}

	var runsOn []string
	if len(ov.RunsOn) > MaxRunsOnTargets {
		return nil, fmt.Errorf("action.runs_on has %d targets (at most %d)", len(ov.RunsOn), MaxRunsOnTargets)
	}
	for _, target := range ov.RunsOn {
		_, canonical, err := ParseRunsOnTarget(target)
		if err != nil {
			return nil, fmt.Errorf("action.%w", err)
		}
		runsOn = appendUnique(runsOn, canonical)
	}

	image := strings.TrimSpace(ov.Image)
	if image != "" {
		if err := checks.ValidateImageRef(image); err != nil {
			return nil, fmt.Errorf("action.image: %w", err)
		}
	}

	hasContainerOverride := len(runsOn) > 0 || image != "" || ov.ContainerNetwork != nil
	if hasContainerOverride {
		if size != "" {
			return nil, fmt.Errorf("action.size cannot be combined with runs_on, image, or container network")
		}
		if strings.TrimSpace(egress) != "" {
			return nil, fmt.Errorf("egress cannot be combined with action.uses runs_on, image, or container network")
		}
		if len(netHosts) > 0 {
			return nil, fmt.Errorf("network allowlist cannot be combined with action.uses runs_on, image, or container network")
		}
		if len(runsOn) == 0 && image == "" && ov.ContainerNetwork != nil {
			return nil, fmt.Errorf("action.network (boolean) requires runs_on or image")
		}
	}

	include, err := parseCheckoutPaths("action.include", ov.Include)
	if err != nil {
		return nil, err
	}
	exclude, err := parseCheckoutPaths("action.exclude", ov.Exclude)
	if err != nil {
		return nil, err
	}
	caches, err := parseBashCaches(ov.Cache)
	if err != nil {
		return nil, err
	}

	var containerNet *bool
	if ov.ContainerNetwork != nil {
		v := *ov.ContainerNetwork
		containerNet = &v
	}

	return &UsesAction{
		Ref:              ref.Raw,
		With:             with,
		Size:             size,
		RunsOn:           runsOn,
		Image:            image,
		Include:          include,
		Exclude:          exclude,
		Cache:            caches,
		ContainerNetwork: containerNet,
	}, nil
}

func parseSteps(rawSteps []rawStep, parent Automation) ([]StepSpec, error) {
	if len(rawSteps) == 0 {
		return nil, fmt.Errorf("action.steps must have at least one step")
	}
	if len(rawSteps) > MaxSteps {
		return nil, fmt.Errorf("action.steps has %d steps (at most %d)", len(rawSteps), MaxSteps)
	}
	seenIDs := map[string]bool{}
	out := make([]StepSpec, 0, len(rawSteps))
	for i, rs := range rawSteps {
		id := strings.TrimSpace(rs.ID)
		if id == "" {
			id = fmt.Sprintf("step-%d", i+1)
		}
		if !localNamePattern.MatchString(id) {
			return nil, fmt.Errorf("step %d id %q: names use letters, digits, _ and -", i+1, id)
		}
		if seenIDs[id] {
			return nil, fmt.Errorf("duplicate step id %q", id)
		}
		seenIDs[id] = true

		cond := strings.TrimSpace(rs.If)
		if cond == "" {
			cond = StepIfSuccess
		}
		switch cond {
		case StepIfSuccess, StepIfFailure, StepIfAlways:
		default:
			return nil, fmt.Errorf("step %s: if %q (use success, failure or always)", id, cond)
		}

		secrets, bindings, err := parseSecretSpecs(rs.Secrets)
		if err != nil {
			return nil, fmt.Errorf("step %s: %v", id, err)
		}
		// Step secrets must be a subset of parent secrets when specified;
		// when omitted on inline actions, inherit parent secrets.
		if len(secrets) > 0 {
			for _, sName := range secrets {
				if !contains(parent.Secrets, sName) {
					return nil, fmt.Errorf("step %s: secret %s must also be listed in the automation's secrets", id, sName)
				}
			}
		} else {
			secrets = append([]string(nil), parent.Secrets...)
			if len(parent.SecretBindings) > 0 {
				bindings = CloneStringMap(parent.SecretBindings)
			}
		}

		var reveal []string
		if len(rs.Reveal) > 0 {
			for _, rName := range rs.Reveal {
				if rName != RunTokenSecret && !contains(parent.Reveal, rName) {
					return nil, fmt.Errorf("step %s: reveal %s must also be listed in the automation's reveal", id, rName)
				}
				reveal = appendUnique(reveal, rName)
			}
		} else {
			reveal = append([]string(nil), parent.Reveal...)
		}

		var network []string
		if len(rs.Network) > 0 {
			for _, host := range rs.Network {
				host = strings.ToLower(strings.TrimSpace(host))
				if !validNetworkHostPattern(host) {
					return nil, fmt.Errorf("step %s: network host %q is invalid", id, host)
				}
				if len(parent.Network) > 0 && !HostCoveredBy(host, parent.Network) {
					return nil, fmt.Errorf("step %s: network host %s is not allowed by the automation's network", id, host)
				}
				network = appendUnique(network, host)
			}
		} else {
			network = append([]string(nil), parent.Network...)
		}

		egress := strings.TrimSpace(rs.Egress)
		if egress == "" {
			egress = parent.Egress
		}
		if egress == EgressDirect && parent.Egress != EgressDirect {
			return nil, fmt.Errorf("step %s: egress direct requires egress: direct on the automation", id)
		}

		stepAuto := Automation{
			Slice:          parent.Slice,
			Secrets:        secrets,
			SecretBindings: bindings,
			Reveal:         reveal,
			Network:        network,
			Egress:         egress,
		}

		kinds := 0
		for _, set := range []bool{rs.HTTP != nil, rs.Worker != "", rs.Bash != nil, strings.TrimSpace(rs.Uses) != ""} {
			if set {
				kinds++
			}
		}
		stepOverrides := rawUsesOverrides{
			Size:             rs.Size,
			RunsOn:           rs.RunsOn,
			Image:            rs.Image,
			Include:          rs.Include,
			Exclude:          rs.Exclude,
			Cache:            rs.Cache,
			ContainerNetwork: rs.ContainerNetwork,
		}
		if len(rs.With) > 0 && strings.TrimSpace(rs.Uses) == "" {
			return nil, fmt.Errorf("step %s: with requires uses", id)
		}
		if stepOverrides.hasAny() && strings.TrimSpace(rs.Uses) == "" {
			return nil, fmt.Errorf("step %s: execution overrides (size, runs_on, image, include, exclude, cache, container_network) require uses", id)
		}
		if kinds != 1 {
			return nil, fmt.Errorf("step %s: must set exactly one of uses, bash, worker, or http", id)
		}
		var act Action
		switch {
		case strings.TrimSpace(rs.Uses) != "":
			uses, err := parseUsesAction(rs.Uses, rs.With, stepOverrides, network, egress)
			if err != nil {
				return nil, fmt.Errorf("step %s: %v", id, err)
			}
			if parent.Slice != "" {
				if err := validateSliceBoundIncludePaths("step "+id+": include", parent.Slice, uses.Include); err != nil {
					return nil, err
				}
			}
			act = Action{Kind: ActionUses, Uses: uses}
		case rs.Bash != nil:
			bash, resolvedEgress, err := parseBashAction(*rs.Bash, stepAuto)
			if err != nil {
				return nil, fmt.Errorf("step %s: %v", id, err)
			}
			egress = resolvedEgress
			act = Action{Kind: ActionBash, Bash: bash}
		case rs.Worker != "":
			script, err := cleanScriptPath(rs.Worker)
			if err != nil {
				return nil, fmt.Errorf("step %s: %v", id, err)
			}
			act = Action{Kind: ActionWorker, Worker: script}
		case rs.HTTP != nil:
			allowedHTTP := append([]string(nil), secrets...)
			for slot := range bindings {
				allowedHTTP = appendUnique(allowedHTTP, slot)
			}
			httpAct, err := parseHTTP(*rs.HTTP, allowedHTTP)
			if err != nil {
				return nil, fmt.Errorf("step %s: %v", id, err)
			}
			if len(bindings) > 0 {
				httpAct.URL = RemapSecretRefs(httpAct.URL, bindings)
				for k, v := range httpAct.Headers {
					httpAct.Headers[k] = RemapSecretRefs(v, bindings)
				}
				if httpAct.Sign != "" && bindings[httpAct.Sign] != "" {
					httpAct.Sign = bindings[httpAct.Sign]
				}
			}
			act = Action{Kind: ActionHTTP, HTTP: httpAct}
		}

		var timeout time.Duration
		timeoutExplicit := false
		if strings.TrimSpace(rs.Timeout) != "" {
			d, err := parseDuration(rs.Timeout)
			if err != nil {
				return nil, fmt.Errorf("step %s: timeout: %v", id, err)
			}
			maxT := MaxTimeout
			if act.Kind == ActionBash {
				maxT = MaxBashTimeout
				if act.Bash.HasRunsOn() {
					maxT = MaxRunnerBashTimeout
				}
			}
			if d <= 0 || d > maxT {
				return nil, fmt.Errorf("step %s: timeout must be between 1s and %s", id, maxT)
			}
			timeout = d
			timeoutExplicit = true
		}

		out = append(out, StepSpec{
			ID:              id,
			Name:            strings.TrimSpace(rs.Name),
			If:              cond,
			Secrets:         secrets,
			SecretBindings:  bindings,
			Reveal:          reveal,
			Network:         network,
			Egress:          egress,
			Timeout:         timeout,
			TimeoutExplicit: timeoutExplicit,
			Action:          act,
		})
	}
	return out, nil
}

// RemapSecretRefs rewrites ${{ secrets.SLOT }} references according to bindings.
func RemapSecretRefs(text string, bindings map[string]string) string {
	if len(bindings) == 0 || !strings.Contains(text, "${{") {
		return text
	}
	return SecretRef.ReplaceAllStringFunc(text, func(m string) string {
		sub := SecretRef.FindStringSubmatch(m)
		if len(sub) < 2 {
			return m
		}
		if mapped := bindings[sub[1]]; mapped != "" {
			return "${{ secrets." + mapped + " }}"
		}
		return m
	})
}

// HostCoveredBy reports whether host need is allowed by any host pattern in allowed.
func HostCoveredBy(need string, allowed []string) bool {
	need = strings.ToLower(strings.TrimSpace(need))
	for _, pattern := range allowed {
		pattern = strings.ToLower(strings.TrimSpace(pattern))
		if pattern == need {
			return true
		}
		if strings.HasPrefix(pattern, "*.") {
			suffix := pattern[1:] // ".example.com"
			if strings.HasSuffix(need, suffix) && len(need) > len(suffix) && !strings.HasPrefix(need, "*.") {
				return true
			}
		}
	}
	return false
}

// CloneStringMap returns a shallow copy of in, or nil when in is empty.
func CloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

type rawTemplate struct {
	Version     *int                    `yaml:"version"`
	Description string                  `yaml:"description"`
	Inputs      map[string]rawInputSpec `yaml:"inputs"`
	Secrets     []string                `yaml:"secrets"`
	Reveal      []string                `yaml:"reveal"`
	Network     []string                `yaml:"network"`
	Egress      string                  `yaml:"egress"`
	Timeout     string                  `yaml:"timeout"`
	Retry       *int                    `yaml:"retry"`
	Action      *rawTemplateAction      `yaml:"action"`
}

type rawTemplateAction struct {
	HTTP   *rawHTTP       `yaml:"http"`
	Worker string         `yaml:"worker"`
	Bash   *rawBashAction `yaml:"bash"`
}

// ParseTemplate parses and validates a standalone reusable automation template
// YAML file (e.g. //<account>/templates/<name>.yaml). Standalone templates live
// outside .gitslice/ and can only be invoked via action.uses; event triggers,
// paths, manual policies, checks, concurrency, and nested uses/steps are
// rejected.
func ParseTemplate(data []byte) (Automation, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return Automation{}, &ParseError{Message: fmt.Sprintf("parse automation template yaml: %v", err)}
	}
	if doc.Kind == 0 || (doc.Kind == yaml.DocumentNode && len(doc.Content) == 0) {
		return Automation{}, &ParseError{Message: "automation template is empty"}
	}
	var raw rawTemplate
	if err := gitslicecfg.DecodeNodeStrict(&doc, &raw); err != nil {
		return Automation{}, &ParseError{Message: fmt.Sprintf("parse automation template yaml: %v", err)}
	}
	if raw.Version == nil {
		return Automation{}, &ParseError{Message: "version is required"}
	}
	if *raw.Version != 1 {
		return Automation{}, &ParseError{Message: fmt.Sprintf("unsupported version %d", *raw.Version)}
	}

	var t Automation
	t.Description = strings.TrimSpace(raw.Description)
	if len(t.Description) > MaxDescriptionLen {
		return Automation{}, &ParseError{Message: fmt.Sprintf("description is longer than %d bytes", MaxDescriptionLen)}
	}
	for _, name := range raw.Secrets {
		if !secretNamePattern.MatchString(name) {
			return Automation{}, &ParseError{Message: fmt.Sprintf("secret name %q must match ^[A-Z_][A-Z0-9_]*$", name)}
		}
		t.Secrets = appendUnique(t.Secrets, name)
	}
	inputs, err := parseInputs(raw.Inputs)
	if err != nil {
		return Automation{}, &ParseError{Message: err.Error()}
	}
	t.Inputs = inputs
	for _, name := range raw.Reveal {
		if name != RunTokenSecret && !contains(t.Secrets, name) {
			return Automation{}, &ParseError{Message: fmt.Sprintf("reveal %s: list it in secrets first", name)}
		}
		t.Reveal = appendUnique(t.Reveal, name)
	}
	for _, host := range raw.Network {
		host = strings.ToLower(strings.TrimSpace(host))
		if !validNetworkHostPattern(host) {
			return Automation{}, &ParseError{Message: fmt.Sprintf("network host %q must be a public host name such as api.example.com or *.example.com", host)}
		}
		t.Network = appendUnique(t.Network, host)
	}
	t.Egress = strings.TrimSpace(raw.Egress)

	if raw.Action == nil {
		return Automation{}, &ParseError{Message: "action is required"}
	}
	kinds := 0
	for _, set := range []bool{
		raw.Action.HTTP != nil,
		raw.Action.Worker != "",
		raw.Action.Bash != nil,
	} {
		if set {
			kinds++
		}
	}
	switch {
	case kinds > 1:
		return Automation{}, &ParseError{Message: "template action takes one of http, worker or bash"}
	case raw.Action.HTTP != nil:
		action, err := parseHTTP(*raw.Action.HTTP, t.Secrets)
		if err != nil {
			return Automation{}, &ParseError{Message: err.Error()}
		}
		t.Action = Action{Kind: ActionHTTP, HTTP: action}
		if len(t.Network) > 0 || len(t.Reveal) > 0 || t.Egress != "" || raw.Retry != nil {
			return Automation{}, &ParseError{Message: "network, reveal, egress and retry do not apply to http actions"}
		}
	case raw.Action.Worker != "":
		if t.Egress != "" {
			return Automation{}, &ParseError{Message: "egress applies to bash actions only"}
		}
		script, err := cleanScriptPath(raw.Action.Worker)
		if err != nil {
			return Automation{}, &ParseError{Message: err.Error()}
		}
		t.Action = Action{Kind: ActionWorker, Worker: script}
	case raw.Action.Bash != nil:
		bash, egress, err := parseBashAction(*raw.Action.Bash, t)
		if err != nil {
			return Automation{}, &ParseError{Message: err.Error()}
		}
		t.Egress = egress
		t.Action = Action{Kind: ActionBash, Bash: bash}
	default:
		return Automation{}, &ParseError{Message: "template action needs http, worker or bash"}
	}

	if t.Action.Kind == ActionBash {
		t.Timeout = DefaultBashTimeout
		maxTimeout := MaxBashTimeout
		if t.Action.Bash.HasRunsOn() {
			maxTimeout = MaxRunnerBashTimeout
		}
		if raw.Timeout != "" {
			timeout, err := parseDuration(raw.Timeout)
			if err != nil {
				return Automation{}, &ParseError{Message: fmt.Sprintf("timeout: %v", err)}
			}
			if timeout <= 0 || timeout > maxTimeout {
				return Automation{}, &ParseError{Message: fmt.Sprintf("bash timeout must be between 1s and %s", maxTimeout)}
			}
			t.Timeout = timeout
			t.TimeoutExplicit = true
		}
	} else {
		t.Timeout = DefaultTimeout
		if raw.Timeout != "" {
			timeout, err := parseDuration(raw.Timeout)
			if err != nil {
				return Automation{}, &ParseError{Message: fmt.Sprintf("timeout: %v", err)}
			}
			if timeout <= 0 || timeout > MaxTimeout {
				return Automation{}, &ParseError{Message: "timeout must be between 1s and 7d"}
			}
			t.Timeout = timeout
			t.TimeoutExplicit = true
		}
	}
	if raw.Retry != nil {
		if *raw.Retry < 0 || *raw.Retry > MaxRetry {
			return Automation{}, &ParseError{Message: fmt.Sprintf("retry must be between 0 and %d", MaxRetry)}
		}
		t.Retry = *raw.Retry
	}
	return t, nil
}

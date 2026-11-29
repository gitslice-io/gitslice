package automationspec

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	gspaths "gitslice.io/gitslice/internal/paths"
)

// UsesRef is a parsed action.uses reference:
// /<account>[/<dir>...]/<name>[@<tag>|@sha256:<hex>]
type UsesRef struct {
	Raw     string
	Account string
	Folder  string // canonical folder holding .gitslice/automations.yaml
	Name    string // local automation name in that file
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

// ParseUsesRef parses /<account>[/<dir>...]/<name>[@<tag>|@sha256:<hex>].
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
		return UsesRef{}, fmt.Errorf("uses %q: must start with /<account>/...", raw)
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
		return UsesRef{}, fmt.Errorf("uses %q: expected /<account>[/<folder>]/<name>", raw)
	}
	account := segs[0]
	name := segs[len(segs)-1]
	if !localNamePattern.MatchString(name) {
		return UsesRef{}, fmt.Errorf("uses %q: invalid automation name %q", raw, name)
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

func parseUsesAction(rawRef string, rawWith map[string]any) (*UsesAction, error) {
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
	return &UsesAction{Ref: ref.Raw, With: with}, nil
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
			Secrets:        secrets,
			SecretBindings: bindings,
			Reveal:         reveal,
			Network:        network,
			Egress:         egress,
		}

		kinds := 0
		for _, set := range []bool{rs.HTTP != nil, rs.Worker != "", rs.Check != nil, rs.Bash != nil, strings.TrimSpace(rs.Uses) != ""} {
			if set {
				kinds++
			}
		}
		if len(rs.With) > 0 && strings.TrimSpace(rs.Uses) == "" {
			return nil, fmt.Errorf("step %s: with requires uses", id)
		}
		if kinds != 1 {
			return nil, fmt.Errorf("step %s: must set exactly one of uses, bash, worker, http or check", id)
		}
		var act Action
		switch {
		case strings.TrimSpace(rs.Uses) != "":
			uses, err := parseUsesAction(rs.Uses, rs.With)
			if err != nil {
				return nil, fmt.Errorf("step %s: %v", id, err)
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
		case rs.Check != nil:
			if len(rs.Check) == 0 {
				return nil, fmt.Errorf("step %s: check names no checks", id)
			}
			var checks []string
			for _, c := range rs.Check {
				if !localNamePattern.MatchString(c) {
					return nil, fmt.Errorf("step %s: check %q invalid", id, c)
				}
				checks = appendUnique(checks, c)
			}
			act = Action{Kind: ActionCheck, Check: checks}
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

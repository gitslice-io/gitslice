package workflowspec

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// rejectAliases recursively rejects YAML anchors and aliases to prevent billion-laughs attacks.
func rejectAliases(node *yaml.Node) error {
	if node == nil {
		return nil
	}
	if node.Kind == yaml.AliasNode {
		return fmt.Errorf("line %d: YAML aliases are not allowed", node.Line)
	}
	for _, c := range node.Content {
		if err := rejectAliases(c); err != nil {
			return err
		}
	}
	return nil
}

func decodeStrictYAML(data []byte, dst any) error {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("invalid YAML: %w", err)
	}
	if err := rejectAliases(&doc); err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

type rawEnvMap struct {
	Values  map[string]string
	Deletes map[string]bool
	Set     bool
}

func (m *rawEnvMap) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("env must be a mapping")
	}
	m.Set = true
	m.Values = map[string]string{}
	m.Deletes = map[string]bool{}
	for i := 0; i+1 < len(value.Content); i += 2 {
		k := value.Content[i].Value
		v := value.Content[i+1]
		if v.Kind == yaml.ScalarNode && v.Tag == "!!null" {
			m.Deletes[k] = true
			continue
		}
		var s string
		if err := v.Decode(&s); err != nil {
			return fmt.Errorf("env.%s: %w", k, err)
		}
		m.Values[k] = s
	}
	return nil
}

type rawRunsOn struct {
	Set   bool
	Value RunsOn
}

func (r *rawRunsOn) UnmarshalYAML(value *yaml.Node) error {
	r.Set = true
	if value.Kind == yaml.ScalarNode {
		switch strings.TrimSpace(value.Value) {
		case string(TrustClassHosted):
			r.Value = RunsOn{TrustClass: TrustClassHosted}
			return nil
		case string(TrustClassPool):
			r.Value = RunsOn{TrustClass: TrustClassPool}
			return nil
		default:
			return fmt.Errorf("runs_on scalar %q must be 'hosted' or 'pool' (use runs_on: { self_hosted: [...] } for self-hosted runners)", value.Value)
		}
	}
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("runs_on must be 'hosted', 'pool', or a placement object")
	}
	var obj struct {
		Pool       string   `yaml:"pool"`
		Labels     []string `yaml:"labels"`
		OS         string   `yaml:"os"`
		Arch       string   `yaml:"arch"`
		SelfHosted []string `yaml:"self_hosted"`
		HostExec   bool     `yaml:"host_exec"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(mustMarshalYAML(value)))
	dec.KnownFields(true)
	if err := dec.Decode(&obj); err != nil {
		return fmt.Errorf("runs_on: %w", err)
	}
	hasSelfHosted := len(obj.SelfHosted) > 0 || obj.HostExec
	hasPool := obj.Pool != "" || len(obj.Labels) > 0 || obj.OS != "" || obj.Arch != ""
	if hasSelfHosted && hasPool {
		return fmt.Errorf("runs_on cannot mix pool/labels/os/arch with self_hosted/host_exec")
	}
	if hasSelfHosted {
		r.Value = RunsOn{
			TrustClass: TrustClassSelfHosted,
			Targets:    obj.SelfHosted,
			HostExec:   obj.HostExec,
		}
		return nil
	}
	if hasPool {
		r.Value = RunsOn{
			TrustClass: TrustClassPool,
			Pool:       obj.Pool,
			Labels:     obj.Labels,
			OS:         obj.OS,
			Arch:       obj.Arch,
		}
		return nil
	}
	return fmt.Errorf("runs_on object must specify pool/labels or self_hosted")
}

func mustMarshalYAML(node *yaml.Node) []byte {
	out, _ := yaml.Marshal(node)
	return out
}

type rawSecrets struct {
	List     []string
	Bindings map[string]string
}

func (s *rawSecrets) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.SequenceNode:
		return value.Decode(&s.List)
	case yaml.MappingNode:
		return value.Decode(&s.Bindings)
	default:
		return fmt.Errorf("secrets must be a list of secret names or a { SLOT: SECRET } mapping")
	}
}

type rawBuildSpec struct {
	Context    string   `yaml:"context"`
	Dockerfile string   `yaml:"dockerfile"`
	Inputs     []string `yaml:"inputs"`
	Timeout    string   `yaml:"timeout"`
}

type rawContainerSpec struct {
	Image              string        `yaml:"image"`
	Build              *rawBuildSpec `yaml:"build"`
	Setup              []string      `yaml:"setup"`
	Services           []string      `yaml:"services"`
	Memory             string        `yaml:"memory"`
	CPUs               string        `yaml:"cpus"`
	RegistryAuthSecret string        `yaml:"registry_auth_secret"`
}

type rawServiceSpec struct {
	Image        string            `yaml:"image"`
	Env          map[string]string `yaml:"env"`
	Ready        string            `yaml:"ready"`
	ReadyTimeout string            `yaml:"ready_timeout"`
	Memory       string            `yaml:"memory"`
}

type rawCacheSpec struct {
	Key                    string   `yaml:"key"`
	RestoreKeys            []string `yaml:"restore_keys"`
	Paths                  []string `yaml:"paths"`
	ShareWithUntrustedRead bool     `yaml:"share_with_untrusted_read"`
	AllowWithReveal        bool     `yaml:"allow_with_reveal"`
}

type rawBashSpec struct {
	Run               string            `yaml:"run"`
	Script            string            `yaml:"script"`
	Runtime           string            `yaml:"runtime"`
	Size              string            `yaml:"size"`
	Container         *rawContainerSpec `yaml:"container"`
	Checkout          string            `yaml:"checkout"`
	Include           []string          `yaml:"include"`
	Exclude           []string          `yaml:"exclude"`
	WorkingDir        string            `yaml:"working_dir"`
	Env               rawEnvMap         `yaml:"env"`
	Caches            []rawCacheSpec    `yaml:"caches"`
	WarmCaches        []string          `yaml:"warm_caches"`
	DependencyPaths   []string          `yaml:"dependency_paths"`
	InvalidationPaths []string          `yaml:"invalidation_paths"`
}

type rawWorkerSpec struct {
	Entry string `yaml:"entry"`
}

type rawHTTPSpec struct {
	URL             string            `yaml:"url"`
	Headers         map[string]string `yaml:"headers"`
	Sign            string            `yaml:"sign"`
	WaitForCallback bool              `yaml:"wait_for_callback"`
}

type rawAgentSpec struct {
	Harness               string            `yaml:"harness"`
	Model                 string            `yaml:"model"`
	Role                  string            `yaml:"role"`
	WritePaths            []string          `yaml:"write_paths"`
	AllowedTools          []string          `yaml:"allowed_tools"`
	MaxChangesets         int               `yaml:"max_changesets"`
	MaxTurns              int               `yaml:"max_turns"`
	Prompt                string            `yaml:"prompt"`
	PromptFile            string            `yaml:"prompt_file"`
	AllowUntrustedTrigger bool              `yaml:"allow_untrusted_trigger"`
	Sandbox               string            `yaml:"sandbox"`
	Image                 string            `yaml:"image"`
	WarmCache             *bool             `yaml:"warm_cache"`
	Env                   map[string]string `yaml:"env"`
}

type rawRetryConfig struct {
	MaxAttempts      int      `yaml:"max_attempts"`
	On               []string `yaml:"on"`
	Idempotency      string   `yaml:"idempotency"`
	AllowSideEffects bool     `yaml:"allow_side_effects"`
}

type rawConcurrencyConfig struct {
	Set   bool
	Value ConcurrencySpec
}

func (c *rawConcurrencyConfig) UnmarshalYAML(value *yaml.Node) error {
	c.Set = true
	if value.Kind == yaml.ScalarNode {
		group := strings.TrimSpace(value.Value)
		if group == "" {
			return fmt.Errorf("concurrency group is empty")
		}
		c.Value = ConcurrencySpec{Group: group, Scope: "workflow", Policy: "serial"}
		return nil
	}
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("concurrency must be a group string or { group, scope, policy } object")
	}
	var obj struct {
		Group  string `yaml:"group"`
		Scope  string `yaml:"scope"`
		Policy string `yaml:"policy"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(mustMarshalYAML(value)))
	dec.KnownFields(true)
	if err := dec.Decode(&obj); err != nil {
		return fmt.Errorf("concurrency: %w", err)
	}
	if strings.TrimSpace(obj.Group) == "" {
		return fmt.Errorf("concurrency.group is required")
	}
	if obj.Scope == "" {
		obj.Scope = "workflow"
	}
	if obj.Policy == "" {
		obj.Policy = "serial"
	}
	switch obj.Scope {
	case "workflow", "folder", "account":
	default:
		return fmt.Errorf("concurrency.scope %q must be workflow, folder, or account", obj.Scope)
	}
	switch obj.Policy {
	case "cancel-superseded", "serial", "collapse-queued", "parallel":
	default:
		return fmt.Errorf("concurrency.policy %q must be cancel-superseded, serial, collapse-queued, or parallel", obj.Policy)
	}
	c.Value = ConcurrencySpec{Group: strings.TrimSpace(obj.Group), Scope: obj.Scope, Policy: obj.Policy}
	return nil
}

type rawEventFilter struct {
	Labels      []string `yaml:"labels"`
	Slices      []string `yaml:"slices"`
	ActorRoles  []string `yaml:"actor_roles"`
	Verdicts    []string `yaml:"verdicts"`
	Severities  []string `yaml:"severities"`
	Mentioned   []string `yaml:"mentioned"`
	ExcludeSelf *bool    `yaml:"exclude_self"`
}

type rawTriggerMap struct {
	Specs []TriggerSpec
}

func (t *rawTriggerMap) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.SequenceNode {
		var list []string
		if err := value.Decode(&list); err != nil {
			return fmt.Errorf("on: %w", err)
		}
		if len(list) == 0 {
			return fmt.Errorf("on: must specify at least one trigger")
		}
		seen := map[string]bool{}
		for _, ev := range list {
			ev = strings.TrimSpace(ev)
			if ev == "schedule" || ev == "webhook" {
				return fmt.Errorf("on: %q requires structured map configuration (e.g. on: { %s: { ... } })", ev, ev)
			}
			cls, ok := ClassifyTrigger(ev)
			if !ok {
				return fmt.Errorf("on: unknown trigger event %q", ev)
			}
			if seen[ev] {
				continue
			}
			seen[ev] = true
			spec := TriggerSpec{Event: ev, Class: cls}
			if ev == "manual" {
				spec.ManualRoles = []string{"admin", "writer"}
			}
			if ev == "changeset.mirrored" {
				spec.MirrorRequired = true
				spec.BatchMode = "require_per_patchset"
			}
			t.Specs = append(t.Specs, spec)
		}
		return nil
	}
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("on: must be a trigger list or trigger mapping")
	}
	if len(value.Content) == 0 {
		return fmt.Errorf("on: must specify at least one trigger")
	}
	for i := 0; i+1 < len(value.Content); i += 2 {
		ev := strings.TrimSpace(value.Content[i].Value)
		cfgNode := value.Content[i+1]
		cls, ok := ClassifyTrigger(ev)
		if !ok {
			return fmt.Errorf("on.%s: unknown trigger event", ev)
		}
		spec, err := parseOneTrigger(ev, cls, cfgNode)
		if err != nil {
			return err
		}
		t.Specs = append(t.Specs, spec)
	}
	return nil
}

func parseOneTrigger(ev string, cls TriggerClass, node *yaml.Node) (TriggerSpec, error) {
	spec := TriggerSpec{Event: ev, Class: cls}
	isEmpty := node == nil || (node.Kind == yaml.ScalarNode && node.Tag == "!!null") ||
		(node.Kind == yaml.MappingNode && len(node.Content) == 0)

	switch ev {
	case "schedule":
		if isEmpty {
			return TriggerSpec{}, fmt.Errorf("on.schedule requires cron configuration")
		}
		var cfg struct {
			Cron         string `yaml:"cron"`
			Timezone     string `yaml:"timezone"`
			MissedPolicy string `yaml:"missed_policy"`
		}
		if err := decodeStrictYAML(mustMarshalYAML(node), &cfg); err != nil {
			return TriggerSpec{}, fmt.Errorf("on.schedule: %w", err)
		}
		tz, mp, err := ValidateCronAndTimezone(cfg.Cron, cfg.Timezone, cfg.MissedPolicy)
		if err != nil {
			return TriggerSpec{}, err
		}
		spec.Cron = strings.TrimSpace(cfg.Cron)
		spec.Timezone = tz
		spec.MissedPolicy = mp
		return spec, nil

	case "webhook":
		if isEmpty {
			return TriggerSpec{}, fmt.Errorf("on.webhook requires secret configuration")
		}
		var cfg struct {
			Secret            string `yaml:"secret"`
			SignatureHeader   string `yaml:"signature_header"`
			SignatureScheme   string `yaml:"signature_scheme"`
			DeliveryIDHeader  string `yaml:"delivery_id_header"`
			RequireDeliveryID *bool  `yaml:"require_delivery_id"`
			DedupeTTLSec      int    `yaml:"dedupe_ttl_sec"`
		}
		if err := decodeStrictYAML(mustMarshalYAML(node), &cfg); err != nil {
			return TriggerSpec{}, fmt.Errorf("on.webhook: %w", err)
		}
		if !secretNamePattern.MatchString(strings.TrimSpace(cfg.Secret)) {
			return TriggerSpec{}, fmt.Errorf("on.webhook.secret %q must match ^[A-Z_][A-Z0-9_]*$", cfg.Secret)
		}
		scheme := strings.TrimSpace(cfg.SignatureScheme)
		if scheme == "" {
			scheme = "hmac-sha256"
		}
		switch scheme {
		case "hmac-sha256", "github-sha256", "stripe-v1", "bearer":
		default:
			return TriggerSpec{}, fmt.Errorf("on.webhook.signature_scheme %q is invalid", scheme)
		}
		reqDelivery := true
		if cfg.RequireDeliveryID != nil {
			reqDelivery = *cfg.RequireDeliveryID
		}
		ttl := cfg.DedupeTTLSec
		if ttl == 0 {
			ttl = DefaultDedupeTTLSec
		}
		if ttl < 60 || ttl > MaxDedupeTTLSec {
			return TriggerSpec{}, fmt.Errorf("on.webhook.dedupe_ttl_sec must be between 60 and %d", MaxDedupeTTLSec)
		}
		spec.WebhookSecret = strings.TrimSpace(cfg.Secret)
		spec.SignatureHeader = strings.TrimSpace(cfg.SignatureHeader)
		spec.SignatureScheme = scheme
		spec.DeliveryIDHeader = strings.TrimSpace(cfg.DeliveryIDHeader)
		spec.RequireDeliveryID = reqDelivery
		spec.DedupeTTLSec = ttl
		return spec, nil

	case "manual":
		spec.ManualRoles = []string{"admin", "writer"}
		if isEmpty {
			return spec, nil
		}
		var cfg struct {
			Roles        []string `yaml:"roles"`
			RequireHuman bool     `yaml:"require_human"`
			Confirm      string   `yaml:"confirm"`
		}
		if err := decodeStrictYAML(mustMarshalYAML(node), &cfg); err != nil {
			return TriggerSpec{}, fmt.Errorf("on.manual: %w", err)
		}
		if len(cfg.Roles) > 0 {
			for _, role := range cfg.Roles {
				if role != "admin" && role != "writer" {
					return TriggerSpec{}, fmt.Errorf("on.manual.roles %q must be admin or writer", role)
				}
			}
			spec.ManualRoles = cfg.Roles
		}
		if len(cfg.Confirm) > MaxConfirmBytes {
			return TriggerSpec{}, fmt.Errorf("on.manual.confirm exceeds %d bytes", MaxConfirmBytes)
		}
		spec.RequireHuman = cfg.RequireHuman
		spec.Confirm = strings.TrimSpace(cfg.Confirm)
		return spec, nil

	case "changeset.mirrored":
		spec.MirrorRequired = true
		spec.BatchMode = "require_per_patchset"
		if isEmpty {
			return spec, nil
		}
		var cfg struct {
			Paths          []string        `yaml:"paths"`
			Filter         *rawEventFilter `yaml:"filter"`
			MirrorRequired *bool           `yaml:"mirror_required"`
			BatchMode      string          `yaml:"batch_mode"`
		}
		if err := decodeStrictYAML(mustMarshalYAML(node), &cfg); err != nil {
			return TriggerSpec{}, fmt.Errorf("on.changeset.mirrored: %w", err)
		}
		spec.Paths = cfg.Paths
		spec.Filter = convertEventFilter(cfg.Filter)
		if cfg.MirrorRequired != nil {
			spec.MirrorRequired = *cfg.MirrorRequired
		}
		if cfg.BatchMode != "" {
			if cfg.BatchMode != "require_per_patchset" && cfg.BatchMode != "skip" {
				return TriggerSpec{}, fmt.Errorf("on.changeset.mirrored.batch_mode %q must be require_per_patchset or skip", cfg.BatchMode)
			}
			spec.BatchMode = cfg.BatchMode
		}
		return spec, nil

	case "workflow.completed", "check.completed":
		if isEmpty {
			return spec, nil
		}
		var cfg struct {
			Workflows   []string        `yaml:"workflows"`
			Checks      []string        `yaml:"checks"`
			Conclusions []string        `yaml:"conclusions"`
			Filter      *rawEventFilter `yaml:"filter"`
		}
		if err := decodeStrictYAML(mustMarshalYAML(node), &cfg); err != nil {
			return TriggerSpec{}, fmt.Errorf("on.%s: %w", ev, err)
		}
		for _, c := range cfg.Conclusions {
			switch c {
			case "success", "failure", "error", "canceled", "timed_out":
			default:
				return TriggerSpec{}, fmt.Errorf("on.%s.conclusions: invalid conclusion %q", ev, c)
			}
		}
		spec.CompletionWFs = cfg.Workflows
		spec.CompletionChecks = cfg.Checks
		spec.Conclusions = cfg.Conclusions
		spec.Filter = convertEventFilter(cfg.Filter)
		return spec, nil

	default:
		if isEmpty {
			return spec, nil
		}
		var cfg struct {
			Paths   []string        `yaml:"paths"`
			Changes []string        `yaml:"changes"`
			Refs    []string        `yaml:"refs"`
			Filter  *rawEventFilter `yaml:"filter"`
		}
		if err := decodeStrictYAML(mustMarshalYAML(node), &cfg); err != nil {
			return TriggerSpec{}, fmt.Errorf("on.%s: %w", ev, err)
		}
		spec.Paths = cfg.Paths
		spec.Changes = cfg.Changes
		spec.Refs = cfg.Refs
		spec.Filter = convertEventFilter(cfg.Filter)
		return spec, nil
	}
}

func convertEventFilter(raw *rawEventFilter) *EventFilter {
	if raw == nil {
		return nil
	}
	out := &EventFilter{
		Labels:     cloneStrings(raw.Labels),
		Slices:     cloneStrings(raw.Slices),
		ActorRoles: cloneStrings(raw.ActorRoles),
		Verdicts:   normalizeLowerTokens(raw.Verdicts),
		Severities: normalizeLowerTokens(raw.Severities),
		Mentioned:  normalizeMentionTokens(raw.Mentioned),
	}
	if raw.ExcludeSelf != nil {
		v := *raw.ExcludeSelf
		out.ExcludeSelf = &v
	}
	return out
}

func normalizeLowerTokens(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if v := strings.ToLower(strings.TrimSpace(s)); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func normalizeMentionTokens(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		v := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(s), "@"))
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

type rawInputSpec struct {
	Type        string   `yaml:"type"`
	Description string   `yaml:"description"`
	Required    bool     `yaml:"required"`
	Default     any      `yaml:"default"`
	Options     []string `yaml:"options"`
	Pattern     string   `yaml:"pattern"`
}

type rawCheckDecl struct {
	DisplayName       string   `yaml:"display_name"`
	Required          *bool    `yaml:"required"`
	From              string   `yaml:"from"`
	LocalCI           string   `yaml:"local_ci"`
	BaseSensitive     *bool    `yaml:"base_sensitive"`
	ReuseOnRebase     *bool    `yaml:"reuse_on_rebase"`
	DependencyPaths   []string `yaml:"dependency_paths"`
	InvalidationPaths []string `yaml:"invalidation_paths"`
}

type rawStepSpec struct {
	ID              string          `yaml:"id"`
	Name            string          `yaml:"name"`
	If              string          `yaml:"if"`
	ContinueOnError bool            `yaml:"continue_on_error"`
	Timeout         string          `yaml:"timeout"`
	Retry           *rawRetryConfig `yaml:"retry"`
	RunsOn          rawRunsOn       `yaml:"runs_on"`
	Secrets         rawSecrets      `yaml:"secrets"`
	Reveal          []string        `yaml:"reveal"`
	Network         []string        `yaml:"network"`
	Egress          string          `yaml:"egress"`
	Capabilities    []string        `yaml:"capabilities"`
	Bash            *rawBashSpec    `yaml:"bash"`
	Worker          *rawWorkerSpec  `yaml:"worker"`
	HTTP            *rawHTTPSpec    `yaml:"http"`
	Agent           *rawAgentSpec   `yaml:"agent"`
	Uses            string          `yaml:"uses"`
	With            map[string]any  `yaml:"with"`
}

type rawWorkflowFile struct {
	Version         int                     `yaml:"version"`
	Name            string                  `yaml:"name"`
	Description     string                  `yaml:"description"`
	Slice           string                  `yaml:"slice"`
	Enabled         *bool                   `yaml:"enabled"`
	InheritDefaults bool                    `yaml:"inherit_defaults"`
	On              rawTriggerMap           `yaml:"on"`
	Paths           []string                `yaml:"paths"`
	Changes         []string                `yaml:"changes"`
	Refs            []string                `yaml:"refs"`
	Filter          *rawEventFilter         `yaml:"filter"`
	Inputs          map[string]rawInputSpec `yaml:"inputs"`
	Check           *bool                   `yaml:"check"`
	Checks          map[string]rawCheckDecl `yaml:"checks"`
	Concurrency     rawConcurrencyConfig    `yaml:"concurrency"`
	Retry           *rawRetryConfig         `yaml:"retry"`
	Timeout         string                  `yaml:"timeout"`
	Secrets         rawSecrets              `yaml:"secrets"`
	Reveal          []string                `yaml:"reveal"`
	Network         []string                `yaml:"network"`
	Egress          string                  `yaml:"egress"`
	Capabilities    []string                `yaml:"capabilities"`
	RunsOn          rawRunsOn               `yaml:"runs_on"`
	Bash            *rawBashSpec            `yaml:"bash"`
	Worker          *rawWorkerSpec          `yaml:"worker"`
	HTTP            *rawHTTPSpec            `yaml:"http"`
	Agent           *rawAgentSpec           `yaml:"agent"`
	Uses            string                  `yaml:"uses"`
	With            map[string]any          `yaml:"with"`
	Steps           []rawStepSpec           `yaml:"steps"`
}

type rawCheckShorthand struct {
	Name              string            `yaml:"name"`
	Description       string            `yaml:"description"`
	Enabled           *bool             `yaml:"enabled"`
	Required          *bool             `yaml:"required"`
	LocalCI           string            `yaml:"local_ci"`
	BaseSensitive     *bool             `yaml:"base_sensitive"`
	ReuseOnRebase     *bool             `yaml:"reuse_on_rebase"`
	Paths             []string          `yaml:"paths"`
	Changes           []string          `yaml:"changes"`
	DependencyPaths   []string          `yaml:"dependency_paths"`
	InvalidationPaths []string          `yaml:"invalidation_paths"`
	Filter            *rawEventFilter   `yaml:"filter"`
	RunsOn            rawRunsOn         `yaml:"runs_on"`
	Container         *rawContainerSpec `yaml:"container"`
	Services          *[]string         `yaml:"services"`
	Run               string            `yaml:"run"`
	Script            string            `yaml:"script"`
	WorkingDir        string            `yaml:"working_dir"`
	Include           []string          `yaml:"include"`
	Exclude           []string          `yaml:"exclude"`
	Env               rawEnvMap         `yaml:"env"`
	Caches            *[]rawCacheSpec   `yaml:"caches"`
	WarmCaches        *[]string         `yaml:"warm_caches"`
	Timeout           string            `yaml:"timeout"`
	Retry             *rawRetryConfig   `yaml:"retry"`
	Secrets           rawSecrets        `yaml:"secrets"`
	Reveal            []string          `yaml:"reveal"`
	Network           []string          `yaml:"network"`
	Egress            string            `yaml:"egress"`
}

type rawWorkflowDefaults struct {
	RunsOn     rawRunsOn         `yaml:"runs_on"`
	Runtime    string            `yaml:"runtime"`
	Size       string            `yaml:"size"`
	Container  *rawContainerSpec `yaml:"container"`
	Checkout   string            `yaml:"checkout"`
	Include    []string          `yaml:"include"`
	Exclude    []string          `yaml:"exclude"`
	WorkingDir string            `yaml:"working_dir"`
	Env        rawEnvMap         `yaml:"env"`
	Caches     []rawCacheSpec    `yaml:"caches"`
	WarmCaches []string          `yaml:"warm_caches"`
	Timeout    string            `yaml:"timeout"`
	Check      *struct {
		LocalCI       string `yaml:"local_ci"`
		BaseSensitive *bool  `yaml:"base_sensitive"`
		ReuseOnRebase *bool  `yaml:"reuse_on_rebase"`
	} `yaml:"check"`
}

type rawConfigFile struct {
	Version  int                          `yaml:"version"`
	Owners   yaml.Node                    `yaml:"owners"`
	Merge    yaml.Node                    `yaml:"merge"`
	Cache    yaml.Node                    `yaml:"cache"`
	Hooks    yaml.Node                    `yaml:"hooks"`
	Agent    yaml.Node                    `yaml:"agent"`
	Schemas  yaml.Node                    `yaml:"schemas"`
	Defaults *rawWorkflowDefaults         `yaml:"defaults"`
	Services map[string]rawServiceSpec    `yaml:"services"`
	Checks   map[string]rawCheckShorthand `yaml:"checks"`
}

func parseDurationMS(raw, field string, defaultDur time.Duration) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return defaultDur.Milliseconds(), nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("%s %q: invalid duration: %w", field, raw, err)
	}
	if d <= 0 || d > MaxWorkflowTimeout {
		return 0, fmt.Errorf("%s %q must be > 0 and <= %s", field, raw, MaxWorkflowTimeout)
	}
	return d.Milliseconds(), nil
}

func parseInputs(raw map[string]rawInputSpec) (map[string]InputSpec, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]InputSpec, len(raw))
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !inputNamePattern.MatchString(k) {
			return nil, fmt.Errorf("inputs.%q: invalid input name", k)
		}
		spec := raw[k]
		t := strings.TrimSpace(spec.Type)
		if t == "" {
			t = "string"
		}
		switch t {
		case "string", "choice", "boolean", "number":
		default:
			return nil, fmt.Errorf("inputs.%s.type %q must be string, choice, boolean, or number", k, t)
		}
		if t == "choice" && len(spec.Options) == 0 {
			return nil, fmt.Errorf("inputs.%s: choice input requires non-empty options", k)
		}
		if len(spec.Description) > MaxInputDescBytes {
			return nil, fmt.Errorf("inputs.%s.description exceeds %d bytes", k, MaxInputDescBytes)
		}
		in := InputSpec{
			Type:        t,
			Description: strings.TrimSpace(spec.Description),
			Required:    spec.Required,
			Options:     cloneStrings(spec.Options),
			Pattern:     spec.Pattern,
		}
		if spec.Default != nil {
			in.HasDefault = true
			in.Default = fmt.Sprint(spec.Default)
		}
		out[k] = in
	}
	return out, nil
}

func parseSecretListAndBindings(raw rawSecrets) ([]string, map[string]string, error) {
	if len(raw.Bindings) > 0 {
		slots := make([]string, 0, len(raw.Bindings))
		for slot := range raw.Bindings {
			slots = append(slots, slot)
		}
		sort.Strings(slots)
		var secrets []string
		bindings := make(map[string]string, len(raw.Bindings))
		seen := map[string]bool{}
		for _, slot := range slots {
			callerSecret := strings.TrimSpace(raw.Bindings[slot])
			if !secretNamePattern.MatchString(slot) {
				return nil, nil, fmt.Errorf("secret slot %q must match ^[A-Z_][A-Z0-9_]*$", slot)
			}
			if !secretNamePattern.MatchString(callerSecret) {
				return nil, nil, fmt.Errorf("secret name %q must match ^[A-Z_][A-Z0-9_]*$", callerSecret)
			}
			bindings[slot] = callerSecret
			if !seen[callerSecret] {
				seen[callerSecret] = true
				secrets = append(secrets, callerSecret)
			}
		}
		sort.Strings(secrets)
		return secrets, bindings, nil
	}
	var secrets []string
	seen := map[string]bool{}
	for _, name := range raw.List {
		name = strings.TrimSpace(name)
		if !secretNamePattern.MatchString(name) {
			return nil, nil, fmt.Errorf("secret name %q must match ^[A-Z_][A-Z0-9_]*$", name)
		}
		if !seen[name] {
			seen[name] = true
			secrets = append(secrets, name)
		}
	}
	sort.Strings(secrets)
	return secrets, nil, nil
}

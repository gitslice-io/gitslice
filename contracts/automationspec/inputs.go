package automationspec

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"gopkg.in/yaml.v3"

	"gitslice.io/gitslice/contracts/checks"
)

// Input types for manual automations.
const (
	InputTypeString  = "string"
	InputTypeChoice  = "choice"
	InputTypeBoolean = "boolean"
	InputTypeNumber  = "number"
)

// Manual roles.
const (
	ManualRoleAdmin  = "admin"
	ManualRoleWriter = "writer"
)

// Bash egress modes.
const (
	EgressOffline  = "offline"
	EgressHTTPGate = "http-gate"
	EgressDirect   = "direct"
)

// Bash runtimes (curated Cloudflare Container profiles).
const (
	BashRuntimeBase   = "base"
	BashRuntimeNode   = "node"
	BashRuntimePython = "python"
	BashRuntimeGo     = "go"
	BashRuntimeCloud  = "cloud"
)

// Bash container sizes.
const (
	BashSizeLite      = "lite"
	BashSizeBasic     = "basic"
	BashSizeStandard1 = "standard-1"
	BashSizeStandard2 = "standard-2"
)

// Bash checkout modes.
const (
	BashCheckoutNone    = "none"
	BashCheckoutFolder  = "folder"
	BashCheckoutAccount = "account"
)

// Bash limits.
const (
	DefaultBashTimeout   = 5 * time.Minute
	MaxBashTimeout       = 15 * time.Minute
	MaxRunnerBashTimeout = time.Hour
	MaxInputs            = 32
	MaxInputValueBytes   = 4 << 10
	MaxConfirmBytes      = 240
	MaxDescriptionLen    = 500
	MaxBashRunBytes      = 64 << 10
	MaxBashCaches        = 4
	MaxBashCachePaths    = 8
	MaxBashCacheKeyLen   = 128
	MaxBashRestoreKeys   = 8
	MaxRunsOnTargets     = 16
)

// Target kinds accepted by action.bash.runs_on.
const (
	RunsOnKindAgent = "agent"
	RunsOnKindLabel = "label"
)

// BashCacheSpec declares one persistent build cache entry for a bash action.
type BashCacheSpec struct {
	Key         string   `json:"key"`
	RestoreKeys []string `json:"restore_keys,omitempty"`
	Paths       []string `json:"paths"`
}

// InputSpec describes one typed input of a manual automation.
type InputSpec struct {
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Default     string   `json:"default,omitempty"`
	HasDefault  bool     `json:"has_default,omitempty"`
	Options     []string `json:"options,omitempty"`
	Pattern     string   `json:"pattern,omitempty"`
}

// ManualPolicy governs who may invoke a manual automation and whether UI/CLI
// should ask for explicit confirmation.
type ManualPolicy struct {
	Roles        []string `json:"roles,omitempty"`
	RequireHuman bool     `json:"require_human,omitempty"`
	Confirm      string   `json:"confirm,omitempty"`
}

// AllowsWriter reports whether non-admin writers may invoke the automation.
func (p *ManualPolicy) AllowsWriter() bool {
	if p == nil || len(p.Roles) == 0 {
		return true
	}
	return contains(p.Roles, ManualRoleWriter)
}

// BashAction runs a bash command or script inside an ephemeral Cloudflare
// Container or on one or more targeted automation agents (when RunsOn is set).
type BashAction struct {
	Run        string            `json:"run,omitempty"`
	Script     string            `json:"script,omitempty"`
	Runtime    string            `json:"runtime,omitempty"`
	Size       string            `json:"size,omitempty"`
	Checkout   string            `json:"checkout"`
	Include    []string          `json:"include,omitempty"`
	Exclude    []string          `json:"exclude,omitempty"`
	WorkingDir string            `json:"working_dir"`
	Env        map[string]string `json:"env,omitempty"`
	Cache      []BashCacheSpec   `json:"cache,omitempty"`
	// RunsOn targets automation agents by runner label (e.g. prod-vm) or
	// agent/daemon ID (agent_<hex>).
	RunsOn []string `json:"runs_on,omitempty"`
	// Self-hosted container execution fields (require RunsOn).
	Image            string                    `json:"image,omitempty"`
	Build            *checks.Build             `json:"build,omitempty"`
	Setup            []string                  `json:"setup,omitempty"`
	Services         []string                  `json:"services,omitempty"`
	ServiceSpecs     map[string]checks.Service `json:"service_specs,omitempty"`
	Memory           string                    `json:"memory,omitempty"`
	CPUs             string                    `json:"cpus,omitempty"`
	ContainerNetwork bool                      `json:"container_network,omitempty"`
}

// HasRunsOn reports whether this bash action targets self-hosted automation agents.
func (b *BashAction) HasRunsOn() bool {
	return b != nil && len(b.RunsOn) > 0
}

// HasContainer reports whether this bash action runs inside a custom container
// (either on a runs_on runner or on the slice/account automation daemon pool).
func (b *BashAction) HasContainer() bool {
	return b != nil && (b.Image != "" || b.Build != nil || len(b.Setup) > 0 || len(b.Services) > 0)
}

// UsesDaemonContainer reports whether this bash action executes in a custom
// container on the slice/account automation daemon pool (agentd) rather than
// Cloudflare Containers or an explicit runs_on runner.
func (b *BashAction) UsesDaemonContainer() bool {
	return b != nil && b.HasContainer() && !b.HasRunsOn()
}

// RunsOnKey returns a canonical non-empty storage representation of RunsOn
// targets, or "" for container-hosted or daemon-pool runs.
func (b *BashAction) RunsOnKey() string {
	if b == nil || len(b.RunsOn) == 0 {
		return ""
	}
	return strings.Join(b.RunsOn, ",")
}

var (
	inputNamePattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]*$`)
	envNamePattern   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	agentIDPattern   = regexp.MustCompile(`^agent_[0-9a-f]{8,64}$`)
	runsOnPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	// HashFilesExpr matches ${{ hashFiles('glob1', 'glob2') }} in bash cache keys.
	HashFilesExpr = regexp.MustCompile(`\$\{\{\s*hashFiles\(([^)]+)\)\s*\}\}`)
)

// ParseRunsOnTarget validates and classifies one action.bash.runs_on target:
//   - agent_<hex>         -> RunsOnKindAgent
//   - <label/username>    -> RunsOnKindLabel
func ParseRunsOnTarget(raw string) (kind, canonical string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", fmt.Errorf("runs_on target must not be empty")
	}
	if strings.HasPrefix(s, "@") {
		return "", "", fmt.Errorf("runs_on %q: use runner labels (e.g. prod-vm) instead of @account/group", raw)
	}
	lower := strings.ToLower(s)
	if agentIDPattern.MatchString(lower) {
		return RunsOnKindAgent, lower, nil
	}
	if runsOnPattern.MatchString(lower) {
		return RunsOnKindLabel, lower, nil
	}
	return "", "", fmt.Errorf("runs_on %q must be a runner label (e.g. prod-vm) or an agent ID (agent_<hex>)", raw)
}

type rawRunsOn []string

func (r *rawRunsOn) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		var single string
		if err := value.Decode(&single); err != nil {
			return err
		}
		if strings.TrimSpace(single) != "" {
			*r = []string{single}
		}
		return nil
	case yaml.SequenceNode:
		var list []string
		if err := value.Decode(&list); err != nil {
			return err
		}
		*r = list
		return nil
	default:
		return fmt.Errorf("runs_on must be a string or list of strings")
	}
}

type rawBashCacheSpec struct {
	MountPath   string   `yaml:"-"`
	Key         string   `yaml:"key"`
	RestoreKeys []string `yaml:"restore_keys"`
	Paths       []string `yaml:"paths"`
}

func (r *rawBashCacheSpec) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		var p string
		if err := value.Decode(&p); err != nil {
			return err
		}
		r.MountPath = p
		return nil
	}
	type alias rawBashCacheSpec
	var a alias
	if err := decodeNodeStrict(value, &a); err != nil {
		return err
	}
	*r = rawBashCacheSpec(a)
	return nil
}

// InputEnvName maps an automation input name to its bash environment variable
// name (for example, "dry-run" -> "INPUT_DRY_RUN").
func InputEnvName(name string) string {
	upper := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(name), "-", "_"))
	return "INPUT_" + upper
}

type rawInputSpec struct {
	Type        string   `yaml:"type"`
	Description string   `yaml:"description"`
	Required    bool     `yaml:"required"`
	Default     any      `yaml:"default"`
	Options     []string `yaml:"options"`
	Pattern     string   `yaml:"pattern"`
}

type rawManualPolicy struct {
	Roles        []string `yaml:"roles"`
	RequireHuman bool     `yaml:"require_human"`
	Confirm      string   `yaml:"confirm"`
}

type rawBashAction struct {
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
	Network    *bool              `yaml:"network"`
}

func parseInputs(raw map[string]rawInputSpec) (map[string]InputSpec, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > MaxInputs {
		return nil, fmt.Errorf("inputs: at most %d inputs are allowed", MaxInputs)
	}
	out := make(map[string]InputSpec, len(raw))
	envSeen := make(map[string]string, len(raw))
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !inputNamePattern.MatchString(name) {
			return nil, fmt.Errorf("input %q: names must match ^[a-zA-Z_][a-zA-Z0-9_-]*$", name)
		}
		envName := InputEnvName(name)
		if prev, exists := envSeen[envName]; exists {
			return nil, fmt.Errorf("input %q collides with input %q (both map to %s)", name, prev, envName)
		}
		envSeen[envName] = name

		spec, err := parseOneInput(name, raw[name])
		if err != nil {
			return nil, err
		}
		out[name] = spec
	}
	return out, nil
}

func parseOneInput(name string, raw rawInputSpec) (InputSpec, error) {
	typ := strings.TrimSpace(raw.Type)
	if typ == "" {
		typ = InputTypeString
	}
	switch typ {
	case InputTypeString, InputTypeChoice, InputTypeBoolean, InputTypeNumber:
	default:
		return InputSpec{}, fmt.Errorf("input %q: unknown type %q (use string, choice, boolean or number)", name, typ)
	}
	desc := strings.TrimSpace(raw.Description)
	if len(desc) > MaxDescriptionLen {
		return InputSpec{}, fmt.Errorf("input %q: description is longer than %d bytes", name, MaxDescriptionLen)
	}
	var options []string
	if typ == InputTypeChoice {
		if len(raw.Options) == 0 {
			return InputSpec{}, fmt.Errorf("input %q: choice input requires options", name)
		}
		for _, opt := range raw.Options {
			if strings.ContainsRune(opt, '\x00') {
				return InputSpec{}, fmt.Errorf("input %q: option contains NUL", name)
			}
			options = appendUnique(options, opt)
		}
	} else if len(raw.Options) > 0 {
		return InputSpec{}, fmt.Errorf("input %q: options only apply to choice inputs", name)
	}
	pattern := strings.TrimSpace(raw.Pattern)
	if pattern != "" {
		if typ != InputTypeString {
			return InputSpec{}, fmt.Errorf("input %q: pattern only applies to string inputs", name)
		}
		if _, err := regexp.Compile(pattern); err != nil {
			return InputSpec{}, fmt.Errorf("input %q: invalid pattern %q: %v", name, pattern, err)
		}
	}
	spec := InputSpec{
		Type:        typ,
		Description: desc,
		Required:    raw.Required,
		Options:     options,
		Pattern:     pattern,
	}
	if raw.Default != nil {
		val, err := stringifyDefault(raw.Default)
		if err != nil {
			return InputSpec{}, fmt.Errorf("input %q: default: %v", name, err)
		}
		normalized, err := validateInputValue(name, spec, val)
		if err != nil {
			return InputSpec{}, fmt.Errorf("input %q default: %v", name, err)
		}
		spec.Default = normalized
		spec.HasDefault = true
	}
	return spec, nil
}

func stringifyDefault(v any) (string, error) {
	switch val := v.(type) {
	case string:
		return val, nil
	case bool:
		return strconv.FormatBool(val), nil
	case int:
		return strconv.Itoa(val), nil
	case int64:
		return strconv.FormatInt(val, 10), nil
	case uint64:
		return strconv.FormatUint(val, 10), nil
	case float64:
		return strconv.FormatFloat(val, 'f', -1, 64), nil
	default:
		return "", fmt.Errorf("must be a scalar string, boolean or number")
	}
}

func parseManualPolicy(raw *rawManualPolicy, on []string) (*ManualPolicy, error) {
	if raw == nil {
		return nil, nil
	}
	if !contains(on, EventManual) {
		return nil, fmt.Errorf("manual policy requires manual in on")
	}
	var roles []string
	for _, role := range raw.Roles {
		role = strings.ToLower(strings.TrimSpace(role))
		switch role {
		case ManualRoleAdmin, ManualRoleWriter:
			roles = appendUnique(roles, role)
		default:
			return nil, fmt.Errorf("manual.roles %q (use admin or writer)", role)
		}
	}
	confirm := strings.TrimSpace(raw.Confirm)
	if len(confirm) > MaxConfirmBytes {
		return nil, fmt.Errorf("manual.confirm is longer than %d bytes", MaxConfirmBytes)
	}
	return &ManualPolicy{
		Roles:        roles,
		RequireHuman: raw.RequireHuman,
		Confirm:      confirm,
	}, nil
}

// ValidateInputs validates and normalizes user-supplied inputs for an
// automation. When specs is empty, arbitrary key/value inputs (bounded in count
// and size) are still accepted for lightweight scripts; when specs is non-empty,
// unknown inputs are rejected and defaults/types/patterns are enforced.
func ValidateInputs(specs map[string]InputSpec, provided map[string]string) (map[string]string, error) {
	if len(specs) == 0 {
		if len(provided) == 0 {
			return nil, nil
		}
		if len(provided) > MaxInputs {
			return nil, fmt.Errorf("at most %d inputs are allowed", MaxInputs)
		}
		out := make(map[string]string, len(provided))
		for k, v := range provided {
			if !inputNamePattern.MatchString(k) {
				return nil, fmt.Errorf("invalid input name %q", k)
			}
			if len(v) > MaxInputValueBytes || strings.ContainsRune(v, '\x00') {
				return nil, fmt.Errorf("input %q exceeds size limit or contains NUL", k)
			}
			out[k] = v
		}
		return out, nil
	}
	for k := range provided {
		if _, ok := specs[k]; !ok {
			return nil, fmt.Errorf("unknown input %q", k)
		}
	}
	out := make(map[string]string, len(specs))
	names := make([]string, 0, len(specs))
	for name := range specs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		spec := specs[name]
		raw, ok := provided[name]
		if !ok || raw == "" {
			if spec.HasDefault {
				out[name] = spec.Default
				continue
			}
			if spec.Required {
				return nil, fmt.Errorf("input %q is required", name)
			}
			continue
		}
		val, err := validateInputValue(name, spec, raw)
		if err != nil {
			return nil, err
		}
		out[name] = val
	}
	return out, nil
}

func validateInputValue(name string, spec InputSpec, value string) (string, error) {
	if len(value) > MaxInputValueBytes {
		return "", fmt.Errorf("input %q is larger than %d bytes", name, MaxInputValueBytes)
	}
	if strings.ContainsRune(value, '\x00') {
		return "", fmt.Errorf("input %q contains NUL", name)
	}
	switch spec.Type {
	case InputTypeString:
		if spec.Pattern != "" {
			re, err := regexp.Compile(spec.Pattern)
			if err != nil {
				return "", fmt.Errorf("input %q has invalid pattern", name)
			}
			if !re.MatchString(value) {
				return "", fmt.Errorf("input %q value %q does not match %s", name, value, spec.Pattern)
			}
		}
		return value, nil
	case InputTypeChoice:
		if !contains(spec.Options, value) {
			return "", fmt.Errorf("input %q value %q must be one of %s", name, value, strings.Join(spec.Options, ", "))
		}
		return value, nil
	case InputTypeBoolean:
		b, err := strconv.ParseBool(strings.ToLower(strings.TrimSpace(value)))
		if err != nil {
			return "", fmt.Errorf("input %q value %q must be true or false", name, value)
		}
		return strconv.FormatBool(b), nil
	case InputTypeNumber:
		trimmed := strings.TrimSpace(value)
		if _, err := strconv.ParseFloat(trimmed, 64); err != nil {
			return "", fmt.Errorf("input %q value %q must be a number", name, value)
		}
		return trimmed, nil
	default:
		return value, nil
	}
}

func parseBashAction(raw rawBashAction, t Automation) (*BashAction, string, error) {
	return parseBashActionWithDefaults(raw, t, nil, nil)
}

func parseBashActionWithDefaults(raw rawBashAction, t Automation, defaults *Defaults, services map[string]checks.Service) (*BashAction, string, error) {
	run := raw.Run
	script := strings.TrimSpace(raw.Script)
	if strings.TrimSpace(run) == "" && script == "" {
		return nil, "", fmt.Errorf("action.bash requires run or script")
	}
	if strings.TrimSpace(run) != "" && script != "" {
		return nil, "", fmt.Errorf("action.bash accepts either run or script, not both")
	}
	if len(run) > MaxBashRunBytes || strings.ContainsRune(run, '\x00') {
		return nil, "", fmt.Errorf("action.bash.run exceeds %d KiB or contains NUL", MaxBashRunBytes>>10)
	}
	if script != "" {
		cleaned, err := cleanBashScriptPath(script)
		if err != nil {
			return nil, "", err
		}
		script = cleaned
	}

	var runsOn []string
	if len(raw.RunsOn) > MaxRunsOnTargets {
		return nil, "", fmt.Errorf("action.bash.runs_on has %d targets (at most %d)", len(raw.RunsOn), MaxRunsOnTargets)
	}
	for _, target := range raw.RunsOn {
		_, canonical, err := ParseRunsOnTarget(target)
		if err != nil {
			return nil, "", fmt.Errorf("action.bash.%w", err)
		}
		runsOn = appendUnique(runsOn, canonical)
	}
	// Inherit defaults.runs_on only when the automation did not request a hosted runtime/size/network/egress.
	if len(runsOn) == 0 && defaults != nil && len(defaults.RunsOn) > 0 &&
		strings.TrimSpace(raw.Runtime) == "" && strings.TrimSpace(raw.Size) == "" &&
		strings.TrimSpace(t.Egress) == "" && len(t.Network) == 0 {
		runsOn = append([]string(nil), defaults.RunsOn...)
	}

	runtime := strings.ToLower(strings.TrimSpace(raw.Runtime))
	size := strings.ToLower(strings.TrimSpace(raw.Size))

	// Parse self-hosted container fields (inheriting from defaults when runs_on is active).
	image := strings.TrimSpace(raw.Image)
	if image != "" && raw.Build != nil {
		return nil, "", fmt.Errorf("action.bash: image and build are mutually exclusive")
	}
	if image != "" {
		if err := checks.ValidateImageRef(image); err != nil {
			return nil, "", fmt.Errorf("action.bash.image: %w", err)
		}
	}
	var buildSpec *checks.Build
	if raw.Build != nil {
		b, err := checks.ParseBuild("action.bash", raw.Build)
		if err != nil {
			return nil, "", err
		}
		buildSpec = b
	}
	var setup []string
	if len(raw.Setup) > 0 {
		if err := checks.ValidateSetupCommands(raw.Setup); err != nil {
			return nil, "", fmt.Errorf("action.bash.setup: %w", err)
		}
		setup = append([]string(nil), raw.Setup...)
	}
	var svcNames []string
	for _, s := range raw.Services {
		s = strings.TrimSpace(s)
		if _, ok := services[s]; !ok {
			return nil, "", fmt.Errorf("action.bash.services: unknown service %q (declare it under top-level services)", s)
		}
		svcNames = appendUnique(svcNames, s)
	}
	mem := strings.TrimSpace(raw.Memory)
	if mem != "" {
		if _, err := checks.ParseMemoryBytes(mem); err != nil {
			return nil, "", fmt.Errorf("action.bash.memory: %w", err)
		}
	}
	cpus := strings.TrimSpace(raw.CPUs)
	if cpus != "" {
		if _, err := checks.ParseCPUs(cpus); err != nil {
			return nil, "", fmt.Errorf("action.bash.cpus: %w", err)
		}
	}
	containerNetwork := false
	if raw.Network != nil {
		containerNetwork = *raw.Network
	}

	// Inherit container defaults only when the automation did not explicitly
	// override runs_on (e.g. a host-mode VM deploy script sitting beside Go CI
	// checks in the same automations.yaml) and did not ask for a Cloudflare
	// hosted runtime/size/egress/network allowlist.
	inheritContainerDefaults := defaults != nil && len(raw.RunsOn) == 0 &&
		runtime == "" && size == "" && strings.TrimSpace(t.Egress) == "" && len(t.Network) == 0
	if inheritContainerDefaults {
		if image == "" && buildSpec == nil {
			image = defaults.Image
			if defaults.Build != nil {
				b := *defaults.Build
				b.Inputs = append([]string(nil), defaults.Build.Inputs...)
				buildSpec = &b
			}
		}
		if len(setup) == 0 && len(defaults.Setup) > 0 {
			setup = append([]string(nil), defaults.Setup...)
		}
		if len(svcNames) == 0 && len(defaults.Services) > 0 {
			svcNames = append([]string(nil), defaults.Services...)
		}
		if mem == "" {
			mem = defaults.Memory
		}
		if cpus == "" {
			cpus = defaults.CPUs
		}
		if raw.Network == nil && defaults.ContainerNetwork != nil {
			containerNetwork = *defaults.ContainerNetwork
		}
	}

	hasContainerField := image != "" || buildSpec != nil || len(setup) > 0 || len(svcNames) > 0 || mem != "" || cpus != "" || containerNetwork
	if len(runsOn) > 0 || hasContainerField {
		if runtime != "" {
			return nil, "", fmt.Errorf("action.bash.runtime cannot be combined with runs_on or custom container image/build")
		}
		if size != "" {
			return nil, "", fmt.Errorf("action.bash.size cannot be combined with runs_on or custom container image/build")
		}
		if strings.TrimSpace(t.Egress) != "" {
			return nil, "", fmt.Errorf("egress cannot be combined with action.bash.runs_on or custom container image/build")
		}
		if len(t.Network) > 0 {
			return nil, "", fmt.Errorf("network allowlist cannot be combined with action.bash.runs_on or custom container image/build")
		}
		if len(svcNames) > 0 && image == "" && buildSpec == nil && len(setup) == 0 {
			return nil, "", fmt.Errorf("action.bash.services requires action.bash.image or action.bash.build")
		}
		if len(runsOn) == 0 && image == "" && buildSpec == nil && len(setup) == 0 {
			return nil, "", fmt.Errorf("action.bash memory, cpus, and container network require image, build, setup, or runs_on")
		}
	} else {
		if runtime == "" {
			runtime = BashRuntimeBase
		}
		switch runtime {
		case BashRuntimeBase, BashRuntimeNode, BashRuntimePython, BashRuntimeGo, BashRuntimeCloud:
		default:
			return nil, "", fmt.Errorf("action.bash.runtime %q (use base, node, python, go or cloud)", runtime)
		}

		if size == "" {
			size = BashSizeBasic
		}
		switch size {
		case BashSizeLite, BashSizeBasic, BashSizeStandard1, BashSizeStandard2:
		default:
			return nil, "", fmt.Errorf("action.bash.size %q (use lite, basic, standard-1 or standard-2)", size)
		}
	}

	checkout := strings.ToLower(strings.TrimSpace(raw.Checkout))
	if checkout == "" && defaults != nil {
		checkout = defaults.Checkout
	}
	if checkout == "" {
		if hasContainerField || t.Required {
			checkout = BashCheckoutFolder
		} else if onlyChangesetEvents(t.On) {
			checkout = BashCheckoutNone
		} else {
			checkout = BashCheckoutFolder
		}
	}
	switch checkout {
	case BashCheckoutNone, BashCheckoutFolder, BashCheckoutAccount:
	default:
		return nil, "", fmt.Errorf("action.bash.checkout %q (use none, folder or account)", checkout)
	}
	if checkout == BashCheckoutNone && len(raw.Include) > 0 {
		return nil, "", fmt.Errorf("action.bash.include cannot be used with checkout: none")
	}
	if checkout == BashCheckoutNone && len(raw.Exclude) > 0 {
		return nil, "", fmt.Errorf("action.bash.exclude cannot be used with checkout: none")
	}

	workingDir := strings.TrimSpace(raw.WorkingDir)
	if workingDir == "" {
		workingDir = "."
	}
	if strings.HasPrefix(workingDir, "/") || strings.ContainsRune(workingDir, '\x00') {
		return nil, "", fmt.Errorf("action.bash.working_dir %q must be relative to the folder", workingDir)
	}
	workingDir = path.Clean(workingDir)
	if workingDir == ".." || strings.HasPrefix(workingDir, "../") {
		return nil, "", fmt.Errorf("action.bash.working_dir %q must not escape the folder", raw.WorkingDir)
	}

	include, err := parseCheckoutPaths("action.bash.include", raw.Include)
	if err != nil {
		return nil, "", err
	}
	exclude, err := parseCheckoutPaths("action.bash.exclude", raw.Exclude)
	if err != nil {
		return nil, "", err
	}
	if len(exclude) == 0 && checkout != BashCheckoutNone && defaults != nil && len(defaults.Exclude) > 0 {
		exclude = append([]string(nil), defaults.Exclude...)
	}

	var env map[string]string
	if (inheritContainerDefaults && len(defaults.Env) > 0) || len(raw.Env) > 0 {
		env = make(map[string]string)
		if inheritContainerDefaults {
			for k, v := range defaults.Env {
				if !contains(t.Secrets, k) {
					env[k] = v
				}
			}
		}
		for k, v := range raw.Env {
			if !envNamePattern.MatchString(k) {
				return nil, "", fmt.Errorf("action.bash.env key %q is not a valid environment variable name", k)
			}
			if strings.HasPrefix(k, "GITSLICE_") || strings.HasPrefix(k, "INPUT_") {
				return nil, "", fmt.Errorf("action.bash.env key %q is reserved", k)
			}
			if contains(t.Secrets, k) {
				return nil, "", fmt.Errorf("action.bash.env key %q collides with secret %s", k, k)
			}
			if strings.ContainsRune(v, '\x00') {
				return nil, "", fmt.Errorf("action.bash.env %q contains NUL", k)
			}
			env[k] = v
		}
	}

	caches, err := parseBashCaches(raw.Cache)
	if err != nil {
		return nil, "", err
	}
	if len(caches) == 0 && inheritContainerDefaults && len(defaults.Cache) > 0 {
		caches = make([]BashCacheSpec, len(defaults.Cache))
		for i, c := range defaults.Cache {
			caches[i] = BashCacheSpec{
				Key:         c.Key,
				RestoreKeys: append([]string(nil), c.RestoreKeys...),
				Paths:       append([]string(nil), c.Paths...),
			}
		}
	}

	var resolvedServices map[string]checks.Service
	if len(svcNames) > 0 {
		resolvedServices = make(map[string]checks.Service, len(svcNames))
		for _, s := range svcNames {
			svc := services[s]
			if len(svc.Env) > 0 {
				envCopy := make(map[string]string, len(svc.Env))
				for k, v := range svc.Env {
					envCopy[k] = v
				}
				svc.Env = envCopy
			}
			resolvedServices[s] = svc
		}
	}

	egress := ""
	if len(runsOn) == 0 && !hasContainerField {
		egress = strings.ToLower(strings.TrimSpace(t.Egress))
		switch egress {
		case "":
			if len(t.Network) > 0 {
				egress = EgressHTTPGate
			} else {
				egress = EgressOffline
			}
		case EgressOffline:
			if len(t.Network) > 0 {
				return nil, "", fmt.Errorf("egress: offline cannot be combined with network hosts")
			}
		case EgressHTTPGate:
			if len(t.Network) == 0 {
				return nil, "", fmt.Errorf("egress: http-gate requires at least one host in network")
			}
		case EgressDirect:
			if len(t.Network) > 0 {
				return nil, "", fmt.Errorf("egress: direct cannot be combined with network host allowlist (direct egress bypasses the HTTP gate)")
			}
			for _, sec := range t.Secrets {
				if !contains(t.Reveal, sec) {
					return nil, "", fmt.Errorf("egress: direct requires secret %s to be listed in reveal (sealed placeholders only unwrap through http-gate)", sec)
				}
			}
		default:
			return nil, "", fmt.Errorf("egress %q (use offline, http-gate or direct)", egress)
		}
	}

	return &BashAction{
		Run:              run,
		Script:           script,
		Runtime:          runtime,
		Size:             size,
		Checkout:         checkout,
		Include:          include,
		Exclude:          exclude,
		WorkingDir:       workingDir,
		Env:              env,
		Cache:            caches,
		RunsOn:           runsOn,
		Image:            image,
		Build:            buildSpec,
		Setup:            setup,
		Services:         svcNames,
		ServiceSpecs:     resolvedServices,
		Memory:           mem,
		CPUs:             cpus,
		ContainerNetwork: containerNetwork,
	}, egress, nil
}

func parseCheckoutPaths(field string, raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	isExclude := strings.HasSuffix(field, ".exclude")
	var out []string
	for _, p := range raw {
		p = strings.TrimSpace(p)
		if p == "" || strings.ContainsAny(p, "\r\n\x00") {
			return nil, fmt.Errorf("%s contains invalid path %q", field, p)
		}
		for _, seg := range strings.Split(p, "/") {
			if seg == ".." {
				return nil, fmt.Errorf("%s %q must not contain ..", field, p)
			}
		}
		cleaned := path.Clean(p)
		if isExclude && strings.ContainsAny(cleaned, "*?[{") {
			if !doublestar.ValidatePattern(cleaned) {
				return nil, fmt.Errorf("%s contains invalid glob pattern %q", field, p)
			}
		}
		out = appendUnique(out, cleaned)
	}
	return out, nil
}

func parseBashCaches(raw []rawBashCacheSpec) ([]BashCacheSpec, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > MaxBashCaches {
		return nil, fmt.Errorf("action.bash.cache has %d entries (at most %d)", len(raw), MaxBashCaches)
	}
	out := make([]BashCacheSpec, 0, len(raw))
	for i, c := range raw {
		if c.MountPath != "" {
			if err := checks.ValidateCacheList("action.bash", []string{c.MountPath}); err != nil {
				return nil, err
			}
			out = append(out, BashCacheSpec{Paths: []string{path.Clean(strings.ReplaceAll(strings.TrimSpace(c.MountPath), "\\", "/"))}})
			continue
		}
		key := strings.TrimSpace(c.Key)
		if key == "" || len(key) > MaxBashCacheKeyLen || strings.ContainsAny(key, "\r\n\x00") || strings.Contains(key, "..") {
			return nil, fmt.Errorf("action.bash.cache[%d].key %q is invalid (must be 1..%d chars without .. or newlines)", i, c.Key, MaxBashCacheKeyLen)
		}
		for _, m := range HashFilesExpr.FindAllStringSubmatch(key, -1) {
			if _, err := ParseHashFilesPatterns(m[1]); err != nil {
				return nil, fmt.Errorf("action.bash.cache[%d].key: %w", i, err)
			}
		}
		if len(c.RestoreKeys) > MaxBashRestoreKeys {
			return nil, fmt.Errorf("action.bash.cache[%d].restore_keys has %d entries (at most %d)", i, len(c.RestoreKeys), MaxBashRestoreKeys)
		}
		var restoreKeys []string
		for _, rk := range c.RestoreKeys {
			rk = strings.TrimSpace(rk)
			if rk == "" || len(rk) > MaxBashCacheKeyLen || strings.ContainsAny(rk, "\r\n\x00") || strings.Contains(rk, "..") {
				return nil, fmt.Errorf("action.bash.cache[%d].restore_keys contains invalid prefix %q", i, rk)
			}
			restoreKeys = appendUnique(restoreKeys, rk)
		}
		if len(c.Paths) == 0 {
			return nil, fmt.Errorf("action.bash.cache[%d].paths must have at least one path", i)
		}
		if len(c.Paths) > MaxBashCachePaths {
			return nil, fmt.Errorf("action.bash.cache[%d].paths has %d entries (at most %d)", i, len(c.Paths), MaxBashCachePaths)
		}
		var paths []string
		for _, p := range c.Paths {
			cleaned, err := cleanCachePath(p)
			if err != nil {
				return nil, fmt.Errorf("action.bash.cache[%d].paths: %w", i, err)
			}
			paths = appendUnique(paths, cleaned)
		}
		out = append(out, BashCacheSpec{Key: key, RestoreKeys: restoreKeys, Paths: paths})
	}
	return out, nil
}

// ParseHashFilesPatterns parses the argument list of hashFiles('a', 'b').
func ParseHashFilesPatterns(args string) ([]string, error) {
	parts := strings.Split(args, ",")
	out := make([]string, 0, len(parts))
	for _, raw := range parts {
		s := strings.TrimSpace(raw)
		if len(s) < 2 || (s[0] != '\'' && s[0] != '"') || s[len(s)-1] != s[0] {
			return nil, fmt.Errorf("hashFiles argument %q must be a quoted path or glob", raw)
		}
		pat := strings.TrimSpace(s[1 : len(s)-1])
		if pat == "" || strings.Contains(pat, "..") || strings.ContainsAny(pat, "\r\n\x00") {
			return nil, fmt.Errorf("hashFiles pattern %q is invalid", pat)
		}
		out = append(out, pat)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("hashFiles requires at least one pattern")
	}
	return out, nil
}

func cleanCachePath(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, "\r\n\x00") {
		return "", fmt.Errorf("invalid cache path %q", raw)
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", fmt.Errorf("cache path %q must not contain ..", raw)
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "/" || cleaned == "." || cleaned == ".." {
		return "", fmt.Errorf("cache path %q is too broad", raw)
	}
	for _, blocked := range []string{"/run/secrets", "/etc", "/proc", "/sys", "/dev"} {
		if cleaned == blocked || strings.HasPrefix(cleaned, blocked+"/") {
			return "", fmt.Errorf("cache path %q is not allowed", raw)
		}
	}
	return cleaned, nil
}

func cleanBashScriptPath(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("action.bash.script %q must be a relative path", raw)
	}
	cleaned := path.Clean(strings.TrimPrefix(raw, "./"))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("action.bash.script %q must stay inside its folder", raw)
	}
	return cleaned, nil
}

func onlyChangesetEvents(on []string) bool {
	if len(on) == 0 {
		return false
	}
	for _, ev := range on {
		switch ev {
		case EventChangesetCreated, EventChangesetUpdated, EventChangesetApproved, EventChangesetAbandoned, EventChangesetMirrored:
		default:
			return false
		}
	}
	return true
}

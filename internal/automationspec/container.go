package automationspec

import (
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"

	"gitslice.io/gitslice/internal/checks"
)

var serviceNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Defaults defines optional file-level defaults inherited by automations in
// .gitslice/automations.yaml unless overridden on an individual automation.
type Defaults struct {
	RunsOn           []string          `json:"runs_on,omitempty"`
	Checkout         string            `json:"checkout,omitempty"`
	Image            string            `json:"image,omitempty"`
	Build            *checks.Build     `json:"build,omitempty"`
	Setup            []string          `json:"setup,omitempty"`
	Services         []string          `json:"services,omitempty"`
	Cache            []BashCacheSpec   `json:"cache,omitempty"`
	Env              map[string]string `json:"env,omitempty"`
	Memory           string            `json:"memory,omitempty"`
	CPUs             string            `json:"cpus,omitempty"`
	ContainerNetwork *bool             `json:"container_network,omitempty"`
	Timeout          time.Duration     `json:"timeout,omitempty"`
	Required         *bool             `json:"required,omitempty"`
}

type rawBuild struct {
	Context    string   `yaml:"context"`
	Dockerfile string   `yaml:"dockerfile"`
	Inputs     []string `yaml:"inputs"`
	Timeout    string   `yaml:"timeout"`
}

type rawService struct {
	Image        string            `yaml:"image"`
	Env          map[string]string `yaml:"env"`
	Ready        string            `yaml:"ready"`
	ReadyTimeout string            `yaml:"ready_timeout"`
	Memory       string            `yaml:"memory"`
}

type rawDefaults struct {
	RunsOn   rawRunsOn          `yaml:"runs_on"`
	Checkout string             `yaml:"checkout"`
	Image    string             `yaml:"image"`
	Build    *rawBuild          `yaml:"build"`
	Setup    []string           `yaml:"setup"`
	Services []string           `yaml:"services"`
	Cache    []rawBashCacheSpec `yaml:"cache"`
	Env      map[string]string  `yaml:"env"`
	Memory   string             `yaml:"memory"`
	CPUs     string             `yaml:"cpus"`
	Network  *bool              `yaml:"network"`
	Timeout  string             `yaml:"timeout"`
	Required *bool              `yaml:"required"`
}

func parseBuildSpec(owner string, raw *rawBuild) (*checks.Build, error) {
	if raw == nil {
		return nil, nil
	}
	owner += ".build"
	dockerfile := strings.TrimSpace(raw.Dockerfile)
	if dockerfile == "" {
		return nil, fmt.Errorf("%s: dockerfile is required", owner)
	}
	ctxDir := strings.TrimSpace(raw.Context)
	if ctxDir == "" {
		ctxDir = "."
	}
	if err := validateBuildRelPath(owner, "context", ctxDir, true); err != nil {
		return nil, err
	}
	if err := validateBuildRelPath(owner, "dockerfile", dockerfile, false); err != nil {
		return nil, err
	}
	var inputs []string
	for _, inp := range raw.Inputs {
		if err := validateBuildRelPath(owner, "input", inp, false); err != nil {
			return nil, err
		}
		inputs = append(inputs, path.Clean(strings.ReplaceAll(strings.TrimSpace(inp), "\\", "/")))
	}
	var timeout time.Duration
	if strings.TrimSpace(raw.Timeout) != "" {
		d, err := parseDuration(raw.Timeout)
		if err != nil {
			return nil, fmt.Errorf("%s.timeout: %w", owner, err)
		}
		if d <= 0 || d > time.Hour {
			return nil, fmt.Errorf("%s.timeout must be between 1s and 1h", owner)
		}
		timeout = d
	}
	return &checks.Build{
		Context:    path.Clean(strings.ReplaceAll(ctxDir, "\\", "/")),
		Dockerfile: path.Clean(strings.ReplaceAll(dockerfile, "\\", "/")),
		Inputs:     inputs,
		Timeout:    timeout,
	}, nil
}

func validateBuildRelPath(owner, field, value string, absoluteOK bool) error {
	if strings.ContainsAny(value, "\r\n\x00") {
		return fmt.Errorf("%s: %s %q contains control characters", owner, field, value)
	}
	normalized := strings.ReplaceAll(strings.TrimSpace(value), "\\", "/")
	if normalized == "" {
		return fmt.Errorf("%s: %s is empty", owner, field)
	}
	if strings.HasPrefix(normalized, "/") && !absoluteOK {
		return fmt.Errorf("%s: %s %q must be relative to the build context", owner, field, value)
	}
	for _, seg := range strings.Split(normalized, "/") {
		if seg == ".." {
			return fmt.Errorf("%s: %s %q must not contain ..", owner, field, value)
		}
	}
	return nil
}

func parseServicesMap(raw map[string]rawService) (map[string]checks.Service, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]checks.Service, len(raw))
	for name, svc := range raw {
		if !serviceNamePattern.MatchString(name) {
			return nil, fmt.Errorf("service %q: name must be a host name (lowercase letters, digits, and -)", name)
		}
		img := strings.TrimSpace(svc.Image)
		if img == "" {
			return nil, fmt.Errorf("service %q: image is required", name)
		}
		if err := checks.ValidateImageRef(img); err != nil {
			return nil, fmt.Errorf("service %q image: %w", name, err)
		}
		if err := checks.ValidateEnvMap(svc.Env); err != nil {
			return nil, fmt.Errorf("service %q env: %w", name, err)
		}
		if strings.ContainsRune(svc.Ready, '\x00') {
			return nil, fmt.Errorf("service %q ready must not contain NUL", name)
		}
		var readyTimeout time.Duration
		if strings.TrimSpace(svc.ReadyTimeout) != "" {
			d, err := parseDuration(svc.ReadyTimeout)
			if err != nil {
				return nil, fmt.Errorf("service %q ready_timeout: %w", name, err)
			}
			if d <= 0 {
				return nil, fmt.Errorf("service %q ready_timeout must be positive", name)
			}
			readyTimeout = d
		}
		mem := strings.TrimSpace(svc.Memory)
		if mem != "" {
			if _, err := checks.ParseMemoryBytes(mem); err != nil {
				return nil, fmt.Errorf("service %q memory: %w", name, err)
			}
		}
		var env map[string]string
		if len(svc.Env) > 0 {
			env = make(map[string]string, len(svc.Env))
			for k, v := range svc.Env {
				env[k] = v
			}
		}
		out[name] = checks.Service{
			Image:        img,
			Env:          env,
			Ready:        svc.Ready,
			ReadyTimeout: readyTimeout,
			Memory:       mem,
		}
	}
	return out, nil
}

func parseDefaultsSpec(raw *rawDefaults, services map[string]checks.Service) (*Defaults, error) {
	if raw == nil {
		return nil, nil
	}
	out := &Defaults{
		ContainerNetwork: raw.Network,
		Required:         raw.Required,
	}
	if len(raw.RunsOn) > MaxRunsOnTargets {
		return nil, fmt.Errorf("defaults.runs_on has %d targets (at most %d)", len(raw.RunsOn), MaxRunsOnTargets)
	}
	for _, target := range raw.RunsOn {
		_, canonical, err := ParseRunsOnTarget(target)
		if err != nil {
			return nil, fmt.Errorf("defaults.%w", err)
		}
		out.RunsOn = appendUnique(out.RunsOn, canonical)
	}
	if co := strings.ToLower(strings.TrimSpace(raw.Checkout)); co != "" {
		switch co {
		case BashCheckoutNone, BashCheckoutFolder, BashCheckoutAccount:
			out.Checkout = co
		default:
			return nil, fmt.Errorf("defaults.checkout %q (use none, folder or account)", co)
		}
	}
	img := strings.TrimSpace(raw.Image)
	if img != "" && raw.Build != nil {
		return nil, fmt.Errorf("defaults: image and build are mutually exclusive")
	}
	if img != "" {
		if err := checks.ValidateImageRef(img); err != nil {
			return nil, fmt.Errorf("defaults.image: %w", err)
		}
		out.Image = img
	}
	if raw.Build != nil {
		b, err := parseBuildSpec("defaults", raw.Build)
		if err != nil {
			return nil, err
		}
		out.Build = b
	}
	if len(raw.Setup) > 0 {
		if err := checks.ValidateSetupCommands(raw.Setup); err != nil {
			return nil, fmt.Errorf("defaults.setup: %w", err)
		}
		out.Setup = append([]string(nil), raw.Setup...)
	}
	for _, svcName := range raw.Services {
		svcName = strings.TrimSpace(svcName)
		if _, ok := services[svcName]; !ok {
			return nil, fmt.Errorf("defaults.services: unknown service %q (declare it under top-level services)", svcName)
		}
		out.Services = appendUnique(out.Services, svcName)
	}
	if len(raw.Cache) > 0 {
		caches, err := parseBashCaches(raw.Cache)
		if err != nil {
			return nil, fmt.Errorf("defaults.%w", err)
		}
		out.Cache = caches
	}
	if len(raw.Env) > 0 {
		env := make(map[string]string, len(raw.Env))
		for k, v := range raw.Env {
			if !envNamePattern.MatchString(k) {
				return nil, fmt.Errorf("defaults.env key %q is not a valid environment variable name", k)
			}
			if strings.HasPrefix(k, "GITSLICE_") || strings.HasPrefix(k, "INPUT_") {
				return nil, fmt.Errorf("defaults.env key %q is reserved", k)
			}
			if strings.ContainsRune(v, '\x00') {
				return nil, fmt.Errorf("defaults.env %q contains NUL", k)
			}
			env[k] = v
		}
		out.Env = env
	}
	if mem := strings.TrimSpace(raw.Memory); mem != "" {
		if _, err := checks.ParseMemoryBytes(mem); err != nil {
			return nil, fmt.Errorf("defaults.memory: %w", err)
		}
		out.Memory = mem
	}
	if cpus := strings.TrimSpace(raw.CPUs); cpus != "" {
		if _, err := checks.ParseCPUs(cpus); err != nil {
			return nil, fmt.Errorf("defaults.cpus: %w", err)
		}
		out.CPUs = cpus
	}
	if strings.TrimSpace(raw.Timeout) != "" {
		d, err := parseDuration(raw.Timeout)
		if err != nil {
			return nil, fmt.Errorf("defaults.timeout: %w", err)
		}
		if d <= 0 || d > MaxTimeout {
			return nil, fmt.Errorf("defaults.timeout must be between 1s and 7d")
		}
		out.Timeout = d
	}
	return out, nil
}

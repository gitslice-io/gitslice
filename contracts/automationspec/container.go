package automationspec

import (
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/checks"
)

// Defaults defines optional file-level defaults inherited by automations in
// .gitslice/automations.yaml unless overridden on an individual automation.
type Defaults struct {
	RunsOn           []string          `json:"runs_on,omitempty"`
	Checkout         string            `json:"checkout,omitempty"`
	Exclude          []string          `json:"exclude,omitempty"`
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
	LocalCI          string            `json:"local_ci,omitempty"`
}

type rawDefaults struct {
	RunsOn   rawRunsOn          `yaml:"runs_on"`
	Checkout string             `yaml:"checkout"`
	Exclude  []string           `yaml:"exclude"`
	Image    string             `yaml:"image"`
	Build    *checks.RawBuild   `yaml:"build"`
	Setup    []string           `yaml:"setup"`
	Services []string           `yaml:"services"`
	Cache    []rawBashCacheSpec `yaml:"cache"`
	Env      map[string]string  `yaml:"env"`
	Memory   string             `yaml:"memory"`
	CPUs     string             `yaml:"cpus"`
	Network  *bool              `yaml:"network"`
	Timeout  string             `yaml:"timeout"`
	Required *bool              `yaml:"required"`
	LocalCI  string             `yaml:"local_ci"`
}

func parseLocalCIPolicy(raw string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(raw)); v {
	case "", LocalCIReview, LocalCITrusted, LocalCIOff:
		return v, nil
	default:
		return "", fmt.Errorf("local_ci %q (use review, trusted or off)", raw)
	}
}

// EffectiveLocalCI returns the resolved local_ci policy for an automation
// ("review" by default when unset).
func (a Automation) EffectiveLocalCI() string {
	switch strings.ToLower(strings.TrimSpace(a.LocalCI)) {
	case LocalCITrusted:
		return LocalCITrusted
	case LocalCIOff:
		return LocalCIOff
	default:
		return LocalCIReview
	}
}

// ApplyFolderDockerfileDefault wires .gitslice/Dockerfile as the default
// container build Dockerfile for an action.bash automation when the folder
// contains .gitslice/Dockerfile and the automation does not declare an
// explicit image, build.dockerfile, or runs_on target. Standalone workflow
// files (.gitslice/workflows/*.yaml) are self-contained and never inherit the
// neighboring .gitslice/Dockerfile implicitly.
func ApplyFolderDockerfileDefault(a *Automation, hasFolderDockerfile bool) {
	if a == nil || !hasFolderDockerfile || a.SourceOrigin == SourceOriginWorkflowFile || a.Action.Kind != ActionBash || a.Action.Bash == nil {
		return
	}
	bash := a.Action.Bash
	if bash.HasRunsOn() || strings.TrimSpace(bash.Image) != "" {
		return
	}
	if bash.Build == nil {
		bash.Build = &checks.Build{
			Context:    ".",
			Dockerfile: DockerfileName,
		}
		return
	}
	if strings.TrimSpace(bash.Build.Dockerfile) == "" {
		bash.Build.Dockerfile = DockerfileName
	}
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
	if out.Checkout == BashCheckoutNone && len(raw.Exclude) > 0 {
		return nil, fmt.Errorf("defaults.exclude cannot be used with checkout: none")
	}
	if len(raw.Exclude) > 0 {
		excl, err := parseCheckoutPaths("defaults.exclude", raw.Exclude)
		if err != nil {
			return nil, err
		}
		out.Exclude = excl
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
		b, err := checks.ParseBuild("defaults", raw.Build)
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
	if localCI, err := parseLocalCIPolicy(raw.LocalCI); err != nil {
		return nil, fmt.Errorf("defaults.%w", err)
	} else {
		out.LocalCI = localCI
	}
	return out, nil
}

func mergeServicesMap(base, overlay map[string]checks.Service) map[string]checks.Service {
	if len(base) == 0 && len(overlay) == 0 {
		return nil
	}
	out := make(map[string]checks.Service, len(base)+len(overlay))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overlay {
		out[k] = v
	}
	return out
}

func mergeDefaults(base, overlay *Defaults) *Defaults {
	if base == nil {
		return overlay
	}
	if overlay == nil {
		return base
	}
	out := *base
	if len(base.RunsOn) > 0 {
		out.RunsOn = append([]string(nil), base.RunsOn...)
	}
	if len(base.Exclude) > 0 {
		out.Exclude = append([]string(nil), base.Exclude...)
	}
	if len(base.Setup) > 0 {
		out.Setup = append([]string(nil), base.Setup...)
	}
	if len(base.Services) > 0 {
		out.Services = append([]string(nil), base.Services...)
	}
	if len(base.Cache) > 0 {
		out.Cache = append([]BashCacheSpec(nil), base.Cache...)
	}
	if len(base.Env) > 0 || len(overlay.Env) > 0 {
		out.Env = make(map[string]string, len(base.Env)+len(overlay.Env))
		for k, v := range base.Env {
			out.Env[k] = v
		}
		for k, v := range overlay.Env {
			out.Env[k] = v
		}
	}
	if len(overlay.RunsOn) > 0 {
		out.RunsOn = append([]string(nil), overlay.RunsOn...)
	}
	if overlay.Checkout != "" {
		out.Checkout = overlay.Checkout
	}
	if len(overlay.Exclude) > 0 {
		out.Exclude = append([]string(nil), overlay.Exclude...)
	}
	if overlay.Image != "" {
		out.Image = overlay.Image
		out.Build = nil
	}
	if overlay.Build != nil {
		out.Build = overlay.Build
		out.Image = ""
	}
	if len(overlay.Setup) > 0 {
		out.Setup = append([]string(nil), overlay.Setup...)
	}
	if len(overlay.Services) > 0 {
		out.Services = append([]string(nil), overlay.Services...)
	}
	if len(overlay.Cache) > 0 {
		out.Cache = append([]BashCacheSpec(nil), overlay.Cache...)
	}
	if overlay.Memory != "" {
		out.Memory = overlay.Memory
	}
	if overlay.CPUs != "" {
		out.CPUs = overlay.CPUs
	}
	if overlay.ContainerNetwork != nil {
		out.ContainerNetwork = overlay.ContainerNetwork
	}
	if overlay.Timeout > 0 {
		out.Timeout = overlay.Timeout
	}
	if overlay.Required != nil {
		out.Required = overlay.Required
	}
	if overlay.LocalCI != "" {
		out.LocalCI = overlay.LocalCI
	}
	return &out
}

// BashToCheckSpec converts an action.bash automation into a checks.CheckSpec
// for execution by checkexec, agentd, or local `gs ci`.
//
// folder is the canonical defining folder (e.g. "/gitslice" or "/gitslice/web").
// When workspaceIncludesAccount is true (as in local `gs ci` workspaces), paths
// are rooted under "/<account>/..."; when false (as in agentd materialized trees
// via CheckTreeRepoClient and runner archive roots), paths are account-relative
// ("/" for the account root, "/web" for "/<account>/web").
func BashToCheckSpec(account, folder, checkName, runCmd string, timeout time.Duration, bash *BashAction, extraEnv map[string]string, workspaceIncludesAccount bool) checks.CheckSpec {
	account = strings.Trim(strings.TrimSpace(account), "/")
	folder = path.Clean("/" + strings.TrimPrefix(strings.TrimSpace(folder), "/"))
	folderRel := strings.TrimPrefix(folder, "/")
	if !workspaceIncludesAccount && account != "" {
		if folder == "/"+account {
			folderRel = ""
		} else {
			folderRel = strings.TrimPrefix(strings.TrimPrefix(folder, "/"+account), "/")
		}
	}
	logicalFolder := "/"
	if folderRel != "" {
		logicalFolder = "/" + folderRel
	}

	workDir := logicalFolder
	if bash != nil {
		if wd := strings.TrimSpace(bash.WorkingDir); wd != "" && wd != "." {
			if strings.HasPrefix(wd, "/") {
				if workspaceIncludesAccount && account != "" {
					workDir = path.Clean("/" + account + wd)
				} else {
					workDir = path.Clean(wd)
				}
			} else {
				workDir = path.Clean(path.Join(logicalFolder, wd))
			}
		}
	}

	var buildSpec *checks.ImageBuild
	if bash != nil && bash.Build != nil {
		ctxDir := logicalFolder
		if bash.Build.Context != "" && bash.Build.Context != "." {
			if strings.HasPrefix(bash.Build.Context, "/") {
				if workspaceIncludesAccount && account != "" {
					ctxDir = "/" + path.Join(account, strings.TrimPrefix(bash.Build.Context, "/"))
				} else {
					ctxDir = path.Clean(bash.Build.Context)
				}
			} else {
				ctxDir = path.Clean(path.Join(logicalFolder, bash.Build.Context))
			}
		}
		buildSpec = &checks.ImageBuild{
			ContextDir: path.Clean(ctxDir),
			Dockerfile: bash.Build.Dockerfile,
			Inputs:     append([]string(nil), bash.Build.Inputs...),
			Timeout:    bash.Build.Timeout,
		}
	}

	var serviceSpecs []checks.ServiceSpec
	if bash != nil && len(bash.ServiceSpecs) > 0 {
		names := make([]string, 0, len(bash.ServiceSpecs))
		for name := range bash.ServiceSpecs {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, svcName := range names {
			svc := bash.ServiceSpecs[svcName]
			serviceSpecs = append(serviceSpecs, checks.ServiceSpec{
				Name:         svcName,
				Image:        svc.Image,
				Env:          svc.Env,
				Ready:        svc.Ready,
				ReadyTimeout: svc.ReadyTimeout,
				Memory:       svc.Memory,
			})
		}
	}

	var cachePaths []string
	if bash != nil {
		workspaceBase := "/workspace"
		if wd := strings.TrimPrefix(path.Clean(workDir), "/"); wd != "" && wd != "." {
			workspaceBase = path.Join("/workspace", wd)
		}
		for _, c := range bash.Cache {
			for _, p := range c.Paths {
				trimmed := strings.TrimSpace(p)
				if trimmed == "" {
					continue
				}
				if strings.HasPrefix(trimmed, "/") {
					cachePaths = appendUnique(cachePaths, path.Clean(trimmed))
					continue
				}
				rel := path.Clean(strings.ReplaceAll(trimmed, "\\", "/"))
				if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
					continue
				}
				resolved := path.Join(workspaceBase, rel)
				cachePaths = appendUnique(cachePaths, resolved)
			}
		}
	}

	var env map[string]string
	if (bash != nil && len(bash.Env) > 0) || len(extraEnv) > 0 {
		env = make(map[string]string)
		if bash != nil {
			for k, v := range bash.Env {
				env[k] = v
			}
		}
		for k, v := range extraEnv {
			env[k] = v
		}
	}

	spec := checks.CheckSpec{
		Name:       checkName,
		Run:        runCmd,
		WorkingDir: workDir,
		Env:        env,
		Cache:      cachePaths,
		Timeout:    timeout,
		Scope:      account,
	}
	if bash != nil {
		spec.Image = bash.Image
		spec.Build = buildSpec
		spec.Setup = append([]string(nil), bash.Setup...)
		spec.Services = serviceSpecs
		spec.Network = bash.ContainerNetwork
		spec.Memory = bash.Memory
		spec.CPUs = bash.CPUs
		materialize := []string{logicalFolder}
		if buildSpec != nil && buildSpec.ContextDir != "" {
			materialize = appendUnique(materialize, buildSpec.ContextDir)
		}
		for _, inc := range bash.Include {
			inc = strings.TrimSpace(inc)
			if inc == "" {
				continue
			}
			if strings.HasPrefix(inc, "/") {
				if workspaceIncludesAccount && account != "" {
					materialize = appendUnique(materialize, path.Clean("/"+account+inc))
				} else {
					materialize = appendUnique(materialize, path.Clean(inc))
				}
			} else {
				materialize = appendUnique(materialize, path.Clean(path.Join(logicalFolder, inc)))
			}
		}
		spec.MaterializePaths = materialize
	}
	return spec
}

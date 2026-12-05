package checks

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// CheckProblem describes a single check entry in a checks.yaml file that
// failed to decode or validate while sibling checks may remain usable.
type CheckProblem struct {
	Name    string
	Message string
}

// File is one parsed .gitslice/checks.yaml.
type File struct {
	Version  int
	Defaults Defaults
	Checks   map[string]Check // keyed by local name
	// Services are the containers a check may start beside itself, keyed by
	// the host name the check reaches each one at.
	Services map[string]Service
	// Problems holds per-check decode or validation errors populated by
	// ParsePartial. Parse only returns a File when Problems is empty.
	Problems []CheckProblem
}

func (f *File) problemFor(localName string) (CheckProblem, bool) {
	if f == nil {
		return CheckProblem{}, false
	}
	for _, p := range f.Problems {
		if p.Name == localName {
			return p, true
		}
	}
	return CheckProblem{}, false
}

// Build is an image the daemon builds from a Dockerfile in the tree, and
// reuses for as long as the Dockerfile and its inputs are unchanged.
type Build struct {
	Context    string        // folder-relative or "/"-absolute; default the checks.yaml folder
	Dockerfile string        // relative to Context
	Inputs     []string      // files and folders the build reads, relative to Context
	Timeout    time.Duration // optional
}

// Service is a container started for each run of a check that names it, on a
// network private to that run.
type Service struct {
	Image        string
	Env          map[string]string
	Ready        string        // command run inside the service until it passes
	ReadyTimeout time.Duration // optional
	Memory       string
}

type Defaults struct {
	Image   string
	Build   *Build
	Setup   []string
	Cache   []string      // absolute container paths; check-level cache replaces defaults
	Timeout time.Duration // parsed from a Go duration string, optional
	Env     map[string]string
	Network bool
	Memory  string
	CPUs    string
	// StartedBy is StartedByPatchset or StartedByTrigger.
	StartedBy string
	// Required makes checks in this file gate submit by default when matched.
	Required bool
}

// Who starts a check (design/34_triggers.md): every new patchset, or only an
// automation whose check action names it.
const (
	StartedByPatchset   = "patchset"
	StartedByAutomation = "automation"
	// StartedByTrigger is accepted for existing checks.yaml files during
	// rollout and normalized to StartedByAutomation.
	StartedByTrigger = "trigger"
)

type Check struct {
	Description string
	Run         string            // required
	Image       string            // optional; overrides Defaults.Image
	Build       *Build            // optional; image built from the tree, instead of Image
	Setup       []string          // optional image preparation commands
	Services    []string          // optional; names in File.Services
	Cache       []string          // optional absolute container paths; replaces Defaults.Cache
	Paths       []string          // optional trigger globs
	Include     []string          // optional extra materialize prefixes
	WorkingDir  string            // optional, default "."
	Env         map[string]string // merged over Defaults.Env
	Network     bool
	Memory      string
	CPUs        string
	Timeout     time.Duration // optional, overrides Defaults.Timeout
	StartedBy   string        // StartedByPatchset (default) or StartedByTrigger
	Required    bool          // when true (on target head), passing result is required to submit
}

type rawFile struct {
	Version  *int                  `yaml:"version"`
	Defaults rawDefaults           `yaml:"defaults"`
	Checks   map[string]yaml.Node  `yaml:"checks"`
	Services map[string]rawService `yaml:"services"`
}

// RawBuild is the YAML decoding shape for a container image build spec.
type RawBuild struct {
	Context    string   `yaml:"context"`
	Dockerfile string   `yaml:"dockerfile"`
	Inputs     []string `yaml:"inputs"`
	Timeout    string   `yaml:"timeout"`
}

// RawService is the YAML decoding shape for a top-level sidecar service spec.
type RawService struct {
	Image        string            `yaml:"image"`
	Env          map[string]string `yaml:"env"`
	Ready        string            `yaml:"ready"`
	ReadyTimeout string            `yaml:"ready_timeout"`
	Memory       string            `yaml:"memory"`
}

type rawBuild = RawBuild
type rawService = RawService

type rawDefaults struct {
	Image     string            `yaml:"image"`
	Build     *rawBuild         `yaml:"build"`
	Setup     []string          `yaml:"setup"`
	Cache     []string          `yaml:"cache"`
	Timeout   string            `yaml:"timeout"`
	Env       map[string]string `yaml:"env"`
	Network   bool              `yaml:"network"`
	Memory    string            `yaml:"memory"`
	CPUs      string            `yaml:"cpus"`
	StartedBy string            `yaml:"started_by"`
	Required  bool              `yaml:"required"`
}

type rawCheck struct {
	Description string            `yaml:"description"`
	Run         string            `yaml:"run"`
	Image       string            `yaml:"image"`
	Build       *rawBuild         `yaml:"build"`
	Setup       []string          `yaml:"setup"`
	Services    []string          `yaml:"services"`
	Cache       []string          `yaml:"cache"`
	Paths       []string          `yaml:"paths"`
	Include     []string          `yaml:"include"`
	WorkingDir  string            `yaml:"working_dir"`
	Env         map[string]string `yaml:"env"`
	Network     *bool             `yaml:"network"`
	Memory      string            `yaml:"memory"`
	CPUs        string            `yaml:"cpus"`
	Timeout     string            `yaml:"timeout"`
	StartedBy   string            `yaml:"started_by"`
	Required    *bool             `yaml:"required"`
}

type parseError struct {
	message    string
	checkNames []string
}

func (e *parseError) Error() string {
	return e.message
}

var localNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// serviceNamePattern keeps service names valid host names, since a check
// reaches each service by its name.
var serviceNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// DefaultBuildTimeout bounds an image build that does not declare a timeout.
const DefaultBuildTimeout = 30 * time.Minute

const (
	maxYAMLAliasDepth = 32
	maxYAMLAliasNodes = 10000
)

func cloneYAMLNodeWithoutAliases(n *yaml.Node, depth int, count *int) (*yaml.Node, error) {
	if n == nil {
		return nil, nil
	}
	if depth > maxYAMLAliasDepth {
		return nil, fmt.Errorf("yaml alias nesting exceeds %d levels", maxYAMLAliasDepth)
	}
	*count++
	if *count > maxYAMLAliasNodes {
		return nil, fmt.Errorf("yaml node count exceeds %d", maxYAMLAliasNodes)
	}
	if n.Kind == yaml.AliasNode {
		if n.Alias == nil {
			return nil, fmt.Errorf("unresolved yaml alias %q", n.Value)
		}
		return cloneYAMLNodeWithoutAliases(n.Alias, depth+1, count)
	}
	cp := *n
	cp.Anchor = ""
	cp.HeadComment = ""
	cp.LineComment = ""
	cp.FootComment = ""
	if len(n.Content) > 0 {
		cp.Content = make([]*yaml.Node, len(n.Content))
		for i, child := range n.Content {
			resolved, err := cloneYAMLNodeWithoutAliases(child, depth+1, count)
			if err != nil {
				return nil, err
			}
			cp.Content[i] = resolved
		}
	}
	return &cp, nil
}

// decodeNodeStrict decodes one yaml.Node into dst with KnownFields(true)
// enforced at every nesting depth (yaml.Node.Decode does not enforce
// KnownFields).
func decodeNodeStrict(node *yaml.Node, dst any) error {
	if node == nil || node.Kind == 0 {
		return nil
	}
	nodes := 0
	resolved, err := cloneYAMLNodeWithoutAliases(node, 0, &nodes)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	if err := enc.Encode(resolved); err != nil {
		_ = enc.Close()
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(buf.Bytes()))
	dec.KnownFields(true)
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	return nil
}

// ParsePartial parses one .gitslice/checks.yaml file while isolating per-check
// decode and validation failures. File-level structural errors (invalid YAML
// syntax, missing/unsupported version, missing checks map, invalid defaults or
// services, unknown top-level keys) return a top-level error. Valid checks are
// returned in File.Checks alongside any per-check problems (also stored on
// File.Problems).
func ParsePartial(data []byte) (*File, []CheckProblem, error) {
	var raw rawFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		return nil, nil, &parseError{message: fmt.Sprintf("parse checks yaml: %v", err)}
	}

	names := sortedRawCheckNames(raw.Checks)
	if raw.Version == nil {
		return nil, nil, &parseError{message: "version is required", checkNames: names}
	}
	if *raw.Version != 1 {
		return nil, nil, &parseError{message: fmt.Sprintf("unsupported version %d", *raw.Version), checkNames: names}
	}
	if raw.Checks == nil {
		return nil, nil, &parseError{message: "checks is required"}
	}

	defaults, err := parseDefaults(raw.Defaults)
	if err != nil {
		return nil, nil, &parseError{message: err.Error(), checkNames: names}
	}

	services, err := parseServices(raw.Services)
	if err != nil {
		return nil, nil, &parseError{message: err.Error(), checkNames: names}
	}

	out := &File{
		Version:  *raw.Version,
		Defaults: defaults,
		Checks:   make(map[string]Check, len(raw.Checks)),
		Services: services,
	}
	var problems []CheckProblem
	for _, name := range names {
		if !localNamePattern.MatchString(name) {
			problems = append(problems, CheckProblem{
				Name:    name,
				Message: fmt.Sprintf("check %q has invalid local name", name),
			})
			continue
		}
		node := raw.Checks[name]
		var rawChk rawCheck
		if err := decodeNodeStrict(&node, &rawChk); err != nil {
			problems = append(problems, CheckProblem{
				Name:    name,
				Message: fmt.Sprintf("check %q: %v", name, err),
			})
			continue
		}
		check, err := parseCheck(name, rawChk, defaults, services)
		if err != nil {
			problems = append(problems, CheckProblem{
				Name:    name,
				Message: err.Error(),
			})
			continue
		}
		out.Checks[name] = check
	}
	out.Problems = problems
	return out, problems, nil
}

// Parse parses and validates one .gitslice/checks.yaml file strictly, returning
// an error if any file-level or per-check problem is present.
func Parse(data []byte) (*File, error) {
	out, problems, err := ParsePartial(data)
	if err != nil {
		return nil, err
	}
	if len(problems) > 0 {
		return nil, &parseError{
			message:    problems[0].Message,
			checkNames: []string{problems[0].Name},
		}
	}
	return out, nil
}

func parseDefaults(raw rawDefaults) (Defaults, error) {
	timeout, err := parseOptionalDuration("defaults.timeout", raw.Timeout)
	if err != nil {
		return Defaults{}, err
	}
	if err := validateCacheList("defaults", raw.Cache); err != nil {
		return Defaults{}, err
	}
	if raw.Image != "" && raw.Build != nil {
		return Defaults{}, fmt.Errorf("defaults: set image or build, not both")
	}
	if raw.Image != "" {
		if err := ValidateImageRef(raw.Image); err != nil {
			return Defaults{}, fmt.Errorf("defaults image: %w", err)
		}
	}
	if err := ValidateSetupCommands(raw.Setup); err != nil {
		return Defaults{}, fmt.Errorf("defaults %w", err)
	}
	if err := ValidateEnvMap(raw.Env); err != nil {
		return Defaults{}, fmt.Errorf("defaults env: %w", err)
	}
	if raw.Memory != "" {
		if _, err := ParseMemoryBytes(raw.Memory); err != nil {
			return Defaults{}, fmt.Errorf("defaults memory: %w", err)
		}
	}
	if raw.CPUs != "" {
		if _, err := ParseCPUs(raw.CPUs); err != nil {
			return Defaults{}, fmt.Errorf("defaults cpus: %w", err)
		}
	}
	build, err := parseBuild("defaults", raw.Build)
	if err != nil {
		return Defaults{}, err
	}
	startedBy, err := parseStartedBy("defaults", raw.StartedBy, StartedByPatchset)
	if err != nil {
		return Defaults{}, err
	}
	return Defaults{
		StartedBy: startedBy,
		Required:  raw.Required,
		Image:     raw.Image,
		Build:     build,
		Setup:     copyStringSlice(raw.Setup),
		Cache:     normalizeCacheValues(raw.Cache),
		Timeout:   timeout,
		Env:       copyEnv(raw.Env),
		Network:   raw.Network,
		Memory:    raw.Memory,
		CPUs:      raw.CPUs,
	}, nil
}

func parseCheck(name string, raw rawCheck, defaults Defaults, services map[string]Service) (Check, error) {
	if strings.TrimSpace(raw.Run) == "" {
		return Check{}, fmt.Errorf("check %q run is required", name)
	}
	if strings.ContainsRune(raw.Run, '\x00') {
		return Check{}, fmt.Errorf("check %q run must not contain NUL", name)
	}
	if err := validatePathList(name, "paths", raw.Paths, true); err != nil {
		return Check{}, err
	}
	if err := validatePathList(name, "include", raw.Include, false); err != nil {
		return Check{}, err
	}
	if err := validateCacheList(fmt.Sprintf("check %q", name), raw.Cache); err != nil {
		return Check{}, err
	}

	workingDir := raw.WorkingDir
	if workingDir == "" {
		workingDir = "."
	}
	if err := validatePathValue(name, "working_dir", workingDir, false); err != nil {
		return Check{}, err
	}

	timeout := defaults.Timeout
	if raw.Timeout != "" {
		parsed, err := parseOptionalDuration(fmt.Sprintf("check %q timeout", name), raw.Timeout)
		if err != nil {
			return Check{}, err
		}
		timeout = parsed
	}

	// A check's own image or build replaces whichever of the two the
	// defaults set.
	if raw.Image != "" && raw.Build != nil {
		return Check{}, fmt.Errorf("check %q: set image or build, not both", name)
	}
	image, build := defaults.Image, defaults.Build
	if raw.Image != "" {
		if err := ValidateImageRef(raw.Image); err != nil {
			return Check{}, fmt.Errorf("check %q image: %w", name, err)
		}
		image, build = raw.Image, nil
	}
	if raw.Build != nil {
		parsed, err := parseBuild(fmt.Sprintf("check %q", name), raw.Build)
		if err != nil {
			return Check{}, err
		}
		image, build = "", parsed
	}

	for _, service := range raw.Services {
		if _, ok := services[service]; !ok {
			return Check{}, fmt.Errorf("check %q names service %q, which this file does not define", name, service)
		}
	}
	if len(raw.Services) > 0 && image == "" && build == nil {
		return Check{}, fmt.Errorf("check %q: services need a containerized check; set image or build", name)
	}

	setup := defaults.Setup
	if raw.Setup != nil {
		if err := ValidateSetupCommands(raw.Setup); err != nil {
			return Check{}, fmt.Errorf("check %q %w", name, err)
		}
		setup = raw.Setup
	}

	cache := defaults.Cache
	if raw.Cache != nil {
		cache = raw.Cache
	}

	network := defaults.Network
	if raw.Network != nil {
		network = *raw.Network
	}

	required := defaults.Required
	if raw.Required != nil {
		required = *raw.Required
	}

	memory := defaults.Memory
	if raw.Memory != "" {
		if _, err := ParseMemoryBytes(raw.Memory); err != nil {
			return Check{}, fmt.Errorf("check %q memory: %w", name, err)
		}
		memory = raw.Memory
	}

	cpus := defaults.CPUs
	if raw.CPUs != "" {
		if _, err := ParseCPUs(raw.CPUs); err != nil {
			return Check{}, fmt.Errorf("check %q cpus: %w", name, err)
		}
		cpus = raw.CPUs
	}

	if err := ValidateEnvMap(raw.Env); err != nil {
		return Check{}, fmt.Errorf("check %q env: %w", name, err)
	}

	startedBy, err := parseStartedBy(fmt.Sprintf("check %q", name), raw.StartedBy, defaults.StartedBy)
	if err != nil {
		return Check{}, err
	}

	env := copyEnv(defaults.Env)
	for key, value := range raw.Env {
		if env == nil {
			env = map[string]string{}
		}
		env[key] = value
	}

	return Check{
		Description: raw.Description,
		Run:         raw.Run,
		Image:       image,
		Build:       build,
		Setup:       copyStringSlice(setup),
		Services:    copyStringSlice(raw.Services),
		Cache:       normalizeCacheValues(cache),
		Paths:       normalizePathValues(raw.Paths),
		Include:     normalizePathValues(raw.Include),
		WorkingDir:  normalizePathValue(workingDir),
		Env:         env,
		Network:     network,
		Memory:      memory,
		CPUs:        cpus,
		Timeout:     timeout,
		StartedBy:   startedBy,
		Required:    required,
	}, nil
}

func parseStartedBy(owner, value, fallback string) (string, error) {
	switch value {
	case "":
		if fallback == "" {
			return StartedByPatchset, nil
		}
		return fallback, nil
	case StartedByPatchset:
		return StartedByPatchset, nil
	case StartedByAutomation, StartedByTrigger:
		return StartedByAutomation, nil
	}
	return "", fmt.Errorf("%s started_by %q (use patchset or automation)", owner, value)
}

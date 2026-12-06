package checks

import (
	"regexp"
	"time"
)

// DefaultBuildTimeout bounds an image build that does not declare a timeout.
const DefaultBuildTimeout = 30 * time.Minute

// serviceNamePattern keeps service names valid DNS host names, since containers
// reach sidecar services by name on the per-run private network.
var serviceNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Build is a container image built from a Dockerfile in the tree and cached for
// as long as the Dockerfile and its declared inputs remain unchanged.
type Build struct {
	Context    string        // folder-relative or "/"-absolute; default the defining folder
	Dockerfile string        // relative to Context
	Inputs     []string      // files and folders the build reads, relative to Context
	Timeout    time.Duration // optional
}

// Service is a sidecar container started alongside a containerized run on a
// network private to that run.
type Service struct {
	Image        string
	Env          map[string]string
	Ready        string        // command run inside the service until it passes
	ReadyTimeout time.Duration // optional
	Memory       string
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

// CheckSpec is a fully-resolved, runnable check/automation execution spec.
type CheckSpec struct {
	Name             string // qualified id, "<dir>/<name>"; root dir => "<name>"
	Run              string
	Image            string
	Build            *ImageBuild // set instead of Image when the image is built from the tree
	Setup            []string
	Services         []ServiceSpec
	Cache            []string
	WorkingDir       string // logical path
	MaterializePaths []string
	Env              map[string]string
	Network          bool
	Memory           string
	CPUs             string
	Timeout          time.Duration
	OutOfSlice       bool
	Required         bool
	// Scope isolates caches and built images by slice.
	Scope string
	// CapturePaths lists account-relative logical paths whose post-execution
	// contents should be captured and returned to the server on pass
	// (populated for merge: regenerate check runs).
	CapturePaths []string
}

// ImageBuild is a Build resolved against the tree: ContextDir is a logical
// repo path ("/" for the root), Dockerfile and Inputs are relative to it.
type ImageBuild struct {
	ContextDir string
	Dockerfile string
	Inputs     []string
	Timeout    time.Duration
}

// ServiceSpec is a sidecar service container resolved for execution.
type ServiceSpec struct {
	Name         string
	Image        string
	Env          map[string]string
	Ready        string
	ReadyTimeout time.Duration
	Memory       string
}

// SkippedCheck records a check or automation skipped with a human-readable reason.
type SkippedCheck struct{ Name, Reason string }

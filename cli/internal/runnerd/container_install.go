package runnerd

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"gitslice.io/gitslice/cli/internal/checkexec"
)

const (
	podmanInstallDocsURL = "https://podman.io/docs/installation"
	dockerInstallDocsURL = "https://docs.docker.com/engine/install/"
)

// ContainerInstallProbes keeps container runtime detection, package-manager
// lookup, and interactive installation behind a narrow seam for unit tests.
type ContainerInstallProbes struct {
	OSName                   string
	UID                      func() int
	LookPath                 func(string) (string, error)
	DetectRuntime            func(context.Context) checkexec.RuntimeInfo
	MissingCgroupControllers func(checkexec.RuntimeInfo) []string
	RunInteractive           func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, name string, args ...string) error
	Interactive              func() bool
}

func DefaultContainerInstallProbes() ContainerInstallProbes {
	return ContainerInstallProbes{
		OSName:                   runtime.GOOS,
		UID:                      os.Getuid,
		LookPath:                 exec.LookPath,
		DetectRuntime:            checkexec.DetectRuntime,
		MissingCgroupControllers: checkexec.MissingRootlessCgroupControllers,
		RunInteractive: func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, name string, args ...string) error {
			cmd := exec.CommandContext(ctx, name, args...)
			cmd.Stdin = stdin
			cmd.Stdout = stdout
			cmd.Stderr = stderr
			return cmd.Run()
		},
	}
}

func MergeContainerInstallProbes(override *ContainerInstallProbes) ContainerInstallProbes {
	p := DefaultContainerInstallProbes()
	if override == nil {
		return p
	}
	if override.OSName != "" {
		p.OSName = override.OSName
	}
	if override.UID != nil {
		p.UID = override.UID
	}
	if override.LookPath != nil {
		p.LookPath = override.LookPath
	}
	if override.DetectRuntime != nil {
		p.DetectRuntime = override.DetectRuntime
		p.MissingCgroupControllers = nil
	}
	if override.MissingCgroupControllers != nil {
		p.MissingCgroupControllers = override.MissingCgroupControllers
	}
	if override.RunInteractive != nil {
		p.RunInteractive = override.RunInteractive
	}
	if override.Interactive != nil {
		p.Interactive = override.Interactive
	}
	return p
}

// ContainerInstallStep is one command executed while installing a container runtime.
type ContainerInstallStep struct {
	Name string
	Args []string
}

func (s ContainerInstallStep) String() string {
	if len(s.Args) == 0 {
		return s.Name
	}
	return s.Name + " " + strings.Join(s.Args, " ")
}

// ContainerInstallPlan describes how to install a container runtime on this machine.
type ContainerInstallPlan struct {
	Runtime string
	Steps   []ContainerInstallStep
	Display string
	DocsURL string
}

// CanRun reports whether the plan has executable install commands.
func (p ContainerInstallPlan) CanRun() bool {
	return len(p.Steps) > 0
}

// MissingContainerRuntime reports whether the requested container runtime (or
// both docker and podman when preferredRuntime is empty/"auto") is absent from
// PATH and unusable. A runtime whose binary is already installed (e.g. daemon
// stopped) returns missing=false so the CLI does not offer to reinstall it.
func MissingContainerRuntime(ctx context.Context, p ContainerInstallProbes, preferredRuntime string) (bool, checkexec.RuntimeInfo) {
	info := p.DetectRuntime(ctx)
	if info.OK() {
		return false, info
	}
	pref, err := checkexec.ValidateRuntimePreference(preferredRuntime)
	if err != nil {
		return false, info
	}
	if pref != "" {
		if _, lookErr := p.LookPath(pref); lookErr == nil {
			return false, info
		}
		return true, info
	}
	for _, candidate := range []string{"docker", "podman", checkexec.AppleContainerRuntimeName} {
		if _, lookErr := p.LookPath(candidate); lookErr == nil {
			return false, info
		}
	}
	return true, info
}

const appleContainerInstallDocsURL = "https://github.com/apple/container"

// PlanContainerInstall builds a platform-appropriate install plan for podman
// (default when preferredRuntime is empty/"auto"), docker, or Apple container.
func PlanContainerInstall(p ContainerInstallProbes, preferredRuntime string) ContainerInstallPlan {
	target := "podman"
	if pref, err := checkexec.ValidateRuntimePreference(preferredRuntime); err == nil && pref != "" {
		target = pref
	}
	docsURL := podmanInstallDocsURL
	switch target {
	case "docker":
		docsURL = dockerInstallDocsURL
	case checkexec.AppleContainerRuntimeName:
		docsURL = appleContainerInstallDocsURL
	}
	plan := ContainerInstallPlan{
		Runtime: target,
		DocsURL: docsURL,
	}

	switch p.OSName {
	case "linux":
		if target == checkexec.AppleContainerRuntimeName {
			return plan
		}
		steps := planLinuxContainerInstall(p, target)
		if len(steps) > 0 {
			plan.Steps = steps
			plan.Display = formatInstallSteps(steps)
		}
	case "darwin":
		if _, err := p.LookPath("brew"); err == nil {
			switch target {
			case "docker":
				plan.Steps = []ContainerInstallStep{
					{Name: "brew", Args: []string{"install", "--cask", "docker"}},
				}
			case checkexec.AppleContainerRuntimeName:
				plan.Steps = []ContainerInstallStep{
					{Name: "brew", Args: []string{"install", "--cask", "container"}},
					{Name: "container", Args: []string{"system", "kernel", "set", "--recommended"}},
					{Name: "container", Args: []string{"system", "start"}},
				}
			default:
				plan.Steps = []ContainerInstallStep{
					{Name: "brew", Args: []string{"install", "podman"}},
					{Name: "podman", Args: []string{"machine", "init"}},
					{Name: "podman", Args: []string{"machine", "start"}},
				}
			}
			plan.Display = formatInstallSteps(plan.Steps)
		}
	}
	return plan
}

func planLinuxContainerInstall(p ContainerInstallProbes, target string) []ContainerInstallStep {
	needSudo := p.UID() != 0
	if needSudo {
		if _, err := p.LookPath("sudo"); err != nil {
			return nil
		}
	}
	step := func(name string, args ...string) ContainerInstallStep {
		if needSudo {
			return ContainerInstallStep{Name: "sudo", Args: append([]string{name}, args...)}
		}
		return ContainerInstallStep{Name: name, Args: args}
	}

	pkg := "podman"
	aptPkg := "podman"
	if target == "docker" {
		pkg = "docker"
		aptPkg = "docker.io"
	}

	switch {
	case hasBinary(p, "apt-get"):
		return []ContainerInstallStep{
			step("apt-get", "update"),
			step("apt-get", "install", "-y", aptPkg),
		}
	case hasBinary(p, "dnf"):
		return []ContainerInstallStep{
			step("dnf", "install", "-y", pkg),
		}
	case hasBinary(p, "pacman"):
		return []ContainerInstallStep{
			step("pacman", "-Sy", "--noconfirm", pkg),
		}
	case hasBinary(p, "apk"):
		return []ContainerInstallStep{
			step("apk", "add", pkg),
		}
	case hasBinary(p, "zypper"):
		return []ContainerInstallStep{
			step("zypper", "install", "-y", pkg),
		}
	default:
		return nil
	}
}

func hasBinary(p ContainerInstallProbes, name string) bool {
	_, err := p.LookPath(name)
	return err == nil
}

func formatInstallSteps(steps []ContainerInstallStep) string {
	parts := make([]string, 0, len(steps))
	for _, s := range steps {
		parts = append(parts, s.String())
	}
	return strings.Join(parts, " && ")
}

// ExecuteContainerInstall runs each step in plan sequentially with interactive stdio.
func ExecuteContainerInstall(ctx context.Context, p ContainerInstallProbes, plan ContainerInstallPlan, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(plan.Steps) == 0 {
		return fmt.Errorf("no automated installer available for %s on %s", plan.Runtime, p.OSName)
	}
	for _, s := range plan.Steps {
		if err := p.RunInteractive(ctx, stdin, stdout, stderr, s.Name, s.Args...); err != nil {
			return fmt.Errorf("%s: %w", s.String(), err)
		}
	}
	return nil
}

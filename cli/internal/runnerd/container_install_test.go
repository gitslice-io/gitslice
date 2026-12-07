package runnerd

import (
	"context"
	"errors"
	"io"
	"os"
	"reflect"
	"testing"

	"gitslice.io/gitslice/cli/internal/checkexec"
)

func TestMissingContainerRuntime(t *testing.T) {
	ctx := context.Background()

	// Already working runtime is not missing.
	p := ContainerInstallProbes{
		DetectRuntime: func(context.Context) checkexec.RuntimeInfo {
			return checkexec.RuntimeInfo{Name: "podman", Path: "/usr/bin/podman", Rootless: true}
		},
		LookPath: func(string) (string, error) { return "", os.ErrNotExist },
	}
	if missing, _ := MissingContainerRuntime(ctx, p, ""); missing {
		t.Fatal("expected missing=false when runtime is OK")
	}

	// Binary installed on PATH but daemon stopped is not missing (do not offer to reinstall).
	p = ContainerInstallProbes{
		DetectRuntime: func(context.Context) checkexec.RuntimeInfo {
			return checkexec.RuntimeInfo{Err: errors.New("docker daemon stopped")}
		},
		LookPath: func(name string) (string, error) {
			if name == "docker" {
				return "/usr/bin/docker", nil
			}
			return "", os.ErrNotExist
		},
	}
	if missing, _ := MissingContainerRuntime(ctx, p, ""); missing {
		t.Fatal("expected missing=false when docker binary is present on PATH")
	}

	// Neither binary installed -> missing=true.
	p.LookPath = func(string) (string, error) { return "", os.ErrNotExist }
	if missing, _ := MissingContainerRuntime(ctx, p, ""); !missing {
		t.Fatal("expected missing=true when neither docker nor podman is on PATH")
	}

	// Explicit preference for podman when only docker is on PATH -> missing=true.
	p.LookPath = func(name string) (string, error) {
		if name == "docker" {
			return "/usr/bin/docker", nil
		}
		return "", os.ErrNotExist
	}
	if missing, _ := MissingContainerRuntime(ctx, p, "podman"); !missing {
		t.Fatal("expected missing=true when preferred podman is not on PATH")
	}
}

func TestPlanContainerInstallLinuxAndDarwin(t *testing.T) {
	has := func(bins ...string) func(string) (string, error) {
		set := make(map[string]bool, len(bins))
		for _, b := range bins {
			set[b] = true
		}
		return func(name string) (string, error) {
			if set[name] {
				return "/usr/bin/" + name, nil
			}
			return "", os.ErrNotExist
		}
	}

	// Linux Debian/Ubuntu non-root defaults to sudo apt-get install podman.
	plan := PlanContainerInstall(ContainerInstallProbes{
		OSName:   "linux",
		UID:      func() int { return 1000 },
		LookPath: has("sudo", "apt-get"),
	}, "")
	if plan.Runtime != "podman" || plan.Display != "sudo apt-get update && sudo apt-get install -y podman" {
		t.Fatalf("apt podman plan = %#v", plan)
	}

	// Linux root omits sudo and honors explicit docker preference.
	plan = PlanContainerInstall(ContainerInstallProbes{
		OSName:   "linux",
		UID:      func() int { return 0 },
		LookPath: has("apt-get"),
	}, "docker")
	if plan.Runtime != "docker" || plan.Display != "apt-get update && apt-get install -y docker.io" {
		t.Fatalf("root apt docker plan = %#v", plan)
	}

	// Linux non-root without sudo cannot execute automated install.
	plan = PlanContainerInstall(ContainerInstallProbes{
		OSName:   "linux",
		UID:      func() int { return 1000 },
		LookPath: has("apt-get"),
	}, "")
	if plan.CanRun() || plan.DocsURL == "" {
		t.Fatalf("expected non-runnable plan without sudo, got %#v", plan)
	}

	// Linux Fedora dnf.
	plan = PlanContainerInstall(ContainerInstallProbes{
		OSName:   "linux",
		UID:      func() int { return 1000 },
		LookPath: has("sudo", "dnf"),
	}, "")
	if plan.Display != "sudo dnf install -y podman" {
		t.Fatalf("dnf plan = %#v", plan)
	}

	// macOS Homebrew podman.
	plan = PlanContainerInstall(ContainerInstallProbes{
		OSName:   "darwin",
		UID:      func() int { return 501 },
		LookPath: has("brew"),
	}, "")
	if plan.Display != "brew install podman && podman machine init && podman machine start" {
		t.Fatalf("darwin podman plan = %#v", plan)
	}

	// macOS Homebrew explicit docker.
	plan = PlanContainerInstall(ContainerInstallProbes{
		OSName:   "darwin",
		UID:      func() int { return 501 },
		LookPath: has("brew"),
	}, "docker")
	if plan.Display != "brew install --cask docker" {
		t.Fatalf("darwin docker plan = %#v", plan)
	}

	// Windows returns manual docs fallback.
	plan = PlanContainerInstall(ContainerInstallProbes{
		OSName:   "windows",
		UID:      func() int { return -1 },
		LookPath: has(),
	}, "")
	if plan.CanRun() || plan.DocsURL != podmanInstallDocsURL {
		t.Fatalf("windows plan = %#v", plan)
	}
}

func TestExecuteContainerInstallRunsStepsInOrder(t *testing.T) {
	var ran [][]string
	p := ContainerInstallProbes{
		OSName: "linux",
		RunInteractive: func(_ context.Context, _ io.Reader, _, _ io.Writer, name string, args ...string) error {
			ran = append(ran, append([]string{name}, args...))
			return nil
		},
	}
	plan := ContainerInstallPlan{
		Runtime: "podman",
		Steps: []ContainerInstallStep{
			{Name: "sudo", Args: []string{"apt-get", "update"}},
			{Name: "sudo", Args: []string{"apt-get", "install", "-y", "podman"}},
		},
	}
	if err := ExecuteContainerInstall(context.Background(), p, plan, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"sudo", "apt-get", "update"},
		{"sudo", "apt-get", "install", "-y", "podman"},
	}
	if !reflect.DeepEqual(ran, want) {
		t.Fatalf("ran = %#v, want %#v", ran, want)
	}
}

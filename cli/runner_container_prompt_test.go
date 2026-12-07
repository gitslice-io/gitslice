package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/cli/internal/runnerd"
)

func TestRunnerContainerPromptInteractiveYesInstallsAndRechecks(t *testing.T) {
	installed := false
	var ran [][]string
	var stdout, stderr bytes.Buffer

	r := Runner{
		Home:   t.TempDir(),
		Dir:    t.TempDir(),
		Stdin:  strings.NewReader("y\n"),
		Stdout: &stdout,
		Stderr: &stderr,
		Env:    map[string]string{"CI": "", "TERM": "xterm-256color"},
		RunnerService: &runnerd.ServiceProbes{
			OSName:  "linux",
			Environ: func() []string { return []string{"PATH=/usr/bin"} },
		},
		RunnerContainerInstall: &runnerd.ContainerInstallProbes{
			OSName:      "linux",
			UID:         func() int { return 1000 },
			Interactive: func() bool { return true },
			LookPath: func(name string) (string, error) {
				if name == "sudo" || name == "apt-get" {
					return "/usr/bin/" + name, nil
				}
				return "", os.ErrNotExist
			},
			DetectRuntime: func(context.Context) checkexec.RuntimeInfo {
				if installed {
					return checkexec.RuntimeInfo{Name: "podman", Path: "/usr/bin/podman", Rootless: true}
				}
				return checkexec.RuntimeInfo{Err: errors.New("no container runtime found")}
			},
			RunInteractive: func(_ context.Context, _ io.Reader, _, _ io.Writer, name string, args ...string) error {
				ran = append(ran, append([]string{name}, args...))
				installed = true
				return nil
			},
		},
	}

	r.maybePromptInstallContainerRuntime(context.Background(), commandOptions{}, "", false)

	want := [][]string{
		{"sudo", "apt-get", "update"},
		{"sudo", "apt-get", "install", "-y", "podman"},
	}
	if !reflect.DeepEqual(ran, want) {
		t.Fatalf("ran = %#v, want %#v", ran, want)
	}
	out := stderr.String()
	if !strings.Contains(out, "Install podman now via `sudo apt-get update && sudo apt-get install -y podman`? [y/N]: ") {
		t.Fatalf("stderr missing prompt:\n%s", out)
	}
	if !strings.Contains(out, "Installed podman; containerized CI checks are now enabled.") {
		t.Fatalf("stderr missing confirmation:\n%s", out)
	}
}

func TestRunnerContainerPromptInteractiveNoSkipsInstall(t *testing.T) {
	ran := false
	var stderr bytes.Buffer

	r := Runner{
		Home:   t.TempDir(),
		Dir:    t.TempDir(),
		Stdin:  strings.NewReader("n\n"),
		Stderr: &stderr,
		Env:    map[string]string{"CI": "", "TERM": "xterm-256color"},
		RunnerService: &runnerd.ServiceProbes{
			OSName:  "linux",
			Environ: func() []string { return []string{"PATH=/usr/bin"} },
		},
		RunnerContainerInstall: &runnerd.ContainerInstallProbes{
			OSName:      "linux",
			UID:         func() int { return 1000 },
			Interactive: func() bool { return true },
			LookPath: func(name string) (string, error) {
				if name == "sudo" || name == "apt-get" {
					return "/usr/bin/" + name, nil
				}
				return "", os.ErrNotExist
			},
			DetectRuntime: func(context.Context) checkexec.RuntimeInfo {
				return checkexec.RuntimeInfo{Err: errors.New("no container runtime found")}
			},
			RunInteractive: func(context.Context, io.Reader, io.Writer, io.Writer, string, ...string) error {
				ran = true
				return nil
			},
		},
	}

	r.maybePromptInstallContainerRuntime(context.Background(), commandOptions{}, "", false)

	if ran {
		t.Fatal("expected install not to run when user answers n")
	}
	if !strings.Contains(stderr.String(), "Install podman now") {
		t.Fatalf("stderr = %q, want prompt", stderr.String())
	}
}

func TestRunnerContainerPromptNonInteractivePrintsHintWithoutBlocking(t *testing.T) {
	ran := false
	var stderr bytes.Buffer

	r := Runner{
		Home:   t.TempDir(),
		Dir:    t.TempDir(),
		Stderr: &stderr,
		Env:    map[string]string{"CI": ""},
		RunnerService: &runnerd.ServiceProbes{
			OSName:  "linux",
			Environ: func() []string { return []string{"PATH=/usr/bin"} },
		},
		RunnerContainerInstall: &runnerd.ContainerInstallProbes{
			OSName:      "linux",
			UID:         func() int { return 1000 },
			Interactive: func() bool { return false },
			LookPath: func(name string) (string, error) {
				if name == "sudo" || name == "apt-get" {
					return "/usr/bin/" + name, nil
				}
				return "", os.ErrNotExist
			},
			DetectRuntime: func(context.Context) checkexec.RuntimeInfo {
				return checkexec.RuntimeInfo{Err: errors.New("no container runtime found")}
			},
			RunInteractive: func(context.Context, io.Reader, io.Writer, io.Writer, string, ...string) error {
				ran = true
				return nil
			},
		},
	}

	r.maybePromptInstallContainerRuntime(context.Background(), commandOptions{}, "", false)

	if ran {
		t.Fatal("expected install not to run non-interactively")
	}
	if !strings.Contains(stderr.String(), "ask the user whether to install podman (sudo apt-get update && sudo apt-get install -y podman)") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestRunnerContainerPromptSkippedForEventsOnlyAndServiceManager(t *testing.T) {
	called := false
	var stderr bytes.Buffer

	probes := &runnerd.ContainerInstallProbes{
		OSName:      "linux",
		UID:         func() int { return 1000 },
		Interactive: func() bool { return true },
		LookPath:    func(string) (string, error) { return "", os.ErrNotExist },
		DetectRuntime: func(context.Context) checkexec.RuntimeInfo {
			called = true
			return checkexec.RuntimeInfo{Err: errors.New("no container runtime found")}
		},
	}

	// Skipped when --events-only.
	r := Runner{
		Home:   t.TempDir(),
		Dir:    t.TempDir(),
		Stderr: &stderr,
		RunnerService: &runnerd.ServiceProbes{
			OSName:  "linux",
			Environ: func() []string { return []string{"PATH=/usr/bin"} },
		},
		RunnerContainerInstall: probes,
	}
	r.maybePromptInstallContainerRuntime(context.Background(), commandOptions{}, "", true)
	if called || stderr.Len() != 0 {
		t.Fatalf("expected events-only to skip prompt, called=%t stderr=%q", called, stderr.String())
	}

	// Skipped under systemd/launchd service manager.
	r.RunnerService = &runnerd.ServiceProbes{
		OSName:  "linux",
		Environ: func() []string { return []string{"INVOCATION_ID=systemd-123"} },
	}
	r.maybePromptInstallContainerRuntime(context.Background(), commandOptions{}, "", false)
	if called || stderr.Len() != 0 {
		t.Fatalf("expected service manager to skip prompt, called=%t stderr=%q", called, stderr.String())
	}
}

func TestRunnerInstallPromptsForContainerRuntime(t *testing.T) {
	home := t.TempDir()
	accountHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "config")

	installed := false
	var installSteps [][]string
	var stdout, stderr bytes.Buffer

	r := Runner{
		Home:   home,
		Dir:    t.TempDir(),
		Stdin:  strings.NewReader("y\n"),
		Stdout: &stdout,
		Stderr: &stderr,
		Env:    map[string]string{"CI": "", "TERM": "xterm-256color"},
		RunnerService: &runnerd.ServiceProbes{
			OSName:     "linux",
			Executable: func() (string, error) { return "/opt/gs", nil },
			EvalSymlinks: func(path string) (string, error) {
				return path, nil
			},
			LookPath: func(string) (string, error) { return "", os.ErrNotExist },
			Environ:  func() []string { return []string{"PATH=/usr/bin"} },
			UserName: func() string { return "ci-user" },
			UserHome: func() (string, error) { return accountHome, nil },
			Command:  func(context.Context, string, ...string) ([]byte, error) { return nil, nil },
		},
		RunnerContainerInstall: &runnerd.ContainerInstallProbes{
			OSName:      "linux",
			UID:         func() int { return 1000 },
			Interactive: func() bool { return true },
			LookPath: func(name string) (string, error) {
				if name == "sudo" || name == "apt-get" {
					return "/usr/bin/" + name, nil
				}
				return "", os.ErrNotExist
			},
			DetectRuntime: func(context.Context) checkexec.RuntimeInfo {
				if installed {
					return checkexec.RuntimeInfo{Name: "podman", Path: "/usr/bin/podman", Rootless: true}
				}
				return checkexec.RuntimeInfo{Err: errors.New("no container runtime found")}
			},
			RunInteractive: func(_ context.Context, _ io.Reader, _, _ io.Writer, name string, args ...string) error {
				installSteps = append(installSteps, append([]string{name}, args...))
				installed = true
				return nil
			},
		},
	}

	if err := r.runRunnerInstall(context.Background(), commandOptions{}, runnerd.InstallOptions{Name: "ci-box"}); err != nil {
		t.Fatal(err)
	}
	if len(installSteps) != 2 {
		t.Fatalf("installSteps = %#v, want 2 apt steps", installSteps)
	}
	if !installed {
		t.Fatal("expected podman installation to be triggered during runner install")
	}

	// --print must NOT prompt or run container install.
	installSteps = nil
	installed = false
	stderr.Reset()
	if err := r.runRunnerInstall(context.Background(), commandOptions{}, runnerd.InstallOptions{Name: "ci-box", Print: true}); err != nil {
		t.Fatal(err)
	}
	if len(installSteps) != 0 || stderr.Len() != 0 {
		t.Fatalf("expected --print to skip prompt, steps=%#v stderr=%q", installSteps, stderr.String())
	}
}

func TestRunnerStartPromptsForContainerRuntimeBeforeDoctor(t *testing.T) {
	home := t.TempDir()
	installed := false
	var installSteps [][]string
	var stdout, stderr bytes.Buffer

	detect := func(context.Context) checkexec.RuntimeInfo {
		if installed {
			return checkexec.RuntimeInfo{Name: "podman", Path: "/usr/bin/podman", Rootless: true}
		}
		return checkexec.RuntimeInfo{Err: errors.New("no container runtime found")}
	}
	lookPath := func(name string) (string, error) {
		if name == "sudo" || name == "apt-get" {
			return "/usr/bin/" + name, nil
		}
		return "", os.ErrNotExist
	}

	r := Runner{
		Home:   home,
		Dir:    t.TempDir(),
		Stdin:  strings.NewReader("yes\n"),
		Stdout: &stdout,
		Stderr: &stderr,
		Env:    map[string]string{"CI": "", "TERM": "xterm-256color"},
		RunnerService: &runnerd.ServiceProbes{
			OSName:  "linux",
			Environ: func() []string { return []string{"PATH=/usr/bin"} },
		},
		RunnerDoctorProbes: &runnerd.DoctorProbes{
			DetectRuntime: detect,
			CacheRoot:     func() (string, error) { return home, nil },
			FreeBytes:     func(string) (uint64, error) { return 10 * 1024 * 1024 * 1024, nil },
			LookPath:      func(string) (string, error) { return "/tool", nil },
			CommandOutput: func(context.Context, string, ...string) ([]byte, error) { return []byte("v1\n"), nil },
		},
		RunnerContainerInstall: &runnerd.ContainerInstallProbes{
			OSName:        "linux",
			UID:           func() int { return 1000 },
			Interactive:   func() bool { return true },
			LookPath:      lookPath,
			DetectRuntime: detect,
			RunInteractive: func(_ context.Context, _ io.Reader, _, _ io.Writer, name string, args ...string) error {
				installSteps = append(installSteps, append([]string{name}, args...))
				installed = true
				return nil
			},
		},
	}

	// Not signed in, so runRunnerStart returns after doctor checks without dialing.
	err := r.runRunnerStart(context.Background(), commandOptions{}, runnerStartOptions{Name: "dev"})
	if err == nil {
		t.Fatal("expected not-logged-in error after preflight")
	}
	if len(installSteps) != 2 {
		t.Fatalf("installSteps = %#v, want 2 apt steps", installSteps)
	}
	if strings.Contains(stderr.String(), "warn  container runtime") {
		t.Fatalf("doctor still reported missing container runtime after install:\n%s", stderr.String())
	}
}

package agentd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServicePathWithStandardDirs(t *testing.T) {
	home := "/Users/dev"
	goBin := filepath.Join(home, "go", "bin")
	orbBin := filepath.Join(home, ".orbstack", "bin")

	existing := map[string]bool{
		"/usr/local/go/bin": true,
		goBin:               true,
	}
	got := servicePathWithStandardDirs(home, "/opt/homebrew/bin:/usr/bin", func(dir string) bool {
		return existing[dir]
	})
	parts := filepath.SplitList(got)
	want := []string{"/opt/homebrew/bin", "/usr/bin", "/usr/local/go/bin", goBin}
	if strings.Join(parts, "|") != strings.Join(want, "|") {
		t.Fatalf("path = %v, want %v", parts, want)
	}

	// Includes OrbStack bin when installed.
	existingWithOrb := map[string]bool{
		"/usr/local/go/bin": true,
		goBin:               true,
		orbBin:              true,
	}
	gotOrb := servicePathWithStandardDirs(home, "/opt/homebrew/bin:/usr/bin", func(dir string) bool {
		return existingWithOrb[dir]
	})
	partsOrb := filepath.SplitList(gotOrb)
	wantOrb := []string{"/opt/homebrew/bin", "/usr/bin", "/usr/local/go/bin", goBin, orbBin}
	if strings.Join(partsOrb, "|") != strings.Join(wantOrb, "|") {
		t.Fatalf("orb path = %v, want %v", partsOrb, wantOrb)
	}

	// Deduplicates directories already present in PATH and preserves caller order.
	gotDedup := servicePathWithStandardDirs(home, "/usr/local/go/bin:/usr/bin", func(dir string) bool {
		return existing[dir]
	})
	partsDedup := filepath.SplitList(gotDedup)
	wantDedup := []string{"/usr/local/go/bin", "/usr/bin", goBin}
	if strings.Join(partsDedup, "|") != strings.Join(wantDedup, "|") {
		t.Fatalf("dedup path = %v, want %v", partsDedup, wantDedup)
	}

	// Skips standard directories that do not exist on disk.
	gotMissing := servicePathWithStandardDirs(home, "/tools", func(string) bool { return false })
	if gotMissing != "/tools" {
		t.Fatalf("missing-dirs path = %q, want %q", gotMissing, "/tools")
	}
}

func TestServiceEnvironmentPreservesDockerVars(t *testing.T) {
	home := t.TempDir()
	env := ServiceEnvironment(home, []string{
		"PATH=/usr/bin",
		"DOCKER_HOST=unix:///tmp/custom.sock",
		"DOCKER_CONFIG=/tmp/custom-docker-config",
		"GITSLICE_SERVER=https://api.gitslice.io",
		"GITSLICE_TOKEN=super-secret",
		"UNRELATED=1",
	})
	if env["DOCKER_HOST"] != "unix:///tmp/custom.sock" {
		t.Fatalf("DOCKER_HOST = %q, want custom socket", env["DOCKER_HOST"])
	}
	if env["DOCKER_CONFIG"] != "/tmp/custom-docker-config" {
		t.Fatalf("DOCKER_CONFIG = %q, want custom config", env["DOCKER_CONFIG"])
	}
	if env["GITSLICE_SERVER"] != "https://api.gitslice.io" {
		t.Fatalf("GITSLICE_SERVER = %q, want server url", env["GITSLICE_SERVER"])
	}
	if _, leaked := env["GITSLICE_TOKEN"]; leaked {
		t.Fatalf("GITSLICE_TOKEN should not be persisted in service env")
	}
	if _, ok := env["UNRELATED"]; ok {
		t.Fatalf("UNRELATED should not be persisted in service env")
	}
}

func TestInstallServiceDarwinDockerEnv(t *testing.T) {
	home := t.TempDir()
	orbSock := filepath.Join(home, ".orbstack", "run", "docker.sock")
	if err := os.MkdirAll(filepath.Dir(orbSock), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orbSock, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	makeProbes := func(environ []string) ServiceProbes {
		return ServiceProbes{
			OSName:       "darwin",
			Executable:   func() (string, error) { return "/opt/gs", nil },
			EvalSymlinks: func(path string) (string, error) { return path, nil },
			LookPath:     func(string) (string, error) { return "", os.ErrNotExist },
			Environ:      func() []string { return environ },
			UID:          func() int { return 501 },
			UserHome:     func() (string, error) { return home, nil },
			Command:      func(context.Context, string, ...string) ([]byte, error) { return nil, nil },
		}
	}

	wantDockerHost := "unix://" + orbSock
	wantDockerConfig := filepath.Join(home, ".gitslice", "docker-config")
	cfgFile := filepath.Join(wantDockerConfig, "config.json")

	// --print should render both vars without creating files on disk.
	var printed bytes.Buffer
	if err := InstallService(context.Background(), makeProbes([]string{"PATH=/usr/bin"}), home, home, InstallOptions{Name: "mac-ci", Concurrency: 2, Print: true}, nil, true, &printed); err != nil {
		t.Fatalf("InstallService(--print) error = %v", err)
	}
	if !strings.Contains(printed.String(), "<key>DOCKER_HOST</key>\n    <string>"+wantDockerHost+"</string>") {
		t.Fatalf("printed plist missing auto DOCKER_HOST:\n%s", printed.String())
	}
	if !strings.Contains(printed.String(), "<key>DOCKER_CONFIG</key>\n    <string>"+wantDockerConfig+"</string>") {
		t.Fatalf("printed plist missing auto DOCKER_CONFIG:\n%s", printed.String())
	}
	if _, err := os.Stat(cfgFile); !os.IsNotExist(err) {
		t.Fatalf("--print should not create %s", cfgFile)
	}

	// Real install creates keyless config.json and writes both env vars to plist.
	if err := InstallService(context.Background(), makeProbes([]string{"PATH=/usr/bin"}), home, home, InstallOptions{Name: "mac-ci", Concurrency: 2}, nil, true, &bytes.Buffer{}); err != nil {
		t.Fatalf("InstallService() error = %v", err)
	}
	rawCfg, err := os.ReadFile(cfgFile)
	if err != nil {
		t.Fatalf("read %s: %v", cfgFile, err)
	}
	if strings.TrimSpace(string(rawCfg)) != "{}" {
		t.Fatalf("config.json = %q, want {}", string(rawCfg))
	}

	// Re-install must preserve an existing custom config.json.
	customCfg := `{"auths":{"example.com":{}}}`
	if err := os.WriteFile(cfgFile, []byte(customCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := InstallService(context.Background(), makeProbes([]string{"PATH=/usr/bin"}), home, home, InstallOptions{Name: "mac-ci", Concurrency: 2}, nil, true, &bytes.Buffer{}); err != nil {
		t.Fatalf("re-InstallService() error = %v", err)
	}
	rawCfg, err = os.ReadFile(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(rawCfg) != customCfg {
		t.Fatalf("re-install overwrote config.json: got %q, want %q", string(rawCfg), customCfg)
	}

	// Explicit DOCKER_HOST / DOCKER_CONFIG in caller env override defaults.
	printed.Reset()
	explicitEnv := []string{
		"PATH=/usr/bin",
		"DOCKER_HOST=unix:///var/run/docker.sock",
		"DOCKER_CONFIG=/custom/docker-cfg",
	}
	if err := InstallService(context.Background(), makeProbes(explicitEnv), home, home, InstallOptions{Name: "mac-ci", Concurrency: 2, Print: true}, nil, true, &printed); err != nil {
		t.Fatalf("InstallService(explicit env) error = %v", err)
	}
	if !strings.Contains(printed.String(), "<key>DOCKER_HOST</key>\n    <string>unix:///var/run/docker.sock</string>") {
		t.Fatalf("explicit DOCKER_HOST not preserved:\n%s", printed.String())
	}
	if !strings.Contains(printed.String(), "<key>DOCKER_CONFIG</key>\n    <string>/custom/docker-cfg</string>") {
		t.Fatalf("explicit DOCKER_CONFIG not preserved:\n%s", printed.String())
	}
}

func TestServiceEnvironmentPreservesPodmanVarsAndPath(t *testing.T) {
	home := t.TempDir()
	env := ServiceEnvironment(home, []string{
		"PATH=/usr/bin",
		"CONTAINER_HOST=unix:///run/user/1000/podman/podman.sock",
		"CONTAINER_CONNECTION=podman-machine-default",
		"CONTAINERS_CONF=/etc/containers/custom.conf",
		"CONTAINERS_STORAGE_CONF=/etc/containers/storage.conf",
		"CONTAINERS_REGISTRIES_CONF=/etc/containers/registries.conf",
		"XDG_RUNTIME_DIR=/run/user/1000",
		"GITSLICE_CONTAINER_RUNTIME=podman",
	})
	for key, want := range map[string]string{
		"CONTAINER_HOST":             "unix:///run/user/1000/podman/podman.sock",
		"CONTAINER_CONNECTION":       "podman-machine-default",
		"CONTAINERS_CONF":            "/etc/containers/custom.conf",
		"CONTAINERS_STORAGE_CONF":    "/etc/containers/storage.conf",
		"CONTAINERS_REGISTRIES_CONF": "/etc/containers/registries.conf",
		"XDG_RUNTIME_DIR":            "/run/user/1000",
		"GITSLICE_CONTAINER_RUNTIME": "podman",
	} {
		if env[key] != want {
			t.Fatalf("%s = %q, want %q", key, env[key], want)
		}
	}

	gotPath := servicePathWithStandardDirs(home, "/usr/bin", func(dir string) bool {
		return dir == "/opt/podman/bin"
	})
	if gotPath != "/usr/bin"+string(os.PathListSeparator)+"/opt/podman/bin" {
		t.Fatalf("podman path = %q", gotPath)
	}
}

func TestInstallServiceContainerRuntimeOption(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "config")
	makeProbes := func(environ []string) ServiceProbes {
		return ServiceProbes{
			OSName:       "linux",
			Executable:   func() (string, error) { return "/opt/gs", nil },
			EvalSymlinks: func(path string) (string, error) { return path, nil },
			LookPath:     func(string) (string, error) { return "", os.ErrNotExist },
			Environ:      func() []string { return environ },
			UserHome:     func() (string, error) { return home, nil },
			Command:      func(context.Context, string, ...string) ([]byte, error) { return nil, nil },
		}
	}

	var printed bytes.Buffer
	if err := InstallService(context.Background(), makeProbes([]string{"PATH=/usr/bin"}), home, home, InstallOptions{
		Name:             "podman-ci",
		Automation:       true,
		Concurrency:      2,
		ContainerRuntime: "podman",
		Print:            true,
	}, nil, true, &printed); err != nil {
		t.Fatalf("InstallService(podman) error = %v", err)
	}
	if !strings.Contains(printed.String(), `Environment="GITSLICE_CONTAINER_RUNTIME=podman"`) {
		t.Fatalf("unit missing GITSLICE_CONTAINER_RUNTIME=podman:\n%s", printed.String())
	}

	// Explicit --container-runtime auto clears a caller-provided override.
	printed.Reset()
	if err := InstallService(context.Background(), makeProbes([]string{"PATH=/usr/bin", "GITSLICE_CONTAINER_RUNTIME=podman"}), home, home, InstallOptions{
		Name:             "auto-ci",
		Automation:       true,
		Concurrency:      2,
		ContainerRuntime: "auto",
		Print:            true,
	}, nil, true, &printed); err != nil {
		t.Fatalf("InstallService(auto) error = %v", err)
	}
	if strings.Contains(printed.String(), "GITSLICE_CONTAINER_RUNTIME") {
		t.Fatalf("unit should clear GITSLICE_CONTAINER_RUNTIME when auto:\n%s", printed.String())
	}

	if err := InstallService(context.Background(), makeProbes([]string{"PATH=/usr/bin"}), home, home, InstallOptions{
		Name:             "bad-rt",
		Concurrency:      2,
		ContainerRuntime: "lxc",
		Print:            true,
	}, nil, true, &printed); err == nil {
		t.Fatalf("expected invalid_args error for unknown container runtime")
	}
}

func TestIsServiceInstalledRunningUnderServiceManagerAndFormatInstallCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	p := ServiceProbes{
		OSName:   "linux",
		UserHome: func() (string, error) { return home, nil },
	}
	if IsServiceInstalled(p, home, "runner-1") {
		t.Fatalf("expected runner-1 not installed initially")
	}
	unitPath := ServiceFilePath("linux", home, "runner-1")
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unitPath, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !IsServiceInstalled(p, home, "runner-1") {
		t.Fatalf("expected runner-1 installed after creating %s", unitPath)
	}

	if RunningUnderServiceManager([]string{"PATH=/usr/bin", "XPC_SERVICE_NAME=0"}) {
		t.Fatalf("expected interactive env not to look like service manager")
	}
	if !RunningUnderServiceManager([]string{"INVOCATION_ID=abc123"}) {
		t.Fatalf("expected INVOCATION_ID to detect systemd")
	}
	if !RunningUnderServiceManager([]string{"XPC_SERVICE_NAME=io.gitslice.agent.mac-ci"}) {
		t.Fatalf("expected XPC_SERVICE_NAME to detect launchd")
	}

	got := FormatInstallCommand(InstallOptions{
		Name:             "devbox",
		Account:          "gitslice",
		Labels:           []string{"ci", "prod vm"},
		Concurrency:      4,
		ContainerRuntime: "podman",
	})
	want := "gs agent install --name devbox --account gitslice --label ci --label 'prod vm' --concurrency 4 --container-runtime podman"
	if got != want {
		t.Fatalf("FormatInstallCommand = %q, want %q", got, want)
	}
}

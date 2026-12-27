package runnerd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServicePathWithStandardDirs(t *testing.T) {
	sep := string(os.PathListSeparator)
	home := "/Users/dev"
	goBin := filepath.Join(home, "go", "bin")
	orbBin := filepath.Join(home, ".orbstack", "bin")
	usrLocalGo := filepath.Clean("/usr/local/go/bin")

	existing := map[string]bool{
		usrLocalGo: true,
		goBin:      true,
	}
	got := servicePathWithStandardDirs(home, "/opt/homebrew/bin"+sep+"/usr/bin", func(dir string) bool {
		return existing[dir]
	})
	parts := filepath.SplitList(got)
	want := []string{"/opt/homebrew/bin", "/usr/bin", usrLocalGo, goBin}
	if strings.Join(parts, "|") != strings.Join(want, "|") {
		t.Fatalf("path = %v, want %v", parts, want)
	}

	// Includes OrbStack bin when installed.
	existingWithOrb := map[string]bool{
		usrLocalGo: true,
		goBin:      true,
		orbBin:     true,
	}
	gotOrb := servicePathWithStandardDirs(home, "/opt/homebrew/bin"+sep+"/usr/bin", func(dir string) bool {
		return existingWithOrb[dir]
	})
	partsOrb := filepath.SplitList(gotOrb)
	wantOrb := []string{"/opt/homebrew/bin", "/usr/bin", usrLocalGo, goBin, orbBin}
	if strings.Join(partsOrb, "|") != strings.Join(wantOrb, "|") {
		t.Fatalf("orb path = %v, want %v", partsOrb, wantOrb)
	}

	// Deduplicates directories already present in PATH and preserves caller order.
	gotDedup := servicePathWithStandardDirs(home, "/usr/local/go/bin"+sep+"/usr/bin", func(dir string) bool {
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
	if err := InstallService(context.Background(), makeProbes([]string{"PATH=/usr/bin"}), home, home, InstallOptions{Name: "mac-ci", Print: true}, true, &printed); err != nil {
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
	if err := InstallService(context.Background(), makeProbes([]string{"PATH=/usr/bin"}), home, home, InstallOptions{Name: "mac-ci"}, true, &bytes.Buffer{}); err != nil {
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
	if err := InstallService(context.Background(), makeProbes([]string{"PATH=/usr/bin"}), home, home, InstallOptions{Name: "mac-ci"}, true, &bytes.Buffer{}); err != nil {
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
	if err := InstallService(context.Background(), makeProbes(explicitEnv), home, home, InstallOptions{Name: "mac-ci", Print: true}, true, &printed); err != nil {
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

	optPodman := filepath.Clean("/opt/podman/bin")
	gotPath := servicePathWithStandardDirs(home, "/usr/bin", func(dir string) bool {
		return dir == optPodman
	})
	if gotPath != "/usr/bin"+string(os.PathListSeparator)+optPodman {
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
		ContainerRuntime: "podman",
		Print:            true,
	}, true, &printed); err != nil {
		t.Fatalf("InstallService(podman) error = %v", err)
	}
	if !strings.Contains(printed.String(), `Environment="GITSLICE_CONTAINER_RUNTIME=podman"`) {
		t.Fatalf("unit missing GITSLICE_CONTAINER_RUNTIME=podman:\n%s", printed.String())
	}

	// Explicit --container-runtime auto clears a caller-provided override.
	printed.Reset()
	if err := InstallService(context.Background(), makeProbes([]string{"PATH=/usr/bin", "GITSLICE_CONTAINER_RUNTIME=podman"}), home, home, InstallOptions{
		Name:             "auto-ci",
		ContainerRuntime: "auto",
		Print:            true,
	}, true, &printed); err != nil {
		t.Fatalf("InstallService(auto) error = %v", err)
	}
	if strings.Contains(printed.String(), "GITSLICE_CONTAINER_RUNTIME") {
		t.Fatalf("unit should clear GITSLICE_CONTAINER_RUNTIME when auto:\n%s", printed.String())
	}

	if err := InstallService(context.Background(), makeProbes([]string{"PATH=/usr/bin"}), home, home, InstallOptions{
		Name:             "bad-rt",
		ContainerRuntime: "lxc",
		Print:            true,
	}, true, &printed); err == nil {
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
	if !RunningUnderServiceManager([]string{"XPC_SERVICE_NAME=io.gitslice.runner.mac-ci"}) {
		t.Fatalf("expected XPC_SERVICE_NAME to detect launchd")
	}

	got := FormatInstallCommand(InstallOptions{
		Name:             "devbox",
		Account:          "gitslice",
		Labels:           []string{"ci", "prod vm"},
		Concurrency:      4,
		ContainerRuntime: "podman",
	})
	want := "gs runner install --name devbox --account gitslice --label ci --label 'prod vm' --concurrency 4 --container-runtime podman"
	if got != want {
		t.Fatalf("FormatInstallCommand = %q, want %q", got, want)
	}
}

func TestInstallServiceAgentSandboxOptions(t *testing.T) {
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
	opts := InstallOptions{
		Name:                    "agent-box",
		Account:                 "acme",
		AgentHarnesses:          []string{"claude,codex"},
		AgentSandbox:            "container",
		AgentRuntime:            "container",
		AgentImage:              "ghcr.io/acme/agent:v1",
		AgentPassEnv:            []string{"GITHUB_TOKEN,NPM_TOKEN"},
		AgentEgressAllow:        []string{"registry.npmjs.org,*.github.com"},
		AgentProxy:              false,
		AgentProxySet:           true,
		AgentMemory:             "8g",
		AgentCPUs:               "4",
		AgentSkipPermissions:    true,
		AgentSkipPermissionsSet: true,
		Print:                   true,
	}
	if err := InstallService(context.Background(), makeProbes([]string{"PATH=/usr/bin", "GITSLICE_AGENT_PROXY=true", "GITSLICE_AGENT_SKIP_PERMISSIONS=false"}), home, home, opts, true, &printed); err != nil {
		t.Fatalf("InstallService(agent sandbox) error = %v", err)
	}
	unit := printed.String()
	for _, want := range []string{
		`Environment="GITSLICE_AGENT_CONTAINER_RUNTIME=container"`,
		`--agent-harness "claude"`,
		`--agent-harness "codex"`,
		`--agent-sandbox "container"`,
		`--agent-image "ghcr.io/acme/agent:v1"`,
		`--agent-pass-env "GITHUB_TOKEN"`,
		`--agent-pass-env "NPM_TOKEN"`,
		`--agent-egress-allow "registry.npmjs.org"`,
		`--agent-egress-allow "*.github.com"`,
		`--agent-proxy=false`,
		`--agent-memory "8g"`,
		`--agent-cpus "4"`,
		`--agent-skip-permissions`,
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("systemd unit missing %q:\n%s", want, unit)
		}
	}
	if strings.Contains(unit, "GITSLICE_AGENT_PROXY=") {
		t.Fatalf("explicit --agent-proxy=false should clear GITSLICE_AGENT_PROXY env:\n%s", unit)
	}
	if strings.Contains(unit, "GITSLICE_AGENT_SKIP_PERMISSIONS=") {
		t.Fatalf("explicit --agent-skip-permissions should clear GITSLICE_AGENT_SKIP_PERMISSIONS env:\n%s", unit)
	}

	// Explicit --agent-runtime auto clears caller-provided GITSLICE_AGENT_CONTAINER_RUNTIME.
	printed.Reset()
	if err := InstallService(context.Background(), makeProbes([]string{"PATH=/usr/bin", "GITSLICE_AGENT_CONTAINER_RUNTIME=docker"}), home, home, InstallOptions{
		Name:         "auto-agent",
		AgentRuntime: "auto",
		Print:        true,
	}, true, &printed); err != nil {
		t.Fatalf("InstallService(auto agent runtime) error = %v", err)
	}
	if strings.Contains(printed.String(), "GITSLICE_AGENT_CONTAINER_RUNTIME") {
		t.Fatalf("unit should clear GITSLICE_AGENT_CONTAINER_RUNTIME when auto:\n%s", printed.String())
	}

	formatted := FormatInstallCommand(opts)
	for _, want := range []string{
		"--agent-harness 'claude,codex'",
		"--agent-sandbox container",
		"--agent-runtime container",
		"--agent-image ghcr.io/acme/agent:v1",
		"--agent-proxy=false",
		"--agent-memory 8g",
		"--agent-cpus 4",
		"--agent-skip-permissions",
	} {
		if !strings.Contains(formatted, want) {
			t.Fatalf("FormatInstallCommand missing %q: %s", want, formatted)
		}
	}
}

func TestRestartAndStopServiceDarwinAndLinux(t *testing.T) {
	home := t.TempDir()

	// macOS: Stop uses launchctl bootout; Restart tries kickstart -k and falls back to bootstrap.
	var darwinCmds []string
	kickstartFail := false
	darwinProbes := ServiceProbes{
		OSName: "darwin",
		UID:    func() int { return 501 },
		Command: func(_ context.Context, name string, args ...string) ([]byte, error) {
			cmdLine := name + " " + strings.Join(args, " ")
			darwinCmds = append(darwinCmds, cmdLine)
			if kickstartFail && len(args) > 0 && args[0] == "kickstart" {
				return []byte("Could not find service"), os.ErrNotExist
			}
			return nil, nil
		},
	}

	// Not installed yet -> default Stop returns stopped=false without error.
	if _, stopped, err := StopService(context.Background(), darwinProbes, home, "", true, &bytes.Buffer{}); err != nil || stopped {
		t.Fatalf("StopService(uninstalled) = (%v, %v), want (false, nil)", stopped, err)
	}
	// Explicit missing name errors.
	if _, _, err := StopService(context.Background(), darwinProbes, home, "mac-ci", true, &bytes.Buffer{}); err == nil {
		t.Fatal("expected error for StopService on missing explicit name")
	}

	plistPath := ServiceFilePath("darwin", home, "mac-ci")
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plistPath, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	name, stopped, err := StopService(context.Background(), darwinProbes, home, "mac-ci", false, &out)
	if err != nil || !stopped || name != "mac-ci" {
		t.Fatalf("StopService(darwin) = (%q, %v, %v), want (mac-ci, true, nil)", name, stopped, err)
	}
	if len(darwinCmds) != 1 || darwinCmds[0] != "launchctl bootout gui/501/io.gitslice.runner.mac-ci" {
		t.Fatalf("darwin stop cmds = %v", darwinCmds)
	}

	darwinCmds = nil
	kickstartFail = true
	name, err = RestartService(context.Background(), darwinProbes, home, "mac-ci", false, &out)
	if err != nil || name != "mac-ci" {
		t.Fatalf("RestartService(darwin fallback) = (%q, %v), want (mac-ci, nil)", name, err)
	}
	if len(darwinCmds) != 2 || !strings.HasPrefix(darwinCmds[0], "launchctl kickstart -k ") || !strings.HasPrefix(darwinCmds[1], "launchctl bootstrap gui/501 ") {
		t.Fatalf("darwin restart cmds = %v", darwinCmds)
	}

	// Linux: Stop and Restart call systemctl --user stop/restart.
	var linuxCmds []string
	linuxProbes := ServiceProbes{
		OSName: "linux",
		UID:    func() int { return 1000 },
		Command: func(_ context.Context, name string, args ...string) ([]byte, error) {
			linuxCmds = append(linuxCmds, name+" "+strings.Join(args, " "))
			return nil, nil
		},
	}
	unitPath := ServiceFilePath("linux", home, "lin-ci")
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unitPath, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, stopped, err := StopService(context.Background(), linuxProbes, home, "lin-ci", true, &bytes.Buffer{}); err != nil || !stopped {
		t.Fatalf("StopService(linux) = (%v, %v)", stopped, err)
	}
	if _, err := RestartService(context.Background(), linuxProbes, home, "lin-ci", true, &bytes.Buffer{}); err != nil {
		t.Fatalf("RestartService(linux): %v", err)
	}
	if len(linuxCmds) != 2 || linuxCmds[0] != "systemctl --user stop gs-runner-lin-ci.service" || linuxCmds[1] != "systemctl --user restart gs-runner-lin-ci.service" {
		t.Fatalf("linux cmds = %v", linuxCmds)
	}
}

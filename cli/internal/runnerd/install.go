package runnerd

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/contracts/workflowspec"
)

var serviceNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

type ServiceProbes struct {
	OSName       string
	Executable   func() (string, error)
	EvalSymlinks func(string) (string, error)
	LookPath     func(string) (string, error)
	Command      func(context.Context, string, ...string) ([]byte, error)
	Environ      func() []string
	UID          func() int
	UserName     func() string
	UserHome     func() (string, error)
}

func DefaultServiceProbes() ServiceProbes {
	return ServiceProbes{
		OSName:       runtime.GOOS,
		Executable:   os.Executable,
		EvalSymlinks: filepath.EvalSymlinks,
		LookPath:     exec.LookPath,
		Command: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).CombinedOutput()
		},
		Environ: os.Environ,
		UID:     os.Getuid,
		UserName: func() string {
			if name := strings.TrimSpace(os.Getenv("USER")); name != "" {
				return name
			}
			current, err := user.Current()
			if err == nil {
				return current.Username
			}
			return "<user>"
		},
		UserHome: func() (string, error) {
			current, err := user.Current()
			if err != nil {
				return "", err
			}
			return current.HomeDir, nil
		},
	}
}

func MergeServiceProbes(override *ServiceProbes) ServiceProbes {
	p := DefaultServiceProbes()
	if override == nil {
		return p
	}
	if override.OSName != "" {
		p.OSName = override.OSName
	}
	if override.Executable != nil {
		p.Executable = override.Executable
	}
	if override.EvalSymlinks != nil {
		p.EvalSymlinks = override.EvalSymlinks
	}
	if override.LookPath != nil {
		p.LookPath = override.LookPath
	}
	if override.Command != nil {
		p.Command = override.Command
	}
	if override.Environ != nil {
		p.Environ = override.Environ
	}
	if override.UID != nil {
		p.UID = override.UID
	}
	if override.UserName != nil {
		p.UserName = override.UserName
	}
	p.UserHome = override.UserHome
	return p
}

type InstallOptions struct {
	Name                    string
	Account                 string
	Accounts                []string
	Labels                  []string
	AgentHarnesses          []string
	AgentCmd                string
	AgentSandbox            string
	AgentRuntime            string
	AgentImage              string
	AgentPassEnv            []string
	AgentEgressAllow        []string
	AgentProxy              bool
	AgentProxySet           bool
	AgentMemory             string
	AgentCPUs               string
	AgentSkipPermissions    bool
	AgentSkipPermissionsSet bool
	PollInterval            time.Duration
	Concurrency             int
	ContainerRuntime        string
	EventsOnly              bool
	DetachAfter             time.Duration
	DetachSet               bool
	NoAutoUpgrade           bool
	Print                   bool
}

// NormalizeRunnerAccounts merges an optional single account and a slice of
// accounts (each optionally comma-separated) into a deduplicated slice
// preserving first-seen order.
func NormalizeRunnerAccounts(single string, many []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(many)+1)
	add := func(raw string) {
		for _, part := range strings.Split(raw, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			key := strings.ToLower(trimmed)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, trimmed)
		}
	}
	add(single)
	for _, item := range many {
		add(item)
	}
	return out
}

func DefaultRunnerName() string {
	hostname, err := os.Hostname()
	if err == nil && strings.TrimSpace(hostname) != "" {
		return hostname
	}
	return "gs-runner"
}

func ResolvedRunnerName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		name = DefaultRunnerName()
	}
	return name
}

func NormalizedServiceName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = DefaultRunnerName()
	}
	if !serviceNamePattern.MatchString(name) {
		return "", NewError("invalid_args", "invalid runner name: "+name, "Use 1-64 letters, digits, dots, underscores, or hyphens, starting with a letter or digit.")
	}
	return name, nil
}

func InstallService(ctx context.Context, p ServiceProbes, home, workingDir string, in InstallOptions, quiet bool, stdout io.Writer) error {
	name, err := NormalizedServiceName(in.Name)
	if err != nil {
		return err
	}
	runtimePref, err := checkexec.ValidateRuntimePreference(in.ContainerRuntime)
	if err != nil {
		return NewError("invalid_args", err.Error(), "Use --container-runtime auto, docker, podman, or container.")
	}
	agentRuntimePref, err := checkexec.ValidateRuntimePreference(in.AgentRuntime)
	if err != nil {
		return NewError("invalid_args", err.Error(), "Use --agent-runtime auto, container, docker, or podman.")
	}
	var parsedHarnesses []string
	if len(in.AgentHarnesses) > 0 || strings.TrimSpace(in.AgentCmd) != "" {
		parsedHarnesses, err = ParseAgentHarnesses(in.AgentHarnesses, strings.TrimSpace(in.AgentCmd) != "")
		if err != nil {
			return NewError("invalid_args", err.Error(), "Use --agent-harness auto, claude, codex, opencode, agy, or custom (with --agent-cmd).")
		}
	}
	agentSandbox := ""
	if strings.TrimSpace(in.AgentSandbox) != "" {
		agentSandbox, err = ValidateAgentSandbox(in.AgentSandbox)
		if err != nil {
			return NewError("invalid_args", err.Error(), "Use --agent-sandbox host or container.")
		}
	}
	agentImage := strings.TrimSpace(in.AgentImage)
	if agentImage != "" {
		if err := workflowspec.ValidateImageRef(agentImage); err != nil {
			return NewError("invalid_args", fmt.Sprintf("invalid --agent-image: %v", err), "")
		}
	}
	agentPassEnv, err := ParseAgentPassEnv(in.AgentPassEnv)
	if err != nil {
		return NewError("invalid_args", err.Error(), "")
	}
	agentEgressAllow, err := ParseAgentEgressAllow(in.AgentEgressAllow)
	if err != nil {
		return NewError("invalid_args", err.Error(), "")
	}
	agentMemory := ""
	if strings.TrimSpace(in.AgentMemory) != "" {
		agentMemory, err = ValidateAgentMemory(in.AgentMemory)
		if err != nil {
			return NewError("invalid_args", err.Error(), "")
		}
	}
	agentCPUs := ""
	if strings.TrimSpace(in.AgentCPUs) != "" {
		agentCPUs, err = ValidateAgentCPUs(in.AgentCPUs)
		if err != nil {
			return NewError("invalid_args", err.Error(), "")
		}
	}
	if p.OSName != "linux" && p.OSName != "darwin" {
		return NewError("unsupported_platform", "gs runner install supports Linux (systemd) and macOS (launchd)", "")
	}
	gs, err := ServiceExecutable(p)
	if err != nil {
		return err
	}
	serviceHome, err := ServiceHome(p, home)
	if err != nil {
		return err
	}
	env := ServiceEnvironment(home, p.Environ())
	if runtimePref != "" {
		env[checkexec.ContainerRuntimeEnv] = runtimePref
	} else if strings.EqualFold(strings.TrimSpace(in.ContainerRuntime), "auto") {
		delete(env, checkexec.ContainerRuntimeEnv)
	}
	if agentRuntimePref != "" {
		env[AgentContainerRuntimeEnv] = agentRuntimePref
	} else if strings.EqualFold(strings.TrimSpace(in.AgentRuntime), "auto") {
		delete(env, AgentContainerRuntimeEnv)
	}
	if p.OSName == "darwin" {
		if err := configureLaunchdDockerEnv(serviceHome, env, !in.Print); err != nil {
			return err
		}
	}
	if strings.ContainsAny(workingDir, "\r\n") {
		return NewError("invalid_args", "working directory must not contain newline characters", "")
	}
	var extraArgs []string
	if in.EventsOnly {
		extraArgs = append(extraArgs, "--events-only")
	}
	for _, acct := range NormalizeRunnerAccounts(in.Account, in.Accounts) {
		extraArgs = append(extraArgs, "--account", acct)
	}
	for _, lbl := range in.Labels {
		if trimmed := strings.TrimSpace(lbl); trimmed != "" {
			extraArgs = append(extraArgs, "--label", trimmed)
		}
	}
	for _, h := range parsedHarnesses {
		extraArgs = append(extraArgs, "--agent-harness", h)
	}
	if cmdStr := strings.TrimSpace(in.AgentCmd); cmdStr != "" {
		extraArgs = append(extraArgs, "--agent-cmd", cmdStr)
	}
	if agentSandbox != "" {
		extraArgs = append(extraArgs, "--agent-sandbox", agentSandbox)
	}
	if agentImage != "" {
		extraArgs = append(extraArgs, "--agent-image", agentImage)
	}
	for _, k := range agentPassEnv {
		extraArgs = append(extraArgs, "--agent-pass-env", k)
	}
	for _, host := range agentEgressAllow {
		extraArgs = append(extraArgs, "--agent-egress-allow", host)
	}
	if in.AgentProxySet {
		delete(env, AgentProxyEnv)
		if !in.AgentProxy {
			extraArgs = append(extraArgs, "--agent-proxy=false")
		}
	}
	if agentMemory != "" {
		extraArgs = append(extraArgs, "--agent-memory", agentMemory)
	}
	if agentCPUs != "" {
		extraArgs = append(extraArgs, "--agent-cpus", agentCPUs)
	}
	if in.AgentSkipPermissionsSet {
		delete(env, AgentSkipPermissionsEnv)
		if in.AgentSkipPermissions {
			extraArgs = append(extraArgs, "--agent-skip-permissions")
		}
	}
	if in.PollInterval > 0 {
		extraArgs = append(extraArgs, "--poll-interval", in.PollInterval.String())
	}
	if in.Concurrency > 0 {
		extraArgs = append(extraArgs, "--concurrency", strconv.Itoa(in.Concurrency))
	}
	if in.DetachSet && !in.EventsOnly {
		extraArgs = append(extraArgs, "--detach-after", in.DetachAfter.String())
	}
	if in.NoAutoUpgrade {
		extraArgs = append(extraArgs, "--no-auto-upgrade")
	}
	definition, path, logPath := serviceDefinition(p.OSName, serviceHome, name, gs, workingDir, extraArgs, env)
	if in.Print {
		_, err := fmt.Fprint(stdout, definition)
		return err
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if p.OSName == "darwin" {
		if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
			return err
		}
	}
	if err := os.WriteFile(path, []byte(definition), 0o600); err != nil {
		return err
	}

	if p.OSName == "linux" {
		if out, err := p.Command(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
			return serviceCommandError("systemctl --user daemon-reload", out, err)
		}
		unit := SystemdUnitName(name)
		if out, err := p.Command(ctx, "systemctl", "--user", "enable", "--now", unit); err != nil {
			return serviceCommandError("systemctl --user enable --now "+unit, out, err)
		}
		linger, err := p.Command(ctx, "loginctl", "show-user", p.UserName(), "-p", "Linger", "--value")
		if err == nil && strings.TrimSpace(string(linger)) == "no" && !quiet {
			fmt.Fprintf(stdout, "run \"sudo loginctl enable-linger %s\" so it also runs while you are logged out\n", p.UserName())
		}
		if !quiet {
			fmt.Fprintf(stdout, "logs: journalctl --user -u %s -f\n", unit)
		}
		return nil
	}

	label := LaunchdLabel(name)
	_, _ = p.Command(ctx, "launchctl", "bootout", fmt.Sprintf("gui/%d/%s", p.UID(), label))
	if out, err := p.Command(ctx, "launchctl", "bootstrap", fmt.Sprintf("gui/%d", p.UID()), path); err != nil {
		return serviceCommandError("launchctl bootstrap", out, err)
	}
	if !quiet {
		fmt.Fprintf(stdout, "logs: %s\n", logPath)
	}
	return nil
}

func UninstallService(ctx context.Context, p ServiceProbes, home, requestedName string, quiet bool, stdout io.Writer) error {
	name, err := NormalizedServiceName(requestedName)
	if err != nil {
		return err
	}
	if p.OSName != "linux" && p.OSName != "darwin" {
		return NewError("unsupported_platform", "gs runner install supports Linux (systemd) and macOS (launchd)", "")
	}
	serviceHome, err := ServiceHome(p, home)
	if err != nil {
		return err
	}
	path := ServiceFilePath(p.OSName, serviceHome, name)
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return NewError("runner_not_installed", "no installed runner named "+name, "")
		}
		return err
	}
	if p.OSName == "linux" {
		unit := SystemdUnitName(name)
		if out, err := p.Command(ctx, "systemctl", "--user", "disable", "--now", unit); err != nil {
			return serviceCommandError("systemctl --user disable --now "+unit, out, err)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		if out, err := p.Command(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
			return serviceCommandError("systemctl --user daemon-reload", out, err)
		}
	} else {
		_, _ = p.Command(ctx, "launchctl", "bootout", fmt.Sprintf("gui/%d/%s", p.UID(), LaunchdLabel(name)))
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	if !quiet {
		fmt.Fprintf(stdout, "uninstalled runner %s\n", name)
	}
	return nil
}

// RestartService restarts an installed user-level runner service (launchd on
// macOS, systemd --user on Linux) and returns the resolved runner name.
func RestartService(ctx context.Context, p ServiceProbes, home, requestedName string, quiet bool, stdout io.Writer) (string, error) {
	name, err := NormalizedServiceName(requestedName)
	if err != nil {
		return "", err
	}
	if p.OSName != "linux" && p.OSName != "darwin" {
		return "", NewError("unsupported_platform", "gs runner restart supports Linux (systemd) and macOS (launchd)", "")
	}
	serviceHome, err := ServiceHome(p, home)
	if err != nil {
		return "", err
	}
	path := ServiceFilePath(p.OSName, serviceHome, name)
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return "", NewError("runner_not_installed", "no installed runner named "+name, "Run gs runner install to register a background runner service.")
		}
		return "", err
	}
	if p.OSName == "linux" {
		unit := SystemdUnitName(name)
		if out, err := p.Command(ctx, "systemctl", "--user", "restart", unit); err != nil {
			return "", serviceCommandError("systemctl --user restart "+unit, out, err)
		}
	} else {
		domain := fmt.Sprintf("gui/%d", p.UID())
		target := fmt.Sprintf("%s/%s", domain, LaunchdLabel(name))
		if out, err := p.Command(ctx, "launchctl", "kickstart", "-k", target); err != nil {
			// If the agent was stopped (booted out), bootstrap the plist again.
			if bout, berr := p.Command(ctx, "launchctl", "bootstrap", domain, path); berr != nil {
				combined := append(append([]byte{}, out...), '\n')
				combined = append(combined, bout...)
				return "", serviceCommandError("launchctl kickstart -k "+target, combined, err)
			}
		}
	}
	if !quiet {
		fmt.Fprintf(stdout, "restarted runner %s\n", name)
	}
	return name, nil
}

// StopService stops an installed user-level runner service without removing
// its unit/plist file. When requestedName is empty and no installed service
// exists for the default host name, it returns ("", false, nil) so callers can
// fall back to foreground-stop guidance.
func StopService(ctx context.Context, p ServiceProbes, home, requestedName string, quiet bool, stdout io.Writer) (string, bool, error) {
	name, err := NormalizedServiceName(requestedName)
	if err != nil {
		if strings.TrimSpace(requestedName) == "" {
			return "", false, nil
		}
		return "", false, err
	}
	if p.OSName != "linux" && p.OSName != "darwin" {
		if strings.TrimSpace(requestedName) == "" {
			return "", false, nil
		}
		return "", false, NewError("unsupported_platform", "gs runner stop supports Linux (systemd) and macOS (launchd) for installed services", "")
	}
	serviceHome, err := ServiceHome(p, home)
	if err != nil {
		return "", false, err
	}
	path := ServiceFilePath(p.OSName, serviceHome, name)
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			if strings.TrimSpace(requestedName) == "" {
				return "", false, nil
			}
			return "", false, NewError("runner_not_installed", "no installed runner named "+name, "")
		}
		return "", false, err
	}
	if p.OSName == "linux" {
		unit := SystemdUnitName(name)
		if out, err := p.Command(ctx, "systemctl", "--user", "stop", unit); err != nil {
			return "", false, serviceCommandError("systemctl --user stop "+unit, out, err)
		}
	} else {
		target := fmt.Sprintf("gui/%d/%s", p.UID(), LaunchdLabel(name))
		if out, err := p.Command(ctx, "launchctl", "bootout", target); err != nil {
			lower := strings.ToLower(string(out))
			if !strings.Contains(lower, "could not find service") && !strings.Contains(lower, "no such process") {
				return "", false, serviceCommandError("launchctl bootout "+target, out, err)
			}
		}
	}
	if !quiet {
		fmt.Fprintf(stdout, "stopped runner %s\n", name)
	}
	return name, true, nil
}

func ServiceExecutable(p ServiceProbes) (string, error) {
	path, err := p.Executable()
	if err != nil {
		return "", err
	}
	resolved, err := p.EvalSymlinks(path)
	if err == nil {
		path = resolved
	}
	if gs, err := p.LookPath("gs"); err == nil {
		if resolvedGS, resolveErr := p.EvalSymlinks(gs); resolveErr == nil && resolvedGS == path {
			return gs, nil
		}
	}
	return path, nil
}

func isPreservedRuntimeEnv(key string) bool {
	switch key {
	case "DOCKER_HOST",
		"DOCKER_CONFIG",
		"CONTAINER_HOST",
		"CONTAINER_CONNECTION",
		"CONTAINERS_CONF",
		"CONTAINERS_STORAGE_CONF",
		"CONTAINERS_REGISTRIES_CONF",
		"XDG_RUNTIME_DIR":
		return true
	default:
		return false
	}
}

func ServiceEnvironment(home string, environ []string) map[string]string {
	path := ""
	for _, entry := range environ {
		if key, value, ok := strings.Cut(entry, "="); ok && key == "PATH" {
			path = value
			break
		}
	}
	path = servicePathWithStandardDirs(home, path, func(dir string) bool {
		info, err := os.Stat(dir)
		return err == nil && info.IsDir()
	})
	env := map[string]string{"HOME": home, "PATH": path}
	for _, entry := range environ {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if isPreservedRuntimeEnv(key) {
			if strings.TrimSpace(value) != "" {
				env[key] = value
			}
			continue
		}
		if !strings.HasPrefix(key, "GITSLICE_") || ServiceSecretEnv(key) {
			continue
		}
		env[key] = value
	}
	return env
}

// IsServiceInstalled reports whether a user service definition for requestedName
// already exists on disk for the current platform.
func IsServiceInstalled(p ServiceProbes, home, requestedName string) bool {
	if p.OSName != "linux" && p.OSName != "darwin" {
		return false
	}
	name, err := NormalizedServiceName(requestedName)
	if err != nil {
		return false
	}
	serviceHome, err := ServiceHome(p, home)
	if err != nil {
		return false
	}
	_, err = os.Stat(ServiceFilePath(p.OSName, serviceHome, name))
	return err == nil
}

// RunningUnderServiceManager reports whether environ looks like a process
// launched by systemd or a Gitslice launchd user agent.
func RunningUnderServiceManager(environ []string) bool {
	for _, entry := range environ {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		switch key {
		case "INVOCATION_ID":
			if value != "" {
				return true
			}
		case "XPC_SERVICE_NAME":
			if strings.HasPrefix(value, "io.gitslice.runner.") {
				return true
			}
		}
	}
	return false
}

// FormatInstallCommand builds a copy-pasteable `gs runner install` command
// matching the relevant flags from in.
func FormatInstallCommand(in InstallOptions) string {
	args := []string{"gs", "runner", "install"}
	if name := strings.TrimSpace(in.Name); name != "" {
		args = append(args, "--name", shellArg(name))
	}
	for _, acct := range NormalizeRunnerAccounts(in.Account, in.Accounts) {
		args = append(args, "--account", shellArg(acct))
	}
	for _, lbl := range in.Labels {
		if trimmed := strings.TrimSpace(lbl); trimmed != "" {
			args = append(args, "--label", shellArg(trimmed))
		}
	}
	for _, h := range in.AgentHarnesses {
		if trimmed := strings.TrimSpace(h); trimmed != "" {
			args = append(args, "--agent-harness", shellArg(trimmed))
		}
	}
	if cmdStr := strings.TrimSpace(in.AgentCmd); cmdStr != "" {
		args = append(args, "--agent-cmd", shellArg(cmdStr))
	}
	if sb := strings.ToLower(strings.TrimSpace(in.AgentSandbox)); sb != "" && sb != AgentSandboxHost {
		args = append(args, "--agent-sandbox", shellArg(sb))
	}
	if rt := strings.ToLower(strings.TrimSpace(in.AgentRuntime)); rt != "" && rt != "auto" {
		args = append(args, "--agent-runtime", shellArg(rt))
	}
	if img := strings.TrimSpace(in.AgentImage); img != "" {
		args = append(args, "--agent-image", shellArg(img))
	}
	for _, k := range in.AgentPassEnv {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			args = append(args, "--agent-pass-env", shellArg(trimmed))
		}
	}
	for _, host := range in.AgentEgressAllow {
		if trimmed := strings.TrimSpace(host); trimmed != "" {
			args = append(args, "--agent-egress-allow", shellArg(trimmed))
		}
	}
	if in.AgentProxySet && !in.AgentProxy {
		args = append(args, "--agent-proxy=false")
	}
	if mem := strings.TrimSpace(in.AgentMemory); mem != "" && mem != DefaultAgentMemory {
		args = append(args, "--agent-memory", shellArg(mem))
	}
	if cpus := strings.TrimSpace(in.AgentCPUs); cpus != "" && cpus != DefaultAgentCPUs {
		args = append(args, "--agent-cpus", shellArg(cpus))
	}
	if in.AgentSkipPermissions {
		args = append(args, "--agent-skip-permissions")
	}
	if in.PollInterval > 0 {
		args = append(args, "--poll-interval", in.PollInterval.String())
	}
	if in.Concurrency > 0 {
		args = append(args, "--concurrency", strconv.Itoa(in.Concurrency))
	}
	if rt := strings.ToLower(strings.TrimSpace(in.ContainerRuntime)); rt != "" && rt != "auto" {
		args = append(args, "--container-runtime", shellArg(rt))
	}
	if in.NoAutoUpgrade {
		args = append(args, "--no-auto-upgrade")
	}
	return strings.Join(args, " ")
}

func shellArg(value string) string {
	if value == "" {
		return "''"
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' || r == '/' || r == ':' || r == '@' {
			continue
		}
		return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
	}
	return value
}

// configureLaunchdDockerEnv ensures macOS LaunchAgents can talk to OrbStack
// when installed and never hang on docker-credential-osxkeychain inside a
// non-interactive launchd session.
func configureLaunchdDockerEnv(serviceHome string, env map[string]string, ensureFiles bool) error {
	if strings.TrimSpace(serviceHome) == "" {
		return nil
	}
	if strings.TrimSpace(env["DOCKER_HOST"]) == "" {
		orbSock := filepath.Join(serviceHome, ".orbstack", "run", "docker.sock")
		if _, err := os.Stat(orbSock); err == nil {
			env["DOCKER_HOST"] = "unix://" + orbSock
		}
	}
	if strings.TrimSpace(env["DOCKER_CONFIG"]) == "" {
		dockerConfigDir := filepath.Join(serviceHome, ".gitslice", "docker-config")
		env["DOCKER_CONFIG"] = dockerConfigDir
		if ensureFiles {
			if err := os.MkdirAll(dockerConfigDir, 0o700); err != nil {
				return err
			}
			cfgPath := filepath.Join(dockerConfigDir, "config.json")
			if _, err := os.Stat(cfgPath); os.IsNotExist(err) {
				if err := os.WriteFile(cfgPath, []byte("{}\n"), 0o600); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// servicePathWithStandardDirs preserves the caller's PATH entries and appends
// standard Go, OrbStack, and Podman toolchain locations when they exist on disk
// so installed launchd/systemd daemons find `go`, `docker`, and `podman` even
// if installed from a minimal shell environment.
func servicePathWithStandardDirs(home, rawPath string, isDir func(string) bool) string {
	parts := make([]string, 0, 8)
	seen := make(map[string]struct{})
	for _, entry := range filepath.SplitList(rawPath) {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		cleaned := filepath.Clean(entry)
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		parts = append(parts, entry)
	}
	candidates := []string{"/usr/local/go/bin", "/opt/podman/bin"}
	if strings.TrimSpace(home) != "" {
		candidates = append(candidates,
			filepath.Join(home, "go", "bin"),
			filepath.Join(home, ".orbstack", "bin"),
		)
	}
	for _, dir := range candidates {
		cleaned := filepath.Clean(dir)
		if _, dup := seen[cleaned]; dup {
			continue
		}
		if isDir != nil && isDir(cleaned) {
			seen[cleaned] = struct{}{}
			parts = append(parts, cleaned)
		}
	}
	return strings.Join(parts, string(os.PathListSeparator))
}

func ServiceSecretEnv(name string) bool {
	name = strings.ToUpper(name)
	for _, marker := range []string{"TOKEN", "SECRET", "PASSWORD", "KEY", "AUTH", "BEARER", "COOKIE", "CREDENTIAL", "DSN"} {
		if strings.Contains(name, marker) {
			return true
		}
	}
	return false
}

func serviceDefinition(osName, home, name, gs, workingDir string, extraArgs []string, env map[string]string) (definition, path, logPath string) {
	switch osName {
	case "linux":
		return RenderSystemdService(name, gs, workingDir, extraArgs, env), ServiceFilePath(osName, home, name), ""
	case "darwin":
		logPath = filepath.Join(home, "Library", "Logs", "gitslice", "runner-"+name+".log")
		return RenderLaunchdService(name, gs, workingDir, extraArgs, env, logPath), ServiceFilePath(osName, home, name), logPath
	default:
		return "", "", ""
	}
}

func ServiceHome(p ServiceProbes, home string) (string, error) {
	if p.UserHome != nil {
		if dir, err := p.UserHome(); err == nil && strings.TrimSpace(dir) != "" {
			return dir, nil
		}
	}
	if strings.TrimSpace(home) == "" {
		return "", NewError("no_home", "cannot find your home directory", "Set HOME.")
	}
	return home, nil
}

func ServiceFilePath(osName, serviceHome, name string) string {
	if osName == "darwin" {
		return filepath.Join(serviceHome, "Library", "LaunchAgents", LaunchdLabel(name)+".plist")
	}
	config := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME"))
	if !filepath.IsAbs(config) {
		config = filepath.Join(serviceHome, ".config")
	}
	return filepath.Join(config, "systemd", "user", SystemdUnitName(name))
}

func SystemdUnitName(name string) string { return "gs-runner-" + name + ".service" }

func LaunchdLabel(name string) string { return "io.gitslice.runner." + name }

func systemdQuote(value string) string {
	value = strings.ReplaceAll(value, "\\", "\\\\")
	value = strings.ReplaceAll(value, "\"", "\\\"")
	value = strings.ReplaceAll(value, "%", "%%")
	return "\"" + value + "\""
}

func RenderSystemdService(name, gs, workingDir string, extraArgs []string, env map[string]string) string {
	args := []string{systemdQuote(gs), "runner", "start", "--name", systemdQuote(name)}
	for _, arg := range extraArgs {
		if strings.HasPrefix(arg, "--") {
			args = append(args, arg)
		} else {
			args = append(args, systemdQuote(arg))
		}
	}
	keys := sortedServiceEnv(env)
	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\nDescription=Gitslice runner %s\nWants=network-online.target\nAfter=network-online.target\n\n", name)
	fmt.Fprintf(&b, "[Service]\nExecStart=%s\nWorkingDirectory=%s\n", strings.Join(args, " "), strings.ReplaceAll(workingDir, "%", "%%"))
	for _, key := range keys {
		fmt.Fprintf(&b, "Environment=%s\n", systemdQuote(key+"="+env[key]))
	}
	b.WriteString("Restart=always\nRestartSec=5\n\n[Install]\nWantedBy=default.target\n")
	return b.String()
}

func RenderLaunchdService(name, gs, workingDir string, extraArgs []string, env map[string]string, logPath string) string {
	args := []string{gs, "runner", "start", "--name", name}
	args = append(args, extraArgs...)
	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	b.WriteString("<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n")
	b.WriteString("<plist version=\"1.0\">\n<dict>\n")
	launchdString(&b, "Label", LaunchdLabel(name))
	b.WriteString("  <key>ProgramArguments</key>\n  <array>\n")
	for _, arg := range args {
		fmt.Fprintf(&b, "    <string>%s</string>\n", xmlEscape(arg))
	}
	b.WriteString("  </array>\n")
	launchdString(&b, "WorkingDirectory", workingDir)
	b.WriteString("  <key>EnvironmentVariables</key>\n  <dict>\n")
	for _, key := range sortedServiceEnv(env) {
		fmt.Fprintf(&b, "    <key>%s</key>\n    <string>%s</string>\n", xmlEscape(key), xmlEscape(env[key]))
	}
	b.WriteString("  </dict>\n  <key>RunAtLoad</key>\n  <true/>\n  <key>KeepAlive</key>\n  <true/>\n")
	launchdString(&b, "StandardOutPath", logPath)
	launchdString(&b, "StandardErrorPath", logPath)
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

func sortedServiceEnv(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func launchdString(b *strings.Builder, key, value string) {
	fmt.Fprintf(b, "  <key>%s</key>\n  <string>%s</string>\n", xmlEscape(key), xmlEscape(value))
}

func xmlEscape(value string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(value))
	return b.String()
}

func serviceCommandError(command string, out []byte, err error) error {
	if detail := strings.TrimSpace(string(out)); detail != "" {
		return fmt.Errorf("%s: %w: %s", command, err, detail)
	}
	return fmt.Errorf("%s: %w", command, err)
}

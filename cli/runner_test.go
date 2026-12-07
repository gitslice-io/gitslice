package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/cli/internal/runnerd"
)

func TestRunnerInstallRendersRunnerStartCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "config")
	p := &runnerd.ServiceProbes{
		OSName:       "linux",
		Executable:   func() (string, error) { return "/opt/gs", nil },
		EvalSymlinks: func(path string) (string, error) { return path, nil },
		LookPath:     func(string) (string, error) { return "", os.ErrNotExist },
		Environ:      func() []string { return []string{"PATH=/tools"} },
		Command:      func(context.Context, string, ...string) ([]byte, error) { return nil, nil },
	}
	var stdout bytes.Buffer
	r := Runner{Home: home, Dir: t.TempDir(), Stdout: &stdout, RunnerService: p}
	if err := r.runRunnerInstall(context.Background(), commandOptions{}, runnerd.InstallOptions{Name: "deploy-vm", Account: "gitslice", Print: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), `ExecStart="/opt/gs" runner start --name "deploy-vm" --account "gitslice"`) {
		t.Fatalf("runner unit =\n%s", stdout.String())
	}
}

func TestRunnerDoctorInjectedChecksAndFailure(t *testing.T) {
	home := t.TempDir()
	var stdout bytes.Buffer
	r := Runner{
		Home:   home,
		Stdout: &stdout,
		RunnerDoctorProbes: &runnerd.DoctorProbes{
			DetectRuntime: func(context.Context) checkexec.RuntimeInfo {
				return checkexec.RuntimeInfo{Err: errors.New("docker is stopped")}
			},
			CacheRoot: func() (string, error) { return filepath.Join(home, "cache", "missing"), nil },
			FreeBytes: func(string) (uint64, error) { return 512 * 1024 * 1024, nil },
			LookPath: func(name string) (string, error) {
				if name == "go" {
					return "/tools/go", nil
				}
				return "", os.ErrNotExist
			},
			CommandOutput: func(_ context.Context, name string, _ ...string) ([]byte, error) {
				if name != "/tools/go" {
					t.Fatalf("command = %q", name)
				}
				return []byte("go version go1.24.0 linux/amd64\n"), nil
			},
		},
	}
	err := r.runRunnerDoctor(context.Background(), commandOptions{})
	if !isUserErrorCode(err, "runner_doctor_failed") || err.Error() != "2 check(s) failed" {
		t.Fatalf("error = %v, want two doctor failures", err)
	}
	text := stdout.String()
	for _, want := range []string{
		"fail  signed in  not signed in; run gs auth login",
		"warn  container runtime  docker is stopped; checks with image or build will error",
		"fail  disk  temp: 0.5 GiB free; cache: 0.5 GiB free",
		"warn  host toolchains  go version go1.24.0 linux/amd64; missing: node, git; checks without image or build run on this host and need them",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("output missing %q:\n%s", want, text)
		}
	}
}

func TestRunnerDoctorJSONUsesInjectedStatuses(t *testing.T) {
	home := t.TempDir()
	r := Runner{
		Home: home,
		RunnerDoctorProbes: &runnerd.DoctorProbes{
			DetectRuntime: func(context.Context) checkexec.RuntimeInfo {
				return checkexec.RuntimeInfo{Name: "podman", Path: "/bin/podman", Rootless: true}
			},
			CacheRoot: func() (string, error) { return home, nil },
			FreeBytes: func(string) (uint64, error) { return 10 * 1024 * 1024 * 1024, nil },
			LookPath:  func(string) (string, error) { return "/tool", nil },
			CommandOutput: func(_ context.Context, name string, _ ...string) ([]byte, error) {
				return []byte(filepath.Base(name) + " version\n"), nil
			},
		},
	}
	if err := r.writeUserConfig(UserConfig{Token: "gsk_test", SubjectID: "ci"}); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	r.Stdout = &stdout
	if err := r.runRunnerDoctor(context.Background(), commandOptions{Format: "json"}); err != nil {
		t.Fatal(err)
	}
	var out runnerd.DoctorOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("JSON = %q: %v", stdout.String(), err)
	}
	if len(out.Checks) != 4 {
		t.Fatalf("checks = %#v, want 4 runner checks", out.Checks)
	}
	if got := out.Checks[1]; got.Name != "container runtime" || got.Status != "ok" || got.Detail != "podman (rootless; keep-id)" {
		t.Fatalf("runtime check = %#v", got)
	}
}

func TestRunnerServiceRenderGolden(t *testing.T) {
	env := map[string]string{
		"HOME":             `/tmp/a%"b\\c`,
		"PATH":             "/bin:/usr/bin",
		"GITSLICE_FEATURE": "a&b",
	}
	if got, want := runnerd.RenderSystemdService("ci.1", "/Applications/gs tool", `/work/a%"b\\c`, []string{"--account", "gitslice"}, env), `[Unit]
Description=Gitslice runner ci.1
Wants=network-online.target
After=network-online.target

[Service]
ExecStart="/Applications/gs tool" runner start --name "ci.1" --account "gitslice"
WorkingDirectory=/work/a%%"b\\c
Environment="GITSLICE_FEATURE=a&b"
Environment="HOME=/tmp/a%%\"b\\\\c"
Environment="PATH=/bin:/usr/bin"
Restart=always
RestartSec=5

[Install]
WantedBy=default.target
`; got != want {
		t.Fatalf("systemd unit =\n%s\nwant:\n%s", got, want)
	}

	if got, want := runnerd.RenderLaunchdService("ci.1", "/Applications/gs&tool", "/work/a", []string{"--concurrency", "4"}, env, "/logs/a&b.log"), `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>io.gitslice.runner.ci.1</string>
  <key>ProgramArguments</key>
  <array>
    <string>/Applications/gs&amp;tool</string>
    <string>runner</string>
    <string>start</string>
    <string>--name</string>
    <string>ci.1</string>
    <string>--concurrency</string>
    <string>4</string>
  </array>
  <key>WorkingDirectory</key>
  <string>/work/a</string>
  <key>EnvironmentVariables</key>
  <dict>
    <key>GITSLICE_FEATURE</key>
    <string>a&amp;b</string>
    <key>HOME</key>
    <string>/tmp/a%&#34;b\\c</string>
    <key>PATH</key>
    <string>/bin:/usr/bin</string>
  </dict>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>/logs/a&amp;b.log</string>
  <key>StandardErrorPath</key>
  <string>/logs/a&amp;b.log</string>
</dict>
</plist>
`; got != want {
		t.Fatalf("launchd plist =\n%s\nwant:\n%s", got, want)
	}
}

func TestRunnerInstallAndUninstallLinux(t *testing.T) {
	home := t.TempDir()
	accountHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "config")
	var calls [][]string
	p := &runnerd.ServiceProbes{
		OSName:     "linux",
		Executable: func() (string, error) { return "/opt/gs-real", nil },
		EvalSymlinks: func(path string) (string, error) {
			return map[string]string{"/opt/gs-real": "/opt/gs-real", "/usr/local/bin/gs": "/opt/gs-real"}[path], nil
		},
		LookPath: func(string) (string, error) { return "/usr/local/bin/gs", nil },
		Environ:  func() []string { return []string{"PATH=/tools", "GITSLICE_TRACE=1", "GITSLICE_API_TOKEN=hide"} },
		UserName: func() string { return "ci-user" },
		UserHome: func() (string, error) { return accountHome, nil },
		Command: func(_ context.Context, name string, args ...string) ([]byte, error) {
			calls = append(calls, append([]string{name}, args...))
			if name == "loginctl" {
				return []byte("no\n"), nil
			}
			return nil, nil
		},
	}
	var stdout bytes.Buffer
	r := Runner{Home: home, Dir: t.TempDir(), Stdout: &stdout, RunnerService: p}
	if err := r.runRunnerInstall(context.Background(), commandOptions{}, runnerd.InstallOptions{Name: "ci-1"}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(accountHome, ".config", "systemd", "user", "gs-runner-ci-1.service")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, `ExecStart="/usr/local/bin/gs" runner start --name "ci-1"`) || !strings.Contains(text, "Environment=\"GITSLICE_TRACE=1\"") || strings.Contains(text, "API_TOKEN") || !strings.Contains(text, "Environment=\"HOME="+home+"\"") || !strings.Contains(text, "WorkingDirectory="+home+"\n") {
		t.Fatalf("unit =\n%s", text)
	}
	if !reflect.DeepEqual(calls, [][]string{{"systemctl", "--user", "daemon-reload"}, {"systemctl", "--user", "enable", "--now", "gs-runner-ci-1.service"}, {"loginctl", "show-user", "ci-user", "-p", "Linger", "--value"}}) {
		t.Fatalf("install commands = %#v", calls)
	}
	if !strings.Contains(stdout.String(), `sudo loginctl enable-linger ci-user`) || !strings.Contains(stdout.String(), "journalctl --user -u gs-runner-ci-1.service -f") {
		t.Fatalf("install output = %q", stdout.String())
	}

	calls = nil
	if err := r.runRunnerUninstall(context.Background(), commandOptions{}, "ci-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("unit remains after uninstall: %v", err)
	}
	if !reflect.DeepEqual(calls, [][]string{{"systemctl", "--user", "disable", "--now", "gs-runner-ci-1.service"}, {"systemctl", "--user", "daemon-reload"}}) {
		t.Fatalf("uninstall commands = %#v", calls)
	}
}

func TestRunnerInstallAndUninstallLaunchd(t *testing.T) {
	home := t.TempDir()
	var calls [][]string
	p := &runnerd.ServiceProbes{
		OSName:       "darwin",
		Executable:   func() (string, error) { return "/opt/gs", nil },
		EvalSymlinks: func(path string) (string, error) { return path, nil },
		LookPath:     func(string) (string, error) { return "", os.ErrNotExist },
		Environ:      func() []string { return []string{"PATH=/tools"} },
		UID:          func() int { return 501 },
		UserHome:     func() (string, error) { return home, nil },
		Command: func(_ context.Context, name string, args ...string) ([]byte, error) {
			calls = append(calls, append([]string{name}, args...))
			return nil, nil
		},
	}
	r := Runner{Home: home, Dir: t.TempDir(), RunnerService: p}
	if err := r.runRunnerInstall(context.Background(), commandOptions{Quiet: true}, runnerd.InstallOptions{Name: "mac-ci"}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "Library", "LaunchAgents", "io.gitslice.runner.mac-ci.plist")
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "Library", "Logs", "gitslice")); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(calls, [][]string{{"launchctl", "bootout", "gui/501/io.gitslice.runner.mac-ci"}, {"launchctl", "bootstrap", "gui/501", path}}) {
		t.Fatalf("install commands = %#v", calls)
	}
	calls = nil
	if err := r.runRunnerUninstall(context.Background(), commandOptions{}, "mac-ci"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("plist remains after uninstall: %v", err)
	}
	if !reflect.DeepEqual(calls, [][]string{{"launchctl", "bootout", "gui/501/io.gitslice.runner.mac-ci"}}) {
		t.Fatalf("uninstall commands = %#v", calls)
	}
}

func TestRunnerInstallPrintAndInvalidName(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "config")
	called := false
	p := &runnerd.ServiceProbes{
		OSName:       "linux",
		Executable:   func() (string, error) { return "/opt/gs", nil },
		EvalSymlinks: func(path string) (string, error) { return path, nil },
		LookPath:     func(string) (string, error) { return "", os.ErrNotExist },
		Environ:      func() []string { return []string{"PATH=/tools"} },
		Command:      func(context.Context, string, ...string) ([]byte, error) { called = true; return nil, nil },
	}
	var stdout bytes.Buffer
	r := Runner{Home: home, Dir: t.TempDir(), Stdout: &stdout, RunnerService: p}
	if err := r.runRunnerInstall(context.Background(), commandOptions{}, runnerd.InstallOptions{Name: "ci", Print: true}); err != nil {
		t.Fatal(err)
	}
	if called || stdout.Len() == 0 {
		t.Fatalf("--print called=%t output=%q", called, stdout.String())
	}
	if strings.Contains(stdout.String(), "--no-auto-upgrade") {
		t.Fatalf("default install should leave auto-upgrade enabled, got:\n%s", stdout.String())
	}
	stdout.Reset()
	if err := r.runRunnerInstall(context.Background(), commandOptions{}, runnerd.InstallOptions{Name: "ci", NoAutoUpgrade: true, Print: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "--no-auto-upgrade") {
		t.Fatalf("expected --no-auto-upgrade in unit output, got:\n%s", stdout.String())
	}
	path := filepath.Join(home, "config", "systemd", "user", "gs-runner-ci.service")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("--print wrote %s: %v", path, err)
	}
	if err := r.runRunnerInstall(context.Background(), commandOptions{}, runnerd.InstallOptions{Name: "bad/name"}); !isUserErrorCode(err, "invalid_args") {
		t.Fatalf("invalid name error = %v", err)
	}
}

func TestRunnerInstallWithoutAccountHomeProbeStaysUnderHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	p := &runnerd.ServiceProbes{
		OSName:       "linux",
		Executable:   func() (string, error) { return "/opt/gs", nil },
		EvalSymlinks: func(path string) (string, error) { return path, nil },
		LookPath:     func(string) (string, error) { return "", os.ErrNotExist },
		Environ:      func() []string { return []string{"PATH=/tools"} },
		UserName:     func() string { return "ci-user" },
		Command:      func(context.Context, string, ...string) ([]byte, error) { return nil, nil },
	}
	r := Runner{Home: home, Dir: t.TempDir(), RunnerService: p}
	if err := r.runRunnerInstall(context.Background(), commandOptions{Quiet: true}, runnerd.InstallOptions{Name: "guarded"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "systemd", "user", "gs-runner-guarded.service")); err != nil {
		t.Fatalf("unit not under HOME: %v", err)
	}
}

func TestMaybeHintRunnerInstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")

	newRunner := func(environ []string) (Runner, *bytes.Buffer) {
		var stderr bytes.Buffer
		r := Runner{
			Home:   home,
			Dir:    t.TempDir(),
			Stderr: &stderr,
			RunnerService: &runnerd.ServiceProbes{
				OSName:   "linux",
				UserHome: func() (string, error) { return home, nil },
				Environ:  func() []string { return environ },
			},
		}
		return r, &stderr
	}

	// Emits hint when not installed and not under a service manager.
	r, stderr := newRunner([]string{"PATH=/usr/bin"})
	r.maybeHintRunnerInstall(commandOptions{}, runnerStartOptions{
		Name:             "podman-box",
		Account:          "gitslice",
		ContainerRuntime: "podman",
	})
	wantCmd := `gs runner install --name podman-box --account gitslice --container-runtime podman`
	if !strings.Contains(stderr.String(), wantCmd) {
		t.Fatalf("stderr = %q, want hint containing %q", stderr.String(), wantCmd)
	}

	// Suppresses hint under systemd or launchd.
	r, stderr = newRunner([]string{"INVOCATION_ID=systemd-123"})
	r.maybeHintRunnerInstall(commandOptions{}, runnerStartOptions{Name: "podman-box"})
	if stderr.Len() != 0 {
		t.Fatalf("expected no hint under systemd, got %q", stderr.String())
	}

	// Suppresses hint when --quiet or --json is set.
	r, stderr = newRunner([]string{"PATH=/usr/bin"})
	r.maybeHintRunnerInstall(commandOptions{Quiet: true}, runnerStartOptions{Name: "podman-box"})
	r.maybeHintRunnerInstall(commandOptions{Format: "json"}, runnerStartOptions{Name: "podman-box"})
	if stderr.Len() != 0 {
		t.Fatalf("expected no hint in quiet/json mode, got %q", stderr.String())
	}

	// Suppresses hint once the service file is installed.
	unitPath := runnerd.ServiceFilePath("linux", home, "podman-box")
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unitPath, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, stderr = newRunner([]string{"PATH=/usr/bin"})
	r.maybeHintRunnerInstall(commandOptions{}, runnerStartOptions{Name: "podman-box"})
	if stderr.Len() != 0 {
		t.Fatalf("expected no hint when service is installed, got %q", stderr.String())
	}
}

func TestRunnerStartRejectsInvalidContainerRuntime(t *testing.T) {
	r := Runner{Home: t.TempDir(), Dir: t.TempDir(), Stderr: &bytes.Buffer{}}
	err := r.runRunnerStart(context.Background(), commandOptions{}, runnerStartOptions{ContainerRuntime: "bogus"})
	if !isUserErrorCode(err, "invalid_args") {
		t.Fatalf("err = %v, want invalid_args", err)
	}
}

func TestRunnerStartRejectsOnceWithEventsOnly(t *testing.T) {
	r := Runner{Home: t.TempDir(), Dir: t.TempDir(), Stderr: &bytes.Buffer{}}
	err := r.runRunnerStart(context.Background(), commandOptions{}, runnerStartOptions{
		EventsOnly: true,
		Once:       true,
	})
	if !isUserErrorCode(err, "invalid_args") {
		t.Fatalf("err = %v, want invalid_args", err)
	}
}

func TestRunnerDoctorReportsMissingRootlessCgroupDelegation(t *testing.T) {
	home := t.TempDir()
	var stdout bytes.Buffer
	r := Runner{
		Home:   home,
		Stdout: &stdout,
		RunnerDoctorProbes: &runnerd.DoctorProbes{
			DetectRuntime: func(context.Context) checkexec.RuntimeInfo {
				return checkexec.RuntimeInfo{Name: "podman", Path: "/bin/podman", Rootless: true}
			},
			MissingCgroupControllers: func(checkexec.RuntimeInfo) []string {
				return []string{"cpu"}
			},
			CacheRoot: func() (string, error) { return home, nil },
			FreeBytes: func(string) (uint64, error) { return 10 * 1024 * 1024 * 1024, nil },
			LookPath:  func(string) (string, error) { return "/tool", nil },
			CommandOutput: func(_ context.Context, name string, _ ...string) ([]byte, error) {
				return []byte(filepath.Base(name) + " version\n"), nil
			},
		},
	}
	if err := r.writeUserConfig(UserConfig{Token: "gsk_test", SubjectID: "ci"}); err != nil {
		t.Fatal(err)
	}
	if err := r.runRunnerDoctor(context.Background(), commandOptions{}); err != nil {
		t.Fatal(err)
	}
	want := "podman (rootless; keep-id); cgroup controllers not delegated: cpu (limits skipped; delegate via /etc/systemd/system/user@.service.d/delegate.conf)"
	if !strings.Contains(stdout.String(), want) {
		t.Fatalf("doctor output missing %q:\n%s", want, stdout.String())
	}
}

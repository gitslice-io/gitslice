package checkexec

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
)

func TestValidateRuntimePreference(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", "", false},
		{"auto", "", false},
		{" AUTO ", "", false},
		{"docker", "docker", false},
		{"Docker", "docker", false},
		{"podman", "podman", false},
		{" PODMAN ", "podman", false},
		{"container", "container", false},
		{" APPLE-CONTAINER ", "container", false},
		{"nerdctl", "", true},
	}
	for _, tc := range cases {
		got, err := ValidateRuntimePreference(tc.in)
		if (err != nil) != tc.wantErr {
			t.Fatalf("ValidateRuntimePreference(%q) err=%v, wantErr=%t", tc.in, err, tc.wantErr)
		}
		if got != tc.want {
			t.Fatalf("ValidateRuntimePreference(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func writeFakeRuntimeBin(t *testing.T, dir, name, script string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDetectRuntimePreferenceAndAvailableRuntimes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test requires unix")
	}
	binDir := t.TempDir()
	writeFakeRuntimeBin(t, binDir, "docker", "#!/bin/sh\necho '[\"name=seccomp\"]'\n")
	writeFakeRuntimeBin(t, binDir, "podman", "#!/bin/sh\necho 'true'\n")

	t.Setenv("PATH", binDir)
	forgetRuntime()
	t.Cleanup(forgetRuntime)

	// Default auto mode prefers docker, while DetectAvailableRuntimes reports both.
	t.Setenv(ContainerRuntimeEnv, "")
	rt := DetectRuntime(context.Background())
	if !rt.OK() || rt.Name != "docker" || rt.Rootless {
		t.Fatalf("auto DetectRuntime = %+v, want rootful docker", rt)
	}
	all := DetectAvailableRuntimes(context.Background())
	if len(all) != 2 || all[0].Name != "docker" || all[1].Name != "podman" || !all[1].Rootless {
		t.Fatalf("auto DetectAvailableRuntimes = %+v, want [docker, rootless podman]", all)
	}

	// Explicit podman override selects podman and narrows DetectAvailableRuntimes.
	t.Setenv(ContainerRuntimeEnv, "podman")
	rt = DetectRuntime(context.Background())
	if !rt.OK() || rt.Name != "podman" || !rt.Rootless {
		t.Fatalf("podman DetectRuntime = %+v, want rootless podman", rt)
	}
	all = DetectAvailableRuntimes(context.Background())
	if len(all) != 1 || all[0].Name != "podman" {
		t.Fatalf("podman DetectAvailableRuntimes = %+v, want [podman]", all)
	}

	// Invalid preference fails cleanly.
	t.Setenv(ContainerRuntimeEnv, "bogus")
	rt = DetectRuntime(context.Background())
	if rt.OK() || rt.Err == nil || !strings.Contains(rt.Err.Error(), "invalid container runtime") {
		t.Fatalf("invalid DetectRuntime = %+v, want invalid container runtime error", rt)
	}

	// Missing pinned runtime fails instead of falling back to docker.
	onlyDockerDir := t.TempDir()
	writeFakeRuntimeBin(t, onlyDockerDir, "docker", "#!/bin/sh\necho '[\"name=seccomp\"]'\n")
	t.Setenv("PATH", onlyDockerDir)
	t.Setenv(ContainerRuntimeEnv, "podman")
	forgetRuntime()
	rt = DetectRuntime(context.Background())
	if rt.OK() || rt.Err == nil || !strings.Contains(rt.Err.Error(), ContainerRuntimeEnv+"=podman") {
		t.Fatalf("missing pinned podman DetectRuntime = %+v, want error mentioning %s=podman", rt, ContainerRuntimeEnv)
	}
}

func TestPodmanClientEnvRegistriesFallback(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", dir)

	// Host registries.conf with only commented-out unqualified-search-registries triggers fallback.
	emptyConf := filepath.Join(dir, "empty-registries.conf")
	if err := os.WriteFile(emptyConf, []byte("# unqualified-search-registries = [\"docker.io\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := podmanClientEnvWithPaths([]string{"PATH=/usr/bin"}, []string{emptyConf})
	confPath := ""
	for _, entry := range env {
		if v, ok := strings.CutPrefix(entry, "CONTAINERS_REGISTRIES_CONF="); ok {
			confPath = v
		}
	}
	if confPath == "" {
		t.Fatalf("expected fallback CONTAINERS_REGISTRIES_CONF in %v", env)
	}
	data, err := os.ReadFile(confPath)
	if err != nil {
		t.Fatalf("read fallback registries.conf: %v", err)
	}
	if !strings.Contains(string(data), `unqualified-search-registries = ["docker.io"]`) {
		t.Fatalf("fallback registries.conf = %q", string(data))
	}

	// Host registries.conf with an active unqualified-search-registries is left untouched.
	activeConf := filepath.Join(dir, "active-registries.conf")
	if err := os.WriteFile(activeConf, []byte("unqualified-search-registries = [\"quay.io\", \"docker.io\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env = podmanClientEnvWithPaths([]string{"PATH=/usr/bin"}, []string{activeConf})
	for _, entry := range env {
		if strings.HasPrefix(entry, "CONTAINERS_REGISTRIES_CONF=") {
			t.Fatalf("should not inject CONTAINERS_REGISTRIES_CONF when host config already sets unqualified-search-registries: %v", env)
		}
	}

	// Explicit caller CONTAINERS_REGISTRIES_CONF is preserved untouched.
	env = podmanClientEnvWithPaths([]string{"PATH=/usr/bin", "CONTAINERS_REGISTRIES_CONF=/custom/reg.conf"}, []string{emptyConf})
	count := 0
	for _, entry := range env {
		if strings.HasPrefix(entry, "CONTAINERS_REGISTRIES_CONF=") {
			count++
			if entry != "CONTAINERS_REGISTRIES_CONF=/custom/reg.conf" {
				t.Fatalf("unexpected CONTAINERS_REGISTRIES_CONF = %q", entry)
			}
		}
	}
	if count != 1 {
		t.Fatalf("CONTAINERS_REGISTRIES_CONF count = %d, want 1", count)
	}
}

func TestProbePodmanCNIDetection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test requires unix")
	}

	// Podman 3.x: Host.NetworkBackend template field does not exist -> CNI.
	dirV3 := t.TempDir()
	binV3 := writeFakeRuntimeBin(t, dirV3, "podman", `#!/bin/sh
if [ "$3" = "{{.Host.NetworkBackend}}" ]; then
  echo "Error: template: info:1:7: executing \"info\" at <.Host.NetworkBackend>: can't evaluate field NetworkBackend in type *define.HostInfo" >&2
  exit 125
fi
echo "true"
`)
	rt := probeRuntime(context.Background(), "podman", binV3)
	if !rt.OK() || !rt.Rootless || !rt.PodmanCNI {
		t.Fatalf("podman 3.x probeRuntime = %+v, want OK rootless PodmanCNI=true", rt)
	}

	// Podman 4.x with explicit CNI backend -> CNI.
	dirCNI := t.TempDir()
	binCNI := writeFakeRuntimeBin(t, dirCNI, "podman", `#!/bin/sh
if [ "$3" = "{{.Host.NetworkBackend}}" ]; then
  echo "cni"
  exit 0
fi
echo "true"
`)
	rt = probeRuntime(context.Background(), "podman", binCNI)
	if !rt.OK() || !rt.Rootless || !rt.PodmanCNI {
		t.Fatalf("podman cni probeRuntime = %+v, want OK rootless PodmanCNI=true", rt)
	}

	// Podman 4.x/5.x with netavark -> PodmanCNI=false.
	dirNetavark := t.TempDir()
	binNetavark := writeFakeRuntimeBin(t, dirNetavark, "podman", `#!/bin/sh
if [ "$3" = "{{.Host.NetworkBackend}}" ]; then
  echo "netavark"
  exit 0
fi
echo "true"
`)
	rt = probeRuntime(context.Background(), "podman", binNetavark)
	if !rt.OK() || !rt.Rootless || rt.PodmanCNI {
		t.Fatalf("podman netavark probeRuntime = %+v, want OK rootless PodmanCNI=false", rt)
	}
}

func TestAppleContainerRuntimeProbeAndArgs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test requires unix")
	}

	// Running Apple container apiserver is detected via `container system status`.
	dir := t.TempDir()
	bin := writeFakeRuntimeBin(t, dir, "container", `#!/bin/sh
if [ "$1" = "system" ] && [ "$2" = "status" ]; then
  echo "apiserver is running"
  exit 0
fi
exit 1
`)
	t.Setenv("PATH", dir)
	t.Setenv(ContainerRuntimeEnv, "")
	forgetRuntime()
	t.Cleanup(forgetRuntime)

	rt := DetectRuntime(context.Background())
	if !rt.OK() || !rt.IsAppleContainer() || rt.Path != bin {
		t.Fatalf("DetectRuntime(apple container) = %+v, want OK Apple container", rt)
	}
	if args := userArgs(rt); len(args) != 0 {
		t.Fatalf("userArgs(apple container) = %v, want empty", args)
	}
	if tmpfs := workspaceStageTmpfs(rt, nil); tmpfs != "" {
		t.Fatalf("workspaceStageTmpfs(apple container) = %q, want empty", tmpfs)
	}

	runArgs, err := containerRunArgs("/tmp/ws", "golang:1.24", "gitslice-run-abc", workflowspec.ExecSpec{
		Name:       "unit",
		Image:      "golang:1.24",
		WorkingDir: "app",
		Run:        "go test ./...",
		Memory:     "2g",
		CPUs:       "2",
		Network:    false,
	}, containerRun{appleContainer: true, envFile: "/tmp/env"})
	if err != nil {
		t.Fatalf("containerRunArgs(apple container) err = %v", err)
	}
	joined := strings.Join(runArgs, " ")
	wantSubstrs := []string{
		"run --rm --name gitslice-run-abc",
		"--cap-drop ALL",
		"--memory 2g",
		"--cpus 2",
		"-v /tmp/ws:/workspace",
		"-w /workspace/app",
		"--network none",
		"--env-file /tmp/env",
		"golang:1.24 sh -c " + containerShellBootstrap + " gitslice-run go test ./...",
	}
	if arch := AppleContainerArch(); arch != "" {
		wantSubstrs = append(wantSubstrs, "--arch "+arch)
	}
	for _, want := range wantSubstrs {
		if !strings.Contains(joined, want) {
			t.Errorf("appleContainerRunArgs missing %q:\n%s", want, joined)
		}
	}
	for _, forbid := range []string{"--security-opt", "--pids-limit", "--tmpfs", "--userns"} {
		if strings.Contains(joined, forbid) {
			t.Errorf("appleContainerRunArgs unexpectedly included Docker-only flag %q:\n%s", forbid, joined)
		}
	}

	// Unsupported host arch omits --arch while keeping --cap-drop ALL.
	origArch := runtimeGOARCH
	runtimeGOARCH = "riscv64"
	t.Cleanup(func() { runtimeGOARCH = origArch })
	noArchArgs, err := containerRunArgs("/tmp/ws", "golang:1.24", "gitslice-run-abc", workflowspec.ExecSpec{
		Name:   "unit",
		Image:  "golang:1.24",
		Run:    "true",
		Memory: "2g",
		CPUs:   "2",
	}, containerRun{appleContainer: true})
	if err != nil {
		t.Fatalf("containerRunArgs(apple container, unsupported arch) err = %v", err)
	}
	noArchJoined := strings.Join(noArchArgs, " ")
	if strings.Contains(noArchJoined, "--arch") {
		t.Errorf("appleContainerRunArgs unexpectedly included --arch for unsupported arch:\n%s", noArchJoined)
	}
	if !strings.Contains(noArchJoined, "--cap-drop ALL") {
		t.Errorf("appleContainerRunArgs missing --cap-drop ALL:\n%s", noArchJoined)
	}
	runtimeGOARCH = origArch

	// Stopped apiserver returns an actionable error mentioning container system start.
	stoppedDir := t.TempDir()
	stoppedBin := writeFakeRuntimeBin(t, stoppedDir, "container", "#!/bin/sh\necho 'apiserver is not running'\nexit 1\n")
	stopped := probeRuntime(context.Background(), AppleContainerRuntimeName, stoppedBin)
	if stopped.OK() || stopped.Err == nil || !strings.Contains(stopped.Err.Error(), "container system start") {
		t.Fatalf("stopped Apple container probe = %+v, want error hinting container system start", stopped)
	}

	// Multi-container services cleanly report Unrunnable under Apple container.
	_, _, svcRes, svcErr := startServices(context.Background(), rt, workflowspec.ExecSpec{
		Name:     "e2e",
		Image:    "golang:1.24",
		Services: []workflowspec.ExecServiceSpec{{Name: "postgres", Image: "postgres:16"}},
	})
	if svcErr != nil || svcRes == nil || !svcRes.Unrunnable {
		t.Fatalf("startServices(apple container) = (%+v, %v), want Unrunnable result", svcRes, svcErr)
	}
}

func TestAppleContainerArch(t *testing.T) {
	origArch := runtimeGOARCH
	t.Cleanup(func() { runtimeGOARCH = origArch })

	cases := []struct {
		goarch string
		want   string
	}{
		{"arm64", "arm64"},
		{"amd64", "amd64"},
		{"386", ""},
		{"riscv64", ""},
		{"", ""},
	}
	for _, tc := range cases {
		runtimeGOARCH = tc.goarch
		if got := AppleContainerArch(); got != tc.want {
			t.Errorf("AppleContainerArch() with GOARCH=%q = %q, want %q", tc.goarch, got, tc.want)
		}
	}
}

func TestDetectRuntimeForPreferenceAndAgentSandboxRuntime(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test requires unix")
	}
	origOS, origArch := runtimeGOOS, runtimeGOARCH
	t.Cleanup(func() {
		runtimeGOOS = origOS
		runtimeGOARCH = origArch
	})

	binDir := t.TempDir()
	writeFakeRuntimeBin(t, binDir, "docker", "#!/bin/sh\necho '[\"name=seccomp\"]'\n")
	writeFakeRuntimeBin(t, binDir, "podman", "#!/bin/sh\necho 'true'\n")
	writeFakeRuntimeBin(t, binDir, "container", `#!/bin/sh
if [ "$1" = "system" ] && [ "$2" = "status" ]; then
  echo "apiserver is running"
  exit 0
fi
exit 1
`)
	t.Setenv("PATH", binDir)
	forgetRuntime()
	t.Cleanup(forgetRuntime)

	// On darwin/arm64: DetectRuntimeForPreference auto prefers docker,
	// while DetectAgentSandboxRuntime auto prefers Apple container.
	runtimeGOOS, runtimeGOARCH = "darwin", "arm64"
	if rt := DetectRuntimeForPreference(context.Background(), "auto"); !rt.OK() || rt.Name != "docker" {
		t.Fatalf("darwin/arm64 DetectRuntimeForPreference(auto) = %+v, want docker", rt)
	}
	if rt := DetectRuntimeForPreference(context.Background(), "apple-container"); !rt.OK() || !rt.IsAppleContainer() {
		t.Fatalf("DetectRuntimeForPreference(apple-container) = %+v, want container", rt)
	}
	if rt := DetectRuntimeForPreference(context.Background(), "invalid"); rt.OK() || rt.Err == nil {
		t.Fatalf("DetectRuntimeForPreference(invalid) = %+v, want error", rt)
	}

	if rt := DetectAgentSandboxRuntime(context.Background(), ""); !rt.OK() || !rt.IsAppleContainer() {
		t.Fatalf("darwin/arm64 DetectAgentSandboxRuntime('') = %+v, want Apple container", rt)
	}
	if rt := DetectAgentSandboxRuntime(context.Background(), "auto"); !rt.OK() || !rt.IsAppleContainer() {
		t.Fatalf("darwin/arm64 DetectAgentSandboxRuntime(auto) = %+v, want Apple container", rt)
	}
	if rt := DetectAgentSandboxRuntime(context.Background(), "docker"); !rt.OK() || rt.Name != "docker" {
		t.Fatalf("darwin/arm64 DetectAgentSandboxRuntime(docker) = %+v, want docker", rt)
	}
	if rt := DetectAgentSandboxRuntime(context.Background(), "podman"); !rt.OK() || rt.Name != "podman" {
		t.Fatalf("darwin/arm64 DetectAgentSandboxRuntime(podman) = %+v, want podman", rt)
	}
	if rt := DetectAgentSandboxRuntime(context.Background(), "bogus"); rt.OK() || rt.Err == nil {
		t.Fatalf("DetectAgentSandboxRuntime(bogus) = %+v, want error", rt)
	}

	// On linux/amd64, linux/arm64, and darwin/amd64: DetectAgentSandboxRuntime auto prefers docker -> podman -> container.
	for _, platform := range [][2]string{{"linux", "amd64"}, {"linux", "arm64"}, {"darwin", "amd64"}} {
		runtimeGOOS, runtimeGOARCH = platform[0], platform[1]
		if rt := DetectAgentSandboxRuntime(context.Background(), "auto"); !rt.OK() || rt.Name != "docker" {
			t.Fatalf("%s/%s DetectAgentSandboxRuntime(auto) = %+v, want docker", platform[0], platform[1], rt)
		}
		if rt := DetectAgentSandboxRuntime(context.Background(), "container"); !rt.OK() || !rt.IsAppleContainer() {
			t.Fatalf("%s/%s DetectAgentSandboxRuntime(container) = %+v, want container", platform[0], platform[1], rt)
		}
	}

	// On darwin/arm64, if Apple container is stopped, DetectAgentSandboxRuntime(auto) falls back to docker.
	fallbackDir := t.TempDir()
	writeFakeRuntimeBin(t, fallbackDir, "container", "#!/bin/sh\necho 'apiserver is not running'\nexit 1\n")
	writeFakeRuntimeBin(t, fallbackDir, "docker", "#!/bin/sh\necho '[\"name=seccomp\"]'\n")
	t.Setenv("PATH", fallbackDir)
	runtimeGOOS, runtimeGOARCH = "darwin", "arm64"
	if rt := DetectAgentSandboxRuntime(context.Background(), "auto"); !rt.OK() || rt.Name != "docker" {
		t.Fatalf("darwin/arm64 fallback DetectAgentSandboxRuntime(auto) = %+v, want docker", rt)
	}
	// Explicit missing runtime fails instead of falling back.
	if rt := DetectAgentSandboxRuntime(context.Background(), "podman"); rt.OK() || rt.Err == nil || !strings.Contains(rt.Err.Error(), "not found on PATH") {
		t.Fatalf("missing pinned podman DetectAgentSandboxRuntime = %+v, want not found on PATH error", rt)
	}
}

func TestContainerEnvForRuntime(t *testing.T) {
	t.Setenv("BASH_ENV", "/tmp/evil.sh")
	t.Setenv("CHECKEXEC_SAFE_TEST_VAR", "ok")

	dockerEnv := ContainerEnvForRuntime(RuntimeInfo{Name: "docker", Path: "/usr/bin/docker"})
	foundSafe := false
	for _, entry := range dockerEnv {
		if strings.HasPrefix(entry, "BASH_ENV=") {
			t.Fatalf("ContainerEnvForRuntime leaked blocked host env %q", entry)
		}
		if entry == "CHECKEXEC_SAFE_TEST_VAR=ok" {
			foundSafe = true
		}
	}
	if !foundSafe {
		t.Fatalf("ContainerEnvForRuntime missing safe host env var")
	}

	// Podman runtime preserves explicit CONTAINERS_REGISTRIES_CONF.
	t.Setenv("CONTAINERS_REGISTRIES_CONF", "/custom/registries.conf")
	podmanEnv := ContainerEnvForRuntime(RuntimeInfo{Name: "podman", Path: "/usr/bin/podman"})
	foundConf := false
	for _, entry := range podmanEnv {
		if entry == "CONTAINERS_REGISTRIES_CONF=/custom/registries.conf" {
			foundConf = true
		}
	}
	if !foundConf {
		t.Fatalf("ContainerEnvForRuntime(podman) missing CONTAINERS_REGISTRIES_CONF")
	}
}

func TestDetectAvailableRuntimesTTLCacheAndNeedsHomeCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test requires unix")
	}
	dir := t.TempDir()
	infoCalls := filepath.Join(dir, "info.log")
	inspectCalls := filepath.Join(dir, "inspect.log")
	dockerBin := writeFakeRuntimeBin(t, dir, "docker", `#!/bin/sh
if [ "$1" = "info" ]; then
  echo call >> "`+infoCalls+`"
  echo '["name=seccomp"]'
  exit 0
fi
if [ "$1" = "image" ] && [ "$2" = "inspect" ]; then
  echo "$*" >> "`+inspectCalls+`"
  echo "HOME=/home/dev"
  exit 0
fi
exit 1
`)
	t.Setenv("PATH", dir)
	t.Setenv(ContainerRuntimeEnv, "")
	forgetRuntime()
	t.Cleanup(forgetRuntime)

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	origNow := runtimeNowFn
	runtimeNowFn = func() time.Time { return now }
	t.Cleanup(func() { runtimeNowFn = origNow })

	// Repeated calls within 5m TTL should probe docker info only once.
	for i := 0; i < 5; i++ {
		all := DetectAvailableRuntimes(context.Background())
		if len(all) != 1 || all[0].Name != "docker" {
			t.Fatalf("call %d DetectAvailableRuntimes = %+v, want [docker]", i, all)
		}
	}
	raw, err := os.ReadFile(infoCalls)
	if err != nil {
		t.Fatal(err)
	}
	if count := len(strings.Fields(string(raw))); count != 1 {
		t.Fatalf("docker info calls within TTL = %d, want 1", count)
	}

	// Advancing past 5m TTL triggers a fresh probe.
	now = now.Add(availableRuntimesCacheTTL + time.Second)
	_ = DetectAvailableRuntimes(context.Background())
	raw, _ = os.ReadFile(infoCalls)
	if count := len(strings.Fields(string(raw))); count != 2 {
		t.Fatalf("docker info calls after TTL expiry = %d, want 2", count)
	}

	// Changing PATH invalidates cache immediately without forgetRuntime.
	dir2 := t.TempDir()
	writeFakeRuntimeBin(t, dir2, "podman", "#!/bin/sh\necho 'true'\n")
	t.Setenv("PATH", dir2)
	all := DetectAvailableRuntimes(context.Background())
	if len(all) != 1 || all[0].Name != "podman" {
		t.Fatalf("DetectAvailableRuntimes after PATH swap = %+v, want [podman]", all)
	}

	// needsHome caches image inspect results by (runtimePath, image).
	rt := RuntimeInfo{Name: "docker", Path: dockerBin, Rootless: false}
	if len(userArgs(rt)) > 0 {
		for i := 0; i < 4; i++ {
			if got := needsHome(context.Background(), rt, "golang:1.24"); got {
				t.Fatalf("needsHome(HOME=/home/dev) = true, want false")
			}
		}
		insRaw, err := os.ReadFile(inspectCalls)
		if err != nil {
			t.Fatal(err)
		}
		if count := len(strings.Split(strings.TrimSpace(string(insRaw)), "\n")); count != 1 {
			t.Fatalf("docker image inspect calls = %d, want 1 (cached)", count)
		}
	}
}

func TestUserArgsRootlessPodman(t *testing.T) {
	got := userArgs(RuntimeInfo{Name: "podman", Path: "/usr/bin/podman", Rootless: true})
	if uid, gid := os.Getuid(), os.Getgid(); uid > 0 {
		want := []string{"--userns=keep-id", "--user", fmt.Sprintf("%d:%d", uid, gid)}
		if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
			t.Fatalf("userArgs(rootless podman) = %v, want %v", got, want)
		}
	} else if len(got) != 1 || got[0] != "--userns=keep-id" {
		t.Fatalf("userArgs(rootless podman as root) = %v, want [--userns=keep-id]", got)
	}
}

package checkexec

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gitslice.io/gitslice/contracts/checks"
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

	runArgs, err := containerRunArgs("/tmp/ws", "golang:1.24", "gitslice-run-abc", checks.CheckSpec{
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
	for _, want := range []string{"run --rm --name gitslice-run-abc", "--memory 2g", "--cpus 2", "-v /tmp/ws:/workspace", "-w /workspace/app", "--network none", "--env-file /tmp/env", "golang:1.24 sh -c go test ./..."} {
		if !strings.Contains(joined, want) {
			t.Errorf("appleContainerRunArgs missing %q:\n%s", want, joined)
		}
	}
	for _, forbid := range []string{"--security-opt", "--cap-drop", "--pids-limit", "--tmpfs", "--userns"} {
		if strings.Contains(joined, forbid) {
			t.Errorf("appleContainerRunArgs unexpectedly included Docker-only flag %q:\n%s", forbid, joined)
		}
	}

	// Stopped apiserver returns an actionable error mentioning container system start.
	stoppedDir := t.TempDir()
	stoppedBin := writeFakeRuntimeBin(t, stoppedDir, "container", "#!/bin/sh\necho 'apiserver is not running'\nexit 1\n")
	stopped := probeRuntime(context.Background(), AppleContainerRuntimeName, stoppedBin)
	if stopped.OK() || stopped.Err == nil || !strings.Contains(stopped.Err.Error(), "container system start") {
		t.Fatalf("stopped Apple container probe = %+v, want error hinting container system start", stopped)
	}

	// Multi-container services cleanly report Unrunnable under Apple container.
	_, _, svcRes, svcErr := startServices(context.Background(), rt, checks.CheckSpec{
		Name:     "e2e",
		Image:    "golang:1.24",
		Services: []checks.ServiceSpec{{Name: "postgres", Image: "postgres:16"}},
	})
	if svcErr != nil || svcRes == nil || !svcRes.Unrunnable {
		t.Fatalf("startServices(apple container) = (%+v, %v), want Unrunnable result", svcRes, svcErr)
	}
}

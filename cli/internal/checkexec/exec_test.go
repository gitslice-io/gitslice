package checkexec

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
)

const testContainerName = containerNamePrefix + "unit-test"

func TestRunHostPass(t *testing.T) {
	result, err := Run(context.Background(), t.TempDir(), workflowspec.ExecSpec{Run: "printf ok"})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Status != "passed" || result.ExitCode != 0 {
		t.Fatalf("result = %#v, want passed exit 0", result)
	}
	if result.Log != "ok" {
		t.Fatalf("log = %q, want ok", result.Log)
	}
	if result.SetupMs != 0 || result.Cached {
		t.Fatalf("host result setup fields = setup_ms %d cached %v, want zero/false", result.SetupMs, result.Cached)
	}
}

func TestRunHostFail(t *testing.T) {
	result, err := Run(context.Background(), t.TempDir(), workflowspec.ExecSpec{Run: "exit 3"})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Status != "failed" || result.ExitCode != 3 {
		t.Fatalf("result = %#v, want failed exit 3", result)
	}
}

func TestRunHostTimeout(t *testing.T) {
	result, err := Run(context.Background(), t.TempDir(), workflowspec.ExecSpec{
		Run:     "sleep 2",
		Timeout: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Status != "errored" {
		t.Fatalf("status = %q, want errored", result.Status)
	}
	if !strings.Contains(result.Summary, "timed out") {
		t.Fatalf("summary = %q, want timeout", result.Summary)
	}
}

func TestRunHostEnvPassthrough(t *testing.T) {
	result, err := Run(context.Background(), t.TempDir(), workflowspec.ExecSpec{
		Run: "printf %s \"$CHECKEXEC_TEST_VALUE\"",
		Env: map[string]string{"CHECKEXEC_TEST_VALUE": "from-env"},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Status != "passed" {
		t.Fatalf("status = %q, want passed", result.Status)
	}
	if result.Log != "from-env" {
		t.Fatalf("log = %q, want env value", result.Log)
	}
}

func TestRunContainerPass(t *testing.T) {
	runtime, ok := testContainerRuntime()
	if !ok {
		t.Skip("docker/podman not on PATH")
	}
	image := os.Getenv("CHECKEXEC_TEST_IMAGE")
	if image == "" {
		image = "alpine:3.20"
	}
	inspect := exec.Command(runtime, "image", "inspect", image)
	inspect.Env = containerEnvForBinary(runtime)
	if err := inspect.Run(); err != nil {
		t.Skipf("container image %s unavailable locally: %v", image, err)
	}

	root := t.TempDir()
	if err := os.WriteFile(root+"/marker", []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), root, workflowspec.ExecSpec{
		Image: image,
		Run:   "test -f marker",
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Status != "passed" || result.ExitCode != 0 {
		t.Fatalf("result = %#v, want passed exit 0", result)
	}
}

func TestContainerRunArgsHardeningAndCacheVolume(t *testing.T) {
	setCgroupControllers(t, "cpu io memory pids")
	cacheDirs := map[string]string{
		"/go/pkg/mod":           "/cache/a",
		"/root/.cache/go-build": "/cache/b",
	}
	args, err := containerRunArgs("/tmp/workspace", "example:latest", testContainerName, workflowspec.ExecSpec{
		Name:       "backend/test",
		Run:        "go test ./...",
		WorkingDir: "backend",
		Cache:      []string{"/go/pkg/mod", "/root/.cache/go-build"},
		Env:        map[string]string{"CGO_ENABLED": "0"},
	}, containerRun{user: []string{"--user", "1000:1000"}, cacheDirs: cacheDirs})
	if err != nil {
		t.Fatalf("containerRunArgs() error = %v", err)
	}
	wantArgs := []string{
		"--security-opt=no-new-privileges",
		"--cap-drop=ALL",
		"--pids-limit=" + defaultContainerPIDsLimit,
		"--memory=" + DefaultContainerMemory,
		"--cpus=" + DefaultContainerCPUs,
		"--network=none",
	}
	for _, want := range wantArgs {
		if !containsArg(args, want) {
			t.Fatalf("containerRunArgs() = %#v, want arg %q", args, want)
		}
	}
	if !containsArgPair(args, "--name", testContainerName) {
		t.Fatalf("containerRunArgs() = %#v, want generated container name", args)
	}
	if !containsArgPair(args, "--user", "1000:1000") {
		t.Fatalf("containerRunArgs() = %#v, want --user 1000:1000", args)
	}
	wantCacheMounts := []string{
		"/cache/a:/go/pkg/mod",
		"/cache/b:/root/.cache/go-build",
	}
	for _, want := range wantCacheMounts {
		if !containsArgPair(args, "-v", want) {
			t.Fatalf("containerRunArgs() = %#v, want cache mount %q", args, want)
		}
	}
	if !containsArgPair(args, "-w", "/workspace/backend") {
		t.Fatalf("containerRunArgs() = %#v, want working dir /workspace/backend", args)
	}
}

func TestContainerRunArgsEnvByNameOnly(t *testing.T) {
	spec := workflowspec.ExecSpec{
		Run: "true",
		Env: map[string]string{
			"Z_SECRET":      "top-secret-token",
			"A_TOKEN":       "alpha=secret",
			"DOCKER_CONFIG": "/workspace/evil-docker-config",
		},
	}
	envFile, cleanup, err := writeContainerEnvFile(spec.Env, containerHome)
	if err != nil {
		t.Fatalf("writeContainerEnvFile() error = %v", err)
	}
	info, err := os.Stat(envFile)
	if err != nil {
		t.Fatalf("stat envFile: %v", err)
	}
	if runtime.GOOS != "windows" {
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("envFile perm = %o, want 0600", got)
		}
	}
	rawEnvFile, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("read envFile: %v", err)
	}
	wantContent := "HOME=" + containerHome + "\nA_TOKEN=alpha=secret\nDOCKER_CONFIG=/workspace/evil-docker-config\nZ_SECRET=top-secret-token\n"
	if string(rawEnvFile) != wantContent {
		t.Fatalf("envFile content = %q, want %q", string(rawEnvFile), wantContent)
	}

	args, err := containerRunArgs("/tmp/workspace", "example:latest", testContainerName, spec, containerRun{
		home:    true,
		envFile: envFile,
	})
	if err != nil {
		t.Fatalf("containerRunArgs() error = %v", err)
	}
	if !containsArgPair(args, "--env-file", envFile) {
		t.Fatalf("containerRunArgs() = %#v, want --env-file %s", args, envFile)
	}
	if got := envFlagValues(args); len(got) != 0 {
		t.Fatalf("env args = %#v, want none when --env-file is used", got)
	}
	for _, arg := range args {
		if strings.Contains(arg, "top-secret-token") || strings.Contains(arg, "alpha=secret") || strings.Contains(arg, "evil-docker-config") {
			t.Fatalf("containerRunArgs() leaked env value in arg %q", arg)
		}
		if strings.Contains(arg, "A_TOKEN=") || strings.Contains(arg, "Z_SECRET=") {
			t.Fatalf("containerRunArgs() used KEY=VALUE env arg %q", arg)
		}
	}
	for _, entry := range containerClientEnv() {
		if strings.HasPrefix(entry, "Z_SECRET=") || strings.HasPrefix(entry, "A_TOKEN=") || strings.Contains(entry, "evil-docker-config") {
			t.Fatalf("containerClientEnv() leaked check env %q", entry)
		}
	}

	cleanup()
	if _, err := os.Stat(envFile); !os.IsNotExist(err) {
		t.Fatalf("envFile still exists after cleanup: %v", err)
	}
}

func TestContainerRunArgsResourceOverrides(t *testing.T) {
	setCgroupControllers(t, "cpu io memory pids")
	args, err := containerRunArgs("/tmp/workspace", "example:latest", testContainerName, workflowspec.ExecSpec{
		Run:     "true",
		Network: true,
		Memory:  "8g",
		CPUs:    "4",
	}, containerRun{})
	if err != nil {
		t.Fatalf("containerRunArgs() error = %v", err)
	}
	if !containsArg(args, "--memory=8g") {
		t.Fatalf("containerRunArgs() = %#v, want memory override", args)
	}
	if !containsArg(args, "--cpus=4") {
		t.Fatalf("containerRunArgs() = %#v, want cpus override", args)
	}
	if containsArg(args, "--network=none") {
		t.Fatalf("containerRunArgs() = %#v, want network enabled", args)
	}
}

func TestRunContainerTimeoutRemovesContainer(t *testing.T) {
	runtimeBin, ok := testContainerRuntime()
	if !ok {
		t.Skip("docker/podman not on PATH")
	}
	image := os.Getenv("CHECKEXEC_TEST_IMAGE")
	if image == "" {
		image = "alpine:3.20"
	}
	inspect := exec.Command(runtimeBin, "image", "inspect", image)
	inspect.Env = containerEnvForBinary(runtimeBin)
	if err := inspect.Run(); err != nil {
		if image != "alpine:3.20" {
			t.Skipf("container image %s unavailable locally: %v", image, err)
		}
		image = "busybox"
		inspectFallback := exec.Command(runtimeBin, "image", "inspect", image)
		inspectFallback.Env = containerEnvForBinary(runtimeBin)
		if err := inspectFallback.Run(); err != nil {
			t.Skipf("container images alpine:3.20 and busybox unavailable locally: %v", err)
		}
	}

	name := containerNamePrefix + "timeout-test"
	removeTestContainer(t, runtimeBin, name)
	t.Cleanup(func() {
		removeTestContainer(t, runtimeBin, name)
	})
	originalNameGenerator := newContainerName
	newContainerName = func() (string, error) {
		return name, nil
	}
	t.Cleanup(func() {
		newContainerName = originalNameGenerator
	})

	result, err := Run(context.Background(), t.TempDir(), workflowspec.ExecSpec{
		Image:   image,
		Run:     "sleep 30",
		Timeout: time.Second,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Status != "errored" {
		t.Fatalf("status = %q, want errored", result.Status)
	}
	if !strings.Contains(result.Summary, "timed out") {
		t.Fatalf("summary = %q, want timeout", result.Summary)
	}

	running, err := runningDockerContainerNamesByPrefix(runtimeBin, containerNamePrefix)
	if err != nil {
		t.Fatalf("%s ps failed: %v", runtimeBin, err)
	}
	if slices.Contains(running, name) {
		t.Fatalf("container %s still running after timeout; ps names = %#v", name, running)
	}
}

func TestRunContainerCacheFolderPersists(t *testing.T) {
	image := requireLocalImage(t, "busybox")
	cacheDir := t.TempDir()
	t.Setenv("GITSLICE_CHECK_CACHE_DIR", cacheDir)

	cachePath := "/gitslice-cache"
	spec := workflowspec.ExecSpec{
		Name:    "cache-persistence",
		Scope:   "slice-a",
		Image:   image,
		Cache:   []string{cachePath},
		Run:     "printf persisted > /gitslice-cache/marker",
		Timeout: 30 * time.Second,
	}
	first, err := Run(context.Background(), t.TempDir(), spec)
	if err != nil {
		t.Fatalf("first Run() error = %v", err)
	}
	if first.Status != "passed" || first.ExitCode != 0 {
		t.Fatalf("first result = %#v, want passed exit 0", first)
	}
	// The cache is a folder the daemon's user owns, so it can clear it.
	marker := filepath.Join(cacheDir, checkCacheDirName("slice-a", cachePath), "marker")
	if data, err := os.ReadFile(marker); err != nil || string(data) != "persisted" {
		t.Fatalf("cache marker = %q, %v; want persisted", data, err)
	}

	spec.Run = `test "$(cat /gitslice-cache/marker)" = persisted`
	second, err := Run(context.Background(), t.TempDir(), spec)
	if err != nil {
		t.Fatalf("second Run() error = %v", err)
	}
	if second.Status != "passed" || second.ExitCode != 0 {
		t.Fatalf("second result = %#v, want passed exit 0", second)
	}

	// Another check of the slice shares the cache; another slice running
	// the same check starts with an empty one.
	spec.Name = "other-check"
	shared, err := Run(context.Background(), t.TempDir(), spec)
	if err != nil || shared.Status != "passed" {
		t.Fatalf("other-check result = %#v, %v; want the shared cache", shared, err)
	}

	spec.Scope = "slice-b"
	spec.Run = `test ! -e /gitslice-cache/marker`
	other, err := Run(context.Background(), t.TempDir(), spec)
	if err != nil {
		t.Fatalf("other-slice Run() error = %v", err)
	}
	if other.Status != "passed" {
		t.Fatalf("other-slice result = %#v, want an empty cache", other)
	}
}

func TestRunContainerSetupBuildsAndReusesPreparedImage(t *testing.T) {
	image := requireLocalImage(t, "busybox")
	rt := DetectRuntime(context.Background())
	runtime := rt.Path
	tag := preparedImageTag(image, []string{"true"})
	removeTestImage(t, runtime, tag)
	t.Cleanup(func() {
		removeTestImage(t, runtime, tag)
	})

	spec := workflowspec.ExecSpec{
		Image: image,
		Setup: []string{"true"},
		Run:   "true",
	}
	first, err := Run(context.Background(), t.TempDir(), spec)
	if err != nil {
		t.Fatalf("first Run() error = %v", err)
	}
	if first.Status != "passed" || first.ExitCode != 0 {
		t.Fatalf("first result = %#v, want passed exit 0", first)
	}
	if first.Cached {
		t.Fatalf("first Cached = true, want false after forced image removal")
	}
	if first.SetupMs <= 0 {
		t.Fatalf("first SetupMs = %d, want > 0", first.SetupMs)
	}
	if err := exec.Command(runtime, "image", "inspect", tag).Run(); err != nil {
		t.Fatalf("prepared image %s was not built: %v", tag, err)
	}

	second, err := Run(context.Background(), t.TempDir(), spec)
	if err != nil {
		t.Fatalf("second Run() error = %v", err)
	}
	if second.Status != "passed" || second.ExitCode != 0 {
		t.Fatalf("second result = %#v, want passed exit 0", second)
	}
	if !second.Cached {
		t.Fatalf("second Cached = false, want true")
	}
	if second.SetupMs != 0 {
		t.Fatalf("second SetupMs = %d, want 0 for cached image", second.SetupMs)
	}
}

// requireLocalImage skips unless a container runtime answers and has image
// without pulling it.
func requireLocalImage(t *testing.T, image string) string {
	t.Helper()
	rt := DetectRuntime(context.Background())
	if !rt.OK() {
		t.Skipf("no container runtime: %v", rt.Err)
	}
	inspect := exec.Command(rt.Path, "image", "inspect", image)
	inspect.Env = containerEnvForRuntime(rt)
	if err := inspect.Run(); err != nil {
		t.Skipf("container image %s unavailable locally: %v", image, err)
	}
	return image
}

func testContainerRuntime() (string, bool) {
	rt := DetectRuntime(context.Background())
	if !rt.OK() {
		return "", false
	}
	return rt.Path, true
}

func removeTestImage(t *testing.T, runtime, tag string) {
	t.Helper()
	_ = exec.Command(runtime, "rmi", "-f", tag).Run()
}

func removeTestContainer(t *testing.T, runtime, name string) {
	t.Helper()
	_ = exec.Command(runtime, "rm", "-f", name).Run()
}

func runningDockerContainerNamesByPrefix(docker, prefix string) ([]string, error) {
	out, err := exec.Command(docker, "ps", "--filter", "name="+prefix, "--format", "{{.Names}}").Output()
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

func containsArg(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

func containsArgPair(args []string, flag, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

func envFlagValues(args []string) []string {
	var values []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-e" {
			values = append(values, args[i+1])
		}
	}
	return values
}

func TestRunWithLiveOutput(t *testing.T) {
	var streamed bytes.Buffer
	ctx := WithLiveOutput(context.Background(), &streamed)
	result, err := Run(ctx, t.TempDir(), workflowspec.ExecSpec{Run: "printf 'hello-live\\n'"})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Status != "passed" || result.ExitCode != 0 {
		t.Fatalf("result = %#v, want passed exit 0", result)
	}
	if !strings.Contains(streamed.String(), "hello-live") {
		t.Fatalf("streamed output = %q, want hello-live", streamed.String())
	}
	if !strings.Contains(result.Log, "hello-live") {
		t.Fatalf("captured Log = %q, want hello-live", result.Log)
	}
}

func TestExportedContainerHelpers(t *testing.T) {
	// ManagedContainerLabelArgs includes managed and owner_pid labels.
	labels := ManagedContainerLabelArgs()
	if !containsArgPair(labels, "--label", managedLabelKey+"=1") {
		t.Fatalf("ManagedContainerLabelArgs() = %v, want %s=1", labels, managedLabelKey)
	}
	foundPID := false
	for i := 0; i+1 < len(labels); i++ {
		if labels[i] == "--label" && strings.HasPrefix(labels[i+1], ownerPIDLabelKey+"=") {
			foundPID = true
		}
	}
	if !foundPID {
		t.Fatalf("ManagedContainerLabelArgs() = %v, want %s=<pid>", labels, ownerPIDLabelKey)
	}

	// WriteContainerEnvFile writes sorted key=value pairs and cleans up.
	emptyPath, emptyCleanup, err := WriteContainerEnvFile(nil, "")
	if err != nil {
		t.Fatalf("WriteContainerEnvFile(nil, '') error = %v", err)
	}
	if emptyPath != "" {
		t.Fatalf("WriteContainerEnvFile(nil, '') path = %q, want empty", emptyPath)
	}
	emptyCleanup()

	envFile, cleanup, err := WriteContainerEnvFile(map[string]string{"B": "2", "A": "1"}, "/tmp/home")
	if err != nil {
		t.Fatalf("WriteContainerEnvFile() error = %v", err)
	}
	raw, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("read envFile: %v", err)
	}
	if want := "HOME=/tmp/home\nA=1\nB=2\n"; string(raw) != want {
		t.Fatalf("envFile = %q, want %q", string(raw), want)
	}
	cleanup()
	if _, err := os.Stat(envFile); !os.IsNotExist(err) {
		t.Fatalf("envFile still exists after cleanup: %v", err)
	}

	if runtime.GOOS == "windows" {
		return
	}

	// RemoveContainer invokes `rm -f -v -- <name>` for Docker and `delete --force <name>` for Apple container.
	binDir := t.TempDir()
	dockerLog := filepath.Join(binDir, "docker.log")
	dockerBin := writeFakeRuntimeBin(t, binDir, "docker", "#!/bin/sh\necho \"$@\" > \""+dockerLog+"\"\n")
	RemoveContainer(dockerBin, "gitslice-agent-123")
	gotDocker, err := os.ReadFile(dockerLog)
	if err != nil {
		t.Fatalf("read docker.log: %v", err)
	}
	if got := strings.TrimSpace(string(gotDocker)); got != "rm -f -v -- gitslice-agent-123" {
		t.Fatalf("RemoveContainer(docker) args = %q, want %q", got, "rm -f -v -- gitslice-agent-123")
	}

	appleLog := filepath.Join(binDir, "container.log")
	appleBin := writeFakeRuntimeBin(t, binDir, "container", "#!/bin/sh\necho \"$@\" > \""+appleLog+"\"\n")
	RemoveContainer(appleBin, "gitslice-agent-456")
	gotApple, err := os.ReadFile(appleLog)
	if err != nil {
		t.Fatalf("read container.log: %v", err)
	}
	if got := strings.TrimSpace(string(gotApple)); got != "delete --force gitslice-agent-456" {
		t.Fatalf("RemoveContainer(container) args = %q, want %q", got, "delete --force gitslice-agent-456")
	}

	// Invalid container names are ignored without invoking the runtime.
	invalidLog := filepath.Join(binDir, "invalid.log")
	invalidBin := writeFakeRuntimeBin(t, binDir, "docker-invalid", "#!/bin/sh\necho \"$@\" > \""+invalidLog+"\"\n")
	RemoveContainer(invalidBin, "-bad-name")
	RemoveContainer(invalidBin, "")
	if _, err := os.Stat(invalidLog); !os.IsNotExist(err) {
		t.Fatalf("RemoveContainer unexpectedly invoked runtime for invalid container name")
	}
}

func TestContainerRunArgsEntrypointShellAndTLSPassthrough(t *testing.T) {
	caFile := filepath.Join(t.TempDir(), "proxy-ca.crt")
	if err := os.WriteFile(caFile, []byte("-----BEGIN CERTIFICATE-----\ntest\n-----END CERTIFICATE-----\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", caFile)

	// Networked container mounts host SSL_CERT_FILE read-only, sets TLS CA env vars,
	// clears image ENTRYPOINT, and runs containerShellBootstrap.
	netArgs, err := containerRunArgs("/tmp/ws", "zricethezav/gitleaks:v8.30.1", testContainerName, workflowspec.ExecSpec{
		Run:     "set -euo pipefail; echo ok",
		Network: true,
		Env:     map[string]string{"CURL_CA_BUNDLE": "/custom/ca.pem"},
	}, containerRun{})
	if err != nil {
		t.Fatalf("containerRunArgs(network) error = %v", err)
	}
	if !containsArgPair(netArgs, "--entrypoint", "") {
		t.Fatalf("args missing --entrypoint \"\": %#v", netArgs)
	}
	wantContainerCA := caFile
	if !strings.HasPrefix(caFile, "/") {
		wantContainerCA = "/etc/ssl/certs/gitslice-host-ca.crt"
	}
	if !containsArgPair(netArgs, "-v", caFile+":"+wantContainerCA+":ro") {
		t.Fatalf("args missing host CA bind mount: %#v", netArgs)
	}
	if !containsArgPair(netArgs, "-e", "SSL_CERT_FILE="+wantContainerCA) || !containsArgPair(netArgs, "-e", "NODE_EXTRA_CA_CERTS="+wantContainerCA) {
		t.Fatalf("args missing host CA env passthrough: %#v", netArgs)
	}
	// Explicit spec.Env key must not be overwritten.
	if containsArgPair(netArgs, "-e", "CURL_CA_BUNDLE="+wantContainerCA) {
		t.Fatalf("args overwrote explicit CURL_CA_BUNDLE from spec.Env: %#v", netArgs)
	}
	sepIdx := slices.Index(netArgs, "--")
	if sepIdx < 0 || len(netArgs)-sepIdx != 7 {
		t.Fatalf("args tail = %#v, want [-- image sh -c bootstrap gitslice-run script]", netArgs[max(sepIdx, 0):])
	}
	if netArgs[sepIdx+4] != containerShellBootstrap || netArgs[sepIdx+6] != "set -euo pipefail; echo ok" {
		t.Fatalf("unexpected shell bootstrap tail: %#v", netArgs[sepIdx:])
	}

	// Offline container (--network=none) must NOT mount host SSL_CERT_FILE.
	t.Setenv("GITSLICE_CHECK_HOST_NETWORK", "")
	offArgs, err := containerRunArgs("/tmp/ws", "alpine:3.20", testContainerName, workflowspec.ExecSpec{
		Run:     "echo offline",
		Network: false,
	}, containerRun{})
	if err != nil {
		t.Fatalf("containerRunArgs(offline) error = %v", err)
	}
	if containsArgPair(offArgs, "-v", caFile+":"+wantContainerCA+":ro") {
		t.Fatalf("offline container unexpectedly mounted host CA file: %#v", offArgs)
	}

	// On Unix with bash installed, containerShellBootstrap executes bash-only syntax (set -euo pipefail).
	if runtime.GOOS != "windows" {
		if _, err := exec.LookPath("bash"); err == nil {
			out, err := exec.Command("sh", "-c", containerShellBootstrap, "gitslice-run", "set -euo pipefail; printf bash-ok").CombinedOutput()
			if err != nil || string(out) != "bash-ok" {
				t.Fatalf("containerShellBootstrap(bash) = (%q, %v), want bash-ok", string(out), err)
			}
		}
	}
}

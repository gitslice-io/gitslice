package checkexec

import (
	"os"
	"path/filepath"
	"testing"

	"gitslice.io/gitslice/contracts/workflowspec"
)

// setCgroupControllers points controller detection at a fixture file
// listing the named controllers (space-separated, as in
// /sys/fs/cgroup/cgroup.controllers), restoring the real paths when the
// test ends. Tests that assert limit flags are present must call it: on a
// host whose cgroup has no controllers the flags are skipped, and the
// assertions would fail against the live filesystem.
func setCgroupControllers(t *testing.T, controllers string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cgroup.controllers")
	if err := os.WriteFile(path, []byte(controllers), 0o644); err != nil {
		t.Fatal(err)
	}
	oldPath, oldRoot := cgroupControllersPath, cgroupV1Root
	cgroupControllersPath, cgroupV1Root = path, t.TempDir()
	t.Cleanup(func() {
		cgroupControllersPath, cgroupV1Root = oldPath, oldRoot
	})
}

func TestCgroupControllerAvailable(t *testing.T) {
	setCgroupControllers(t, "cpu io memory pids")
	for _, name := range []string{"cpu", "memory", "pids"} {
		if !cgroupControllerAvailable(name) {
			t.Fatalf("cgroupControllerAvailable(%q) = false, want true", name)
		}
	}
	if cgroupControllerAvailable("hugetlb") {
		t.Fatalf("cgroupControllerAvailable(%q) = true, want false", "hugetlb")
	}

	// A subset list: only the listed controllers are available.
	setCgroupControllers(t, "cpu memory")
	if !cgroupControllerAvailable("cpu") || !cgroupControllerAvailable("memory") {
		t.Fatal("want cpu and memory available")
	}
	if cgroupControllerAvailable("pids") {
		t.Fatal("want pids unavailable")
	}

	// An empty list: no controller is available.
	setCgroupControllers(t, "")
	for _, name := range []string{"cpu", "memory", "pids"} {
		if cgroupControllerAvailable(name) {
			t.Fatalf("cgroupControllerAvailable(%q) = true, want false on an empty list", name)
		}
	}
}

func TestCgroupControllerAvailableV1Fallback(t *testing.T) {
	// No v2 list; a v1 memory subsystem is present, pids is not.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "memory"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "memory", "memory.limit_in_bytes"), []byte("0"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldPath, oldRoot := cgroupControllersPath, cgroupV1Root
	cgroupControllersPath, cgroupV1Root = filepath.Join(root, "cgroup.controllers"), root
	t.Cleanup(func() {
		cgroupControllersPath, cgroupV1Root = oldPath, oldRoot
	})
	if !cgroupControllerAvailable("memory") {
		t.Fatal("want memory available via the v1 subsystem")
	}
	if cgroupControllerAvailable("pids") {
		t.Fatal("want pids unavailable without a v1 pids subsystem")
	}
}

func TestCgroupControllerAvailableWithoutCgroupfs(t *testing.T) {
	// Neither a v2 list nor a cgroup mount: assume available so the limits
	// stay on rather than silently dropping isolation on an unknown host.
	oldPath, oldRoot := cgroupControllersPath, cgroupV1Root
	cgroupControllersPath, cgroupV1Root = filepath.Join(t.TempDir(), "cgroup.controllers"), filepath.Join(t.TempDir(), "nocgroup")
	t.Cleanup(func() {
		cgroupControllersPath, cgroupV1Root = oldPath, oldRoot
	})
	for _, name := range []string{"cpu", "memory", "pids"} {
		if !cgroupControllerAvailable(name) {
			t.Fatalf("cgroupControllerAvailable(%q) = false, want true without a cgroup filesystem", name)
		}
	}
}

func TestContainerRunArgsSkipsUnavailableControllers(t *testing.T) {
	// Only the cpu controller is present: the cpu limit stays, the memory
	// and pids limits are dropped.
	setCgroupControllers(t, "cpu")
	args, err := containerRunArgs("/tmp/ws", "busybox", testContainerName, workflowspec.ExecSpec{Run: "true"}, containerRun{})
	if err != nil {
		t.Fatalf("containerRunArgs() error = %v", err)
	}
	if !containsArg(args, "--cpus="+DefaultContainerCPUs) {
		t.Fatalf("containerRunArgs() = %#v, want --cpus flag", args)
	}
	if containsArg(args, "--memory="+DefaultContainerMemory) {
		t.Fatalf("containerRunArgs() = %#v, want --memory skipped without a memory controller", args)
	}
	if containsArg(args, "--pids-limit="+defaultContainerPIDsLimit) {
		t.Fatalf("containerRunArgs() = %#v, want --pids-limit skipped without a pids controller", args)
	}

	// No controllers at all: no limit flag is passed.
	setCgroupControllers(t, "")
	args, err = containerRunArgs("/tmp/ws", "busybox", testContainerName, workflowspec.ExecSpec{Run: "true"}, containerRun{})
	if err != nil {
		t.Fatalf("containerRunArgs() error = %v", err)
	}
	for _, want := range []string{"--cpus=" + DefaultContainerCPUs, "--memory=" + DefaultContainerMemory, "--pids-limit=" + defaultContainerPIDsLimit} {
		if containsArg(args, want) {
			t.Fatalf("containerRunArgs() = %#v, want %q skipped without controllers", args, want)
		}
	}
}

func TestServiceRunArgsSkipsUnavailableControllers(t *testing.T) {
	setCgroupControllers(t, "")
	args, err := serviceRunArgs("gitslice-svc-test", "gitslice-net-test", workflowspec.ExecServiceSpec{Name: "postgres", Image: "postgres:16"}, "")
	if err != nil {
		t.Fatalf("serviceRunArgs() error = %v", err)
	}
	for _, want := range []string{"--memory=" + defaultServiceMemory, "--cpus=" + defaultServiceCPUs, "--pids-limit=" + defaultContainerPIDsLimit} {
		if containsArg(args, want) {
			t.Fatalf("serviceRunArgs() = %#v, want %q skipped without controllers", args, want)
		}
	}
}

func TestRootlessCgroupControllersUseProcessCgroup(t *testing.T) {
	cgroupRoot := t.TempDir()
	userCgroup := filepath.Join(cgroupRoot, "user.slice", "user-1000.slice", "user@1000.service", "app.slice")
	if err := os.MkdirAll(userCgroup, 0o755); err != nil {
		t.Fatal(err)
	}
	// Host root has cpu/memory/pids, while the user session only delegates memory/pids.
	if err := os.WriteFile(filepath.Join(userCgroup, "cgroup.controllers"), []byte("memory pids\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	procCgroup := filepath.Join(t.TempDir(), "cgroup")
	if err := os.WriteFile(procCgroup, []byte("0::/user.slice/user-1000.slice/user@1000.service/app.slice\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	oldPath, oldV2Root, oldProc := cgroupControllersPath, cgroupV2Root, procSelfCgroupPath
	cgroupControllersPath = defaultCgroupControllersPath
	cgroupV2Root = cgroupRoot
	procSelfCgroupPath = procCgroup
	t.Cleanup(func() {
		cgroupControllersPath = oldPath
		cgroupV2Root = oldV2Root
		procSelfCgroupPath = oldProc
	})

	if cgroupControllerAvailableForRuntime(true, "cpu") {
		t.Fatal("expected cpu controller unavailable for rootless runtime when not in user cgroup")
	}
	if !cgroupControllerAvailableForRuntime(true, "memory") || !cgroupControllerAvailableForRuntime(true, "pids") {
		t.Fatal("expected memory and pids controllers available for rootless runtime")
	}

	args, err := containerRunArgs("/tmp/ws", "busybox", testContainerName, workflowspec.ExecSpec{Run: "true"}, containerRun{rootless: true})
	if err != nil {
		t.Fatalf("containerRunArgs() error = %v", err)
	}
	if containsArg(args, "--cpus="+DefaultContainerCPUs) {
		t.Fatalf("rootless containerRunArgs() = %#v, want --cpus skipped when cpu controller is not delegated", args)
	}
	if !containsArg(args, "--memory="+DefaultContainerMemory) || !containsArg(args, "--pids-limit="+defaultContainerPIDsLimit) {
		t.Fatalf("rootless containerRunArgs() = %#v, want --memory and --pids-limit kept", args)
	}

	svcArgs, err := serviceRunArgsForRuntime("gitslice-svc-test", "gitslice-net-test", workflowspec.ExecServiceSpec{Name: "postgres", Image: "postgres:16"}, "", true)
	if err != nil {
		t.Fatalf("serviceRunArgsForRuntime() error = %v", err)
	}
	if containsArg(svcArgs, "--cpus="+defaultServiceCPUs) {
		t.Fatalf("rootless serviceRunArgsForRuntime() = %#v, want --cpus skipped", svcArgs)
	}
	if !containsArg(svcArgs, "--memory="+defaultServiceMemory) || !containsArg(svcArgs, "--pids-limit="+defaultContainerPIDsLimit) {
		t.Fatalf("rootless serviceRunArgsForRuntime() = %#v, want --memory and --pids-limit kept", svcArgs)
	}

	missing := MissingRootlessCgroupControllers(RuntimeInfo{Name: "podman", Path: "/usr/bin/podman", Rootless: true})
	if len(missing) != 1 || missing[0] != "cpu" {
		t.Fatalf("MissingRootlessCgroupControllers() = %#v, want [cpu]", missing)
	}
	if got := MissingRootlessCgroupControllers(RuntimeInfo{Name: "docker", Path: "/usr/bin/docker", Rootless: false}); len(got) != 0 {
		t.Fatalf("rootful MissingRootlessCgroupControllers() = %#v, want empty", got)
	}
}

func TestContainerRunArgsAddsHostGatewayForBridgeURL(t *testing.T) {
	t.Setenv("GITSLICE_RUNNER_HOST_NETWORK", "")

	// Networked container with host.docker.internal bridge URL gets host-gateway.
	args, err := containerRunArgs("/tmp/ws", "busybox", testContainerName, workflowspec.ExecSpec{
		Run:     "true",
		Network: true,
		Env:     map[string]string{"GITSLICE_BRIDGE_URL": "http://host.docker.internal:43210/b/abc"},
	}, containerRun{})
	if err != nil {
		t.Fatalf("containerRunArgs(networked bridge) error = %v", err)
	}
	if !containsArgPair(args, "--add-host", "host.docker.internal:host-gateway") {
		t.Fatalf("expected --add-host host.docker.internal:host-gateway in %#v", args)
	}

	// Offline container (--network=none) must NOT get host-gateway.
	offlineArgs, err := containerRunArgs("/tmp/ws", "busybox", testContainerName, workflowspec.ExecSpec{
		Run:     "true",
		Network: false,
		Env:     map[string]string{"GITSLICE_BRIDGE_URL": "http://host.docker.internal:43210/b/abc"},
	}, containerRun{})
	if err != nil {
		t.Fatalf("containerRunArgs(offline) error = %v", err)
	}
	if containsArgPair(offlineArgs, "--add-host", "host.docker.internal:host-gateway") {
		t.Fatalf("offline container must not receive host-gateway: %#v", offlineArgs)
	}

	// Legacy rootless Podman 3.x (PodmanCNI=true) must NOT receive Docker's
	// "host-gateway" keyword (rejected by Podman < 4.1); instead it enables
	// slirp4netns host-loopback access and maps host.containers.internal to 10.0.2.2.
	podman3Args, err := containerRunArgs("/tmp/ws", "busybox", testContainerName, workflowspec.ExecSpec{
		Run:     "true",
		Network: true,
		Env:     map[string]string{"GITSLICE_BRIDGE_URL": "http://host.containers.internal:43210/b/abc"},
	}, containerRun{rootless: true, podmanCNI: true})
	if err != nil {
		t.Fatalf("containerRunArgs(podman 3.x bridge) error = %v", err)
	}
	if containsArgPair(podman3Args, "--add-host", "host.containers.internal:host-gateway") ||
		containsArgPair(podman3Args, "--add-host", "host.docker.internal:host-gateway") {
		t.Fatalf("podman 3.x must not receive unsupported host-gateway keyword: %#v", podman3Args)
	}
	if !containsArg(podman3Args, "--network=slirp4netns:allow_host_loopback=true") {
		t.Fatalf("expected --network=slirp4netns:allow_host_loopback=true in %#v", podman3Args)
	}
	if !containsArgPair(podman3Args, "--add-host", "host.containers.internal:10.0.2.2") {
		t.Fatalf("expected --add-host host.containers.internal:10.0.2.2 in %#v", podman3Args)
	}

	// Modern Podman (PodmanCNI=false) natively injects host.containers.internal
	// and must not receive Docker's host-gateway or slirp4netns override.
	podman4Args, err := containerRunArgs("/tmp/ws", "busybox", testContainerName, workflowspec.ExecSpec{
		Run:     "true",
		Network: true,
		Env:     map[string]string{"GITSLICE_BRIDGE_URL": "http://host.containers.internal:43210/b/abc"},
	}, containerRun{rootless: true, podmanCNI: false})
	if err != nil {
		t.Fatalf("containerRunArgs(podman 4+ bridge) error = %v", err)
	}
	if containsArgPair(podman4Args, "--add-host", "host.containers.internal:host-gateway") ||
		containsArgPair(podman4Args, "--add-host", "host.containers.internal:10.0.2.2") ||
		containsArg(podman4Args, "--network=slirp4netns:allow_host_loopback=true") {
		t.Fatalf("podman 4+ should rely on native host.containers.internal: %#v", podman4Args)
	}
}

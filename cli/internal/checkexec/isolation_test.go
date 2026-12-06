package checkexec

import (
	"os"
	"path/filepath"
	"testing"

	"gitslice.io/gitslice/contracts/checks"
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
	args, err := containerRunArgs("/tmp/ws", "busybox", testContainerName, checks.CheckSpec{Run: "true"}, containerRun{})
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
	args, err = containerRunArgs("/tmp/ws", "busybox", testContainerName, checks.CheckSpec{Run: "true"}, containerRun{})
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
	args, err := serviceRunArgs("gitslice-svc-test", "gitslice-net-test", checks.ServiceSpec{Name: "postgres", Image: "postgres:16"}, "")
	if err != nil {
		t.Fatalf("serviceRunArgs() error = %v", err)
	}
	for _, want := range []string{"--memory=" + defaultServiceMemory, "--cpus=" + defaultServiceCPUs, "--pids-limit=" + defaultContainerPIDsLimit} {
		if containsArg(args, want) {
			t.Fatalf("serviceRunArgs() = %#v, want %q skipped without controllers", args, want)
		}
	}
}

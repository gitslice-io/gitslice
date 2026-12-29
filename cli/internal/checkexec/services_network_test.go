package checkexec

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"

	"gitslice.io/gitslice/contracts/workflowspec"
)

func TestIsNetworkPoolExhausted(t *testing.T) {
	if !isNetworkPoolExhausted("Error response from daemon: all predefined address pools have been fully subnetted") {
		t.Fatal("expected subnet exhaustion error to match")
	}
	if !isNetworkPoolExhausted("could not find an available, non-overlapping IPv4 address pool among the defaults") {
		t.Fatal("expected non-overlapping IPv4 pool error to match")
	}
	if isNetworkPoolExhausted("permission denied") {
		t.Fatal("unexpected match on unrelated error")
	}
}

func TestContainerAndServiceRunArgsIncludeManagedLabels(t *testing.T) {
	origPID := currentPIDFn
	currentPIDFn = func() int { return 4242 }
	t.Cleanup(func() { currentPIDFn = origPID })

	runArgs, err := containerRunArgs("/tmp/ws", "busybox:latest", "gitslice-run-abc", workflowspec.ExecSpec{Run: "true"}, containerRun{})
	if err != nil {
		t.Fatalf("containerRunArgs() error = %v", err)
	}
	for _, want := range []string{managedLabelKey + "=1", ownerPIDLabelKey + "=4242"} {
		if !containsArgPair(runArgs, "--label", want) {
			t.Fatalf("containerRunArgs() = %#v, missing --label %s", runArgs, want)
		}
	}

	svcArgs, err := serviceRunArgs("gitslice-svc-abc", "gitslice-net-abc", workflowspec.ExecServiceSpec{Name: "db", Image: "postgres:16"}, "")
	if err != nil {
		t.Fatalf("serviceRunArgs() error = %v", err)
	}
	for _, want := range []string{managedLabelKey + "=1", ownerPIDLabelKey + "=4242"} {
		if !containsArgPair(svcArgs, "--label", want) {
			t.Fatalf("serviceRunArgs() = %#v, missing --label %s", svcArgs, want)
		}
	}
}

func TestCleanupOrphanedContainers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test requires unix")
	}
	origPID := currentPIDFn
	origAlive := pidAliveFunc
	currentPIDFn = func() int { return 5000 }
	pidAliveFunc = func(pid int) bool {
		return pid == 5000 || pid == 6000
	}
	t.Cleanup(func() {
		currentPIDFn = origPID
		pidAliveFunc = origAlive
	})

	dir := t.TempDir()
	removedLog := filepath.Join(dir, "removed.txt")
	fakeDocker := filepath.Join(dir, "docker")
	psOutput := strings.Join([]string{
		"gitslice-run-dead\trunning\t7000\tgitslice-net-dead",
		"gitslice-svc-dead\trunning\t7000\tgitslice-net-dead",
		"gitslice-agent-dead\trunning\t7000\tbridge",
		"gitslice-agent-exited\texited\t\tbridge",
		"gitslice-agent-live\trunning\t6000\tbridge",
		"gitslice-run-live\trunning\t6000\tgitslice-net-live",
		"gitslice-svc-live\trunning\t6000\tgitslice-net-live",
		"gitslice-svc-self\trunning\t5000\tgitslice-net-self",
		"gitslice-run-legacy-exited\texited\t\tgitslice-net-old",
		"gitslice-svc-legacy-orphan\trunning\t\tgitslice-net-orphan",
		"gitslice-run-legacy-active\trunning\t\tgitslice-net-active",
		"gitslice-svc-legacy-active\trunning\t\tgitslice-net-active",
		"gitslice-svc-legacy-host\trunning\t\thost",
		"unrelated-postgres\texited\t7000\tgitslice-net-dead",
	}, "\n") + "\n"
	psFile := filepath.Join(dir, "ps.txt")
	if err := os.WriteFile(psFile, []byte(psOutput), 0o600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "ps" ]; then
  cat %q
  exit 0
fi
if [ "$1" = "rm" ]; then
  last=""
  for arg in "$@"; do
    last="$arg"
  done
  echo "$last" >> %q
  exit 0
fi
exit 1
`, psFile, removedLog)
	if err := os.WriteFile(fakeDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	rt := RuntimeInfo{Name: "docker", Path: fakeDocker}
	removed := CleanupOrphanedContainers(context.Background(), rt)
	if removed != 6 {
		t.Fatalf("CleanupOrphanedContainers() = %d, want 6", removed)
	}

	raw, err := os.ReadFile(removedLog)
	if err != nil {
		t.Fatalf("read removed log: %v", err)
	}
	got := strings.Fields(string(raw))
	sort.Strings(got)
	want := []string{
		"gitslice-agent-dead",
		"gitslice-agent-exited",
		"gitslice-run-dead",
		"gitslice-run-legacy-exited",
		"gitslice-svc-dead",
		"gitslice-svc-legacy-orphan",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("removed containers = %v, want %v", got, want)
	}
}

func TestCleanupOrphanedAppleContainers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test requires unix")
	}
	origPID := currentPIDFn
	origAlive := pidAliveFunc
	currentPIDFn = func() int { return 5000 }
	pidAliveFunc = func(pid int) bool { return pid == 5000 || pid == 6000 }
	t.Cleanup(func() {
		currentPIDFn = origPID
		pidAliveFunc = origAlive
	})

	dir := t.TempDir()
	removedLog := filepath.Join(dir, "removed.txt")
	jsonFile := filepath.Join(dir, "ls.json")
	lsJSON := `[
		{"status":"running","configuration":{"id":"gitslice-agent-dead","labels":{"gitslice.owner_pid":"7000"}}},
		{"status":"running","configuration":{"id":"gitslice-agent-live","labels":{"gitslice.owner_pid":"6000"}}},
		{"status":"stopped","configuration":{"id":"gitslice-run-stopped","labels":{}}},
		{"status":"running","configuration":{"id":"gitslice-run-untagged","labels":{}}},
		{"status":"stopped","configuration":{"id":"user-dev-vm","labels":{"gitslice.owner_pid":"7000"}}}
	]`
	if err := os.WriteFile(jsonFile, []byte(lsJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeContainer := filepath.Join(dir, "container")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "ls" ] && [ "$3" = "--format" ]; then
  cat %q
  exit 0
fi
if [ "$1" = "rm" ] && [ "$2" = "--force" ]; then
  echo "$3" >> %q
  exit 0
fi
exit 1
`, jsonFile, removedLog)
	if err := os.WriteFile(fakeContainer, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	rt := RuntimeInfo{Name: AppleContainerRuntimeName, Path: fakeContainer}
	removed := CleanupOrphanedContainers(context.Background(), rt)
	if removed != 2 {
		t.Fatalf("CleanupOrphanedContainers(apple container) = %d, want 2", removed)
	}
	raw, err := os.ReadFile(removedLog)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(string(raw))
	sort.Strings(got)
	want := []string{"gitslice-agent-dead", "gitslice-run-stopped"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("removed Apple containers = %v, want %v", got, want)
	}
}

func TestCreateRunNetworkSelfHealsAfterCleaningOrphanedNetworks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test requires unix")
	}
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "cleaned")
	fakeDocker := filepath.Join(dir, "docker")
	script := `#!/bin/sh
STATE="` + stateFile + `"
if [ "$1" = "ps" ]; then
  exit 0
fi
if [ "$1" = "network" ] && [ "$2" = "create" ]; then
  if [ ! -f "$STATE" ]; then
    echo "Error response from daemon: all predefined address pools have been fully subnetted" >&2
    exit 1
  fi
  echo "net-created"
  exit 0
fi
if [ "$1" = "network" ] && [ "$2" = "ls" ]; then
  echo "gitslice-net-orphan1"
  echo "gitslice-net-inuse"
  echo "bridge"
  exit 0
fi
if [ "$1" = "network" ] && [ "$2" = "rm" ]; then
  if [ "$4" = "gitslice-net-orphan1" ]; then
    touch "$STATE"
    exit 0
  fi
  echo "network has active endpoints" >&2
  exit 1
fi
exit 1
`
	if err := os.WriteFile(fakeDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	rt := RuntimeInfo{Name: "docker", Path: fakeDocker}
	if err := createRunNetwork(context.Background(), rt, "gitslice-net-fresh", true); err != nil {
		t.Fatalf("createRunNetwork should self-heal after pruning orphaned network, got: %v", err)
	}
	if _, err := os.Stat(stateFile); err != nil {
		t.Fatalf("expected orphaned network to be removed: %v", err)
	}
	// Verify non-pool errors are not masked.
	err := createRunNetwork(context.Background(), RuntimeInfo{Name: "docker", Path: "/nonexistent/docker"}, "gitslice-net-x", true)
	if err == nil || !strings.Contains(err.Error(), "create the run's network") {
		t.Fatalf("expected error for invalid binary, got %v", err)
	}
}

func TestCreateRunNetworkSelfHealsWhenOrphanedContainerPinsNetwork(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test requires unix")
	}
	origPID := currentPIDFn
	origAlive := pidAliveFunc
	currentPIDFn = func() int { return 5000 }
	pidAliveFunc = func(pid int) bool { return pid == 5000 }
	t.Cleanup(func() {
		currentPIDFn = origPID
		pidAliveFunc = origAlive
	})

	dir := t.TempDir()
	containerRemoved := filepath.Join(dir, "container-removed")
	netRemoved := filepath.Join(dir, "net-removed")
	psFile := filepath.Join(dir, "ps.txt")
	if err := os.WriteFile(psFile, []byte("gitslice-svc-pinned\trunning\t9999\tgitslice-net-pinned\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeDocker := filepath.Join(dir, "docker")
	script := fmt.Sprintf(`#!/bin/sh
CONTAINER_REMOVED=%q
NET_REMOVED=%q
PS_FILE=%q
if [ "$1" = "ps" ]; then
  if [ ! -f "$CONTAINER_REMOVED" ]; then
    cat "$PS_FILE"
  fi
  exit 0
fi
if [ "$1" = "rm" ]; then
  touch "$CONTAINER_REMOVED"
  exit 0
fi
if [ "$1" = "network" ] && [ "$2" = "create" ]; then
  if [ ! -f "$NET_REMOVED" ]; then
    echo "Error response from daemon: all predefined address pools have been fully subnetted" >&2
    exit 1
  fi
  echo "net-created"
  exit 0
fi
if [ "$1" = "network" ] && [ "$2" = "ls" ]; then
  echo "gitslice-net-pinned"
  exit 0
fi
if [ "$1" = "network" ] && [ "$2" = "rm" ]; then
  if [ ! -f "$CONTAINER_REMOVED" ]; then
    echo "network has active endpoints" >&2
    exit 1
  fi
  touch "$NET_REMOVED"
  exit 0
fi
exit 1
`, containerRemoved, netRemoved, psFile)
	if err := os.WriteFile(fakeDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	rt := RuntimeInfo{Name: "docker", Path: fakeDocker}
	if err := createRunNetwork(context.Background(), rt, "gitslice-net-fresh", true); err != nil {
		t.Fatalf("createRunNetwork should remove orphaned container before pruning network, got: %v", err)
	}
	if _, err := os.Stat(containerRemoved); err != nil {
		t.Fatalf("expected orphaned container to be removed: %v", err)
	}
	if _, err := os.Stat(netRemoved); err != nil {
		t.Fatalf("expected orphaned network to be removed after container removal: %v", err)
	}
}

func TestPodmanCNISharedServiceNetNS(t *testing.T) {
	// serviceRunArgsForRuntime omits --network-alias for none, "", and container:*.
	anchorOffline, err := serviceRunArgsForRuntime("gitslice-svc-a", "none", workflowspec.ExecServiceSpec{Name: "postgres", Image: "postgres:16"}, "", true)
	if err != nil {
		t.Fatalf("anchorOffline error = %v", err)
	}
	if !containsArgPair(anchorOffline, "--network", "none") {
		t.Fatalf("anchorOffline = %#v, want --network none", anchorOffline)
	}
	if containsArg(anchorOffline, "--network-alias") {
		t.Fatalf("anchorOffline = %#v, must not pass --network-alias", anchorOffline)
	}

	anchorOnline, err := serviceRunArgsForRuntime("gitslice-svc-a", "", workflowspec.ExecServiceSpec{Name: "postgres", Image: "postgres:16"}, "", true)
	if err != nil {
		t.Fatalf("anchorOnline error = %v", err)
	}
	if containsArg(anchorOnline, "--network") || containsArg(anchorOnline, "--network-alias") {
		t.Fatalf("anchorOnline = %#v, must omit --network and --network-alias", anchorOnline)
	}

	peerArgs, err := serviceRunArgsForRuntime("gitslice-svc-b", "container:gitslice-svc-a", workflowspec.ExecServiceSpec{Name: "redis", Image: "redis:7"}, "", true)
	if err != nil {
		t.Fatalf("peerArgs error = %v", err)
	}
	if !containsArgPair(peerArgs, "--network", "container:gitslice-svc-a") {
		t.Fatalf("peerArgs = %#v, want --network container:gitslice-svc-a", peerArgs)
	}
	if containsArg(peerArgs, "--network-alias") {
		t.Fatalf("peerArgs = %#v, must not pass --network-alias", peerArgs)
	}

	if runtime.GOOS == "windows" {
		return
	}

	// End-to-end startServices with fake Podman CNI verifies zero `network create`/`rm`
	// calls, offline anchor (--network none) carrying --add-host entries for all
	// services, peer & check containers joining container:<anchor> with zero --add-host
	// flags (which Podman 3.x rejects on joined netns), and reverse-order cleanup.
	dir := t.TempDir()
	callsLog := filepath.Join(dir, "calls.log")
	fakePodman := filepath.Join(dir, "podman")
	script := fmt.Sprintf(`#!/bin/sh
echo "$*" >> %q
if [ "$1" = "network" ]; then
  echo "unexpected CNI network call: $*" >&2
  exit 1
fi
case "$*" in
  *"--network container:"*"--add-host"*|*"--network=container:"*"--add-host"*)
    echo "Error: invalid config provided: cannot set extra host entries when the container is joined to another containers network namespace" >&2
    exit 125
    ;;
esac
exit 0
`, callsLog)
	if err := os.WriteFile(fakePodman, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	rt := RuntimeInfo{Name: "podman", Path: fakePodman, Rootless: true, PodmanCNI: true}
	svc, _, res, err := startServices(context.Background(), rt, workflowspec.ExecSpec{
		Services: []workflowspec.ExecServiceSpec{
			{Name: "postgres", Image: "postgres:16"},
			{Name: "redis", Image: "redis:7"},
		},
	})
	if err != nil || res != nil {
		t.Fatalf("startServices() = (%v, %v), want nil error/result", res, err)
	}
	if !strings.HasPrefix(svc.network, "container:"+serviceNamePrefix) {
		t.Fatalf("svc.network = %q, want container:%s...", svc.network, serviceNamePrefix)
	}
	if len(svc.hosts) != 0 {
		t.Fatalf("svc.hosts = %#v, want empty (hosts live on anchor container for Podman CNI)", svc.hosts)
	}
	hostsFile, cleanupHosts, err := writeContainerHostsFile(svc.sharedNetHosts)
	if err != nil {
		t.Fatalf("writeContainerHostsFile() error = %v", err)
	}
	defer cleanupHosts()
	hostsRaw, err := os.ReadFile(hostsFile)
	if err != nil {
		t.Fatalf("read hosts file: %v", err)
	}
	if !strings.Contains(string(hostsRaw), "127.0.0.1 postgres\n") || !strings.Contains(string(hostsRaw), "127.0.0.1 redis\n") {
		t.Fatalf("hosts file = %q, want postgres and redis mapped to 127.0.0.1", string(hostsRaw))
	}

	// Verify check container args joining svc.network omit --add-host and
	// --userns=keep-id/--user (runc rejects sysfs mount when a child userns
	// joins a parent userns's network namespace) and bind-mount hostsFile.
	checkArgs, err := containerRunArgs("/tmp/ws", "golang:1.24", "gitslice-chk-test", workflowspec.ExecSpec{
		Run:     "true",
		Network: true,
		Env:     map[string]string{"GITSLICE_BRIDGE_URL": "http://host.containers.internal:43210/b/x"},
	}, containerRun{
		user:      []string{"--userns=keep-id", "--user", "1000:1000"},
		network:   svc.network,
		hosts:     []string{"postgres"},
		hostsFile: hostsFile,
		rootless:  true,
		podmanCNI: true,
	})
	if err != nil {
		t.Fatalf("containerRunArgs() error = %v", err)
	}
	if containsArg(checkArgs, "--add-host") {
		t.Fatalf("containerRunArgs() with --network=container:* must not pass --add-host: %#v", checkArgs)
	}
	if containsArg(checkArgs, "--userns=keep-id") || containsArg(checkArgs, "--user") {
		t.Fatalf("containerRunArgs() with --network=container:* on Podman CNI must not pass --userns=keep-id/--user: %#v", checkArgs)
	}
	if !containsArgPair(checkArgs, "-v", hostsFile+":/etc/hosts:ro") {
		t.Fatalf("containerRunArgs() missing -v %s:/etc/hosts:ro: %#v", hostsFile, checkArgs)
	}
	svc.stop()

	raw, err := os.ReadFile(callsLog)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 4 {
		t.Fatalf("calls = %#v, want 4 (2 runs + 2 rms, zero network calls)", lines)
	}
	if !strings.Contains(lines[0], "--network none") ||
		!strings.Contains(lines[0], "--add-host postgres:127.0.0.1") ||
		!strings.Contains(lines[0], "--add-host redis:127.0.0.1") {
		t.Fatalf("first service call = %q, want --network none and --add-host entries", lines[0])
	}
	if !strings.Contains(lines[1], "--network "+svc.network) || strings.Contains(lines[1], "--add-host") {
		t.Fatalf("second service call = %q, want --network %s without --add-host", lines[1], svc.network)
	}
	if !strings.Contains(lines[2], svc.containers[1]) || !strings.Contains(lines[3], svc.containers[0]) {
		t.Fatalf("expected reverse-order cleanup, got %q then %q", lines[2], lines[3])
	}
}

package checkexec

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/checks"
)

func TestPodmanHealthWarningsFromInfo(t *testing.T) {
	t.Run("clean file locks and conmon 2.1+", func(t *testing.T) {
		raw := []byte(`{
			"version": {"Version": "4.9.5"},
			"host": {
				"conmon": {
					"path": "/opt/podman/lib/podman/conmon",
					"version": "conmon version 2.1.10, commit: 2dcd736"
				}
			}
		}`)
		if got := podmanHealthWarningsFromInfo(raw); len(got) != 0 {
			t.Fatalf("warnings = %v, want none", got)
		}
	})

	t.Run("warns on SHM locks", func(t *testing.T) {
		raw := []byte(`{
			"version": {"Version": "4.9.5"},
			"host": {
				"freeLocks": 2048,
				"conmon": {
					"path": "/opt/podman/lib/podman/conmon",
					"version": "conmon version 2.1.10"
				}
			}
		}`)
		got := podmanHealthWarningsFromInfo(raw)
		if len(got) != 1 || !strings.Contains(got[0], `lock_type = "file"`) || !strings.Contains(got[0], "freeLocks=2048") {
			t.Fatalf("warnings = %v, want SHM lock warning", got)
		}
	})

	t.Run("warns on old conmon with podman 4+", func(t *testing.T) {
		raw := []byte(`{
			"version": {"Version": "4.9.5"},
			"host": {
				"conmon": {
					"path": "/usr/bin/conmon",
					"version": "conmon version 2.0.25, commit: unknown"
				}
			}
		}`)
		got := podmanHealthWarningsFromInfo(raw)
		if len(got) != 1 || !strings.Contains(got[0], "conmon 2.0 (/usr/bin/conmon)") || !strings.Contains(got[0], "conmon_path") {
			t.Fatalf("warnings = %v, want old conmon warning", got)
		}
	})

	t.Run("does not warn on conmon 2.0 for podman 3", func(t *testing.T) {
		raw := []byte(`{
			"version": {"Version": "3.4.4"},
			"host": {
				"conmon": {
					"path": "/usr/bin/conmon",
					"version": "conmon version 2.0.25"
				}
			}
		}`)
		if got := podmanHealthWarningsFromInfo(raw); len(got) != 0 {
			t.Fatalf("warnings = %v, want none for podman 3", got)
		}
	})
}

func TestPodmanRunCommandSendsSIGTERM(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX SIGTERM trap test requires unix")
	}
	origGrace := podmanCancelGrace
	podmanCancelGrace = 2 * time.Second
	t.Cleanup(func() { podmanCancelGrace = origGrace })

	dir := t.TempDir()
	marker := filepath.Join(dir, "sigterm.txt")
	fakePodman := filepath.Join(dir, "podman")
	script := "#!/bin/sh\n" +
		"trap 'echo got-sigterm > " + marker + "; exit 143' TERM\n" +
		"sleep 30 &\n" +
		"wait $!\n"
	if err := os.WriteFile(fakePodman, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(fakePodman, "run", "--rm", "busybox")
	start := time.Now()
	res, err := runCommand(context.Background(), cmd, 150*time.Millisecond, nil)
	if err != nil {
		t.Fatalf("runCommand() error = %v", err)
	}
	if res.Status != "errored" || !strings.Contains(res.Summary, "timed out") {
		t.Fatalf("result = %#v, want timed out errored", res)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("runCommand() took %s, want fast exit on SIGTERM without waiting for SIGKILL grace", elapsed)
	}
	got, err := os.ReadFile(marker)
	if err != nil || strings.TrimSpace(string(got)) != "got-sigterm" {
		t.Fatalf("marker = %q (err=%v), want podman to receive SIGTERM before SIGKILL", string(got), err)
	}
}

func TestPodmanRunCommandEscalatesToSIGKILLWhenSIGTERMIsIgnored(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX SIGTERM/SIGKILL escalation test requires unix")
	}
	origGrace := podmanCancelGrace
	podmanCancelGrace = 200 * time.Millisecond
	t.Cleanup(func() { podmanCancelGrace = origGrace })

	dir := t.TempDir()
	fakePodman := filepath.Join(dir, "podman")
	script := "#!/bin/sh\n" +
		"trap '' TERM\n" +
		"sleep 30\n"
	if err := os.WriteFile(fakePodman, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(fakePodman, "run", "--rm", "busybox")
	start := time.Now()
	res, err := runCommand(context.Background(), cmd, 100*time.Millisecond, nil)
	if err != nil {
		t.Fatalf("runCommand() error = %v", err)
	}
	if res.Status != "errored" || !strings.Contains(res.Summary, "timed out") {
		t.Fatalf("result = %#v, want timed out errored", res)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("runCommand() took %s, want SIGKILL escalation after grace", elapsed)
	}
}

func TestServiceReadinessProbeIsBoundedByDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake runtime test requires unix")
	}
	origProbe := serviceReadyProbeTimeout
	origGrace := podmanCancelGrace
	serviceReadyProbeTimeout = 150 * time.Millisecond
	podmanCancelGrace = 100 * time.Millisecond
	t.Cleanup(func() {
		serviceReadyProbeTimeout = origProbe
		podmanCancelGrace = origGrace
	})

	dir := t.TempDir()
	fakePodman := filepath.Join(dir, "podman")
	// Fake podman whose `run` succeeds, `exec` hangs forever (simulating a
	// stuck probe), `inspect` reports running, and `logs`/`rm` succeed.
	script := `#!/bin/sh
case "$1" in
  run)
    echo "fake-svc-id"
    exit 0
    ;;
  exec)
    sleep 30
    exit 1
    ;;
  inspect)
    echo "true"
    exit 0
    ;;
  logs)
    echo "postgres ready log"
    exit 0
    ;;
  rm|network)
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
`
	if err := os.WriteFile(fakePodman, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	rt := RuntimeInfo{Path: fakePodman, Name: "podman", Rootless: true, PodmanCNI: true}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	start := time.Now()
	services, _, res, err := startServices(ctx, rt, checks.CheckSpec{
		Services: []checks.ServiceSpec{{
			Name:         "postgres",
			Image:        "postgres:16",
			Ready:        "pg_isready -U postgres -h 127.0.0.1",
			ReadyTimeout: 400 * time.Millisecond,
		}},
	})
	if services != nil {
		services.stop()
	}
	if err != nil {
		t.Fatalf("startServices() error = %v", err)
	}
	if res == nil || res.Status != "errored" || !strings.Contains(res.Summary, "was not ready after 400ms") {
		t.Fatalf("result = %#v, want ready timeout failure", res)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("startServices() took %s, want it bounded near ReadyTimeout instead of hanging on exec", elapsed)
	}
}

func TestStartServicesReportsReadinessProbeErrorAndOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fake runtime test")
	}
	dir := t.TempDir()
	fakeRuntime := filepath.Join(dir, "podman")
	script := `#!/bin/sh
cmd="$1"
shift
case "$cmd" in
  run)
    echo "cid-123"
    exit 0
    ;;
  exec)
    echo "pg_isready: 127.0.0.1:5432 - rejecting connections" >&2
    exit 2
    ;;
  inspect)
    echo "true"
    exit 0
    ;;
  logs)
    echo "database system is ready to accept connections"
    exit 0
    ;;
  rm)
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
`
	if err := os.WriteFile(fakeRuntime, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	rt := RuntimeInfo{Path: fakeRuntime, Name: "podman", Rootless: true, PodmanCNI: true}
	services, _, res, err := startServices(context.Background(), rt, checks.CheckSpec{
		Services: []checks.ServiceSpec{{
			Name:         "postgres",
			Image:        "postgres:16",
			Ready:        "pg_isready -U postgres -h 127.0.0.1",
			ReadyTimeout: 250 * time.Millisecond,
		}},
	})
	if services != nil {
		services.stop()
	}
	if err != nil {
		t.Fatalf("startServices() error = %v", err)
	}
	if res == nil || res.Status != "errored" {
		t.Fatalf("result = %#v, want errored", res)
	}
	for _, want := range []string{
		"service postgres (postgres:16) was not ready after 250ms",
		"last readiness probe (pg_isready -U postgres -h 127.0.0.1) failed: exit status 2",
		"pg_isready: 127.0.0.1:5432 - rejecting connections",
		"database system is ready to accept connections",
	} {
		if !strings.Contains(res.Log, want) {
			t.Errorf("service failure log missing %q:\n%s", want, res.Log)
		}
	}
}

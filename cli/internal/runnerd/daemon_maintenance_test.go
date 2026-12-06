package runnerd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/internal/checkexec"
)

func TestDaemonDiskMaintenancePrunesCheckCacheAndThrottles(t *testing.T) {
	cacheDir := t.TempDir()
	bucket := filepath.Join(cacheDir, "bucket-a")
	sub := filepath.Join(bucket, "01")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	oldFile := filepath.Join(sub, "old.bin")
	if err := os.WriteFile(oldFile, make([]byte, 8192), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(oldFile, oldTime, oldTime)
	_ = os.Chtimes(sub, oldTime, oldTime)

	// Point checkexec at an unavailable runtime so this test stays purely
	// local to the temp check-cache without touching the host's Docker daemon.
	t.Setenv(checkexec.ContainerRuntimeEnv, "podman")
	t.Setenv("PATH", t.TempDir())
	t.Setenv("GITSLICE_CHECK_CACHE_DIR", cacheDir)
	t.Setenv(checkexec.CheckCacheMaxEnv, "1024")

	d := NewDaemon(context.Background(), HostCallbacks{})
	d.Quiet = true

	// Disabled by default until Run() starts, so HandleRunChecks unit tests
	// never trigger host-wide maintenance.
	d.maybeTriggerDiskMaintenance()
	if _, err := os.Stat(oldFile); err != nil {
		t.Fatalf("maintenance ran while disabled: %v", err)
	}

	d.diskMaintenanceEnabled.Store(true)
	d.runDiskMaintenance(context.Background(), false)

	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatalf("expected oldFile pruned by runDiskMaintenance, err=%v", err)
	}

	d.maintenanceMu.Lock()
	firstRun := d.lastDiskMaintenanceAt
	d.maintenanceMu.Unlock()
	if firstRun.IsZero() {
		t.Fatal("expected lastDiskMaintenanceAt to be recorded")
	}

	// Re-create an old file; an immediate post-check trigger should be
	// throttled by diskMaintenanceInterval.
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldFile, make([]byte, 8192), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(oldFile, oldTime, oldTime)

	d.maybeTriggerDiskMaintenance()
	if _, err := os.Stat(oldFile); err != nil {
		t.Fatalf("expected immediate second trigger to be throttled, err=%v", err)
	}
}

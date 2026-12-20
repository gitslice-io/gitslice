package runnerd

import (
	"context"
	"fmt"
	"os"
	"time"

	"gitslice.io/gitslice/cli/internal/checkexec"
)

const (
	// diskMaintenanceInterval bounds how often post-check disk maintenance
	// runs so active runners stay within disk limits without running a
	// perpetual background timer while idle.
	diskMaintenanceInterval = 30 * time.Minute
	diskMaintenanceTimeout  = 45 * time.Second
)

// maybeTriggerDiskMaintenance launches a single best-effort maintenance pass
// after check work finishes when at least diskMaintenanceInterval has elapsed
// since the last pass. Never runs while the daemon is idle.
func (d *Daemon) maybeTriggerDiskMaintenance() {
	if !d.diskMaintenanceEnabled.Load() {
		return
	}
	d.maintenanceMu.Lock()
	if d.maintenanceRunning || (!d.lastDiskMaintenanceAt.IsZero() && time.Since(d.lastDiskMaintenanceAt) < diskMaintenanceInterval) {
		d.maintenanceMu.Unlock()
		return
	}
	d.maintenanceRunning = true
	d.maintenanceMu.Unlock()

	baseCtx := d.checkBaseContext()
	go d.runDiskMaintenanceLocked(baseCtx, false)
}

func (d *Daemon) runDiskMaintenance(ctx context.Context, startup bool) {
	d.maintenanceMu.Lock()
	if d.maintenanceRunning {
		d.maintenanceMu.Unlock()
		return
	}
	d.maintenanceRunning = true
	d.maintenanceMu.Unlock()
	d.runDiskMaintenanceLocked(ctx, startup)
}

func (d *Daemon) runDiskMaintenanceLocked(ctx context.Context, startup bool) {
	defer func() {
		d.maintenanceMu.Lock()
		d.lastDiskMaintenanceAt = time.Now()
		d.maintenanceRunning = false
		d.maintenanceMu.Unlock()
	}()

	cleanCtx, cancel := context.WithTimeout(ctx, diskMaintenanceTimeout)
	defer cancel()

	removedContainers := checkexec.CleanupOrphanedResources(cleanCtx)
	removedTemps := checkexec.CleanupOrphanedTempDirs(os.TempDir(), checkexec.DefaultOrphanTempMaxAge)
	if checkRunsRoot := checkexec.CheckTempDirRoot(); checkRunsRoot != "" && checkRunsRoot != os.TempDir() {
		removedTemps += checkexec.CleanupOrphanedTempDirs(checkRunsRoot, checkexec.DefaultOrphanTempMaxAge)
	}

	var prunedCache checkexec.CheckCachePruneResult
	if maxBytes, err := checkexec.CheckCacheMaxBytes(); err == nil && maxBytes > 0 {
		if cacheRoot, err := checkexec.CacheRoot(); err == nil && cacheRoot != "" {
			prunedCache = checkexec.PruneCheckCache(cacheRoot, maxBytes, checkexec.DefaultCheckCacheMinFileAge, false)
		}
	}
	InvalidateRunnerCacheUsageCache()

	if d.Quiet {
		return
	}
	if startup && removedContainers > 0 {
		fmt.Fprintf(d.Host.stderr(), "cleaned up %d orphaned gitslice container resource(s)\n", removedContainers)
	}
	if removedTemps > 0 {
		fmt.Fprintf(d.Host.stderr(), "cleaned up %d orphaned check temp dir(s)\n", removedTemps)
	}
	if prunedCache.RemovedFiles > 0 {
		fmt.Fprintf(d.Host.stderr(), "pruned %d old check-cache file(s) (%d MiB)\n", prunedCache.RemovedFiles, prunedCache.RemovedBytes>>20)
	}
}

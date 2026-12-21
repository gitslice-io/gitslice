//go:build linux || darwin

package mountd

import (
	"context"
	"errors"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"gitslice.io/gitslice/client/fusefs"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/client/mountfs"
	"gitslice.io/gitslice/client/nfsfs"
)

type mountStats = mountfs.Stats

// mountedFS abstracts a live mount backend (FUSE or local NFSv3 loopback)
// served by AttachedWorkspace.
type mountedFS interface {
	Backend() string
	Stats() mountStats
	Invalidate(p string)
	InvalidatePaths(paths []string)
	Unmount() error
	Wait()
}

// inodePruner is the optional interface implemented by backends that track
// kernel-referenced inodes and support periodic memory-pressure pruning.
type inodePruner interface {
	ActiveInodes() int
	PruneInodes(maxInodes int) int
}

type fuseMountedAdapter struct {
	m *fusefs.Mounted
}

func (a *fuseMountedAdapter) Backend() string { return BackendFUSE }

func (a *fuseMountedAdapter) Stats() mountStats {
	if a == nil || a.m == nil {
		return mountStats{}
	}
	return a.m.Stats()
}

func (a *fuseMountedAdapter) Invalidate(p string) {
	if a != nil && a.m != nil {
		a.m.Invalidate(p)
	}
}

func (a *fuseMountedAdapter) InvalidatePaths(paths []string) {
	if a != nil && a.m != nil {
		a.m.InvalidatePaths(paths)
	}
}

func (a *fuseMountedAdapter) Unmount() error {
	if a == nil || a.m == nil {
		return nil
	}
	return a.m.Unmount()
}

func (a *fuseMountedAdapter) Wait() {
	if a != nil && a.m != nil {
		a.m.Wait()
	}
}

func (a *fuseMountedAdapter) ProcessAccessStats() []ProcessAccessStat {
	if a == nil || a.m == nil {
		return nil
	}
	raw := a.m.ProcessStats()
	if len(raw) == 0 {
		return nil
	}
	out := make([]ProcessAccessStat, 0, len(raw))
	for _, st := range raw {
		out = append(out, ProcessAccessStat{
			PID:      st.PID,
			Opens:    st.Opens,
			Fetches:  st.Fetches,
			Reads:    st.Reads,
			Writes:   st.Writes,
			Lookups:  st.Lookups,
			Errors:   st.Errors,
			LastPath: st.LastPath,
			LastSeen: st.LastSeen,
		})
	}
	return out
}

func (a *fuseMountedAdapter) InFlightOps() []InFlightOp {
	if a == nil || a.m == nil {
		return nil
	}
	raw := a.m.InFlightRequests()
	if len(raw) == 0 {
		return nil
	}
	out := make([]InFlightOp, 0, len(raw))
	for _, req := range raw {
		out = append(out, InFlightOp{
			ID:         req.ID,
			PID:        req.PID,
			Op:         req.Op,
			Path:       req.Path,
			StartedAt:  req.StartedAt,
			DurationMs: req.Elapsed.Milliseconds(),
		})
	}
	return out
}

func (a *fuseMountedAdapter) ActiveInodes() int {
	if a == nil || a.m == nil {
		return 0
	}
	return a.m.ActiveInodes()
}

func (a *fuseMountedAdapter) PruneInodes(maxInodes int) int {
	if a == nil || a.m == nil {
		return 0
	}
	return a.m.PruneInodes(maxInodes)
}

func (a *fuseMountedAdapter) ExportTakeover() (int, []byte, error) {
	if a == nil || a.m == nil {
		return -1, nil, ErrTakeoverUnsupported
	}
	fd, state, err := a.m.ExportTakeover()
	if errors.Is(err, fusefs.ErrTakeoverUnsupported) {
		return -1, nil, ErrTakeoverUnsupported
	}
	return fd, state, err
}

func (a *fuseMountedAdapter) ResumeTakeover() error {
	if a == nil || a.m == nil {
		return nil
	}
	return a.m.ResumeTakeover()
}

func (a *fuseMountedAdapter) Detach() error {
	if a == nil || a.m == nil {
		return nil
	}
	return a.m.Detach()
}

var (
	_ mountedFS                    = (*fuseMountedAdapter)(nil)
	_ ExternalProcessStatsProvider = (*fuseMountedAdapter)(nil)
	_ inodePruner                  = (*fuseMountedAdapter)(nil)
	_ fuseTakeoverMount            = (*fuseMountedAdapter)(nil)
)

type nfsMountedAdapter struct {
	m *nfsfs.Mounted
}

func (a *nfsMountedAdapter) Backend() string { return BackendNFS }

func (a *nfsMountedAdapter) Stats() mountStats {
	if a == nil || a.m == nil {
		return mountStats{}
	}
	return a.m.Stats()
}

func (a *nfsMountedAdapter) Invalidate(p string) {
	if a != nil && a.m != nil {
		a.m.Invalidate(p)
	}
}

func (a *nfsMountedAdapter) InvalidatePaths(paths []string) {
	if a != nil && a.m != nil {
		a.m.InvalidatePaths(paths)
	}
}

func (a *nfsMountedAdapter) Unmount() error {
	if a == nil || a.m == nil {
		return nil
	}
	return a.m.Unmount()
}

func (a *nfsMountedAdapter) Wait() {
	if a != nil && a.m != nil {
		a.m.Wait()
	}
}

func (a *nfsMountedAdapter) ActiveInodes() int {
	if a == nil || a.m == nil {
		return 0
	}
	return a.m.ActiveInodes()
}

func (a *nfsMountedAdapter) PruneInodes(maxInodes int) int {
	if a == nil || a.m == nil {
		return 0
	}
	return a.m.PruneInodes(maxInodes)
}

var (
	_ mountedFS   = (*nfsMountedAdapter)(nil)
	_ inodePruner = (*nfsMountedAdapter)(nil)
)

// defaultContextPID extracts the caller PID from fusefs (or mountd fallback)
// contexts so per-PID read-ahead and process access attribution work out of the box.
func defaultContextPID(ctx context.Context) uint32 {
	if pid := fusefs.CallerPID(ctx); pid != 0 {
		return pid
	}
	return CallerPID(ctx)
}

// Cache nfsfs.Available() once per daemon so attaching multiple macOS
// workspaces does not repeat a full mount/unmount loopback probe every time.
var (
	nfsAvailableOnce   sync.Once
	nfsAvailableCached bool
	nfsAvailableProbe  = nfsfs.Available
)

func defaultNFSAvailable() bool {
	nfsAvailableOnce.Do(func() {
		nfsAvailableCached = nfsAvailableProbe()
	})
	return nfsAvailableCached
}

// Hooks for deterministic backend-selection unit tests.
var (
	mountFUSEFunc = func(dir string, layer *lazyfs.FS, fetcher *Fetcher, opts fusefs.Options) (mountedFS, error) {
		m, err := fusefs.Mount(dir, layer, fetcher, opts)
		if err != nil {
			return nil, err
		}
		return &fuseMountedAdapter{m: m}, nil
	}
	mountNFSFunc = func(dir string, layer *lazyfs.FS, fetcher *Fetcher, opts nfsfs.Options) (mountedFS, error) {
		m, err := nfsfs.Mount(dir, layer, fetcher, opts)
		if err != nil {
			return nil, err
		}
		return &nfsMountedAdapter{m: m}, nil
	}
	macFUSEInstalledFunc = func() bool {
		_, err := os.Stat("/Library/Filesystems/macfuse.fs")
		return err == nil
	}
	nfsAvailableFunc = defaultNFSAvailable
	mountGOOS        = func() string { return runtime.GOOS }
)

func resolveRequestedBackend(rec Record) (string, error) {
	raw := strings.TrimSpace(rec.Backend)
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("GS_MOUNT_BACKEND"))
	}
	return NormalizeMountBackend(raw)
}

func baseMountOptions(rec Record, gsDir string, debug bool) mountfs.Options {
	return mountfs.Options{
		FsName:   "gitslice:" + rec.Account + "/" + rec.Slice,
		UID:      uint32(os.Getuid()),
		GID:      uint32(os.Getgid()),
		Debug:    debug,
		ReadOnly: rec.ReadOnly,
		GsDir:    gsDir,
	}
}

func fuseOptionsForRecord(rec Record, gsDir string, debug bool) fusefs.Options {
	base := baseMountOptions(rec, gsDir, debug)
	return fusefs.Options{
		FsName:   base.FsName,
		UID:      base.UID,
		GID:      base.GID,
		Debug:    base.Debug,
		ReadOnly: base.ReadOnly,
		GsDir:    base.GsDir,
	}
}

func nfsOptionsForRecord(rec Record, gsDir string, debug bool) nfsfs.Options {
	base := baseMountOptions(rec, gsDir, debug)
	return nfsfs.Options{
		FsName:   base.FsName,
		UID:      base.UID,
		GID:      base.GID,
		Debug:    base.Debug,
		ReadOnly: base.ReadOnly,
		GsDir:    base.GsDir,
	}
}

func mountWorkspaceFS(rec Record, layer *lazyfs.FS, fetcher *Fetcher, gsDir string, debug bool, logf func(format string, args ...any)) (mountedFS, error) {
	backend, err := resolveRequestedBackend(rec)
	if err != nil {
		return nil, err
	}
	goos := mountGOOS()
	fuseOpts := fuseOptionsForRecord(rec, gsDir, debug)
	nfsOpts := nfsOptionsForRecord(rec, gsDir, debug)

	switch backend {
	case BackendNFS:
		mounted, err := mountNFSFunc(rec.MountPath, layer, fetcher, nfsOpts)
		if err != nil {
			return nil, wrapNFSMountError(rec.MountPath, err)
		}
		return mounted, nil

	case BackendFUSE:
		mounted, err := mountFUSEFunc(rec.MountPath, layer, fetcher, fuseOpts)
		if err != nil {
			return nil, wrapFUSEMountError(rec.MountPath, goos, err)
		}
		return mounted, nil

	default: // BackendAuto
		if goos == "darwin" {
			if nfsAvailableFunc() {
				mounted, nfsErr := mountNFSFunc(rec.MountPath, layer, fetcher, nfsOpts)
				if nfsErr == nil {
					return mounted, nil
				}
				if macFUSEInstalledFunc() {
					if logf != nil {
						logf("NFSv3 backend failed for %s (%v); falling back to macFUSE", rec.MountPath, nfsErr)
					}
					fuseMounted, fuseErr := mountFUSEFunc(rec.MountPath, layer, fetcher, fuseOpts)
					if fuseErr == nil {
						return fuseMounted, nil
					}
					return nil, NewError(
						"mount_failed",
						"cannot mount "+rec.MountPath+" with NFS ("+nfsErr.Error()+") or FUSE ("+fuseErr.Error()+")",
						"Check mount_nfs availability, install/approve macFUSE and pass --backend fuse, or use gs init for a full checkout.",
					)
				}
				return nil, wrapNFSMountError(rec.MountPath, nfsErr)
			}
			mounted, fuseErr := mountFUSEFunc(rec.MountPath, layer, fetcher, fuseOpts)
			if fuseErr != nil {
				return nil, wrapFUSEMountError(rec.MountPath, goos, fuseErr)
			}
			return mounted, nil
		}

		mounted, fuseErr := mountFUSEFunc(rec.MountPath, layer, fetcher, fuseOpts)
		if fuseErr != nil {
			return nil, wrapFUSEMountError(rec.MountPath, goos, fuseErr)
		}
		return mounted, nil
	}
}

func wrapFUSEMountError(dir, goos string, err error) error {
	if errors.Is(err, fusefs.ErrMountTimeout) {
		return NewError("mount_timeout", "mounting "+dir+" did not finish in "+fusefs.DefaultMountTimeout.String(), MountTimeoutHint(goos))
	}
	if goos == "linux" && isLinuxFUSEUnavailableError(err) {
		hint := "Lazy mounts require /dev/fuse and FUSE privileges (fusermount3 from package fuse3), which are often unavailable inside containers or sandboxes. Use an eager checkout instead: run `gs init <slice> [dir]` without `--lazy` (or pass `--eager` for large slices)."
		return NewError("mount_failed", "cannot mount "+dir+": "+err.Error(), hint)
	}
	hint := "gs mount needs FUSE: on Linux /dev/fuse and fusermount3 (package fuse3), on macOS local NFSv3 (default) or macFUSE (--backend fuse). Without it, use gs init."
	return NewError("mount_failed", "cannot mount "+dir+": "+err.Error(), hint)
}

func isLinuxFUSEUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.EACCES) ||
		errors.Is(err, os.ErrPermission) ||
		errors.Is(err, os.ErrNotExist) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"operation not permitted",
		"permission denied",
		"no such file or directory",
		"fusermount",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func wrapNFSMountError(dir string, err error) error {
	if errors.Is(err, nfsfs.ErrMountTimeout) {
		return NewError("mount_timeout", "mounting "+dir+" over local NFSv3 did not finish in "+nfsfs.DefaultMountTimeout.String(), "Retry, pass --backend fuse, or use gs init.")
	}
	if errors.Is(err, nfsfs.ErrUnsupported) {
		return NewError("mount_unsupported", "local NFSv3 loopback mounting is not supported on this OS", "Use --backend fuse (or --backend auto) on Linux.")
	}
	return NewError("mount_failed", "cannot mount "+dir+" via NFSv3: "+err.Error(), "Check mount_nfs availability or try --backend fuse.")
}

func isEnvEnabled(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// envDuration parses a positive duration from env var name, returning fallback
// when unset or invalid.
func envDuration(name string, fallback time.Duration) time.Duration {
	if raw := strings.TrimSpace(os.Getenv(name)); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return fallback
}

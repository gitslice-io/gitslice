//go:build linux

package exec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	osexec "os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/build/graph"
)

// ErrSandboxUnavailable indicates the host kernel/environment cannot create an
// unprivileged Linux user+mount namespace read-only sandbox.
var ErrSandboxUnavailable = errors.New("linux mount-namespace sandbox unavailable")

// DefaultMaxStdlibSeeds bounds the number of toolchain-keyed Go stdlib seed
// directories kept in the shared sandbox stdlib cache root (accommodating
// combinations of trimpath, CGO_ENABLED, and target platforms).
const DefaultMaxStdlibSeeds = 8

// SandboxExecutor runs actions inside an unprivileged Linux user+mount
// namespace (`unshare -r -m`, plus `-n` loopback-only network isolation when
// IsolateNetwork is enabled) with:
//   - a fresh tmpfs root (`pivot_root`), hiding host /tmp, $HOME, $GOPATH, host $GOMODCACHE, and sibling dirs,
//   - read-only bind mounts for system directories, GOROOT, the immutable materialized
//     workspace input tree (excluding .gs/.git) at canonical `/workspace`, and the
//     content-verified staged dependency tree (or empty read-only dir) at `/gomodcache`,
//   - workspace-local env and flag path translation (`GOWORK`, `GOENV`, `GOFLAGS`
//     `-modfile`/`-overlay`/`-pkgdir`/`-pgo`, and `-overlay` JSON `Replace` entries -> `/workspace/...`),
//   - deterministic `umask 0022` and fresh ephemeral writable /tmp, /tmp/home, /tmp/gopath,
//     and /tmp/gocache (overlayed or copied from a bounded, toolchain-keyed read-only
//     `$GOROOT`-only stdlib seed into ephemeral tmpfs destroyed on exit), and
//   - a closed, deterministic environment (`GOENV=off`, `GOPROXY=off`, `GOSUMDB=off`).
//
// Strict isolation evidence (`FilesystemIsolated: true`,
// `IsolationPolicy: IsolationPolicyLinuxSandboxV4`) is reported ONLY when:
//  1. `ProbeSandbox()` succeeds,
//  2. `req.MaterializedWorkspaceRoot` is provided (live workspace bind mounts
//     withhold strict reuse to eliminate TOCTOU),
//  3. no persistent mutable `GoCacheDir` or unkeyed `ExtraReadOnlyPaths` are configured, and
//  4. the pre-`exec` unmounted ready sentinel confirms read-only remount and
//     `pivot_root` completed.
type SandboxExecutor struct {
	// StripEnv lists ambient environment variable names removed before running
	// child commands.
	StripEnv []string
	// WaitDelay bounds graceful I/O drain after subprocess exit (default 5s).
	WaitDelay time.Duration
	// GoCacheDir optionally points to a persistent writable compiler cache
	// directory bind-mounted at /tmp/gocache inside the sandbox. When non-empty,
	// strict isolation evidence is withheld because a persistent cache is mutable
	// across runs; leave empty for strict hermetic execution with fresh tmpfs scratch.
	GoCacheDir string
	// ExtraReadOnlyPaths lists additional host directories to bind-mount
	// read-only inside the sandbox. Because these host paths are unkeyed,
	// setting ExtraReadOnlyPaths withholds strict isolation evidence.
	ExtraReadOnlyPaths []string
	// IsolateNetwork, when true, isolates the action into its own network
	// namespace with only loopback (`lo`) enabled, blocking external network access.
	IsolateNetwork bool
	// StdlibCacheRoot optionally overrides the bounded, toolchain-keyed Go
	// stdlib seed cache root (defaults to $GS_SANDBOX_STDLIB_CACHE_DIR or
	// $TMPDIR/gs-stdlib-gocache-v1).
	StdlibCacheRoot string
	// MaxStdlibSeeds caps how many toolchain-keyed stdlib seeds are retained
	// under StdlibCacheRoot before evicting the oldest entries (default 2).
	MaxStdlibSeeds int

	seedStatusMu   sync.Mutex
	lastSeedStatus SandboxSeedStatus
}

var (
	_ Executor          = (*SandboxExecutor)(nil)
	_ IsolationReporter = (*SandboxExecutor)(nil)
)

// NewSandboxExecutor constructs a SandboxExecutor with loopback-only network
// isolation and fresh ephemeral scratch (no persistent mutable GoCacheDir or
// unkeyed ExtraReadOnlyPaths).
func NewSandboxExecutor() *SandboxExecutor {
	return &SandboxExecutor{
		IsolateNetwork: true,
	}
}

// LastSeedStatus returns the most recent Go stdlib seed build/reuse and mount
// diagnostic observed by this SandboxExecutor.
func (s *SandboxExecutor) LastSeedStatus() SandboxSeedStatus {
	if s == nil {
		return SandboxSeedStatus{}
	}
	s.seedStatusMu.Lock()
	defer s.seedStatusMu.Unlock()
	return s.lastSeedStatus
}

func (s *SandboxExecutor) recordSeedStatus(st SandboxSeedStatus) {
	if s == nil {
		return
	}
	s.seedStatusMu.Lock()
	s.lastSeedStatus = st
	s.seedStatusMu.Unlock()
}

const (
	stdlibCacheOwnedSubdir     = ".gs-stdlib-cache-v1"
	stdlibCacheOwnerMarkerFile = ".gs-stdlib-cache-owner"
	stdlibCacheOwnerMarkerBody = "gitslice-sandbox-stdlib-cache-v1\n"
	stdlibSeedsSubdir          = "seeds"
	stdlibStagingSubdir        = "staging"
	stdlibSeedMarkerFile       = ".gs-stdlib-seed"
	stdlibSeedMarkerPrefix     = "gitslice-stdlib-seed-v1:"
	stdlibBuildMarkerFile      = ".gs-stdlib-build"
	stdlibBuildMarkerPrefix    = "gitslice-stdlib-build-v1:"
)

func (s *SandboxExecutor) effectiveStdlibCacheRoot() string {
	if s != nil && strings.TrimSpace(s.StdlibCacheRoot) != "" {
		return filepath.Clean(strings.TrimSpace(s.StdlibCacheRoot))
	}
	if envRoot := strings.TrimSpace(os.Getenv("GS_SANDBOX_STDLIB_CACHE_DIR")); envRoot != "" {
		return filepath.Clean(envRoot)
	}
	return filepath.Join(os.TempDir(), "gs-stdlib-gocache-v1")
}

func stdlibOwnedCacheRoot(cacheRoot string) string {
	return filepath.Join(cacheRoot, stdlibCacheOwnedSubdir)
}

func isRealDir(p string) bool {
	info, err := os.Lstat(p)
	return err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

func hasOwnedCacheMarker(ownedRoot string) bool {
	if !isRealDir(ownedRoot) {
		return false
	}
	p := filepath.Join(ownedRoot, stdlibCacheOwnerMarkerFile)
	info, err := os.Lstat(p)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return false
	}
	return string(raw) == stdlibCacheOwnerMarkerBody
}

func isValidStdlibSeedKey(name string) bool {
	if len(name) != 19 || !strings.HasPrefix(name, "tc-") {
		return false
	}
	for i := 3; i < len(name); i++ {
		c := name[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isOwnedStdlibSeedDir(dirPath, name string) bool {
	if !isValidStdlibSeedKey(name) {
		return false
	}
	if !isRealDir(dirPath) {
		return false
	}
	markerPath := filepath.Join(dirPath, stdlibSeedMarkerFile)
	mInfo, err := os.Lstat(markerPath)
	if err != nil || !mInfo.Mode().IsRegular() {
		return false
	}
	raw, err := os.ReadFile(markerPath)
	if err != nil || string(raw) != stdlibSeedMarkerPrefix+name+"\n" {
		return false
	}
	readyPath := filepath.Join(dirPath, ".ready")
	rInfo, err := os.Lstat(readyPath)
	if err != nil || !rInfo.Mode().IsRegular() {
		return false
	}
	rRaw, err := os.ReadFile(readyPath)
	return err == nil && string(rRaw) == name+"\n"
}

func isOwnedStdlibStagingDir(dirPath, name string) bool {
	if !strings.HasPrefix(name, "build-") {
		return false
	}
	if !isRealDir(dirPath) {
		return false
	}
	markerPath := filepath.Join(dirPath, stdlibBuildMarkerFile)
	mInfo, err := os.Lstat(markerPath)
	if err != nil || !mInfo.Mode().IsRegular() {
		return false
	}
	raw, err := os.ReadFile(markerPath)
	return err == nil && strings.HasPrefix(string(raw), stdlibBuildMarkerPrefix)
}

func (s *SandboxExecutor) effectiveMaxStdlibSeeds() int {
	if s != nil && s.MaxStdlibSeeds > 0 {
		return s.MaxStdlibSeeds
	}
	return DefaultMaxStdlibSeeds
}

// CleanupStdlibCache removes ONLY ownership-verified stdlib seed and staging
// directories inside this executor's dedicated .gs-stdlib-cache-v1 subdirectory,
// restoring directory permissions on retry as needed. Unrelated files or
// unmarked directories under StdlibCacheRoot (or even inside .gs-stdlib-cache-v1)
// are strictly preserved.
func (s *SandboxExecutor) CleanupStdlibCache() error {
	stdlibGoCacheMu.Lock()
	defer stdlibGoCacheMu.Unlock()

	ownedRoot := stdlibOwnedCacheRoot(s.effectiveStdlibCacheRoot())
	if !hasOwnedCacheMarker(ownedRoot) {
		return nil
	}

	seedsDir := filepath.Join(ownedRoot, stdlibSeedsSubdir)
	if isRealDir(seedsDir) {
		if entries, err := os.ReadDir(seedsDir); err == nil {
			for _, e := range entries {
				full := filepath.Join(seedsDir, e.Name())
				if isOwnedStdlibSeedDir(full, e.Name()) {
					if rerr := removeDirTreeForce(full); rerr != nil {
						return rerr
					}
				}
			}
			_ = os.Remove(seedsDir) // succeeds only if empty
		}
	}

	stagingDir := filepath.Join(ownedRoot, stdlibStagingSubdir)
	if isRealDir(stagingDir) {
		if entries, err := os.ReadDir(stagingDir); err == nil {
			for _, e := range entries {
				full := filepath.Join(stagingDir, e.Name())
				if isOwnedStdlibStagingDir(full, e.Name()) {
					if rerr := removeDirTreeForce(full); rerr != nil {
						return rerr
					}
				}
			}
			_ = os.Remove(stagingDir) // succeeds only if empty
		}
	}

	// Only remove the ownership marker and ownedRoot if no unrecognized files remain.
	if entries, err := os.ReadDir(ownedRoot); err == nil {
		onlyMarker := true
		for _, e := range entries {
			if e.Name() != stdlibCacheOwnerMarkerFile {
				onlyMarker = false
				break
			}
		}
		if onlyMarker {
			_ = os.Remove(filepath.Join(ownedRoot, stdlibCacheOwnerMarkerFile))
			_ = os.Remove(ownedRoot) // succeeds only if empty
		}
	}
	return nil
}

var (
	sandboxProbeOnce sync.Once
	sandboxProbeErr  error

	hostGoRootOnce sync.Once
	hostGoRoot     string

	stdlibGoCacheMu sync.Mutex
)

func detectHostGoRoot() string {
	hostGoRootOnce.Do(func() {
		out, err := osexec.Command("go", "env", "GOROOT").Output()
		if err != nil {
			return
		}
		hostGoRoot = strings.TrimSpace(string(out))
	})
	return hostGoRoot
}

func removeDirTreeForce(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	err := os.RemoveAll(dir)
	if err == nil || os.IsNotExist(err) {
		return nil
	}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, werr error) error {
		if werr == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

type stdlibSeedProfile struct {
	GoBin      string
	GoRoot     string
	GOOS       string
	GOARCH     string
	CGOEnabled string
	GOAMD64    string
	Trimpath   bool
}

func stdlibToolchainKey(p stdlibSeedProfile) string {
	ver := runtime.Version()
	if out, err := osexec.Command(p.GoBin, "version").Output(); err == nil {
		if s := strings.TrimSpace(string(out)); s != "" {
			ver = s
		}
	}
	goos := p.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := p.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	trimTag := "notrim"
	if p.Trimpath {
		trimTag = "trimpath"
	}
	keyInput := strings.Join([]string{
		ver,
		filepath.Clean(p.GoBin),
		filepath.Clean(p.GoRoot),
		goos + "/" + goarch,
		"cgo=" + p.CGOEnabled,
		"amd64=" + p.GOAMD64,
		trimTag,
	}, "\x00")
	h := sha256.Sum256([]byte(keyInput))
	return "tc-" + hex.EncodeToString(h[:8])
}

func evictExcessStdlibSeeds(ownedRoot string, maxSeeds int, keepName string) {
	if maxSeeds <= 0 || !hasOwnedCacheMarker(ownedRoot) {
		return
	}
	now := time.Now()

	// Clean up ONLY ownership-marked stale build directories inside staging/.
	stagingDir := filepath.Join(ownedRoot, stdlibStagingSubdir)
	if isRealDir(stagingDir) {
		if entries, err := os.ReadDir(stagingDir); err == nil {
			for _, e := range entries {
				name := e.Name()
				full := filepath.Join(stagingDir, name)
				if !isOwnedStdlibStagingDir(full, name) {
					continue
				}
				if info, serr := os.Lstat(filepath.Join(full, stdlibBuildMarkerFile)); serr == nil && now.Sub(info.ModTime()) > 5*time.Minute {
					_ = removeDirTreeForce(full)
				}
			}
		}
	}

	// Evict ONLY ownership-verified seed directories inside seeds/.
	seedsDir := filepath.Join(ownedRoot, stdlibSeedsSubdir)
	if !isRealDir(seedsDir) {
		return
	}
	entries, err := os.ReadDir(seedsDir)
	if err != nil {
		return
	}
	type seedEntry struct {
		name  string
		path  string
		mtime time.Time
	}
	var seeds []seedEntry
	for _, e := range entries {
		name := e.Name()
		full := filepath.Join(seedsDir, name)
		if !isOwnedStdlibSeedDir(full, name) {
			continue
		}
		mt := time.Time{}
		if st, serr := os.Stat(filepath.Join(full, ".stamp")); serr == nil {
			mt = st.ModTime()
		} else if info, serr := e.Info(); serr == nil {
			mt = info.ModTime()
		}
		seeds = append(seeds, seedEntry{name: name, path: full, mtime: mt})
	}
	if len(seeds) <= maxSeeds {
		return
	}
	sort.Slice(seeds, func(i, j int) bool {
		if seeds[i].name == keepName {
			return true
		}
		if seeds[j].name == keepName {
			return false
		}
		if !seeds[i].mtime.Equal(seeds[j].mtime) {
			return seeds[i].mtime.After(seeds[j].mtime)
		}
		return seeds[i].name > seeds[j].name
	})
	for _, victim := range seeds[maxSeeds:] {
		_ = removeDirTreeForce(victim.path)
	}
}

var errStdlibCacheOwnershipMismatch = errors.New("stdlib cache directory ownership mismatch")

func writeExclusiveFile(path string, data []byte, perm fs.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// ensureOwnedStdlibCacheDir initializes a brand-new .gs-stdlib-cache-v1
// directory exclusively when it does not already exist, or validates an
// existing directory's ownership marker BEFORE creating or touching seeds/ or
// staging/. Existing directories with a missing, foreign, or non-regular
// ownership marker are never overwritten and return
// errStdlibCacheOwnershipMismatch.
func ensureOwnedStdlibCacheDir(cacheRoot string) (ownedRoot, seedsDir, stagingDir string, err error) {
	if err := os.MkdirAll(cacheRoot, 0o700); err != nil {
		return "", "", "", fmt.Errorf("mkdir stdlib cache root: %w", err)
	}
	ownedRoot = stdlibOwnedCacheRoot(cacheRoot)
	seedsDir = filepath.Join(ownedRoot, stdlibSeedsSubdir)
	stagingDir = filepath.Join(ownedRoot, stdlibStagingSubdir)
	ownerMarker := filepath.Join(ownedRoot, stdlibCacheOwnerMarkerFile)

	if err := os.Mkdir(ownedRoot, 0o700); err == nil {
		// Newly created empty cache directory: initialize ownership exclusively
		// with O_CREATE|O_EXCL so an existing file can never be overwritten.
		if werr := writeExclusiveFile(ownerMarker, []byte(stdlibCacheOwnerMarkerBody), 0o600); werr != nil {
			return "", "", "", fmt.Errorf("write stdlib cache owner marker: %w", werr)
		}
		if merr := os.Mkdir(seedsDir, 0o700); merr != nil && !errors.Is(merr, os.ErrExist) {
			return "", "", "", fmt.Errorf("mkdir stdlib seeds dir: %w", merr)
		}
		if merr := os.Mkdir(stagingDir, 0o700); merr != nil && !errors.Is(merr, os.ErrExist) {
			return "", "", "", fmt.Errorf("mkdir stdlib staging dir: %w", merr)
		}
		return ownedRoot, seedsDir, stagingDir, nil
	} else if !errors.Is(err, os.ErrExist) {
		return "", "", "", fmt.Errorf("mkdir stdlib cache dir: %w", err)
	}

	// ownedRoot already existed: verify it is a real directory with our exact
	// ownership marker BEFORE creating seeds/ or staging/.
	if !isRealDir(ownedRoot) {
		return "", "", "", fmt.Errorf("%w: %s is not a real directory", errStdlibCacheOwnershipMismatch, ownedRoot)
	}
	if !hasOwnedCacheMarker(ownedRoot) {
		// If the owner marker file already exists with unexpected contents or
		// type, fail immediately without waiting or overwriting.
		if _, lerr := os.Lstat(ownerMarker); lerr == nil {
			return "", "", "", fmt.Errorf("%w: unrecognized %s in %s", errStdlibCacheOwnershipMismatch, stdlibCacheOwnerMarkerFile, ownedRoot)
		}
		// Briefly tolerate a concurrent process that just won os.Mkdir on a
		// brand-new empty ownedRoot and is writing the owner marker.
		entries, rerr := os.ReadDir(ownedRoot)
		if rerr == nil && len(entries) == 0 {
			for i := 0; i < 5; i++ {
				time.Sleep(10 * time.Millisecond)
				if hasOwnedCacheMarker(ownedRoot) {
					break
				}
				if _, lerr := os.Lstat(ownerMarker); lerr == nil {
					break
				}
			}
		}
		if !hasOwnedCacheMarker(ownedRoot) {
			return "", "", "", fmt.Errorf("%w: missing valid %s in existing %s", errStdlibCacheOwnershipMismatch, stdlibCacheOwnerMarkerFile, ownedRoot)
		}
	}

	for _, d := range []string{seedsDir, stagingDir} {
		if merr := os.Mkdir(d, 0o700); merr != nil {
			if errors.Is(merr, os.ErrExist) {
				if !isRealDir(d) {
					return "", "", "", fmt.Errorf("%w: %s is not a real directory", errStdlibCacheOwnershipMismatch, d)
				}
			} else {
				return "", "", "", fmt.Errorf("mkdir stdlib cache subdir %s: %w", d, merr)
			}
		}
	}
	return ownedRoot, seedsDir, stagingDir, nil
}

// ensureStdlibGoCacheSeed resolves or builds a bounded, toolchain-keyed Go
// stdlib GOCACHE seeded exclusively from immutable $GOROOT stdlib packages (no
// workspace files, no host GOCACHE/GOPATH/GOMODCACHE, no network) inside an
// ownership-marked `.gs-stdlib-cache-v1` subdirectory under cacheRoot. Separate
// processes sharing cacheRoot reuse the same toolchain-keyed seed without
// leaking per-process temp trees, excess owned seeds are evicted beyond
// maxSeeds, and unrecognized contents or foreign ownership markers under
// cacheRoot are never overwritten or deleted.
func ensureStdlibGoCacheSeed(cacheRoot string, maxSeeds int, goBin, goroot string) (seedDir, seedState, buildErr string) {
	return ensureStdlibGoCacheSeedForProfile(cacheRoot, maxSeeds, stdlibSeedProfile{
		GoBin:  goBin,
		GoRoot: goroot,
	})
}

func ensureStdlibGoCacheSeedForProfile(cacheRoot string, maxSeeds int, prof stdlibSeedProfile) (seedDir, seedState, buildErr string) {
	stdlibGoCacheMu.Lock()
	defer stdlibGoCacheMu.Unlock()

	ownedRoot, seedsDir, stagingDir, err := ensureOwnedStdlibCacheDir(cacheRoot)
	if err != nil {
		if errors.Is(err, errStdlibCacheOwnershipMismatch) {
			return "", "skipped", err.Error()
		}
		return "", "failed", err.Error()
	}

	key := stdlibToolchainKey(prof)
	targetDir := filepath.Join(seedsDir, key)
	touchStamp := filepath.Join(targetDir, ".stamp")

	if isOwnedStdlibSeedDir(targetDir, key) {
		now := time.Now()
		_ = os.WriteFile(touchStamp, []byte(now.UTC().Format(time.RFC3339Nano)+"\n"), 0o600)
		evictExcessStdlibSeeds(ownedRoot, maxSeeds, key)
		return targetDir, "reused", ""
	}
	if _, lerr := os.Lstat(targetDir); lerr == nil {
		// Pre-existing entry at targetDir without valid seed ownership markers:
		// never overwrite or replace it.
		return "", "skipped", fmt.Sprintf("%v: existing %s lacks valid seed markers", errStdlibCacheOwnershipMismatch, targetDir)
	}

	tmpDir, err := os.MkdirTemp(stagingDir, "build-*")
	if err != nil {
		return "", "failed", fmt.Sprintf("mkdir staging seed dir: %v", err)
	}
	buildMarker := filepath.Join(tmpDir, stdlibBuildMarkerFile)
	if err := os.WriteFile(buildMarker, []byte(fmt.Sprintf("%s%d\n", stdlibBuildMarkerPrefix, os.Getpid())), 0o600); err != nil {
		_ = removeDirTreeForce(tmpDir)
		return "", "failed", fmt.Sprintf("write staging build marker: %v", err)
	}

	scratchDir, err := os.MkdirTemp("", "gs-stdlib-scratch-*")
	if err != nil {
		_ = removeDirTreeForce(tmpDir)
		return "", "failed", fmt.Sprintf("mkdir seed scratch dir: %v", err)
	}
	defer os.RemoveAll(scratchDir)

	homeDir := filepath.Join(scratchDir, "home")
	goPathDir := filepath.Join(scratchDir, "gopath")
	modCacheDir := filepath.Join(scratchDir, "gomodcache")
	tmpSub := filepath.Join(scratchDir, "tmp")
	for _, d := range []string{homeDir, goPathDir, modCacheDir, tmpSub} {
		_ = os.MkdirAll(d, 0o700)
	}
	seedEnv := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + homeDir,
		"GOPATH=" + goPathDir,
		"GOMODCACHE=" + modCacheDir,
		"GOCACHE=" + tmpDir,
		"TMPDIR=" + tmpSub,
		"GOENV=off",
		"GOWORK=off",
		"GOPROXY=off",
		"GOSUMDB=off",
	}
	if prof.GoRoot != "" {
		seedEnv = append(seedEnv, "GOROOT="+prof.GoRoot)
	}
	if prof.GOOS != "" {
		seedEnv = append(seedEnv, "GOOS="+prof.GOOS)
	}
	if prof.GOARCH != "" {
		seedEnv = append(seedEnv, "GOARCH="+prof.GOARCH)
	}
	if prof.CGOEnabled != "" {
		seedEnv = append(seedEnv, "CGO_ENABLED="+prof.CGOEnabled)
	}
	if prof.GOAMD64 != "" {
		seedEnv = append(seedEnv, "GOAMD64="+prof.GOAMD64)
	}
	if prof.Trimpath {
		seedEnv = append(seedEnv, "GOFLAGS=-trimpath")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	c1 := osexec.CommandContext(ctx, prof.GoBin, "test", "-c", "-o", os.DevNull, "testing/iotest")
	c1.Dir = scratchDir
	c1.Env = seedEnv
	if out, err := c1.CombinedOutput(); err != nil {
		_ = removeDirTreeForce(tmpDir)
		return "", "failed", fmt.Sprintf("go test -c testing/iotest: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	c2 := osexec.CommandContext(ctx, prof.GoBin, "vet", "testing/iotest")
	c2.Dir = scratchDir
	c2.Env = seedEnv
	_ = c2.Run()

	_ = os.Remove(buildMarker)
	nowStr := time.Now().UTC().Format(time.RFC3339Nano) + "\n"
	if err := os.WriteFile(filepath.Join(tmpDir, ".stamp"), []byte(nowStr), 0o600); err != nil {
		_ = removeDirTreeForce(tmpDir)
		return "", "failed", fmt.Sprintf("write seed stamp: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, stdlibSeedMarkerFile), []byte(stdlibSeedMarkerPrefix+key+"\n"), 0o600); err != nil {
		_ = removeDirTreeForce(tmpDir)
		return "", "failed", fmt.Sprintf("write seed ownership marker: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, ".ready"), []byte(key+"\n"), 0o600); err != nil {
		_ = removeDirTreeForce(tmpDir)
		return "", "failed", fmt.Sprintf("write seed ready marker: %v", err)
	}

	if _, lerr := os.Lstat(targetDir); lerr == nil {
		_ = removeDirTreeForce(tmpDir)
		if isOwnedStdlibSeedDir(targetDir, key) {
			_ = os.WriteFile(touchStamp, []byte(nowStr), 0o600)
			evictExcessStdlibSeeds(ownedRoot, maxSeeds, key)
			return targetDir, "reused", ""
		}
		return "", "skipped", fmt.Sprintf("%v: existing %s lacks valid seed markers", errStdlibCacheOwnershipMismatch, targetDir)
	}

	if err := os.Rename(tmpDir, targetDir); err != nil {
		// Another concurrent process may have published targetDir first.
		_ = removeDirTreeForce(tmpDir)
		if isOwnedStdlibSeedDir(targetDir, key) {
			_ = os.WriteFile(touchStamp, []byte(nowStr), 0o600)
			evictExcessStdlibSeeds(ownedRoot, maxSeeds, key)
			return targetDir, "reused", ""
		}
		return "", "failed", fmt.Sprintf("publish stdlib seed dir: %v", err)
	}
	evictExcessStdlibSeeds(ownedRoot, maxSeeds, key)
	return targetDir, "built", ""
}

// ProbeSandbox checks once whether this Linux host supports unprivileged
// user+mount namespace isolation with read-only bind-mounts and pivot_root.
func ProbeSandbox() error {
	sandboxProbeOnce.Do(func() {
		if _, err := osexec.LookPath("unshare"); err != nil {
			sandboxProbeErr = fmt.Errorf("%w: unshare not found", ErrSandboxUnavailable)
			return
		}
		tmpDir, err := os.MkdirTemp("", "gs-sandbox-probe-*")
		if err != nil {
			sandboxProbeErr = fmt.Errorf("%w: %v", ErrSandboxUnavailable, err)
			return
		}
		defer os.RemoveAll(tmpDir)
		newRoot := filepath.Join(tmpDir, "root")
		wsDir := filepath.Join(tmpDir, "ws")
		if err := os.MkdirAll(newRoot, 0o755); err != nil {
			sandboxProbeErr = fmt.Errorf("%w: %v", ErrSandboxUnavailable, err)
			return
		}
		if err := os.MkdirAll(wsDir, 0o755); err != nil {
			sandboxProbeErr = fmt.Errorf("%w: %v", ErrSandboxUnavailable, err)
			return
		}
		probeScript := `
set -eu
mount --make-rprivate /
mount -t tmpfs tmpfs "$1"
mkdir -p "$1/oldroot" "$1/proc" "$1/workspace"
for dir in usr bin sbin lib lib64; do
  if [ -e "/$dir" ] || [ -L "/$dir" ]; then
    if [ -L "/$dir" ]; then
      ln -s "$(readlink "/$dir")" "$1/$dir"
    else
      mkdir -p "$1/$dir"
      mount --rbind "/$dir" "$1/$dir"
      mount -o remount,bind,ro "$1/$dir" 2>/dev/null || true
    fi
  fi
done
mount --rbind /proc "$1/proc"
mount --rbind "$2" "$1/workspace"
mount -o remount,bind,ro "$1/workspace"
cd "$1"
pivot_root . oldroot
umount -l /oldroot
rmdir /oldroot
if touch /workspace/.probe_write 2>/dev/null; then
  exit 42
fi
`
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := osexec.CommandContext(ctx, "unshare", "-r", "-m", "/bin/sh", "-c", probeScript, "--", newRoot, wsDir)
		if out, err := cmd.CombinedOutput(); err != nil {
			sandboxProbeErr = fmt.Errorf("%w: %v (%s)", ErrSandboxUnavailable, err, strings.TrimSpace(string(out)))
		}
	})
	return sandboxProbeErr
}

// FilesystemIsolated reports whether this SandboxExecutor provides strict,
// hermetic isolation (kernel namespaces available, no mutable persistent
// GoCacheDir, and no unkeyed ExtraReadOnlyPaths).
func (s *SandboxExecutor) FilesystemIsolated() bool {
	if s == nil || strings.TrimSpace(s.GoCacheDir) != "" || len(s.ExtraReadOnlyPaths) > 0 {
		return false
	}
	return ProbeSandbox() == nil
}

// IsolationPolicy returns the backend policy identity when strict isolation is
// active, or "" when strict isolation is withheld.
func (s *SandboxExecutor) IsolationPolicy() string {
	if !s.FilesystemIsolated() {
		return ""
	}
	return IsolationPolicyLinuxSandboxV4
}

// RequiresMaterializedTree reports true because strict reuse requires executing
// against an immutable, timestamp- and mode-normalized materialized tree rather
// than a live host bind mount.
func (s *SandboxExecutor) RequiresMaterializedTree() bool {
	return true
}

// sandboxBootstrapScript sets up the isolated tmpfs root, binds system dirs
// read-only, binds the materialized workspace read-only at /workspace, binds
// the content-verified staged module cache read-only at /gomodcache (or leaves
// an empty read-only /gomodcache), overlays or copies a read-only $GOROOT-only
// stdlib GOCACHE seed into ephemeral tmpfs at /tmp/gocache, optionally binds a
// rewritten Go -overlay JSON read-only at /tmp/.gs-overlay.json, pivots root,
// sets deterministic umask 0022, writes seed diagnostics to the ready sentinel
// and unmounts it, then execs the target command.
//
// Arguments:
//
//	$1 = newroot mountpoint
//	$2 = workspace mount source directory (materialized immutable tree or live workspace)
//	$3 = canonical sandbox working directory inside /workspace
//	$4 = ready sentinel file path (on host)
//	$5 = optional writable GOCACHE dir (or "" for fresh tmpfs /tmp/gocache)
//	$6 = optional read-only toolchain-keyed $GOROOT stdlib GOCACHE seed dir (or "")
//	$7 = optional staged read-only modcache dir mounted at /gomodcache (or "")
//	$8 = host trace output file path (or "")
//	$9 = "1" to bring up loopback interface in isolated netns, else "0"
//	$10 = optional rewritten Go -overlay JSON file on host (or "")
//	$11.. before "--" = read-only toolchain dirs (GOROOT, optional ExtraReadOnlyPaths)
//	after "--" = target argv to exec
const sandboxBootstrapScript = `
set -eu
umask 0022
ORIG_PATH_SET=0
ORIG_PATH=""
if [ "${PATH+set}" = "set" ]; then
  ORIG_PATH_SET=1
  ORIG_PATH="$PATH"
fi
export PATH="/usr/sbin:/sbin:/usr/bin:/bin${ORIG_PATH:+:$ORIG_PATH}"
NEWROOT="$1"
MOUNT_SRC="$2"
SANDBOX_WORKDIR="$3"
READY_FILE="$4"
GOCACHE_HOST="$5"
GOCACHE_SEED="$6"
MODCACHE_SRC="$7"
TRACE_HOST="$8"
INIT_LO="$9"
OVERLAY_HOST="${10}"
shift 10

if [ "$INIT_LO" = "1" ]; then
  if command -v ip >/dev/null 2>&1; then
    ip link set lo up 2>/dev/null || true
  fi
fi

mount --make-rprivate /
mount -t tmpfs tmpfs "$NEWROOT"
mkdir -p "$NEWROOT/oldroot" "$NEWROOT/tmp" "$NEWROOT/tmp/home" "$NEWROOT/tmp/gopath" "$NEWROOT/tmp/gocache" "$NEWROOT/tmp/xdg-cache" "$NEWROOT/proc" "$NEWROOT/dev" "$NEWROOT/workspace" "$NEWROOT/gomodcache"

for dir in usr bin sbin lib lib64 etc; do
  if [ -e "/$dir" ] || [ -L "/$dir" ]; then
    if [ -L "/$dir" ]; then
      ln -s "$(readlink "/$dir")" "$NEWROOT/$dir"
    else
      mkdir -p "$NEWROOT/$dir"
      mount --rbind "/$dir" "$NEWROOT/$dir"
      mount -o remount,bind,ro "$NEWROOT/$dir" 2>/dev/null || true
    fi
  fi
done

# Bind read-only toolchain paths passed before "--".
while [ "$#" -gt 0 ]; do
  arg="$1"
  shift
  if [ "$arg" = "--" ]; then
    break
  fi
  if [ -d "$arg" ]; then
    mkdir -p "$NEWROOT$arg"
    mount --rbind "$arg" "$NEWROOT$arg"
    mount -o remount,bind,ro "$NEWROOT$arg" 2>/dev/null || true
  fi
done

# Bind optional persistent Go build cache writable at /tmp/gocache (withholds strict reuse),
# OR overlay a read-only $GOROOT-only stdlib seed beneath an ephemeral tmpfs upperdir,
# falling back to copying the read-only seed into ephemeral tmpfs if overlayfs is blocked
# (e.g. nested Docker overlayfs). Record exact mode and fallback reason in ready sentinel.
SEED_MODE="empty"
SEED_REASON=""
if [ -n "$GOCACHE_HOST" ] && [ -d "$GOCACHE_HOST" ]; then
  mount --bind "$GOCACHE_HOST" "$NEWROOT/tmp/gocache"
  SEED_MODE="persistent_host"
elif [ -n "$GOCACHE_SEED" ] && [ -d "$GOCACHE_SEED" ]; then
  mkdir -p "$NEWROOT/.gs-gocache/lower" "$NEWROOT/.gs-gocache/upper" "$NEWROOT/.gs-gocache/work"
  mount --rbind "$GOCACHE_SEED" "$NEWROOT/.gs-gocache/lower"
  mount -o remount,bind,ro "$NEWROOT/.gs-gocache/lower" 2>/dev/null || true
  if mount -t overlay overlay -o "userxattr,lowerdir=$NEWROOT/.gs-gocache/lower,upperdir=$NEWROOT/.gs-gocache/upper,workdir=$NEWROOT/.gs-gocache/work" "$NEWROOT/tmp/gocache" 2>"$NEWROOT/tmp/.gs-ov.err"; then
    SEED_MODE="overlay_userxattr"
  elif mount -t overlay overlay -o "lowerdir=$NEWROOT/.gs-gocache/lower,upperdir=$NEWROOT/.gs-gocache/upper,workdir=$NEWROOT/.gs-gocache/work" "$NEWROOT/tmp/gocache" 2>>"$NEWROOT/tmp/.gs-ov.err"; then
    SEED_MODE="overlay"
  else
    OV_ERR="$(tr '\n' ' ' < "$NEWROOT/tmp/.gs-ov.err" 2>/dev/null || true)"
    umount -l "$NEWROOT/.gs-gocache/lower" 2>/dev/null || true
    if cp -a "$GOCACHE_SEED/." "$NEWROOT/tmp/gocache/" 2>"$NEWROOT/tmp/.gs-cp.err"; then
      SEED_MODE="tmpfs_copy"
      SEED_REASON="overlay mount failed (${OV_ERR}); copied stdlib seed into ephemeral tmpfs"
    else
      CP_ERR="$(tr '\n' ' ' < "$NEWROOT/tmp/.gs-cp.err" 2>/dev/null || true)"
      SEED_MODE="empty_fallback"
      SEED_REASON="overlay mount failed (${OV_ERR}); tmpfs copy failed (${CP_ERR})"
    fi
  fi
  rm -f "$NEWROOT/tmp/.gs-ov.err" "$NEWROOT/tmp/.gs-cp.err"
fi

# Bind staged content-verified module cache READ-ONLY at /gomodcache (or keep empty read-only).
if [ -n "$MODCACHE_SRC" ] && [ -d "$MODCACHE_SRC" ]; then
  mount --rbind "$MODCACHE_SRC" "$NEWROOT/gomodcache"
  mount -o remount,bind,ro "$NEWROOT/gomodcache"
else
  chmod 0555 "$NEWROOT/gomodcache"
fi

# Bind optional rewritten Go -overlay JSON file READ-ONLY at /tmp/.gs-overlay.json.
if [ -n "$OVERLAY_HOST" ] && [ -f "$OVERLAY_HOST" ]; then
  touch "$NEWROOT/tmp/.gs-overlay.json"
  mount --bind "$OVERLAY_HOST" "$NEWROOT/tmp/.gs-overlay.json"
  mount -o remount,bind,ro "$NEWROOT/tmp/.gs-overlay.json" 2>/dev/null || true
fi

# Bind optional strace output file writable at /tmp/.gs-strace.log.
if [ -n "$TRACE_HOST" ]; then
  touch "$NEWROOT/tmp/.gs-strace.log"
  mount --bind "$TRACE_HOST" "$NEWROOT/tmp/.gs-strace.log"
fi

# Bind ready sentinel file at /tmp/.gs-sb-ready (unmounted before exec).
touch "$NEWROOT/tmp/.gs-sb-ready"
mount --bind "$READY_FILE" "$NEWROOT/tmp/.gs-sb-ready"

# Bind-mount the workspace tree READ-ONLY at canonical /workspace (fail closed if remount fails).
mount --rbind "$MOUNT_SRC" "$NEWROOT/workspace"
mount -o remount,bind,ro "$NEWROOT/workspace"

# Bind minimal /dev nodes and /proc.
for dev in null zero urandom random full tty; do
  if [ -e "/dev/$dev" ]; then
    touch "$NEWROOT/dev/$dev"
    mount --bind "/dev/$dev" "$NEWROOT/dev/$dev"
  fi
done
ln -s /proc/self/fd "$NEWROOT/dev/fd"
ln -s /proc/self/fd/0 "$NEWROOT/dev/stdin"
ln -s /proc/self/fd/1 "$NEWROOT/dev/stdout"
ln -s /proc/self/fd/2 "$NEWROOT/dev/stderr"
mount --rbind /proc "$NEWROOT/proc"

cd "$NEWROOT"
pivot_root . oldroot
umount -l /oldroot
rmdir /oldroot

# Mark sandbox ready (with seed mount diagnostics) and hide sentinel mount from child process.
printf 'ok\nseed_mode=%s\nseed_reason=%s\n' "$SEED_MODE" "$SEED_REASON" > /tmp/.gs-sb-ready
umount /tmp/.gs-sb-ready
rm -f /tmp/.gs-sb-ready

umask 0022
if [ "$ORIG_PATH_SET" = "1" ]; then
  export PATH="$ORIG_PATH"
else
  unset PATH
fi
cd "$SANDBOX_WORKDIR"
exec "$@"
`

// Run executes req inside an isolated Linux mount (and optional network)
// namespace with read-only /workspace, read-only /gomodcache, deterministic
// umask 0022, and fresh ephemeral scratch.
func (s *SandboxExecutor) Run(ctx context.Context, req CommandRequest) CommandResult {
	if len(req.Argv) == 0 {
		return CommandResult{ExitCode: 1, Output: "empty command"}
	}
	if err := ProbeSandbox(); err != nil {
		return CommandResult{ExitCode: 1, Output: err.Error(), FilesystemIsolated: false}
	}
	wsRoot := req.WorkspaceRoot
	if wsRoot == "" {
		wsRoot = req.WorkDir
	}
	if wsRoot == "" {
		return CommandResult{ExitCode: 1, Output: "sandbox requires WorkspaceRoot"}
	}
	wsCanon, err := canonicalSandboxPath(wsRoot)
	if err != nil {
		return CommandResult{ExitCode: 1, Output: fmt.Sprintf("resolve workspace root: %v", err)}
	}
	workDir := req.WorkDir
	if workDir == "" {
		workDir = wsCanon
	}
	workDirCanon, err := canonicalSandboxPath(workDir)
	if err != nil {
		return CommandResult{ExitCode: 1, Output: fmt.Sprintf("resolve workdir: %v", err)}
	}
	if !isSubpath(wsCanon, workDirCanon) {
		return CommandResult{
			ExitCode: 1,
			Output:   fmt.Sprintf("sandbox slice boundary violation: workdir %q escapes workspace %q", workDirCanon, wsCanon),
		}
	}

	relWorkDir, rerr := filepath.Rel(wsCanon, workDirCanon)
	if rerr != nil {
		return CommandResult{ExitCode: 1, Output: fmt.Sprintf("compute relative workdir: %v", rerr)}
	}
	sandboxWorkDir := SandboxWorkspaceMount
	if relWorkDir != "." && relWorkDir != "" {
		sandboxWorkDir = path.Join(SandboxWorkspaceMount, filepath.ToSlash(relWorkDir))
	}

	mountSrc := wsCanon
	usedMaterialized := false
	if mat := strings.TrimSpace(req.MaterializedWorkspaceRoot); mat != "" {
		matCanon, merr := canonicalSandboxPath(mat)
		if merr != nil {
			return CommandResult{ExitCode: 1, Output: fmt.Sprintf("resolve materialized workspace root: %v", merr)}
		}
		info, serr := os.Stat(matCanon)
		if serr != nil || !info.IsDir() {
			return CommandResult{ExitCode: 1, Output: fmt.Sprintf("invalid materialized workspace root %q", matCanon)}
		}
		mountSrc = matCanon
		usedMaterialized = true
	}

	modCacheSrc := ""
	if mc := strings.TrimSpace(req.MaterializedModCacheRoot); mc != "" {
		mcCanon, merr := canonicalSandboxPath(mc)
		if merr != nil {
			return CommandResult{ExitCode: 1, Output: fmt.Sprintf("resolve materialized modcache root: %v", merr)}
		}
		info, serr := os.Stat(mcCanon)
		if serr != nil || !info.IsDir() {
			return CommandResult{ExitCode: 1, Output: fmt.Sprintf("invalid materialized modcache root %q", mcCanon)}
		}
		modCacheSrc = mcCanon
	}

	waitDelay := s.WaitDelay
	if waitDelay <= 0 {
		waitDelay = 5 * time.Second
	}

	// Build a strictly closed, deterministic environment inside the sandbox.
	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			if !graph.IsRuntimeHostEnvVar(k) || graph.IsTrackedBuildEnvVar(k) {
				continue
			}
			envMap[k] = v
		}
	}
	for _, strip := range s.StripEnv {
		delete(envMap, strip)
	}
	for k, v := range req.TargetEnv {
		if v == "" {
			delete(envMap, k)
		} else {
			envMap[k] = v
		}
	}
	for k, v := range req.ExtraEnv {
		if v == "" {
			delete(envMap, k)
		} else {
			envMap[k] = v
		}
	}

	// Translate workspace-local path variables (such as GOWORK and GOENV) from
	// host checkout paths to their canonical /workspace equivalents AFTER merging
	// TargetEnv and ExtraEnv so default go.work discovery and explicit overrides
	// both resolve cleanly inside the sandbox.
	envMap = graph.CanonicalizeEnvForMount(envMap, wsRoot, SandboxWorkspaceMount)

	// Populate GOROOT if absent. NEVER mount or expose host GOPATH or host GOMODCACHE!
	if envMap["GOROOT"] == "" {
		if gr := detectHostGoRoot(); gr != "" {
			envMap["GOROOT"] = gr
		}
	}

	// Always bind mutable/host-specific paths to canonical isolated sandbox locations.
	envMap["HOME"] = "/tmp/home"
	envMap["GOPATH"] = "/tmp/gopath"
	envMap["GOMODCACHE"] = SandboxModCacheMount
	envMap["GOPROXY"] = "off"
	envMap["GOSUMDB"] = "off"
	envMap["TMPDIR"] = "/tmp"
	envMap["TEMP"] = "/tmp"
	envMap["TMP"] = "/tmp"
	envMap["XDG_CACHE_HOME"] = "/tmp/xdg-cache"
	envMap["GOCACHE"] = "/tmp/gocache"
	if envMap["GOENV"] == "" {
		envMap["GOENV"] = "off"
	}
	// Redirect language toolchain caches/bytecode away from read-only /workspace
	// into ephemeral tmpfs /tmp so valid Python/Rust/JS/Zig projects run cleanly
	// under strict sandbox isolation.
	if envMap["PYTHONPYCACHEPREFIX"] == "" {
		envMap["PYTHONPYCACHEPREFIX"] = "/tmp/pycache"
	}
	if envMap["CARGO_TARGET_DIR"] == "" {
		envMap["CARGO_TARGET_DIR"] = "/tmp/cargo-target"
	}
	if envMap["npm_config_cache"] == "" {
		envMap["npm_config_cache"] = "/tmp/npm-cache"
	}
	if envMap["ZIG_LOCAL_CACHE_DIR"] == "" {
		envMap["ZIG_LOCAL_CACHE_DIR"] = "/tmp/zig-cache"
	}
	if envMap["ZIG_GLOBAL_CACHE_DIR"] == "" {
		envMap["ZIG_GLOBAL_CACHE_DIR"] = "/tmp/zig-global-cache"
	}

	// Mount ONLY GOROOT (if outside /usr) and explicit ExtraReadOnlyPaths (which
	// withhold strict reuse). NEVER mount host GOMODCACHE, GOPATH, or arbitrary PATH dirs.
	roPaths := collectSandboxReadOnlyPaths(wsCanon, mountSrc, envMap, s.ExtraReadOnlyPaths)

	resolvedBin, binErr := resolveSandboxBinaryStrict(wsCanon, mountSrc, workDirCanon, req.Argv[0], envMap["PATH"], envMap["GOROOT"], roPaths)
	if binErr != nil {
		return CommandResult{
			ExitCode:           1,
			Output:             binErr.Error(),
			FilesystemIsolated: false,
		}
	}

	// Per-action scratch directory on host for mountpoint, ready sentinel, and optional trace log.
	metaDir, err := os.MkdirTemp("", "gs-sb-*")
	if err != nil {
		return CommandResult{ExitCode: 1, Output: fmt.Sprintf("create sandbox temp dir: %v", err)}
	}
	defer os.RemoveAll(metaDir)

	newRoot := filepath.Join(metaDir, "root")
	if err := os.MkdirAll(newRoot, 0o755); err != nil {
		return CommandResult{ExitCode: 1, Output: fmt.Sprintf("create sandbox root: %v", err)}
	}
	readyFile := filepath.Join(metaDir, "ready")
	if err := os.WriteFile(readyFile, nil, 0o600); err != nil {
		return CommandResult{ExitCode: 1, Output: fmt.Sprintf("create sandbox sentinel: %v", err)}
	}

	goCacheHost := ""
	hasPersistentGoCache := false
	if strings.TrimSpace(s.GoCacheDir) != "" {
		if absGC, gerr := canonicalSandboxPath(s.GoCacheDir); gerr == nil {
			if mkErr := os.MkdirAll(absGC, 0o755); mkErr == nil && !isSubpath(wsCanon, absGC) && !isSubpath(mountSrc, absGC) {
				goCacheHost = absGC
				hasPersistentGoCache = true
			}
		}
	}

	seedDiag := SandboxSeedStatus{SeedState: "skipped"}
	goCacheSeed := ""
	if !hasPersistentGoCache && filepath.Base(resolvedBin) == "go" {
		trimpath := graph.HasGoTrimpathFlag(envMap["GOFLAGS"])
		for _, a := range req.Argv[1:] {
			if a == "-trimpath" || a == "--trimpath" {
				trimpath = true
			}
		}
		dir, st, berr := ensureStdlibGoCacheSeedForProfile(s.effectiveStdlibCacheRoot(), s.effectiveMaxStdlibSeeds(), stdlibSeedProfile{
			GoBin:      resolvedBin,
			GoRoot:     envMap["GOROOT"],
			GOOS:       envMap["GOOS"],
			GOARCH:     envMap["GOARCH"],
			CGOEnabled: envMap["CGO_ENABLED"],
			GOAMD64:    envMap["GOAMD64"],
			Trimpath:   trimpath,
		})
		goCacheSeed = dir
		seedDiag.SeedState = st
		seedDiag.SeedDir = dir
		seedDiag.SeedBuildError = berr
	}

	// If GOFLAGS supplies -overlay=<path> pointing inside the workspace, rewrite
	// any absolute host checkout paths inside its Replace mapping to canonical
	// /workspace/... equivalents and bind-mount the rewritten JSON read-only at
	// /tmp/.gs-overlay.json. Reject any rewrite that merges distinct keys into
	// the same canonical path (matching Go's duplicate overlay path rejection).
	overlayHost := ""
	if gf := envMap["GOFLAGS"]; gf != "" {
		if ovVal, ok := graph.ExtractGoFlagValue(gf, "overlay"); ok && ovVal != "" {
			stagedOv, staged, stageErr := stageSandboxOverlayFile(ovVal, wsRoot, wsCanon, workDirCanon, sandboxWorkDir, mountSrc, metaDir)
			if stageErr != nil {
				return CommandResult{
					ExitCode:           1,
					Output:             stageErr.Error(),
					FilesystemIsolated: false,
				}
			}
			if staged {
				overlayHost = stagedOv
				envMap["GOFLAGS"] = graph.ReplaceGoFlagValue(gf, "overlay", "/tmp/.gs-overlay.json")
			}
		}
	}

	traceHost := ""
	useStrace := false
	if req.TraceDeps {
		if stracePath, serr := osexec.LookPath("strace"); serr == nil && stracePath != "" {
			traceHost = filepath.Join(metaDir, "strace.log")
			if werr := os.WriteFile(traceHost, nil, 0o600); werr == nil {
				useStrace = true
			}
		}
	}

	envSlice := make([]string, 0, len(envMap))
	for k, v := range envMap {
		envSlice = append(envSlice, k+"="+v)
	}
	sort.Strings(envSlice)

	unshareArgs := []string{"-r", "-m"}
	initLo := "0"
	if s.IsolateNetwork {
		unshareArgs = append(unshareArgs, "-n")
		initLo = "1"
	}
	unshareArgs = append(unshareArgs,
		"/bin/sh", "-c", sandboxBootstrapScript, "--",
		newRoot,
		mountSrc,
		sandboxWorkDir,
		readyFile,
		goCacheHost,
		goCacheSeed,
		modCacheSrc,
		traceHost,
		initLo,
		overlayHost,
	)
	unshareArgs = append(unshareArgs, roPaths...)
	unshareArgs = append(unshareArgs, "--")
	if useStrace {
		unshareArgs = append(unshareArgs,
			"strace",
			"-f", "-y", "-s", "4096", "-qq",
			"-o", "/tmp/.gs-strace.log",
			"-e", "trace=openat,openat2,newfstatat,stat,lstat,statx,access,faccessat,faccessat2,readlink,readlinkat,getdents,getdents64,mkdir,mkdirat,chdir,fchdir,execve,execveat,clone,clone3,fork,vfork",
			"--",
		)
	}
	unshareArgs = append(unshareArgs, resolvedBin)
	unshareArgs = append(unshareArgs, req.Argv[1:]...)

	cmd := osexec.CommandContext(ctx, "unshare", unshareArgs...)
	cmd.Dir = workDirCanon
	cmd.WaitDelay = waitDelay
	cmd.Env = envSlice
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	runErr := cmd.Run()
	exitCode := 0
	if runErr != nil && !errors.Is(runErr, osexec.ErrWaitDelay) {
		var exitErr *osexec.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
			out.WriteString("\n" + runErr.Error())
		}
	} else if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() != 0 {
		exitCode = cmd.ProcessState.ExitCode()
	}

	readyBytes, _ := os.ReadFile(readyFile)
	readyOK, mountMode, mountReason := parseReadySentinel(string(readyBytes))
	seedDiag.MountMode = mountMode
	if mountReason != "" {
		seedDiag.FallbackReason = mountReason
	} else if seedDiag.SeedBuildError != "" {
		seedDiag.FallbackReason = seedDiag.SeedBuildError
	}
	s.recordSeedStatus(seedDiag)

	// Report strict isolation ONLY when kernel setup succeeded against a
	// materialized immutable tree with no persistent mutable GoCacheDir and no
	// unkeyed ExtraReadOnlyPaths.
	strictIsolated := readyOK && usedMaterialized && !hasPersistentGoCache && len(s.ExtraReadOnlyPaths) == 0
	policy := ""
	if strictIsolated {
		policy = IsolationPolicyLinuxSandboxV4
	}

	seedDiagCopy := seedDiag
	res := CommandResult{
		ExitCode:           exitCode,
		Output:             out.String(),
		FilesystemIsolated: strictIsolated,
		IsolationPolicy:    policy,
		SandboxDiag:        &seedDiagCopy,
	}
	if req.TraceDeps {
		if !useStrace || !readyOK {
			res.Trace = &TraceResult{
				Incomplete: true,
				Reason:     "strace unavailable inside sandbox",
			}
		} else {
			pol := collectExternalTracePolicy(resolvedBin, envSlice)
			tr, parsed := parseStraceLog(traceHost, SandboxWorkspaceMount, sandboxWorkDir, pol)
			if !parsed || tr == nil {
				res.Trace = &TraceResult{
					Incomplete: true,
					Reason:     "failed to parse sandbox strace log",
				}
			} else {
				res.Trace = tr
			}
		}
	}
	return res
}

func parseReadySentinel(raw string) (ok bool, seedMode, seedReason string) {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "ok" {
		return false, "", ""
	}
	ok = true
	for _, line := range lines[1:] {
		if v, found := strings.CutPrefix(line, "seed_mode="); found {
			seedMode = strings.TrimSpace(v)
		} else if v, found := strings.CutPrefix(line, "seed_reason="); found {
			seedReason = strings.TrimSpace(v)
		}
	}
	return ok, seedMode, seedReason
}

func stageSandboxOverlayFile(overlayVal, wsRoot, wsCanon, workDirCanon, sandboxWorkDir, mountSrc, metaDir string) (string, bool, error) {
	if overlayVal == "" {
		return "", false, nil
	}
	var hostPath string
	switch {
	case overlayVal == SandboxWorkspaceMount:
		return "", false, nil
	case strings.HasPrefix(overlayVal, SandboxWorkspaceMount+"/"):
		rel := strings.TrimPrefix(overlayVal, SandboxWorkspaceMount+"/")
		cand := filepath.Clean(filepath.Join(mountSrc, filepath.FromSlash(rel)))
		if isSubpath(mountSrc, cand) {
			hostPath = cand
		}
	case filepath.IsAbs(overlayVal):
		if c, err := canonicalSandboxPath(overlayVal); err == nil && isSubpath(wsCanon, c) {
			if rel, rerr := filepath.Rel(wsCanon, c); rerr == nil {
				hostPath = filepath.Join(mountSrc, rel)
			}
		}
	default:
		cand := filepath.Clean(filepath.Join(workDirCanon, overlayVal))
		if isSubpath(wsCanon, cand) {
			if rel, rerr := filepath.Rel(wsCanon, cand); rerr == nil {
				hostPath = filepath.Join(mountSrc, rel)
			}
		}
	}
	if hostPath == "" {
		return "", false, nil
	}
	raw, err := os.ReadFile(hostPath)
	if err != nil {
		return "", false, nil
	}
	var parsed struct {
		Replace map[string]string `json:"Replace"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", false, nil
	}
	origKeys := make([]string, 0, len(parsed.Replace))
	for k := range parsed.Replace {
		origKeys = append(origKeys, k)
	}
	sort.Strings(origKeys)

	rewritten := make(map[string]string, len(parsed.Replace))
	seenCanon := make(map[string]string, len(parsed.Replace))
	for _, k := range origKeys {
		v := parsed.Replace[k]
		nk := graph.TranslateAbsWorkspacePath(k, wsRoot, SandboxWorkspaceMount)
		if nk == k && wsCanon != wsRoot {
			nk = graph.TranslateAbsWorkspacePath(k, wsCanon, SandboxWorkspaceMount)
		}
		canonKey := nk
		if !filepath.IsAbs(canonKey) {
			canonKey = path.Join(sandboxWorkDir, filepath.ToSlash(canonKey))
		} else {
			canonKey = path.Clean(filepath.ToSlash(canonKey))
		}
		if prevOrig, exists := seenCanon[canonKey]; exists && prevOrig != k {
			return "", false, fmt.Errorf("duplicate paths %s and %s in overlay map (both resolve to %s)", prevOrig, k, canonKey)
		}
		seenCanon[canonKey] = k

		nv := v
		if nv != "" {
			nv = graph.TranslateAbsWorkspacePath(v, wsRoot, SandboxWorkspaceMount)
			if nv == v && wsCanon != wsRoot {
				nv = graph.TranslateAbsWorkspacePath(v, wsCanon, SandboxWorkspaceMount)
			}
		}
		rewritten[nk] = nv
	}
	encoded, err := json.Marshal(struct {
		Replace map[string]string `json:"Replace"`
	}{Replace: rewritten})
	if err != nil {
		return "", false, nil
	}
	dst := filepath.Join(metaDir, "overlay.json")
	if err := os.WriteFile(dst, encoded, 0o600); err != nil {
		return "", false, nil
	}
	return dst, true, nil
}

func canonicalSandboxPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if realPath, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		return filepath.Clean(realPath), nil
	}
	return filepath.Clean(abs), nil
}

func isSubpath(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	rel = filepath.ToSlash(rel)
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, "../") && !filepath.IsAbs(rel))
}

func collectSandboxReadOnlyPaths(wsCanon, mountSrc string, envMap map[string]string, extra []string) []string {
	var candidates []string
	// Mount ONLY GOROOT (if outside /usr) and explicit ExtraReadOnlyPaths
	// (which withhold strict reuse). NEVER mount host GOMODCACHE, GOPATH, or
	// arbitrary PATH directories.
	if v := strings.TrimSpace(envMap["GOROOT"]); v != "" {
		candidates = append(candidates, v)
	}
	candidates = append(candidates, extra...)

	// Never mount broad host roots or temp/user home directories wholesale.
	disallowedRoots := map[string]bool{
		"/":           true,
		"/tmp":        true,
		"/home":       true,
		"/var":        true,
		"/root":       true,
		"/proc":       true,
		"/dev":        true,
		"/sys":        true,
		"/workspace":  true,
		"/gomodcache": true,
	}
	if homeDir, err := os.UserHomeDir(); err == nil && homeDir != "" {
		if hc, cerr := canonicalSandboxPath(homeDir); cerr == nil {
			disallowedRoots[hc] = true
		}
	}
	systemMounted := []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/etc"}

	seen := make(map[string]bool)
	var out []string
	for _, raw := range candidates {
		c, err := canonicalSandboxPath(raw)
		if err != nil || c == "" || seen[c] {
			continue
		}
		if disallowedRoots[c] {
			continue
		}
		// Skip directories already covered by standard system bind-mounts.
		coveredBySystem := false
		for _, sysDir := range systemMounted {
			if isSubpath(sysDir, c) {
				coveredBySystem = true
				break
			}
		}
		if coveredBySystem {
			continue
		}
		// Never mount the workspace, mountSrc, or an ancestor of either as a toolchain dir.
		if isSubpath(c, wsCanon) || isSubpath(wsCanon, c) || isSubpath(c, mountSrc) || isSubpath(mountSrc, c) {
			continue
		}
		info, serr := os.Stat(c)
		if serr != nil || !info.IsDir() {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	sort.Strings(out)
	// Deduplicate nested paths (keep shallower parent dir if both are selected).
	var dedup []string
	for _, p := range out {
		nested := false
		for _, prev := range dedup {
			if isSubpath(prev, p) {
				nested = true
				break
			}
		}
		if !nested {
			dedup = append(dedup, p)
		}
	}
	return dedup
}

func isMountedInSandbox(cand, goroot string, roPaths []string) bool {
	for _, root := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib64"} {
		if isSubpath(root, cand) {
			return true
		}
	}
	if goroot != "" && isSubpath(goroot, cand) {
		return true
	}
	for _, rp := range roPaths {
		if isSubpath(rp, cand) {
			return true
		}
	}
	return false
}

// resolveSandboxBinaryStrict resolves bin identically to host PATH lookup and
// verifies that the resolved executable (and its symlink target, if any) is
// actually mounted inside the sandbox. It NEVER silently falls back to a
// different binary (such as substituting /usr/bin/python3 for an unmounted
// wrapper first on PATH): if the host-resolved executable is outside sandbox
// mounts, it fails closed with an explicit error.
func resolveSandboxBinaryStrict(wsCanon, mountSrc, workDirCanon, bin, pathEnv, goroot string, roPaths []string) (string, error) {
	if bin == "" {
		return "", fmt.Errorf("empty command binary")
	}

	isAccessiblePath := func(p string) (string, bool) {
		c := filepath.Clean(p)
		if isSubpath(wsCanon, c) {
			rel, err := filepath.Rel(wsCanon, c)
			if err != nil {
				return "", false
			}
			if rel == "." || rel == "" {
				return SandboxWorkspaceMount, true
			}
			return path.Join(SandboxWorkspaceMount, filepath.ToSlash(rel)), true
		}
		if isSubpath(mountSrc, c) {
			rel, err := filepath.Rel(mountSrc, c)
			if err != nil {
				return "", false
			}
			if rel == "." || rel == "" {
				return SandboxWorkspaceMount, true
			}
			return path.Join(SandboxWorkspaceMount, filepath.ToSlash(rel)), true
		}
		if isMountedInSandbox(c, goroot, roPaths) {
			return c, true
		}
		return "", false
	}

	mapToSandbox := func(hostPath string) (string, string, bool) {
		sbPath, ok := isAccessiblePath(hostPath)
		if !ok {
			if realPath, rerr := filepath.EvalSymlinks(hostPath); rerr == nil && realPath != hostPath {
				return "", realPath, false
			}
			return "", "", false
		}
		if realPath, rerr := filepath.EvalSymlinks(hostPath); rerr == nil {
			if _, realOK := isAccessiblePath(realPath); !realOK {
				return "", realPath, false
			}
		}
		return sbPath, "", true
	}

	if strings.ContainsRune(bin, filepath.Separator) {
		hostCand := bin
		if !filepath.IsAbs(hostCand) {
			hostCand = filepath.Join(workDirCanon, hostCand)
		}
		hostCand = filepath.Clean(hostCand)
		if _, err := os.Stat(hostCand); err == nil {
			sbPath, badTarget, ok := mapToSandbox(hostCand)
			if ok {
				return sbPath, nil
			}
			if badTarget != "" {
				return "", fmt.Errorf("sandbox cannot execute %q: resolved host executable %q (target %q) is outside sandbox-mounted toolchain paths; refusing to substitute a different binary", bin, hostCand, badTarget)
			}
			return "", fmt.Errorf("sandbox cannot execute %q: resolved host executable %q is outside sandbox-mounted toolchain paths; refusing to substitute a different binary", bin, hostCand)
		}
		return bin, nil
	}

	hostBin := LookPathInDir(workDirCanon, bin, pathEnv)
	if hostBin == "" {
		return "", fmt.Errorf("sandbox cannot execute %q: executable file not found in $PATH", bin)
	}
	sbPath, badTarget, ok := mapToSandbox(hostBin)
	if ok {
		return sbPath, nil
	}
	if badTarget != "" {
		return "", fmt.Errorf("sandbox cannot execute %q: resolved host executable %q (target %q) is outside sandbox-mounted toolchain paths; refusing to substitute a different binary", bin, hostBin, badTarget)
	}
	return "", fmt.Errorf("sandbox cannot execute %q: resolved host executable %q is outside sandbox-mounted toolchain paths; refusing to substitute a different binary", bin, hostBin)
}

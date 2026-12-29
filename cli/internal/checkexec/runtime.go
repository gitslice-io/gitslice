package checkexec

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
)

// RuntimeInfo describes the container runtime checks run under.
type RuntimeInfo struct {
	Path string // the docker, podman, or Apple container binary
	Name string // "docker", "podman", or "container"
	// Rootless is true when the runtime maps container root to the user who
	// runs it, so a container already owns what that user owns.
	Rootless bool
	// PodmanCNI is true for rootless Podman using the legacy CNI network
	// backend (Podman 3.x or explicit CNI), which rejects combining custom CNI
	// networks with --userns=keep-id and cannot run dnsname on --internal.
	PodmanCNI bool
	// Err says why no runtime is usable: none installed, or its daemon does
	// not answer (stopped, or this user may not talk to it).
	Err error
}

// OK reports whether checks can run in containers.
func (r RuntimeInfo) OK() bool { return r.Err == nil && r.Path != "" }

// IsAppleContainer reports whether this runtime is Apple's native macOS
// `container` CLI (https://github.com/apple/container), which runs each
// container in its own lightweight Linux VM on Apple Silicon.
func (r RuntimeInfo) IsAppleContainer() bool { return r.Name == AppleContainerRuntimeName }

func isAppleContainerBinary(binaryPath string) bool {
	return strings.EqualFold(filepath.Base(strings.TrimSpace(binaryPath)), AppleContainerRuntimeName)
}

func isPodmanBinary(binaryPath string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(binaryPath)))
	return base == "podman" || base == "podman.exe"
}

const (
	runtimeProbeTimeout = 15 * time.Second
	// availableRuntimesCacheTTL bounds how long DetectAvailableRuntimes caches
	// probe results so frequent metadata/poll calls do not re-spawn docker/podman
	// info subprocesses thousands of times per day.
	availableRuntimesCacheTTL = 5 * time.Minute
	// ContainerRuntimeEnv selects the preferred container runtime ("auto", "docker", "podman", or "container").
	ContainerRuntimeEnv = "GITSLICE_CONTAINER_RUNTIME"
	// AppleContainerRuntimeName is the CLI binary and runtime name for Apple's native macOS container runtime.
	AppleContainerRuntimeName = "container"
)

type availableRuntimesCacheKey struct {
	pref string
	path string
}

type needsHomeCacheKey struct {
	runtimePath string
	image       string
}

var (
	runtimeMu          sync.Mutex
	runtimeCached      *RuntimeInfo
	runtimeCachedPref  string
	runtimeCachedPath  string
	availRuntimesCache []RuntimeInfo
	availRuntimesKey   availableRuntimesCacheKey
	availRuntimesAt    time.Time
	runtimeNowFn       = time.Now
	needsHomeCache     sync.Map // needsHomeCacheKey -> bool
	runtimeGOOS        = runtime.GOOS
	runtimeGOARCH      = runtime.GOARCH
)

// AppleContainerArch maps the host CPU architecture to the `--arch` flag value
// accepted by Apple's native macOS `container` CLI ("arm64" or "amd64"), or ""
// when the architecture is unsupported.
func AppleContainerArch() string {
	switch runtimeGOARCH {
	case "arm64", "amd64":
		return runtimeGOARCH
	default:
		return ""
	}
}

// ValidateRuntimePreference normalizes a container runtime selector.
// Empty string and "auto" both normalize to "" (auto-detect docker, podman, then Apple container).
// "apple-container" is accepted as an alias for "container".
func ValidateRuntimePreference(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "", "auto":
		return "", nil
	case "docker", "podman", AppleContainerRuntimeName:
		return v, nil
	case "apple-container":
		return AppleContainerRuntimeName, nil
	default:
		return "", fmt.Errorf("invalid container runtime %q (expected auto, docker, podman, or container)", strings.TrimSpace(raw))
	}
}

// ConfiguredRuntimePreference returns the validated runtime selected by
// GITSLICE_CONTAINER_RUNTIME ("" means auto-detect).
func ConfiguredRuntimePreference() (string, error) {
	return ValidateRuntimePreference(os.Getenv(ContainerRuntimeEnv))
}

// DetectRuntime finds docker, podman, or Apple container (respecting
// GITSLICE_CONTAINER_RUNTIME) and asks it for its status, so a runtime whose
// service is down counts as missing. A usable runtime is remembered for the
// process; a missing one is asked for again next time, so starting the runtime
// later is enough.
func DetectRuntime(ctx context.Context) RuntimeInfo {
	pref, err := ConfiguredRuntimePreference()
	if err != nil {
		return RuntimeInfo{Err: err}
	}
	pathEnv := os.Getenv("PATH")
	runtimeMu.Lock()
	defer runtimeMu.Unlock()
	if runtimeCached != nil && runtimeCachedPref == pref && runtimeCachedPath == pathEnv {
		return *runtimeCached
	}
	info := probeRuntimesFor(ctx, pref)
	if info.OK() {
		runtimeCached = &info
		runtimeCachedPref = pref
		runtimeCachedPath = pathEnv
	}
	return info
}

// DetectRuntimeForPreference validates pref via ValidateRuntimePreference and
// probes the requested runtime (or auto-detects docker -> podman -> container
// when pref is "" or "auto").
func DetectRuntimeForPreference(ctx context.Context, pref string) RuntimeInfo {
	normalized, err := ValidateRuntimePreference(pref)
	if err != nil {
		return RuntimeInfo{Err: err}
	}
	return probeRuntimesInOrder(ctx, normalized, defaultRuntimeOrder(), "")
}

// DetectAgentSandboxRuntime selects the container runtime for sandboxed agent
// execution. When pref is an explicit runtime (not "" or "auto"), only that
// runtime is probed. When auto-detecting on darwin/arm64, Apple's native
// `container` runtime (hardware microVM per agent) is preferred before docker
// and podman; on all other platforms docker -> podman -> container is used.
func DetectAgentSandboxRuntime(ctx context.Context, pref string) RuntimeInfo {
	normalized, err := ValidateRuntimePreference(pref)
	if err != nil {
		return RuntimeInfo{Err: err}
	}
	return probeRuntimesInOrder(ctx, normalized, agentSandboxRuntimeOrder(), "")
}

// DetectAvailableRuntimes returns all responding container runtimes allowed by
// GITSLICE_CONTAINER_RUNTIME (docker, podman, and Apple container when
// auto-detecting, or only the pinned runtime when explicitly configured).
// Results are cached for availableRuntimesCacheTTL keyed by
// (GITSLICE_CONTAINER_RUNTIME, PATH) so repeated poll/metadata calls avoid
// redundant subprocess probes while tests changing env vars see fresh results.
func DetectAvailableRuntimes(ctx context.Context) []RuntimeInfo {
	pref, err := ConfiguredRuntimePreference()
	if err != nil {
		return nil
	}
	key := availableRuntimesCacheKey{pref: pref, path: os.Getenv("PATH")}
	runtimeMu.Lock()
	if !availRuntimesAt.IsZero() && availRuntimesKey == key && runtimeNowFn().Sub(availRuntimesAt) < availableRuntimesCacheTTL {
		cached := append([]RuntimeInfo(nil), availRuntimesCache...)
		runtimeMu.Unlock()
		return cached
	}
	runtimeMu.Unlock()

	var out []RuntimeInfo
	if pref != "" {
		info := DetectRuntime(ctx)
		if info.OK() {
			out = []RuntimeInfo{info}
		}
	} else {
		for _, name := range defaultRuntimeOrder() {
			path, err := exec.LookPath(name)
			if err != nil {
				continue
			}
			info := probeRuntime(ctx, name, path)
			if info.OK() {
				out = append(out, info)
			}
		}
	}

	runtimeMu.Lock()
	availRuntimesCache = append([]RuntimeInfo(nil), out...)
	availRuntimesKey = key
	availRuntimesAt = runtimeNowFn()
	if len(out) > 0 && pref == "" {
		if runtimeCached == nil || runtimeCachedPref != "" || runtimeCachedPath != key.path {
			first := out[0]
			runtimeCached = &first
			runtimeCachedPref = ""
			runtimeCachedPath = key.path
		}
	}
	runtimeMu.Unlock()
	return out
}

func defaultRuntimeOrder() []string {
	return []string{"docker", "podman", AppleContainerRuntimeName}
}

func agentSandboxRuntimeOrder() []string {
	if runtimeGOOS == "darwin" && runtimeGOARCH == "arm64" {
		return []string{AppleContainerRuntimeName, "docker", "podman"}
	}
	return defaultRuntimeOrder()
}

func probeRuntimes(ctx context.Context) RuntimeInfo {
	return probeRuntimesFor(ctx, "")
}

func probeRuntimesFor(ctx context.Context, pref string) RuntimeInfo {
	return probeRuntimesInOrder(ctx, pref, defaultRuntimeOrder(), ContainerRuntimeEnv)
}

func probeRuntimesInOrder(ctx context.Context, pref string, order []string, envHint string) RuntimeInfo {
	if pref != "" {
		path, err := exec.LookPath(pref)
		if err != nil {
			if envHint != "" {
				return RuntimeInfo{
					Name: pref,
					Err:  fmt.Errorf("configured container runtime %q not found on PATH (%s=%s)", pref, envHint, pref),
				}
			}
			return RuntimeInfo{
				Name: pref,
				Err:  fmt.Errorf("configured container runtime %q not found on PATH", pref),
			}
		}
		return probeRuntime(ctx, pref, path)
	}
	var firstErr error
	for _, name := range order {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		info := probeRuntime(ctx, name, path)
		if info.OK() {
			return info
		}
		if firstErr == nil {
			firstErr = info.Err
		}
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("no container runtime found (install docker, podman, or Apple container)")
	}
	return RuntimeInfo{Err: firstErr}
}

func probeRuntime(ctx context.Context, name, path string) RuntimeInfo {
	ctx, cancel := context.WithTimeout(ctx, runtimeProbeTimeout)
	defer cancel()
	if name == AppleContainerRuntimeName {
		cmd := exec.CommandContext(ctx, path, "system", "status")
		cmd.Env = containerClientEnv()
		out, err := combinedOutputRuntimeCmd(cmd)
		text := strings.TrimSpace(string(out))
		if err != nil {
			detail := strings.TrimSpace(lastLine(text))
			if detail == "" {
				detail = err.Error()
			}
			return RuntimeInfo{Path: path, Name: name, Err: fmt.Errorf("%s is installed but its system service is not running (run 'container system start'): %s", name, detail)}
		}
		if !strings.Contains(strings.ToLower(text), "running") {
			return RuntimeInfo{Path: path, Name: name, Err: fmt.Errorf("%s is installed but apiserver is not running (run 'container system start')", name)}
		}
		return RuntimeInfo{Path: path, Name: name}
	}
	format := "{{json .SecurityOptions}}"
	if name == "podman" {
		format = "{{.Host.Security.Rootless}}"
	}
	cmd := exec.CommandContext(ctx, path, "info", "--format", format)
	cmd.Env = containerClientEnv()
	out, err := combinedOutputRuntimeCmd(cmd)
	if err != nil {
		detail := strings.TrimSpace(lastLine(string(out)))
		if detail == "" {
			detail = err.Error()
		}
		return RuntimeInfo{Path: path, Name: name, Err: fmt.Errorf("%s is installed but does not answer: %s", name, detail)}
	}
	text := strings.TrimSpace(string(out))
	rootless := strings.Contains(text, "rootless")
	podmanCNI := false
	if name == "podman" {
		rootless = text == "true"
		if rootless {
			podmanCNI = probePodmanCNI(ctx, path)
		}
	}
	return RuntimeInfo{Path: path, Name: name, Rootless: rootless, PodmanCNI: podmanCNI}
}

func probePodmanCNI(ctx context.Context, path string) bool {
	cmd := exec.CommandContext(ctx, path, "info", "--format", "{{.Host.NetworkBackend}}")
	cmd.Env = containerClientEnv()
	out, err := combinedOutputRuntimeCmd(cmd)
	if err != nil {
		// Podman 3.x has no Host.NetworkBackend template field because CNI is
		// its only network backend.
		return strings.Contains(string(out), "NetworkBackend")
	}
	return strings.EqualFold(strings.TrimSpace(string(out)), "cni")
}

// PodmanHealthWarnings inspects a rootless Podman installation for host
// configuration issues known to cause runner deadlocks (SHM semaphore locks
// that leak on SIGKILL, or an old conmon < 2.1 paired with Podman 4+).
func PodmanHealthWarnings(ctx context.Context, rt RuntimeInfo) []string {
	if !rt.OK() || rt.Name != "podman" || !rt.Rootless {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, runtimeProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, rt.Path, "info", "--format", "{{json .}}")
	cmd.Env = containerEnvForRuntime(rt)
	out, err := outputRuntimeCmd(cmd)
	if err != nil {
		return nil
	}
	return podmanHealthWarningsFromInfo(out)
}

type podmanHealthInfo struct {
	Version struct {
		Version string `json:"Version"`
	} `json:"version"`
	Host struct {
		FreeLocks *uint32 `json:"freeLocks"`
		Conmon    struct {
			Path    string `json:"path"`
			Version string `json:"version"`
		} `json:"conmon"`
	} `json:"host"`
}

func podmanHealthWarningsFromInfo(infoJSON []byte) []string {
	var info podmanHealthInfo
	if err := json.Unmarshal(infoJSON, &info); err != nil {
		return nil
	}
	var warnings []string
	if info.Host.FreeLocks != nil {
		warnings = append(warnings, fmt.Sprintf(`using SHM locks (freeLocks=%d); set lock_type = "file" under [engine] in ~/.config/containers/containers.conf to prevent lock deadlocks on killed checks`, *info.Host.FreeLocks))
	}
	podmanMajor, _, podmanOK := parseLeadingMajorMinor(info.Version.Version)
	conmonMajor, conmonMinor, conmonOK := parseConmonVersion(info.Host.Conmon.Version)
	if podmanOK && podmanMajor >= 4 && conmonOK && (conmonMajor < 2 || (conmonMajor == 2 && conmonMinor < 1)) {
		pathNote := ""
		if p := strings.TrimSpace(info.Host.Conmon.Path); p != "" {
			pathNote = " (" + p + ")"
		}
		warnings = append(warnings, fmt.Sprintf(`conmon %d.%d%s is older than 2.1 for Podman %s; set conmon_path under [engine] in ~/.config/containers/containers.conf to a conmon 2.1+ binary`, conmonMajor, conmonMinor, pathNote, strings.TrimSpace(info.Version.Version)))
	}
	return warnings
}

func parseConmonVersion(raw string) (major, minor int, ok bool) {
	// Typical format: "conmon version 2.1.10, commit: ..."
	for _, field := range strings.Fields(raw) {
		trimmed := strings.Trim(field, ",;")
		if maj, min, parsed := parseLeadingMajorMinor(trimmed); parsed {
			return maj, min, true
		}
	}
	return 0, 0, false
}

func parseLeadingMajorMinor(raw string) (major, minor int, ok bool) {
	s := strings.TrimPrefix(strings.TrimSpace(raw), "v")
	parts := strings.Split(s, ".")
	if len(parts) < 2 {
		return 0, 0, false
	}
	maj, err1 := strconv.Atoi(parts[0])
	// Trim any suffix like "-rc1" or "+deb11u1" from the minor segment.
	minorDigits := parts[1]
	for i := 0; i < len(minorDigits); i++ {
		if minorDigits[i] < '0' || minorDigits[i] > '9' {
			minorDigits = minorDigits[:i]
			break
		}
	}
	min, err2 := strconv.Atoi(minorDigits)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return maj, min, true
}

// userArgs make a container run as the daemon's user, so it can read and
// write the tree the daemon materialized and the cache folders it keeps.
// Rootless Docker already maps container root to that user; rootless Podman
// needs keep-id; Apple container runs each container in its own lightweight VM
// with VirtioFS file sharing; a rootful runtime is told the uid and gid.
func userArgs(rt RuntimeInfo) []string {
	if rt.IsAppleContainer() {
		return nil
	}
	if rt.Name == "podman" && rt.Rootless {
		if uid, gid := os.Getuid(), os.Getgid(); uid > 0 {
			return []string{"--userns=keep-id", "--user", fmt.Sprintf("%d:%d", uid, gid)}
		}
		return []string{"--userns=keep-id"}
	}
	if rt.Rootless || runtime.GOOS == "windows" {
		return nil
	}
	uid, gid := os.Getuid(), os.Getgid()
	if uid <= 0 {
		return nil
	}
	return []string{"--user", fmt.Sprintf("%d:%d", uid, gid)}
}

// containerHome is the HOME a check gets when it runs as a user the image
// has no home for.
const containerHome = "/tmp/gitslice-home"

// needsHome reports whether a check running as the daemon's uid should be
// given a HOME: the image sets none, or one that only root can write.
func needsHome(ctx context.Context, rt RuntimeInfo, image string) bool {
	if len(userArgs(rt)) == 0 || rt.Name == "podman" || rt.IsAppleContainer() {
		return false
	}
	if err := workflowspec.ValidateImageRef(image); err != nil {
		return false
	}
	key := needsHomeCacheKey{runtimePath: rt.Path, image: image}
	if cached, ok := needsHomeCache.Load(key); ok {
		return cached.(bool)
	}
	cmd := exec.CommandContext(ctx, rt.Path, "image", "inspect", "--format", "{{range .Config.Env}}{{println .}}{{end}}", "--", image)
	cmd.Env = containerClientEnv()
	out, err := outputRuntimeCmd(cmd)
	if err != nil {
		return true
	}
	need := true
	for _, line := range strings.Split(string(out), "\n") {
		if home, ok := strings.CutPrefix(strings.TrimSpace(line), "HOME="); ok {
			need = home == "" || home == "/" || home == "/root"
			break
		}
	}
	needsHomeCache.Store(key, need)
	return need
}

// CacheRoot is where the folders behind a check's cache paths live.
func CacheRoot() (string, error) {
	if dir := strings.TrimSpace(os.Getenv("GITSLICE_CHECK_CACHE_DIR")); dir != "" {
		return dir, nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("find a cache folder for checks: %w", err)
	}
	return filepath.Join(base, "gitslice", "check-cache"), nil
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

// ContainerEnvForRuntime returns the sanitized host environment for invoking rt,
// adding Podman's unqualified-search-registries fallback when needed.
func ContainerEnvForRuntime(rt RuntimeInfo) []string {
	env := containerClientEnv()
	if rt.Name == "podman" {
		return podmanClientEnv(env)
	}
	return env
}

func containerEnvForRuntime(rt RuntimeInfo) []string {
	return ContainerEnvForRuntime(rt)
}

func containerEnvForBinary(binaryPath string) []string {
	env := containerClientEnv()
	if strings.EqualFold(filepath.Base(strings.TrimSpace(binaryPath)), "podman") {
		return podmanClientEnv(env)
	}
	return env
}

// podmanClientEnv ensures Podman can resolve Docker Hub short image names
// (such as "golang:1.24.1-bookworm" or "node:22-bookworm") on hosts like
// Ubuntu where /etc/containers/registries.conf ships without
// unqualified-search-registries configured. If the caller or host already
// configured registries, their config is preserved untouched.
func podmanClientEnv(base []string) []string {
	return podmanClientEnvWithPaths(base, podmanHostRegistriesPaths())
}

func podmanHostRegistriesPaths() []string {
	var paths []string
	if cfgDir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(cfgDir) != "" {
		paths = append(paths, filepath.Join(cfgDir, "containers", "registries.conf"))
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		p := filepath.Join(home, ".config", "containers", "registries.conf")
		if len(paths) == 0 || paths[0] != p {
			paths = append(paths, p)
		}
	}
	paths = append(paths, "/etc/containers/registries.conf")
	return paths
}

func podmanClientEnvWithPaths(base []string, hostPaths []string) []string {
	for _, entry := range base {
		if key, val, ok := strings.Cut(entry, "="); ok && key == "CONTAINERS_REGISTRIES_CONF" && strings.TrimSpace(val) != "" {
			return base
		}
	}
	for _, p := range hostPaths {
		if hasUnqualifiedSearchRegistries(p) {
			return base
		}
	}
	fallbackPath, err := ensurePodmanFallbackRegistriesConf()
	if err != nil || fallbackPath == "" {
		return base
	}
	return append(append([]string(nil), base...), "CONTAINERS_REGISTRIES_CONF="+fallbackPath)
}

func hasUnqualifiedSearchRegistries(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := rawLine
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = line[:idx]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) != "unqualified-search-registries" {
			continue
		}
		val = strings.TrimSpace(val)
		if strings.HasPrefix(val, "[") && strings.HasSuffix(val, "]") {
			inner := strings.TrimSpace(val[1 : len(val)-1])
			if inner != "" {
				return true
			}
		}
	}
	return false
}

func ensurePodmanFallbackRegistriesConf() (string, error) {
	dir := ""
	if base, err := os.UserCacheDir(); err == nil && strings.TrimSpace(base) != "" {
		dir = filepath.Join(base, "gitslice")
	} else {
		dir = filepath.Join(os.TempDir(), "gitslice")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "podman-registries.conf")
	const content = "# Auto-generated by gitslice because host registries.conf has no unqualified-search-registries.\nunqualified-search-registries = [\"docker.io\"]\n"
	if existing, err := os.ReadFile(path); err == nil && string(existing) == content {
		return path, nil
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// forgetRuntime drops the remembered runtime, for tests that change PATH.
func forgetRuntime() {
	runtimeMu.Lock()
	runtimeCached = nil
	runtimeCachedPref = ""
	runtimeCachedPath = ""
	availRuntimesCache = nil
	availRuntimesKey = availableRuntimesCacheKey{}
	availRuntimesAt = time.Time{}
	runtimeMu.Unlock()
	needsHomeCache.Clear()
}

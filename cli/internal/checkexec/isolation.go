package checkexec

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"gitslice.io/gitslice/contracts/workflowspec"
)

const (
	// MaxContainerMemory and MaxContainerCPUs cap check-supplied resource
	// overrides unless the runner operator configures GITSLICE_CHECK_MAX_MEMORY
	// or GITSLICE_CHECK_MAX_CPUS.
	MaxContainerMemory = "16g"
	MaxContainerCPUs   = "8"

	defaultMaxContainerMemoryBytes int64   = 16 << 30
	defaultMaxContainerCPUs        float64 = 8
)

// RequireContainerChecks reports whether host-mode check execution is disabled
// on this daemon (GITSLICE_CHECKS_REQUIRE_CONTAINER=1 or true).
func RequireContainerChecks() bool {
	v := strings.TrimSpace(os.Getenv("GITSLICE_CHECKS_REQUIRE_CONTAINER"))
	return v == "1" || strings.EqualFold(v, "true")
}

func isBlockedHostEnvKey(key string) bool {
	upper := strings.ToUpper(key)
	if strings.HasPrefix(upper, "LD_") || strings.HasPrefix(upper, "DYLD_") {
		return true
	}
	switch upper {
	case "BASH_ENV", "ENV", "CDPATH", "IFS", "GCONV_PATH", "HOSTALIASES", "LOCALDOMAIN", "RES_OPTIONS", "LOCPATH", "NLSPATH":
		return true
	default:
		return false
	}
}

// containerClientEnv returns a sanitized host environment for invoking the
// docker/podman CLI. Untrusted check/service env vars MUST NEVER be merged here.
func containerClientEnv() []string {
	raw := os.Environ()
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		if strings.ContainsAny(entry, "\r\n\x00") {
			continue
		}
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == "" || isBlockedHostEnvKey(key) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func isSensitiveHostCredentialKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "GS_TOKEN" {
		allow := strings.TrimSpace(os.Getenv("GS_AGENT_ALLOW_GS_TOKEN"))
		return !strings.EqualFold(allow, "1") && !strings.EqualFold(allow, "true")
	}
	switch upper {
	case "GS_SERVICE_PRIVATE_KEY",
		"GS_SERVICE_PRIVATE_KEY_FILE",
		"GITSLICE_TOKEN",
		"GITSLICE_API_TOKEN",
		"GITSLICE_RUNNER_TOKEN",
		"GITSLICE_SECRETS_KEY",
		"GITSLICE_DOORBELL_SECRET",
		"GITSLICE_TRIGGER_SECRET",
		"GITSLICE_WEBHOOK_SECRET",
		"GITSLICE_INTERNAL_TOKEN",
		"CLERK_SECRET_KEY",
		"DATABASE_URL":
		return true
	}
	return false
}

func hostEnv(overrides map[string]string) ([]string, error) {
	if err := workflowspec.ValidateEnvMap(overrides); err != nil {
		return nil, err
	}
	for key := range overrides {
		if isBlockedHostEnvKey(key) {
			return nil, fmt.Errorf("env variable %q is not permitted in check environment", key)
		}
	}
	rawBase := containerClientEnv()
	base := make([]string, 0, len(rawBase))
	for _, entry := range rawBase {
		key, _, _ := strings.Cut(entry, "=")
		if isSensitiveHostCredentialKey(key) {
			continue
		}
		if _, overridden := overrides[key]; overridden {
			continue
		}
		base = append(base, entry)
	}
	return append(base, envPairs(overrides)...), nil
}

// writeContainerEnvFile writes validated container environment variables to a
// 0600 temporary file suitable for docker/podman --env-file.
func writeContainerEnvFile(env map[string]string, defaultHome string) (string, func(), error) {
	if err := workflowspec.ValidateEnvMap(env); err != nil {
		return "", nil, err
	}
	if strings.ContainsAny(defaultHome, "\r\n\x00") {
		return "", nil, fmt.Errorf("invalid container HOME value")
	}
	needHome := defaultHome != ""
	if _, hasHome := env["HOME"]; hasHome {
		needHome = false
	}
	if len(env) == 0 && !needHome {
		return "", func() {}, nil
	}

	f, err := os.CreateTemp("", "gitslice-ci-env-*")
	if err != nil {
		return "", nil, fmt.Errorf("create container env file: %w", err)
	}
	name := f.Name()
	cleanup := sync.OnceFunc(func() {
		_ = os.Remove(name)
	})
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		cleanup()
		return "", nil, fmt.Errorf("chmod container env file: %w", err)
	}

	var b strings.Builder
	if needHome {
		b.WriteString("HOME=")
		b.WriteString(defaultHome)
		b.WriteByte('\n')
	}
	for _, key := range sortedEnvKeys(env) {
		b.WriteString(key)
		b.WriteByte('=')
		b.WriteString(env[key])
		b.WriteByte('\n')
	}
	if _, err := f.WriteString(b.String()); err != nil {
		_ = f.Close()
		cleanup()
		return "", nil, fmt.Errorf("write container env file: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("close container env file: %w", err)
	}
	return name, cleanup, nil
}

func runnerMaxMemoryBytes() int64 {
	if raw := strings.TrimSpace(os.Getenv("GITSLICE_CHECK_MAX_MEMORY")); raw != "" {
		if parsed, err := workflowspec.ParseMemoryBytes(raw); err == nil {
			return parsed
		}
	}
	return defaultMaxContainerMemoryBytes
}

func runnerMaxCPUs() float64 {
	if raw := strings.TrimSpace(os.Getenv("GITSLICE_CHECK_MAX_CPUS")); raw != "" {
		if parsed, err := workflowspec.ParseCPUs(raw); err == nil {
			return parsed
		}
	}
	return defaultMaxContainerCPUs
}

func cappedMemoryLimit(value, fallback string) (string, error) {
	chosen := value
	if chosen == "" {
		chosen = fallback
	}
	bytes, err := workflowspec.ParseMemoryBytes(chosen)
	if err != nil {
		return "", err
	}
	if maxBytes := runnerMaxMemoryBytes(); bytes > maxBytes {
		bytes = maxBytes
	}
	return workflowspec.FormatMemoryBytes(bytes), nil
}

const defaultCgroupControllersPath = "/sys/fs/cgroup/cgroup.controllers"

// cgroupControllersPath is the host root cgroup v2 controller list,
// cgroupV1Root/cgroupV2Root are the cgroup mount points, and procSelfCgroupPath
// is the current process's cgroup membership file; all are vars so tests can
// point them at fixtures.
var (
	cgroupControllersPath = defaultCgroupControllersPath
	cgroupV1Root          = "/sys/fs/cgroup"
	cgroupV2Root          = "/sys/fs/cgroup"
	procSelfCgroupPath    = "/proc/self/cgroup"
)

// cgroupControllerAvailable reports whether the named cgroup controller
// ("memory", "cpu", or "pids") can enforce a limit on this host. A limit
// flag for a controller the host does not have makes the OCI runtime fail
// container creation outright (crun: memory.max: No such file; the pids
// controller is not available), so callers skip that flag instead of
// failing the check before it starts. A sandboxed runner whose cgroup has
// no controllers at all therefore runs checks without resource limits; a
// limit the host cannot enforce is dropped, not faked.
//
// Detection reads the cgroup v2 controller list; when that file is absent
// (cgroup v1) it falls back to the v1 subsystem mounts. When no cgroup
// filesystem is visible at all it assumes every controller is available,
// keeping today's behaviour rather than silently dropping isolation on an
// unknown host.
func cgroupControllerAvailable(name string) bool {
	return cgroupControllerAvailableForRuntime(false, name)
}

// cgroupControllerAvailableForRuntime refines cgroupControllerAvailable for
// rootless runtimes (such as rootless Podman on Linux), where containers run
// inside the user's delegated systemd/cgroup v2 subtree rather than the host
// root cgroup. When the host root has "cpu" but the user's delegated cgroup
// only has "memory pids" (the default on Debian 11 / older systemd hosts),
// passing --cpus fails container startup with exit 126 ("the requested cgroup
// controller `cpu` is not available"). Reading this process's own cgroup v2
// controllers file accurately reflects what rootless containers can enforce.
func cgroupControllerAvailableForRuntime(rootless bool, name string) bool {
	if rootless && cgroupControllersPath == defaultCgroupControllersPath {
		if controllers, ok := readSelfCgroupV2Controllers(); ok {
			return containsField(controllers, name)
		}
	}
	if data, err := os.ReadFile(cgroupControllersPath); err == nil {
		return containsField(string(data), name)
	}
	v1ControlFile := map[string]string{
		"memory": "memory/memory.limit_in_bytes",
		"cpu":    "cpu/cpu.cfs_quota_us",
		"pids":   "pids/pids.max",
	}
	control, ok := v1ControlFile[name]
	if !ok {
		return false
	}
	if _, err := os.Stat(filepath.Join(cgroupV1Root, control)); err == nil {
		return true
	}
	// No v2 list and no v1 subsystem: no cgroup filesystem to consult.
	// Assume the controller exists so the limit stays on.
	if _, err := os.Stat(cgroupV1Root); os.IsNotExist(err) {
		return true
	}
	return false
}

// MissingRootlessCgroupControllers returns the container resource-limit
// controllers ("cpu", "memory", "pids") that are not delegated to the current
// process's cgroup for a rootless runtime. Returns nil for rootful runtimes or
// when all controllers are available.
func MissingRootlessCgroupControllers(rt RuntimeInfo) []string {
	if !rt.OK() || !rt.Rootless {
		return nil
	}
	var missing []string
	for _, name := range []string{"cpu", "memory", "pids"} {
		if !cgroupControllerAvailableForRuntime(true, name) {
			missing = append(missing, name)
		}
	}
	return missing
}

func containsField(list, target string) bool {
	for _, field := range strings.Fields(list) {
		if field == target {
			return true
		}
	}
	return false
}

func readSelfCgroupV2Controllers() (string, bool) {
	raw, err := os.ReadFile(procSelfCgroupPath)
	if err != nil {
		return "", false
	}
	rel := ""
	for _, line := range strings.Split(string(raw), "\n") {
		if path, ok := strings.CutPrefix(strings.TrimSpace(line), "0::"); ok {
			rel = strings.TrimSpace(path)
			break
		}
	}
	if rel == "" || rel == "/" {
		return "", false
	}
	cleanRel := filepath.FromSlash(strings.TrimPrefix(rel, "/"))
	if cleanRel == "" || cleanRel == "." || strings.HasPrefix(cleanRel, "..") {
		return "", false
	}
	target := filepath.Join(cgroupV2Root, cleanRel, "cgroup.controllers")
	data, err := os.ReadFile(target)
	if err != nil {
		return "", false
	}
	return string(data), true
}

func cappedCPULimit(value, fallback string) (string, error) {
	chosen := value
	if chosen == "" {
		chosen = fallback
	}
	cpus, err := workflowspec.ParseCPUs(chosen)
	if err != nil {
		return "", err
	}
	if maxCPUs := runnerMaxCPUs(); cpus > maxCPUs {
		cpus = maxCPUs
	}
	return workflowspec.FormatCPUs(cpus), nil
}

// containerBuildNetworkArgs is the network for building a check's image
// (build: or setup:). Builds always have network, whatever the check's own
// network setting: that is where dependencies are fetched (ci/Dockerfile runs
// go mod download), so that the check itself can run with --network=none.
func containerBuildNetworkArgs() []string {
	if HostNetwork() {
		return []string{"--network=" + hostNetwork}
	}
	return nil
}

// containerBuildTLSArgs lets image-build RUN steps verify TLS through the
// host's MITM egress proxy. When the daemon's environment names a CA bundle
// file (SSL_CERT_FILE, the variable Go honors on Linux), mount it read-only
// at the same path and point the build at it, so steps like go mod download
// trust the proxy's certificate. Without it the build fails at the first
// HTTPS fetch with an x509 unknown-authority error: the build container's
// system roots do not include the proxy CA. Podman-only: docker build has
// no --volume flag. No-op when the variable is unset or the file is absent.
func containerBuildTLSArgs(runtime string) []string {
	if !strings.EqualFold(filepath.Base(strings.TrimSpace(runtime)), "podman") {
		return nil
	}
	ca := strings.TrimSpace(os.Getenv("SSL_CERT_FILE"))
	if ca == "" {
		return nil
	}
	if info, err := os.Stat(ca); err != nil || info.IsDir() {
		return nil
	}
	return []string{"--volume", ca + ":" + ca + ":ro", "--env", "SSL_CERT_FILE=" + ca}
}

// containerRunTLSArgs propagates the host's custom CA bundle (SSL_CERT_FILE)
// into networked check containers read-only so HTTPS clients (curl, node,
// python, cargo, go) trust a host TLS egress proxy without weakening TLS
// verification. No-op when the container has no network or SSL_CERT_FILE is
// unset/missing.
func containerRunTLSArgs(spec workflowspec.ExecSpec, hasNetwork bool) []string {
	if !hasNetwork {
		return nil
	}
	ca := strings.TrimSpace(os.Getenv("SSL_CERT_FILE"))
	if ca == "" || strings.ContainsAny(ca, "\r\n\x00") {
		return nil
	}
	info, err := os.Stat(ca)
	if err != nil || info.IsDir() {
		return nil
	}
	containerCA := "/etc/ssl/certs/gitslice-host-ca.crt"
	if strings.HasPrefix(ca, "/") && !strings.ContainsRune(ca, ':') {
		containerCA = ca
	} else if !isWindowsDrivePath(ca) && strings.ContainsRune(ca, ':') {
		return nil
	}
	args := []string{"-v", ca + ":" + containerCA + ":ro"}
	for _, key := range []string{
		"SSL_CERT_FILE",
		"CURL_CA_BUNDLE",
		"REQUESTS_CA_BUNDLE",
		"NODE_EXTRA_CA_CERTS",
		"CARGO_HTTP_CAINFO",
	} {
		if _, set := spec.Env[key]; !set {
			args = append(args, "-e", key+"="+containerCA)
		}
	}
	return args
}

func isWindowsDrivePath(p string) bool {
	if len(p) < 3 || p[1] != ':' || (p[2] != '\\' && p[2] != '/') {
		return false
	}
	if strings.ContainsRune(p[2:], ':') {
		return false
	}
	c := p[0]
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func workspaceDir(workspaceRoot, logicalDir string) (string, error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return "", fmt.Errorf("workspace root is required")
	}
	if strings.ContainsAny(logicalDir, "\r\n\x00") {
		return "", fmt.Errorf("working directory contains control characters")
	}
	root, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return "", fmt.Errorf("resolve workspace root: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("resolve workspace root symlinks: %w", err)
		}
		realRoot = filepath.Clean(root)
	}
	rel := logicalPathRel(logicalDir)
	dir := filepath.Join(realRoot, filepath.FromSlash(rel))
	if err := ensureInside(realRoot, dir); err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		if err := lexicalInside(realRoot, resolved); err != nil {
			return "", err
		}
		return resolved, nil
	}
	return dir, nil
}

func lexicalInside(root, target string) error {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return fmt.Errorf("resolve workspace-relative path: %w", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("working directory escapes workspace: %s", target)
	}
	return nil
}

// ensureInside verifies both lexically and through os.OpenRoot / EvalSymlinks
// that target stays confined inside root and never traverses a symlink outside root.
func ensureInside(root, target string) error {
	cleanRoot, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("resolve root path: %w", err)
	}
	cleanTarget, err := filepath.Abs(target)
	if err != nil {
		return fmt.Errorf("resolve target path: %w", err)
	}
	if err := lexicalInside(cleanRoot, cleanTarget); err != nil {
		return err
	}

	realRoot, err := filepath.EvalSymlinks(cleanRoot)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("resolve root symlinks: %w", err)
	}

	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil {
		return fmt.Errorf("resolve relative path: %w", err)
	}
	if rel == "." {
		return nil
	}

	rootHandle, err := os.OpenRoot(realRoot)
	if err != nil {
		return fmt.Errorf("open workspace root: %w", err)
	}
	defer rootHandle.Close()

	parts := strings.Split(filepath.ToSlash(rel), "/")
	var cur string
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur = cur + "/" + part
		}
		osRel := filepath.FromSlash(cur)
		linfo, lerr := rootHandle.Lstat(osRel)
		if errors.Is(lerr, fs.ErrNotExist) {
			break
		}
		if lerr != nil {
			return fmt.Errorf("working directory escapes workspace: %s: %w", target, lerr)
		}
		if _, serr := rootHandle.Stat(osRel); serr != nil {
			return fmt.Errorf("working directory escapes workspace: %s: %w", target, serr)
		}
		if linfo.Mode()&fs.ModeSymlink != 0 {
			resolved, evalErr := filepath.EvalSymlinks(filepath.Join(realRoot, osRel))
			if evalErr != nil {
				return fmt.Errorf("working directory escapes workspace: %s: %w", target, evalErr)
			}
			if err := lexicalInside(realRoot, resolved); err != nil {
				return err
			}
		}
	}
	return nil
}

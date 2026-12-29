package checkexec

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
)

const (
	// DefaultTimeout bounds checks that do not declare an explicit timeout.
	DefaultTimeout = 10 * time.Minute
	MaxLogBytes    = 1024 * 1024

	containerWorkspacePath = "/workspace"

	defaultContainerPIDsLimit = "2048"
	DefaultContainerMemory    = "4g"
	DefaultContainerCPUs      = "2"

	containerNamePrefix     = "gitslice-run-"
	containerCleanupTimeout = 15 * time.Second

	setupImageLabelKey = "io.gitslice.ci.setup"
	keptSetupImages    = 8
)

// outputWaitDelay bounds how long a check waits for its output to close
// once its command has exited or been stopped. A process the check left
// behind (a server started in the background, a process in its own
// session) keeps the output pipe open, and without this bound the check
// never finished: its daemon held the slot, so it never counted as idle
// and never detached.
var outputWaitDelay = 30 * time.Second

// podmanCancelGrace gives rootless Podman time to release libpod BoltDB and
// SHM/file locks on SIGTERM before escalating to SIGKILL on cancellation or
// timeout.
var podmanCancelGrace = 5 * time.Second

type Result struct {
	Status   string
	ExitCode int32
	Summary  string
	Log      string
	SetupMs  int64
	Cached   bool
	RunMs    int64
	// CacheHits and CacheMisses count how many declared container cache
	// directories started warm (non-empty) vs cold (empty) before execution.
	CacheHits   int32
	CacheMisses int32
	// Runtime is "container" when executed inside a container image or "host"
	// when executed directly on the host shell.
	Runtime string
	// DockerfileHash is "sha256:<hex>" of the Dockerfile used when the check
	// built a container image from spec.Build.
	DockerfileHash string
	// Unrunnable is set when this machine cannot run the check at all (it
	// needs a container runtime and has none), as opposed to the check
	// failing. Such a result says nothing about the change.
	Unrunnable bool
}

type liveOutputKey struct{}

// WithLiveOutput returns a context that tees a check's combined stdout and
// stderr to w in real time while still capturing the bounded log into Result.
func WithLiveOutput(ctx context.Context, w io.Writer) context.Context {
	if w == nil {
		return ctx
	}
	return context.WithValue(ctx, liveOutputKey{}, w)
}

func liveOutputWriter(ctx context.Context) io.Writer {
	if ctx == nil {
		return nil
	}
	w, _ := ctx.Value(liveOutputKey{}).(io.Writer)
	return w
}

// Run executes one resolved check against workspaceRoot.
func Run(ctx context.Context, workspaceRoot string, spec workflowspec.ExecSpec) (Result, error) {
	timeout := spec.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	if containerized(spec) {
		return runContainer(ctx, workspaceRoot, spec, timeout)
	}
	if len(spec.Services) > 0 {
		return Result{
			Status:   "errored",
			ExitCode: -1,
			Summary:  "services need a containerized check (image or build)",
		}, nil
	}
	if RequireContainerChecks() {
		return Result{}, fmt.Errorf("check %q must declare an image or setup: host-mode execution is disabled on this daemon", spec.Name)
	}
	return runHost(ctx, workspaceRoot, spec, timeout)
}

func containerized(spec workflowspec.ExecSpec) bool {
	return spec.Image != "" || spec.Build != nil || len(spec.Setup) > 0
}

func runHost(ctx context.Context, workspaceRoot string, spec workflowspec.ExecSpec, timeout time.Duration) (Result, error) {
	// Host execution intentionally ignores container-only cache and resource
	// settings; there is no isolation boundary to mount persistent volumes into.
	if strings.ContainsRune(spec.Run, '\x00') {
		return Result{}, fmt.Errorf("check %q run command contains NUL", spec.Name)
	}
	dir, err := workspaceDir(workspaceRoot, spec.WorkingDir)
	if err != nil {
		return Result{}, err
	}
	env, err := hostEnv(spec.Env)
	if err != nil {
		return Result{}, err
	}
	cmd, err := HostShellCommand(ctx, spec.Run)
	if err != nil {
		return Result{}, err
	}
	cmd.Dir = dir
	cmd.Env = env
	res, err := runCommand(ctx, cmd, timeout, nil)
	res.Runtime = "host"
	return res, err
}

// containerRun is what a check's container needs beyond its spec.
type containerRun struct {
	user           []string          // --user / --userns arguments
	rootless       bool              // true when running under a rootless container runtime
	podmanCNI      bool              // true for legacy Podman 3.x / CNI rootless runtime
	appleContainer bool              // true when running under Apple's native macOS `container` CLI
	home           bool              // give the check a HOME it can write
	envFile        string            // 0600 temporary --env-file path, if any
	network        string            // the run's services network, if any
	hosts          []string          // names that resolve to 127.0.0.1 (services, on the host network)
	hostsFile      string            // host temp file bind-mounted to /etc/hosts:ro when --add-host is disallowed (Podman CNI shared netns)
	cacheDirs      map[string]string // container cache path -> host folder
	inlinedCaches  map[string]bool   // /workspace/... caches staged directly inside root (no separate -v mount)
	workspaceTmpfs string            // --tmpfs spec when staging /workspace inside the container
}

func runContainer(ctx context.Context, workspaceRoot string, spec workflowspec.ExecSpec, timeout time.Duration) (Result, error) {
	if spec.Image != "" {
		if err := workflowspec.ValidateImageRef(spec.Image); err != nil {
			return Result{}, fmt.Errorf("invalid check image: %w", err)
		}
	}
	if err := workflowspec.ValidateSetupCommands(spec.Setup); err != nil {
		return Result{}, fmt.Errorf("invalid check setup: %w", err)
	}
	if err := workflowspec.ValidateEnvMap(spec.Env); err != nil {
		return Result{}, fmt.Errorf("invalid check env: %w", err)
	}
	if strings.ContainsRune(spec.Run, '\x00') {
		return Result{}, fmt.Errorf("check %q run command contains NUL", spec.Name)
	}

	rt := DetectRuntime(ctx)
	if !rt.OK() {
		return Result{
			Status:     "errored",
			ExitCode:   -1,
			Summary:    oneLine(rt.Err.Error()),
			Unrunnable: true,
		}, nil
	}
	root, err := workspaceDir(workspaceRoot, ".")
	if err != nil {
		return Result{}, err
	}
	if _, err := workspaceDir(root, spec.WorkingDir); err != nil {
		return Result{}, err
	}

	var notes []string
	var setupMs int64
	cached := false
	image := spec.Image
	dockerfileHash := ""
	if spec.Build != nil {
		built, err := resolveBuiltImage(root, spec.Scope, spec.Build)
		if err != nil {
			emitLiveText(ctx, err.Error())
			return Result{
				Status:   "errored",
				ExitCode: -1,
				Summary:  oneLine(err.Error()),
				Log:      err.Error(),
			}, nil
		}
		buildMs, buildCached, note, result, err := ensureBuiltImage(ctx, rt, built, spec.Build.Timeout)
		if err != nil {
			return Result{}, err
		}
		if result != nil {
			emitLiveText(ctx, result.Log)
			return *result, nil
		}
		image, setupMs, cached = built.Tag, buildMs, buildCached
		dockerfileHash = built.DockerfileHash
		notes = append(notes, note)
		emitLiveNote(ctx, note)
	}
	if image == "" {
		return Result{
			Status:   "errored",
			ExitCode: -1,
			Summary:  "container image is required when setup is configured",
		}, nil
	}
	if len(spec.Setup) > 0 {
		preparedImage, preparedSetupMs, preparedCached, result, err := prepareContainerImage(ctx, rt.Path, image, spec.Setup, timeout)
		if err != nil {
			return Result{}, err
		}
		if result != nil {
			result.SetupMs += setupMs
			emitLiveText(ctx, result.Log)
			return *result, nil
		}
		image = preparedImage
		setupMs += preparedSetupMs
		// Cached means every image this check needed was reused.
		cached = preparedCached && (cached || spec.Build == nil)
	}

	run := containerRun{user: userArgs(rt), rootless: rt.Rootless, podmanCNI: rt.PodmanCNI, appleContainer: rt.IsAppleContainer()}
	run.home = needsHome(ctx, rt, image)
	cachePaths, err := normalizedContainerCachePaths(spec.Cache)
	if err != nil {
		return Result{}, err
	}
	if run.cacheDirs, err = checkCacheDirs(spec); err != nil {
		return Result{}, err
	}
	var cacheHits, cacheMisses int32
	for _, cachePath := range cachePaths {
		if hostDir, ok := run.cacheDirs[cachePath]; ok && hostDir != "" {
			if dirHasEntries(hostDir) {
				cacheHits++
			} else {
				cacheMisses++
			}
		}
	}
	if len(spec.CapturePaths) == 0 && !hasWarmCachePaths(ctx) {
		run.workspaceTmpfs = workspaceStageTmpfs(rt, cachePaths)
	}
	if run.workspaceTmpfs == "" && root != "" {
		inlined, restoreCaches := stageInlineWorkspaceCaches(root, cachePaths, run.cacheDirs)
		defer restoreCaches()
		run.inlinedCaches = inlined
		// Pre-create host mountpoint directories for any remaining bind-mounted
		// caches nested under /workspace/... so rootful Docker does not create
		// root-owned stub directories inside the non-root runner's temp workspace.
		for _, cachePath := range cachePaths {
			if run.inlinedCaches[cachePath] {
				continue
			}
			if rel, ok := strings.CutPrefix(cachePath, containerWorkspacePath+"/"); ok && rel != "" {
				_ = os.MkdirAll(filepath.Join(root, filepath.FromSlash(rel)), 0o755)
			}
		}
	}
	if len(spec.Services) > 0 {
		services, note, result, err := startServices(ctx, rt, spec)
		if err != nil {
			return Result{}, err
		}
		if result != nil {
			result.SetupMs = setupMs
			emitLiveText(ctx, result.Log)
			result.Log = withNotes(notes, result.Log)
			return *result, nil
		}
		defer services.stop()
		run.network = services.network
		run.hosts = services.hosts
		if services.sharedNet && len(services.sharedNetHosts) > 0 {
			hostsFile, cleanupHosts, err := writeContainerHostsFile(services.sharedNetHosts)
			if err != nil {
				return Result{}, err
			}
			defer cleanupHosts()
			run.hostsFile = hostsFile
		}
		notes = append(notes, note)
		emitLiveNote(ctx, note)
	}

	defaultHome := ""
	if run.home {
		defaultHome = containerHome
	}
	envFile, cleanupEnv, err := writeContainerEnvFile(spec.Env, defaultHome)
	if err != nil {
		return Result{}, err
	}
	defer cleanupEnv()
	run.envFile = envFile

	containerName, err := newContainerName()
	if err != nil {
		return Result{}, err
	}
	args, err := containerRunArgs(root, image, containerName, spec, run)
	if err != nil {
		return Result{}, err
	}

	cmd := exec.CommandContext(ctx, rt.Path, args...)
	cmd.Env = containerEnvForRuntime(rt)
	cleanup := func() {
		cleanupEnv()
		removeContainer(rt.Path, containerName)
	}
	result, err := runCommand(ctx, cmd, timeout, cleanup)
	result.SetupMs = setupMs
	result.Cached = cached
	result.CacheHits = cacheHits
	result.CacheMisses = cacheMisses
	result.Runtime = "container"
	result.DockerfileHash = dockerfileHash
	result.Log = withNotes(notes, result.Log)
	return result, err
}

func dirHasEntries(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer f.Close()
	names, err := f.Readdirnames(1)
	return len(names) > 0 && (err == nil || errors.Is(err, io.EOF))
}

// withNotes puts what the daemon did before the check ran (built or reused
// an image, started services) at the top of its log.
func withNotes(notes []string, log string) string {
	var b strings.Builder
	for _, note := range notes {
		if strings.TrimSpace(note) != "" {
			b.WriteString("[gitslice] " + note + "\n")
		}
	}
	if b.Len() == 0 {
		return log
	}
	return b.String() + log
}

func emitLiveNote(ctx context.Context, note string) {
	if strings.TrimSpace(note) == "" {
		return
	}
	if live := liveOutputWriter(ctx); live != nil {
		_, _ = io.WriteString(live, "[gitslice] "+note+"\n")
	}
}

func emitLiveText(ctx context.Context, text string) {
	if text == "" {
		return
	}
	if live := liveOutputWriter(ctx); live != nil {
		_, _ = io.WriteString(live, text)
		if !strings.HasSuffix(text, "\n") {
			_, _ = io.WriteString(live, "\n")
		}
	}
}

func oneLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func runCommand(ctx context.Context, cmd *exec.Cmd, timeout time.Duration, cleanup func()) (Result, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmdCtx := exec.CommandContext(runCtx, cmd.Path, cmd.Args[1:]...)
	cmdCtx.Dir = cmd.Dir
	cmdCtx.Env = cmd.Env
	graceful := isPodmanBinary(cmd.Path)
	var pg *processGroup
	if graceful {
		pg = newGracefulProcessGroup(cmdCtx, podmanCancelGrace)
	} else {
		pg = newProcessGroup(cmdCtx)
	}
	defer pg.Close()

	var output cappedBuffer
	var outWriter io.Writer = &output
	if live := liveOutputWriter(ctx); live != nil {
		outWriter = io.MultiWriter(&output, live)
	}
	cmdCtx.Stdout = outWriter
	cmdCtx.Stderr = outWriter

	cleanupRan := false
	runCleanup := func() {
		if cleanup == nil || cleanupRan {
			return
		}
		cleanupRan = true
		cleanup()
	}

	cmdCtx.WaitDelay = outputWaitDelay

	start := time.Now()
	err := pg.Run(cmdCtx)
	runMs := time.Since(start).Milliseconds()
	if errors.Is(err, exec.ErrWaitDelay) {
		// The command passed, but something it started still held its
		// output open; stop what is left of its process group.
		_ = pg.Kill()
		_, _ = outWriter.Write([]byte(fmt.Sprintf("\ngitslice: the check exited but processes it started kept its output open for %s; stopped them\n", outputWaitDelay)))
		err = nil
	}
	log := output.String()
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		if !graceful {
			_ = pg.Kill()
		}
		runCleanup()
		return Result{
			Status:   "errored",
			ExitCode: -1,
			Summary:  fmt.Sprintf("timed out after %s", timeout),
			Log:      log,
			RunMs:    runMs,
		}, nil
	}
	if runCtx.Err() != nil {
		runCleanup()
	}
	if err != nil {
		runCleanup()
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code := int32(exitErr.ExitCode())
			return Result{
				Status:   "failed",
				ExitCode: code,
				Summary:  fmt.Sprintf("exit %d", code),
				Log:      log,
				RunMs:    runMs,
			}, nil
		}
		if runCtx.Err() != nil {
			return Result{
				Status:   "errored",
				ExitCode: -1,
				Summary:  runCtx.Err().Error(),
				Log:      log,
				RunMs:    runMs,
			}, nil
		}
		return Result{
			Status:   "errored",
			ExitCode: -1,
			Summary:  fmt.Sprintf("failed to start check: %v", err),
			Log:      log,
			RunMs:    runMs,
		}, nil
	}
	return Result{
		Status:   "passed",
		ExitCode: 0,
		Summary:  "exit 0",
		Log:      log,
		RunMs:    runMs,
	}, nil
}

// RunManagedCommand runs cmd inside a platform process group (POSIX pgid on
// Unix; Job Object with KILL_ON_JOB_CLOSE on Windows) so cancellation or
// completion cleans up any child processes started by the command.
func RunManagedCommand(cmd *exec.Cmd) error {
	pg := newProcessGroup(cmd)
	defer pg.Close()
	return pg.Run(cmd)
}

var newContainerName = randomContainerName

func randomContainerName() (string, error) {
	suffix, err := randomSuffix()
	if err != nil {
		return "", err
	}
	return containerNamePrefix + suffix, nil
}

func randomSuffix() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate container name: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

func containerRunArgs(root, image, containerName string, spec workflowspec.ExecSpec, run containerRun) ([]string, error) {
	if err := workflowspec.ValidateImageRef(image); err != nil {
		return nil, fmt.Errorf("invalid container image: %w", err)
	}
	if containerName == "" || strings.HasPrefix(containerName, "-") || strings.ContainsAny(containerName, " \t\r\n\x00") {
		return nil, fmt.Errorf("invalid container name %q", containerName)
	}
	if err := workflowspec.ValidateEnvMap(spec.Env); err != nil {
		return nil, err
	}
	cachePaths, err := normalizedContainerCachePaths(spec.Cache)
	if err != nil {
		return nil, err
	}
	memLimit, err := cappedMemoryLimit(spec.Memory, DefaultContainerMemory)
	if err != nil {
		return nil, err
	}
	cpuLimit, err := cappedCPULimit(spec.CPUs, DefaultContainerCPUs)
	if err != nil {
		return nil, err
	}

	if run.appleContainer {
		return appleContainerRunArgs(root, image, containerName, spec, run, cachePaths, memLimit, cpuLimit)
	}

	args := []string{
		"run",
		"--rm",
		"--name", containerName,
		"--security-opt=no-new-privileges",
		"--cap-drop=ALL",
	}
	// Each resource limit is only passed for a controller this host
	// actually has: on a runner whose cgroup lacks one, the flag makes
	// container creation fail before the check starts, so it is skipped
	// (see cgroupControllerAvailableForRuntime).
	if cgroupControllerAvailableForRuntime(run.rootless, "pids") {
		args = append(args, "--pids-limit="+defaultContainerPIDsLimit)
	}
	if cgroupControllerAvailableForRuntime(run.rootless, "memory") {
		args = append(args, "--memory="+memLimit)
	}
	if cgroupControllerAvailableForRuntime(run.rootless, "cpu") {
		args = append(args, "--cpus="+cpuLimit)
	}
	args = append(args, managedContainerLabelArgs()...)
	joinedContainerNet := strings.HasPrefix(run.network, "container:")
	// On legacy rootless Podman CNI, service containers run in Podman's
	// rootless user namespace (without --userns=keep-id). Joining their
	// network namespace (--network=container:<anchor>) from a new
	// --userns=keep-id child user namespace causes runc to fail with
	// `mount sysfs:/sys: operation not permitted` because the child user
	// namespace does not own the anchor container's network namespace.
	// Omitting --userns=keep-id keeps the check container in the same
	// rootless user namespace (where container UID 0 maps to the host user,
	// matching rootless Docker, with --cap-drop=ALL still enforced).
	if !(joinedContainerNet && run.rootless && run.podmanCNI) {
		args = append(args, run.user...)
	}
	workdir := containerWorkingDir(spec.WorkingDir)
	if run.workspaceTmpfs != "" {
		args = append(args, "-v", root+":"+containerWorkspaceSrcPath+":ro")
		args = append(args, "--tmpfs", run.workspaceTmpfs)
	} else {
		args = append(args, "-v", root+":"+containerWorkspacePath)
	}
	for _, cachePath := range cachePaths {
		if run.inlinedCaches[cachePath] {
			continue
		}
		hostDir, ok := run.cacheDirs[cachePath]
		if !ok {
			return nil, fmt.Errorf("no cache folder for %s", cachePath)
		}
		args = append(args, "-v", hostDir+":"+cachePath)
	}
	if run.workspaceTmpfs != "" {
		// Start at /workspace so the OCI runtime never pre-creates nested
		// subdirectories as root before the non-root check user stages files.
		args = append(args, "-w", containerWorkspacePath)
	} else {
		args = append(args, "-w", workdir)
	}
	bridgeHost := envBridgeHostGateway(spec.Env)
	needsPodmanSlirpHostLoopback := bridgeHost == "host.containers.internal" && run.rootless && run.podmanCNI && run.network == "" && spec.Network && !HostNetwork()
	switch {
	case run.network != "":
		args = append(args, "--network="+run.network)
	case !spec.Network && !HostNetwork():
		// --network=none isolates a check that declared no network access.
		// On a host-network runner it cannot start a container at all: the
		// engine cannot create a network namespace (no CAP_NET_ADMIN to
		// bring up loopback), so the OCI runtime fails container creation.
		// The next case maps such a check to the host network instead; the
		// check's declared isolation is then unenforceable on that runner,
		// which is the tradeoff the flag accepts.
		args = append(args, "--network=none")
	case HostNetwork():
		args = append(args, "--network="+hostNetwork)
	case needsPodmanSlirpHostLoopback:
		// Podman 3.x (e.g. Debian 11's Podman 3.0.1) neither auto-injects
		// host.containers.internal nor accepts Docker's "host-gateway" keyword
		// in --add-host. Enable slirp4netns host-loopback access and map
		// host.containers.internal to the slirp4netns gateway IP (10.0.2.2).
		args = append(args, "--network=slirp4netns:allow_host_loopback=true")
	}
	if !joinedContainerNet {
		for _, host := range run.hosts {
			args = append(args, "--add-host", host+":127.0.0.1")
		}
	}
	if run.hostsFile != "" {
		args = append(args, "-v", run.hostsFile+":/etc/hosts:ro")
	}
	hasNetwork := run.network != "" || spec.Network || HostNetwork()
	if hasNetwork && !HostNetwork() && !joinedContainerNet {
		switch bridgeHost {
		case "host.docker.internal":
			args = append(args, "--add-host", "host.docker.internal:host-gateway")
		case "host.containers.internal":
			if needsPodmanSlirpHostLoopback {
				args = append(args, "--add-host", "host.containers.internal:10.0.2.2")
			}
			// Podman 3.1+/4.x/5.x natively inject host.containers.internal;
			// passing ":host-gateway" fails on Podman < 4.1.
		}
	}
	if run.envFile != "" {
		args = append(args, "--env-file", run.envFile)
	} else if _, ok := spec.Env["HOME"]; run.home && !ok {
		args = append(args, "-e", "HOME="+containerHome)
	}
	args = append(args, containerRunTLSArgs(spec, hasNetwork)...)
	// Clear any image-defined ENTRYPOINT (e.g. gitleaks, trivy, semgrep) so our
	// shell command executes instead of being passed as subcommand args to it.
	args = append(args, "--entrypoint", "")
	if run.workspaceTmpfs != "" {
		args = append(args, "--", image, "sh", "-c", stageWorkspaceScript(), "gitslice-stage", workdir, spec.Run)
	} else {
		args = append(args, "--", image, "sh", "-c", containerShellBootstrap, "gitslice-run", spec.Run)
	}
	return args, nil
}

// writeContainerHostsFile creates a temporary 0644 /etc/hosts file mapping
// localhost plus each "host:ip" entry so containers joining another
// container's netns under Podman 3.x (where --add-host is disallowed and
// Podman does not inherit the anchor's --add-host entries) can resolve
// co-located services without DNS.
func writeContainerHostsFile(hostEntries []string) (string, func(), error) {
	f, err := os.CreateTemp("", "gitslice-hosts-*")
	if err != nil {
		return "", nil, fmt.Errorf("create container hosts file: %w", err)
	}
	path := f.Name()
	cleanup := func() { _ = os.Remove(path) }

	var b strings.Builder
	b.WriteString("127.0.0.1 localhost\n")
	b.WriteString("::1 localhost ip6-localhost ip6-loopback\n")
	for _, entry := range hostEntries {
		host, ip, ok := strings.Cut(entry, ":")
		if !ok || host == "" || ip == "" {
			continue
		}
		b.WriteString(ip)
		b.WriteByte(' ')
		b.WriteString(host)
		b.WriteByte('\n')
	}
	if _, err := f.WriteString(b.String()); err != nil {
		_ = f.Close()
		cleanup()
		return "", nil, fmt.Errorf("write container hosts file: %w", err)
	}
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		cleanup()
		return "", nil, fmt.Errorf("chmod container hosts file: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("close container hosts file: %w", err)
	}
	return path, cleanup, nil
}

// containerShellBootstrap runs $1 under bash when installed inside the image
// (supporting set -euo pipefail, [[ ]], arrays, and process substitution) and
// transparently falls back to POSIX sh on minimal Alpine/BusyBox images.
const containerShellBootstrap = `if command -v bash >/dev/null 2>&1; then exec bash -c "$1"; else exec sh -c "$1"; fi`

func envBridgeHostGateway(env map[string]string) string {
	if len(env) == 0 {
		return ""
	}
	u := strings.ToLower(strings.TrimSpace(env["GITSLICE_BRIDGE_URL"]))
	for _, host := range []string{"host.docker.internal", "host.containers.internal"} {
		if strings.HasPrefix(u, "http://"+host+":") ||
			strings.HasPrefix(u, "https://"+host+":") ||
			strings.HasPrefix(u, "http://"+host+"/") ||
			strings.HasPrefix(u, "https://"+host+"/") {
			return host
		}
	}
	return ""
}

// appleContainerRunArgs builds CLI arguments for Apple's native macOS
// `container` CLI (https://github.com/apple/container). Each container runs in
// its own lightweight Linux VM; Docker-only Linux flags (--security-opt,
// --pids-limit, --tmpfs) are omitted, while --arch and --cap-drop ALL are
// passed (supported by Apple container 1.x).
func appleContainerRunArgs(root, image, containerName string, spec workflowspec.ExecSpec, run containerRun, cachePaths []string, memLimit, cpuLimit string) ([]string, error) {
	args := []string{
		"run",
		"--rm",
		"--name", containerName,
	}
	if arch := AppleContainerArch(); arch != "" {
		args = append(args, "--arch", arch)
	}
	args = append(args,
		"--cap-drop", "ALL",
		"--memory", memLimit,
		"--cpus", cpuLimit,
	)
	args = append(args, managedContainerLabelArgs()...)
	args = append(args, "-v", root+":"+containerWorkspacePath)
	for _, cachePath := range cachePaths {
		if run.inlinedCaches[cachePath] {
			continue
		}
		hostDir, ok := run.cacheDirs[cachePath]
		if !ok {
			return nil, fmt.Errorf("no cache folder for %s", cachePath)
		}
		args = append(args, "-v", hostDir+":"+cachePath)
	}
	args = append(args, "-w", containerWorkingDir(spec.WorkingDir))
	if !spec.Network && !HostNetwork() {
		args = append(args, "--network", "none")
	}
	if run.envFile != "" {
		args = append(args, "--env-file", run.envFile)
	}
	args = append(args, image, "sh", "-c", containerShellBootstrap, "gitslice-run", spec.Run)
	return args, nil
}

// checkCacheDirs creates the host folders behind a check's cache paths.
func checkCacheDirs(spec workflowspec.ExecSpec) (map[string]string, error) {
	cachePaths, err := normalizedContainerCachePaths(spec.Cache)
	if err != nil || len(cachePaths) == 0 {
		return nil, err
	}
	base, err := CacheRoot()
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(cachePaths))
	for _, cachePath := range cachePaths {
		dir := filepath.Join(base, checkCacheDirName(spec.Scope, cachePath))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create cache folder for %s: %w", cachePath, err)
		}
		out[cachePath] = dir
	}
	return out, nil
}

// RemoveContainer removes a container (and its anonymous volumes for Docker/Podman).
func RemoveContainer(runtimePath, name string) {
	removeContainer(runtimePath, name)
}

// WriteContainerEnvFile writes validated container environment variables to a
// 0600 temporary file suitable for --env-file.
func WriteContainerEnvFile(env map[string]string, defaultHome string) (string, func(), error) {
	return writeContainerEnvFile(env, defaultHome)
}

// ManagedContainerLabelArgs returns the CLI --label arguments identifying a
// gitslice-managed container and its owner process PID.
func ManagedContainerLabelArgs() []string {
	return managedContainerLabelArgs()
}

// removeContainer removes a container and its anonymous volumes.
func removeContainer(runtime, name string) {
	if name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, " \t\r\n\x00") {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), containerCleanupTimeout)
	defer cancel()
	var cmd *exec.Cmd
	if isAppleContainerBinary(runtime) {
		cmd = exec.CommandContext(ctx, runtime, "delete", "--force", name)
	} else {
		cmd = exec.CommandContext(ctx, runtime, "rm", "-f", "-v", "--", name)
	}
	cmd.Env = containerEnvForBinary(runtime)
	if isPodmanBinary(runtime) {
		cmd.WaitDelay = podmanCancelGrace + runtimeCommandWaitDelay
		pg := newGracefulProcessGroup(cmd, podmanCancelGrace)
		defer pg.Close()
		_ = pg.Run(cmd)
		return
	}
	_ = runRuntimeCmd(cmd)
}

func normalizedContainerCachePaths(values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(values))
	seen := map[string]struct{}{}
	for _, value := range values {
		if strings.ContainsAny(value, "\r\n\x00") {
			return nil, fmt.Errorf("cache path %q contains control characters", value)
		}
		normalized := strings.ReplaceAll(strings.TrimSpace(value), "\\", "/")
		if normalized == "" {
			return nil, fmt.Errorf("cache path is empty")
		}
		if !strings.HasPrefix(normalized, "/") {
			return nil, fmt.Errorf("cache path %q must be absolute inside the container", value)
		}
		for _, segment := range strings.Split(normalized, "/") {
			if segment == ".." {
				return nil, fmt.Errorf("cache path %q contains .. segment", value)
			}
		}
		normalized = path.Clean(normalized)
		if normalized == "/" {
			return nil, fmt.Errorf("cache path %q must not be the container root", value)
		}
		if _, ok := seen[normalized]; ok {
			continue
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
	}
	return out, nil
}

func checkCacheDirName(scope, cachePath string) string {
	sum := sha256.Sum256([]byte(scope + "\x00" + cachePath))
	return hex.EncodeToString(sum[:])[:24]
}

func containerWorkingDir(logicalDir string) string {
	rel := logicalPathRel(logicalDir)
	if rel == "." {
		return containerWorkspacePath
	}
	return path.Join(containerWorkspacePath, rel)
}

func logicalPathRel(value string) string {
	value = strings.ReplaceAll(strings.TrimSpace(value), "\\", "/")
	value = strings.TrimPrefix(value, "/")
	cleaned := path.Clean("/" + value)
	if cleaned == "/" {
		return "."
	}
	return strings.TrimPrefix(cleaned, "/")
}

func envPairs(overrides map[string]string) []string {
	pairs := make([]string, 0, len(overrides))
	for _, key := range sortedEnvKeys(overrides) {
		pairs = append(pairs, key+"="+overrides[key])
	}
	return pairs
}

func sortedEnvKeys(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

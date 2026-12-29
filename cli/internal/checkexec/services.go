package checkexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
)

const (
	networkNamePrefix          = "gitslice-net-"
	serviceNamePrefix          = "gitslice-svc-"
	agentContainerNamePrefix   = "gitslice-agent-"
	managedLabelKey            = "gitslice.managed"
	ownerPIDLabelKey           = "gitslice.owner_pid"
	defaultServiceReadyTimeout = 90 * time.Second
	defaultServiceMemory       = "1g"
	defaultServiceCPUs         = "1"
	serviceReadyPoll           = 500 * time.Millisecond
	serviceReadyPollMax        = 2 * time.Second
	serviceLogTailLines        = "40"
)

var (
	pidAliveFunc             = isHostPIDAlive
	currentPIDFn             = os.Getpid
	serviceReadyProbeTimeout = 15 * time.Second
)

func nextServiceReadyPollDelay(current time.Duration) time.Duration {
	if current <= 0 {
		return serviceReadyPoll
	}
	next := current * 2
	if next > serviceReadyPollMax {
		return serviceReadyPollMax
	}
	return next
}

func managedContainerLabelArgs() []string {
	return []string{
		"--label", managedLabelKey + "=1",
		"--label", fmt.Sprintf("%s=%d", ownerPIDLabelKey, currentPIDFn()),
	}
}

var validServiceHostPattern = regexp.MustCompile(`\A[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\z`)

// runServices are the service containers of one check run and the network
// they share with it.
type runServices struct {
	rt             RuntimeInfo
	network        string
	sharedNet      bool     // share the first service container's network namespace (Podman CNI)
	sharedNetBase  string   // network for the anchor service container ("none" when offline, "slirp4netns:..." for bridge, "" for default)
	sharedNetHosts []string // host:ip entries passed as --add-host to the anchor container only
	hosts          []string // service names the check container itself resolves to 127.0.0.1 (HostNetwork mode)
	containers     []string
}

// startServices creates a network for one run, starts every service on it
// under its name, and waits until each is ready. The network is internal
// unless the check may use the network. On failure everything started is
// removed and the result says which service failed and why.
func startServices(ctx context.Context, rt RuntimeInfo, spec workflowspec.ExecSpec) (*runServices, string, *Result, error) {
	if len(spec.Services) == 0 {
		return nil, "", nil, nil
	}
	if rt.IsAppleContainer() {
		return nil, "", &Result{
			Status:     "errored",
			ExitCode:   -1,
			Summary:    "service containers require docker or podman (Apple container does not support multi-container service DNS networks)",
			Unrunnable: true,
		}, nil
	}
	for _, service := range spec.Services {
		if err := validateServiceSpec(service); err != nil {
			return nil, "", nil, err
		}
	}

	suffix, err := randomSuffix()
	if err != nil {
		return nil, "", nil, err
	}
	s := &runServices{rt: rt}
	switch {
	case HostNetwork():
		// No network of its own: the services listen on the host's, and the
		// check finds them by name at 127.0.0.1.
		s.network = hostNetwork
		for _, service := range spec.Services {
			s.hosts = append(s.hosts, service.Name)
		}
	case rt.Rootless && rt.PodmanCNI:
		// Legacy Podman CNI cannot combine custom CNI networks with
		// --userns=keep-id (nor dnsname with --internal). Share the first
		// service container's network namespace (--network=container:<first>).
		// Podman rejects --add-host on any container that joins another
		// container's netns ("cannot set extra host entries when the container
		// is joined to another containers network namespace") and instead
		// shares the anchor container's /etc/hosts, so put all --add-host
		// entries on the anchor service container and leave s.hosts empty.
		s.sharedNet = true
		if !spec.Network {
			s.sharedNetBase = "none"
		} else if envBridgeHostGateway(spec.Env) == "host.containers.internal" {
			s.sharedNetBase = "slirp4netns:allow_host_loopback=true"
			s.sharedNetHosts = append(s.sharedNetHosts, "host.containers.internal:10.0.2.2")
		}
		for _, service := range spec.Services {
			s.sharedNetHosts = append(s.sharedNetHosts, service.Name+":127.0.0.1")
		}
	default:
		s.network = networkNamePrefix + suffix
		if err := createRunNetwork(ctx, rt, s.network, !spec.Network); err != nil {
			return nil, "", nil, err
		}
	}

	var notes []string
	for _, service := range spec.Services {
		start := time.Now()
		result, err := s.start(ctx, service)
		if err != nil || result != nil {
			s.stop()
			return nil, "", result, err
		}
		notes = append(notes, fmt.Sprintf("%s (%s, ready in %s)", service.Name, service.Image, time.Since(start).Round(100*time.Millisecond)))
	}
	note := ""
	if len(notes) > 0 {
		note = "started services: " + strings.Join(notes, ", ")
	}
	return s, note, nil, nil
}

func validateServiceSpec(service workflowspec.ExecServiceSpec) error {
	if !validServiceHostPattern.MatchString(service.Name) {
		return fmt.Errorf("invalid service name %q", service.Name)
	}
	if err := workflowspec.ValidateImageRef(service.Image); err != nil {
		return fmt.Errorf("service %q image: %w", service.Name, err)
	}
	if err := workflowspec.ValidateEnvMap(service.Env); err != nil {
		return fmt.Errorf("service %q env: %w", service.Name, err)
	}
	if strings.ContainsRune(service.Ready, '\x00') {
		return fmt.Errorf("service %q ready command contains NUL", service.Name)
	}
	return nil
}

func serviceRunArgs(name, network string, service workflowspec.ExecServiceSpec, envFile string) ([]string, error) {
	return serviceRunArgsForRuntime(name, network, service, envFile, false)
}

func serviceRunArgsForRuntime(name, network string, service workflowspec.ExecServiceSpec, envFile string, rootless bool) ([]string, error) {
	return serviceRunArgsWithHosts(name, network, service, envFile, rootless, nil)
}

func serviceRunArgsWithHosts(name, network string, service workflowspec.ExecServiceSpec, envFile string, rootless bool, extraHosts []string) ([]string, error) {
	if err := validateServiceSpec(service); err != nil {
		return nil, err
	}
	if name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, " \t\r\n\x00") {
		return nil, fmt.Errorf("invalid service container name %q", name)
	}
	memLimit, err := cappedMemoryLimit(service.Memory, defaultServiceMemory)
	if err != nil {
		return nil, fmt.Errorf("service %q memory: %w", service.Name, err)
	}
	cpuLimit, err := cappedCPULimit("", defaultServiceCPUs)
	if err != nil {
		return nil, fmt.Errorf("service %q cpus: %w", service.Name, err)
	}

	args := []string{
		"run", "-d",
		"--name", name,
	}
	if network != "" {
		args = append(args, "--network", network)
	}
	args = append(args,
		// No --cap-drop=ALL here, unlike the check's own container: service
		// images such as postgres start as root and need CHOWN, SETUID and
		// SETGID to set up their data folder and switch to their own user.
		"--security-opt=no-new-privileges",
	)
	// As in containerRunArgs, each limit is only passed for a controller
	// this host actually has (see cgroupControllerAvailableForRuntime).
	if cgroupControllerAvailableForRuntime(rootless, "pids") {
		args = append(args, "--pids-limit="+defaultContainerPIDsLimit)
	}
	if cgroupControllerAvailableForRuntime(rootless, "memory") {
		args = append(args, "--memory="+memLimit)
	}
	if cgroupControllerAvailableForRuntime(rootless, "cpu") {
		args = append(args, "--cpus="+cpuLimit)
	}
	args = append(args, managedContainerLabelArgs()...)
	if network != "" && network != hostNetwork && network != "none" && !strings.HasPrefix(network, "container:") && !strings.HasPrefix(network, "slirp4netns:") {
		args = append(args, "--network-alias", service.Name)
	}
	if !strings.HasPrefix(network, "container:") {
		for _, entry := range extraHosts {
			args = append(args, "--add-host", entry)
		}
	}
	if envFile != "" {
		args = append(args, "--env-file", envFile)
	}
	args = append(args, "--", service.Image)
	return args, nil
}

func (s *runServices) start(ctx context.Context, service workflowspec.ExecServiceSpec) (*Result, error) {
	suffix, err := randomSuffix()
	if err != nil {
		return nil, err
	}
	name := serviceNamePrefix + suffix
	envFile, cleanupEnv, err := writeContainerEnvFile(service.Env, "")
	if err != nil {
		return nil, err
	}
	defer cleanupEnv()

	svcNetwork := s.network
	var extraHosts []string
	if s.sharedNet && svcNetwork == "" {
		svcNetwork = s.sharedNetBase
		extraHosts = s.sharedNetHosts
	}
	args, err := serviceRunArgsWithHosts(name, svcNetwork, service, envFile, s.rt.Rootless, extraHosts)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, s.rt.Path, args...)
	cmd.Env = containerEnvForRuntime(s.rt)
	out, err := combinedOutputRuntimeCmd(cmd)
	cleanupEnv()
	s.containers = append(s.containers, name)
	if err != nil {
		return &Result{
			Status:   "errored",
			ExitCode: -1,
			Summary:  fmt.Sprintf("service %s did not start", service.Name),
			Log:      string(out),
		}, nil
	}
	if s.sharedNet && s.network == "" {
		s.network = "container:" + name
	}
	if strings.TrimSpace(service.Ready) == "" {
		return nil, nil
	}

	timeout := service.ReadyTimeout
	if timeout <= 0 {
		timeout = defaultServiceReadyTimeout
	}
	deadline := time.Now().Add(timeout)
	pollDelay := serviceReadyPoll
	var lastProbeErr error
	var lastProbeOut string
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return s.failed(service, fmt.Sprintf("was not ready after %s", timeout), name, lastProbeErr, lastProbeOut), nil
		}
		probeTimeout := remaining
		if serviceReadyProbeTimeout > 0 && probeTimeout > serviceReadyProbeTimeout {
			probeTimeout = serviceReadyProbeTimeout
		}
		execCtx, execCancel := context.WithTimeout(ctx, probeTimeout)
		execCmd := exec.CommandContext(execCtx, s.rt.Path, "exec", "--", name, "sh", "-c", service.Ready)
		execCmd.Env = containerEnvForRuntime(s.rt)
		probeOut, execErr := combinedOutputServiceRuntimeCommand(execCmd, s.rt)
		execTimedOut := errors.Is(execCtx.Err(), context.DeadlineExceeded)
		execCancel()
		if execErr == nil {
			return nil, nil
		}
		if execTimedOut && ctx.Err() == nil {
			lastProbeErr = fmt.Errorf("probe timed out after %s (%w)", probeTimeout.Round(time.Millisecond), execErr)
		} else {
			lastProbeErr = execErr
		}
		lastProbeOut = truncateServiceProbeOutput(string(probeOut))
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if inspectRemaining := time.Until(deadline); inspectRemaining > 0 {
			inspectTimeout := inspectRemaining
			if serviceReadyProbeTimeout > 0 && inspectTimeout > serviceReadyProbeTimeout {
				inspectTimeout = serviceReadyProbeTimeout
			}
			inspectCtx, inspectCancel := context.WithTimeout(ctx, inspectTimeout)
			inspectCmd := exec.CommandContext(inspectCtx, s.rt.Path, "inspect", "--format", "{{.State.Running}}", "--", name)
			inspectCmd.Env = containerEnvForRuntime(s.rt)
			state, _ := outputServiceRuntimeCommand(inspectCmd, s.rt)
			inspectCancel()
			if strings.TrimSpace(string(state)) == "false" {
				return s.failed(service, "exited before it was ready", name, lastProbeErr, lastProbeOut), nil
			}
		}
		if time.Now().After(deadline) {
			return s.failed(service, fmt.Sprintf("was not ready after %s", timeout), name, lastProbeErr, lastProbeOut), nil
		}
		wait := pollDelay
		pollDelay = nextServiceReadyPollDelay(pollDelay)
		if rem := time.Until(deadline); rem < wait {
			wait = rem
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
}

func runServiceRuntimeCommand(cmd *exec.Cmd, rt RuntimeInfo) error {
	if rt.Name == "podman" || isPodmanBinary(rt.Path) {
		if cmd.WaitDelay == 0 {
			cmd.WaitDelay = podmanCancelGrace + runtimeCommandWaitDelay
		}
		pg := newGracefulProcessGroup(cmd, podmanCancelGrace)
		defer pg.Close()
		err := pg.Run(cmd)
		if isBenignWaitDelay(cmd, err) {
			return nil
		}
		return err
	}
	ensureRuntimeWaitDelay(cmd)
	pg := newProcessGroup(cmd)
	defer pg.Close()
	err := pg.Run(cmd)
	if isBenignWaitDelay(cmd, err) {
		return nil
	}
	return err
}

func outputServiceRuntimeCommand(cmd *exec.Cmd, rt RuntimeInfo) ([]byte, error) {
	var out strings.Builder
	cmd.Stdout = &out
	err := runServiceRuntimeCommand(cmd, rt)
	return []byte(out.String()), err
}

func combinedOutputServiceRuntimeCommand(cmd *exec.Cmd, rt RuntimeInfo) ([]byte, error) {
	var out strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := runServiceRuntimeCommand(cmd, rt)
	return []byte(out.String()), err
}

const maxServiceProbeOutputBytes = 2048

func truncateServiceProbeOutput(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) <= maxServiceProbeOutputBytes {
		return trimmed
	}
	return "...(truncated)\n" + trimmed[len(trimmed)-maxServiceProbeOutputBytes:]
}

func (s *runServices) failed(service workflowspec.ExecServiceSpec, why, container string, lastProbeErr error, lastProbeOut string) *Result {
	ctx, cancel := context.WithTimeout(context.Background(), containerCleanupTimeout)
	defer cancel()
	logCmd := exec.CommandContext(ctx, s.rt.Path, "logs", "--tail", serviceLogTailLines, "--", container)
	logCmd.Env = containerEnvForRuntime(s.rt)
	logs, _ := combinedOutputRuntimeCmd(logCmd)
	var b strings.Builder
	fmt.Fprintf(&b, "service %s (%s) %s", service.Name, service.Image, why)
	if lastProbeErr != nil || lastProbeOut != "" {
		b.WriteString("\nlast readiness probe")
		if ready := strings.TrimSpace(service.Ready); ready != "" {
			fmt.Fprintf(&b, " (%s)", ready)
		}
		if lastProbeErr != nil {
			fmt.Fprintf(&b, " failed: %v", lastProbeErr)
		}
		if lastProbeOut != "" {
			fmt.Fprintf(&b, "\nprobe output:\n%s", lastProbeOut)
		}
	}
	fmt.Fprintf(&b, "\nservice container last log lines:\n%s", logs)
	return &Result{
		Status:   "errored",
		ExitCode: -1,
		Summary:  fmt.Sprintf("service %s %s", service.Name, why),
		Log:      b.String(),
	}
}

// stop removes the run's services and network, whatever state they are in.
func (s *runServices) stop() {
	if s == nil {
		return
	}
	for i := len(s.containers) - 1; i >= 0; i-- {
		removeContainer(s.rt.Path, s.containers[i])
	}
	if s.network == "" || s.network == hostNetwork || strings.HasPrefix(s.network, "container:") {
		return
	}
	// Retry network removal briefly because container runtimes (especially
	// Docker Desktop on macOS) can take a few hundred milliseconds to detach
	// endpoints after a container is force-removed.
	backoffs := []time.Duration{0, 250 * time.Millisecond, 500 * time.Millisecond}
	for _, wait := range backoffs {
		if wait > 0 {
			time.Sleep(wait)
		}
		ctx, cancel := context.WithTimeout(context.Background(), containerCleanupTimeout)
		rmCmd := exec.CommandContext(ctx, s.rt.Path, "network", "rm", "--", s.network)
		rmCmd.Env = containerClientEnv()
		err := runRuntimeCmd(rmCmd)
		cancel()
		if err == nil {
			return
		}
	}
}

func createRunNetwork(ctx context.Context, rt RuntimeInfo, name string, internal bool) error {
	runCreate := func() (string, error) {
		args := []string{"network", "create"}
		if internal {
			args = append(args, "--internal")
		}
		args = append(args, "--", name)
		netCmd := exec.CommandContext(ctx, rt.Path, args...)
		netCmd.Env = containerClientEnv()
		out, err := combinedOutputRuntimeCmd(netCmd)
		return strings.TrimSpace(firstNonEmptyString(string(out), errorString(err))), err
	}
	msg, err := runCreate()
	if err == nil {
		return nil
	}
	if isNetworkPoolExhausted(msg) {
		removed := CleanupOrphanedContainers(ctx, rt)
		removed += CleanupOrphanedNetworks(ctx, rt)
		if removed > 0 {
			if retryMsg, retryErr := runCreate(); retryErr == nil {
				return nil
			} else {
				msg = retryMsg
			}
		}
	}
	return fmt.Errorf("create the run's network: %s", msg)
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func isNetworkPoolExhausted(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "address pools have been fully subnetted") ||
		strings.Contains(lower, "non-overlapping ipv4 address pool") ||
		strings.Contains(lower, "pool overlaps with other one")
}

// CleanupOrphanedResources removes orphaned gitslice-run-* / gitslice-svc-* /
// gitslice-agent-* containers, unused gitslice-net-* networks, dangling
// anonymous volumes, and excess built CI / agent sandbox images on the detected
// container runtime. Containers owned by a live daemon process and resources
// attached to active containers are left untouched.
func CleanupOrphanedResources(ctx context.Context) int {
	rt := DetectRuntime(ctx)
	if strings.TrimSpace(rt.Path) == "" {
		return 0
	}
	removed := CleanupOrphanedContainers(ctx, rt)
	removed += CleanupOrphanedNetworks(ctx, rt)
	removed += CleanupOrphanedAnonymousVolumes(ctx, rt)
	removed += pruneAllBuiltImages(ctx, rt, keptTotalBuiltImages)
	removed += PruneAgentSandboxImages(ctx, rt, "", "")
	PruneBuilderCache(ctx, rt)
	return removed
}

// CleanupOrphanedAnonymousVolumes removes unreferenced anonymous Docker or
// Podman volumes left behind when DB service containers such as postgres,
// mysql, or tidb were interrupted before normal `rm -f -v` cleanup ran. Named
// volumes and any volume attached to a container are never touched.
func CleanupOrphanedAnonymousVolumes(ctx context.Context, rt RuntimeInfo) int {
	if strings.TrimSpace(rt.Path) == "" {
		return 0
	}
	var names []string
	switch rt.Name {
	case "docker":
		lsCmd := exec.CommandContext(
			ctx,
			rt.Path,
			"volume", "ls", "-q",
			"--filter", "dangling=true",
			"--filter", "label=com.docker.volume.anonymous",
		)
		lsCmd.Env = containerClientEnv()
		out, err := outputRuntimeCmd(lsCmd)
		if err != nil {
			return 0
		}
		for _, line := range strings.Split(string(out), "\n") {
			if name := strings.TrimSpace(line); name != "" {
				names = append(names, name)
			}
		}
	case "podman":
		lsCmd := exec.CommandContext(
			ctx,
			rt.Path,
			"volume", "ls",
			"--filter", "dangling=true",
			"--format", "{{.Anonymous}}\t{{.Name}}",
		)
		lsCmd.Env = containerEnvForRuntime(rt)
		if out, err := outputRuntimeCmd(lsCmd); err == nil {
			for _, rawLine := range strings.Split(string(out), "\n") {
				line := strings.TrimSpace(rawLine)
				if line == "" {
					continue
				}
				anonStr, name, ok := strings.Cut(line, "\t")
				if !ok || !strings.EqualFold(strings.TrimSpace(anonStr), "true") {
					continue
				}
				if name = strings.TrimSpace(name); name != "" {
					names = append(names, name)
				}
			}
		} else {
			// Fallback for older Podman releases without the .Anonymous template field:
			// remove only dangling volumes whose names are 64-char hex anonymous IDs.
			fallbackCmd := exec.CommandContext(
				ctx,
				rt.Path,
				"volume", "ls", "-q",
				"--filter", "dangling=true",
			)
			fallbackCmd.Env = containerEnvForRuntime(rt)
			fallbackOut, fallbackErr := outputRuntimeCmd(fallbackCmd)
			if fallbackErr != nil {
				return 0
			}
			for _, line := range strings.Split(string(fallbackOut), "\n") {
				name := strings.TrimSpace(line)
				if isAnonymousHexVolumeName(name) {
					names = append(names, name)
				}
			}
		}
	default:
		return 0
	}

	removed := 0
	for _, name := range names {
		if name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, " \t\r\n\x00") {
			continue
		}
		rmCmd := exec.CommandContext(ctx, rt.Path, "volume", "rm", "--", name)
		rmCmd.Env = containerEnvForRuntime(rt)
		if runRuntimeCmd(rmCmd) == nil {
			removed++
		}
	}
	return removed
}

func isAnonymousHexVolumeName(name string) bool {
	if len(name) != 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isManagedContainerName(name string) bool {
	return strings.HasPrefix(name, containerNamePrefix) ||
		strings.HasPrefix(name, serviceNamePrefix) ||
		strings.HasPrefix(name, agentContainerNamePrefix)
}

type managedContainerInfo struct {
	name        string
	state       string
	ownerPID    int
	hasOwnerPID bool
	networks    []string
}

// CleanupOrphanedContainers removes gitslice-run-*, gitslice-svc-*, and
// gitslice-agent-* containers left behind by crashed or killed daemons while
// leaving containers belonging to live daemon processes untouched.
func CleanupOrphanedContainers(ctx context.Context, rt RuntimeInfo) int {
	if strings.TrimSpace(rt.Path) == "" {
		return 0
	}
	if rt.IsAppleContainer() {
		return cleanupOrphanedAppleContainers(ctx, rt)
	}
	lsCmd := exec.CommandContext(
		ctx,
		rt.Path,
		"ps", "-a",
		"--filter", "name=^gitslice-",
		"--format", `{{.Names}}	{{.State}}	{{.Label "`+ownerPIDLabelKey+`"}}	{{.Networks}}`,
	)
	lsCmd.Env = containerClientEnv()
	out, err := outputRuntimeCmd(lsCmd)
	if err != nil {
		return 0
	}

	selfPID := currentPIDFn()
	var containers []managedContainerInfo
	liveRunNetworks := make(map[string]struct{})

	for _, rawLine := range strings.Split(string(out), "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		name := strings.TrimSpace(fields[0])
		if !isManagedContainerName(name) {
			continue
		}
		state := ""
		if len(fields) > 1 {
			state = strings.ToLower(strings.TrimSpace(fields[1]))
		}
		ownerPID := 0
		hasOwnerPID := false
		if len(fields) > 2 {
			if parsed, parseErr := strconv.Atoi(strings.TrimSpace(fields[2])); parseErr == nil && parsed > 0 {
				ownerPID = parsed
				hasOwnerPID = true
			}
		}
		var networks []string
		if len(fields) > 3 {
			for _, netName := range strings.Split(fields[3], ",") {
				netName = strings.TrimSpace(netName)
				if netName != "" {
					networks = append(networks, netName)
				}
			}
		}
		info := managedContainerInfo{
			name:        name,
			state:       state,
			ownerPID:    ownerPID,
			hasOwnerPID: hasOwnerPID,
			networks:    networks,
		}
		containers = append(containers, info)

		if strings.HasPrefix(name, containerNamePrefix) && state == "running" {
			if !hasOwnerPID || ownerPID == selfPID || pidAliveFunc(ownerPID) {
				for _, netName := range networks {
					liveRunNetworks[netName] = struct{}{}
				}
			}
		}
	}

	removed := 0
	for _, c := range containers {
		if !isOrphanedManagedContainer(c, selfPID, liveRunNetworks) {
			continue
		}
		rmCmd := exec.CommandContext(ctx, rt.Path, "rm", "-f", "-v", "--", c.name)
		rmCmd.Env = containerClientEnv()
		if runRuntimeCmd(rmCmd) == nil {
			removed++
		}
	}
	return removed
}

type appleContainerJSONEntry struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	Status        string            `json:"status"`
	State         string            `json:"state"`
	Labels        map[string]string `json:"labels"`
	Configuration *struct {
		ID     string            `json:"id"`
		Labels map[string]string `json:"labels"`
	} `json:"configuration"`
}

func cleanupOrphanedAppleContainers(ctx context.Context, rt RuntimeInfo) int {
	selfPID := currentPIDFn()
	containers := listAppleManagedContainers(ctx, rt)
	removed := 0
	for _, c := range containers {
		if !isOrphanedManagedContainer(c, selfPID, nil) {
			continue
		}
		if c.name == "" || strings.HasPrefix(c.name, "-") || strings.ContainsAny(c.name, " \t\r\n\x00") {
			continue
		}
		rmCmd := exec.CommandContext(ctx, rt.Path, "rm", "--force", c.name)
		rmCmd.Env = containerClientEnv()
		if runRuntimeCmd(rmCmd) == nil {
			removed++
			continue
		}
		delCmd := exec.CommandContext(ctx, rt.Path, "delete", "--force", c.name)
		delCmd.Env = containerClientEnv()
		if runRuntimeCmd(delCmd) == nil {
			removed++
		}
	}
	return removed
}

func listAppleManagedContainers(ctx context.Context, rt RuntimeInfo) []managedContainerInfo {
	jsonCmd := exec.CommandContext(ctx, rt.Path, "ls", "-a", "--format", "json")
	jsonCmd.Env = containerClientEnv()
	if out, err := outputRuntimeCmd(jsonCmd); err == nil {
		var entries []appleContainerJSONEntry
		if json.Unmarshal(out, &entries) == nil {
			var containers []managedContainerInfo
			for _, e := range entries {
				name := strings.TrimSpace(e.ID)
				if e.Configuration != nil && strings.TrimSpace(e.Configuration.ID) != "" {
					name = strings.TrimSpace(e.Configuration.ID)
				}
				if name == "" {
					name = strings.TrimSpace(e.Name)
				}
				if !isManagedContainerName(name) {
					continue
				}
				state := strings.ToLower(strings.TrimSpace(firstNonEmptyString(e.Status, e.State)))
				labels := e.Labels
				if e.Configuration != nil && len(e.Configuration.Labels) > 0 {
					labels = e.Configuration.Labels
				}
				ownerPID := 0
				hasOwnerPID := false
				if labels != nil {
					if parsed, parseErr := strconv.Atoi(strings.TrimSpace(labels[ownerPIDLabelKey])); parseErr == nil && parsed > 0 {
						ownerPID = parsed
						hasOwnerPID = true
					}
				}
				containers = append(containers, managedContainerInfo{
					name:        name,
					state:       state,
					ownerPID:    ownerPID,
					hasOwnerPID: hasOwnerPID,
				})
			}
			return containers
		}
	}

	// Plain-text fallback when `--format json` is unavailable: only prune
	// non-running gitslice-* containers since owner PID labels are not visible.
	lsCmd := exec.CommandContext(ctx, rt.Path, "ls", "-a")
	lsCmd.Env = containerClientEnv()
	out, err := outputRuntimeCmd(lsCmd)
	if err != nil {
		return nil
	}
	var containers []managedContainerInfo
	for _, rawLine := range strings.Split(string(out), "\n") {
		fields := strings.Fields(rawLine)
		if len(fields) == 0 {
			continue
		}
		name := fields[0]
		if !isManagedContainerName(name) {
			continue
		}
		state := "running"
		for _, tok := range fields[1:] {
			lower := strings.ToLower(tok)
			switch lower {
			case "running", "stopped", "exited", "dead", "created":
				state = lower
			}
		}
		containers = append(containers, managedContainerInfo{
			name:  name,
			state: state,
		})
	}
	return containers
}

func isOrphanedManagedContainer(c managedContainerInfo, selfPID int, liveRunNetworks map[string]struct{}) bool {
	if c.hasOwnerPID {
		if c.ownerPID == selfPID {
			return false
		}
		return !pidAliveFunc(c.ownerPID)
	}
	// Legacy containers started before owner_pid labeling was introduced:
	// prune any non-running container, and prune running gitslice-svc-*
	// sidecars whose gitslice-net-* network has no live gitslice-run-* container.
	if c.state != "running" {
		return true
	}
	if !strings.HasPrefix(c.name, serviceNamePrefix) {
		return false
	}
	hasRunNetwork := false
	for _, netName := range c.networks {
		if strings.HasPrefix(netName, networkNamePrefix) {
			hasRunNetwork = true
		}
		if _, alive := liveRunNetworks[netName]; alive {
			return false
		}
	}
	return hasRunNetwork
}

// CleanupOrphanedNetworks attempts to remove leftover gitslice-net-* bridge
// networks created by prior runs. Only networks with no active containers can
// be removed by the runtime, so concurrent checks are never disturbed.
func CleanupOrphanedNetworks(ctx context.Context, rt RuntimeInfo) int {
	if strings.TrimSpace(rt.Path) == "" || rt.IsAppleContainer() {
		return 0
	}
	lsCmd := exec.CommandContext(ctx, rt.Path, "network", "ls", "--filter", "name=^"+networkNamePrefix, "--format", "{{.Name}}")
	lsCmd.Env = containerClientEnv()
	out, err := outputRuntimeCmd(lsCmd)
	if err != nil {
		return 0
	}
	removed := 0
	for _, line := range strings.Split(string(out), "\n") {
		name := strings.TrimSpace(line)
		if !strings.HasPrefix(name, networkNamePrefix) {
			continue
		}
		rmCmd := exec.CommandContext(ctx, rt.Path, "network", "rm", "--", name)
		rmCmd.Env = containerClientEnv()
		if runRuntimeCmd(rmCmd) == nil {
			removed++
		}
	}
	return removed
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

package runnerd

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"

	"gitslice.io/gitslice/cli/internal/checkexec"
)

type agentContainerLaunch struct {
	cmd              *exec.Cmd
	stdin            io.Reader
	cleanupContainer func()
	cleanupDefer     func()
}

func prepareAgentContainerLaunch(
	runCtx context.Context,
	opts AgentExecOptions,
	ws agentWorkspaceLayout,
	harness string,
	sandbox string,
	hostEnviron []string,
	masker *agentLogMasker,
) (agentContainerLaunch, error) {
	rt, err := resolveAgentContainerRuntime(runCtx, opts)
	if err != nil {
		return agentContainerLaunch{}, err
	}

	imageOverride := strings.TrimSpace(opts.Image)
	if imageOverride == "" {
		imageOverride = strings.TrimSpace(os.Getenv(AgentImageEnv))
	}
	image, err := ResolveAgentSandboxImage(runCtx, rt, harness, imageOverride)
	if err != nil {
		return agentContainerLaunch{}, err
	}

	passEnvKeys, err := ParseAgentPassEnv(opts.PassEnvKeys)
	if err != nil {
		return agentContainerLaunch{}, err
	}
	allowedHosts, err := ParseAgentEgressAllow(opts.AllowedHosts)
	if err != nil {
		return agentContainerLaunch{}, err
	}

	mem := strings.TrimSpace(opts.Memory)
	if mem == "" {
		mem = strings.TrimSpace(os.Getenv(AgentMemoryEnv))
	}
	cpus := strings.TrimSpace(opts.CPUs)
	if cpus == "" {
		cpus = strings.TrimSpace(os.Getenv(AgentCPUsEnv))
	}

	useProxy, err := resolveAgentProxyEnabled(opts)
	if err != nil {
		return agentContainerLaunch{}, err
	}

	bindAddr, containerHost := DefaultAgentProxyBindAndHost(rt.Name)
	containerServerAddr := rewriteServerAddrForContainer(opts.ServerAddr, containerHost)
	if containerServerAddr != opts.ServerAddr {
		if err := writeIsolatedGSConfig(ws.configDir, containerServerAddr, opts.GSToken, opts.Insecure, harness, false); err != nil {
			return agentContainerLaunch{}, fmt.Errorf("rewrite isolated container gs config: %w", err)
		}
	}

	// Build a minimal, least-privilege container environment (NEVER forwarding full os.Environ()).
	containerEnv := buildMinimalContainerAgentEnv(containerServerAddr, opts, harness)
	hostEnvMap := parseHostEnvMap(hostEnviron)

	var deferredCleanups []func()
	runDeferred := func() {
		for i := len(deferredCleanups) - 1; i >= 0; i-- {
			deferredCleanups[i]()
		}
	}
	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			runDeferred()
		}
	}()

	if useProxy {
		proxy, err := StartAgentProxy(AgentProxyConfig{
			BindAddr:          bindAddr,
			ContainerHost:     containerHost,
			ServerAddr:        opts.ServerAddr,
			Insecure:          opts.Insecure,
			ExtraAllowedHosts: allowedHosts,
			HostEnv:           hostEnviron,
			PassEnvKeys:       passEnvKeys,
			OnBlocked: func(host string) {
				masker.emit("stderr", fmt.Sprintf("[sandbox] blocked egress to %s", host))
			},
		})
		if err != nil {
			return agentContainerLaunch{}, fmt.Errorf("start agent sandbox proxy: %w", err)
		}
		deferredCleanups = append(deferredCleanups, func() { _ = proxy.Close() })

		masker.addValues(proxy.SecretValues()...)

		// Forward any non-LLM extra keys explicitly requested via --agent-pass-env.
		llmKeys := defaultLLMKeySet()
		for _, k := range passEnvKeys {
			if llmKeys[k] {
				continue
			}
			if val, ok := hostEnvMap[k]; ok && val != "" && !strings.ContainsAny(val, "\r\n\x00") {
				containerEnv[k] = val
				masker.addValues(val)
			}
		}
		// Merge proxy env (dummy gsap_* tokens + *_BASE_URL + HTTP_PROXY/HTTPS_PROXY).
		for k, v := range proxy.ContainerEnv() {
			containerEnv[k] = v
		}
	} else {
		allowKeys := make([]string, 0, len(DefaultAgentPassEnvKeys)+len(passEnvKeys))
		allowKeys = append(allowKeys, DefaultAgentPassEnvKeys...)
		allowKeys = append(allowKeys, passEnvKeys...)
		seenKey := make(map[string]bool, len(allowKeys))
		for _, k := range allowKeys {
			if k == "" || seenKey[k] {
				continue
			}
			seenKey[k] = true
			if val, ok := hostEnvMap[k]; ok && val != "" && !strings.ContainsAny(val, "\r\n\x00") {
				containerEnv[k] = val
				masker.addValues(val)
			}
		}
	}

	envFile, cleanupEnvFile, err := checkexec.WriteContainerEnvFile(containerEnv, "")
	if err != nil {
		return agentContainerLaunch{}, fmt.Errorf("write container env file: %w", err)
	}
	deferredCleanups = append(deferredCleanups, cleanupEnvFile)

	containerName, err := newAgentContainerName(opts.RunID)
	if err != nil {
		return agentContainerLaunch{}, err
	}

	cmd, stdin, err := BuildHarnessCommand(runCtx, HarnessCommandSpec{
		Harness:         harness,
		Model:           opts.Model,
		MaxTurns:        opts.MaxTurns,
		Prompt:          ws.promptText,
		PromptFile:      ws.promptFile,
		EventFile:       ws.eventFile,
		WorkDir:         ws.workDir,
		ConfigDir:       ws.configDir,
		MetaDir:         ws.metaDir,
		CustomCmd:       opts.CustomCmd,
		Sandbox:         sandbox,
		SkipPermissions: opts.SkipPermissions,
		Runtime:         rt,
		Image:           image,
		ContainerName:   containerName,
		EnvFile:         envFile,
		Memory:          mem,
		CPUs:            cpus,
		AddHostGateway:  useProxy || containerServerAddr != opts.ServerAddr,
		BinOverrides:    opts.BinOverrides,
	})
	if err != nil {
		return agentContainerLaunch{}, err
	}
	cmd.Env = checkexec.ContainerEnvForRuntime(rt)

	var removeOnce sync.Once
	rtPath := rt.Path
	cleanupContainer := func() {
		removeOnce.Do(func() {
			checkexec.RemoveContainer(rtPath, containerName)
		})
	}

	cleanupOnErr = false
	return agentContainerLaunch{
		cmd:              cmd,
		stdin:            stdin,
		cleanupContainer: cleanupContainer,
		cleanupDefer:     runDeferred,
	}, nil
}

func resolveAgentContainerRuntime(runCtx context.Context, opts AgentExecOptions) (checkexec.RuntimeInfo, error) {
	var rt checkexec.RuntimeInfo
	if opts.RuntimeOverride != nil {
		rt = *opts.RuntimeOverride
	} else {
		rtPref := strings.TrimSpace(opts.AgentRuntime)
		if rtPref == "" {
			rtPref = strings.TrimSpace(os.Getenv(AgentContainerRuntimeEnv))
		}
		rt = checkexec.DetectAgentSandboxRuntime(runCtx, rtPref)
	}
	if !rt.OK() || strings.TrimSpace(rt.Path) == "" {
		errMsg := "--agent-sandbox container requested, but no usable container runtime is available"
		if rt.Err != nil {
			errMsg = fmt.Sprintf("--agent-sandbox container: %v", rt.Err)
		}
		return checkexec.RuntimeInfo{}, errors.New(errMsg)
	}
	return rt, nil
}

func resolveAgentProxyEnabled(opts AgentExecOptions) (bool, error) {
	if opts.UseProxy != nil {
		return *opts.UseProxy, nil
	}
	parsed, set, err := ParseAgentProxyEnv(os.Getenv(AgentProxyEnv))
	if err != nil {
		return false, err
	}
	if set {
		return parsed, nil
	}
	return true, nil
}

func newAgentContainerName(runID string) (string, error) {
	var b [4]byte
	if _, err := cryptorand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate agent container name: %w", err)
	}
	seg := sanitizeContainerNameSegment(runID)
	return "gitslice-agent-" + seg + "-" + hex.EncodeToString(b[:]), nil
}

func sanitizeContainerNameSegment(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
			if b.Len() >= 24 {
				break
			}
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return "run"
	}
	return out
}

func isLoopbackHostname(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// rewriteServerAddrForContainer replaces loopback hostnames (localhost,
// 127.0.0.1, ::1) with containerHost so `gs` inside a container/microVM can
// reach a local dev server, while leaving remote hosts (e.g. api.gitslice.io)
// untouched.
func rewriteServerAddrForContainer(serverAddr, containerHost string) string {
	addr := strings.TrimSpace(serverAddr)
	hostTarget := strings.TrimSpace(containerHost)
	if addr == "" || hostTarget == "" || isLoopbackHostname(hostTarget) {
		return serverAddr
	}
	if strings.Contains(addr, "://") {
		u, err := url.Parse(addr)
		if err != nil || u.Host == "" {
			return serverAddr
		}
		if !isLoopbackHostname(u.Hostname()) {
			return serverAddr
		}
		if port := u.Port(); port != "" {
			u.Host = net.JoinHostPort(hostTarget, port)
		} else {
			u.Host = hostTarget
		}
		return u.String()
	}
	if host, port, err := net.SplitHostPort(addr); err == nil {
		if isLoopbackHostname(host) {
			return net.JoinHostPort(hostTarget, port)
		}
		return serverAddr
	}
	if isLoopbackHostname(addr) {
		return hostTarget
	}
	return serverAddr
}

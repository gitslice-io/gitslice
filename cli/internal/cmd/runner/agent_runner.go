package runner

import (
	"os"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/cli/internal/runnerd"
	"gitslice.io/gitslice/contracts/workflowspec"
)

type agentFlagInput struct {
	Harnesses          []string
	Cmd                string
	Sandbox            string
	SandboxSet         bool
	Runtime            string
	Image              string
	PassEnv            []string
	EgressAllow        []string
	Proxy              bool
	ProxySet           bool
	Memory             string
	MemorySet          bool
	CPUs               string
	CPUsSet            bool
	SkipPermissions    bool
	SkipPermissionsSet bool
}

type resolvedAgentConfig struct {
	Harnesses       []string
	CustomCmd       string
	Sandbox         string
	AgentRuntime    string
	Image           string
	PassEnv         []string
	EgressAllow     []string
	Proxy           bool
	Memory          string
	CPUs            string
	SkipPermissions bool
}

func resolveAgentFlagConfig(in agentFlagInput) (resolvedAgentConfig, error) {
	agentCmd := strings.TrimSpace(in.Cmd)
	if agentCmd == "" {
		agentCmd = strings.TrimSpace(os.Getenv("GITSLICE_AGENT_CMD"))
	}
	rawHarnesses := append([]string(nil), in.Harnesses...)
	if len(rawHarnesses) == 0 {
		if envH := strings.TrimSpace(os.Getenv("GITSLICE_AGENT_HARNESS")); envH != "" {
			rawHarnesses = append(rawHarnesses, envH)
		}
	}
	enabledHarnesses, err := runnerd.ParseAgentHarnesses(rawHarnesses, agentCmd != "")
	if err != nil {
		return resolvedAgentConfig{}, clibase.UserError("invalid_args", err.Error(), "Use --agent-harness auto, claude, codex, opencode, agy, or custom (with --agent-cmd).")
	}

	rawSandbox := strings.TrimSpace(in.Sandbox)
	if !in.SandboxSet {
		if envS := strings.TrimSpace(os.Getenv("GITSLICE_AGENT_SANDBOX")); envS != "" {
			rawSandbox = envS
		}
	}
	agentSandbox, err := runnerd.ValidateAgentSandbox(rawSandbox)
	if err != nil {
		return resolvedAgentConfig{}, clibase.UserError("invalid_args", err.Error(), "Use --agent-sandbox host or container.")
	}

	rawRuntime := strings.TrimSpace(in.Runtime)
	if rawRuntime == "" {
		rawRuntime = strings.TrimSpace(os.Getenv(runnerd.AgentContainerRuntimeEnv))
	}
	agentRuntime, err := checkexec.ValidateRuntimePreference(rawRuntime)
	if err != nil {
		return resolvedAgentConfig{}, clibase.UserError("invalid_args", err.Error(), "Use --agent-runtime auto, container, docker, or podman.")
	}

	agentImage := strings.TrimSpace(in.Image)
	if agentImage == "" {
		agentImage = strings.TrimSpace(os.Getenv(runnerd.AgentImageEnv))
	}
	if agentImage != "" {
		if err := workflowspec.ValidateImageRef(agentImage); err != nil {
			return resolvedAgentConfig{}, clibase.UserError("invalid_args", "invalid --agent-image: "+err.Error(), "")
		}
	}

	rawPassEnv := append([]string(nil), in.PassEnv...)
	if len(rawPassEnv) == 0 {
		if envP := strings.TrimSpace(os.Getenv(runnerd.AgentPassEnvVar)); envP != "" {
			rawPassEnv = append(rawPassEnv, envP)
		}
	}
	passEnv, err := runnerd.ParseAgentPassEnv(rawPassEnv)
	if err != nil {
		return resolvedAgentConfig{}, clibase.UserError("invalid_args", err.Error(), "")
	}

	rawEgress := append([]string(nil), in.EgressAllow...)
	if len(rawEgress) == 0 {
		if envE := strings.TrimSpace(os.Getenv(runnerd.AgentEgressAllowEnv)); envE != "" {
			rawEgress = append(rawEgress, envE)
		}
	}
	egressAllow, err := runnerd.ParseAgentEgressAllow(rawEgress)
	if err != nil {
		return resolvedAgentConfig{}, clibase.UserError("invalid_args", err.Error(), "")
	}

	useProxy := true
	if in.ProxySet {
		useProxy = in.Proxy
	} else if parsed, set, perr := runnerd.ParseAgentProxyEnv(os.Getenv(runnerd.AgentProxyEnv)); perr != nil {
		return resolvedAgentConfig{}, clibase.UserError("invalid_args", perr.Error(), "Set GITSLICE_AGENT_PROXY to true or false.")
	} else if set {
		useProxy = parsed
	}

	rawMemory := strings.TrimSpace(in.Memory)
	if !in.MemorySet {
		if envM := strings.TrimSpace(os.Getenv(runnerd.AgentMemoryEnv)); envM != "" {
			rawMemory = envM
		}
	}
	agentMemory, err := runnerd.ValidateAgentMemory(rawMemory)
	if err != nil {
		return resolvedAgentConfig{}, clibase.UserError("invalid_args", err.Error(), "")
	}

	rawCPUs := strings.TrimSpace(in.CPUs)
	if !in.CPUsSet {
		if envC := strings.TrimSpace(os.Getenv(runnerd.AgentCPUsEnv)); envC != "" {
			rawCPUs = envC
		}
	}
	agentCPUs, err := runnerd.ValidateAgentCPUs(rawCPUs)
	if err != nil {
		return resolvedAgentConfig{}, clibase.UserError("invalid_args", err.Error(), "")
	}

	skipPermissions := false
	if in.SkipPermissionsSet {
		skipPermissions = in.SkipPermissions
	} else if parsed, set, serr := runnerd.ParseAgentSkipPermissionsEnv(os.Getenv(runnerd.AgentSkipPermissionsEnv)); serr != nil {
		return resolvedAgentConfig{}, clibase.UserError("invalid_args", serr.Error(), "Set GITSLICE_AGENT_SKIP_PERMISSIONS to true or false.")
	} else if set {
		skipPermissions = parsed
	}

	return resolvedAgentConfig{
		Harnesses:       enabledHarnesses,
		CustomCmd:       agentCmd,
		Sandbox:         agentSandbox,
		AgentRuntime:    agentRuntime,
		Image:           agentImage,
		PassEnv:         passEnv,
		EgressAllow:     egressAllow,
		Proxy:           useProxy,
		Memory:          agentMemory,
		CPUs:            agentCPUs,
		SkipPermissions: skipPermissions,
	}, nil
}

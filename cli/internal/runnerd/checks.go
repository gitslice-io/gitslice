package runnerd

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/contracts/secretmask"
	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func ResolveRunChecksServerAddr(configuredAddr, requestedAddr string) (string, error) {
	configured := strings.TrimSpace(configuredAddr)
	requested := strings.TrimSpace(requestedAddr)
	if configured != "" {
		return configured, nil
	}
	if requested != "" && IsLoopbackDialAddr(requested) {
		return requested, nil
	}
	if requested == "" {
		return "", fmt.Errorf("check server address is not configured")
	}
	return "", fmt.Errorf("refusing untrusted check server address %q", requested)
}

func IsLoopbackDialAddr(addr string) bool {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return false
	}
	if strings.Contains(trimmed, "://") {
		parts := strings.SplitN(trimmed, "://", 2)
		if strings.EqualFold(parts[0], "unix") {
			return true
		}
		trimmed = parts[1]
	}
	if idx := strings.IndexByte(trimmed, '/'); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	host, _, err := net.SplitHostPort(trimmed)
	if err != nil {
		host = trimmed
	}
	return isLoopbackHost(host)
}

// CheckSpecFromProto converts a v2 WorkflowRunAssignment into a runnable
// workflowspec.ExecSpec for checkexec.Run.
func CheckSpecFromProto(run *corev1.WorkflowRunAssignment) workflowspec.ExecSpec {
	if run == nil {
		return workflowspec.ExecSpec{}
	}
	timeout := time.Duration(0)
	if run.GetTimeoutMs() > 0 {
		timeout = time.Duration(run.GetTimeoutMs()) * time.Millisecond
	}
	network := run.GetNetwork()
	if !network && strings.TrimSpace(run.GetEgress()) != "" && !strings.EqualFold(strings.TrimSpace(run.GetEgress()), string(workflowspec.EgressOffline)) {
		network = true
	}
	return workflowspec.ExecSpec{
		Name:             run.GetWorkflowId(),
		Run:              run.GetCommand(),
		Image:            run.GetImage(),
		Setup:            append([]string(nil), run.GetSetup()...),
		Cache:            append([]string(nil), run.GetCache()...),
		WorkingDir:       run.GetWorkingDir(),
		MaterializePaths: append([]string(nil), run.GetMaterializePaths()...),
		Env:              copyCheckEnv(run.GetEnv()),
		Network:          network,
		Memory:           run.GetMemory(),
		CPUs:             run.GetCpus(),
		Timeout:          timeout,
		Build:            runImageBuildFromProto(run.GetBuild()),
		Services:         runServicesFromProto(run.GetServices()),
		CapturePaths:     append([]string(nil), run.GetCapturePaths()...),
	}
}

func runImageBuildFromProto(build *corev1.RunImageBuild) *workflowspec.ImageBuild {
	if build == nil || strings.TrimSpace(build.GetDockerfile()) == "" {
		return nil
	}
	return &workflowspec.ImageBuild{
		ContextDir: build.GetContextDir(),
		Dockerfile: build.GetDockerfile(),
		Inputs:     append([]string(nil), build.GetInputs()...),
		Timeout:    time.Duration(build.GetTimeoutMs()) * time.Millisecond,
	}
}

func runServicesFromProto(services []*corev1.RunServiceContainer) []workflowspec.ExecServiceSpec {
	var out []workflowspec.ExecServiceSpec
	for _, service := range services {
		if service == nil {
			continue
		}
		out = append(out, workflowspec.ExecServiceSpec{
			Name:         service.GetName(),
			Image:        service.GetImage(),
			Env:          copyCheckEnv(service.GetEnv()),
			Ready:        service.GetReady(),
			ReadyTimeout: time.Duration(service.GetReadyTimeoutMs()) * time.Millisecond,
			Memory:       service.GetMemory(),
		})
	}
	return out
}

func copyCheckEnv(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func DetectContainerRuntimes() []string {
	rts := checkexec.DetectAvailableRuntimes(context.Background())
	if len(rts) == 0 {
		return nil
	}
	names := make([]string, 0, len(rts))
	for _, rt := range rts {
		if rt.OK() && rt.Name != "" {
			names = append(names, rt.Name)
		}
	}
	return names
}

// CheckSecretMasker returns a secret masker covering every secret_env value,
// the run capability token, and any ephemeral BYOA agent API token.
func CheckSecretMasker(run *corev1.WorkflowRunAssignment) *secretmask.Masker {
	return maskWithExtra(run)
}

func maskWithExtra(run *corev1.WorkflowRunAssignment, extra ...string) *secretmask.Masker {
	var values []string
	if run != nil {
		for _, name := range run.GetSecretEnv() {
			if value, ok := run.GetEnv()[name]; ok && value != "" {
				values = append(values, value)
			}
		}
		if tok := strings.TrimSpace(run.GetRunToken()); tok != "" {
			values = append(values, tok)
		}
		if agentTok := strings.TrimSpace(run.GetAgent().GetEphemeralToken()); agentTok != "" {
			values = append(values, agentTok)
		}
	}
	for _, v := range extra {
		if v != "" {
			values = append(values, v)
		}
	}
	return secretmask.New(values)
}

func OneLineSummary(value string) string {
	value = strings.TrimSpace(strings.ReplaceAll(value, "\n", " "))
	runes := []rune(value)
	if len(runes) <= 200 {
		return value
	}
	return string(runes[:197]) + "..."
}

func AssignRunIDs(req *corev1.AssignRuns) []string {
	if req == nil {
		return nil
	}
	ids := make([]string, 0, len(req.GetRuns()))
	for _, run := range req.GetRuns() {
		id := strings.TrimSpace(run.GetRunId())
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

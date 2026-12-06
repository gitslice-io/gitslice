package service

import (
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/checks"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func checkRunSpecFromPlan(runID string, spec checks.CheckSpec, secrets map[string]string) *corev1.CheckRunSpec {
	return &corev1.CheckRunSpec{
		RunId:            runID,
		Name:             spec.Name,
		Command:          spec.Run,
		Image:            spec.Image,
		Setup:            append([]string(nil), spec.Setup...),
		Cache:            append([]string(nil), spec.Cache...),
		WorkingDir:       spec.WorkingDir,
		MaterializePaths: append([]string(nil), spec.MaterializePaths...),
		Env:              mergeCheckEnv(spec.Env, secrets),
		Network:          spec.Network,
		Memory:           spec.Memory,
		Cpus:             spec.CPUs,
		TimeoutMs:        spec.Timeout.Milliseconds(),
		Build:            checkImageBuildToProto(spec.Build),
		Services:         checkServicesToProto(spec.Services),
		SecretEnv:        sortedKeys(secrets),
		CapturePaths:     append([]string(nil), spec.CapturePaths...),
	}
}

func sortedKeys(values map[string]string) []string {
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func checkImageBuildToProto(build *checks.ImageBuild) *corev1.CheckImageBuild {
	if build == nil {
		return nil
	}
	return &corev1.CheckImageBuild{
		ContextDir: build.ContextDir,
		Dockerfile: build.Dockerfile,
		Inputs:     append([]string(nil), build.Inputs...),
		TimeoutMs:  build.Timeout.Milliseconds(),
	}
}

func checkServicesToProto(services []checks.ServiceSpec) []*corev1.CheckServiceContainer {
	out := make([]*corev1.CheckServiceContainer, 0, len(services))
	for _, service := range services {
		out = append(out, &corev1.CheckServiceContainer{
			Name:           service.Name,
			Image:          service.Image,
			Env:            copyStringMap(service.Env),
			Ready:          service.Ready,
			ReadyTimeoutMs: service.ReadyTimeout.Milliseconds(),
			Memory:         service.Memory,
		})
	}
	return out
}

func mergeCheckEnv(checkEnv, secrets map[string]string) map[string]string {
	out := copyStringMap(checkEnv)
	if len(secrets) == 0 {
		return out
	}
	if out == nil {
		out = map[string]string{}
	}
	for key, value := range secrets {
		out[key] = value
	}
	return out
}

func logicalPathsForAccount(account string, in []string) []string {
	out := make([]string, 0, len(in))
	accountPrefix := "/" + strings.Trim(strings.TrimSpace(account), "/")
	for _, value := range in {
		cleaned := path.Clean("/" + strings.TrimSpace(value))
		switch {
		case cleaned == accountPrefix:
			out = append(out, "/")
		case strings.HasPrefix(cleaned, accountPrefix+"/"):
			out = append(out, strings.TrimPrefix(cleaned, accountPrefix+"/"))
		default:
			out = append(out, strings.TrimPrefix(cleaned, "/"))
		}
	}
	return out
}

func patchsetByID(cs *corev1.Changeset, patchsetID string) *corev1.Patchset {
	if cs == nil {
		return nil
	}
	for _, patchset := range cs.Patchsets {
		if patchset != nil && patchset.Id == patchsetID {
			return patchset
		}
	}
	return nil
}

func copyStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func defaultCheckStream(stream string) string {
	stream = strings.ToLower(strings.TrimSpace(stream))
	if stream == "stderr" {
		return "stderr"
	}
	return "stdout"
}

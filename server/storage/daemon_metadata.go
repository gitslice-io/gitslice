package storage

import (
	"bytes"
	"encoding/json"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

const (
	maxRunnerMetaStringLen = 160
	maxRunnerMetaLabelLen  = 64
	maxRunnerMetaLabels    = 32
	maxRunnerMetaRuntimes  = 8
)

// NormalizeDaemonLabels lowercases, trims, and deduplicates server-managed
// runner labels (at most maxRunnerMetaLabels entries).
func NormalizeDaemonLabels(labels []string) []string {
	return normalizeMetaSlice(labels, maxRunnerMetaLabels, maxRunnerMetaLabelLen)
}

// MarshalDaemonLabels encodes server-managed runner labels as JSON, returning
// nil, nil when the list is empty.
func MarshalDaemonLabels(labels []string) ([]byte, error) {
	norm := NormalizeDaemonLabels(labels)
	if len(norm) == 0 {
		return nil, nil
	}
	return json.Marshal(norm)
}

// UnmarshalDaemonLabels decodes JSON stored in agent_daemons.runner_labels.
func UnmarshalDaemonLabels(raw []byte) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("[]")) {
		return nil, nil
	}
	var out []string
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return nil, err
	}
	return NormalizeDaemonLabels(out), nil
}

// NormalizeRunnerMetadata returns a sanitized copy of m, or nil if m carries
// no populated runner metadata fields.
func NormalizeRunnerMetadata(m *corev1.RunnerMetadata) *corev1.RunnerMetadata {
	if m == nil {
		return nil
	}
	out := &corev1.RunnerMetadata{
		Os:                    clampLowerString(m.GetOs(), 32),
		Arch:                  clampLowerString(m.GetArch(), 32),
		OsVersion:             clampTrimString(m.GetOsVersion(), maxRunnerMetaStringLen),
		CpuCores:              max(m.GetCpuCores(), 0),
		CpuModel:              clampTrimString(m.GetCpuModel(), maxRunnerMetaStringLen),
		MemoryBytes:           max(m.GetMemoryBytes(), 0),
		DiskFreeBytes:         max(m.GetDiskFreeBytes(), 0),
		ContainerRuntimes:     normalizeMetaSlice(m.GetContainerRuntimes(), maxRunnerMetaRuntimes, 32),
		AllowHostExec:         m.GetAllowHostExec(),
		CheckConcurrency:      max(m.GetCheckConcurrency(), 0),
		Labels:                normalizeMetaSlice(m.GetLabels(), maxRunnerMetaLabels, maxRunnerMetaLabelLen),
		Hostname:              clampTrimString(m.GetHostname(), maxRunnerMetaStringLen),
		UptimeSeconds:         max(m.GetUptimeSeconds(), 0),
		AgentHarnesses:        normalizeMetaSlice(m.GetAgentHarnesses(), 16, 32),
		AgentSandbox:          clampLowerString(m.GetAgentSandbox(), 32),
		CheckCacheMaxBytes:    cloneOptionalNonNegativeInt64(m.CheckCacheMaxBytes),
		CheckCacheUsedBytes:   cloneOptionalNonNegativeInt64(m.CheckCacheUsedBytes),
		BuilderCacheMaxBytes:  cloneOptionalNonNegativeInt64(m.BuilderCacheMaxBytes),
		BuilderCacheUsedBytes: cloneOptionalNonNegativeInt64(m.BuilderCacheUsedBytes),
	}
	if out.Os == "" &&
		out.Arch == "" &&
		out.OsVersion == "" &&
		out.CpuCores == 0 &&
		out.CpuModel == "" &&
		out.MemoryBytes == 0 &&
		out.DiskFreeBytes == 0 &&
		len(out.ContainerRuntimes) == 0 &&
		!out.AllowHostExec &&
		out.CheckConcurrency == 0 &&
		len(out.Labels) == 0 &&
		out.Hostname == "" &&
		out.UptimeSeconds == 0 &&
		len(out.AgentHarnesses) == 0 &&
		out.AgentSandbox == "" &&
		out.CheckCacheMaxBytes == nil &&
		out.CheckCacheUsedBytes == nil &&
		out.BuilderCacheMaxBytes == nil &&
		out.BuilderCacheUsedBytes == nil {
		return nil
	}
	return out
}

func cloneOptionalNonNegativeInt64(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := max(*p, 0)
	return &v
}

// MarshalRunnerMetadata encodes runner metadata as compact JSON suitable for
// PostgreSQL jsonb and MySQL/TiDB JSON columns. Returns nil, nil when empty.
func MarshalRunnerMetadata(m *corev1.RunnerMetadata) ([]byte, error) {
	norm := NormalizeRunnerMetadata(m)
	if norm == nil {
		return nil, nil
	}
	return protojson.MarshalOptions{UseProtoNames: true}.Marshal(norm)
}

// UnmarshalRunnerMetadata decodes JSON stored in agent_daemons.metadata.
// Empty or JSON null inputs return nil, nil.
func UnmarshalRunnerMetadata(raw []byte) (*corev1.RunnerMetadata, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("{}")) {
		return nil, nil
	}
	var m corev1.RunnerMetadata
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(trimmed, &m); err != nil {
		return nil, err
	}
	return NormalizeRunnerMetadata(&m), nil
}

func clampTrimString(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if maxLen > 0 && len(s) > maxLen {
		s = s[:maxLen]
	}
	return s
}

func clampLowerString(s string, maxLen int) string {
	return strings.ToLower(clampTrimString(s, maxLen))
}

func normalizeMetaSlice(values []string, maxItems, maxItemLen int) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, min(len(values), maxItems))
	out := make([]string, 0, min(len(values), maxItems))
	for _, raw := range values {
		v := clampLowerString(raw, maxItemLen)
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
		if len(out) >= maxItems {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

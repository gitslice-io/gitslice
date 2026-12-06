package agentd

import (
	"fmt"
	"math"
	"os"
	"runtime"
	"strings"
	"sync"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type platformHostInfo struct {
	OSVersion   string
	CPUModel    string
	MemoryBytes int64
}

var (
	platformHostInfoOnce sync.Once
	cachedPlatformInfo   platformHostInfo
)

func cachedPlatformHostInfo() platformHostInfo {
	platformHostInfoOnce.Do(func() {
		cachedPlatformInfo = detectPlatformHostInfo()
	})
	return cachedPlatformInfo
}

// CollectRunnerMetadata gathers machine specs, OS info, container capabilities,
// and normalized labels for a runner process.
func CollectRunnerMetadata(labels []string, containerRuntimes []string, allowHostExec bool, concurrency int) *corev1.RunnerMetadata {
	info := cachedPlatformHostInfo()
	hostname, _ := os.Hostname()
	var diskFree int64
	if free, err := DoctorFreeBytes(os.TempDir()); err == nil {
		if free > math.MaxInt64 {
			diskFree = math.MaxInt64
		} else {
			diskFree = int64(free)
		}
	}
	runtimes := normalizeUniqueStrings(containerRuntimes, true)
	if concurrency < 0 {
		concurrency = 0
	}
	return &corev1.RunnerMetadata{
		Os:                runtime.GOOS,
		Arch:              runtime.GOARCH,
		OsVersion:         strings.TrimSpace(info.OSVersion),
		CpuCores:          int32(runtime.NumCPU()),
		CpuModel:          strings.TrimSpace(info.CPUModel),
		MemoryBytes:       max(info.MemoryBytes, 0),
		DiskFreeBytes:     max(diskFree, 0),
		ContainerRuntimes: runtimes,
		AllowHostExec:     allowHostExec,
		CheckConcurrency:  int32(concurrency),
		Labels:            NormalizeRunnerLabels(labels, runtime.GOOS, runtime.GOARCH),
		Hostname:          strings.TrimSpace(hostname),
	}
}

// FormatByteSize formats a byte count as a compact binary size (e.g. "64 GiB", "512 MiB").
func FormatByteSize(bytes int64) string {
	if bytes <= 0 {
		return ""
	}
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
		tib = 1024 * gib
	)
	switch {
	case bytes >= tib:
		return formatUnitValue(float64(bytes)/float64(tib), "TiB")
	case bytes >= gib:
		return formatUnitValue(float64(bytes)/float64(gib), "GiB")
	case bytes >= mib:
		return formatUnitValue(float64(bytes)/float64(mib), "MiB")
	case bytes >= kib:
		return formatUnitValue(float64(bytes)/float64(kib), "KiB")
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

func formatUnitValue(v float64, unit string) string {
	if v >= 10 || math.Abs(v-math.Round(v)) < 0.05 {
		return fmt.Sprintf("%.0f %s", math.Round(v), unit)
	}
	return fmt.Sprintf("%.1f %s", v, unit)
}

// FormatRunnerSpec returns a concise single-line summary of runner hardware,
// OS, and container capabilities (e.g. "Ubuntu 24.04 · amd64 · 4c / 16 GiB · docker").
func FormatRunnerSpec(m *corev1.RunnerMetadata) string {
	if m == nil {
		return ""
	}
	var parts []string
	if osVer := strings.TrimSpace(m.GetOsVersion()); osVer != "" {
		parts = append(parts, osVer)
	} else if osName := strings.TrimSpace(m.GetOs()); osName != "" {
		parts = append(parts, osName)
	}
	if arch := strings.TrimSpace(m.GetArch()); arch != "" {
		parts = append(parts, arch)
	}
	var hw []string
	if m.GetCpuCores() > 0 {
		hw = append(hw, fmt.Sprintf("%dc", m.GetCpuCores()))
	}
	if mem := FormatByteSize(m.GetMemoryBytes()); mem != "" {
		hw = append(hw, mem)
	}
	if len(hw) > 0 {
		parts = append(parts, strings.Join(hw, "/"))
	}
	if len(m.GetContainerRuntimes()) > 0 {
		parts = append(parts, strings.Join(m.GetContainerRuntimes(), ","))
	}
	if c := m.GetCheckConcurrency(); c > 0 {
		if c == 1 {
			parts = append(parts, "1 slot")
		} else {
			parts = append(parts, fmt.Sprintf("%d slots", c))
		}
	}
	return strings.Join(parts, " · ")
}

// NormalizeRunnerLabels lowercases, trims, and deduplicates explicit runner
// labels and appends OS and architecture auto-labels when not already present.
func NormalizeRunnerLabels(labels []string, osName, archName string) []string {
	combined := make([]string, 0, len(labels)+2)
	combined = append(combined, labels...)
	if osName != "" {
		combined = append(combined, osName)
	}
	if archName != "" {
		combined = append(combined, archName)
	}
	return normalizeUniqueStrings(combined, true)
}

func normalizeUniqueStrings(values []string, lower bool) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if lower {
			v = strings.ToLower(v)
		}
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func parseLinuxOSRelease(content string) string {
	var prettyName, name, versionID string
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		v = strings.Trim(v, `"'`)
		switch strings.TrimSpace(k) {
		case "PRETTY_NAME":
			prettyName = v
		case "NAME":
			name = v
		case "VERSION_ID":
			versionID = v
		}
	}
	if prettyName != "" {
		return prettyName
	}
	if name != "" && versionID != "" {
		return name + " " + versionID
	}
	return name
}

func parseLinuxMemTotalBytes(content string) int64 {
	for _, line := range strings.Split(content, "\n") {
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "MemTotal:"))
		if len(fields) == 0 {
			return 0
		}
		var kb int64
		for _, r := range fields[0] {
			if r < '0' || r > '9' {
				return 0
			}
			kb = kb*10 + int64(r-'0')
		}
		if kb <= 0 {
			return 0
		}
		return kb * 1024
	}
	return 0
}

func parseLinuxCPUModel(content string) string {
	var fallback string
	for _, line := range strings.Split(content, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		if val == "" {
			continue
		}
		switch key {
		case "model name":
			return val
		case "Model", "Hardware":
			if fallback == "" {
				fallback = val
			}
		}
	}
	return fallback
}

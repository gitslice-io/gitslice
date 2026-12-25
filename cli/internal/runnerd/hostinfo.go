package runnerd

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/cli/internal/checkexec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	runnerCacheUsageTTL        = 60 * time.Second
	builderCacheMeasureTimeout = 2 * time.Second
)

var runnerProcessStartedAt = time.Now()

type platformHostInfo struct {
	OSVersion   string
	CPUModel    string
	MemoryBytes int64
}

var (
	platformHostInfoOnce sync.Once
	cachedPlatformInfo   platformHostInfo
)

type runnerCacheUsageState struct {
	mu          sync.Mutex
	measuredAt  time.Time
	hasSnapshot bool
	checkUsed   *int64
	builderUsed *int64
	refreshing  bool
	invalidated bool
}

var (
	runnerCacheUsage          runnerCacheUsageState
	runnerCacheNowFn          = time.Now
	measureCheckCacheUsedFn   = defaultMeasureCheckCacheUsed
	measureBuilderCacheUsedFn = defaultMeasureBuilderCacheUsed
)

// InvalidateRunnerCacheUsageCache marks the cached check/builder cache usage
// snapshot stale so the next CollectRunnerMetadata refreshes disk usage.
func InvalidateRunnerCacheUsageCache() {
	runnerCacheUsage.mu.Lock()
	runnerCacheUsage.invalidated = true
	runnerCacheUsage.mu.Unlock()
}

func defaultMeasureCheckCacheUsed() *int64 {
	root, err := checkexec.CacheRoot()
	if err != nil || strings.TrimSpace(root) == "" {
		return nil
	}
	used, ok := checkexec.CheckCacheUsedBytes(root)
	if !ok {
		return nil
	}
	return int64Ptr(max(used, 0))
}

func defaultMeasureBuilderCacheUsed(runtimes []string) *int64 {
	if len(runtimes) == 0 {
		return nil
	}
	var rt checkexec.RuntimeInfo
	for _, name := range runtimes {
		lower := strings.ToLower(strings.TrimSpace(name))
		if lower != "docker" && lower != "podman" {
			continue
		}
		if path, err := exec.LookPath(lower); err == nil && path != "" {
			rt = checkexec.RuntimeInfo{Name: lower, Path: path}
			break
		}
	}
	if rt.Name == "" || rt.Path == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), builderCacheMeasureTimeout)
	defer cancel()
	used, ok := checkexec.BuilderCacheUsedBytes(ctx, rt)
	if !ok {
		return nil
	}
	return int64Ptr(max(used, 0))
}

func cachedRunnerCacheUsage(runtimes []string) (*int64, *int64) {
	now := runnerCacheNowFn()
	runnerCacheUsage.mu.Lock()
	if runnerCacheUsage.hasSnapshot && !runnerCacheUsage.invalidated && now.Sub(runnerCacheUsage.measuredAt) < runnerCacheUsageTTL {
		checkUsed := cloneInt64Ptr(runnerCacheUsage.checkUsed)
		builderUsed := cloneInt64Ptr(runnerCacheUsage.builderUsed)
		runnerCacheUsage.mu.Unlock()
		return checkUsed, builderUsed
	}
	if runnerCacheUsage.refreshing {
		checkUsed := cloneInt64Ptr(runnerCacheUsage.checkUsed)
		builderUsed := cloneInt64Ptr(runnerCacheUsage.builderUsed)
		runnerCacheUsage.mu.Unlock()
		return checkUsed, builderUsed
	}
	runnerCacheUsage.refreshing = true
	runnerCacheUsage.invalidated = false
	measureCheck := measureCheckCacheUsedFn
	measureBuilder := measureBuilderCacheUsedFn
	runnerCacheUsage.mu.Unlock()

	var checkUsed, builderUsed *int64
	completed := false
	defer func() {
		if completed {
			return
		}
		runnerCacheUsage.mu.Lock()
		runnerCacheUsage.refreshing = false
		runnerCacheUsage.mu.Unlock()
	}()
	if measureCheck != nil {
		checkUsed = measureCheck()
	}
	if len(runtimes) > 0 && measureBuilder != nil {
		builderUsed = measureBuilder(runtimes)
	}

	measuredAt := runnerCacheNowFn()
	runnerCacheUsage.mu.Lock()
	runnerCacheUsage.checkUsed = cloneInt64Ptr(checkUsed)
	runnerCacheUsage.builderUsed = cloneInt64Ptr(builderUsed)
	runnerCacheUsage.measuredAt = measuredAt
	runnerCacheUsage.hasSnapshot = true
	runnerCacheUsage.refreshing = false
	completed = true
	runnerCacheUsage.mu.Unlock()

	return checkUsed, builderUsed
}

func int64Ptr(v int64) *int64 {
	return &v
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cachedPlatformHostInfo() platformHostInfo {
	platformHostInfoOnce.Do(func() {
		cachedPlatformInfo = detectPlatformHostInfo()
	})
	return cachedPlatformInfo
}

// CollectRunnerMetadata gathers machine specs, OS info, container capabilities,
// cache caps/usage, and normalized labels for a runner process.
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
	var checkCacheMax *int64
	if v, err := checkexec.CheckCacheMaxBytes(); err == nil && v >= 0 {
		checkCacheMax = int64Ptr(v)
	}
	var builderCacheMax *int64
	if v, err := checkexec.BuilderCacheMaxBytes(); err == nil && v >= 0 {
		builderCacheMax = int64Ptr(v)
	}
	checkCacheUsed, builderCacheUsed := cachedRunnerCacheUsage(runtimes)
	return &corev1.RunnerMetadata{
		Os:                    runtime.GOOS,
		Arch:                  runtime.GOARCH,
		OsVersion:             strings.TrimSpace(info.OSVersion),
		CpuCores:              int32(runtime.NumCPU()),
		CpuModel:              strings.TrimSpace(info.CPUModel),
		MemoryBytes:           max(info.MemoryBytes, 0),
		DiskFreeBytes:         max(diskFree, 0),
		ContainerRuntimes:     runtimes,
		AllowHostExec:         allowHostExec,
		CheckConcurrency:      int32(concurrency),
		Labels:                NormalizeRunnerLabels(labels),
		Hostname:              strings.TrimSpace(hostname),
		UptimeSeconds:         max(int64(time.Since(runnerProcessStartedAt).Seconds()), 0),
		CheckCacheMaxBytes:    checkCacheMax,
		CheckCacheUsedBytes:   checkCacheUsed,
		BuilderCacheMaxBytes:  builderCacheMax,
		BuilderCacheUsedBytes: builderCacheUsed,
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

// FormatByteSizeZero formats a non-negative byte count, displaying 0 as "0 B".
func FormatByteSizeZero(bytes int64) string {
	if bytes <= 0 {
		return "0 B"
	}
	return FormatByteSize(bytes)
}

// FormatCacheUsage formats an optional (used, max) cache pair for CLI output.
// Returns "" when neither value is reported. A max of 0 renders as "unlimited".
func FormatCacheUsage(used, maxBytes *int64) string {
	switch {
	case used != nil && maxBytes != nil:
		usedStr := FormatByteSizeZero(*used)
		if *maxBytes <= 0 {
			return usedStr + " / unlimited"
		}
		return usedStr + " / " + FormatByteSize(*maxBytes)
	case maxBytes != nil:
		if *maxBytes <= 0 {
			return "unlimited"
		}
		return FormatByteSize(*maxBytes) + " max"
	case used != nil:
		return FormatByteSizeZero(*used) + " used"
	default:
		return ""
	}
}

// FormatRunnerCacheSummary formats reported check and builder cache telemetry
// from RunnerMetadata, returning "" when neither cache is reported.
func FormatRunnerCacheSummary(m *corev1.RunnerMetadata) string {
	if m == nil {
		return ""
	}
	var parts []string
	if checkStr := FormatCacheUsage(m.CheckCacheUsedBytes, m.CheckCacheMaxBytes); checkStr != "" {
		parts = append(parts, "check "+checkStr)
	}
	if builderStr := FormatCacheUsage(m.BuilderCacheUsedBytes, m.BuilderCacheMaxBytes); builderStr != "" {
		parts = append(parts, "builder "+builderStr)
	}
	return strings.Join(parts, ", ")
}

// FormatRunnerSpec returns a concise single-line summary of runner hardware,
// OS, container capabilities, and cache caps (e.g. "Ubuntu 24.04 · amd64 · 4c/16 GiB · docker").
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
	if cache := FormatRunnerCacheSummary(m); cache != "" {
		parts = append(parts, "cache "+cache)
	}
	return strings.Join(parts, " · ")
}

// NormalizeRunnerLabels lowercases, trims, and deduplicates explicit runner
// purpose labels (OS and architecture live in their own metadata fields).
func NormalizeRunnerLabels(labels []string) []string {
	return normalizeUniqueStrings(labels, true)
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

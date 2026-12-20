package runnerd

import (
	"reflect"
	"runtime"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/internal/checkexec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestParseLinuxOSRelease(t *testing.T) {
	raw := `NAME="Ubuntu"
VERSION_ID="24.04"
PRETTY_NAME="Ubuntu 24.04.2 LTS"
`
	if got := parseLinuxOSRelease(raw); got != "Ubuntu 24.04.2 LTS" {
		t.Fatalf("parseLinuxOSRelease = %q, want %q", got, "Ubuntu 24.04.2 LTS")
	}

	fallback := "NAME=\"Alpine Linux\"\nVERSION_ID=3.20\n"
	if got := parseLinuxOSRelease(fallback); got != "Alpine Linux 3.20" {
		t.Fatalf("fallback parseLinuxOSRelease = %q, want %q", got, "Alpine Linux 3.20")
	}
}

func TestParseLinuxMemTotalBytes(t *testing.T) {
	raw := "MemTotal:       16384000 kB\nMemFree:         4000000 kB\n"
	want := int64(16384000) * 1024
	if got := parseLinuxMemTotalBytes(raw); got != want {
		t.Fatalf("parseLinuxMemTotalBytes = %d, want %d", got, want)
	}
}

func TestParseLinuxCPUModel(t *testing.T) {
	raw := "processor\t: 0\nvendor_id\t: GenuineIntel\nmodel name\t: Intel(R) Xeon(R) CPU @ 2.20GHz\n"
	if got := parseLinuxCPUModel(raw); got != "Intel(R) Xeon(R) CPU @ 2.20GHz" {
		t.Fatalf("parseLinuxCPUModel = %q", got)
	}
	arm := "Hardware\t: BCM2835\nModel\t\t: Raspberry Pi 5 Model B\n"
	if got := parseLinuxCPUModel(arm); got != "BCM2835" {
		t.Fatalf("arm parseLinuxCPUModel = %q", got)
	}
}

func TestNormalizeRunnerLabels(t *testing.T) {
	got := NormalizeRunnerLabels([]string{" Prod-VM ", "gpu", "DEPLOY", "gpu", ""})
	want := []string{"prod-vm", "gpu", "deploy"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("NormalizeRunnerLabels = %v, want %v", got, want)
	}
}

func TestCollectRunnerMetadata(t *testing.T) {
	meta := CollectRunnerMetadata([]string{"Deploy-Prod"}, []string{"Docker", "docker"}, true, 4)
	if meta.GetOs() != runtime.GOOS || meta.GetArch() != runtime.GOARCH {
		t.Fatalf("os/arch = %q/%q, want %q/%q", meta.GetOs(), meta.GetArch(), runtime.GOOS, runtime.GOARCH)
	}
	if meta.GetCpuCores() <= 0 {
		t.Fatalf("cpu_cores = %d, want > 0", meta.GetCpuCores())
	}
	if !meta.GetAllowHostExec() || meta.GetCheckConcurrency() != 4 {
		t.Fatalf("allow_host_exec=%v concurrency=%d", meta.GetAllowHostExec(), meta.GetCheckConcurrency())
	}
	if !reflect.DeepEqual(meta.GetContainerRuntimes(), []string{"docker"}) {
		t.Fatalf("container_runtimes = %v", meta.GetContainerRuntimes())
	}
	wantLabels := []string{"deploy-prod"}
	if !reflect.DeepEqual(meta.GetLabels(), wantLabels) {
		t.Fatalf("labels = %v, want %v", meta.GetLabels(), wantLabels)
	}
}

func TestFormatByteSizeAndRunnerSpec(t *testing.T) {
	if got := FormatByteSize(64 * 1024 * 1024 * 1024); got != "64 GiB" {
		t.Fatalf("FormatByteSize(64GiB) = %q", got)
	}
	if got := FormatByteSize(1536 * 1024 * 1024); got != "1.5 GiB" {
		t.Fatalf("FormatByteSize(1.5GiB) = %q", got)
	}
	spec := FormatRunnerSpec(&corev1.RunnerMetadata{
		Os:                "linux",
		Arch:              "amd64",
		OsVersion:         "Ubuntu 24.04.2 LTS",
		CpuCores:          4,
		MemoryBytes:       16 * 1024 * 1024 * 1024,
		ContainerRuntimes: []string{"docker"},
	})
	want := "Ubuntu 24.04.2 LTS · amd64 · 4c/16 GiB · docker"
	if spec != want {
		t.Fatalf("FormatRunnerSpec = %q, want %q", spec, want)
	}
	specWithSlots := FormatRunnerSpec(&corev1.RunnerMetadata{
		Os:                "darwin",
		Arch:              "arm64",
		OsVersion:         "macOS 26.3.1",
		CpuCores:          11,
		MemoryBytes:       18 * 1024 * 1024 * 1024,
		ContainerRuntimes: []string{"docker"},
		CheckConcurrency:  4,
	})
	wantSlots := "macOS 26.3.1 · arm64 · 11c/18 GiB · docker · 4 slots"
	if specWithSlots != wantSlots {
		t.Fatalf("FormatRunnerSpec(with slots) = %q, want %q", specWithSlots, wantSlots)
	}
}

func TestDefaultCheckConcurrencyForAndCheckSlotsFor(t *testing.T) {
	const gib = 1024 * 1024 * 1024
	cases := []struct {
		name string
		cpus int
		mem  int64
		want int
	}{
		{"small_vm_4c_4g", 4, 3800 * 1024 * 1024, 1},
		{"laptop_8c_16g", 8, 16 * gib, 3},
		{"mbp_11c_18g", 11, 18 * gib, 3},
		{"laptop_12c_24g", 12, 24 * gib, 5},
		{"workstation_16c_32g", 16, 32 * gib, 7},
		{"workstation_32c_64g", 32, 64 * gib, 8},
		{"unknown_mem_6c", 6, 0, 3},
	}
	for _, tc := range cases {
		if got := DefaultCheckConcurrencyFor(tc.cpus, tc.mem); got != tc.want {
			t.Errorf("%s: DefaultCheckConcurrencyFor(%d, %d) = %d, want %d", tc.name, tc.cpus, tc.mem, got, tc.want)
		}
	}

	t.Setenv("GITSLICE_CHECK_CONCURRENCY", "5")
	if got := cap(CheckSlotsFor(0)); got != 5 {
		t.Fatalf("CheckSlotsFor(0) with env=5 = %d, want 5", got)
	}
	if got := cap(CheckSlotsFor(3)); got != 3 {
		t.Fatalf("CheckSlotsFor(3) override = %d, want 3", got)
	}
	t.Setenv("GITSLICE_CHECK_CONCURRENCY", "unlimited")
	if got := CheckSlotsFor(0); got != nil {
		t.Fatalf("CheckSlotsFor(0) with env=unlimited = %v, want nil", got)
	}
	if got := CheckSlotsFor(-1); got != nil {
		t.Fatalf("CheckSlotsFor(-1) = %v, want nil", got)
	}
}

func TestCollectRunnerMetadataCacheTelemetryAndTTL(t *testing.T) {
	origNow := runnerCacheNowFn
	origCheck := measureCheckCacheUsedFn
	origBuilder := measureBuilderCacheUsedFn
	t.Cleanup(func() {
		runnerCacheNowFn = origNow
		measureCheckCacheUsedFn = origCheck
		measureBuilderCacheUsedFn = origBuilder
		runnerCacheUsage.mu.Lock()
		runnerCacheUsage.hasSnapshot = false
		runnerCacheUsage.invalidated = false
		runnerCacheUsage.checkUsed = nil
		runnerCacheUsage.builderUsed = nil
		runnerCacheUsage.mu.Unlock()
	})

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	runnerCacheNowFn = func() time.Time { return now }

	checkCalls := 0
	builderCalls := 0
	var checkBytes int64 = 18 << 30
	var builderBytes int64 = 12 << 30
	measureCheckCacheUsedFn = func() *int64 {
		checkCalls++
		return int64Ptr(checkBytes)
	}
	measureBuilderCacheUsedFn = func([]string) *int64 {
		builderCalls++
		return int64Ptr(builderBytes)
	}
	runnerCacheUsage.mu.Lock()
	runnerCacheUsage.hasSnapshot = false
	runnerCacheUsage.invalidated = false
	runnerCacheUsage.mu.Unlock()

	// Configured explicit caps (200g / 50g).
	t.Setenv(checkexec.CheckCacheMaxEnv, "200g")
	t.Setenv(checkexec.BuilderCacheMaxEnv, "50g")
	meta := CollectRunnerMetadata(nil, []string{"docker"}, false, 2)
	if meta.CheckCacheMaxBytes == nil || *meta.CheckCacheMaxBytes != 200<<30 {
		t.Fatalf("CheckCacheMaxBytes = %v, want %d", meta.CheckCacheMaxBytes, int64(200<<30))
	}
	if meta.BuilderCacheMaxBytes == nil || *meta.BuilderCacheMaxBytes != 50<<30 {
		t.Fatalf("BuilderCacheMaxBytes = %v, want %d", meta.BuilderCacheMaxBytes, int64(50<<30))
	}
	if meta.CheckCacheUsedBytes == nil || *meta.CheckCacheUsedBytes != 18<<30 {
		t.Fatalf("CheckCacheUsedBytes = %v, want %d", meta.CheckCacheUsedBytes, int64(18<<30))
	}
	if meta.BuilderCacheUsedBytes == nil || *meta.BuilderCacheUsedBytes != 12<<30 {
		t.Fatalf("BuilderCacheUsedBytes = %v, want %d", meta.BuilderCacheUsedBytes, int64(12<<30))
	}
	if checkCalls != 1 || builderCalls != 1 {
		t.Fatalf("initial measure calls = (%d, %d), want (1, 1)", checkCalls, builderCalls)
	}

	// Within TTL (30s): usage stays cached without re-measuring, while max caps
	// still reflect current config (0/"off" => explicit 0 = unlimited).
	now = now.Add(30 * time.Second)
	checkBytes = 99 << 30
	t.Setenv(checkexec.CheckCacheMaxEnv, "off")
	t.Setenv(checkexec.BuilderCacheMaxEnv, "0")
	meta2 := CollectRunnerMetadata(nil, []string{"docker"}, false, 2)
	if checkCalls != 1 || builderCalls != 1 {
		t.Fatalf("cached measure calls = (%d, %d), want (1, 1)", checkCalls, builderCalls)
	}
	if meta2.CheckCacheMaxBytes == nil || *meta2.CheckCacheMaxBytes != 0 {
		t.Fatalf("CheckCacheMaxBytes(off) = %v, want non-nil 0", meta2.CheckCacheMaxBytes)
	}
	if meta2.BuilderCacheMaxBytes == nil || *meta2.BuilderCacheMaxBytes != 0 {
		t.Fatalf("BuilderCacheMaxBytes(0) = %v, want non-nil 0", meta2.BuilderCacheMaxBytes)
	}
	if meta2.CheckCacheUsedBytes == nil || *meta2.CheckCacheUsedBytes != 18<<30 {
		t.Fatalf("expected cached CheckCacheUsedBytes 18GiB, got %v", meta2.CheckCacheUsedBytes)
	}

	// InvalidateCache forces immediate refresh even inside TTL.
	InvalidateRunnerCacheUsageCache()
	meta3 := CollectRunnerMetadata(nil, []string{"docker"}, false, 2)
	if checkCalls != 2 || builderCalls != 2 {
		t.Fatalf("after invalidate calls = (%d, %d), want (2, 2)", checkCalls, builderCalls)
	}
	if meta3.CheckCacheUsedBytes == nil || *meta3.CheckCacheUsedBytes != 99<<30 {
		t.Fatalf("refreshed CheckCacheUsedBytes = %v, want 99GiB", meta3.CheckCacheUsedBytes)
	}

	// After TTL expires, refreshes automatically; invalid env leaves max nil.
	now = now.Add(runnerCacheUsageTTL + time.Second)
	t.Setenv(checkexec.CheckCacheMaxEnv, "not-a-size")
	t.Setenv(checkexec.BuilderCacheMaxEnv, "bogus")
	meta4 := CollectRunnerMetadata(nil, []string{"docker"}, false, 2)
	if checkCalls != 3 || builderCalls != 3 {
		t.Fatalf("after TTL calls = (%d, %d), want (3, 3)", checkCalls, builderCalls)
	}
	if meta4.CheckCacheMaxBytes != nil || meta4.BuilderCacheMaxBytes != nil {
		t.Fatalf("malformed env should leave max nil, got check=%v builder=%v", meta4.CheckCacheMaxBytes, meta4.BuilderCacheMaxBytes)
	}
}

func TestFormatRunnerCacheSummaryAndSpec(t *testing.T) {
	if got := FormatRunnerCacheSummary(&corev1.RunnerMetadata{}); got != "" {
		t.Fatalf("empty cache summary = %q, want empty", got)
	}
	checkUsed := int64(18 << 30)
	checkMax := int64(200 << 30)
	builderUsed := int64(12 << 30)
	builderMax := int64(50 << 30)
	zero := int64(0)

	got := FormatRunnerCacheSummary(&corev1.RunnerMetadata{
		CheckCacheUsedBytes:   &checkUsed,
		CheckCacheMaxBytes:    &checkMax,
		BuilderCacheUsedBytes: &builderUsed,
		BuilderCacheMaxBytes:  &builderMax,
	})
	if want := "check 18 GiB / 200 GiB, builder 12 GiB / 50 GiB"; got != want {
		t.Fatalf("FormatRunnerCacheSummary = %q, want %q", got, want)
	}

	gotUnlimited := FormatRunnerCacheSummary(&corev1.RunnerMetadata{
		CheckCacheUsedBytes:  &zero,
		CheckCacheMaxBytes:   &zero,
		BuilderCacheMaxBytes: &builderMax,
	})
	if want := "check 0 B / unlimited, builder 50 GiB max"; gotUnlimited != want {
		t.Fatalf("FormatRunnerCacheSummary(unlimited) = %q, want %q", gotUnlimited, want)
	}

	spec := FormatRunnerSpec(&corev1.RunnerMetadata{
		Os:                  "linux",
		Arch:                "amd64",
		CpuCores:            4,
		CheckCacheUsedBytes: &checkUsed,
		CheckCacheMaxBytes:  &checkMax,
	})
	if want := "linux · amd64 · 4c · cache check 18 GiB / 200 GiB"; spec != want {
		t.Fatalf("FormatRunnerSpec(with cache) = %q, want %q", spec, want)
	}
}

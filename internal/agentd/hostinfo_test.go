package agentd

import (
	"reflect"
	"runtime"
	"testing"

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
	got := NormalizeRunnerLabels([]string{" Prod-VM ", "gpu", "LINUX", "gpu", ""}, "linux", "amd64")
	want := []string{"prod-vm", "gpu", "linux", "amd64"}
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
	wantLabels := []string{"deploy-prod", runtime.GOOS, runtime.GOARCH}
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

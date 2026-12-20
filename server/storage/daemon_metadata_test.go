package storage

import (
	"reflect"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestRunnerMetadataNormalizeAndJSONRoundTrip(t *testing.T) {
	if got := NormalizeRunnerMetadata(&corev1.RunnerMetadata{}); got != nil {
		t.Fatalf("empty metadata normalized to %+v, want nil", got)
	}
	if b, err := MarshalRunnerMetadata(nil); err != nil || b != nil {
		t.Fatalf("MarshalRunnerMetadata(nil) = (%q, %v), want (nil, nil)", b, err)
	}

	in := &corev1.RunnerMetadata{
		Os:                " Linux ",
		Arch:              " AMD64 ",
		OsVersion:         " Ubuntu 24.04.2 LTS ",
		CpuCores:          8,
		CpuModel:          " Intel Xeon ",
		MemoryBytes:       32 * 1024 * 1024 * 1024,
		DiskFreeBytes:     120 * 1024 * 1024 * 1024,
		ContainerRuntimes: []string{"Docker", "docker", "  "},
		AllowHostExec:     true,
		CheckConcurrency:  4,
		Labels:            []string{"Prod-VM", "linux", "prod-vm"},
		Hostname:          " ci-box-01 ",
	}
	encoded, err := MarshalRunnerMetadata(in)
	if err != nil {
		t.Fatalf("MarshalRunnerMetadata: %v", err)
	}
	decoded, err := UnmarshalRunnerMetadata(encoded)
	if err != nil {
		t.Fatalf("UnmarshalRunnerMetadata: %v", err)
	}
	if decoded == nil {
		t.Fatal("decoded metadata is nil")
	}
	if decoded.GetOs() != "linux" || decoded.GetArch() != "amd64" || decoded.GetOsVersion() != "Ubuntu 24.04.2 LTS" {
		t.Fatalf("os fields mismatch: %+v", decoded)
	}
	if decoded.GetCpuCores() != 8 || decoded.GetMemoryBytes() != 32*1024*1024*1024 || decoded.GetDiskFreeBytes() != 120*1024*1024*1024 {
		t.Fatalf("hardware fields mismatch: %+v", decoded)
	}
	if !reflect.DeepEqual(decoded.GetContainerRuntimes(), []string{"docker"}) {
		t.Fatalf("container_runtimes = %v", decoded.GetContainerRuntimes())
	}
	if !reflect.DeepEqual(decoded.GetLabels(), []string{"prod-vm", "linux"}) {
		t.Fatalf("labels = %v", decoded.GetLabels())
	}
	if decoded.GetHostname() != "ci-box-01" || !decoded.GetAllowHostExec() || decoded.GetCheckConcurrency() != 4 {
		t.Fatalf("extra fields mismatch: %+v", decoded)
	}
	if decoded.CheckCacheMaxBytes != nil || decoded.CheckCacheUsedBytes != nil || decoded.BuilderCacheMaxBytes != nil || decoded.BuilderCacheUsedBytes != nil {
		t.Fatalf("unset cache fields should remain nil, got %+v", decoded)
	}
}

func TestRunnerMetadataCacheFieldsPresenceAndRoundTrip(t *testing.T) {
	int64Ptr := func(v int64) *int64 { return &v }

	// Explicit 0 (unlimited / 0 B) must be preserved as non-nil and not dropped as empty.
	onlyZero := &corev1.RunnerMetadata{
		CheckCacheMaxBytes:  int64Ptr(0),
		CheckCacheUsedBytes: int64Ptr(0),
	}
	rawZero, err := MarshalRunnerMetadata(onlyZero)
	if err != nil || len(rawZero) == 0 {
		t.Fatalf("MarshalRunnerMetadata(zero cache) = (%q, %v), want non-empty JSON", rawZero, err)
	}
	decodedZero, err := UnmarshalRunnerMetadata(rawZero)
	if err != nil || decodedZero == nil {
		t.Fatalf("UnmarshalRunnerMetadata(zero cache) = (%+v, %v)", decodedZero, err)
	}
	if decodedZero.CheckCacheMaxBytes == nil || *decodedZero.CheckCacheMaxBytes != 0 {
		t.Fatalf("CheckCacheMaxBytes = %v, want non-nil 0", decodedZero.CheckCacheMaxBytes)
	}
	if decodedZero.CheckCacheUsedBytes == nil || *decodedZero.CheckCacheUsedBytes != 0 {
		t.Fatalf("CheckCacheUsedBytes = %v, want non-nil 0", decodedZero.CheckCacheUsedBytes)
	}
	if decodedZero.BuilderCacheMaxBytes != nil || decodedZero.BuilderCacheUsedBytes != nil {
		t.Fatalf("unset builder cache fields should stay nil, got max=%v used=%v", decodedZero.BuilderCacheMaxBytes, decodedZero.BuilderCacheUsedBytes)
	}

	// Positive values round-trip accurately; negative values clamp to 0.
	in := &corev1.RunnerMetadata{
		CheckCacheMaxBytes:    int64Ptr(200 << 30),
		CheckCacheUsedBytes:   int64Ptr(18 << 30),
		BuilderCacheMaxBytes:  int64Ptr(50 << 30),
		BuilderCacheUsedBytes: int64Ptr(-5),
	}
	raw, err := MarshalRunnerMetadata(in)
	if err != nil {
		t.Fatalf("MarshalRunnerMetadata: %v", err)
	}
	got, err := UnmarshalRunnerMetadata(raw)
	if err != nil || got == nil {
		t.Fatalf("UnmarshalRunnerMetadata: (%+v, %v)", got, err)
	}
	if got.GetCheckCacheMaxBytes() != 200<<30 || got.GetCheckCacheUsedBytes() != 18<<30 || got.GetBuilderCacheMaxBytes() != 50<<30 {
		t.Fatalf("positive cache fields mismatch: %+v", got)
	}
	if got.BuilderCacheUsedBytes == nil || *got.BuilderCacheUsedBytes != 0 {
		t.Fatalf("negative BuilderCacheUsedBytes should clamp to 0, got %v", got.BuilderCacheUsedBytes)
	}
}

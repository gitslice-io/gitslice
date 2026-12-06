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
}

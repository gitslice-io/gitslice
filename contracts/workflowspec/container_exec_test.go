package workflowspec

import (
	"testing"
	"time"
)

func TestContainerExecTypesAndValidation(t *testing.T) {
	spec := ExecSpec{
		Name:  "app/unit",
		Run:   "go test ./...",
		Image: "golang:1.24",
		Build: &ImageBuild{
			ContextDir: "/acme/app",
			Dockerfile: ".gitslice/Dockerfile",
			Inputs:     []string{"go.mod", "go.sum"},
			Timeout:    DefaultBuildTimeout,
		},
		Setup: []string{"apk add --no-cache git"},
		Services: []ExecServiceSpec{{
			Name:         "postgres",
			Image:        "postgres:16",
			Env:          map[string]string{"POSTGRES_PASSWORD": "test"},
			Ready:        "pg_isready",
			ReadyTimeout: 30 * time.Second,
			Memory:       "1g",
		}},
		Cache:            []string{"/cache/go-build"},
		WorkingDir:       "/acme/app",
		MaterializePaths: []string{"/acme/app"},
		Env:              map[string]string{"GOFLAGS": "-mod=readonly"},
		Network:          false,
		Memory:           "4g",
		CPUs:             "2.5",
		Timeout:          15 * time.Minute,
		Required:         true,
		Scope:            "acme/app",
		CapturePaths:     []string{"/acme/app/go.sum"},
	}
	if spec.Build.Timeout != 30*time.Minute || spec.Services[0].ReadyTimeout != 30*time.Second {
		t.Fatalf("unexpected ExecSpec: %+v", spec)
	}
	skip := SkippedCheck{Name: "app/e2e", Reason: "out of slice"}
	if skip.Name != "app/e2e" || skip.Reason != "out of slice" {
		t.Fatalf("unexpected SkippedCheck: %+v", skip)
	}

	validImages := []string{
		"alpine",
		"golang:1.24-alpine",
		"ghcr.io/acme/dev-agent:v1",
		"localhost:5000/gitslice/ci:latest",
		"postgres:16@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}
	for _, img := range validImages {
		if err := ValidateImageRef(img); err != nil {
			t.Errorf("ValidateImageRef(%q) unexpected error: %v", img, err)
		}
	}
	invalidImages := []string{
		"",
		"-alpine",
		"alpine:latest extra",
		"ghcr.io/acme/../bad:v1",
		"alpine@sha256:short",
		"localhost:99999/img:v1",
		"alpine:",
	}
	for _, img := range invalidImages {
		if err := ValidateImageRef(img); err == nil {
			t.Errorf("ValidateImageRef(%q) expected error", img)
		}
	}

	if err := ValidateEnvKey("GO_FLAGS_1"); err != nil {
		t.Fatalf("ValidateEnvKey valid: %v", err)
	}
	if err := ValidateEnvKey("1BAD"); err == nil {
		t.Fatal("ValidateEnvKey(1BAD) expected error")
	}
	if err := ValidateEnvMap(map[string]string{"FOO": "bar", "BAZ": "qux"}); err != nil {
		t.Fatalf("ValidateEnvMap valid: %v", err)
	}
	if err := ValidateEnvMap(map[string]string{"FOO": "line1\nline2"}); err == nil {
		t.Fatal("ValidateEnvMap newline expected error")
	}

	if err := ValidateSetupCommands([]string{"apt-get update"}); err != nil {
		t.Fatalf("ValidateSetupCommands valid: %v", err)
	}
	if err := ValidateSetupCommands([]string{"echo ok\nRUN evil"}); err == nil {
		t.Fatal("ValidateSetupCommands newline expected error")
	}
	if err := ValidateSetupCommands([]string{"   "}); err == nil {
		t.Fatal("ValidateSetupCommands blank expected error")
	}

	if err := ValidateCacheList("ci", []string{"/cache/go-build"}); err != nil {
		t.Fatalf("ValidateCacheList valid: %v", err)
	}
	for _, bad := range []string{"", "relative/path", "/cache/../escape", "/", "/bad\npath"} {
		if err := ValidateCacheList("ci", []string{bad}); err == nil {
			t.Errorf("ValidateCacheList(%q) expected error", bad)
		}
	}

	if got, err := ParseMemoryBytes("4g"); err != nil || got != 4<<30 {
		t.Fatalf("ParseMemoryBytes(4g) = %d, %v", got, err)
	}
	if got, err := ParseMemoryBytes("512MB"); err != nil || got != 512<<20 {
		t.Fatalf("ParseMemoryBytes(512MB) = %d, %v", got, err)
	}
	if got := FormatMemoryBytes(4 << 30); got != "4g" {
		t.Fatalf("FormatMemoryBytes(4GiB) = %q, want 4g", got)
	}
	if got := FormatMemoryBytes(512 << 20); got != "512m" {
		t.Fatalf("FormatMemoryBytes(512MiB) = %q, want 512m", got)
	}
	if _, err := ParseMemoryBytes("-1g"); err == nil {
		t.Fatal("ParseMemoryBytes(-1g) expected error")
	}

	if got, err := ParseCPUs("2.5"); err != nil || got != 2.5 {
		t.Fatalf("ParseCPUs(2.5) = %v, %v", got, err)
	}
	if got := FormatCPUs(2.50); got != "2.5" {
		t.Fatalf("FormatCPUs(2.50) = %q, want 2.5", got)
	}
	if _, err := ParseCPUs("0"); err == nil {
		t.Fatal("ParseCPUs(0) expected error")
	}
}

package checks

import (
	"testing"
	"time"
)

func TestParseBuildAndServicesAndValidation(t *testing.T) {
	b, err := ParseBuild("ci", &RawBuild{
		Context:    ".",
		Dockerfile: "ops/ci/Dockerfile",
		Inputs:     []string{"go.mod", "go.sum"},
		Timeout:    "15m",
	})
	if err != nil {
		t.Fatalf("ParseBuild: %v", err)
	}
	if b.Context != "." || b.Dockerfile != "ops/ci/Dockerfile" || b.Timeout != 15*time.Minute {
		t.Fatalf("unexpected build: %+v", b)
	}
	if _, err := ParseBuild("ci", &RawBuild{Dockerfile: "../bad"}); err == nil {
		t.Fatal("expected .. dockerfile error")
	}

	svcs, err := ParseServices(map[string]RawService{
		"postgres": {
			Image:        "postgres:16",
			Env:          map[string]string{"POSTGRES_PASSWORD": "test"},
			Ready:        "pg_isready",
			ReadyTimeout: "30s",
			Memory:       "1g",
		},
	})
	if err != nil {
		t.Fatalf("ParseServices: %v", err)
	}
	if svcs["postgres"].ReadyTimeout != 30*time.Second {
		t.Fatalf("unexpected service: %+v", svcs["postgres"])
	}
	if _, err := ParseServices(map[string]RawService{"Bad_Name": {Image: "postgres:16"}}); err == nil {
		t.Fatal("expected invalid service name error")
	}

	if err := ValidateCacheList("ci", []string{"/cache/go-build"}); err != nil {
		t.Fatalf("ValidateCacheList valid: %v", err)
	}
	if err := ValidateCacheList("ci", []string{"relative/path"}); err == nil {
		t.Fatal("expected relative cache path error")
	}
	if got, err := ParseMemoryBytes("4g"); err != nil || got != 4<<30 {
		t.Fatalf("ParseMemoryBytes(4g) = %d, %v", got, err)
	}
	if got, err := ParseCPUs("2.5"); err != nil || got != 2.5 {
		t.Fatalf("ParseCPUs(2.5) = %v, %v", got, err)
	}
}

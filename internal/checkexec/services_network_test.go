package checkexec

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsNetworkPoolExhausted(t *testing.T) {
	if !isNetworkPoolExhausted("Error response from daemon: all predefined address pools have been fully subnetted") {
		t.Fatal("expected subnet exhaustion error to match")
	}
	if !isNetworkPoolExhausted("could not find an available, non-overlapping IPv4 address pool among the defaults") {
		t.Fatal("expected non-overlapping IPv4 pool error to match")
	}
	if isNetworkPoolExhausted("permission denied") {
		t.Fatal("unexpected match on unrelated error")
	}
}

func TestCreateRunNetworkSelfHealsAfterCleaningOrphanedNetworks(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "cleaned")
	fakeDocker := filepath.Join(dir, "docker")
	script := `#!/bin/sh
STATE="` + stateFile + `"
if [ "$1" = "network" ] && [ "$2" = "create" ]; then
  if [ ! -f "$STATE" ]; then
    echo "Error response from daemon: all predefined address pools have been fully subnetted" >&2
    exit 1
  fi
  echo "net-created"
  exit 0
fi
if [ "$1" = "network" ] && [ "$2" = "ls" ]; then
  echo "gitslice-net-orphan1"
  echo "gitslice-net-inuse"
  echo "bridge"
  exit 0
fi
if [ "$1" = "network" ] && [ "$2" = "rm" ]; then
  if [ "$4" = "gitslice-net-orphan1" ]; then
    touch "$STATE"
    exit 0
  fi
  echo "network has active endpoints" >&2
  exit 1
fi
exit 1
`
	if err := os.WriteFile(fakeDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	rt := RuntimeInfo{Name: "docker", Path: fakeDocker}
	if err := createRunNetwork(context.Background(), rt, "gitslice-net-fresh", true); err != nil {
		t.Fatalf("createRunNetwork should self-heal after pruning orphaned network, got: %v", err)
	}
	if _, err := os.Stat(stateFile); err != nil {
		t.Fatalf("expected orphaned network to be removed: %v", err)
	}
	// Verify non-pool errors are not masked.
	err := createRunNetwork(context.Background(), RuntimeInfo{Name: "docker", Path: "/nonexistent/docker"}, "gitslice-net-x", true)
	if err == nil || !strings.Contains(err.Error(), "create the run's network") {
		t.Fatalf("expected error for invalid binary, got %v", err)
	}
}

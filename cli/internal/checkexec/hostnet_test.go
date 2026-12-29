package checkexec

import (
	"strings"
	"testing"

	"gitslice.io/gitslice/contracts/workflowspec"
)

// On the host network (a Cloudflare runner), a check without network access
// runs on the host network too: --network=none needs a fresh network
// namespace the runner cannot create, so it would fail at container
// creation. A check with network access gets the host's, and services
// resolve to 127.0.0.1.
func TestContainerRunArgsOnTheHostNetwork(t *testing.T) {
	t.Setenv("GITSLICE_CHECK_HOST_NETWORK", "1")
	argsFor := func(spec workflowspec.ExecSpec, run containerRun) string {
		t.Helper()
		args, err := containerRunArgs("/w", "img", "c1", spec, run)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(args, " ")
	}
	if got := argsFor(workflowspec.ExecSpec{Run: "true"}, containerRun{}); !strings.Contains(got, "--network=host") || strings.Contains(got, "--network=none") {
		t.Fatalf("offline check: %s", got)
	}
	if got := argsFor(workflowspec.ExecSpec{Run: "true", Network: true}, containerRun{}); !strings.Contains(got, "--network=host") {
		t.Fatalf("online check: %s", got)
	}
	got := argsFor(workflowspec.ExecSpec{Run: "true"}, containerRun{network: hostNetwork, hosts: []string{"postgres"}})
	if !strings.Contains(got, "--network=host") || !strings.Contains(got, "--add-host postgres:127.0.0.1") {
		t.Fatalf("check with a service: %s", got)
	}
	t.Setenv("GITSLICE_CHECK_HOST_NETWORK", "")
	if got := argsFor(workflowspec.ExecSpec{Run: "true", Network: true}, containerRun{}); strings.Contains(got, "--network") {
		t.Fatalf("online check off the host network: %s", got)
	}
}

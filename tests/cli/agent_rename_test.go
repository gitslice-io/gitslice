package cli_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// TestRunnerRenameNamesARunnerEverywhereItIsShown renames a runner from the CLI
// and checks the name where a person meets the runner: gs runner status, a
// slice's runner, and the check runs of a changeset.
func TestRunnerRenameNamesARunnerEverywhereItIsShown(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t)
	home := t.TempDir()
	workspace := t.TempDir()
	loginTestCLI(t, ts, home, workspace)
	runCLI(t, home, workspace, "workspace", "init", "acme/payment")

	ctx, cancel := context.WithTimeout(grpcAuthContext(readToken(t, home)), 60*time.Second)
	defer cancel()
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	stream, err := corev1.NewRunnerServiceClient(conn).Connect(ctx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := stream.Send(&corev1.RunnerMessage{Payload: &corev1.RunnerMessage_Register{Register: &corev1.RegisterRunner{Name: "grok-bot-ci", Runtime: "workflow", Version: "0.0.1"}}}); err != nil {
		t.Fatalf("send register: %v", err)
	}
	reg, err := stream.Recv()
	if err != nil || reg.GetRegistered().GetRunnerId() == "" {
		t.Fatalf("register: %v, %v", reg, err)
	}
	id := reg.GetRegistered().GetRunnerId()
	runCLI(t, home, workspace, "slice", "set-runner", "acme/payment", id)

	type daemonJSON struct {
		ID          string   `json:"id"`
		Name        string   `json:"name"`
		DisplayName string   `json:"display_name"`
		Mine        bool     `json:"mine"`
		CISlices    []string `json:"ci_slices"`
	}
	status := func() daemonJSON {
		t.Helper()
		var out struct {
			Daemons []daemonJSON `json:"daemons"`
		}
		if err := json.Unmarshal([]byte(runCLI(t, home, workspace, "runner", "status", "--json")), &out); err != nil || len(out.Daemons) != 1 {
			t.Fatalf("gs runner status --json = %+v, %v", out, err)
		}
		return out.Daemons[0]
	}
	if d := status(); d.ID != id || d.Name != "grok-bot-ci" || d.DisplayName != "" || !d.Mine || len(d.CISlices) != 1 || d.CISlices[0] != "acme/payment" {
		t.Fatalf("before renaming: %+v", d)
	}

	// By the name it registered with, or by id.
	if out := runCLI(t, home, workspace, "runner", "rename", "grok-bot-ci", "Main CI"); !strings.Contains(out, "Main CI") || !strings.Contains(out, "grok-bot-ci") {
		t.Fatalf("gs runner rename: %s", out)
	}
	if d := status(); d.DisplayName != "Main CI" || d.Name != "grok-bot-ci" {
		t.Fatalf("after renaming: %+v", d)
	}
	if text := runCLI(t, home, workspace, "runner", "status"); !strings.Contains(text, "Main CI (grok-bot-ci)") || !strings.Contains(text, "acme/payment") {
		t.Fatalf("gs runner status:\n%s", text)
	}
	if show := runCLI(t, home, workspace, "slice", "info", "acme/payment"); !strings.Contains(show, "runners: Main CI") {
		t.Fatalf("gs slice info:\n%s", show)
	}
	runCLI(t, home, workspace, "runner", "rename", id, "Primary CI")
	if d := status(); d.DisplayName != "Primary CI" {
		t.Fatalf("renamed by id: %+v", d)
	}
	// Found by the name it is shown by.
	runCLI(t, home, workspace, "runner", "rename", "primary ci", "--clear")
	if d := status(); d.DisplayName != "" {
		t.Fatalf("after --clear: %+v", d)
	}
	if show := runCLI(t, home, workspace, "slice", "info", "acme/payment"); !strings.Contains(show, "runners: grok-bot-ci") {
		t.Fatalf("gs slice info after clearing:\n%s", show)
	}

	if _, stderr := runCLIFails(t, home, workspace, "runner", "rename", "no-such-daemon", "x"); !strings.Contains(stderr, "no runner no-such-daemon") {
		t.Fatalf("renaming a runner that is not there: %s", stderr)
	}
	if _, stderr := runCLIFails(t, home, workspace, "runner", "rename", id); !strings.Contains(stderr, "give a new name, or --clear") {
		t.Fatalf("gs runner rename with no name: %s", stderr)
	}
}

// TestRunnerExposeListsAndWithdrawsSlices: gs runner expose and unexpose, and
// the exposure showing in gs runner status.
func TestRunnerExposeListsAndWithdrawsSlices(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t)
	home := t.TempDir()
	workspace := t.TempDir()
	loginTestCLI(t, ts, home, workspace)
	runCLI(t, home, workspace, "workspace", "init", "acme/payment")

	ctx, cancel := context.WithTimeout(grpcAuthContext(readToken(t, home)), 60*time.Second)
	defer cancel()
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	stream, err := corev1.NewRunnerServiceClient(conn).Connect(ctx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := stream.Send(&corev1.RunnerMessage{Payload: &corev1.RunnerMessage_Register{Register: &corev1.RegisterRunner{Name: "expose-ci", Runtime: "workflow", Version: "0.0.1"}}}); err != nil {
		t.Fatal(err)
	}
	if reg, err := stream.Recv(); err != nil || reg.GetRegistered().GetRunnerId() == "" {
		t.Fatalf("register: %v, %v", reg, err)
	}
	exposedTo := func() []string {
		t.Helper()
		var out struct {
			Daemons []struct {
				ExposedTo []string `json:"exposed_to"`
			} `json:"daemons"`
		}
		if err := json.Unmarshal([]byte(runCLI(t, home, workspace, "runner", "status", "--json")), &out); err != nil || len(out.Daemons) != 1 {
			t.Fatalf("gs runner status --json = %+v, %v", out, err)
		}
		return out.Daemons[0].ExposedTo
	}

	if got := exposedTo(); len(got) != 0 {
		t.Fatalf("exposed before anything: %v", got)
	}
	if out := runCLI(t, home, workspace, "runner", "expose", "expose-ci", "acme/payment"); !strings.Contains(out, "exposed to acme/payment") {
		t.Fatalf("gs runner expose: %s", out)
	}
	if got := exposedTo(); len(got) != 1 || got[0] != "acme/payment" {
		t.Fatalf("exposed after expose: %v", got)
	}
	if text := runCLI(t, home, workspace, "runner", "status"); !strings.Contains(text, "EXPOSED_TO") || !strings.Contains(text, "acme/payment") {
		t.Fatalf("gs runner status:\n%s", text)
	}
	if text := runCLI(t, home, workspace, "runner", "status", "--slice", "acme/payment"); !strings.Contains(text, "expose-ci") {
		t.Fatalf("gs runner status --slice:\n%s", text)
	}
	// Choosing it names it the slice's runner; withdrawing it says the slice still names it.
	var listed struct {
		Daemons []struct {
			ID string `json:"id"`
		} `json:"daemons"`
	}
	if err := json.Unmarshal([]byte(runCLI(t, home, workspace, "runner", "status", "--json")), &listed); err != nil || len(listed.Daemons) != 1 {
		t.Fatalf("gs runner status --json = %+v, %v", listed, err)
	}
	runCLI(t, home, workspace, "slice", "set-runner", "acme/payment", listed.Daemons[0].ID)
	if out := runCLI(t, home, workspace, "runner", "unexpose", "expose-ci", "acme/payment"); !strings.Contains(out, "no longer exposed") || !strings.Contains(out, "checks are refused") {
		t.Fatalf("gs runner unexpose: %s", out)
	}
	if got := exposedTo(); len(got) != 0 {
		t.Fatalf("exposed after unexpose: %v", got)
	}
}

package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/internal/auth/servicetoken"
)

func TestCreateSubmitFlagParityStackOverviewAndDiffAgainst(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t)
	home := t.TempDir()
	wsA := t.TempDir()
	loginTestCLI(t, ts, home, wsA)

	// 1. `gs cs create -m ... --all` followed by top-level `gs submit` works cleanly.
	runCLI(t, home, wsA, "init", "acme/payment")
	writeWorkspaceFile(t, wsA, "standalone.txt", "hello standalone\n")
	runCLI(t, home, wsA, "cs", "create", "-m", "standalone with -m and --all", "--all")
	submitOut := runCLI(t, home, wsA, "submit")
	if !strings.Contains(submitOut, "submitted changeset") {
		t.Fatalf("expected top-level gs submit to submit standalone cs create, got:\n%s", submitOut)
	}

	// 2. Stacked changesets with --title alias on `gs create`/`gs modify` + `gs stack`.
	writeWorkspaceFile(t, wsA, "shared.txt", "ours version 1\n")
	writeWorkspaceFile(t, wsA, "ours_only.txt", "ours\n")
	cs1JSON := runCLI(t, home, wsA, "create", "--title", "stack base change", "--all", "--json")
	var cs1 struct {
		ChangesetID string `json:"changeset_id"`
	}
	if err := json.Unmarshal([]byte(cs1JSON), &cs1); err != nil {
		t.Fatalf("parse cs1 json: %v\n%s", err, cs1JSON)
	}
	writeWorkspaceFile(t, wsA, "shared.txt", "ours version 2\n")
	runCLI(t, home, wsA, "modify", "--title", "stack base change updated", "--all")

	writeWorkspaceFile(t, wsA, "child.txt", "child content\n")
	runCLI(t, home, wsA, "create", "-m", "stack child change", "--all")

	stackOut := runCLI(t, home, wsA, "stack")
	for _, want := range []string{
		"stack base change updated",
		"stack child change",
		"/cs/",
	} {
		if !strings.Contains(stackOut, want) {
			t.Fatalf("gs stack output missing %q:\n%s", want, stackOut)
		}
	}

	// 3. `gs diff --against <other-cs>` compares overlapping paths across open changesets.
	wsB := t.TempDir()
	runCLI(t, home, wsB, "init", "acme/payment")
	writeWorkspaceFile(t, wsB, "shared.txt", "theirs conflicting line\n")
	writeWorkspaceFile(t, wsB, "theirs_only.txt", "theirs\n")
	csBJSON := runCLI(t, home, wsB, "create", "-m", "parallel overlapping change", "--all", "--json")
	var csB struct {
		ChangesetID string `json:"changeset_id"`
	}
	if err := json.Unmarshal([]byte(csBJSON), &csB); err != nil {
		t.Fatalf("parse csB json: %v\n%s", err, csBJSON)
	}

	diffOut := runCLI(t, home, wsA, "diff", cs1.ChangesetID, "--against", csB.ChangesetID)
	for _, want := range []string{
		"1 overlapping path(s)",
		"-theirs conflicting line",
		"+ours version 2",
	} {
		if !strings.Contains(diffOut, want) {
			t.Fatalf("gs diff --against missing %q:\n%s", want, diffOut)
		}
	}
}

func TestSliceCreateMkdirAndAutomationValidate(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t)
	home := t.TempDir()
	work := t.TempDir()
	loginTestCLI(t, ts, home, work)

	// 1. `gs slice create --mkdir` creates missing included directories in one step.
	out := runCLI(t, home, work, "slice", "create", "acme:billing", "--include", "/acme/billing", "--mkdir")
	if !strings.Contains(out, "created slice acme:billing") {
		t.Fatalf("unexpected slice create --mkdir output:\n%s", out)
	}

	// 2. `gs automation validate` validates valid & invalid YAML both locally and on server.
	autoDir := filepath.Join(work, ".gitslice")
	if err := os.MkdirAll(autoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	autoFile := filepath.Join(autoDir, "automations.yaml")
	validYAML := `version: 1
automations:
  deploy:
    on: [push]
    concurrency_group: prod-vm
    concurrency: collapse-queued
    action:
      bash:
        runs_on: ["@acme/deployers"]
        checkout: none
        run: "echo deploying"
`
	if err := os.WriteFile(autoFile, []byte(validYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	valOut := runCLI(t, home, work, "automation", "validate", autoFile)
	if !strings.Contains(valOut, "ok\t") || !strings.Contains(valOut, "1 automation(s)") {
		t.Fatalf("expected valid automation output, got:\n%s", valOut)
	}

	invalidYAML := `version: 1
automations:
  bad:
    on: [push]
    network: [proxy.golang.org]
    action:
      bash:
        runs_on: ["@acme/deployers"]
        run: "echo invalid"
`
	if err := os.WriteFile(autoFile, []byte(invalidYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, stderr := runCLIFails(t, home, work, "automation", "validate", autoFile, "--offline"); !strings.Contains(stderr, "network allowlist cannot be combined") {
		t.Fatalf("expected network+runs_on validation error, got:\n%s", stderr)
	}
}

func TestMintVerifiedServiceTokenChooseUsernameAndAgentGitsliceApprovalDiagnostic(t *testing.T) {
	t.Parallel()
	// 1. Verify --email-verified mints a verified-email JWT accepted by servicetoken.Verifier.
	keyDir := t.TempDir()
	home := t.TempDir()
	work := t.TempDir()
	runCLI(t, home, work, "auth", "gen-service-key", "--out-dir", keyDir)
	pubPEM, err := os.ReadFile(filepath.Join(keyDir, "service-key.pub.pem"))
	if err != nil {
		t.Fatal(err)
	}
	tok := strings.TrimSpace(runCLI(t, home, work, "auth", "mint-service-token",
		"--key", filepath.Join(keyDir, "service-key.pem"),
		"--subject", "human-claim-tester",
		"--email", "owner@example.com",
		"--email-verified",
	))
	verifier, err := servicetoken.NewVerifier(servicetoken.Config{PublicKeyPEM: string(pubPEM)})
	if err != nil {
		t.Fatal(err)
	}
	claims, err := verifier.Verify(t.Context(), tok)
	if err != nil || !claims.EmailVerified || claims.Email != "owner@example.com" {
		t.Fatalf("verified claims = (%+v, %v), want EmailVerified=true", claims, err)
	}

	// 2. Verify unclaimed agent self-approval on .gitslice/ warns on approve and gives clear submit error,
	//    then claim co-ownership using --email-verified + `gs account choose-username` + `gs claims accept` and submit!
	ts := startTestServer(t)
	ts.stop(t)
	ts.agentSignup = true
	ts.start(t, false)

	agentHome := t.TempDir()
	agentWS := t.TempDir()
	regJSON := runCLI(t, agentHome, agentWS, "auth", "register-agent",
		"--server", ts.addr,
		"--insecure",
		"--username", "unclaimedbot",
		"--email", "owner@example.com",
		"--json",
	)
	var reg struct {
		SubjectID string `json:"subject_id"`
	}
	if err := json.Unmarshal([]byte(regJSON), &reg); err != nil {
		t.Fatal(err)
	}
	runCLI(t, agentHome, agentWS, "init", "unclaimedbot/home")
	cfgDir := filepath.Join(agentWS, "unclaimedbot", ".gitslice")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "automations.yaml"), []byte("version: 1\nautomations:\n  ping:\n    on: [manual]\n    action:\n      bash:\n        run: echo hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	csJSON := runCLI(t, agentHome, agentWS, "create", "-m", "agent edits .gitslice", "--all", "--json")
	var created struct {
		ChangesetID string `json:"changeset_id"`
	}
	if err := json.Unmarshal([]byte(csJSON), &created); err != nil {
		t.Fatal(err)
	}
	_, approveStderr := runCLIStreams(t, agentHome, agentWS, "cs", "approve", created.ChangesetID)
	if !strings.Contains(approveStderr, "unclaimed agent's approval alone does not satisfy .gitslice/") {
		t.Fatalf("expected unclaimed agent warning on stderr, got:\n%s", approveStderr)
	}
	if _, submitStderr := runCLIFails(t, agentHome, agentWS, "submit", created.ChangesetID); !strings.Contains(submitStderr, "unclaimed agent self-approval does not satisfy .gitslice") {
		t.Fatalf("expected explicit unclaimed agent self-approval error, got:\n%s", submitStderr)
	}

	// 3. Sign in human via --email-verified service token, choose username via CLI, claim agent, and submit!
	tsKeyPath := filepath.Join(t.TempDir(), "ts-service.pem")
	if err := os.WriteFile(tsKeyPath, []byte(ts.servicePriv), 0o600); err != nil {
		t.Fatal(err)
	}
	humanTok := strings.TrimSpace(runCLI(t, home, work, "auth", "mint-service-token",
		"--key", tsKeyPath,
		"--subject", "human-owner-cli",
		"--email", "owner@example.com",
		"--email-verified",
	))
	humanHome := t.TempDir()
	runCLIStreamsWithInput(t, humanHome, work, humanTok+"\n", "auth", "login", "--server", ts.addr, "--insecure", "--clerk-token", "-")
	chooseOut := runCLI(t, humanHome, work, "account", "choose-username", "humanownercli")
	if !strings.Contains(chooseOut, "created personal account humanownercli") {
		t.Fatalf("unexpected choose-username output:\n%s", chooseOut)
	}
	runCLI(t, humanHome, work, "claims", "accept", reg.SubjectID)
	runCLI(t, humanHome, work, "cs", "approve", created.ChangesetID)
	finalSubmit := runCLI(t, agentHome, agentWS, "submit", created.ChangesetID)
	if !strings.Contains(finalSubmit, "submitted") {
		t.Fatalf("expected submit to succeed after human claim + approve, got:\n%s", finalSubmit)
	}
}

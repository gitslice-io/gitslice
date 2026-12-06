package climem

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func servePublicSkill(t *testing.T) (string, string) {
	t.Helper()
	var pubBytes []byte
	var err error
	for _, p := range []string{
		filepath.Join("..", "..", "web", "public", "SKILL.md"),
		filepath.Join("..", "..", "..", "web", "public", "SKILL.md"),
	} {
		if pubBytes, err = os.ReadFile(p); err == nil {
			break
		}
	}
	if err != nil {
		// Standalone /gitslice/src checkouts do not include the sibling /gitslice/web slice;
		// serve a valid synthetic SKILL.md fixture so the onboarding flow stays tested.
		pubBytes = []byte("---\nname: gitslice\ndescription: Gitslice CLI skill\n---\n# Gitslice\n")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/SKILL.md" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		_, _ = w.Write(pubBytes)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, string(pubBytes)
}

func TestOnboardInvitesAndInitAgentGuideEndToEnd(t *testing.T) {
	ctx := context.Background()
	aliceTokens := map[string]string{}
	serverAddr, mem := startAgentSignupServerWithStores(t, true, aliceTokens)

	// Provision a human user "alice" with a verified email and a slice alice/app containing AGENTS.md.
	aliceSubjectID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderService, "svc-alice", "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Auth.SetVerifiedEmails(ctx, aliceSubjectID, storage.ProviderService, []string{"alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	aliceToken := "tok_alice_onboard_test"
	aliceTokens[aliceToken] = aliceSubjectID

	aliceHome := t.TempDir()
	aliceRunner := cli.Runner{Home: aliceHome, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	if err := aliceRunner.WriteUserConfig(cli.UserConfig{
		ServerAddr: serverAddr,
		Token:      aliceToken,
		SubjectID:  aliceSubjectID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Auth.ChooseUsername(ctx, aliceSubjectID, "alice"); err != nil {
		t.Fatalf("ChooseUsername: %v", err)
	}
	if _, err := mem.Slices.Create(ctx, aliceSubjectID, &corev1.SliceRef{Account: "alice", Slice: "app"}, []string{"/alice/app"}, "private", 0); err != nil {
		t.Fatal(err)
	}

	// Seed an AGENTS.md file in /alice/app via alice's CLI runner and publish it deterministically.
	var seedOut bytes.Buffer
	aliceRunner.Stdout = &seedOut
	if err := aliceRunner.Run(ctx, []string{"fs", "write", "/alice/app/AGENTS.md", "--text", "# Agent Guide\nRun go test ./...\n", "--no-submit", "--json"}); err != nil {
		t.Fatalf("seed AGENTS.md: %v", err)
	}
	var seedResp struct {
		ChangesetID string `json:"changeset_id"`
	}
	if err := json.Unmarshal(seedOut.Bytes(), &seedResp); err != nil || seedResp.ChangesetID == "" {
		t.Fatalf("unexpected seed response %q: %v", seedOut.String(), err)
	}
	if _, err := mem.Changesets.Submit(ctx, seedResp.ChangesetID, ""); err != nil {
		t.Fatalf("submit seed changeset: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatalf("publish seed changeset: %v", err)
	}

	// 1. Human creates a single-use invite for alice/app.
	var aliceOut, aliceErr bytes.Buffer
	aliceRunner.Stdout = &aliceOut
	aliceRunner.Stderr = &aliceErr
	if err := aliceRunner.Run(ctx, []string{"auth", "create-agent-invite", "--slice", "alice/app", "--role", "writer", "--username", "deploy-bot", "--json"}); err != nil {
		t.Fatalf("create-agent-invite: %v\n%s", err, aliceErr.String())
	}
	var invOut cli.TestCreateAgentInviteOutput
	if err := json.Unmarshal(aliceOut.Bytes(), &invOut); err != nil {
		t.Fatalf("unmarshal invite: %v", err)
	}
	if !strings.HasPrefix(invOut.Token, "gsi_") || invOut.Slice != "alice/app" || invOut.Role != "writer" {
		t.Fatalf("unexpected invite output: %+v", invOut)
	}

	// 2. Agent redeems invite with one-shot gs onboard --join --install-skill --dir.
	skillWebURL, _ := servePublicSkill(t)
	agentHome := t.TempDir()
	wsDir := filepath.Join(t.TempDir(), "ws")
	var agentOut, agentErr bytes.Buffer
	agentRunner := cli.Runner{Home: agentHome, Stdout: &agentOut, Stderr: &agentErr}
	if err := agentRunner.Run(ctx, []string{
		"onboard",
		"--server", serverAddr,
		"--web-url", skillWebURL,
		"--join", invOut.Token,
		"--install-skill",
		"--dir", wsDir,
		"--json",
	}); err != nil {
		t.Fatalf("onboard --join: %v\n%s", err, agentErr.String())
	}
	var onboardRes cli.TestOnboardOutput
	if err := json.Unmarshal(agentOut.Bytes(), &onboardRes); err != nil {
		t.Fatalf("unmarshal onboard: %v", err)
	}
	if onboardRes.Status != "joined" || onboardRes.Account != "deploy-bot" || onboardRes.WorkspaceDir != wsDir || len(onboardRes.SkillInstalled) == 0 {
		t.Fatalf("unexpected onboard output: %+v", onboardRes)
	}
	if _, err := os.Stat(filepath.Join(wsDir, "alice", "app", "AGENTS.md")); err != nil {
		t.Fatalf("expected AGENTS.md checked out in workspace: %v", err)
	}

	// 3. Running gs onboard again as the same agent is idempotent.
	agentOut.Reset()
	agentErr.Reset()
	if err := agentRunner.Run(ctx, []string{"onboard", "--server", serverAddr, "--slice", "alice/app", "--json"}); err != nil {
		t.Fatalf("idempotent onboard: %v\n%s", err, agentErr.String())
	}
	onboardRes = cli.TestOnboardOutput{}
	if err := json.Unmarshal(agentOut.Bytes(), &onboardRes); err != nil {
		t.Fatal(err)
	}
	if !onboardRes.AlreadyAuthenticated || onboardRes.Status != "already_authenticated" || onboardRes.SliceAccess != "accessible" {
		t.Fatalf("expected idempotent already_authenticated + accessible, got %+v", onboardRes)
	}

	// 4. Direct gs init --json discovers AGENTS.md in agent_guides.
	initDir := t.TempDir()
	agentOut.Reset()
	agentErr.Reset()
	agentRunner.Dir = initDir
	if err := agentRunner.Run(ctx, []string{"init", "alice/app", "--json"}); err != nil {
		t.Fatalf("gs init --json: %v\n%s", err, agentErr.String())
	}
	var initRes struct {
		SliceRef    string   `json:"slice_ref"`
		AgentGuides []string `json:"agent_guides"`
	}
	if err := json.Unmarshal(agentOut.Bytes(), &initRes); err != nil {
		t.Fatalf("unmarshal init: %v", err)
	}
	if initRes.SliceRef != "alice/app" || len(initRes.AgentGuides) != 1 || !strings.HasSuffix(initRes.AgentGuides[0], "AGENTS.md") {
		t.Fatalf("unexpected initRes: %+v", initRes)
	}

	// 5. Self-registration via gs onboard --email --slice + one-click gs claims accept grants the slice.
	agent2Home := t.TempDir()
	var agent2Out, agent2Err bytes.Buffer
	agent2Runner := cli.Runner{Home: agent2Home, Stdout: &agent2Out, Stderr: &agent2Err}
	if err := agent2Runner.Run(ctx, []string{
		"onboard",
		"--server", serverAddr,
		"--web-url", "https://gitslice.test",
		"--email", "alice@example.com",
		"--slice", "alice/app",
		"--role", "contributor",
		"--json",
	}); err != nil {
		t.Fatalf("onboard --email: %v\n%s", err, agent2Err.String())
	}
	var regOnboard cli.TestOnboardOutput
	if err := json.Unmarshal(agent2Out.Bytes(), &regOnboard); err != nil {
		t.Fatal(err)
	}
	if regOnboard.Status != "registered" || regOnboard.RequestedSlice != "alice/app" || regOnboard.RequestedRole != "contributor" || regOnboard.SliceAccess != "pending_access" {
		t.Fatalf("unexpected self-reg onboard: %+v", regOnboard)
	}

	// Alice accepts claim via CLI; --grant-slice defaults to true.
	aliceOut.Reset()
	aliceErr.Reset()
	if err := aliceRunner.Run(ctx, []string{"claims", "accept", regOnboard.SubjectID, "--json"}); err != nil {
		t.Fatalf("claims accept: %v\n%s", err, aliceErr.String())
	}
	var acceptRes struct {
		Account      string `json:"account"`
		GrantedSlice string `json:"granted_slice"`
		GrantedRole  string `json:"granted_role"`
	}
	if err := json.Unmarshal(aliceOut.Bytes(), &acceptRes); err != nil {
		t.Fatal(err)
	}
	if acceptRes.GrantedSlice != "alice/app" || acceptRes.GrantedRole != "contributor" {
		t.Fatalf("expected alice/app (contributor) granted on claim accept, got %+v", acceptRes)
	}
}

package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestMultiAccountRunnerClaimAutoDiscoveryAndExposures(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "user_alice", "alice")

	for _, org := range []string{"orgalpha", "orgbeta"} {
		if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: org}); err != nil {
			t.Fatalf("CreateOrganization(%s): %v", org, err)
		}
		homeRef := &corev1.SliceRef{Account: org, Slice: "home"}
		commitSliceFile(t, alice, h, mem, homeRef, "/"+org+"/.gitslice/config.yaml", `version: 1
automations:
  ci-job:
    on: [manual]
    action:
      bash:
        runs_on: [ci]
        checkout: none
        run: "echo ok"
`)
	}

	// Register one runner under orgalpha with server-managed label "ci".
	daemon, err := mem.Agents.RegisterDaemon(alice, storage.AgentDaemonInput{
		SubjectID: optionalSubject(alice), Account: "orgalpha", Name: "shared-t420", Runtime: automationDaemonRuntime, Version: "0.2.0",
	})
	if err != nil {
		t.Fatalf("RegisterDaemon: %v", err)
	}
	if _, err := h.Runner.SetRunnerLabels(alice, &corev1.SetDaemonLabelsRequest{
		DaemonId: daemon.Id, Labels: []string{"ci"},
	}); err != nil {
		t.Fatalf("SetRunnerLabels: %v", err)
	}

	// Enrolling the runner in orgbeta's account CI pool auto-exposes it to orgbeta/home
	// in a single step (no separate ExposeRunner call required).
	if _, err := h.Slice.SetAccountCIDaemon(alice, &corev1.SetAccountCIDaemonRequest{
		Account: "orgbeta", DaemonId: daemon.Id, Add: true,
	}); err != nil {
		t.Fatalf("SetAccountCIDaemon: %v", err)
	}

	// Verify ListRunners(ForAccount: "orgbeta") includes the cross-account runner.
	listedBeta, err := h.Runner.ListRunners(alice, &corev1.ListDaemonsRequest{ForAccount: "orgbeta"})
	if err != nil {
		t.Fatalf("ListRunners(orgbeta): %v", err)
	}
	foundBeta := false
	for _, d := range listedBeta.GetDaemons() {
		if d.GetId() == daemon.Id {
			foundBeta = true
		}
	}
	if !foundBeta {
		t.Fatalf("expected ListRunners(ForAccount=orgbeta) to include %s, got %+v", daemon.Id, listedBeta.GetDaemons())
	}

	// Queue one job in orgalpha and one job in orgbeta.
	runAlpha, err := h.Automation.RunAutomation(alice, &corev1.RunAutomationRequest{
		Account: "orgalpha", AutomationId: "ci-job",
	})
	if err != nil {
		t.Fatalf("RunAutomation(orgalpha): %v", err)
	}
	runBeta, err := h.Automation.RunAutomation(alice, &corev1.RunAutomationRequest{
		Account: "orgbeta", AutomationId: "ci-job",
	})
	if err != nil {
		t.Fatalf("RunAutomation(orgbeta): %v", err)
	}

	// Claim #1: explicit multi-account claim ("accounts": ["orgbeta", "orgalpha"])
	// claims orgbeta's job first using the runner's server-managed "ci" label.
	req1 := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(`{"accounts":["orgbeta","orgalpha"],"daemon_id":"`+daemon.Id+`"}`)).WithContext(alice)
	rec1 := httptest.NewRecorder()
	h.AutomationRun.ServeRunnerHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("multi-account claim status = %d body=%s, want 200", rec1.Code, rec1.Body.String())
	}
	var job1 RunnerJob
	if err := json.Unmarshal(rec1.Body.Bytes(), &job1); err != nil {
		t.Fatalf("decode job1: %v", err)
	}
	if job1.RunID != runBeta.Id || job1.Account != "orgbeta" {
		t.Fatalf("job1 = (%s, %s), want (%s, orgbeta)", job1.RunID, job1.Account, runBeta.Id)
	}

	// Claim #2: daemon_id auto-discovery (no "account" or "accounts" in body!)
	// automatically discovers orgalpha and claims orgalpha's queued job.
	req2 := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(`{"daemon_id":"`+daemon.Id+`"}`)).WithContext(alice)
	rec2 := httptest.NewRecorder()
	h.AutomationRun.ServeRunnerHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("auto-discovery claim status = %d body=%s, want 200", rec2.Code, rec2.Body.String())
	}
	var job2 RunnerJob
	if err := json.Unmarshal(rec2.Body.Bytes(), &job2); err != nil {
		t.Fatalf("decode job2: %v", err)
	}
	if job2.RunID != runAlpha.Id || job2.Account != "orgalpha" {
		t.Fatalf("job2 = (%s, %s), want (%s, orgalpha)", job2.RunID, job2.Account, runAlpha.Id)
	}

	// Queue another job in orgbeta and verify StandbyPoll sees Pending=true even
	// though the daemon's own registered account is alice/orgalpha!
	runBeta2, err := h.Automation.RunAutomation(alice, &corev1.RunAutomationRequest{
		Account: "orgbeta", AutomationId: "ci-job",
	})
	if err != nil {
		t.Fatalf("RunAutomation(orgbeta #2): %v", err)
	}
	// Register a standby daemon owned by alice (under account "alice"), expose it to orgbeta/home.
	standbyResp, err := h.Runner.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name: "standby-shared", Runtime: automationDaemonRuntime, Version: "0.2.0",
	})
	if err != nil {
		t.Fatalf("initial StandbyPoll: %v", err)
	}
	if standbyResp.GetPending() {
		t.Fatalf("unexposed standby runner should not see orgbeta pending yet")
	}
	if _, err := h.Runner.ExposeRunner(alice, &corev1.ExposeDaemonRequest{
		DaemonId: standbyResp.GetDaemonId(),
		Slice:    &corev1.SliceRef{Account: "orgbeta", Slice: "home"},
	}); err != nil {
		t.Fatalf("ExposeRunner(orgbeta/home): %v", err)
	}
	standbyResp2, err := h.Runner.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name: "standby-shared", Runtime: automationDaemonRuntime, Version: "0.2.0",
	})
	if err != nil {
		t.Fatalf("exposed StandbyPoll: %v", err)
	}
	if !standbyResp2.GetPending() {
		t.Fatalf("expected StandbyPoll to report Pending=true for queued job %s in exposed account orgbeta", runBeta2.Id)
	}
}

func TestAccountLevelExposureAllowsForeignRunnerInAccountPoolAndListRunnersForAccount(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "user_alice", "alice")
	bob := asUser(t, h, "user_bobby", "bobby")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "acmeorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	// Make acmeorg/home readable by bobby so bobby can expose his runner to acmeorg/home.
	homeRef := &corev1.SliceRef{Account: "acmeorg", Slice: "home"}
	if _, err := h.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{
		Account: "acmeorg", Username: "bobby", Role: "reader",
	}); err != nil {
		t.Fatalf("InviteAccountMember: %v", err)
	}
	if _, err := h.Auth.RespondToInvitation(bob, &corev1.RespondToInvitationRequest{
		Account: "acmeorg", Accept: true,
	}); err != nil {
		t.Fatalf("RespondToInvitation: %v", err)
	}

	bobDaemon, err := mem.Agents.RegisterDaemon(bob, storage.AgentDaemonInput{
		SubjectID: optionalSubject(bob), Account: "bobby", Name: "bob-box", Runtime: automationDaemonRuntime, Version: "0.2.0",
	})
	if err != nil {
		t.Fatalf("RegisterDaemon(bob): %v", err)
	}

	// Bob exposes bob-box to acmeorg/home (account-level exposure).
	if _, err := h.Runner.ExposeRunner(bob, &corev1.ExposeDaemonRequest{
		DaemonId: bobDaemon.Id, Slice: homeRef,
	}); err != nil {
		t.Fatalf("ExposeRunner(acmeorg/home): %v", err)
	}

	// Plain ListRunners still hides bob-box from alice (preserves existing privacy invariant).
	plain, err := h.Runner.ListRunners(alice, &corev1.ListDaemonsRequest{})
	if err != nil {
		t.Fatalf("ListRunners plain: %v", err)
	}
	for _, d := range plain.GetDaemons() {
		if d.GetId() == bobDaemon.Id {
			t.Fatalf("plain ListRunners should not include foreign exposed daemon %s", bobDaemon.Id)
		}
	}

	// ListRunners with ForAccount="acmeorg" surfaces bob-box for org admin alice!
	forAcct, err := h.Runner.ListRunners(alice, &corev1.ListDaemonsRequest{ForAccount: "acmeorg"})
	if err != nil {
		t.Fatalf("ListRunners(ForAccount=acmeorg): %v", err)
	}
	var seen *corev1.AgentDaemon
	for _, d := range forAcct.GetDaemons() {
		if d.GetId() == bobDaemon.Id {
			seen = d
		}
	}
	if seen == nil {
		t.Fatalf("expected ListRunners(ForAccount=acmeorg) to include exposed runner %s", bobDaemon.Id)
	}
	if seen.GetManageable() {
		t.Fatalf("expected foreign exposed runner Manageable=false, got true")
	}

	// Alice can now enroll bob's exposed runner in acmeorg's account CI pool.
	if _, err := h.Slice.SetAccountCIDaemon(alice, &corev1.SetAccountCIDaemonRequest{
		Account: "acmeorg", DaemonId: bobDaemon.Id, Add: true,
	}); err != nil {
		t.Fatalf("SetAccountCIDaemon(foreign exposed): %v", err)
	}
}

func TestQueuedAutomationRunDiagnostics(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "user_alice", "alice")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "diagorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	homeRef := &corev1.SliceRef{Account: "diagorg", Slice: "home"}
	commitSliceFile(t, alice, h, mem, homeRef, "/diagorg/.gitslice/config.yaml", `version: 1
automations:
  gpu-job:
    on: [manual]
    action:
      bash:
        runs_on: [gpu]
        checkout: none
        run: "echo gpu"
`)

	run, err := h.Automation.RunAutomation(alice, &corev1.RunAutomationRequest{
		Account: "diagorg", AutomationId: "gpu-job",
	})
	if err != nil {
		t.Fatalf("RunAutomation: %v", err)
	}

	// Case 1: No runners anywhere -> actionable start hint.
	got1, err := h.Automation.GetAutomationRun(alice, &corev1.GetAutomationRunRequest{RunId: run.Id})
	if err != nil {
		t.Fatalf("GetAutomationRun #1: %v", err)
	}
	if !strings.Contains(got1.GetQueueReason(), "no online runner listening for account diagorg with runs_on [gpu]") {
		t.Fatalf("queue_reason #1 = %q", got1.GetQueueReason())
	}

	// Case 2: Caller has an online runner on ANOTHER account -> mentions it and suggests set-runner / expose.
	otherDaemon, err := mem.Agents.RegisterDaemon(alice, storage.AgentDaemonInput{
		SubjectID: optionalSubject(alice), Account: "alice", Name: "my-t420", Runtime: automationDaemonRuntime, Version: "0.2.0",
	})
	if err != nil {
		t.Fatalf("RegisterDaemon(other): %v", err)
	}
	got2, err := h.Automation.GetAutomationRun(alice, &corev1.GetAutomationRunRequest{RunId: run.Id})
	if err != nil {
		t.Fatalf("GetAutomationRun #2: %v", err)
	}
	if !strings.Contains(got2.GetQueueReason(), "my-t420 (alice)") || !strings.Contains(got2.GetQueueReason(), "gs account set-runner diagorg") {
		t.Fatalf("queue_reason #2 = %q", got2.GetQueueReason())
	}

	// Case 3: Online runner on diagorg without matching "gpu" label.
	orgDaemon, err := mem.Agents.RegisterDaemon(alice, storage.AgentDaemonInput{
		SubjectID: optionalSubject(alice), Account: "diagorg", Name: "cpu-box", Runtime: automationDaemonRuntime, Version: "0.2.0",
	})
	if err != nil {
		t.Fatalf("RegisterDaemon(diagorg): %v", err)
	}
	got3, err := h.Automation.GetAutomationRun(alice, &corev1.GetAutomationRunRequest{RunId: run.Id})
	if err != nil {
		t.Fatalf("GetAutomationRun #3: %v", err)
	}
	if !strings.Contains(got3.GetQueueReason(), "online without matching label: cpu-box") {
		t.Fatalf("queue_reason #3 = %q", got3.GetQueueReason())
	}

	// Case 4: Matching runner exists on diagorg and is offline.
	if _, err := h.Runner.SetRunnerLabels(alice, &corev1.SetDaemonLabelsRequest{
		DaemonId: orgDaemon.Id, Labels: []string{"gpu"},
	}); err != nil {
		t.Fatalf("SetRunnerLabels: %v", err)
	}
	if err := mem.Agents.SetDaemonStatus(alice, orgDaemon.Id, "offline"); err != nil {
		t.Fatalf("SetDaemonStatus(offline): %v", err)
	}
	got4, err := h.Automation.GetAutomationRun(alice, &corev1.GetAutomationRunRequest{RunId: run.Id})
	if err != nil {
		t.Fatalf("GetAutomationRun #4: %v", err)
	}
	if !strings.Contains(got4.GetQueueReason(), "matching runner(s) offline: cpu-box") {
		t.Fatalf("queue_reason #4 = %q", got4.GetQueueReason())
	}

	// Case 5: Matching runner is online -> waiting for available runner (and ListAutomationRuns includes it too).
	if err := mem.Agents.SetDaemonStatus(alice, orgDaemon.Id, "online"); err != nil {
		t.Fatalf("SetDaemonStatus(online): %v", err)
	}
	listResp, err := h.Automation.ListAutomationRuns(alice, &corev1.ListAutomationRunsRequest{Account: "diagorg"})
	if err != nil || len(listResp.GetRuns()) != 1 {
		t.Fatalf("ListAutomationRuns = %+v, %v", listResp, err)
	}
	if !strings.Contains(listResp.GetRuns()[0].GetQueueReason(), "waiting for an available matching runner (cpu-box online)") {
		t.Fatalf("queue_reason #5 = %q", listResp.GetRuns()[0].GetQueueReason())
	}
	_ = otherDaemon
}

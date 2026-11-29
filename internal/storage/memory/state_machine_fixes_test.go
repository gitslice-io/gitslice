package memory

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestStateMachineAgentRegistrationResumeSecurity(t *testing.T) {
	ctx := context.Background()
	stores := New()

	// 1. Claiming an agent permanently invalidates its registration token.
	regToken := strings.Repeat("a", storage.MinRegistrationTokenLength)
	in := storage.RegisterAgentInput{
		Username:          "claim-guard-bot",
		OwnerEmail:        "owner@example.com",
		RegistrationToken: regToken,
	}
	reg, err := stores.Auth.RegisterAgent(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	humanID, err := stores.Auth.EnsureExternalSubject(ctx, storage.ProviderService, "svc-owner", "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := stores.Auth.SetVerifiedEmails(ctx, humanID, storage.ProviderService, []string{"owner@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := stores.Auth.AcceptClaim(ctx, humanID, reg.SubjectID); err != nil {
		t.Fatalf("AcceptClaim: %v", err)
	}
	// Retrying RegisterAgent with the same token after claim must NOT resume or mint a key.
	if _, err := stores.Auth.RegisterAgent(ctx, in); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("RegisterAgent after claim err = %v, want ErrConflict", err)
	}

	// 2. Revoking a previously used key blocks registration token resume.
	regToken2 := strings.Repeat("b", storage.MinRegistrationTokenLength)
	in2 := storage.RegisterAgentInput{
		Username:          "revoke-guard-bot",
		OwnerEmail:        "owner@example.com",
		RegistrationToken: regToken2,
	}
	reg2, err := stores.Auth.RegisterAgent(ctx, in2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stores.Auth.SubjectForToken(ctx, reg2.APIKey); err != nil {
		t.Fatalf("SubjectForToken: %v", err)
	}
	_, _, keys, err := stores.Auth.ListAPIKeys(ctx, reg2.SubjectID, "")
	if err != nil || len(keys) == 0 {
		t.Fatalf("ListAPIKeys = %v, %v", keys, err)
	}
	if _, err := stores.Auth.RevokeAPIKey(ctx, reg2.SubjectID, "", keys[0].ID); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}
	if _, err := stores.Auth.RegisterAgent(ctx, in2); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("RegisterAgent after used key revocation err = %v, want ErrConflict", err)
	}
}

func TestStateMachineOrgInvitationsAndCliLogin(t *testing.T) {
	ctx := context.Background()
	stores := New()

	aliceID, err := stores.Auth.EnsureExternalSubject(ctx, storage.ProviderService, "svc-alice", "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	bobID, err := stores.Auth.EnsureExternalSubject(ctx, storage.ProviderService, "svc-bob", "bob@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := stores.Auth.CreateOrganization(ctx, "acme", []string{aliceID}, aliceID); err != nil {
		t.Fatal(err)
	}
	// Invite bob as reader, then promote bob directly via SetAccountMemberRole.
	// Pending invitation must be cleared so bob cannot later accept it and drop the sole owner.
	if _, err := stores.Auth.UpsertAccountInvitation(ctx, "acme", bobID, "reader", aliceID); err != nil {
		t.Fatal(err)
	}
	if err := stores.Auth.SetAccountMemberRole(ctx, "acme", bobID, "owner"); err != nil {
		t.Fatal(err)
	}
	if err := stores.Auth.RemoveAccountMember(ctx, "acme", aliceID); err != nil {
		t.Fatal(err)
	}
	if _, err := stores.Auth.AcceptAccountInvitation(ctx, "acme", bobID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("AcceptAccountInvitation after SetAccountMemberRole err = %v, want ErrNotFound", err)
	}

	// CompleteCliLogin called twice on an approved session must not delete it.
	code, _, err := stores.Auth.StartCliLogin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stores.Auth.CompleteCliLogin(ctx, code, aliceID); err != nil {
		t.Fatalf("first CompleteCliLogin: %v", err)
	}
	if err := stores.Auth.CompleteCliLogin(ctx, code, aliceID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("second CompleteCliLogin err = %v, want ErrNotFound", err)
	}
	status, tok, _, err := stores.Auth.PollCliLogin(ctx, code)
	if err != nil || status != "approved" || tok == "" {
		t.Fatalf("PollCliLogin after duplicate CompleteCliLogin = (%q, %q, %v), want approved with token", status, tok, err)
	}
}

func TestStateMachineCheckRunAndAutomationTransitions(t *testing.T) {
	ctx := context.Background()
	stores := New()

	ref, err := stores.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	stores.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "home"}, []string{"/acme"}, "private")
	cs, err := stores.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "home"},
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "check test",
	})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := stores.Changesets.AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
		BaseCommitId: ref.CommitId,
		Author:       "user_alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	run1, err := stores.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
		CheckName:   "unit",
		DaemonID:    "dmn_1",
		Status:      "queued",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stores.Checks.UpdateCheckRunStatus(ctx, run1.Id, "running", 0, ""); err != nil {
		t.Fatal(err)
	}
	// Backward transition running -> queued must be rejected.
	if _, err := stores.Checks.UpdateCheckRunStatus(ctx, run1.Id, "queued", 0, ""); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("running -> queued err = %v, want ErrConflict", err)
	}
	// Live claim on inst_a cannot be hijacked by inst_b via RenewCheckRunClaim.
	if err := stores.Checks.RenewCheckRunClaim(ctx, run1.Id, "inst_a", time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := stores.Checks.RenewCheckRunClaim(ctx, run1.Id, "inst_b", time.Minute); err != nil {
		t.Fatal(err)
	}
	claimedA, err := stores.Checks.ListClaimedCheckRuns(ctx, "inst_a")
	if err != nil || len(claimedA) != 1 || claimedA[0].Id != run1.Id {
		t.Fatalf("inst_a lost claim to inst_b: %+v, %v", claimedA, err)
	}

	// Superseded run with expired lease must NOT be returned by TakeLapsedCheckRuns.
	stores.Checks.b.mu.Lock()
	stores.Checks.b.checkRunClaims[run1.Id] = memoryCheckRunClaim{instance: "inst_a", expires: time.Now().Add(-time.Minute)}
	stores.Checks.b.mu.Unlock()
	run2, err := stores.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
		CheckName:   "unit",
		DaemonID:    "dmn_1",
		Status:      "queued",
	})
	if err != nil {
		t.Fatal(err)
	}
	lapsed, err := stores.Checks.TakeLapsedCheckRuns(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(lapsed) != 0 {
		t.Fatalf("TakeLapsedCheckRuns returned superseded run: %+v", lapsed)
	}
	// Active running run with lapsed lease keeps a recovery hold instead of losing its claim completely.
	if _, err := stores.Checks.UpdateCheckRunStatus(ctx, run2.Id, "running", 0, ""); err != nil {
		t.Fatal(err)
	}
	stores.Checks.b.mu.Lock()
	stores.Checks.b.checkRunClaims[run2.Id] = memoryCheckRunClaim{instance: "inst_b", expires: time.Now().Add(-time.Minute)}
	stores.Checks.b.mu.Unlock()
	lapsed, err = stores.Checks.TakeLapsedCheckRuns(ctx, 10)
	if err != nil || len(lapsed) != 1 || lapsed[0].Id != run2.Id {
		t.Fatalf("TakeLapsedCheckRuns = %+v, %v, want [%s]", lapsed, err, run2.Id)
	}
	stores.Checks.b.mu.Lock()
	hold, hasHold := stores.Checks.b.checkRunClaims[run2.Id]
	stores.Checks.b.mu.Unlock()
	if !hasHold || !hold.expires.After(time.Now()) {
		t.Fatalf("expected recovery hold lease on lapsed running check, got %+v (exists=%v)", hold, hasHold)
	}

	// AutomationRun waiting -> running with LeaseUntil is not immediately expired.
	created, err := stores.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		Folder:       "/acme",
		AutomationID: "auto_1",
		EventID:      "ev_1",
		Status:       storage.AutomationRunQueued,
		Deadline:     time.Now().Add(-time.Hour), // stale timestamp must be cleared on create
	}})
	if err != nil || len(created) != 1 {
		t.Fatalf("CreateAutomationRuns = %+v, %v", created, err)
	}
	if !created[0].Deadline.IsZero() {
		t.Fatalf("CreateAutomationRuns preserved stale Deadline: %v", created[0].Deadline)
	}
	if _, err := stores.Automations.UpdateAutomationRun(ctx, created[0].ID, []string{storage.AutomationRunQueued}, storage.AutomationRunUpdate{
		Status:   storage.AutomationRunWaiting,
		Deadline: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := stores.Automations.UpdateAutomationRun(ctx, created[0].ID, []string{storage.AutomationRunWaiting}, storage.AutomationRunUpdate{
		Status:     storage.AutomationRunRunning,
		LeaseUntil: time.Now().Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	expired, err := stores.Automations.ExpiredAutomationRuns(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(expired) != 0 {
		t.Fatalf("running automation with atomic LeaseUntil was marked expired: %+v", expired)
	}
}

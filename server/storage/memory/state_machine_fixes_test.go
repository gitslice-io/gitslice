package memory

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/server/storage"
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

func TestStateMachineWorkflowV2RunTransitions(t *testing.T) {
	ctx := context.Background()
	stores := New()

	if err := stores.Workflows.PutRevision(ctx, storage.WorkflowRevisionRecord{
		RevisionDigest: "sha256:sm_rev1", AccountID: "acme", WorkflowID: "ci/unit",
		CompiledSpecJSON: `{"id":"ci/unit"}`, AuthorityDigest: "sha256:sm_auth1",
	}); err != nil {
		t.Fatal(err)
	}
	evID, _, err := stores.Workflows.IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
		ID: "ev_sm_1", AccountID: "acme", Kind: "changeset.created",
	}, "ci/unit", "event", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := stores.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID: "inv_sm_1", AccountID: "acme", WorkflowID: "ci/unit", EventID: evID,
		RevisionDigest: "sha256:sm_rev1", MaxAttempts: 3,
	}); err != nil {
		t.Fatal(err)
	}
	if err := stores.Workflows.CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID: "run_sm_1", AccountID: "acme", WorkflowID: "ci/unit", InvocationID: "inv_sm_1",
		ExecutionTarget: "hosted", TrustClass: "hosted",
	}); err != nil {
		t.Fatal(err)
	}
	// Mutually exclusive: runner cannot claim a hosted run.
	if _, _, err := stores.Workflows.ClaimRunnerRun(ctx, "run_sm_1", "r1", "s1", "l1", 0, time.Second, time.Minute); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("ClaimRunnerRun on hosted run err = %v, want ErrConflict", err)
	}
	if _, _, err := stores.Workflows.StartHostedRun(ctx, "run_sm_1", "lease_h1", 0, time.Minute); err != nil {
		t.Fatalf("StartHostedRun: %v", err)
	}
	// Releasing lease for callback must block VerifyActiveRunAccess until StartCallback reacquires epoch 2.
	if err := stores.Workflows.ReleaseLeaseForCallback(ctx, "run_sm_1", 1, time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := stores.Workflows.VerifyActiveRunAccess(ctx, "run_sm_1", 1); !errors.Is(err, storage.ErrStaleEpoch) {
		t.Fatalf("VerifyActiveRunAccess while waiting callback err = %v, want ErrStaleEpoch", err)
	}
	cbRun, _, err := stores.Workflows.StartCallback(ctx, "run_sm_1", "lease_h2", 0, time.Minute)
	if err != nil || cbRun.ExecutionEpoch != 2 {
		t.Fatalf("StartCallback = (%+v, %v), want epoch 2", cbRun, err)
	}
	if err := stores.Workflows.VerifyActiveRunAccess(ctx, "run_sm_1", 2); err != nil {
		t.Fatalf("VerifyActiveRunAccess epoch 2: %v", err)
	}
}

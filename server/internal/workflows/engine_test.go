package workflows

import (
	"errors"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/server/storage"
)

func TestCapabilityTokenCeilingsAndVerification(t *testing.T) {
	secret := []byte("super-secret-signing-key")
	now := time.Now().UTC()

	// Preview run MUST have OpReportCheck, OpWriteCache, OpStageCodeIntel, OpRegenWriteback stripped centrally (H17).
	prevTok, err := MintRunToken(secret, RunTokenClaims{
		RunID:          "run_prev",
		InvocationID:   "inv_1",
		Attempt:        1,
		ExecutionEpoch: 1,
		AccountID:      "acme",
		AllowedOps:     []CapabilityOp{OpAppendLog, OpReportCheck, OpWriteCache, OpStageCodeIntel, OpRegenWriteback, OpFinishRun},
		AllowedChecks:  []string{"backend/test"},
		IsPreview:      true,
		TrustLevel:     "trusted",
		ExpiresAtUnix:  now.Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatalf("MintRunToken preview: %v", err)
	}
	if _, err := VerifyRunToken(secret, prevTok, now, OpAppendLog, ""); err != nil {
		t.Fatalf("preview OpAppendLog should succeed: %v", err)
	}
	for _, forbidden := range []CapabilityOp{OpReportCheck, OpWriteCache, OpStageCodeIntel, OpRegenWriteback} {
		if _, err := VerifyRunToken(secret, prevTok, now, forbidden, ""); !errors.Is(err, ErrCapabilityDeny) {
			t.Fatalf("preview token MUST deny %s, got %v", forbidden, err)
		}
	}

	// Trusted run with AllowedChecks = ["backend/test"] cannot report "backend/security" (C2).
	trTok, err := MintRunToken(secret, RunTokenClaims{
		RunID:          "run_tr",
		InvocationID:   "inv_2",
		Attempt:        1,
		ExecutionEpoch: 2,
		AccountID:      "acme",
		AllowedOps:     []CapabilityOp{OpReportCheck, OpFinishRun},
		AllowedChecks:  []string{"backend/test"},
		TrustLevel:     "trusted",
		ExpiresAtUnix:  now.Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatalf("MintRunToken trusted: %v", err)
	}
	if _, err := VerifyRunToken(secret, trTok, now, OpReportCheck, "backend/test"); err != nil {
		t.Fatalf("authorized check should succeed: %v", err)
	}
	if _, err := VerifyRunToken(secret, trTok, now, OpReportCheck, "backend/security"); !errors.Is(err, ErrCheckNotAllowed) {
		t.Fatalf("unrelated check MUST fail ErrCheckNotAllowed, got %v", err)
	}

	// Single-use callback token hash verification (H19).
	rawCB, hashCB := MintCallbackTokenHash(secret, "run_tr", 2, "nonce-1")
	if !VerifyCallbackTokenHash(rawCB, hashCB) {
		t.Fatalf("expected valid callback token hash match")
	}
	if VerifyCallbackTokenHash(rawCB+"x", hashCB) {
		t.Fatalf("expected tampered callback token rejection")
	}
}

func TestAlarmCoordinatorClosesAllPreCommitAndResolveRaces(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	coord := NewAlarmCoordinator(func() time.Time { return now })

	// Completely idle -> disarmed (zero periodic DB queries).
	if coord.IsArmed() {
		t.Fatalf("fresh coordinator must be disarmed")
	}

	// Interleaving 1 (Codex Pass 6):
	// Writer pre-arms alarm (pending_seq=1, hold=20s), THEN tick fires BEFORE writer commits!
	// Unexpired pending hold MUST prevent disarm.
	wake1 := now.Add(90 * time.Second)
	seq1, _ := coord.PreArm(wake1, 20*time.Second)
	obsGen1, req1 := coord.SnapshotForTick()
	if len(req1.ExpiredSeqs) != 0 {
		t.Fatalf("seq1 must not be expired at t=0: %+v", req1)
	}
	// Tick sees NULL committed deadline in DB and tries to disarm:
	coord.ReconcileAfterTick(obsGen1, TickResponse{NextWakeAt: nil, FencedSeqs: nil})
	if !coord.IsArmed() {
		t.Fatalf("CRITICAL: unexpired pending_hold MUST prevent tick from disarming!")
	}

	// Interleaving 2 (Codex Pass 7):
	// Tick snapshots gen, reads empty DB, THEN writer commits & calls Resolve(committed=true)
	// BEFORE tick reconciles -> Resolve bumped alarmGen so stale tick CANNOT overwrite armedWakeAt!
	obsGen2, _ := coord.SnapshotForTick()
	coord.Resolve(seq1, true, wake1)
	// Stale tick returns NextWakeAt=nil with old obsGen2:
	coord.ReconcileAfterTick(obsGen2, TickResponse{NextWakeAt: nil})
	if !coord.IsArmed() || !coord.NextAlarmTime().Equal(wake1) {
		t.Fatalf("CRITICAL: committed Resolve must bump alarmGen so stale tick cannot clear wake1; got %v", coord.NextAlarmTime())
	}

	// Once wake1 is processed and DB returns nil with no concurrent writers -> disarms cleanly!
	obsGen3, _ := coord.SnapshotForTick()
	coord.ReconcileAfterTick(obsGen3, TickResponse{NextWakeAt: nil})
	if coord.IsArmed() {
		t.Fatalf("coordinator should disarm to zero idle DB queries once all deadlines & holds clear")
	}

	// Interleaving 3 (Writer stalls past hold_until=20s):
	seq2, _ := coord.PreArm(now.Add(60*time.Second), 20*time.Second)
	now = now.Add(25 * time.Second)
	obsGen4, req4 := coord.SnapshotForTick()
	if len(req4.ExpiredSeqs) != 1 || req4.ExpiredSeqs[0] != seq2 {
		t.Fatalf("expected seq2=%d in expiredSeqs after 25s, got %+v", seq2, req4)
	}
	// Server fences seq2 as aborted and responds FencedSeqs=[seq2], NextWakeAt=nil -> DO drops hold & disarms!
	coord.ReconcileAfterTick(obsGen4, TickResponse{NextWakeAt: nil, FencedSeqs: []int64{seq2}})
	if coord.IsArmed() {
		t.Fatalf("coordinator should disarm after server confirms fencing expired hold")
	}
}

func TestRouterPlacementWebhookDedupAndCompletionTrust(t *testing.T) {
	// C4: hosted unavailable fails explicitly, NEVER falls back to self-hosted.
	if _, _, err := ResolveExecutionTarget(workflowspec.ExecutorBash, &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassHosted}, false); !errors.Is(err, ErrHostedUnavailable) {
		t.Fatalf("expected ErrHostedUnavailable, got %v", err)
	}
	tgt, tc, err := ResolveExecutionTarget(workflowspec.ExecutorBash, &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassPool}, false)
	if err != nil || tgt != "runner" || tc != workflowspec.TrustClassPool {
		t.Fatalf("pool target failed: tgt=%q tc=%q err=%v", tgt, tc, err)
	}

	// Webhook dedup: time-bucket-free across arbitrary timestamp boundaries.
	k1, err := DeriveWebhookDedupeKey("", map[string]string{"X-GitHub-Delivery": "del-42"}, []byte(`{"a":1}`), true)
	k2, err2 := DeriveWebhookDedupeKey("", map[string]string{"x-github-delivery": "del-42"}, []byte(`{"a":1}`), true)
	if err != nil || err2 != nil || k1 != k2 {
		t.Fatalf("header dedupe mismatch: %q vs %q (%v, %v)", k1, k2, err, err2)
	}
	if _, err := DeriveWebhookDedupeKey("", nil, []byte(`{"a":1}`), true); !errors.Is(err, ErrMissingDeliveryID) {
		t.Fatalf("expected ErrMissingDeliveryID when required header absent, got %v", err)
	}
	b1, err := DeriveWebhookDedupeKey("", nil, []byte(`{"same":true}`), false)
	b2, err2 := DeriveWebhookDedupeKey("", nil, []byte(`{"same":true}`), false)
	if err != nil || err2 != nil || b1 != b2 {
		t.Fatalf("body dedupe must be time-independent: %q vs %q", b1, b2)
	}

	// H7 & H17: untrusted completion event cannot trigger privileged downstream workflow.
	privWF := workflowspec.CompiledWorkflow{Secrets: []string{"DEPLOY_KEY"}}
	if err := CheckCompletionDispatchGate(0, 0, false, false, MinTrustLevel("trusted", "untrusted"), privWF); !errors.Is(err, ErrUntrustedEscalationDeny) {
		t.Fatalf("untrusted completion must not trigger privileged workflow: %v", err)
	}
	// Preview or local attestation can never emit completion events.
	if err := CheckCompletionDispatchGate(0, 0, true, false, "trusted", workflowspec.CompiledWorkflow{}); !errors.Is(err, ErrUntrustedEscalationDeny) {
		t.Fatalf("preview must not emit completion events: %v", err)
	}
	if err := CheckCompletionDispatchGate(0, 0, false, true, "trusted", workflowspec.CompiledWorkflow{}); !errors.Is(err, ErrUntrustedEscalationDeny) {
		t.Fatalf("local attestation must not emit completion events: %v", err)
	}
	// Isolated concurrency namespaces (H14).
	if ConcurrencyNamespace("untrusted", false, "cs_1") == ConcurrencyNamespace("trusted", false, "cs_1") {
		t.Fatalf("untrusted and trusted concurrency namespaces must be isolated")
	}
}

func TestLocalAttestationCarryoverAndRegenerationGuards(t *testing.T) {
	baseIn := LocalAttestationInput{
		AuthorHasSecretAccess:  true,
		TouchedPaths:           []string{"src/app.go"},
		PatchsetResultTreeID:   "tree_1",
		ClaimedResultTreeID:    "tree_1",
		Runtime:                "container",
		ClaimedDockerfileHash:  "sha256:df1",
		HeadDockerfileHash:     "sha256:df1",
		ClaimedContainerDigest: "sha256:ctr1",
		HeadContainerDigest:    "sha256:ctr1",
		TargetWorkflow: workflowspec.CompiledWorkflow{
			ExecutorKind: workflowspec.ExecutorBash,
			RunsOn:       &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassPool},
		},
		TargetCheck: workflowspec.CompiledCheck{Key: "src/test", LocalCI: workflowspec.LocalCIReview},
	}
	if err := ValidateLocalAttestation(baseIn); err != nil {
		t.Fatalf("valid local attestation failed: %v", err)
	}
	// Matching Dockerfile hash but wrong tree MUST be rejected (C8).
	wrongTree := baseIn
	wrongTree.ClaimedResultTreeID = "tree_other"
	if err := ValidateLocalAttestation(wrongTree); !errors.Is(err, ErrLocalAttestationRejected) {
		t.Fatalf("wrong tree must reject local attestation, got %v", err)
	}
	// Sensitive CI edit MUST be rejected.
	sensEdit := baseIn
	sensEdit.TouchedPaths = []string{"src/.gitslice/config.yaml"}
	if err := ValidateLocalAttestation(sensEdit); !errors.Is(err, ErrLocalAttestationRejected) {
		t.Fatalf("sensitive edit must reject local attestation, got %v", err)
	}
	// local_ci: review requires independent reviewer (not author or agent controller).
	if err := VerifyLocalCISubmitEligibility(workflowspec.LocalCIReview, "agent_1", "human_owner", []string{"human_owner"}); !errors.Is(err, ErrIndependentReviewNeeded) {
		t.Fatalf("agent controller cannot self-approve local_ci: review, got %v", err)
	}
	if err := VerifyLocalCISubmitEligibility(workflowspec.LocalCIReview, "agent_1", "human_owner", []string{"reviewer_bob"}); err != nil {
		t.Fatalf("independent reviewer should satisfy local_ci: review: %v", err)
	}

	// Carryover excludes overrides and checks dependency_paths on mechanical rebase (C6).
	fpIn := workflowspec.EvidenceFingerprintInput{
		ResultTreeID:           "tree_1",
		ProducerRevisionDigest: "sha256:rev1",
		ContainerSpecDigest:    "sha256:ctr1",
		RunnerTrustClass:       workflowspec.TrustClassPool,
	}
	fp, _ := workflowspec.ComputeEvidenceFingerprint(fpIn)
	priorOverride := storage.CheckEvidenceRecord{
		EvidenceKind: "administrative_override", ReportedStatus: "passed", EvidenceFingerprint: fp,
	}
	chkRebase := workflowspec.CompiledCheck{BaseSensitive: false, ReuseOnRebase: true, DependencyPaths: []string{"go.mod", "pkg/**"}}
	if _, ok := CanCarryOverEvidence(priorOverride, chkRebase, fpIn, false, nil); ok {
		t.Fatalf("administrative_override must never carry over")
	}
	priorRunner := storage.CheckEvidenceRecord{
		EvidenceKind: "runner_execution", ReportedStatus: "passed", EvidenceFingerprint: fp,
	}
	if _, ok := CanCarryOverEvidence(priorRunner, chkRebase, fpIn, true, []string{"go.mod"}); ok {
		t.Fatalf("rebase touching dependency_paths must invalidate carryover")
	}
	if _, ok := CanCarryOverEvidence(priorRunner, chkRebase, fpIn, true, []string{"docs/readme.md"}); !ok {
		t.Fatalf("path-disjoint rebase outside dependency_paths should allow carryover")
	}

	// H15: Regeneration rejects unauthorized paths, symlinks, and missing OpRegenWriteback.
	claims := RunTokenClaims{AllowedOps: []CapabilityOp{OpRegenWriteback}}
	if err := ValidateRegenerationWriteback(claims, []string{"/acme/go.sum"}, "base1", "base1", 1, 1, 1, []CapturedFile{
		{Path: "/acme/evil.sh", Content: []byte("rm -rf /")},
	}); !errors.Is(err, ErrRegenWritebackRejected) {
		t.Fatalf("unauthorized regen file must be rejected, got %v", err)
	}
	if err := ValidateRegenerationWriteback(claims, []string{"/acme/go.sum"}, "base1", "base1", 1, 1, 1, []CapturedFile{
		{Path: "/acme/go.sum", IsSymlink: true},
	}); !errors.Is(err, ErrRegenWritebackRejected) {
		t.Fatalf("symlink regen file must be rejected, got %v", err)
	}
	if err := ValidateRegenerationWriteback(RunTokenClaims{}, []string{"/acme/go.sum"}, "base1", "base1", 1, 1, 1, []CapturedFile{
		{Path: "/acme/go.sum", Content: []byte("ok")},
	}); !errors.Is(err, ErrRegenWritebackRejected) {
		t.Fatalf("missing OpRegenWriteback capability must reject writeback, got %v", err)
	}
}

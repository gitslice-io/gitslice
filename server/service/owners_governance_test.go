package service

import (
	"context"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
)

func TestOwnersRequireHumanReviewForAgents(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")
	bobby := asUser(t, h, "user_bobby", "bobby")
	carol := asUser(t, h, "user_carol", "carol")
	aliceID, _ := authctx.SubjectID(alice)
	bobbyID, _ := authctx.SubjectID(bobby)

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "govorg"}); err != nil {
		t.Fatal(err)
	}
	for _, u := range []struct {
		name string
		ctx  context.Context
	}{
		{"bobby", bobby},
		{"carol", carol},
	} {
		if _, err := h.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{Account: "govorg", Username: u.name, Role: "writer"}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.Auth.RespondToInvitation(u.ctx, &corev1.RespondToInvitationRequest{Account: "govorg", Accept: true}); err != nil {
			t.Fatal(err)
		}
	}

	aliceBot, err := h.Auth.CreateDelegatedAgent(alice, &corev1.CreateDelegatedAgentRequest{Username: "alice-govbot"})
	if err != nil {
		t.Fatal(err)
	}
	bobbyBot, err := h.Auth.CreateDelegatedAgent(bobby, &corev1.CreateDelegatedAgentRequest{Username: "bobby-govbot"})
	if err != nil {
		t.Fatal(err)
	}

	homeRef := &corev1.SliceRef{Account: "govorg", Slice: "home"}
	for _, bot := range []string{"alice-govbot", "bobby-govbot"} {
		if _, err := h.Slice.SetSliceMember(alice, &corev1.SetSliceMemberRequest{Slice: homeRef, Username: bot, Role: "writer"}); err != nil {
			t.Fatal(err)
		}
	}
	aliceBotCtx := authctx.WithPrincipal(context.Background(), authctx.Principal{
		SubjectID: aliceBot.AgentSubjectId, SubjectKind: "agent", ControllerSubjectID: aliceID,
	})
	bobbyBotCtx := authctx.WithPrincipal(context.Background(), authctx.Principal{
		SubjectID: bobbyBot.AgentSubjectId, SubjectKind: "agent", ControllerSubjectID: bobbyID,
	})

	// 1. File-level require_human_review_for_agents: true (without any explicit owners rules).
	headCommit := commitSliceFile(t, alice, h, mem, homeRef, "/govorg/.gitslice/config.yaml", `version: 1
owners:
  require_human_review_for_agents: true
`)

	// Human-authored changeset is completely unaffected.
	csHuman, psHuman := proposeEdits(t, carol, h, homeRef, headCommit, "human edit",
		upsertEdit(t, carol, h, homeRef, "/govorg/app/main.go", "package app\n"),
	)
	gotHuman, err := h.Changeset.GetChangeset(carol, &corev1.GetChangesetRequest{ChangesetId: csHuman.Id})
	if err != nil {
		t.Fatal(err)
	}
	if !gotHuman.GetApprovalStatus().GetSatisfied() {
		t.Fatalf("human changeset should be satisfied under require_human_review_for_agents, got %+v", gotHuman.GetApprovalStatus())
	}
	if _, err := h.Changeset.SubmitChangeset(carol, &corev1.SubmitChangesetRequest{
		ChangesetId: csHuman.Id, ExpectedCurrentPatchsetId: psHuman.Id,
	}); err != nil {
		t.Fatalf("human changeset submit failed: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(alice, 16); err != nil {
		t.Fatal(err)
	}
	ref, _ := h.Repository.GetRef(alice, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
	headCommit = ref.CommitId

	// Agent-authored changeset is blocked without human approval.
	csBot, psBot := proposeEdits(t, aliceBotCtx, h, homeRef, headCommit, "agent edit",
		upsertEdit(t, aliceBotCtx, h, homeRef, "/govorg/app/feature.go", "package app\n// agent\n"),
	)
	gotBot, err := h.Changeset.GetChangeset(alice, &corev1.GetChangesetRequest{ChangesetId: csBot.Id})
	if err != nil {
		t.Fatal(err)
	}
	if gotBot.GetApprovalStatus().GetSatisfied() {
		t.Fatalf("expected unsatisfied ApprovalStatus for agent changeset, got %+v", gotBot.GetApprovalStatus())
	}
	foundAgentReq := false
	for _, req := range gotBot.GetApprovalStatus().GetRequirements() {
		if req.GetKind() == "agent_human_review" && !req.GetSatisfied() && req.GetRequired() == 1 && req.GetCurrent() == 0 {
			foundAgentReq = true
		}
	}
	if !foundAgentReq {
		t.Fatalf("expected agent_human_review requirement in %+v", gotBot.GetApprovalStatus().GetRequirements())
	}

	_, err = h.Changeset.SubmitChangeset(aliceBotCtx, &corev1.SubmitChangesetRequest{
		ChangesetId: csBot.Id, ExpectedCurrentPatchsetId: psBot.Id,
	})
	wantCode(t, err, codes.FailedPrecondition, "agent changeset without human approval")
	if !strings.Contains(err.Error(), "require_human_review_for_agents") || !strings.Contains(err.Error(), "human approval") {
		t.Fatalf("expected actionable require_human_review_for_agents error, got: %v", err)
	}
	gotBlocked, err := h.Changeset.GetChangeset(alice, &corev1.GetChangesetRequest{ChangesetId: csBot.Id})
	if err != nil || !storage.IsRequirementBlock(gotBlocked.GetSubmitBlockedReason()) {
		t.Fatalf("expected requirement block reason, got %q (%v)", gotBlocked.GetSubmitBlockedReason(), err)
	}

	// Another agent (even under a different controller!) approving must NOT satisfy it.
	if _, err := h.Changeset.ApproveChangeset(bobbyBotCtx, &corev1.ApproveChangesetRequest{ChangesetId: csBot.Id}); err != nil {
		t.Fatal(err)
	}
	_, err = h.Changeset.SubmitChangeset(aliceBotCtx, &corev1.SubmitChangesetRequest{
		ChangesetId: csBot.Id, ExpectedCurrentPatchsetId: psBot.Id,
	})
	wantCode(t, err, codes.FailedPrecondition, "agent changeset approved only by another agent")

	// Human reviewer approving satisfies require_human_review_for_agents and clears blocked reason!
	if _, err := h.Changeset.ApproveChangeset(bobby, &corev1.ApproveChangesetRequest{ChangesetId: csBot.Id}); err != nil {
		t.Fatal(err)
	}
	gotAfterHuman, err := h.Changeset.GetChangeset(alice, &corev1.GetChangesetRequest{ChangesetId: csBot.Id})
	if err != nil {
		t.Fatal(err)
	}
	if gotAfterHuman.GetSubmitBlockedReason() != "" {
		t.Fatalf("expected SubmitBlockedReason cleared after human approval, got %q", gotAfterHuman.GetSubmitBlockedReason())
	}
	if !gotAfterHuman.GetApprovalStatus().GetSatisfied() {
		t.Fatalf("expected ApprovalStatus satisfied after human approval, got %+v", gotAfterHuman.GetApprovalStatus())
	}
	if _, err := h.Changeset.SubmitChangeset(aliceBotCtx, &corev1.SubmitChangesetRequest{
		ChangesetId: csBot.Id, ExpectedCurrentPatchsetId: psBot.Id,
	}); err != nil {
		t.Fatalf("submit after human approval failed: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(alice, 16); err != nil {
		t.Fatal(err)
	}

	// 2. Rule-level require_human_review_for_agents: true requires human approval from rule owners.
	headCommit = commitSliceFile(t, alice, h, mem, homeRef, "/govorg/billing/.gitslice/config.yaml", `version: 1
owners:
  - paths: ["**"]
    owners: ["alice", "alice-govbot"]
    require: 1
    require_human_review_for_agents: true
`)

	// Human owner alice is unaffected and submits directly.
	csBillingHuman, psBillingHuman := proposeEdits(t, alice, h, homeRef, headCommit, "alice billing",
		upsertEdit(t, alice, h, homeRef, "/govorg/billing/rate.go", "package billing\n"),
	)
	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{
		ChangesetId: csBillingHuman.Id, ExpectedCurrentPatchsetId: psBillingHuman.Id,
	}); err != nil {
		t.Fatalf("human owner billing submit failed: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(alice, 16); err != nil {
		t.Fatal(err)
	}
	ref, _ = h.Repository.GetRef(alice, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
	headCommit = ref.CommitId

	// Agent alice-govbot owns billing/** via controller match, but rule-level
	// require_human_review_for_agents blocks self-submit and non-owner humans.
	csBillingBot, psBillingBot := proposeEdits(t, aliceBotCtx, h, homeRef, headCommit, "bot billing",
		upsertEdit(t, aliceBotCtx, h, homeRef, "/govorg/billing/charge.go", "package billing\n"),
	)
	_, err = h.Changeset.SubmitChangeset(aliceBotCtx, &corev1.SubmitChangesetRequest{
		ChangesetId: csBillingBot.Id, ExpectedCurrentPatchsetId: psBillingBot.Id,
	})
	wantCode(t, err, codes.FailedPrecondition, "agent self-submitting rule with require_human_review_for_agents")
	if !strings.Contains(err.Error(), "require_human_review_for_agents") {
		t.Fatalf("expected require_human_review_for_agents in error, got: %v", err)
	}

	// Non-owner human bobby approving does NOT satisfy owner-scoped rule.
	if _, err := h.Changeset.ApproveChangeset(bobby, &corev1.ApproveChangesetRequest{ChangesetId: csBillingBot.Id}); err != nil {
		t.Fatal(err)
	}
	_, err = h.Changeset.SubmitChangeset(aliceBotCtx, &corev1.SubmitChangesetRequest{
		ChangesetId: csBillingBot.Id, ExpectedCurrentPatchsetId: psBillingBot.Id,
	})
	wantCode(t, err, codes.FailedPrecondition, "non-owner human approving rule-level require_human_review_for_agents")

	// Human owner alice approving satisfies the rule -> submit succeeds!
	if _, err := h.Changeset.ApproveChangeset(alice, &corev1.ApproveChangesetRequest{ChangesetId: csBillingBot.Id}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Changeset.SubmitChangeset(aliceBotCtx, &corev1.SubmitChangesetRequest{
		ChangesetId: csBillingBot.Id, ExpectedCurrentPatchsetId: psBillingBot.Id,
	}); err != nil {
		t.Fatalf("submit after human owner approval failed: %v", err)
	}
}

func TestOwnersProtectAgentHarness(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")
	bobby := asUser(t, h, "user_bobby", "bobby")
	aliceID, _ := authctx.SubjectID(alice)
	bobbyID, _ := authctx.SubjectID(bobby)

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "harnessorg"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{Account: "harnessorg", Username: "bobby", Role: "writer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.RespondToInvitation(bobby, &corev1.RespondToInvitationRequest{Account: "harnessorg", Accept: true}); err != nil {
		t.Fatal(err)
	}

	aliceBot, err := h.Auth.CreateDelegatedAgent(alice, &corev1.CreateDelegatedAgentRequest{Username: "alice-hbot"})
	if err != nil {
		t.Fatal(err)
	}
	webBot, err := h.Auth.CreateDelegatedAgent(bobby, &corev1.CreateDelegatedAgentRequest{Username: "web-hbot"})
	if err != nil {
		t.Fatal(err)
	}

	homeRef := &corev1.SliceRef{Account: "harnessorg", Slice: "home"}
	for _, bot := range []string{"alice-hbot", "web-hbot"} {
		if _, err := h.Slice.SetSliceMember(alice, &corev1.SetSliceMemberRequest{Slice: homeRef, Username: bot, Role: "writer"}); err != nil {
			t.Fatal(err)
		}
	}
	aliceBotCtx := authctx.WithPrincipal(context.Background(), authctx.Principal{
		SubjectID: aliceBot.AgentSubjectId, SubjectKind: "agent", ControllerSubjectID: aliceID,
	})
	webBotCtx := authctx.WithPrincipal(context.Background(), authctx.Principal{
		SubjectID: webBot.AgentSubjectId, SubjectKind: "agent", ControllerSubjectID: bobbyID,
	})

	headCommit := commitSliceFile(t, alice, h, mem, homeRef, "/harnessorg/.gitslice/config.yaml", `version: 1
owners:
  protect_agent_harness: true
  rules:
    - paths: ["web/**"]
      owners: ["bobby", "web-hbot"]
      require: 1
`)

	// 1. Agent editing a non-harness file outside owned rules is unaffected.
	csRegular, psRegular := proposeEdits(t, aliceBotCtx, h, homeRef, headCommit, "regular code",
		upsertEdit(t, aliceBotCtx, h, homeRef, "/harnessorg/src/main.go", "package main\n"),
	)
	if _, err := h.Changeset.SubmitChangeset(aliceBotCtx, &corev1.SubmitChangesetRequest{
		ChangesetId: csRegular.Id, ExpectedCurrentPatchsetId: psRegular.Id,
	}); err != nil {
		t.Fatalf("regular file edit by agent should not be blocked by protect_agent_harness: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(alice, 16); err != nil {
		t.Fatal(err)
	}
	ref, _ := h.Repository.GetRef(alice, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
	headCommit = ref.CommitId

	// 2. Agent editing root AGENTS.md / multi-harness skill directory requires human account owner/admin approval.
	csGuide, psGuide := proposeEdits(t, aliceBotCtx, h, homeRef, headCommit, "agent edits harness",
		upsertEdit(t, aliceBotCtx, h, homeRef, "/harnessorg/AGENTS.md", "# Guide\n"),
		upsertEdit(t, aliceBotCtx, h, homeRef, "/harnessorg/.agents/skills/test/SKILL.md", "# Skill\n"),
	)
	gotGuide, err := h.Changeset.GetChangeset(alice, &corev1.GetChangesetRequest{ChangesetId: csGuide.Id})
	if err != nil {
		t.Fatal(err)
	}
	if gotGuide.GetApprovalStatus().GetSatisfied() {
		t.Fatalf("expected unsatisfied ApprovalStatus for harness edit, got %+v", gotGuide.GetApprovalStatus())
	}
	foundHarnessReq := false
	for _, r := range gotGuide.GetApprovalStatus().GetRequirements() {
		if r.GetKind() == "agent_harness_human" && !r.GetSatisfied() && r.GetRequired() == 1 {
			foundHarnessReq = true
		}
	}
	if !foundHarnessReq {
		t.Fatalf("expected agent_harness_human requirement in %+v", gotGuide.GetApprovalStatus().GetRequirements())
	}

	_, err = h.Changeset.SubmitChangeset(aliceBotCtx, &corev1.SubmitChangesetRequest{
		ChangesetId: csGuide.Id, ExpectedCurrentPatchsetId: psGuide.Id,
	})
	wantCode(t, err, codes.FailedPrecondition, "agent editing AGENTS.md under protect_agent_harness")
	if !strings.Contains(err.Error(), "protect_agent_harness") {
		t.Fatalf("expected protect_agent_harness in error, got: %v", err)
	}

	// Non-admin human bobby approving does NOT satisfy account-owner fallback.
	if _, err := h.Changeset.ApproveChangeset(bobby, &corev1.ApproveChangesetRequest{ChangesetId: csGuide.Id}); err != nil {
		t.Fatal(err)
	}
	_, err = h.Changeset.SubmitChangeset(aliceBotCtx, &corev1.SubmitChangesetRequest{
		ChangesetId: csGuide.Id, ExpectedCurrentPatchsetId: psGuide.Id,
	})
	wantCode(t, err, codes.FailedPrecondition, "non-owner human approving unowned harness path")

	// Human account owner alice approving succeeds!
	if _, err := h.Changeset.ApproveChangeset(alice, &corev1.ApproveChangesetRequest{ChangesetId: csGuide.Id}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Changeset.SubmitChangeset(aliceBotCtx, &corev1.SubmitChangesetRequest{
		ChangesetId: csGuide.Id, ExpectedCurrentPatchsetId: psGuide.Id,
	}); err != nil {
		t.Fatalf("submit harness edit after human owner approval failed: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(alice, 16); err != nil {
		t.Fatal(err)
	}
	ref, _ = h.Repository.GetRef(alice, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
	headCommit = ref.CommitId

	// 3. Explicit path rule web/** (owners: bobby, web-hbot, require: 1, require_human: 0):
	//    - web-hbot can self-submit web/index.tsx (non-harness).
	//    - web-hbot CANNOT self-submit web/CLAUDE.md or web/.opencode/skills/foo/SKILL.md -> needs human owner bobby!
	csWebCode, psWebCode := proposeEdits(t, webBotCtx, h, homeRef, headCommit, "web code",
		upsertEdit(t, webBotCtx, h, homeRef, "/harnessorg/web/index.tsx", "export const x = 1;\n"),
	)
	if _, err := h.Changeset.SubmitChangeset(webBotCtx, &corev1.SubmitChangesetRequest{
		ChangesetId: csWebCode.Id, ExpectedCurrentPatchsetId: psWebCode.Id,
	}); err != nil {
		t.Fatalf("web-hbot non-harness edit under web/** failed: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(alice, 16); err != nil {
		t.Fatal(err)
	}
	ref, _ = h.Repository.GetRef(alice, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
	headCommit = ref.CommitId

	csWebHarness, psWebHarness := proposeEdits(t, webBotCtx, h, homeRef, headCommit, "web harness",
		upsertEdit(t, webBotCtx, h, homeRef, "/harnessorg/web/CLAUDE.md", "# Web Claude\n"),
		upsertEdit(t, webBotCtx, h, homeRef, "/harnessorg/web/.opencode/skills/foo/SKILL.md", "# OpenCode\n"),
	)
	_, err = h.Changeset.SubmitChangeset(webBotCtx, &corev1.SubmitChangesetRequest{
		ChangesetId: csWebHarness.Id, ExpectedCurrentPatchsetId: psWebHarness.Id,
	})
	wantCode(t, err, codes.FailedPrecondition, "web-hbot self-submitting web/CLAUDE.md under protect_agent_harness")
	if !strings.Contains(err.Error(), "protect_agent_harness") {
		t.Fatalf("expected protect_agent_harness in error, got: %v", err)
	}

	// Another agent approving does not satisfy protect_agent_harness.
	if _, err := h.Changeset.ApproveChangeset(aliceBotCtx, &corev1.ApproveChangesetRequest{ChangesetId: csWebHarness.Id}); err != nil {
		t.Fatal(err)
	}
	_, err = h.Changeset.SubmitChangeset(webBotCtx, &corev1.SubmitChangesetRequest{
		ChangesetId: csWebHarness.Id, ExpectedCurrentPatchsetId: psWebHarness.Id,
	})
	wantCode(t, err, codes.FailedPrecondition, "another agent approving web harness edit")

	// Human owner bobby approving satisfies protect_agent_harness -> submit succeeds!
	if _, err := h.Changeset.ApproveChangeset(bobby, &corev1.ApproveChangesetRequest{ChangesetId: csWebHarness.Id}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Changeset.SubmitChangeset(webBotCtx, &corev1.SubmitChangesetRequest{
		ChangesetId: csWebHarness.Id, ExpectedCurrentPatchsetId: psWebHarness.Id,
	}); err != nil {
		t.Fatalf("submit web harness edit after human owner bobby approval failed: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(alice, 16); err != nil {
		t.Fatal(err)
	}
	ref, _ = h.Repository.GetRef(alice, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
	headCommit = ref.CommitId

	// 4. Human owner alice authoring AGENTS.md directly self-satisfies protect_agent_harness.
	csHumanGuide, psHumanGuide := proposeEdits(t, alice, h, homeRef, headCommit, "alice edits AGENTS.md",
		upsertEdit(t, alice, h, homeRef, "/harnessorg/AGENTS.md", "# Updated Guide\n"),
	)
	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{
		ChangesetId: csHumanGuide.Id, ExpectedCurrentPatchsetId: psHumanGuide.Id,
	}); err != nil {
		t.Fatalf("human owner editing AGENTS.md directly should succeed: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(alice, 16); err != nil {
		t.Fatal(err)
	}
	ref, _ = h.Repository.GetRef(alice, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
	headCommit = ref.CommitId

	// 5. Even if an agent has account admin role, protect_agent_harness blocks self-submitting
	//    .gitslice/config.yaml without human owner/admin approval!
	if _, err := h.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{Account: "harnessorg", Username: "alice-hbot", Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.RespondToInvitation(aliceBotCtx, &corev1.RespondToInvitationRequest{Account: "harnessorg", Accept: true}); err != nil {
		t.Fatal(err)
	}
	csHarnessCfg, psHarnessCfg := proposeEdits(t, aliceBotCtx, h, homeRef, headCommit, "admin bot edits .gitslice/config.yaml",
		upsertEdit(t, aliceBotCtx, h, homeRef, "/harnessorg/.gitslice/config.yaml", "version: 1\nagent:\n  guides: []\n"),
	)
	_, err = h.Changeset.SubmitChangeset(aliceBotCtx, &corev1.SubmitChangesetRequest{
		ChangesetId: csHarnessCfg.Id, ExpectedCurrentPatchsetId: psHarnessCfg.Id,
	})
	wantCode(t, err, codes.FailedPrecondition, "admin agent self-submitting .gitslice/config.yaml under protect_agent_harness")
	if !strings.Contains(err.Error(), "protect_agent_harness") {
		t.Fatalf("expected protect_agent_harness in error, got: %v", err)
	}
	if _, err := h.Changeset.ApproveChangeset(alice, &corev1.ApproveChangesetRequest{ChangesetId: csHarnessCfg.Id}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Changeset.SubmitChangeset(aliceBotCtx, &corev1.SubmitChangesetRequest{
		ChangesetId: csHarnessCfg.Id, ExpectedCurrentPatchsetId: psHarnessCfg.Id,
	}); err != nil {
		t.Fatalf("submit .gitslice/config.yaml after human owner approval failed: %v", err)
	}
}

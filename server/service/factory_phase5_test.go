package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/contracts/automationspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newPhase5Handlers(t *testing.T) (*memory.Stores, *Handlers) {
	t.Helper()
	mem := memory.New()
	h := New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Agents:        mem.Agents,
		Checks:        mem.Checks,
		Issues:        mem.Issues,
		Notifications: mem.Notifications,
		AgentPause:    mem.AgentPause,
		Automations:   mem.Automations,
		Decisions:     mem.Decisions,
	}, mem.Objects, nil)
	return mem, h
}

func TestDecisionServiceLifecycleNotificationsAndRepoCommit(t *testing.T) {
	mem, h := newPhase5Handlers(t)

	alice := asUser(t, h, "ext_alice_p5", "alice_p5")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "factoryorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	sliceRef := &corev1.SliceRef{Account: "factoryorg", Slice: "ops"}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           sliceRef,
		IncludedPaths: []string{"/factoryorg/ops"},
		Visibility:    "private",
	}); err != nil {
		t.Fatalf("CreateSlice: %v", err)
	}

	bot := asUser(t, h, "ext_bot_p5", "bot_p5")
	botID, _ := authctx.SubjectID(bot)
	mem.AddAccountRole(botID, "factoryorg", "contributor")

	// Contributor/agent creates a structured HITL decision request.
	dec, err := h.Decision.CreateDecision(bot, &corev1.CreateDecisionRequest{
		Account:       "factoryorg",
		Slice:         sliceRef,
		Title:         "Approve paid ads spend increase",
		Question:      "Should we increase search campaign spend from $50/mo to $120/mo?",
		Options:       []string{"approve", "reject", "defer"},
		RiskLevel:     "high",
		EstimatedCost: "$120/mo",
		CommitToPath:  "/factoryorg/ops/decisions/dec-001.md",
	})
	if err != nil {
		t.Fatalf("CreateDecision: %v", err)
	}
	if dec.GetId() == "" || dec.GetStatus() != "pending" {
		t.Fatalf("unexpected created decision: %+v", dec)
	}

	// Admin alice receives decision.requested notification.
	aliceNotifs, err := h.Notification.ListNotifications(alice, &corev1.ListNotificationsRequest{Limit: 20})
	if err != nil {
		t.Fatalf("ListNotifications(alice): %v", err)
	}
	foundReq := false
	for _, n := range aliceNotifs.GetNotifications() {
		if n.GetKind() == storage.NotificationKindDecisionRequested && strings.Contains(n.GetTitle(), "Approve paid ads spend increase") {
			foundReq = true
			break
		}
	}
	if !foundReq {
		t.Fatalf("expected decision.requested notification for admin, got: %+v", aliceNotifs.GetNotifications())
	}

	// ListDecisions reports counts accurately.
	listed, err := h.Decision.ListDecisions(alice, &corev1.ListDecisionsRequest{
		Account: "factoryorg",
		Status:  "pending",
	})
	if err != nil {
		t.Fatalf("ListDecisions: %v", err)
	}
	if listed.GetPendingCount() != 1 || listed.GetResolvedCount() != 0 || len(listed.GetDecisions()) != 1 {
		t.Fatalf("unexpected ListDecisions counts: pending=%d resolved=%d len=%d",
			listed.GetPendingCount(), listed.GetResolvedCount(), len(listed.GetDecisions()))
	}

	// Invalid option is rejected.
	if _, err := h.Decision.ResolveDecision(alice, &corev1.ResolveDecisionRequest{
		Id:           dec.GetId(),
		ChosenOption: "maybe",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid option err = %v, want InvalidArgument", err)
	}

	// Admin resolves the decision, committing signed Markdown to commit_to_path.
	resolved, err := h.Decision.ResolveDecision(alice, &corev1.ResolveDecisionRequest{
		Id:           dec.GetId(),
		ChosenOption: "approve",
		Comment:      "Approved with $150/mo hard cap.",
	})
	if err != nil {
		t.Fatalf("ResolveDecision: %v", err)
	}
	if resolved.GetStatus() != "resolved" || resolved.GetChosenOption() != "approve" {
		t.Fatalf("unexpected resolved decision: %+v", resolved)
	}
	if resolved.GetCommittedCommitId() == "" {
		t.Fatalf("expected committed_commit_id to be populated when commit_to_path is set")
	}

	// Verify the signed Markdown record landed in the repository.
	fileResp, err := h.Repository.ReadFile(alice, &corev1.ReadFileRequest{
		Path: "/factoryorg/ops/decisions/dec-001.md",
	})
	if err != nil {
		t.Fatalf("ReadFile committed decision record: %v", err)
	}
	body := string(fileResp.GetData())
	for _, want := range []string{
		`status: "resolved"`,
		`chosen_option: "approve"`,
		"Approve paid ads spend increase",
		"Approved with $150/mo hard cap.",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("committed decision markdown missing %q:\n%s", want, body)
		}
	}

	// Creator bot receives decision.resolved notification (waking WatchEvents).
	botNotifs, err := h.Notification.ListNotifications(bot, &corev1.ListNotificationsRequest{Limit: 20})
	if err != nil {
		t.Fatalf("ListNotifications(bot): %v", err)
	}
	foundRes := false
	for _, n := range botNotifs.GetNotifications() {
		if n.GetKind() == storage.NotificationKindDecisionResolved && strings.Contains(n.GetTitle(), "approve") && strings.Contains(n.GetHref(), "/accounts/factoryorg/factory") {
			foundRes = true
			break
		}
	}
	if !foundRes {
		t.Fatalf("expected decision.resolved notification for creator, got: %+v", botNotifs.GetNotifications())
	}

	// Double-resolve fails with FailedPrecondition.
	if _, err := h.Decision.ResolveDecision(alice, &corev1.ResolveDecisionRequest{
		Id:           dec.GetId(),
		ChosenOption: "reject",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("double-resolve err = %v, want FailedPrecondition", err)
	}

	// Cancel path transitions pending -> canceled.
	dec2, err := h.Decision.CreateDecision(bot, &corev1.CreateDecisionRequest{
		Account:  "factoryorg",
		Title:    "Optional refactor",
		Question: "Should we proceed with this optional cleanup?",
	})
	if err != nil {
		t.Fatalf("CreateDecision(2): %v", err)
	}
	canceled, err := h.Decision.ResolveDecision(alice, &corev1.ResolveDecisionRequest{
		Id:      dec2.GetId(),
		Cancel:  true,
		Comment: "No longer needed.",
	})
	if err != nil {
		t.Fatalf("ResolveDecision(cancel): %v", err)
	}
	if canceled.GetStatus() != "canceled" {
		t.Fatalf("canceled status = %q, want canceled", canceled.GetStatus())
	}
}

func TestRepoAutomationsYamlIncludesDogfoodAutoFixIssue(t *testing.T) {
	repoRoot := filepath.Join("..", "..")
	autoPath := filepath.Join(repoRoot, ".gitslice", "automations.yaml")
	raw, err := os.ReadFile(autoPath)
	if err != nil {
		t.Fatalf("read %s: %v", autoPath, err)
	}
	f, err := automationspec.Parse(raw)
	if err != nil {
		t.Fatalf("automationspec.Parse(%s): %v", autoPath, err)
	}
	found, ok := f.Automations["auto-fix-issue"]
	if !ok {
		t.Fatalf("expected dogfood automation %q in %s", "auto-fix-issue", autoPath)
	}
	if found.Action.Agent == nil {
		t.Fatalf("expected auto-fix-issue to use action.agent")
	}
	if found.Action.Agent.PromptFile == "" {
		t.Fatalf("expected auto-fix-issue prompt_file to be set")
	}
	promptPath := filepath.Join(repoRoot, filepath.FromSlash(found.Action.Agent.PromptFile))
	promptBytes, err := os.ReadFile(promptPath)
	if err != nil || len(strings.TrimSpace(string(promptBytes))) == 0 {
		t.Fatalf("expected non-empty prompt file at %s (err=%v)", promptPath, err)
	}
}

func TestFrontmatterSearchQueries(t *testing.T) {
	_, h := newPhase5Handlers(t)
	alice := asUser(t, h, "ext_alice_fm", "alice_fm")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "bizorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	sliceRef := &corev1.SliceRef{Account: "bizorg", Slice: "crm"}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           sliceRef,
		IncludedPaths: []string{"/bizorg/crm"},
		Visibility:    "private",
	}); err != nil {
		t.Fatalf("CreateSlice: %v", err)
	}

	commitFile := func(path, content string) {
		t.Helper()
		if _, err := h.Repository.CompareAndSwapFile(alice, &corev1.CompareAndSwapFileRequest{
			Slice:   sliceRef,
			Path:    path,
			Content: []byte(content),
			Message: "seed " + path,
		}); err != nil {
			t.Fatalf("CompareAndSwapFile(%s): %v", path, err)
		}
	}

	commitFile("/bizorg/crm/acme.md", "---\nstatus: blocked\nowner: growth-agent\ntags:\n  - enterprise\n  - billing\n---\n# Acme Corp\nWaiting on enterprise security questionnaire.\n")
	commitFile("/bizorg/crm/beta.md", "---\nstatus: active\nowner: growth-agent\ntags:\n  - smb\n---\n# Beta LLC\nActive onboarding.\n")
	commitFile("/bizorg/crm/notes.txt", "status: blocked\nowner: growth-agent\n")

	// 1. Metadata-only frontmatter query.
	res, err := h.Repository.SearchCode(alice, &corev1.SearchCodeRequest{
		Slice: sliceRef,
		Query: "fm:status=blocked fm:owner=growth-agent",
	})
	if err != nil {
		t.Fatalf("SearchCode(metadata-only): %v", err)
	}
	if res.GetIndexSource() != "frontmatter" {
		t.Fatalf("index_source = %q, want frontmatter", res.GetIndexSource())
	}
	if len(res.GetMatches()) != 1 || res.GetMatches()[0].GetPath() != "/bizorg/crm/acme.md" {
		t.Fatalf("metadata-only matches = %+v, want only /bizorg/crm/acme.md", res.GetMatches())
	}

	// 2. Combined frontmatter + text query.
	res2, err := h.Repository.SearchCode(alice, &corev1.SearchCodeRequest{
		Slice: sliceRef,
		Query: "fm:owner=growth-agent questionnaire",
	})
	if err != nil {
		t.Fatalf("SearchCode(combined): %v", err)
	}
	if len(res2.GetMatches()) != 1 || res2.GetMatches()[0].GetPath() != "/bizorg/crm/acme.md" || !strings.Contains(res2.GetMatches()[0].GetText(), "questionnaire") {
		t.Fatalf("combined matches = %+v, want questionnaire line in acme.md", res2.GetMatches())
	}

	// 3. Array/tag predicate match.
	res3, err := h.Repository.SearchCode(alice, &corev1.SearchCodeRequest{
		Slice: sliceRef,
		Query: "fm:tags=billing",
	})
	if err != nil {
		t.Fatalf("SearchCode(tags): %v", err)
	}
	if len(res3.GetMatches()) != 1 || res3.GetMatches()[0].GetPath() != "/bizorg/crm/acme.md" {
		t.Fatalf("tags matches = %+v, want only /bizorg/crm/acme.md", res3.GetMatches())
	}
}

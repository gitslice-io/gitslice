package service

import (
	"context"
	"slices"
	"strings"
	"testing"

	"gitslice.io/gitslice/contracts/secretmask"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestAttachAndGetPatchsetConversation(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	aliceCtx := authctx.WithSubjectID(context.Background(), "user_alice")
	bobCtx := authctx.WithSubjectID(context.Background(), "user_bob")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	mem.PutSlice(sliceRef, []string{"/acme/payment"}, "public")

	ref, err := handlers.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cs, ps := createStandaloneChangesetWithPatchset(t, aliceCtx, handlers, ref.CommitId, "add rate limit", "/acme/payment/limit.go", "package payment\n")

	// Before attach: GetPatchsetConversation returns NotFound.
	if _, err := handlers.Changeset.GetPatchsetConversation(context.Background(), &corev1.GetPatchsetConversationRequest{
		ChangesetId: cs.Id,
		PatchsetId:  ps.Id,
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("before attach code = %v, want NotFound", status.Code(err))
	}

	// Non-author / non-collaborator cannot attach.
	if _, err := handlers.Changeset.AttachPatchsetConversation(bobCtx, &corev1.AttachPatchsetConversationRequest{
		ChangesetId: cs.Id,
		PatchsetId:  ps.Id,
		Harness:     "claude-code",
		Turns:       []*corev1.ConversationTurn{{Role: "user", Content: "hi"}},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("non-author attach code = %v, want PermissionDenied", status.Code(err))
	}

	// Author attaches a multi-model slice containing an unredacted secret (server redacts defense-in-depth).
	summary, err := handlers.Changeset.AttachPatchsetConversation(aliceCtx, &corev1.AttachPatchsetConversationRequest{
		ChangesetId:       cs.Id,
		PatchsetId:        ps.Id,
		Harness:           "claude-code",
		HarnessVersion:    "2.1.42",
		ExternalSessionId: "sess_abc123",
		Mode:              "messages",
		StartCursor:       "evt_10",
		EndCursor:         "evt_14",
		Turns: []*corev1.ConversationTurn{
			{
				Role:          "user",
				Timestamp:     "2026-12-07T20:00:00Z",
				Content:       "Add rate limiter; avoid leaking gsk_1234567890abcdef1234567890",
				SourceEventId: "evt_10",
			},
			{
				Role:         "assistant",
				Timestamp:    "2026-12-07T20:00:12Z",
				Model:        "claude-opus-4-6",
				Provider:     "anthropic",
				Content:      "Implemented token bucket limiter in limit.go.",
				Thinking:     "Checked existing middleware.",
				InputTokens:  1200,
				OutputTokens: 340,
				ToolCalls: []*corev1.ConversationToolCall{
					{Name: "Edit", Path: "/acme/payment/limit.go", Summary: "add limiter", Output: "should be stripped in messages mode"},
				},
				SourceEventId: "evt_12",
			},
			{
				Role:          "assistant",
				Timestamp:     "2026-12-07T20:00:25Z",
				Model:         "claude-haiku-4-5",
				Provider:      "anthropic",
				Content:       "Verified unit tests pass.",
				InputTokens:   300,
				OutputTokens:  80,
				SourceEventId: "evt_14",
			},
		},
	})
	if err != nil {
		t.Fatalf("AttachPatchsetConversation: %v", err)
	}
	if summary.Harness != "claude" || summary.HarnessVersion != "2.1.42" {
		t.Fatalf("summary harness = %q %q, want claude 2.1.42", summary.Harness, summary.HarnessVersion)
	}
	if !slices.Equal(summary.Models, []string{"claude-opus-4-6", "claude-haiku-4-5"}) {
		t.Fatalf("summary.Models = %v", summary.Models)
	}
	if summary.TurnCount != 3 || summary.InputTokens != 1500 || summary.OutputTokens != 420 {
		t.Fatalf("unexpected summary counts: %+v", summary)
	}

	// GetChangeset surfaces lightweight conversation_summary directly on the patchset.
	fetchedCS, err := handlers.Changeset.GetChangeset(context.Background(), &corev1.GetChangesetRequest{ChangesetId: cs.Id})
	if err != nil {
		t.Fatalf("GetChangeset: %v", err)
	}
	if got := fetchedCS.Patchsets[0].GetConversationSummary(); got == nil || got.Harness != "claude" || got.TurnCount != 3 {
		t.Fatalf("patchset conversation_summary = %+v", got)
	}

	// Public slice allows anonymous GetPatchsetConversation; secret is scrubbed and tool output stripped in messages mode.
	gotConv, err := handlers.Changeset.GetPatchsetConversation(context.Background(), &corev1.GetPatchsetConversationRequest{
		ChangesetId: cs.Id,
		PatchsetId:  "1",
	})
	if err != nil {
		t.Fatalf("GetPatchsetConversation: %v", err)
	}
	turns := gotConv.GetConversation().GetTurns()
	if len(turns) != 3 {
		t.Fatalf("len(turns) = %d, want 3", len(turns))
	}
	if strings.Contains(turns[0].Content, "gsk_1234567890") || !strings.Contains(turns[0].Content, secretmask.RedactedPlaceholder) {
		t.Fatalf("secret was not redacted in turn 0: %q", turns[0].Content)
	}
	if turns[1].Model != "claude-opus-4-6" || turns[2].Model != "claude-haiku-4-5" {
		t.Fatalf("per-reply models not preserved: %q, %q", turns[1].Model, turns[2].Model)
	}
	if turns[1].ToolCalls[0].Output != "" {
		t.Fatalf("expected tool output stripped in messages mode, got %q", turns[1].ToolCalls[0].Output)
	}

	// Private slice denies anonymous reads.
	privRef := &corev1.SliceRef{Account: "acme", Slice: "secret"}
	mem.PutSlice(privRef, []string{"/acme/secret"}, "private")
	privCS, err := handlers.Changeset.CreateChangeset(aliceCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: privRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "private change",
	})
	if err != nil {
		t.Fatal(err)
	}
	blob, err := handlers.Blob.UploadBlob(aliceCtx, &corev1.UploadBlobRequest{Data: []byte("hi"), Slice: privRef})
	if err != nil {
		t.Fatal(err)
	}
	privPS, err := handlers.Changeset.UpdateChangeset(aliceCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:  privCS.Id,
		BaseCommitId: ref.CommitId,
		FileEdits:    []*corev1.FileEdit{{Op: "upsert", Path: "/acme/secret/a.txt", BlobId: blob.BlobId, ContentHash: blob.ContentHash, Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Changeset.AttachPatchsetConversation(aliceCtx, &corev1.AttachPatchsetConversationRequest{
		ChangesetId: privCS.Id,
		PatchsetId:  privPS.Id,
		Harness:     "codex",
		Turns:       []*corev1.ConversationTurn{{Role: "user", Content: "secret prompt"}},
	}); err != nil {
		t.Fatalf("AttachPatchsetConversation(private): %v", err)
	}
	if _, err := handlers.Changeset.GetPatchsetConversation(context.Background(), &corev1.GetPatchsetConversationRequest{
		ChangesetId: privCS.Id,
		PatchsetId:  privPS.Id,
	}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("anonymous private read code = %v, want Unauthenticated", status.Code(err))
	}

	// Non-proposer cannot delete; author can delete and subsequent get/delete return NotFound.
	if _, err := handlers.Changeset.DeletePatchsetConversation(bobCtx, &corev1.DeletePatchsetConversationRequest{
		ChangesetId: privCS.Id,
		PatchsetId:  privPS.Id,
	}); status.Code(err) != codes.PermissionDenied && status.Code(err) != codes.NotFound {
		t.Fatalf("unauthorized delete code = %v, want PermissionDenied/NotFound", status.Code(err))
	}
	if _, err := handlers.Changeset.DeletePatchsetConversation(aliceCtx, &corev1.DeletePatchsetConversationRequest{
		ChangesetId: privCS.Id,
		PatchsetId:  privPS.Id,
	}); err != nil {
		t.Fatalf("DeletePatchsetConversation: %v", err)
	}
	if _, err := handlers.Changeset.GetPatchsetConversation(aliceCtx, &corev1.GetPatchsetConversationRequest{
		ChangesetId: privCS.Id,
		PatchsetId:  privPS.Id,
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("get after delete code = %v, want NotFound", status.Code(err))
	}
	if _, err := handlers.Changeset.DeletePatchsetConversation(aliceCtx, &corev1.DeletePatchsetConversationRequest{
		ChangesetId: privCS.Id,
		PatchsetId:  privPS.Id,
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("second delete code = %v, want NotFound", status.Code(err))
	}
}

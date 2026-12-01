package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"gitslice.io/gitslice/internal/authctx"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func assertServiceCode(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("got nil error, want gRPC code %s", want)
	}
	if got := status.Code(err); got != want {
		t.Fatalf("gRPC code = %s (%v), want %s", got, err, want)
	}
}

func TestCreateDelegatedAgentServiceAuthorization(t *testing.T) {
	ctx := context.Background()
	mem, handlers := newMemoryHandlers()

	ownerID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_owner", "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Auth.ChooseUsername(ctx, ownerID, "owner"); err != nil {
		t.Fatal(err)
	}
	writerID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_writer", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Auth.ChooseUsername(ctx, writerID, "writer"); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Slices.Create(ctx, ownerID, &corev1.SliceRef{Account: "owner", Slice: "app"}, []string{"/owner/app"}, "private", 0); err != nil {
		t.Fatal(err)
	}
	sliceObj, err := mem.Slices.Resolve(ctx, &corev1.SliceRef{Account: "owner", Slice: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Slices.SetMember(ctx, sliceObj.Id, writerID, "writer", ownerID); err != nil {
		t.Fatal(err)
	}

	ownerCtx := authctx.WithSubjectID(ctx, ownerID)
	writerCtx := authctx.WithSubjectID(ctx, writerID)

	// Writer on owner/app cannot create a delegated agent on owner/app (needs ManageMembers),
	// and failure must not leave an orphaned agent account behind.
	_, err = handlers.Auth.CreateDelegatedAgent(writerCtx, &corev1.CreateDelegatedAgentRequest{
		Username: "denied-bot",
		Slice:    &corev1.SliceRef{Account: "owner", Slice: "app"},
		Role:     "contributor",
	})
	assertServiceCode(t, err, codes.PermissionDenied)
	if _, lookupErr := mem.Auth.GetAccountProfile(ctx, "denied-bot"); !errors.Is(lookupErr, storage.ErrNotFound) {
		t.Fatalf("expected denied-bot not to exist, got err=%v", lookupErr)
	}

	// Owner acting through a slice-scoped or role-capped API key cannot mint a delegated agent.
	_, scopedSecret, _, _, err := mem.Auth.CreateAPIKey(ctx, storage.CreateAPIKeyInput{
		ActorID:  ownerID,
		Name:     "scoped",
		SliceIDs: []string{sliceObj.Id},
		MaxRole:  "writer",
	})
	if err != nil {
		t.Fatal(err)
	}
	scopedPrincipal, err := mem.Auth.AuthenticateToken(ctx, scopedSecret)
	if err != nil {
		t.Fatal(err)
	}
	scopedCtx := authctx.WithPrincipal(ctx, *scopedPrincipal)
	_, err = handlers.Auth.CreateDelegatedAgent(scopedCtx, &corev1.CreateDelegatedAgentRequest{
		Username: "blocked-scoped-bot",
		Slice:    &corev1.SliceRef{Account: "owner", Slice: "app"},
	})
	assertServiceCode(t, err, codes.PermissionDenied)

	// Unrestricted human owner creates delegated agent as reader on owner/app.
	resp, err := handlers.Auth.CreateDelegatedAgent(ownerCtx, &corev1.CreateDelegatedAgentRequest{
		Username:    "ci-reader-bot",
		DisplayName: "CI Reader",
		Slice:       &corev1.SliceRef{Account: "owner", Slice: "app"},
		Role:        "reader",
	})
	if err != nil {
		t.Fatalf("CreateDelegatedAgent: %v", err)
	}
	if resp.Account != "ci-reader-bot" || resp.Role != "reader" || !strings.HasPrefix(resp.Secret, storage.APIKeyPrefix) {
		t.Fatalf("unexpected CreateDelegatedAgent response: %+v", resp)
	}

	// Delegated agent itself cannot create another delegated agent.
	botPrincipal, err := mem.Auth.AuthenticateToken(ctx, resp.Secret)
	if err != nil {
		t.Fatal(err)
	}
	botCtx := authctx.WithPrincipal(ctx, *botPrincipal)
	_, err = handlers.Auth.CreateDelegatedAgent(botCtx, &corev1.CreateDelegatedAgentRequest{
		Username: "nested-bot",
	})
	assertServiceCode(t, err, codes.PermissionDenied)

	// Delegated agent added as reader on owner/app can resolve the slice but cannot create changesets.
	if _, err := handlers.Slice.ResolveSlice(botCtx, &corev1.ResolveSliceRequest{
		Ref: &corev1.SliceRef{Account: "owner", Slice: "app"},
	}); err != nil {
		t.Fatalf("reader delegated agent ResolveSlice: %v", err)
	}
	_, err = handlers.Changeset.CreateChangeset(botCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "owner", Slice: "app"},
		Title:          "denied propose",
	})
	assertServiceCode(t, err, codes.PermissionDenied)
}

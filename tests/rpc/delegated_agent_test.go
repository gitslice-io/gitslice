package rpc_test

import (
	"strings"
	"testing"

	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
)

func TestRPCDelegatedAgentAndConversationRolesWithPostgres(t *testing.T) {
	t.Parallel()
	ts := startRPCServer(t)
	aliceToken := ts.loginViaGRPC(t, "alice")
	bobToken := ts.loginViaGRPC(t, "bobby")

	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()

	aliceCtx := grpcAuthContext(aliceToken)
	bobCtx := grpcAuthContext(bobToken)
	auth := corev1.NewAuthServiceClient(conn)
	slices := corev1.NewSliceServiceClient(conn)
	clients := newTestCoreClients(conn)

	// Non-owner bob cannot create a delegated agent on acme/payment.
	if _, err := auth.CreateDelegatedAgent(bobCtx, &corev1.CreateDelegatedAgentRequest{
		Username: "bob-sneak-bot",
		Slice:    &corev1.SliceRef{Account: "acme", Slice: "payment"},
		Role:     "contributor",
	}); err == nil {
		t.Fatal("expected non-owner CreateDelegatedAgent to fail")
	} else {
		assertGRPCCode(t, err, codes.PermissionDenied)
	}

	// Alice creates a delegated reader agent on acme/payment.
	created, err := auth.CreateDelegatedAgent(aliceCtx, &corev1.CreateDelegatedAgentRequest{
		Username:    "payment-auditor",
		DisplayName: "Payment Auditor",
		Slice:       &corev1.SliceRef{Account: "acme", Slice: "payment"},
		Role:        "reader",
	})
	if err != nil {
		t.Fatalf("CreateDelegatedAgent: %v", err)
	}
	if created.Account != "payment-auditor" || created.Role != "reader" || !strings.HasPrefix(created.Secret, storage.APIKeyPrefix) {
		t.Fatalf("unexpected delegated agent response: %+v", created)
	}

	botCtx := grpcAuthContext(created.Secret)
	// Delegated agent can resolve acme/payment as reader, cannot access acme/backend or propose changes.
	if _, err := slices.ResolveSlice(botCtx, &corev1.ResolveSliceRequest{
		Ref: &corev1.SliceRef{Account: "acme", Slice: "payment"},
	}); err != nil {
		t.Fatalf("delegated agent ResolveSlice payment: %v", err)
	}
	if _, err := slices.ResolveSlice(botCtx, &corev1.ResolveSliceRequest{
		Ref: &corev1.SliceRef{Account: "acme", Slice: "backend"},
	}); err == nil {
		t.Fatal("expected delegated agent ResolveSlice backend to fail")
	} else {
		assertGRPCCode(t, err, codes.PermissionDenied)
	}
	if _, err := clients.changeset.CreateChangeset(botCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
		Title:          "denied reader propose",
	}); err == nil {
		t.Fatal("expected reader delegated agent CreateChangeset to fail")
	} else {
		assertGRPCCode(t, err, codes.PermissionDenied)
	}
}

package service

import (
	"context"
	"errors"
	"testing"

	"google.golang.org/grpc/codes"

	"gitslice.io/gitslice/internal/authctx"
	"gitslice.io/gitslice/internal/gitmirror"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestAuthGitHubIdentityRPCs(t *testing.T) {
	h, _, _, _ := newGitMirrorHandlers(t)
	h.Auth.GitHubUserVerifier = func(ctx context.Context, host, token string) (*gitmirror.GitHubUserInfo, error) {
		if token == "bad_tok" {
			return nil, errors.New("Bad credentials")
		}
		return &gitmirror.GitHubUserInfo{
			ID:    777,
			Login: "alice-gh",
			Email: "alice@example.com",
		}, nil
	}

	alice := subjectCtx("user_alice")

	// Initially disconnected.
	got, err := h.Auth.GetGitHubIdentity(alice, &corev1.GetGitHubIdentityRequest{})
	if err != nil {
		t.Fatalf("GetGitHubIdentity initial: %v", err)
	}
	if got.GetConnected() || got.GetHost() != "github.com" {
		t.Fatalf("initial GetGitHubIdentity = %+v, want disconnected github.com", got)
	}

	// Bad token rejected.
	_, err = h.Auth.SetGitHubIdentity(alice, &corev1.SetGitHubIdentityRequest{Token: "bad_tok"})
	wantCode(t, err, codes.InvalidArgument, "bad GitHub token")

	// Scoped API key rejected.
	scopedCtx := authctx.WithPrincipal(context.Background(), authctx.Principal{
		KeyID:         "key_scoped_1",
		SubjectID:     "user_alice",
		HasSliceScope: true,
		SliceIDs:      []string{"sl_1"},
	})
	_, err = h.Auth.SetGitHubIdentity(scopedCtx, &corev1.SetGitHubIdentityRequest{Token: "ghp_good"})
	wantCode(t, err, codes.PermissionDenied, "scoped key cannot set GitHub identity")

	// Valid token succeeds and populates verified login + email.
	saved, err := h.Auth.SetGitHubIdentity(alice, &corev1.SetGitHubIdentityRequest{Token: "ghp_good"})
	if err != nil {
		t.Fatalf("SetGitHubIdentity: %v", err)
	}
	if !saved.GetConnected() || saved.GetGithubLogin() != "alice-gh" || saved.GetGithubEmail() != "alice@example.com" || saved.GetGithubUserId() != 777 {
		t.Fatalf("SetGitHubIdentity = %+v", saved)
	}

	// Read back metadata.
	got, err = h.Auth.GetGitHubIdentity(alice, &corev1.GetGitHubIdentityRequest{Host: "https://github.com"})
	if err != nil {
		t.Fatalf("GetGitHubIdentity connected: %v", err)
	}
	if !got.GetConnected() || got.GetGithubLogin() != "alice-gh" {
		t.Fatalf("GetGitHubIdentity = %+v", got)
	}

	// Delete disconnects it.
	if _, err := h.Auth.DeleteGitHubIdentity(alice, &corev1.DeleteGitHubIdentityRequest{}); err != nil {
		t.Fatalf("DeleteGitHubIdentity: %v", err)
	}
	got, err = h.Auth.GetGitHubIdentity(alice, &corev1.GetGitHubIdentityRequest{})
	if err != nil {
		t.Fatalf("GetGitHubIdentity after delete: %v", err)
	}
	if got.GetConnected() {
		t.Fatalf("expected disconnected after delete, got %+v", got)
	}
}

func TestSetSliceGitMirrorPRIdentityValidation(t *testing.T) {
	h, _, _, _ := newGitMirrorHandlers(t)
	alice := subjectCtx("user_alice")

	// Invalid pr_identity rejected.
	_, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{
		Slice:            paymentRef,
		Url:              "https://github.com/acme/payment.git",
		TokenSecret:      "GITHUB_MIRROR_TOKEN",
		OpenPullRequests: true,
		PrIdentity:       "bogus",
	})
	wantCode(t, err, codes.InvalidArgument, "invalid pr_identity")

	// require_user_identity + pr_identity=mirror rejected.
	_, err = h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{
		Slice:               paymentRef,
		Url:                 "https://github.com/acme/payment.git",
		TokenSecret:         "GITHUB_MIRROR_TOKEN",
		OpenPullRequests:    true,
		PrIdentity:          "mirror",
		RequireUserIdentity: true,
	})
	wantCode(t, err, codes.InvalidArgument, "require_user_identity incompatible with mirror")

	// Valid author + require_user_identity persists cleanly.
	got, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{
		Slice:               paymentRef,
		Url:                 "https://github.com/acme/payment.git",
		TokenSecret:         "GITHUB_MIRROR_TOKEN",
		OpenPullRequests:    true,
		PrIdentity:          "controller",
		RequireUserIdentity: true,
	})
	if err != nil {
		t.Fatalf("SetSliceGitMirror: %v", err)
	}
	if got.GetPrIdentity() != "controller" || !got.GetRequireUserIdentity() {
		t.Fatalf("SetSliceGitMirror = pr_identity:%q require_user_identity:%v", got.GetPrIdentity(), got.GetRequireUserIdentity())
	}
}

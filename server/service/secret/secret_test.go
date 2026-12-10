package secret

import (
	"context"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestRevealNamesValidationAndDeduplication(t *testing.T) {
	got, err := revealNames([]string{" CI_TOKEN ", "API_KEY", "CI_TOKEN"})
	if err != nil {
		t.Fatalf("revealNames valid: %v", err)
	}
	if len(got) != 2 || got[0] != "CI_TOKEN" || got[1] != "API_KEY" {
		t.Fatalf("revealNames = %v, want [CI_TOKEN API_KEY]", got)
	}

	if _, err := revealNames(nil); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty revealNames = %v, want InvalidArgument", err)
	}
	if _, err := revealNames([]string{"bad-name"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid revealNames = %v, want InvalidArgument", err)
	}
}

func TestSecretTimeAndAuthGuards(t *testing.T) {
	if got := secretTime(time.Time{}); got != "" {
		t.Fatalf("secretTime(zero) = %q, want empty", got)
	}
	ts := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	if got := secretTime(ts); got != "2026-12-10T12:00:00Z" {
		t.Fatalf("secretTime = %q, want 2026-12-10T12:00:00Z", got)
	}

	svc := &Service{}
	if _, err := svc.ListSecrets(context.Background(), &corev1.ListSecretsRequest{Account: "acme"}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated ListSecrets = %v, want Unauthenticated", err)
	}
}

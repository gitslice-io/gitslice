package secretmask

import (
	"strings"
	"testing"
)

func TestRedactCommonSecrets(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		wantGone  string
		wantKeep  string
		wantMatch bool
	}{
		{
			name:      "gitslice api key",
			in:        "export GS_TOKEN=gsk_1234567890abcdef1234567890",
			wantGone:  "gsk_1234567890abcdef1234567890",
			wantKeep:  RedactedPlaceholder,
			wantMatch: true,
		},
		{
			name:      "gitslice cli session token",
			in:        "GS_TOKEN=clitok_1234567890abcdef",
			wantGone:  "clitok_1234567890abcdef",
			wantKeep:  RedactedPlaceholder,
			wantMatch: true,
		},
		{
			name:      "gitslice web session token",
			in:        "session websess_fedcba0987654321",
			wantGone:  "websess_fedcba0987654321",
			wantKeep:  RedactedPlaceholder,
			wantMatch: true,
		},
		{
			name:      "gitslice agent invite token",
			in:        "join with gsi_1234567890abcdef",
			wantGone:  "gsi_1234567890abcdef",
			wantKeep:  RedactedPlaceholder,
			wantMatch: true,
		},
		{
			name:      "gitslice automation run token",
			in:        "token=gsar_run123.1700000000.abcdef1234.",
			wantGone:  "gsar_run123.1700000000.abcdef1234",
			wantKeep:  RedactedPlaceholder + ".",
			wantMatch: true,
		},
		{
			name:      "gitslice edge read capability token",
			in:        "https://edge.gitslice.io/v1/raw?token=gse1.eyJzbGljZSI6InMifQ.0123456789abcdef012345",
			wantGone:  "gse1.eyJzbGljZSI6InMifQ",
			wantKeep:  RedactedPlaceholder,
			wantMatch: true,
		},
		{
			name:      "anthropic key",
			in:        "key is sk-ant-api03-abcdefghijklmnopqrstuvwx",
			wantGone:  "sk-ant-api03",
			wantKeep:  RedactedPlaceholder,
			wantMatch: true,
		},
		{
			name:      "postgres url password",
			in:        `GITSLICE_TEST_DATABASE_URL="postgres://alice:supersecretpass@db.example.com:5432/prod"`,
			wantGone:  "supersecretpass",
			wantKeep:  "postgres://alice:" + RedactedPlaceholder + "@db.example.com:5432/prod",
			wantMatch: true,
		},
		{
			name:      "bearer header",
			in:        "Authorization: Bearer abcdef1234567890xyz",
			wantGone:  "abcdef1234567890xyz",
			wantKeep:  "Authorization: Bearer " + RedactedPlaceholder,
			wantMatch: true,
		},
		{
			name:      "pem private key",
			in:        "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQ\n-----END PRIVATE KEY-----",
			wantGone:  "MIIEvQIBADANBgkqhkiG9w0BAQ",
			wantKeep:  RedactedPlaceholder,
			wantMatch: true,
		},
		{
			name:      "env var reference preserved",
			in:        "API_KEY=$MY_KEY_VALUE",
			wantKeep:  "API_KEY=$MY_KEY_VALUE",
			wantMatch: false,
		},
		{
			name:      "plain code preserved",
			in:        "func add(a, b int) int { return a + b }",
			wantKeep:  "func add(a, b int) int { return a + b }",
			wantMatch: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, changed := RedactCommonSecrets(tc.in)
			if changed != tc.wantMatch {
				t.Fatalf("changed = %v, want %v (got=%q)", changed, tc.wantMatch, got)
			}
			if tc.wantGone != "" && strings.Contains(got, tc.wantGone) {
				t.Fatalf("secret %q leaked in %q", tc.wantGone, got)
			}
			if tc.wantKeep != "" && !strings.Contains(got, tc.wantKeep) {
				t.Fatalf("got %q missing %q", got, tc.wantKeep)
			}
		})
	}
}

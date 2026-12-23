package feedback

import (
	"reflect"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func TestFormatAndSplitIssueBodyRoundTrip(t *testing.T) {
	ctx := map[string]string{
		"gs_version": "v0.4.47",
		"os":         "linux",
		"arch":       "amd64",
		"workspace":  "acme/payment",
		"command":    "gs sync --json",
	}
	body := "line one\n\nline two with `code`"
	formatted := formatIssueBody(body, ctx)
	gotBody, gotCtx := splitIssueBody(formatted)
	if gotBody != body {
		t.Fatalf("gotBody = %q, want %q", gotBody, body)
	}
	if !reflect.DeepEqual(gotCtx, ctx) {
		t.Fatalf("gotCtx = %#v, want %#v", gotCtx, ctx)
	}
}

func TestParseIssueSelector(t *testing.T) {
	cases := []struct {
		raw    string
		wantID string
		wantN  int64
	}{
		{"#42", "", 42},
		{"42", "", 42},
		{"iss_abc123", "iss_abc123", 0},
		{"fb_legacy", "fb_legacy", 0},
		{"   ", "", 0},
	}
	for _, tc := range cases {
		id, n := parseIssueSelector(tc.raw)
		if id != tc.wantID || n != tc.wantN {
			t.Fatalf("parseIssueSelector(%q) = (%q, %d), want (%q, %d)", tc.raw, id, n, tc.wantID, tc.wantN)
		}
	}
}

func TestDeriveTitleAndNormalizeListStatus(t *testing.T) {
	if got := deriveTitle("\n\n  First line title  \nSecond line"); got != "First line title" {
		t.Fatalf("deriveTitle = %q", got)
	}
	long := strings.Repeat("a", 150)
	if got := deriveTitle(long); len([]rune(got)) != maxTitleRunes || !strings.HasSuffix(got, "…") {
		t.Fatalf("deriveTitle(long) len=%d got=%q", len([]rune(got)), got)
	}
	if st, err := normalizeListStatus("resolved"); err != nil || st != "closed" {
		t.Fatalf("normalizeListStatus(resolved) = (%q, %v)", st, err)
	}
	if _, err := normalizeListStatus("invalid"); err == nil {
		t.Fatal("expected error for invalid status")
	}
}

func TestFeedbackErrorPermissionDeniedActionableHint(t *testing.T) {
	err := feedbackError(grpcstatus.Error(codes.PermissionDenied, "unauthorized"), "gitslice/gitslice", "gitslice/home")
	if err == nil {
		t.Fatal("expected non-nil error")
	}
	msg := err.Error()
	for _, want := range []string{"gitslice/gitslice", "--slice gitslice/home", "GITSLICE_FEEDBACK_SLICE=gitslice/home"} {
		if !strings.Contains(msg, want) {
			t.Errorf("feedbackError missing %q: %s", want, msg)
		}
	}
}

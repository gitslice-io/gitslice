package paths

import (
	"reflect"
	"testing"
)

func TestCanonicalNormalizationAndErrors(t *testing.T) {
	valid := map[string]string{
		`\acme\payment\app.go`:         "/acme/payment/app.go",
		"/acme/payment/":               "/acme/payment",
		"acme//payment///sub/file.txt": "/acme/payment/sub/file.txt",
	}
	for in, want := range valid {
		got, err := Canonical(in)
		if err != nil {
			t.Errorf("Canonical(%q) unexpected error: %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("Canonical(%q) = %q, want %q", in, got, want)
		}
	}

	invalid := []string{"", "/", ".", "..", "/..", "/acme", `\` + "acme"}
	for _, in := range invalid {
		if got, err := Canonical(in); err == nil {
			t.Errorf("Canonical(%q) = %q, want error", in, got)
		}
	}
}

func TestInAnyPrefix(t *testing.T) {
	prefixes := []string{"/acme/payments/", "/acme/billing"}

	if !InAnyPrefix(prefixes, "/acme/payments") {
		t.Fatal("exact prefix match should return true")
	}
	if !InAnyPrefix(prefixes, "/acme/billing/invoice.go") {
		t.Fatal("nested file match should return true")
	}
	if InAnyPrefix(prefixes, "/acme/billing2/invoice.go") {
		t.Fatal("sibling prefix should not match")
	}
	if InAnyPrefix(nil, "/acme/billing") {
		t.Fatal("empty prefix list should not match")
	}
}

func TestAncestorPrefixes(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"/", nil},
		{".", nil},
		{"..", nil},
		{"../a", nil},
		{"/a", []string{"/a"}},
		{"/a/b/c", []string{"/a", "/a/b", "/a/b/c"}},
		{`a\b\c\`, []string{"/a", "/a/b", "/a/b/c"}},
	}
	for _, tc := range cases {
		got := AncestorPrefixes(tc.in)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("AncestorPrefixes(%q) = %#v, want %#v", tc.in, got, tc.want)
		}
	}
}

func TestFromWorkspacePathEdgeCases(t *testing.T) {
	// Empty workspace path resolves to the included prefix itself.
	got, err := FromWorkspacePath("/acme/payment", "")
	if err != nil || got != "/acme/payment" {
		t.Fatalf("empty workspace path = (%q, %v), want (/acme/payment, nil)", got, err)
	}

	// Leading "./" and Windows backslashes are normalized.
	got, err = FromWorkspacePath("/acme/payment/", `.\sub\main.go`)
	if err != nil || got != "/acme/payment/sub/main.go" {
		t.Fatalf("windows workspace path = (%q, %v), want (/acme/payment/sub/main.go, nil)", got, err)
	}
}

package storage

import (
	"context"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestAccountMainRefHelpers(t *testing.T) {
	t.Parallel()

	if got := AccountMainRef("alice"); got != "refs/accounts/alice/main" {
		t.Fatalf("AccountMainRef(alice) = %q, want refs/accounts/alice/main", got)
	}
	if got := AccountMainRef("Acme_Corp"); got != "refs/accounts/acme-corp/main" {
		t.Fatalf("AccountMainRef(Acme_Corp) = %q, want refs/accounts/acme-corp/main", got)
	}
	if got := AccountMainRef(""); got != "" {
		t.Fatalf("AccountMainRef(\"\") = %q, want empty", got)
	}
	if got := AccountMainRef("-bad"); got != "" {
		t.Fatalf("AccountMainRef(-bad) = %q, want empty", got)
	}

	validCases := map[string]string{
		"refs/accounts/alice/main":     "alice",
		"refs/accounts/acme-corp/main": "acme-corp",
		"refs/accounts/a1/main":        "a1",
	}
	for ref, want := range validCases {
		got, ok := ParseAccountMainRef(ref)
		if !ok || got != want {
			t.Fatalf("ParseAccountMainRef(%q) = (%q, %v), want (%q, true)", ref, got, ok, want)
		}
		if !IsValidTargetRef(ref) {
			t.Fatalf("IsValidTargetRef(%q) = false, want true", ref)
		}
	}

	if !IsValidTargetRef(DefaultTargetRef) {
		t.Fatalf("IsValidTargetRef(%q) = false, want true", DefaultTargetRef)
	}

	invalidCases := []string{
		"",
		"refs/global/other",
		"refs/heads/main",
		"refs/accounts//main",
		"refs/accounts/Alice/main",
		"refs/accounts/alice_1/main",
		"refs/accounts/alice/dev",
		"refs/accounts/alice/sub/main",
		"refs/accounts/-alice/main",
		"refs/accounts/alice-/main",
		"refs/accounts/ alice/main",
		"refs/accounts/" + string(make([]byte, 64)) + "/main",
	}
	for _, ref := range invalidCases {
		if acct, ok := ParseAccountMainRef(ref); ok {
			t.Fatalf("ParseAccountMainRef(%q) = (%q, true), want false", ref, acct)
		}
		if IsValidTargetRef(ref) {
			t.Fatalf("IsValidTargetRef(%q) = true, want false", ref)
		}
	}
}

func TestSliceTargetAccount(t *testing.T) {
	t.Parallel()

	slice := &corev1.Slice{
		Ref:        &corev1.SliceRef{Account: "Alice", Slice: "app"},
		Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/alice/app", "/alice/lib"}},
	}
	if acct, ok := SliceTargetAccount(slice); !ok || acct != "alice" {
		t.Fatalf("SliceTargetAccount(slice) = (%q, %v), want (alice, true)", acct, ok)
	}
	if acct, ok := SliceTargetAccount(nil); ok {
		t.Fatalf("SliceTargetAccount(nil) = (%q, true), want false", acct)
	}
	if acct, ok := SliceTargetAccount(&corev1.Slice{Ref: &corev1.SliceRef{Account: "", Slice: "app"}}); ok {
		t.Fatalf("SliceTargetAccount(empty account) = (%q, true), want false", acct)
	}

	// Cross-account paths (including sibling-prefix tricks) are rejected by slice validation.
	for _, badPaths := range [][]string{
		{"/alice/app", "/bob/lib"},
		{"/alice-other/app"},
	} {
		if _, err := ValidateSliceDefinition(
			&corev1.SliceRef{Account: "alice", Slice: "app"},
			&corev1.SliceDefinition{IncludedPaths: badPaths},
		); err == nil {
			t.Fatalf("ValidateSliceDefinition(%v) succeeded, want error rejecting cross-account path", badPaths)
		}
	}
}

type fakeAccountRefLookup map[string]string

func (f fakeAccountRefLookup) AccountDefaultTargetRef(_ context.Context, slug string) (string, error) {
	if ref, ok := f[slug]; ok {
		return ref, nil
	}
	return "", ErrNotFound
}

func TestResolveSliceDefaultTargetRef(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	lookup := fakeAccountRefLookup{
		"alice": "refs/accounts/alice/main",
		"bob":   DefaultTargetRef,
	}
	aliceSlice := &corev1.Slice{
		Ref:        &corev1.SliceRef{Account: "alice", Slice: "app"},
		Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/alice/app"}},
	}
	if ref, err := ResolveSliceDefaultTargetRef(ctx, lookup, aliceSlice); err != nil || ref != "refs/accounts/alice/main" {
		t.Fatalf("ResolveSliceDefaultTargetRef(alice) = (%q, %v)", ref, err)
	}
	bobSlice := &corev1.Slice{
		Ref:        &corev1.SliceRef{Account: "bob", Slice: "app"},
		Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/bob/app"}},
	}
	if ref, err := ResolveSliceDefaultTargetRef(ctx, lookup, bobSlice); err != nil || ref != DefaultTargetRef {
		t.Fatalf("ResolveSliceDefaultTargetRef(bob) = (%q, %v), want %q", ref, err, DefaultTargetRef)
	}
	unknownSlice := &corev1.Slice{
		Ref:        &corev1.SliceRef{Account: "unknown", Slice: "home"},
		Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/unknown"}},
	}
	if ref, err := ResolveSliceDefaultTargetRef(ctx, lookup, unknownSlice); err != nil || ref != DefaultTargetRef {
		t.Fatalf("ResolveSliceDefaultTargetRef(unknown) = (%q, %v), want %q", ref, err, DefaultTargetRef)
	}
}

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

	single := &corev1.Slice{
		Ref:        &corev1.SliceRef{Account: "alice", Slice: "app"},
		Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/alice/app", "/alice/lib"}},
	}
	if acct, ok := SliceTargetAccount(single); !ok || acct != "alice" {
		t.Fatalf("SliceTargetAccount(single) = (%q, %v), want (alice, true)", acct, ok)
	}

	multi := &corev1.Slice{
		Ref:        &corev1.SliceRef{Account: "alice", Slice: "shared"},
		Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/alice/app", "/bob/lib"}},
	}
	if acct, ok := SliceTargetAccount(multi); ok {
		t.Fatalf("SliceTargetAccount(multi) = (%q, true), want false", acct)
	}

	prefixTrick := &corev1.Slice{
		Ref:        &corev1.SliceRef{Account: "alice", Slice: "trick"},
		Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/alice-other/app"}},
	}
	if acct, ok := SliceTargetAccount(prefixTrick); ok {
		t.Fatalf("SliceTargetAccount(prefixTrick) = (%q, true), want false", acct)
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
	multiSlice := &corev1.Slice{
		Ref:        &corev1.SliceRef{Account: "alice", Slice: "cross"},
		Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/alice/app", "/bob/app"}},
	}
	if ref, err := ResolveSliceDefaultTargetRef(ctx, lookup, multiSlice); err != nil || ref != DefaultTargetRef {
		t.Fatalf("ResolveSliceDefaultTargetRef(multi) = (%q, %v), want %q", ref, err, DefaultTargetRef)
	}
	unknownSlice := &corev1.Slice{
		Ref:        &corev1.SliceRef{Account: "unknown", Slice: "home"},
		Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/unknown"}},
	}
	if ref, err := ResolveSliceDefaultTargetRef(ctx, lookup, unknownSlice); err != nil || ref != DefaultTargetRef {
		t.Fatalf("ResolveSliceDefaultTargetRef(unknown) = (%q, %v), want %q", ref, err, DefaultTargetRef)
	}
}

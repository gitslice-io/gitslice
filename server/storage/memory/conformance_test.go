package memory

import (
	"context"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/storagetest"
)

func TestMemoryStorageConformance(t *testing.T) {
	storagetest.RunContractSuite(t, func(t *testing.T) storagetest.Fixture {
		ctx := context.Background()
		stores := New()

		alice, err := stores.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_alice", "alice@example.com")
		if err != nil {
			t.Fatalf("EnsureExternalSubject(alice): %v", err)
		}
		if _, err := stores.Auth.ChooseUsername(ctx, alice, "alice"); err != nil {
			t.Fatalf("ChooseUsername(alice): %v", err)
		}
		bob, err := stores.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_bob", "bob@example.com")
		if err != nil {
			t.Fatalf("EnsureExternalSubject(bob): %v", err)
		}
		if _, err := stores.Auth.ChooseUsername(ctx, bob, "bobby"); err != nil {
			t.Fatalf("ChooseUsername(bobby): %v", err)
		}
		if err := stores.Auth.CreateOrganization(ctx, "acme", []string{alice}, alice); err != nil {
			t.Fatalf("CreateOrganization(acme): %v", err)
		}
		if err := stores.Auth.SetAccountMemberRole(ctx, "acme", bob, "writer"); err != nil {
			t.Fatalf("SetAccountMemberRole(bob): %v", err)
		}
		ref := &corev1.SliceRef{Account: "acme", Slice: "payment"}
		sl, err := stores.Slices.Create(ctx, alice, ref, []string{"/acme/payment"}, "private", 0)
		if err != nil {
			t.Fatalf("Create slice: %v", err)
		}

		return storagetest.Fixture{
			Auth:        stores.Auth,
			Blobs:       stores.Blobs,
			Changesets:  stores.Changesets,
			Repository:  stores.Repository,
			Slices:      stores.Slices,
			Runners:     stores.Runners,
			Workflows:   stores.Workflows,
			Objects:     stores.Objects,
			Coordinator: stores.Coordinator,
			AccountSlug: "acme",
			AuthorID:    alice,
			ReviewerID:  bob,
			SliceID:     sl.Id,
			SliceRef:    ref,
			PathPrefix:  "/acme/payment",
		}
	})
}

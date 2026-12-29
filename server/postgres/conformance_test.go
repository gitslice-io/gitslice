package postgres

import (
	"encoding/base64"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/secretbox"
	"gitslice.io/gitslice/server/storage/storagetest"
)

func TestPostgresStorageConformance(t *testing.T) {
	t.Parallel()
	storagetest.RunContractSuite(t, func(t *testing.T) storagetest.Fixture {
		_, store, objectStore := newPostgresTestStoreWithObjects(t)
		box, err := secretbox.New(base64.StdEncoding.EncodeToString(make([]byte, 32)))
		if err != nil {
			t.Fatalf("secretbox.New: %v", err)
		}
		store.SetSecretsBox(box)
		backend := store.Backend()
		return storagetest.Fixture{
			Auth:        backend.Auth(),
			Blobs:       backend.Blobs(),
			Changesets:  backend.Changesets(),
			Derived:     backend.Changesets(),
			Repository:  backend.Repository(),
			Slices:      backend.Slices(),
			Runners:     backend.Runners(),
			Workflows:   backend.Workflows(),
			Coordinator: backend.Coordinator(),
			NewLimiter:  backend.NewRateLimiter,
			Objects:     objectStore,
			AccountSlug: "acme",
			AuthorID:    "user_alice",
			ReviewerID:  "user_bob",
			SliceID:     "slice_acme_payment",
			SliceRef:    &corev1.SliceRef{Account: "acme", Slice: "payment"},
			PathPrefix:  "/acme/payment",
		}
	})
}

package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/service"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestConnectMountsPublicRepoImageRoute(t *testing.T) {
	mem := memory.New()
	mem.AddAccount("user_alice", "sunny")
	mem.PutSlice(&corev1.SliceRef{Account: "sunny", Slice: "neo"}, []string{"/sunny/neo"}, "public")
	mem.PutSlice(&corev1.SliceRef{Account: "sunny", Slice: "secret"}, []string{"/sunny/secret"}, "private")

	pubData := []byte("png-data")
	pubHash := objectid.RawContentHash(pubData)
	mem.PutObject(objectstore.BlobKey(pubHash), pubData)
	privData := []byte("priv-png")
	privHash := objectid.RawContentHash(privData)
	mem.PutObject(objectstore.BlobKey(privHash), privData)
	mem.PutCommitWithFiles("sha256:1234", []storage.FileEntry{
		{
			Path:        "/sunny/neo/logo.png",
			BlobID:      objectid.BlobID(pubData),
			ContentHash: pubHash,
			Mode:        0o100644,
			Size:        int64(len(pubData)),
		},
		{
			Path:        "/sunny/secret/logo.png",
			BlobID:      objectid.BlobID(privData),
			ContentHash: privHash,
			Mode:        0o100644,
			Size:        int64(len(privData)),
		},
	}, []string{"/sunny/neo/logo.png", "/sunny/secret/logo.png"})

	handlers := service.New(service.Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Runners:     mem.Runners,
		Workflows:     mem.Workflows,
	}, mem.Objects, nil)

	httpHandler := NewPrincipalConnectHandler(mem.Auth.AuthenticateToken, handlers)

	pubRec := httptest.NewRecorder()
	httpHandler.ServeHTTP(pubRec, httptest.NewRequest(http.MethodGet, "/repo-images/sunny/neo/sha256:1234/sunny/neo/logo.png", nil))
	if pubRec.Code != http.StatusOK || pubRec.Header().Get("Content-Type") != "image/png" || pubRec.Body.String() != "png-data" {
		t.Fatalf("GET public repo image = (%d, %q, %q)", pubRec.Code, pubRec.Header().Get("Content-Type"), pubRec.Body.String())
	}

	privRec := httptest.NewRecorder()
	httpHandler.ServeHTTP(privRec, httptest.NewRequest(http.MethodGet, "/repo-images/sunny/secret/sha256:1234/sunny/secret/logo.png", nil))
	if privRec.Code != http.StatusNotFound {
		t.Fatalf("GET private repo image = %d, want 404", privRec.Code)
	}
}

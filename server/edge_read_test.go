package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"gitslice.io/gitslice/contracts/edgeclient"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/edgefetch"
	"gitslice.io/gitslice/server/service"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

type presigningObjectStore struct {
	service.ObjectStore
	presignFn func(ctx context.Context, key string, ttl time.Duration) (string, bool, error)
}

func (p *presigningObjectStore) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, bool, error) {
	if p.presignFn == nil {
		return "", false, nil
	}
	return p.presignFn(ctx, key, ttl)
}

type rootTreeRepoOverride struct {
	storage.RepositoryStore
	commitRoots map[string]string
}

func (r *rootTreeRepoOverride) RootTreeForCommit(ctx context.Context, commitID string) (string, error) {
	if root, ok := r.commitRoots[commitID]; ok {
		return root, nil
	}
	return r.RepositoryStore.RootTreeForCommit(ctx, commitID)
}

type edgeTestFixture struct {
	mem         *memory.Stores
	store       service.ObjectStore
	handler     http.Handler
	tokenKey    []byte
	now         time.Time
	aliceToken  string
	bobToken    string
	neoSlice    *corev1.Slice
	secretSlice *corev1.Slice
	neoBlobData []byte
	neoBlobHash string
	neoBigData  []byte
	neoBigHash  string
	secBlobData []byte
	secBlobHash string
	commitID    string
	rootTreeID  string
	acctTreeID  string
	neoTreeID   string
	neoSubTree  string
	secTreeID   string
}

func newEdgeTestFixture(t *testing.T, wrapStore func(service.ObjectStore) service.ObjectStore) *edgeTestFixture {
	t.Helper()
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "sunny")
	mem.AddAccount("user_bob", "other")

	aliceToken, _, err := mem.Auth.CreateSession(ctx, "user_alice", time.Hour)
	if err != nil {
		t.Fatalf("create alice session: %v", err)
	}
	bobToken, _, err := mem.Auth.CreateSession(ctx, "user_bob", time.Hour)
	if err != nil {
		t.Fatalf("create bob session: %v", err)
	}

	neoSlice := mem.PutSlice(&corev1.SliceRef{Account: "sunny", Slice: "neo"}, []string{"/sunny/neo"}, "public")
	secretSlice := mem.PutSlice(&corev1.SliceRef{Account: "sunny", Slice: "secret"}, []string{"/sunny/secret"}, "private")

	neoBlobData := []byte("hello from neo slice")
	neoBlobHash := objectid.RawContentHash(neoBlobData)
	neoBigData := bytes.Repeat([]byte("compressible-edge-payload-line\n"), 64)
	neoBigHash := objectid.RawContentHash(neoBigData)
	secBlobData := []byte("top-secret-private-slice-data")
	secBlobHash := objectid.RawContentHash(secBlobData)

	mem.PutObject(objectstore.BlobKey(neoBlobHash), neoBlobData)
	mem.PutObject(objectstore.BlobKey(neoBigHash), neoBigData)
	mem.PutObject(objectstore.BlobKey(secBlobHash), secBlobData)

	// Build real treestore nodes in mem.Objects so GET /v1/objects/trees/{tree_id}
	// exercises authentic gitslice.tree.v1 JSON objects and strict subtree scoping.
	ts := treestore.New(mem.Objects)
	rootTreeID, err := ts.ApplyEdits(ctx, treestore.EmptyRootID(), []treestore.FileEdit{
		{
			Op:   "upsert",
			Path: "/sunny/neo/readme.txt",
			File: &treestore.FileEntry{
				Path:        "/sunny/neo/readme.txt",
				BlobID:      objectid.BlobID(neoBlobData),
				ContentHash: neoBlobHash,
				Mode:        0o100644,
				Size:        int64(len(neoBlobData)),
			},
		},
		{
			Op:   "upsert",
			Path: "/sunny/neo/sub/large.txt",
			File: &treestore.FileEntry{
				Path:        "/sunny/neo/sub/large.txt",
				BlobID:      objectid.BlobID(neoBigData),
				ContentHash: neoBigHash,
				Mode:        0o100644,
				Size:        int64(len(neoBigData)),
			},
		},
		{
			Op:   "upsert",
			Path: "/sunny/secret/creds.txt",
			File: &treestore.FileEntry{
				Path:        "/sunny/secret/creds.txt",
				BlobID:      objectid.BlobID(secBlobData),
				ContentHash: secBlobHash,
				Mode:        0o100644,
				Size:        int64(len(secBlobData)),
			},
		},
	})
	if err != nil {
		t.Fatalf("build treestore: %v", err)
	}

	acctEntry, err := ts.GetEntry(ctx, rootTreeID, "/sunny")
	if err != nil {
		t.Fatalf("get /sunny tree: %v", err)
	}
	neoEntry, err := ts.GetEntry(ctx, rootTreeID, "/sunny/neo")
	if err != nil {
		t.Fatalf("get /sunny/neo tree: %v", err)
	}
	neoSubEntry, err := ts.GetEntry(ctx, rootTreeID, "/sunny/neo/sub")
	if err != nil {
		t.Fatalf("get /sunny/neo/sub tree: %v", err)
	}
	secEntry, err := ts.GetEntry(ctx, rootTreeID, "/sunny/secret")
	if err != nil {
		t.Fatalf("get /sunny/secret tree: %v", err)
	}

	commitID := "sha256:" + strings.Repeat("a", 64)
	mem.PutCommitWithFiles(commitID, []storage.FileEntry{
		{Path: "/sunny/neo/readme.txt", BlobID: objectid.BlobID(neoBlobData), ContentHash: neoBlobHash, Mode: 0o100644, Size: int64(len(neoBlobData))},
		{Path: "/sunny/neo/sub/large.txt", BlobID: objectid.BlobID(neoBigData), ContentHash: neoBigHash, Mode: 0o100644, Size: int64(len(neoBigData))},
		{Path: "/sunny/secret/creds.txt", BlobID: objectid.BlobID(secBlobData), ContentHash: secBlobHash, Mode: 0o100644, Size: int64(len(secBlobData))},
	}, []string{"/sunny/neo/readme.txt", "/sunny/neo/sub/large.txt", "/sunny/secret/creds.txt"})
	repoStore := &rootTreeRepoOverride{
		RepositoryStore: mem.Repository,
		commitRoots:     map[string]string{commitID: rootTreeID},
	}

	var objStore service.ObjectStore = mem.Objects
	if wrapStore != nil {
		objStore = wrapStore(objStore)
	}

	f := &edgeTestFixture{
		mem:         mem,
		store:       objStore,
		tokenKey:    service.DeriveEdgeTokenKey("test-master-secret-key-for-edge-read"),
		now:         time.Date(2026, 12, 4, 2, 0, 0, 0, time.UTC),
		aliceToken:  aliceToken,
		bobToken:    bobToken,
		neoSlice:    neoSlice,
		secretSlice: secretSlice,
		neoBlobData: neoBlobData,
		neoBlobHash: neoBlobHash,
		neoBigData:  neoBigData,
		neoBigHash:  neoBigHash,
		secBlobData: secBlobData,
		secBlobHash: secBlobHash,
		commitID:    commitID,
		rootTreeID:  rootTreeID,
		acctTreeID:  acctEntry.TreeID,
		neoTreeID:   neoEntry.TreeID,
		neoSubTree:  neoSubEntry.TreeID,
		secTreeID:   secEntry.TreeID,
	}
	f.handler = NewEdgeReadHandler(EdgeReadHandlerConfig{
		ResolvePrincipal: mem.Auth.AuthenticateToken,
		Auth:             mem.Auth,
		Blobs:            mem.Blobs,
		Repository:       repoStore,
		Slices:           mem.Slices,
		ObjectStore:      objStore,
		TokenKey:         f.tokenKey,
		Now:              func() time.Time { return f.now },
	})
	return f
}

func (f *edgeTestFixture) mintToken(t *testing.T, bearer string, reqBody service.EdgeTokenMintRequest) (int, service.EdgeTokenMintResponse) {
	t.Helper()
	raw, err := json.Marshal(reqBody)
	if err != nil {
		t.Fatalf("marshal mint req: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/objects/token", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	var resp service.EdgeTokenMintResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode mint resp: %v (body=%s)", err, rec.Body.String())
		}
	}
	return rec.Code, resp
}

func TestEdgeReadTokens_MintVerifyFailClosed(t *testing.T) {
	now := time.Date(2026, 12, 4, 2, 0, 0, 0, time.UTC)
	key := service.DeriveEdgeTokenKey("my-secrets-key")

	// Fail closed with missing key.
	if _, _, err := service.MintReadToken(nil, service.EdgeReadClaims{Account: "sunny", SliceID: "slc_1"}, now); err != service.ErrEdgeTokenKeyMissing {
		t.Fatalf("MintReadToken(nil key) err = %v, want ErrEdgeTokenKeyMissing", err)
	}
	if _, err := service.VerifyReadToken(nil, "gse1.abc.def", now); err != service.ErrEdgeTokenKeyMissing {
		t.Fatalf("VerifyReadToken(nil key) err = %v, want ErrEdgeTokenKeyMissing", err)
	}
	if service.DeriveEdgeTokenKey("   ") != nil {
		t.Fatalf("DeriveEdgeTokenKey(blank) should return nil")
	}

	tok, signed, err := service.MintReadToken(key, service.EdgeReadClaims{
		SubjectID: "user_alice",
		Account:   "sunny",
		Slice:     "neo",
		SliceID:   "slc_neo",
		Kind:      service.EdgeObjectKindBlobs,
		ExpiresAt: now.Add(5 * time.Minute).Unix(),
	}, now)
	if err != nil {
		t.Fatalf("MintReadToken: %v", err)
	}
	if !strings.HasPrefix(tok, "gse1.") {
		t.Fatalf("unexpected token prefix: %q", tok)
	}
	if signed.Kind != service.EdgeObjectKindBlobs {
		t.Fatalf("kind = %q, want blobs", signed.Kind)
	}

	got, err := service.VerifyReadToken(key, tok, now.Add(4*time.Minute))
	if err != nil {
		t.Fatalf("VerifyReadToken: %v", err)
	}
	if got.SliceID != "slc_neo" || got.SubjectID != "user_alice" || got.Kind != service.EdgeObjectKindBlobs {
		t.Fatalf("unexpected claims: %+v", got)
	}

	// Expired token must fail.
	if _, err := service.VerifyReadToken(key, tok, now.Add(5*time.Minute)); err != service.ErrEdgeTokenExpired {
		t.Fatalf("VerifyReadToken(expired) err = %v, want ErrEdgeTokenExpired", err)
	}

	// Tampered signature must fail.
	tampered := tok[:len(tok)-1] + "A"
	if tampered == tok {
		tampered = tok[:len(tok)-1] + "B"
	}
	if _, err := service.VerifyReadToken(key, tampered, now); err != service.ErrEdgeTokenInvalid {
		t.Fatalf("VerifyReadToken(tampered) err = %v, want ErrEdgeTokenInvalid", err)
	}

	// Wrong key must fail.
	otherKey := service.DeriveEdgeTokenKey("other-secrets-key")
	if _, err := service.VerifyReadToken(otherKey, tok, now); err != service.ErrEdgeTokenInvalid {
		t.Fatalf("VerifyReadToken(wrong key) err = %v, want ErrEdgeTokenInvalid", err)
	}

	// TTL > max must fail.
	if _, _, err := service.MintReadToken(key, service.EdgeReadClaims{
		Account:   "sunny",
		SliceID:   "slc_neo",
		ExpiresAt: now.Add(2 * time.Hour).Unix(),
	}, now); err == nil {
		t.Fatalf("expected error for TTL exceeding max")
	}
}

func TestEdgeRead_MintEndpointAuthAndScoping(t *testing.T) {
	f := newEdgeTestFixture(t, nil)

	// Unauthenticated -> 401.
	code, _ := f.mintToken(t, "", service.EdgeTokenMintRequest{Account: "sunny", Slice: "neo"})
	if code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated mint = %d, want 401", code)
	}

	// Bob cannot mint for Alice's private slice -> 403.
	code, _ = f.mintToken(t, f.bobToken, service.EdgeTokenMintRequest{Account: "sunny", Slice: "secret"})
	if code != http.StatusForbidden {
		t.Fatalf("bob mint private slice = %d, want 403", code)
	}

	// Bob CAN mint for public slice -> 200.
	code, resp := f.mintToken(t, f.bobToken, service.EdgeTokenMintRequest{
		Account:    "sunny",
		Slice:      "neo",
		CommitID:   f.commitID,
		TTLSeconds: 99999, // should be clamped to MaxEdgeReadTokenTTL (900s)
	})
	if code != http.StatusOK {
		t.Fatalf("bob mint public slice = %d, want 200", code)
	}
	if resp.TTLSeconds != int(service.MaxEdgeReadTokenTTL/time.Second) {
		t.Fatalf("ttl_seconds = %d, want %d", resp.TTLSeconds, int(service.MaxEdgeReadTokenTTL/time.Second))
	}
	if resp.SliceID != f.neoSlice.Id || resp.Kind != service.EdgeObjectKindAll {
		t.Fatalf("unexpected mint response: %+v", resp)
	}

	// Bob cannot smuggle secret slice's blob into allowed_objects when minting for neo -> 403.
	code, _ = f.mintToken(t, f.bobToken, service.EdgeTokenMintRequest{
		Account:        "sunny",
		Slice:          "neo",
		Kind:           service.EdgeObjectKindBlobs,
		AllowedObjects: []string{f.secBlobHash},
	})
	if code != http.StatusForbidden {
		t.Fatalf("mint with unauthorized allowed_objects = %d, want 403", code)
	}

	// Missing signing key fails closed with 503.
	noKeyHandler := NewEdgeReadHandler(EdgeReadHandlerConfig{
		ResolvePrincipal: f.mem.Auth.AuthenticateToken,
		Auth:             f.mem.Auth,
		Blobs:            f.mem.Blobs,
		Repository:       f.mem.Repository,
		Slices:           f.mem.Slices,
		ObjectStore:      f.store,
		TokenKey:         nil,
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/objects/token", strings.NewReader(`{"account":"sunny","slice":"neo"}`))
	req.Header.Set("Authorization", "Bearer "+f.aliceToken)
	rec := httptest.NewRecorder()
	noKeyHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing key mint = %d, want 503", rec.Code)
	}
}

func TestEdgeRead_SingleBlobHeadersCompressionRedirectAndIsolation(t *testing.T) {
	var presignCalledWith string
	allowPresign := true
	f := newEdgeTestFixture(t, func(base service.ObjectStore) service.ObjectStore {
		return &presigningObjectStore{
			ObjectStore: base,
			presignFn: func(ctx context.Context, key string, ttl time.Duration) (string, bool, error) {
				presignCalledWith = key
				if !allowPresign {
					return "", false, nil
				}
				return "https://r2.example.invalid/presigned/" + key + "?sig=ok", true, nil
			},
		}
	})

	code, neoTok := f.mintToken(t, f.bobToken, service.EdgeTokenMintRequest{
		Account:  "sunny",
		Slice:    "neo",
		CommitID: f.commitID,
	})
	if code != http.StatusOK {
		t.Fatalf("mint neo token = %d", code)
	}

	// 1. Raw GET returns immutable cache headers + ETag + Content-Length.
	req := httptest.NewRequest(http.MethodGet, "/v1/objects/blobs/"+f.neoBlobHash, nil)
	req.Header.Set("Authorization", "Bearer "+neoTok.Token)
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET neo blob = %d, body=%s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), f.neoBlobData) {
		t.Fatalf("body mismatch: got %q, want %q", rec.Body.String(), string(f.neoBlobData))
	}
	if got := rec.Header().Get("Cache-Control"); got != "private, max-age=31536000, immutable" {
		t.Fatalf("Cache-Control = %q", got)
	}
	if got := rec.Header().Get("ETag"); got != `"`+f.neoBlobHash+`"` {
		t.Fatalf("ETag = %q", got)
	}
	if got := strings.Join(rec.Header().Values("Vary"), ", "); got != "Authorization, X-Gitslice-Edge-Token, Accept-Encoding" {
		t.Fatalf("Vary = %q", got)
	}
	if got := rec.Header().Get("Content-Length"); got != "20" {
		t.Fatalf("Content-Length = %q, want 20", got)
	}

	// 2. If-None-Match returns 304.
	req304 := httptest.NewRequest(http.MethodGet, "/v1/objects/blobs/"+f.neoBlobHash, nil)
	req304.Header.Set("Authorization", "Bearer "+neoTok.Token)
	req304.Header.Set("If-None-Match", `"`+f.neoBlobHash+`"`)
	rec304 := httptest.NewRecorder()
	f.handler.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match = %d, want 304", rec304.Code)
	}

	// 3. Zstd compression for compressible blob.
	reqZstd := httptest.NewRequest(http.MethodGet, "/v1/objects/blobs/"+f.neoBigHash, nil)
	reqZstd.Header.Set("Authorization", "Bearer "+neoTok.Token)
	reqZstd.Header.Set("Accept-Encoding", "gzip, zstd")
	recZstd := httptest.NewRecorder()
	f.handler.ServeHTTP(recZstd, reqZstd)
	if recZstd.Code != http.StatusOK || recZstd.Header().Get("Content-Encoding") != "zstd" {
		t.Fatalf("zstd GET = (%d, %q)", recZstd.Code, recZstd.Header().Get("Content-Encoding"))
	}
	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatalf("zstd.NewReader: %v", err)
	}
	defer dec.Close()
	plainZstd, err := dec.DecodeAll(recZstd.Body.Bytes(), nil)
	if err != nil || !bytes.Equal(plainZstd, f.neoBigData) {
		t.Fatalf("zstd decode mismatch: err=%v len=%d", err, len(plainZstd))
	}

	// 4. Gzip compression when zstd is excluded via q=0.
	reqGzip := httptest.NewRequest(http.MethodGet, "/v1/objects/blobs/"+f.neoBigHash, nil)
	reqGzip.Header.Set("Authorization", "Bearer "+neoTok.Token)
	reqGzip.Header.Set("Accept-Encoding", "zstd;q=0, gzip")
	recGzip := httptest.NewRecorder()
	f.handler.ServeHTTP(recGzip, reqGzip)
	if recGzip.Code != http.StatusOK || recGzip.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip GET = (%d, %q)", recGzip.Code, recGzip.Header().Get("Content-Encoding"))
	}
	gr, err := gzip.NewReader(recGzip.Body)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	plainGzip, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil || !bytes.Equal(plainGzip, f.neoBigData) {
		t.Fatalf("gzip decode mismatch: err=%v len=%d", err, len(plainGzip))
	}

	// 5. ?redirect=1 emits 307 Temporary Redirect when Presigner succeeds.
	reqRedir := httptest.NewRequest(http.MethodGet, "/v1/objects/blobs/"+f.neoBlobHash+"?redirect=1", nil)
	reqRedir.Header.Set("Authorization", "Bearer "+neoTok.Token)
	recRedir := httptest.NewRecorder()
	f.handler.ServeHTTP(recRedir, reqRedir)
	if recRedir.Code != http.StatusTemporaryRedirect {
		t.Fatalf("redirect GET = %d, want 307", recRedir.Code)
	}
	if !strings.HasPrefix(recRedir.Header().Get("Location"), "https://r2.example.invalid/presigned/blobs/sha256/") {
		t.Fatalf("unexpected redirect Location: %q", recRedir.Header().Get("Location"))
	}
	if presignCalledWith != objectstore.BlobKey(f.neoBlobHash) {
		t.Fatalf("presign key = %q, want %q", presignCalledWith, objectstore.BlobKey(f.neoBlobHash))
	}

	// 6. ?redirect=1 falls back to streaming when Presigner returns ok=false (e.g. packed blob).
	allowPresign = false
	reqFallback := httptest.NewRequest(http.MethodGet, "/v1/objects/blobs/"+f.neoBlobHash+"?redirect=1", nil)
	reqFallback.Header.Set("Authorization", "Bearer "+neoTok.Token)
	recFallback := httptest.NewRecorder()
	f.handler.ServeHTTP(recFallback, reqFallback)
	if recFallback.Code != http.StatusOK || !bytes.Equal(recFallback.Body.Bytes(), f.neoBlobData) {
		t.Fatalf("presign fallback = (%d, %q)", recFallback.Code, recFallback.Body.String())
	}

	// 7. Cross-slice isolation: neo token MUST NOT read private secret slice's blob!
	reqPriv := httptest.NewRequest(http.MethodGet, "/v1/objects/blobs/"+f.secBlobHash, nil)
	reqPriv.Header.Set("Authorization", "Bearer "+neoTok.Token)
	recPriv := httptest.NewRecorder()
	f.handler.ServeHTTP(recPriv, reqPriv)
	if recPriv.Code != http.StatusForbidden {
		t.Fatalf("cross-slice blob read = %d, want 403", recPriv.Code)
	}

	// 8. Wrong kind: trees-only token rejected on blobs endpoint.
	code, treeOnlyTok := f.mintToken(t, f.bobToken, service.EdgeTokenMintRequest{
		Account: "sunny",
		Slice:   "neo",
		Kind:    service.EdgeObjectKindTrees,
	})
	if code != http.StatusOK {
		t.Fatalf("mint trees-only token = %d", code)
	}
	reqWrongKind := httptest.NewRequest(http.MethodGet, "/v1/objects/blobs/"+f.neoBlobHash, nil)
	reqWrongKind.Header.Set("Authorization", "Bearer "+treeOnlyTok.Token)
	recWrongKind := httptest.NewRecorder()
	f.handler.ServeHTTP(recWrongKind, reqWrongKind)
	if recWrongKind.Code != http.StatusForbidden {
		t.Fatalf("trees-only token on blob = %d, want 403", recWrongKind.Code)
	}

	// 9. Malformed blob_id rejected with 400.
	for _, bad := range []string{
		"not-a-hash",
		"sha256:short",
		"sha256:" + strings.Repeat("A", 64), // uppercase rejected
		"sha256:../etc/passwd",
		"sha256:%2f" + strings.Repeat("a", 61),
	} {
		reqBad := httptest.NewRequest(http.MethodGet, "/v1/objects/blobs/"+bad, nil)
		reqBad.Header.Set("Authorization", "Bearer "+neoTok.Token)
		recBad := httptest.NewRecorder()
		f.handler.ServeHTTP(recBad, reqBad)
		if recBad.Code != http.StatusBadRequest {
			t.Fatalf("bad blob_id %q = %d, want 400", bad, recBad.Code)
		}
	}

	// 10. Expired token rejected with 401.
	f.now = f.now.Add(20 * time.Minute)
	reqExp := httptest.NewRequest(http.MethodGet, "/v1/objects/blobs/"+f.neoBlobHash, nil)
	reqExp.Header.Set("Authorization", "Bearer "+neoTok.Token)
	recExp := httptest.NewRecorder()
	f.handler.ServeHTTP(recExp, reqExp)
	if recExp.Code != http.StatusUnauthorized {
		t.Fatalf("expired token = %d, want 401", recExp.Code)
	}
}

func TestEdgeRead_TreesStrictSubtreeIsolation(t *testing.T) {
	f := newEdgeTestFixture(t, nil)

	code, neoTok := f.mintToken(t, f.bobToken, service.EdgeTokenMintRequest{
		Account:  "sunny",
		Slice:    "neo",
		CommitID: f.commitID,
		Kind:     service.EdgeObjectKindTrees,
	})
	if code != http.StatusOK {
		t.Fatalf("mint neo tree token = %d", code)
	}

	// Authorized: /sunny/neo and /sunny/neo/sub tree nodes.
	for _, tid := range []string{f.neoTreeID, f.neoSubTree} {
		req := httptest.NewRequest(http.MethodGet, "/v1/objects/trees/"+tid, nil)
		req.Header.Set("Authorization", "Bearer "+neoTok.Token)
		rec := httptest.NewRecorder()
		f.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET allowed tree %s = %d, body=%s", tid, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != "private, max-age=31536000, immutable" {
			t.Fatalf("Cache-Control = %q", got)
		}
		var node treestore.Node
		if err := json.Unmarshal(rec.Body.Bytes(), &node); err != nil {
			t.Fatalf("unmarshal tree json: %v", err)
		}
		if node.Version != "gitslice.tree.v1" || len(node.Entries) == 0 {
			t.Fatalf("unexpected tree node: %+v", node)
		}
	}

	// Forbidden: private sibling /sunny/secret, parent /sunny, and global root /.
	for label, tid := range map[string]string{
		"private-sibling": f.secTreeID,
		"parent-account":  f.acctTreeID,
		"global-root":     f.rootTreeID,
	} {
		req := httptest.NewRequest(http.MethodGet, "/v1/objects/trees/"+tid, nil)
		req.Header.Set("Authorization", "Bearer "+neoTok.Token)
		rec := httptest.NewRecorder()
		f.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("GET %s tree (%s) with neo token = %d, want 403", label, tid, rec.Code)
		}
	}
}

func TestEdgeRead_BatchBlobsAndTrees_JSONBinaryAndCaps(t *testing.T) {
	f := newEdgeTestFixture(t, nil)

	code, neoTok := f.mintToken(t, f.bobToken, service.EdgeTokenMintRequest{
		Account:  "sunny",
		Slice:    "neo",
		CommitID: f.commitID,
	})
	if code != http.StatusOK {
		t.Fatalf("mint neo token = %d", code)
	}

	// 1. JSON blobs:batch with zstd compression.
	body, _ := json.Marshal(map[string]any{"ids": []string{f.neoBlobHash, f.neoBigHash, f.neoBlobHash}})
	req := httptest.NewRequest(http.MethodPost, "/v1/objects/blobs:batch", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+neoTok.Token)
	req.Header.Set("Accept-Encoding", "zstd")
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST blobs:batch JSON = %d, body=%s", rec.Code, rec.Body.String())
	}
	rawResp := rec.Body.Bytes()
	if rec.Header().Get("Content-Encoding") == "zstd" {
		dec, err := zstd.NewReader(nil)
		if err != nil {
			t.Fatalf("zstd reader: %v", err)
		}
		rawResp, err = dec.DecodeAll(rawResp, nil)
		dec.Close()
		if err != nil {
			t.Fatalf("zstd decode: %v", err)
		}
	}
	var blobResp edgeBatchBlobsResponse
	if err := json.Unmarshal(rawResp, &blobResp); err != nil {
		t.Fatalf("unmarshal blobs:batch: %v", err)
	}
	if len(blobResp.Objects) != 2 {
		t.Fatalf("expected 2 deduplicated objects, got %d", len(blobResp.Objects))
	}
	got0, _ := base64.StdEncoding.DecodeString(blobResp.Objects[0].DataBase64)
	got1, _ := base64.StdEncoding.DecodeString(blobResp.Objects[1].DataBase64)
	if !bytes.Equal(got0, f.neoBlobData) || !bytes.Equal(got1, f.neoBigData) {
		t.Fatalf("batch blob payloads mismatch")
	}

	// 2. Binary GSB1 blobs:batch with zstd compression.
	reqBin := httptest.NewRequest(http.MethodPost, "/v1/objects/blobs:batch", bytes.NewReader(body))
	reqBin.Header.Set("Authorization", "Bearer "+neoTok.Token)
	reqBin.Header.Set("Accept", edgeBatchBinaryMIME)
	reqBin.Header.Set("Accept-Encoding", "zstd")
	recBin := httptest.NewRecorder()
	f.handler.ServeHTTP(recBin, reqBin)
	if recBin.Code != http.StatusOK || recBin.Header().Get("Content-Type") != edgeBatchBinaryMIME {
		t.Fatalf("POST blobs:batch binary = (%d, %q)", recBin.Code, recBin.Header().Get("Content-Type"))
	}
	binBytes := recBin.Body.Bytes()
	if recBin.Header().Get("Content-Encoding") == "zstd" {
		dec, _ := zstd.NewReader(nil)
		var err error
		binBytes, err = dec.DecodeAll(binBytes, nil)
		dec.Close()
		if err != nil {
			t.Fatalf("zstd decode binary batch: %v", err)
		}
	}
	if string(binBytes[:4]) != edgeBatchBinaryMagic {
		t.Fatalf("bad GSB1 magic: %q", string(binBytes[:4]))
	}
	count := binary.BigEndian.Uint32(binBytes[4:8])
	if count != 2 {
		t.Fatalf("GSB1 count = %d, want 2", count)
	}

	// 3. JSON trees:batch.
	treeBody, _ := json.Marshal(map[string]any{"ids": []string{f.neoTreeID, f.neoSubTree}})
	reqTree := httptest.NewRequest(http.MethodPost, "/v1/objects/trees:batch", bytes.NewReader(treeBody))
	reqTree.Header.Set("Authorization", "Bearer "+neoTok.Token)
	recTree := httptest.NewRecorder()
	f.handler.ServeHTTP(recTree, reqTree)
	if recTree.Code != http.StatusOK {
		t.Fatalf("POST trees:batch = %d, body=%s", recTree.Code, recTree.Body.String())
	}
	var treeResp edgeBatchTreesResponse
	if err := json.Unmarshal(recTree.Body.Bytes(), &treeResp); err != nil {
		t.Fatalf("unmarshal trees:batch: %v", err)
	}
	if len(treeResp.Objects) != 2 || !treeResp.Objects[0].Found || !treeResp.Objects[1].Found {
		t.Fatalf("unexpected trees:batch response: %+v", treeResp)
	}

	// 4. Batch containing any unauthorized private object fails closed with 403.
	mixedBody, _ := json.Marshal(map[string]any{"ids": []string{f.neoBlobHash, f.secBlobHash}})
	reqMixed := httptest.NewRequest(http.MethodPost, "/v1/objects/blobs:batch", bytes.NewReader(mixedBody))
	reqMixed.Header.Set("Authorization", "Bearer "+neoTok.Token)
	recMixed := httptest.NewRecorder()
	f.handler.ServeHTTP(recMixed, reqMixed)
	if recMixed.Code != http.StatusForbidden {
		t.Fatalf("mixed unauthorized batch = %d, want 403", recMixed.Code)
	}

	// 5. Enforce max items & max bytes caps.
	cappedHandler := NewEdgeReadHandler(EdgeReadHandlerConfig{
		ResolvePrincipal: f.mem.Auth.AuthenticateToken,
		Auth:             f.mem.Auth,
		Blobs:            f.mem.Blobs,
		Repository:       f.mem.Repository,
		Slices:           f.mem.Slices,
		ObjectStore:      f.store,
		TokenKey:         f.tokenKey,
		Now:              func() time.Time { return f.now },
		MaxBatchItems:    1,
		MaxBatchBytes:    100,
	})
	reqTooMany := httptest.NewRequest(http.MethodPost, "/v1/objects/blobs:batch", bytes.NewReader(body))
	reqTooMany.Header.Set("Authorization", "Bearer "+neoTok.Token)
	recTooMany := httptest.NewRecorder()
	cappedHandler.ServeHTTP(recTooMany, reqTooMany)
	if recTooMany.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("too many batch items = %d, want 413", recTooMany.Code)
	}

	bigOnly, _ := json.Marshal(map[string]any{"ids": []string{f.neoBigHash}})
	reqTooBig := httptest.NewRequest(http.MethodPost, "/v1/objects/blobs:batch", bytes.NewReader(bigOnly))
	reqTooBig.Header.Set("Authorization", "Bearer "+neoTok.Token)
	recTooBig := httptest.NewRecorder()
	cappedHandler.ServeHTTP(recTooBig, reqTooBig)
	if recTooBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("batch bytes exceeded = %d, want 413", recTooBig.Code)
	}
}

func TestMountEdgeReadRoutes(t *testing.T) {
	baseCalled := false
	edgeCalled := false
	base := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		baseCalled = true
		w.WriteHeader(http.StatusOK)
	})
	edge := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		edgeCalled = true
		w.WriteHeader(http.StatusTeapot)
	})
	wrapped := mountEdgeReadRoutes(base, edge)

	rec1 := httptest.NewRecorder()
	wrapped.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if !baseCalled || edgeCalled || rec1.Code != http.StatusOK {
		t.Fatalf("non-edge route misrouted: base=%v edge=%v code=%d", baseCalled, edgeCalled, rec1.Code)
	}

	rec2 := httptest.NewRecorder()
	wrapped.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/objects/token", nil))
	if !edgeCalled || rec2.Code != http.StatusTeapot {
		t.Fatalf("edge route misrouted: edge=%v code=%d", edgeCalled, rec2.Code)
	}
}

func TestEdgeRead_EndToEndWithEdgeFetchClient(t *testing.T) {
	f := newEdgeTestFixture(t, nil)
	srv := httptest.NewServer(f.handler)
	defer srv.Close()

	client, err := edgefetch.New(edgefetch.Config{
		EdgeBaseURL: srv.URL,
		AuthToken:   f.bobToken,
		Account:     "sunny",
		Slice:       "neo",
		CommitID:    f.commitID,
		Now:         func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatalf("edgefetch.New: %v", err)
	}

	// Single blob (zstd-compressed on wire, SHA-256 verified by client).
	gotBig, err := client.GetBlob(context.Background(), f.neoBigHash)
	if err != nil || !bytes.Equal(gotBig, f.neoBigData) {
		t.Fatalf("client.GetBlob(big) err=%v", err)
	}

	// Single tree (TreeID verified by client).
	node, _, err := client.GetTree(context.Background(), f.neoTreeID)
	if err != nil || node.Version != "gitslice.tree.v1" || len(node.Entries) == 0 {
		t.Fatalf("client.GetTree err=%v node=%+v", err, node)
	}

	// Binary GSB1 batch blob fetch.
	blobs, missing, err := client.GetBlobsBatch(context.Background(), []string{f.neoBlobHash, f.neoBigHash})
	if err != nil || len(missing) != 0 || len(blobs) != 2 {
		t.Fatalf("client.GetBlobsBatch err=%v missing=%v len=%d", err, missing, len(blobs))
	}
	if !bytes.Equal(blobs[f.neoBlobHash], f.neoBlobData) || !bytes.Equal(blobs[f.neoBigHash], f.neoBigData) {
		t.Fatalf("batch blob payloads mismatch")
	}

	// Binary/JSON batch tree fetch.
	trees, missingTrees, err := client.GetTreesBatch(context.Background(), []string{f.neoTreeID, f.neoSubTree})
	if err != nil || len(missingTrees) != 0 || len(trees) != 2 {
		t.Fatalf("client.GetTreesBatch err=%v missing=%v len=%d", err, missingTrees, len(trees))
	}

	// Cross-slice isolation end-to-end: private secret blob & tree denied with 403 (not fallback).
	if _, err := client.GetBlob(context.Background(), f.secBlobHash); err == nil || edgefetch.ShouldFallback(err) {
		t.Fatalf("expected non-fallback 403 for private blob, got %v", err)
	}
	if _, _, err := client.GetTree(context.Background(), f.secTreeID); err == nil || edgefetch.ShouldFallback(err) {
		t.Fatalf("expected non-fallback 403 for private tree, got %v", err)
	}
}

func TestEdgeRead_PreservesCORSOriginInVaryHeader(t *testing.T) {
	f := newEdgeTestFixture(t, nil)
	code, neoTok := f.mintToken(t, f.bobToken, service.EdgeTokenMintRequest{
		Account:  "sunny",
		Slice:    "neo",
		CommitID: f.commitID,
	})
	if code != http.StatusOK {
		t.Fatalf("mint neo token = %d", code)
	}

	wrapped := withCORS(f.handler, "https://app.gitslice.dev")

	// Single blob GET under CORS must preserve both Origin and Accept-Encoding in Vary.
	req := httptest.NewRequest(http.MethodGet, "/v1/objects/blobs/"+f.neoBlobHash, nil)
	req.Header.Set("Origin", "https://app.gitslice.dev")
	req.Header.Set("Authorization", "Bearer "+neoTok.Token)
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET blob under CORS = %d", rec.Code)
	}
	vary := strings.Join(rec.Header().Values("Vary"), ", ")
	if !strings.Contains(vary, "Origin") || !strings.Contains(vary, "Accept-Encoding") {
		t.Fatalf("GET blob Vary = %q, want both Origin and Accept-Encoding", vary)
	}

	// Batch POST under CORS must also preserve both Origin and Accept-Encoding in Vary.
	batchBody, _ := json.Marshal(map[string]any{"ids": []string{f.neoBlobHash}})
	reqBatch := httptest.NewRequest(http.MethodPost, "/v1/objects/blobs:batch", bytes.NewReader(batchBody))
	reqBatch.Header.Set("Origin", "https://app.gitslice.dev")
	reqBatch.Header.Set("Authorization", "Bearer "+neoTok.Token)
	recBatch := httptest.NewRecorder()
	wrapped.ServeHTTP(recBatch, reqBatch)
	if recBatch.Code != http.StatusOK {
		t.Fatalf("POST blobs:batch under CORS = %d", recBatch.Code)
	}
	batchVary := strings.Join(recBatch.Header().Values("Vary"), ", ")
	if !strings.Contains(batchVary, "Origin") || !strings.Contains(batchVary, "Accept-Encoding") {
		t.Fatalf("POST blobs:batch Vary = %q, want both Origin and Accept-Encoding", batchVary)
	}
}

type memPackIndex struct {
	entries map[string]packed.Location
}

func (m *memPackIndex) Lookup(_ context.Context, key string) (packed.Location, bool, error) {
	loc, ok := m.entries[key]
	return loc, ok, nil
}

func (m *memPackIndex) RecordPack(_ context.Context, packKey string, entries []packed.IndexedEntry) error {
	if m.entries == nil {
		m.entries = make(map[string]packed.Location, len(entries))
	}
	for _, e := range entries {
		m.entries[e.ObjectKey] = packed.Location{
			PackKey:   packKey,
			Offset:    e.Offset,
			Length:    e.Length,
			Codec:     e.Codec,
			RawLength: e.RawLength,
		}
	}
	return nil
}

func (m *memPackIndex) DeleteKey(_ context.Context, key string) error {
	delete(m.entries, key)
	return nil
}

func TestEdgeRead_PackedObjectsReturnImmutableCacheHeadersAndStrongETag(t *testing.T) {
	ctx := context.Background()
	packIdx := &memPackIndex{}
	var packedStore *packed.Store

	f := newEdgeTestFixture(t, func(base service.ObjectStore) service.ObjectStore {
		ps := packed.New(base, packIdx).(*packed.Store)
		packedStore = ps
		return &presigningObjectStore{
			ObjectStore: ps,
			presignFn: func(ctx context.Context, key string, ttl time.Duration) (string, bool, error) {
				// Packed objects cannot be presigned as loose R2 objects.
				if _, ok := packIdx.entries[key]; ok {
					return "", false, nil
				}
				return "https://r2.example.invalid/presigned/" + key, true, nil
			},
		}
	})

	// Move neoBlob and neoTree from loose storage into a packfile so they are
	// served exclusively via packed.Store range-read unpacking.
	blobKey := objectstore.BlobKey(f.neoBlobHash)
	treeKey := treestore.Key(f.neoTreeID)
	treeRC, err := f.mem.Objects.Get(ctx, treeKey, 0, 0)
	if err != nil {
		t.Fatalf("read loose tree: %v", err)
	}
	treeBytes, err := io.ReadAll(treeRC)
	_ = treeRC.Close()
	if err != nil {
		t.Fatalf("readAll loose tree: %v", err)
	}

	if err := packedStore.PutPack(ctx, "packs/test-pack-001.gsp", map[string][]byte{
		blobKey: f.neoBlobData,
		treeKey: treeBytes,
	}); err != nil {
		t.Fatalf("PutPack: %v", err)
	}
	if err := f.mem.Objects.Delete(ctx, blobKey); err != nil {
		t.Fatalf("delete loose blob: %v", err)
	}
	if err := f.mem.Objects.Delete(ctx, treeKey); err != nil {
		t.Fatalf("delete loose tree: %v", err)
	}

	code, neoTok := f.mintToken(t, f.bobToken, service.EdgeTokenMintRequest{
		Account:  "sunny",
		Slice:    "neo",
		CommitID: f.commitID,
	})
	if code != http.StatusOK {
		t.Fatalf("mint neo token = %d", code)
	}

	// Packed blob GET (identity encoding, as sent by Cloudflare edge-cache worker).
	for _, target := range []string{
		"/v1/objects/blobs/" + f.neoBlobHash,
		"/v1/objects/blobs/" + f.neoBlobHash + "?redirect=1",
	} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Authorization", "Bearer "+neoTok.Token)
		req.Header.Set("Accept-Encoding", "identity")
		rec := httptest.NewRecorder()
		f.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, body=%s", target, rec.Code, rec.Body.String())
		}
		if !bytes.Equal(rec.Body.Bytes(), f.neoBlobData) {
			t.Fatalf("GET %s body mismatch", target)
		}
		if got := rec.Header().Get("Cache-Control"); got != "private, max-age=31536000, immutable" {
			t.Fatalf("GET %s Cache-Control = %q", target, got)
		}
		wantETag := `"` + f.neoBlobHash + `"`
		if got := rec.Header().Get("ETag"); got != wantETag || strings.HasPrefix(got, "W/") {
			t.Fatalf("GET %s ETag = %q, want strong %q", target, got, wantETag)
		}
		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("GET %s Content-Encoding = %q, want empty", target, got)
		}
	}

	// Packed tree GET (identity encoding, as sent by Cloudflare edge-cache worker).
	for _, target := range []string{
		"/v1/objects/trees/" + f.neoTreeID,
		"/v1/objects/trees/" + f.neoTreeID + "?redirect=1",
	} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Authorization", "Bearer "+neoTok.Token)
		req.Header.Set("Accept-Encoding", "identity")
		rec := httptest.NewRecorder()
		f.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, body=%s", target, rec.Code, rec.Body.String())
		}
		if !bytes.Equal(rec.Body.Bytes(), treeBytes) {
			t.Fatalf("GET %s body mismatch", target)
		}
		if got := rec.Header().Get("Cache-Control"); got != "private, max-age=31536000, immutable" {
			t.Fatalf("GET %s Cache-Control = %q", target, got)
		}
		wantETag := `"` + f.neoTreeID + `"`
		if got := rec.Header().Get("ETag"); got != wantETag || strings.HasPrefix(got, "W/") {
			t.Fatalf("GET %s ETag = %q, want strong %q", target, got, wantETag)
		}
		if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
			t.Fatalf("GET %s Content-Type = %q", target, got)
		}
	}
}

type rangePresigningObjectStore struct {
	service.ObjectStore
	presignFn      func(ctx context.Context, key string, ttl time.Duration) (string, bool, error)
	presignRangeFn func(ctx context.Context, key string, offset, length int64, ttl time.Duration) (string, bool, error)
}

func (p *rangePresigningObjectStore) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, bool, error) {
	if p.presignFn == nil {
		return "", false, nil
	}
	return p.presignFn(ctx, key, ttl)
}

func (p *rangePresigningObjectStore) PresignGetRange(ctx context.Context, key string, offset, length int64, ttl time.Duration) (string, bool, error) {
	if p.presignRangeFn == nil {
		return "", false, nil
	}
	return p.presignRangeFn(ctx, key, offset, length, ttl)
}

type fakePackedIndex struct {
	locations map[string]packed.Location
}

func (f *fakePackedIndex) Lookup(_ context.Context, objectKey string) (packed.Location, bool, error) {
	loc, ok := f.locations[objectKey]
	return loc, ok, nil
}

func (f *fakePackedIndex) RecordPack(_ context.Context, _ string, _ []packed.IndexedEntry) error {
	return nil
}

func (f *fakePackedIndex) DeleteKey(_ context.Context, key string) error {
	delete(f.locations, key)
	return nil
}

func TestEdgeRead_PresignRoutingRawStoreAndPackedIndex(t *testing.T) {
	f := newEdgeTestFixture(t, nil)
	code, neoTok := f.mintToken(t, f.bobToken, service.EdgeTokenMintRequest{
		Account:  "sunny",
		Slice:    "neo",
		CommitID: f.commitID,
	})
	if code != http.StatusOK {
		t.Fatalf("mint neo token = %d", code)
	}

	var gotKey string
	var gotRangeKey string
	var gotRangeOffset, gotRangeLength int64

	rawStore := &rangePresigningObjectStore{
		ObjectStore: f.mem.Objects,
		presignFn: func(_ context.Context, key string, _ time.Duration) (string, bool, error) {
			gotKey = key
			return "https://r2.example.invalid/loose/" + key, true, nil
		},
		presignRangeFn: func(_ context.Context, key string, offset, length int64, _ time.Duration) (string, bool, error) {
			gotRangeKey = key
			gotRangeOffset = offset
			gotRangeLength = length
			return "https://r2.example.invalid/range/" + key, true, nil
		},
	}
	idx := &fakePackedIndex{locations: map[string]packed.Location{}}
	// ObjectStore is plain mem.Objects (does NOT implement Presigner), while
	// RawObjectStore implements Presigner + RangePresigner.
	h := NewEdgeReadHandler(EdgeReadHandlerConfig{
		ResolvePrincipal: f.mem.Auth.AuthenticateToken,
		Auth:             f.mem.Auth,
		Blobs:            f.mem.Blobs,
		Repository:       f.mem.Repository,
		Slices:           f.mem.Slices,
		ObjectStore:      f.mem.Objects,
		RawObjectStore:   rawStore,
		PackedObjects:    idx,
		TokenKey:         f.tokenKey,
		Now:              func() time.Time { return f.now },
	})

	blobKey := objectstore.BlobKey(f.neoBlobHash)

	// 1. Loose object (!found in packed index) -> 307 via RawObjectStore.PresignGet.
	reqLoose := httptest.NewRequest(http.MethodGet, "/v1/objects/blobs/"+f.neoBlobHash+"?redirect=1", nil)
	reqLoose.Header.Set("Authorization", "Bearer "+neoTok.Token)
	recLoose := httptest.NewRecorder()
	h.ServeHTTP(recLoose, reqLoose)
	if recLoose.Code != http.StatusTemporaryRedirect {
		t.Fatalf("loose redirect status = %d, want 307", recLoose.Code)
	}
	if gotKey != blobKey || recLoose.Header().Get("Location") != "https://r2.example.invalid/loose/"+blobKey {
		t.Fatalf("loose presign gotKey=%q loc=%q", gotKey, recLoose.Header().Get("Location"))
	}

	// 2. Packed object with CodecRaw -> 307 via RawObjectStore.PresignGetRange.
	gotKey = ""
	idx.locations[blobKey] = packed.Location{
		PackKey: "packs/pack-001.pack",
		Offset:  128,
		Length:  int64(len(f.neoBlobData)),
		Codec:   packed.CodecRaw,
	}
	reqRaw := httptest.NewRequest(http.MethodGet, "/v1/objects/blobs/"+f.neoBlobHash+"?redirect=1", nil)
	reqRaw.Header.Set("Authorization", "Bearer "+neoTok.Token)
	recRaw := httptest.NewRecorder()
	h.ServeHTTP(recRaw, reqRaw)
	if recRaw.Code != http.StatusTemporaryRedirect {
		t.Fatalf("raw-packed redirect status = %d, want 307", recRaw.Code)
	}
	if gotKey != "" {
		t.Fatalf("expected PresignGetRange instead of PresignGet, gotKey=%q", gotKey)
	}
	if gotRangeKey != "packs/pack-001.pack" || gotRangeOffset != 128 || gotRangeLength != int64(len(f.neoBlobData)) {
		t.Fatalf("range presign args = (%q, %d, %d)", gotRangeKey, gotRangeOffset, gotRangeLength)
	}

	// 3. Packed object with zstd codec -> falls back to origin streaming with immutable cache headers.
	gotRangeKey = ""
	idx.locations[blobKey] = packed.Location{
		PackKey: "packs/pack-002.pack",
		Offset:  64,
		Length:  12,
		Codec:   "zstd",
	}
	reqZstd := httptest.NewRequest(http.MethodGet, "/v1/objects/blobs/"+f.neoBlobHash+"?redirect=1", nil)
	reqZstd.Header.Set("Authorization", "Bearer "+neoTok.Token)
	recZstd := httptest.NewRecorder()
	h.ServeHTTP(recZstd, reqZstd)
	if recZstd.Code != http.StatusOK || !bytes.Equal(recZstd.Body.Bytes(), f.neoBlobData) {
		t.Fatalf("zstd-packed fallback = (%d, %q), want (200, %q)", recZstd.Code, recZstd.Body.String(), string(f.neoBlobData))
	}
	if got := recZstd.Header().Get("Cache-Control"); got != edgeImmutableCacheCtrl {
		t.Fatalf("zstd-packed fallback Cache-Control = %q, want %q", got, edgeImmutableCacheCtrl)
	}
	if gotKey != "" || gotRangeKey != "" {
		t.Fatalf("zstd-packed object must not invoke presign: key=%q rangeKey=%q", gotKey, gotRangeKey)
	}

	// 4. Packed CodecRaw when RawObjectStore does NOT implement RangePresigner -> falls back cleanly to origin.
	idx.locations[blobKey] = packed.Location{
		PackKey: "packs/pack-001.pack",
		Offset:  128,
		Length:  int64(len(f.neoBlobData)),
		Codec:   packed.CodecRaw,
	}
	noRangeHandler := NewEdgeReadHandler(EdgeReadHandlerConfig{
		ResolvePrincipal: f.mem.Auth.AuthenticateToken,
		Auth:             f.mem.Auth,
		Blobs:            f.mem.Blobs,
		Repository:       f.mem.Repository,
		Slices:           f.mem.Slices,
		ObjectStore:      f.mem.Objects,
		RawObjectStore: &presigningObjectStore{
			ObjectStore: f.mem.Objects,
			presignFn: func(_ context.Context, key string, _ time.Duration) (string, bool, error) {
				return "https://r2.example.invalid/should-not-be-called/" + key, true, nil
			},
		},
		PackedObjects: idx,
		TokenKey:      f.tokenKey,
		Now:           func() time.Time { return f.now },
	})
	reqNoRange := httptest.NewRequest(http.MethodGet, "/v1/objects/blobs/"+f.neoBlobHash+"?redirect=1", nil)
	reqNoRange.Header.Set("Authorization", "Bearer "+neoTok.Token)
	recNoRange := httptest.NewRecorder()
	noRangeHandler.ServeHTTP(recNoRange, reqNoRange)
	if recNoRange.Code != http.StatusOK || !bytes.Equal(recNoRange.Body.Bytes(), f.neoBlobData) {
		t.Fatalf("no-range fallback = (%d, %q), want (200, %q)", recNoRange.Code, recNoRange.Body.String(), string(f.neoBlobData))
	}
	if got := recNoRange.Header().Get("Cache-Control"); got != edgeImmutableCacheCtrl {
		t.Fatalf("no-range fallback Cache-Control = %q, want %q", got, edgeImmutableCacheCtrl)
	}
}

type countingObjectStore struct {
	service.ObjectStore
	rootTreeKey string
	getStarted  chan struct{}
	getRelease  chan struct{}
	rootGets    atomic.Int32
}

func (c *countingObjectStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if key == c.rootTreeKey {
		c.rootGets.Add(1)
		if c.getStarted != nil {
			select {
			case c.getStarted <- struct{}{}:
			default:
			}
		}
		if c.getRelease != nil {
			select {
			case <-c.getRelease:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	return c.ObjectStore.Get(ctx, key, offset, length)
}

func TestEdgeRead_EndToEndWithContractsEdgeClient_RedirectBatchAndSnapshotCache(t *testing.T) {
	// 1. End-to-end contracts/edgeclient against NewEdgeReadHandler with live
	// 307 presigned redirect + GSB1 binary zstd batch.
	var r2Calls atomic.Int32
	var r2SawAuth atomic.Bool
	r2Blobs := map[string][]byte{}
	r2Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r2Calls.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Gitslice-Edge-Token") != "" {
			r2SawAuth.Store(true)
		}
		key := strings.TrimPrefix(r.URL.Path, "/r2/")
		data, ok := r2Blobs[key]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(data)
	}))
	defer r2Srv.Close()

	f := newEdgeTestFixture(t, func(base service.ObjectStore) service.ObjectStore {
		return &presigningObjectStore{
			ObjectStore: base,
			presignFn: func(_ context.Context, key string, _ time.Duration) (string, bool, error) {
				if _, ok := r2Blobs[key]; ok {
					return r2Srv.URL + "/r2/" + key + "?X-Amz-Signature=ok", true, nil
				}
				return "", false, nil
			},
		}
	})
	r2Blobs[objectstore.BlobKey(f.neoBigHash)] = f.neoBigData

	edgeSrv := httptest.NewServer(f.handler)
	defer edgeSrv.Close()

	preferBinary := true
	client, err := edgeclient.New(edgeclient.Config{
		EdgeBaseURL:       edgeSrv.URL,
		AuthToken:         f.bobToken,
		Account:           "sunny",
		Slice:             "neo",
		CommitID:          f.commitID,
		AllowRedirect:     true,
		PreferBinaryBatch: &preferBinary,
		Now:               func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatalf("edgeclient.New: %v", err)
	}

	// Single blob with AllowRedirect=true follows 307 to r2Srv, strips Authorization, and verifies SHA-256.
	gotBig, err := client.GetBlob(context.Background(), f.neoBigHash)
	if err != nil || !bytes.Equal(gotBig, f.neoBigData) {
		t.Fatalf("edgeclient.GetBlob(redirect) err=%v len=%d", err, len(gotBig))
	}
	if r2Calls.Load() != 1 {
		t.Fatalf("expected 1 presigned R2 GET, got %d", r2Calls.Load())
	}
	if r2SawAuth.Load() {
		t.Fatal("Authorization header leaked across 307 redirect to presigned R2 server")
	}

	// GSB1 binary zstd batch fetch for blobs & trees.
	gotBlobs, missing, err := client.GetBlobsBatch(context.Background(), []string{f.neoBlobHash, f.neoBigHash})
	if err != nil || len(missing) != 0 || len(gotBlobs) != 2 {
		t.Fatalf("edgeclient.GetBlobsBatch err=%v missing=%v len=%d", err, missing, len(gotBlobs))
	}
	if !bytes.Equal(gotBlobs[f.neoBlobHash], f.neoBlobData) || !bytes.Equal(gotBlobs[f.neoBigHash], f.neoBigData) {
		t.Fatalf("edgeclient.GetBlobsBatch payload mismatch")
	}

	gotTrees, missingTrees, err := client.GetTreesBatch(context.Background(), []string{f.neoTreeID, f.neoSubTree})
	if err != nil || len(missingTrees) != 0 || len(gotTrees) != 2 {
		t.Fatalf("edgeclient.GetTreesBatch err=%v missing=%v len=%d", err, missingTrees, len(gotTrees))
	}

	// Cross-slice isolation: private secret slice's blob denied with 403 (non-fallback).
	if _, err := client.GetBlob(context.Background(), f.secBlobHash); err == nil || edgeclient.ShouldFallback(err) {
		t.Fatalf("expected non-fallback 403 for private blob, got %v", err)
	}

	// 2. Cold snapshotCache singleflight deduplication: 64 concurrent cold requests
	// for the same snapshot must execute only 1 tree walk (no stampede).
	sfFixture := newEdgeTestFixture(t, nil)
	countingStore := &countingObjectStore{
		ObjectStore: sfFixture.mem.Objects,
		rootTreeKey: treestore.Key(sfFixture.rootTreeID),
		getStarted:  make(chan struct{}, 1),
		getRelease:  make(chan struct{}),
	}
	sfSvc := &service.EdgeReadService{
		Auth:        sfFixture.mem.Auth,
		Blobs:       sfFixture.mem.Blobs,
		Repository:  &rootTreeRepoOverride{RepositoryStore: sfFixture.mem.Repository, commitRoots: map[string]string{sfFixture.commitID: sfFixture.rootTreeID}},
		Slices:      sfFixture.mem.Slices,
		ObjectStore: countingStore,
		TokenKey:    sfFixture.tokenKey,
		Now:         func() time.Time { return sfFixture.now },
	}
	claims := service.EdgeReadClaims{
		Account:    "sunny",
		Slice:      "neo",
		SliceID:    sfFixture.neoSlice.Id,
		CommitID:   sfFixture.commitID,
		RootTreeID: sfFixture.rootTreeID,
		Kind:       service.EdgeObjectKindTrees,
	}

	const concurrency = 64
	errs := make([]error, concurrency)
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			allowed, aErr := sfSvc.AuthorizeTrees(context.Background(), claims, []string{sfFixture.neoTreeID})
			if aErr != nil {
				errs[idx] = aErr
				return
			}
			if !allowed[sfFixture.neoTreeID] {
				errs[idx] = http.ErrNoLocation
			}
		}(i)
	}

	select {
	case <-countingStore.getStarted:
	case <-time.After(2 * time.Second):
		close(countingStore.getRelease)
		t.Fatal("timed out waiting for singleflight cold tree walk to start")
	}
	// Let the remaining 63 goroutines pile onto the singleflight group.
	time.Sleep(50 * time.Millisecond)
	close(countingStore.getRelease)
	wg.Wait()

	for i, e := range errs {
		if e != nil {
			t.Fatalf("concurrent AuthorizeTrees[%d] failed: %v", i, e)
		}
	}
	// Each walk touches rootTreeKey once to probe + once inside ts.GetEntry + once inside ts.ListTree = 3 reads.
	// Without singleflight, 64 concurrent walks would produce 64*3 = 192 reads.
	if got := countingStore.rootGets.Load(); got > 4 {
		t.Fatalf("expected singleflight to deduplicate 64 cold walks to 1 walk (<=4 root tree reads), got %d", got)
	}

	// 3. snapshotCache cap: inserting > 256 distinct snapshots must keep cache bounded at 256.
	capSvc := &service.EdgeReadService{
		Auth:        sfFixture.mem.Auth,
		Blobs:       sfFixture.mem.Blobs,
		Repository:  sfFixture.mem.Repository,
		Slices:      sfFixture.mem.Slices,
		ObjectStore: sfFixture.mem.Objects,
		TokenKey:    sfFixture.tokenKey,
		Now:         func() time.Time { return sfFixture.now },
	}
	for i := 0; i < 300; i++ {
		c := service.EdgeReadClaims{
			Account:    "sunny",
			Slice:      "neo",
			SliceID:    sfFixture.neoSlice.Id,
			RootTreeID: "synthetic-root-" + strconv.Itoa(i),
			Kind:       service.EdgeObjectKindTrees,
		}
		if _, err := capSvc.AuthorizeTrees(context.Background(), c, []string{sfFixture.neoTreeID}); err != nil {
			t.Fatalf("AuthorizeTrees(%d): %v", i, err)
		}
	}
	if got := capSvc.SnapshotCacheLen(); got != 256 {
		t.Fatalf("SnapshotCacheLen() after 300 distinct snapshots = %d, want 256", got)
	}
}

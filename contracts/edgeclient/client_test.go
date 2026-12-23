package edgeclient

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"gitslice.io/gitslice/core/objectid"
)

func compressZstd(t *testing.T, data []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	defer enc.Close()
	return enc.EncodeAll(data, nil)
}

func compressGzip(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(data); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func buildTestTree(t *testing.T, entries []TreeEntry) (string, []byte) {
	t.Helper()
	objEntries := make([]objectid.TreeEntry, 0, len(entries))
	for _, e := range entries {
		objEntries = append(objEntries, objectid.TreeEntry{
			Name:        e.Name,
			Kind:        e.Kind,
			Mode:        e.Mode,
			TreeID:      e.TreeID,
			BlobID:      e.BlobID,
			Size:        e.Size,
			ContentHash: e.ContentHash,
		})
	}
	treeID := objectid.TreeID(objEntries)
	payload, err := json.Marshal(TreeNode{Version: "gitslice.tree.v1", Entries: entries})
	if err != nil {
		t.Fatalf("marshal tree: %v", err)
	}
	return treeID, payload
}

func encodeGSB1(items []batchItemResult) []byte {
	buf := make([]byte, 0, 128)
	buf = append(buf, batchBinaryMagic...)
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(items)))
	for _, it := range items {
		buf = binary.BigEndian.AppendUint16(buf, uint16(len(it.id)))
		buf = append(buf, it.id...)
		if it.found {
			buf = append(buf, 0)
			buf = binary.BigEndian.AppendUint32(buf, uint32(len(it.data)))
			buf = append(buf, it.data...)
		} else {
			buf = append(buf, 1)
			buf = binary.BigEndian.AppendUint32(buf, 0)
		}
	}
	return buf
}

func TestClient_TokenMintSingleFlightRefreshAnd401Retry(t *testing.T) {
	blobData := []byte("hello shared edgeclient")
	blobID := objectid.RawContentHash(blobData)

	var mintCount atomic.Int32
	var activeToken atomic.Value
	var nowMu sync.Mutex
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/objects/token":
			if r.Header.Get("Authorization") != "Bearer normal-user-jwt" {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			n := mintCount.Add(1)
			tok := "edge-tok-" + string(rune('0'+n))
			activeToken.Store(tok)
			nowMu.Lock()
			exp := now.Add(5 * time.Minute)
			nowMu.Unlock()
			_ = json.NewEncoder(w).Encode(mintTokenResponse{
				Token:      tok,
				ExpiresAt:  exp.Format(time.RFC3339),
				TTLSeconds: 300,
			})
		case "/v1/objects/blobs/" + blobID:
			want := "Bearer " + activeToken.Load().(string)
			if r.Header.Get("Authorization") != want {
				http.Error(w, `{"error":"expired"}`, http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(blobData)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := New(Config{
		EdgeBaseURL:   srv.URL,
		AuthToken:     "normal-user-jwt",
		Account:       "acme",
		Slice:         "payment",
		RefreshMargin: 30 * time.Second,
		Now: func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// 16 concurrent GetBlob calls coalesce into exactly 1 /v1/objects/token mint.
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := client.GetBlob(context.Background(), blobID)
			if err != nil {
				errs <- err
				return
			}
			if !bytes.Equal(got, blobData) {
				errs <- errors.New("payload mismatch")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent GetBlob failed: %v", err)
	}
	if got := mintCount.Load(); got != 1 {
		t.Fatalf("mintCount = %d, want 1", got)
	}

	// Token rotation -> 401 auto-retry mints token #2.
	activeToken.Store("edge-tok-rotated")
	got, err := client.GetBlob(context.Background(), blobID)
	if err != nil || !bytes.Equal(got, blobData) {
		t.Fatalf("401 retry failed: err=%v", err)
	}
	if got := mintCount.Load(); got != 2 {
		t.Fatalf("mintCount after 401 retry = %d, want 2", got)
	}

	// Advance clock into refresh margin -> proactive refresh mints token #3.
	nowMu.Lock()
	now = now.Add(4*time.Minute + 40*time.Second)
	nowMu.Unlock()
	if _, err := client.GetBlob(context.Background(), blobID); err != nil {
		t.Fatalf("proactive refresh failed: %v", err)
	}
	if got := mintCount.Load(); got != 3 {
		t.Fatalf("mintCount after proactive refresh = %d, want 3", got)
	}
}

func TestClient_RedirectStripsAuthHeaderAndVerifiesContent(t *testing.T) {
	blobA := bytes.Repeat([]byte("zstd-compressible-edge-payload\n"), 32)
	blobAID := objectid.RawContentHash(blobA)
	blobB := bytes.Repeat([]byte("gzip-compressible-edge-payload\n"), 32)
	blobBID := objectid.RawContentHash(blobB)
	corruptID := "sha256:" + strings.Repeat("d", 64)

	treeID, treeBytes := buildTestTree(t, []TreeEntry{
		{Name: "a.txt", Kind: "file", Mode: 0o100644, BlobID: objectid.BlobID(blobA), ContentHash: blobAID, Size: int64(len(blobA))},
	})
	badTreeID := "sha256:" + strings.Repeat("e", 64)

	var r2SawAuth atomic.Bool
	var r2Hits atomic.Int32
	r2Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r2Hits.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Gitslice-Edge-Token") != "" {
			r2SawAuth.Store(true)
			http.Error(w, "Only one auth mechanism allowed", http.StatusBadRequest)
			return
		}
		_, _ = w.Write(blobA)
	}))
	defer r2Srv.Close()

	var edgeSawRedirectQuery atomic.Bool
	edgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/objects/token":
			_ = json.NewEncoder(w).Encode(mintTokenResponse{Token: "edge-tok", TTLSeconds: 600})
		case "/v1/objects/blobs/" + blobAID:
			if r.Header.Get("Authorization") != "Bearer edge-tok" {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			if r.URL.Query().Get("redirect") == "1" {
				edgeSawRedirectQuery.Store(true)
				http.Redirect(w, r, r2Srv.URL+"/presigned/blob?X-Amz-Signature=deadbeef", http.StatusTemporaryRedirect)
				return
			}
			w.Header().Set("Content-Encoding", "zstd")
			_, _ = w.Write(compressZstd(t, blobA))
		case "/v1/objects/blobs/" + blobBID:
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(compressGzip(t, blobB))
		case "/v1/objects/blobs/" + corruptID:
			_, _ = w.Write([]byte("tampered-bytes"))
		case "/v1/objects/trees/" + treeID:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "zstd")
			_, _ = w.Write(compressZstd(t, treeBytes))
		case "/v1/objects/trees/" + badTreeID:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(treeBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer edgeSrv.Close()

	// 1. Direct (no redirect): zstd, gzip, tree, and hash-mismatch fallback.
	client, err := New(Config{
		EdgeBaseURL: edgeSrv.URL,
		AuthToken:   "user-jwt",
		Account:     "acme",
		Slice:       "payment",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got, err := client.GetBlob(context.Background(), blobAID); err != nil || !bytes.Equal(got, blobA) {
		t.Fatalf("GetBlob(zstd) err=%v", err)
	}
	if got, err := client.GetBlob(context.Background(), blobBID); err != nil || !bytes.Equal(got, blobB) {
		t.Fatalf("GetBlob(gzip) err=%v", err)
	}
	if _, err := client.GetBlob(context.Background(), corruptID); !errors.Is(err, ErrContentHashMismatch) || !ShouldFallback(err) {
		t.Fatalf("GetBlob(corrupt) err=%v, want ErrContentHashMismatch + ShouldFallback", err)
	}
	if node, raw, err := client.GetTree(context.Background(), treeID); err != nil || len(node.Entries) != 1 || len(raw) == 0 {
		t.Fatalf("GetTree(zstd) err=%v node=%+v", err, node)
	}
	if _, _, err := client.GetTree(context.Background(), badTreeID); !errors.Is(err, ErrContentHashMismatch) || !ShouldFallback(err) {
		t.Fatalf("GetTree(corrupt) err=%v, want ErrContentHashMismatch + ShouldFallback", err)
	}

	// 2. AllowRedirect=true: appends ?redirect=1, follows 307 to R2 host, strips Authorization header.
	redirectClient, err := New(Config{
		EdgeBaseURL:   edgeSrv.URL,
		AuthToken:     "user-jwt",
		Account:       "acme",
		Slice:         "payment",
		AllowRedirect: true,
	})
	if err != nil {
		t.Fatalf("New(AllowRedirect): %v", err)
	}
	got, err := redirectClient.GetBlob(context.Background(), blobAID)
	if err != nil || !bytes.Equal(got, blobA) {
		t.Fatalf("GetBlob(redirect) err=%v", err)
	}
	if !edgeSawRedirectQuery.Load() || r2Hits.Load() != 1 {
		t.Fatalf("expected ?redirect=1 hit to R2 (query=%v hits=%d)", edgeSawRedirectQuery.Load(), r2Hits.Load())
	}
	if r2SawAuth.Load() {
		t.Fatal("Authorization / X-Gitslice-Edge-Token leaked onto redirected R2 request!")
	}
}

func TestClient_BatchGSB1BinaryAndJSONFallback(t *testing.T) {
	blob1 := []byte("batch-blob-1")
	blob1ID := objectid.RawContentHash(blob1)
	blob2 := []byte("batch-blob-2-larger-payload")
	blob2ID := objectid.RawContentHash(blob2)
	missingID := "sha256:" + strings.Repeat("f", 64)

	tree1ID, tree1Bytes := buildTestTree(t, []TreeEntry{
		{Name: "b1.txt", Kind: "file", Mode: 0o100644, BlobID: objectid.BlobID(blob1), ContentHash: blob1ID, Size: int64(len(blob1))},
	})
	missingTreeID := "sha256:" + strings.Repeat("0", 64)

	var batchCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/objects/token":
			_ = json.NewEncoder(w).Encode(mintTokenResponse{Token: "edge-tok", TTLSeconds: 600})
		case "/v1/objects/blobs:batch":
			batchCalls.Add(1)
			var req struct {
				IDs []string `json:"ids"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			items := make([]batchItemResult, 0, len(req.IDs))
			for _, id := range req.IDs {
				switch id {
				case blob1ID:
					items = append(items, batchItemResult{id: id, found: true, data: blob1})
				case blob2ID:
					items = append(items, batchItemResult{id: id, found: true, data: blob2})
				default:
					items = append(items, batchItemResult{id: id, found: false})
				}
			}
			if strings.Contains(r.Header.Get("Accept"), batchBinaryMIME) {
				w.Header().Set("Content-Type", batchBinaryMIME)
				w.Header().Set("Content-Encoding", "zstd")
				_, _ = w.Write(compressZstd(t, encodeGSB1(items)))
				return
			}
			type jsonObj struct {
				ID         string `json:"id"`
				Found      bool   `json:"found"`
				DataBase64 string `json:"data_base64,omitempty"`
			}
			resp := struct {
				Objects []jsonObj `json:"objects"`
			}{}
			for _, it := range items {
				obj := jsonObj{ID: it.id, Found: it.found}
				if it.found {
					obj.DataBase64 = base64.StdEncoding.EncodeToString(it.data)
				}
				resp.Objects = append(resp.Objects, obj)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
		case "/v1/objects/trees:batch":
			var req struct {
				IDs []string `json:"ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			items := make([]batchItemResult, 0, len(req.IDs))
			for _, id := range req.IDs {
				if id == tree1ID {
					items = append(items, batchItemResult{id: id, found: true, data: tree1Bytes})
				} else {
					items = append(items, batchItemResult{id: id, found: false})
				}
			}
			w.Header().Set("Content-Type", batchBinaryMIME)
			_, _ = w.Write(encodeGSB1(items))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. GSB1 binary batch with chunking (MaxBatchItems=2 across 3 unique IDs -> 2 calls).
	client, err := New(Config{
		EdgeBaseURL:   srv.URL,
		AuthToken:     "user-jwt",
		SliceID:       "slice_1",
		MaxBatchItems: 2,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	found, missing, err := client.GetBlobsBatch(context.Background(), []string{blob1ID, blob2ID, missingID, blob1ID})
	if err != nil {
		t.Fatalf("GetBlobsBatch(GSB1): %v", err)
	}
	if batchCalls.Load() != 2 {
		t.Fatalf("batchCalls = %d, want 2 chunks", batchCalls.Load())
	}
	if len(found) != 2 || !bytes.Equal(found[blob1ID], blob1) || !bytes.Equal(found[blob2ID], blob2) {
		t.Fatalf("unexpected found blobs: %v", found)
	}
	if len(missing) != 1 || missing[0] != missingID {
		t.Fatalf("missing = %v, want [%s]", missing, missingID)
	}

	// 2. JSON fallback when PreferBinaryBatch=false.
	preferBinary := false
	jsonClient, err := New(Config{
		EdgeBaseURL:       srv.URL,
		AuthToken:         "user-jwt",
		SliceID:           "slice_1",
		PreferBinaryBatch: &preferBinary,
	})
	if err != nil {
		t.Fatalf("New(json): %v", err)
	}
	foundJSON, missingJSON, err := jsonClient.GetBlobsBatch(context.Background(), []string{blob1ID, missingID})
	if err != nil {
		t.Fatalf("GetBlobsBatch(JSON): %v", err)
	}
	if len(foundJSON) != 1 || !bytes.Equal(foundJSON[blob1ID], blob1) || len(missingJSON) != 1 {
		t.Fatalf("unexpected JSON batch result: found=%v missing=%v", foundJSON, missingJSON)
	}

	// 3. Trees batch via GSB1.
	trees, missingTrees, err := client.GetTreesBatch(context.Background(), []string{tree1ID, missingTreeID})
	if err != nil {
		t.Fatalf("GetTreesBatch(GSB1): %v", err)
	}
	if len(trees) != 1 || len(trees[tree1ID].Entries) != 1 || len(missingTrees) != 1 || missingTrees[0] != missingTreeID {
		t.Fatalf("unexpected trees batch result: trees=%v missing=%v", trees, missingTrees)
	}
}

func TestClient_ErrorClassificationAndValidation(t *testing.T) {
	if _, err := New(Config{Account: "a", Slice: "s"}); err == nil {
		t.Fatal("expected error when EdgeBaseURL is empty")
	}
	if _, err := New(Config{EdgeBaseURL: "https://edge.example.com"}); err == nil {
		t.Fatal("expected error when slice scope is empty")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/objects/token":
			_ = json.NewEncoder(w).Encode(mintTokenResponse{Token: "edge-tok", TTLSeconds: 600})
		case "/v1/objects/blobs/sha256:" + strings.Repeat("1", 64):
			http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		case "/v1/objects/blobs/sha256:" + strings.Repeat("2", 64):
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		case "/v1/objects/blobs/sha256:" + strings.Repeat("3", 64):
			http.Error(w, `{"error":"overloaded"}`, http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := New(Config{
		EdgeBaseURL: srv.URL,
		AuthTokenProvider: func(context.Context) (string, error) {
			return "provider-jwt", nil
		},
		SliceID: "slice_1",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if _, err := client.GetBlob(context.Background(), "not-a-sha256"); err == nil || ShouldFallback(err) {
		t.Fatalf("invalid object id should error without fallback, got %v", err)
	}
	if _, err := client.GetBlob(context.Background(), "sha256:"+strings.Repeat("1", 64)); !errors.Is(err, ErrForbidden) || ShouldFallback(err) {
		t.Fatalf("403 should return ErrForbidden without fallback, got %v", err)
	}
	if _, err := client.GetBlob(context.Background(), "sha256:"+strings.Repeat("2", 64)); !errors.Is(err, ErrNotFound) || ShouldFallback(err) {
		t.Fatalf("404 should return ErrNotFound without fallback, got %v", err)
	}
	if _, err := client.GetBlob(context.Background(), "sha256:"+strings.Repeat("3", 64)); !errors.Is(err, ErrEdgeUnavailable) || !ShouldFallback(err) {
		t.Fatalf("503 should return ErrEdgeUnavailable with ShouldFallback=true, got %v", err)
	}
}

func TestClient_SingleFlightLeaderCancelDoesNotFailPeers(t *testing.T) {
	blobData := []byte("leader-cancel-peer-succeeds")
	blobID := objectid.RawContentHash(blobData)

	mintStarted := make(chan struct{})
	releaseMint := make(chan struct{})
	var mintCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/objects/token":
			if mintCalls.Add(1) == 1 {
				close(mintStarted)
				<-releaseMint
			}
			_ = json.NewEncoder(w).Encode(mintTokenResponse{
				Token:      "shared-edge-tok",
				TTLSeconds: 600,
			})
		case "/v1/objects/blobs/" + blobID:
			if r.Header.Get("Authorization") != "Bearer shared-edge-tok" {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			_, _ = w.Write(blobData)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := New(Config{
		EdgeBaseURL: srv.URL,
		AuthToken:   "user-jwt",
		Account:     "sunny",
		Slice:       "neo",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Start leader caller and wait until mint HTTP request is in flight.
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderErrCh := make(chan error, 1)
	go func() {
		_, err := client.GetBlob(leaderCtx, blobID)
		leaderErrCh <- err
	}()
	<-mintStarted

	// Launch uncanceled peers that coalesce onto the same refresh flight.
	const numPeers = 4
	peerErrs := make(chan error, numPeers)
	for i := 0; i < numPeers; i++ {
		go func() {
			got, err := client.GetBlob(context.Background(), blobID)
			if err != nil {
				peerErrs <- err
				return
			}
			if !bytes.Equal(got, blobData) {
				peerErrs <- errors.New("payload mismatch")
				return
			}
			peerErrs <- nil
		}()
	}

	// Cancel the leader BEFORE releasing the mint response.
	cancelLeader()
	if err := <-leaderErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader err = %v, want context.Canceled", err)
	}

	// Release the in-flight mint: all uncanceled peers MUST succeed with 1 total mint!
	close(releaseMint)
	for i := 0; i < numPeers; i++ {
		if err := <-peerErrs; err != nil {
			t.Fatalf("coalesced peer %d failed after leader cancel: %v", i, err)
		}
	}
	if got := mintCalls.Load(); got != 1 {
		t.Fatalf("mintCalls = %d, want 1", got)
	}
}

func TestClient_CompressedErrorAndMintBodies(t *testing.T) {
	blobID := "sha256:" + strings.Repeat("2", 64)

	// Zstd-compressed 200 MintToken + zstd-compressed 403 GetBlob error body.
	srvZstd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/objects/token":
			raw, _ := json.Marshal(mintTokenResponse{Token: "zstd-tok", TTLSeconds: 600})
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "zstd")
			_, _ = w.Write(compressZstd(t, raw))
		case "/v1/objects/blobs/" + blobID:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "zstd")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write(compressZstd(t, []byte(`{"error":"blob is not accessible with this token"}`)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srvZstd.Close()

	cZstd, err := New(Config{EdgeBaseURL: srvZstd.URL, AuthToken: "jwt", Account: "sunny", Slice: "neo"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = cZstd.GetBlob(context.Background(), blobID)
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("zstd 403 err = %v, want ErrForbidden", err)
	}
	if !strings.Contains(err.Error(), "blob is not accessible with this token") {
		t.Fatalf("zstd 403 error message not decoded cleanly: %q", err.Error())
	}

	// Gzip-compressed 401 MintToken error body.
	srvGzip := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write(compressGzip(t, []byte(`{"error":"invalid bearer token"}`)))
	}))
	defer srvGzip.Close()

	cGzip, err := New(Config{EdgeBaseURL: srvGzip.URL, AuthToken: "jwt", Account: "sunny", Slice: "neo"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = cGzip.GetBlob(context.Background(), blobID)
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("gzip 401 err = %v, want ErrUnauthorized", err)
	}
	if !strings.Contains(err.Error(), "invalid bearer token") {
		t.Fatalf("gzip 401 error message not decoded cleanly: %q", err.Error())
	}
}

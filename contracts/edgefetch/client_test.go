package edgefetch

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
	"gitslice.io/gitslice/core/treestore"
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

func buildTestTree(t *testing.T, entries []treestore.Entry) (string, []byte) {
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
	payload, err := json.Marshal(treestore.Node{Version: "gitslice.tree.v1", Entries: entries})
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

func TestClient_SingleFlightTokenRefreshAnd401Retry(t *testing.T) {
	blobData := []byte("hello edge client")
	blobID := objectid.RawContentHash(blobData)

	var mintCount atomic.Int32
	var activeToken atomic.Value
	nowMu := sync.Mutex{}
	now := time.Date(2026, 12, 4, 2, 0, 0, 0, time.UTC)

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
		Account:       "sunny",
		Slice:         "neo",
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

	// 16 concurrent GetBlob calls should coalesce into exactly 1 token mint.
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
		t.Fatalf("mintCount = %d, want 1 (single-flight)", got)
	}

	// Simulate server rotating/rejecting old token -> client retries once on 401.
	activeToken.Store("edge-tok-rotated")
	got, err := client.GetBlob(context.Background(), blobID)
	if err != nil || !bytes.Equal(got, blobData) {
		t.Fatalf("401 auto-retry failed: err=%v", err)
	}
	if got := mintCount.Load(); got != 2 {
		t.Fatalf("mintCount after 401 retry = %d, want 2", got)
	}

	// Advance clock into refresh margin -> proactive refresh mints token #3.
	nowMu.Lock()
	now = now.Add(4*time.Minute + 40*time.Second)
	nowMu.Unlock()
	if _, err := client.GetBlob(context.Background(), blobID); err != nil {
		t.Fatalf("proactive refresh GetBlob failed: %v", err)
	}
	if got := mintCount.Load(); got != 3 {
		t.Fatalf("mintCount after proactive refresh = %d, want 3", got)
	}
}

func TestClient_CompressionHashVerificationAndRedirectHeaderStrip(t *testing.T) {
	blobA := bytes.Repeat([]byte("zstd-compressible-blob-data\n"), 40)
	blobAID := objectid.RawContentHash(blobA)
	blobB := bytes.Repeat([]byte("gzip-compressible-blob-data\n"), 40)
	blobBID := objectid.RawContentHash(blobB)
	corruptID := "sha256:" + strings.Repeat("d", 64)

	treeID, treeBytes := buildTestTree(t, []treestore.Entry{
		{Name: "a.txt", Kind: "file", Mode: 0o100644, BlobID: objectid.BlobID(blobA), ContentHash: blobAID, Size: int64(len(blobA))},
	})
	badTreeID := "sha256:" + strings.Repeat("e", 64)

	var redirectSawAuth atomic.Bool
	r2Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Gitslice-Edge-Token") != "" {
			redirectSawAuth.Store(true)
		}
		_, _ = w.Write(blobA)
	}))
	defer r2Srv.Close()

	edgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/objects/token":
			_ = json.NewEncoder(w).Encode(mintTokenResponse{Token: "edge-tok", TTLSeconds: 600})
		case "/v1/objects/blobs/" + blobAID:
			if r.URL.Query().Get("redirect") == "1" {
				http.Redirect(w, r, r2Srv.URL+"/presigned", http.StatusTemporaryRedirect)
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
			_, _ = w.Write(treeBytes) // hash doesn't match badTreeID!
		default:
			http.NotFound(w, r)
		}
	}))
	defer edgeSrv.Close()

	client, err := New(Config{
		EdgeBaseURL: edgeSrv.URL,
		AuthToken:   "user-jwt",
		Account:     "sunny",
		Slice:       "neo",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Zstd blob.
	gotA, err := client.GetBlob(context.Background(), blobAID)
	if err != nil || !bytes.Equal(gotA, blobA) {
		t.Fatalf("GetBlob(zstd) err=%v", err)
	}
	// Gzip blob.
	gotB, err := client.GetBlob(context.Background(), blobBID)
	if err != nil || !bytes.Equal(gotB, blobB) {
		t.Fatalf("GetBlob(gzip) err=%v", err)
	}
	// Corrupted blob fails SHA-256 verification and signals fallback.
	_, err = client.GetBlob(context.Background(), corruptID)
	if !errors.Is(err, ErrContentHashMismatch) || !ShouldFallback(err) {
		t.Fatalf("corrupt blob err = %v, want ErrContentHashMismatch + ShouldFallback", err)
	}

	// Valid zstd tree.
	node, _, err := client.GetTree(context.Background(), treeID)
	if err != nil || len(node.Entries) != 1 || node.Entries[0].Name != "a.txt" {
		t.Fatalf("GetTree err=%v node=%+v", err, node)
	}
	// Tampered tree fails TreeID verification and signals fallback.
	_, _, err = client.GetTree(context.Background(), badTreeID)
	if !errors.Is(err, ErrContentHashMismatch) || !ShouldFallback(err) {
		t.Fatalf("bad tree err = %v, want ErrContentHashMismatch + ShouldFallback", err)
	}

	// Redirect mode follows 307 without leaking Authorization to presigned R2 URL.
	redirClient, err := New(Config{
		EdgeBaseURL:   edgeSrv.URL,
		AuthToken:     "user-jwt",
		Account:       "sunny",
		Slice:         "neo",
		AllowRedirect: true,
	})
	if err != nil {
		t.Fatalf("New(redir): %v", err)
	}
	gotRedir, err := redirClient.GetBlob(context.Background(), blobAID)
	if err != nil || !bytes.Equal(gotRedir, blobA) {
		t.Fatalf("GetBlob(redirect) err=%v", err)
	}
	if redirectSawAuth.Load() {
		t.Fatalf("Authorization header was leaked to presigned redirect target!")
	}
}

func TestClient_BatchBlobsAndTrees_BinaryJSONChunkingAndFallback(t *testing.T) {
	b1 := []byte("batch blob one")
	b1ID := objectid.RawContentHash(b1)
	b2 := []byte("batch blob two")
	b2ID := objectid.RawContentHash(b2)
	missingID := "sha256:" + strings.Repeat("9", 64)

	t1ID, t1Bytes := buildTestTree(t, []treestore.Entry{
		{Name: "one.txt", Kind: "file", Mode: 0o100644, BlobID: objectid.BlobID(b1), ContentHash: b1ID, Size: int64(len(b1))},
	})
	t2ID, t2Bytes := buildTestTree(t, []treestore.Entry{
		{Name: "two.txt", Kind: "file", Mode: 0o100644, BlobID: objectid.BlobID(b2), ContentHash: b2ID, Size: int64(len(b2))},
	})

	blobMap := map[string][]byte{b1ID: b1, b2ID: b2}
	treeMap := map[string][]byte{t1ID: t1Bytes, t2ID: t2Bytes}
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
			_ = json.NewDecoder(r.Body).Decode(&req)
			items := make([]batchItemResult, 0, len(req.IDs))
			for _, id := range req.IDs {
				if data, ok := blobMap[id]; ok {
					items = append(items, batchItemResult{id: id, found: true, data: data})
				} else {
					items = append(items, batchItemResult{id: id, found: false})
				}
			}
			if strings.Contains(r.Header.Get("Accept"), batchBinaryMIME) {
				w.Header().Set("Content-Type", batchBinaryMIME)
				w.Header().Set("Content-Encoding", "zstd")
				_, _ = w.Write(compressZstd(t, encodeGSB1(items)))
				return
			}
			var jsonItems []map[string]any
			for _, it := range items {
				if it.found {
					jsonItems = append(jsonItems, map[string]any{
						"id":          it.id,
						"found":       true,
						"data_base64": base64.StdEncoding.EncodeToString(it.data),
					})
				} else {
					jsonItems = append(jsonItems, map[string]any{"id": it.id, "found": false})
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"objects": jsonItems})
		case "/v1/objects/trees:batch":
			var req struct {
				IDs []string `json:"ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			var jsonItems []map[string]any
			for _, id := range req.IDs {
				if raw, ok := treeMap[id]; ok {
					jsonItems = append(jsonItems, map[string]any{"id": id, "found": true, "tree": json.RawMessage(raw)})
				} else {
					jsonItems = append(jsonItems, map[string]any{"id": id, "found": false})
				}
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			raw, _ := json.Marshal(map[string]any{"objects": jsonItems})
			_, _ = w.Write(compressGzip(t, raw))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Binary batch with MaxBatchItems=2 forces 2 chunks for 3 IDs.
	clientBin, err := New(Config{
		EdgeBaseURL:   srv.URL,
		AuthToken:     "user-jwt",
		Account:       "sunny",
		Slice:         "neo",
		MaxBatchItems: 2,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	foundBlobs, missing, err := clientBin.GetBlobsBatch(context.Background(), []string{b1ID, b2ID, missingID})
	if err != nil {
		t.Fatalf("GetBlobsBatch(binary): %v", err)
	}
	if len(foundBlobs) != 2 || !bytes.Equal(foundBlobs[b1ID], b1) || !bytes.Equal(foundBlobs[b2ID], b2) {
		t.Fatalf("unexpected foundBlobs: %+v", foundBlobs)
	}
	if len(missing) != 1 || missing[0] != missingID {
		t.Fatalf("unexpected missing: %v", missing)
	}
	if batchCalls.Load() != 2 {
		t.Fatalf("expected 2 chunked batch calls, got %d", batchCalls.Load())
	}

	// JSON batch mode for blobs and gzipped JSON trees:batch.
	preferBin := false
	clientJSON, err := New(Config{
		EdgeBaseURL:       srv.URL,
		AuthToken:         "user-jwt",
		Account:           "sunny",
		Slice:             "neo",
		PreferBinaryBatch: &preferBin,
	})
	if err != nil {
		t.Fatalf("New(json): %v", err)
	}
	foundBlobsJSON, _, err := clientJSON.GetBlobsBatch(context.Background(), []string{b1ID, b2ID})
	if err != nil || len(foundBlobsJSON) != 2 {
		t.Fatalf("GetBlobsBatch(json) err=%v len=%d", err, len(foundBlobsJSON))
	}
	foundTrees, missingTrees, err := clientJSON.GetTreesBatch(context.Background(), []string{t1ID, t2ID, missingID})
	if err != nil {
		t.Fatalf("GetTreesBatch: %v", err)
	}
	if len(foundTrees) != 2 || len(missingTrees) != 1 || missingTrees[0] != missingID {
		t.Fatalf("unexpected trees batch result: found=%d missing=%v", len(foundTrees), missingTrees)
	}
}

func TestClient_FallbackSignaling(t *testing.T) {
	blobID := "sha256:" + strings.Repeat("1", 64)

	// 503 on token mint (signing key disabled on origin) -> ShouldFallback == true.
	srv503 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"edge read token signing key is not configured"}`, http.StatusServiceUnavailable)
	}))
	defer srv503.Close()

	c503, _ := New(Config{EdgeBaseURL: srv503.URL, AuthToken: "jwt", Account: "sunny", Slice: "neo"})
	_, err := c503.GetBlob(context.Background(), blobID)
	if !ShouldFallback(err) || !errors.Is(err, ErrEdgeUnavailable) {
		t.Fatalf("503 err = %v, want ShouldFallback + ErrEdgeUnavailable", err)
	}

	// 403 Forbidden -> ShouldFallback == false, errors.Is(err, ErrForbidden).
	srv403 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/objects/token" {
			_ = json.NewEncoder(w).Encode(mintTokenResponse{Token: "tok", TTLSeconds: 600})
			return
		}
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
	}))
	defer srv403.Close()

	c403, _ := New(Config{EdgeBaseURL: srv403.URL, AuthToken: "jwt", Account: "sunny", Slice: "neo"})
	_, err = c403.GetBlob(context.Background(), blobID)
	if ShouldFallback(err) || !errors.Is(err, ErrForbidden) {
		t.Fatalf("403 err = %v, want ErrForbidden with ShouldFallback=false", err)
	}

	// Canceled context -> ShouldFallback == false.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = c503.GetBlob(ctx, blobID)
	if ShouldFallback(err) || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled err = %v, want context.Canceled with ShouldFallback=false", err)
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

package transfer

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type mockEdgeServer struct {
	edgeSrv       *httptest.Server
	r2Srv         *httptest.Server
	blobs         map[string][]byte
	redirectIDs   map[string]bool
	mintStatus    int
	mintCalls     atomic.Int32
	blobGetCalls  atomic.Int32
	batchCalls    atomic.Int32
	r2Calls       atomic.Int32
	r2SawAuthHdr  atomic.Bool
	compressBatch bool
}

func newMockEdgeServer(t *testing.T, blobs map[string][]byte) *mockEdgeServer {
	t.Helper()
	m := &mockEdgeServer{
		blobs:         blobs,
		redirectIDs:   map[string]bool{},
		mintStatus:    http.StatusOK,
		compressBatch: true,
	}
	m.r2Srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.r2Calls.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Gitslice-Edge-Token") != "" {
			m.r2SawAuthHdr.Store(true)
		}
		id := strings.TrimPrefix(r.URL.Path, "/presigned/")
		data, ok := m.blobs[id]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(data)
	}))
	t.Cleanup(m.r2Srv.Close)

	m.edgeSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/objects/token":
			m.mintCalls.Add(1)
			if m.mintStatus != http.StatusOK {
				http.Error(w, `{"error":"edge unavailable"}`, m.mintStatus)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":       "gse1.mock.token",
				"expires_at":  time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339),
				"ttl_seconds": 600,
			})
		case r.URL.Path == "/v1/objects/blobs:batch":
			m.batchCalls.Add(1)
			if r.Header.Get("Authorization") != "Bearer gse1.mock.token" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			var req struct {
				IDs []string `json:"ids"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			buf := encodeMockGSB1(req.IDs, m.blobs)
			w.Header().Set("Content-Type", "application/vnd.gitslice.batch.v1")
			if m.compressBatch && strings.Contains(r.Header.Get("Accept-Encoding"), "zstd") {
				enc, err := zstd.NewWriter(nil)
				if err == nil {
					compressed := enc.EncodeAll(buf, nil)
					_ = enc.Close()
					w.Header().Set("Content-Encoding", "zstd")
					_, _ = w.Write(compressed)
					return
				}
			}
			_, _ = w.Write(buf)
		case strings.HasPrefix(r.URL.Path, "/v1/objects/blobs/"):
			m.blobGetCalls.Add(1)
			if r.Header.Get("Authorization") != "Bearer gse1.mock.token" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			id := strings.TrimPrefix(r.URL.Path, "/v1/objects/blobs/")
			if m.redirectIDs[id] && r.URL.Query().Get("redirect") == "1" {
				http.Redirect(w, r, m.r2Srv.URL+"/presigned/"+id, http.StatusTemporaryRedirect)
				return
			}
			data, ok := m.blobs[id]
			if !ok {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(data)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	t.Cleanup(m.edgeSrv.Close)
	return m
}

func encodeMockGSB1(ids []string, blobs map[string][]byte) []byte {
	buf := make([]byte, 0, 128)
	buf = append(buf, "GSB1"...)
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(ids)))
	for _, id := range ids {
		buf = binary.BigEndian.AppendUint16(buf, uint16(len(id)))
		buf = append(buf, id...)
		if data, ok := blobs[id]; ok {
			buf = append(buf, 0)
			buf = binary.BigEndian.AppendUint32(buf, uint32(len(data)))
			buf = append(buf, data...)
		} else {
			buf = append(buf, 1)
			buf = binary.BigEndian.AppendUint32(buf, 0)
		}
	}
	return buf
}

type fakeEdgeFallbackRepo struct {
	mu             sync.Mutex
	files          map[string][]byte
	readFilesCalls int
	readPaths      [][]string
}

func (r *fakeEdgeFallbackRepo) ReadFiles(_ context.Context, req *corev1.ReadFilesRequest, _ ...grpc.CallOption) (*corev1.ReadFilesResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.readFilesCalls++
	r.readPaths = append(r.readPaths, append([]string(nil), req.GetPaths()...))
	out := make([]*corev1.ReadFilesEntry, 0, len(req.GetPaths()))
	for _, p := range req.GetPaths() {
		data, ok := r.files[p]
		if !ok {
			return nil, grpcstatus.Errorf(codes.NotFound, "missing %s", p)
		}
		out = append(out, &corev1.ReadFilesEntry{
			Path:        p,
			Data:        data,
			ContentHash: objectid.RawContentHash(data),
		})
	}
	return &corev1.ReadFilesResponse{Files: out}, nil
}

func TestNewEdgeClientEnvAndURLDerivation(t *testing.T) {
	slice := &corev1.SliceRef{Account: "acme", Slice: "app"}

	t.Run("disable env returns nil", func(t *testing.T) {
		t.Setenv("GS_DISABLE_EDGE_READ", "1")
		c, err := NewEdgeClient(EdgeConfig{
			ServerAddr: "api.gitslice.io:443",
			Token:      "tok",
			SliceRef:   slice,
		})
		if err != nil || c != nil {
			t.Fatalf("NewEdgeClient with GS_DISABLE_EDGE_READ=1 = (%v, %v), want (nil, nil)", c, err)
		}
	})

	t.Run("url derivation rules", func(t *testing.T) {
		t.Setenv("GS_EDGE_URL", "")
		t.Setenv("GS_INSECURE", "")
		cases := []struct {
			name     string
			server   string
			explicit string
			insecure bool
			want     string
		}{
			{"loopback ipv4", "127.0.0.1:50051", "", false, "http://127.0.0.1:50051"},
			{"loopback localhost", "localhost:8080/", "", false, "http://localhost:8080"},
			{"loopback ipv6", "[::1]:8080", "", false, "http://[::1]:8080"},
			{"remote https", "api.gitslice.io:443/", "", false, "https://api.gitslice.io:443"},
			{"remote insecure http", "10.0.0.5:50051", "", true, "http://10.0.0.5:50051"},
			{"explicit scheme preserved", "ignored", "https://edge.gitslice.dev///", false, "https://edge.gitslice.dev"},
			{"dns prefix stripped", "dns:///api.gitslice.io:443", "", false, "https://api.gitslice.io:443"},
		}
		for _, tc := range cases {
			if got := ResolveEdgeBaseURL(tc.server, tc.explicit, tc.insecure); got != tc.want {
				t.Errorf("%s: ResolveEdgeBaseURL(%q, %q, %v) = %q, want %q", tc.name, tc.server, tc.explicit, tc.insecure, got, tc.want)
			}
		}

		t.Setenv("GS_EDGE_URL", "https://cdn.gitslice.io/")
		if got := ResolveEdgeBaseURL("127.0.0.1:50051", "", false); got != "https://cdn.gitslice.io" {
			t.Errorf("GS_EDGE_URL override got %q, want https://cdn.gitslice.io", got)
		}
	})

	t.Run("missing fields return nil", func(t *testing.T) {
		t.Setenv("GS_DISABLE_EDGE_READ", "")
		if c, err := NewEdgeClient(EdgeConfig{ServerAddr: "127.0.0.1:1", SliceRef: slice}); err != nil || c != nil {
			t.Fatalf("missing token = (%v, %v), want (nil, nil)", c, err)
		}
		if c, err := NewEdgeClient(EdgeConfig{ServerAddr: "127.0.0.1:1", Token: "t"}); err != nil || c != nil {
			t.Fatalf("missing slice = (%v, %v), want (nil, nil)", c, err)
		}
	})
}

func TestManagerFetchFilesToCache_EdgeHappyPathAnd307Redirect(t *testing.T) {
	t.Setenv("GS_DISABLE_EDGE_READ", "")
	smallA := []byte("small file alpha payload")
	smallB := bytes.Repeat([]byte("compressible-beta-"), 64)
	largeData := bytes.Repeat([]byte("L"), int(StreamThresholdBytes)+4096)

	hashA := objectid.RawContentHash(smallA)
	hashB := objectid.RawContentHash(smallB)
	hashL := objectid.RawContentHash(largeData)

	mock := newMockEdgeServer(t, map[string][]byte{
		hashA: smallA,
		hashB: smallB,
		hashL: largeData,
	})
	mock.redirectIDs[hashL] = true

	edgeClient, err := NewEdgeClient(EdgeConfig{
		EdgeURL:  mock.edgeSrv.URL,
		Token:    "bearer-tok",
		SliceRef: &corev1.SliceRef{Account: "acme", Slice: "app"},
		CommitID: "c1",
	})
	if err != nil || edgeClient == nil {
		t.Fatalf("NewEdgeClient: (%v, %v)", edgeClient, err)
	}

	repo := &fakeEdgeFallbackRepo{}
	blob := &fakeParallelBlobClient{}
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	tm := NewManager(repo, blob, &corev1.SliceRef{Account: "acme", Slice: "app"}, cache)
	tm.Edge = edgeClient

	res, err := tm.FetchFilesToCache(context.Background(), FetchRequest{
		CommitID: "c1",
		Targets: []RemoteReadTarget{
			{Path: "/acme/app/a.txt", ContentHash: hashA, Size: int64(len(smallA))},
			{Path: "/acme/app/b.txt", ContentHash: hashB, Size: int64(len(smallB))},
			{Path: "/acme/app/large.bin", ContentHash: hashL, Size: int64(len(largeData))},
		},
	})
	if err != nil {
		t.Fatalf("FetchFilesToCache: %v", err)
	}
	if res.FetchedFiles != 3 {
		t.Fatalf("FetchedFiles = %d, want 3", res.FetchedFiles)
	}
	if repo.readFilesCalls != 0 || blob.streamCalls.Load() != 0 {
		t.Fatalf("expected 0 gRPC calls on edge happy path, got readFiles=%d stream=%d", repo.readFilesCalls, blob.streamCalls.Load())
	}
	if mock.batchCalls.Load() != 1 || mock.blobGetCalls.Load() != 1 || mock.r2Calls.Load() != 1 {
		t.Fatalf("edge calls = (batch=%d, get=%d, r2=%d), want (1, 1, 1)", mock.batchCalls.Load(), mock.blobGetCalls.Load(), mock.r2Calls.Load())
	}
	if mock.r2SawAuthHdr.Load() {
		t.Fatal("Authorization header leaked across 307 redirect to presigned R2 URL")
	}
	for hash, want := range map[string][]byte{hashA: smallA, hashB: smallB, hashL: largeData} {
		got, err := cache.Read(hash)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("cached %s mismatch: err=%v len=%d", hash, err, len(got))
		}
	}
}

func TestManagerFetchFilesToCache_EdgePartialHitFallsBackToGRPC(t *testing.T) {
	t.Setenv("GS_DISABLE_EDGE_READ", "")
	hitData := []byte("edge hit blob")
	missData := []byte("edge miss blob served by grpc")
	hitHash := objectid.RawContentHash(hitData)
	missHash := objectid.RawContentHash(missData)

	// Edge only has hitHash; missHash is missing on edge and present on gRPC repo.
	mock := newMockEdgeServer(t, map[string][]byte{
		hitHash: hitData,
	})
	edgeClient, err := NewEdgeClient(EdgeConfig{
		EdgeURL:  mock.edgeSrv.URL,
		Token:    "bearer-tok",
		SliceRef: &corev1.SliceRef{Account: "acme", Slice: "app"},
	})
	if err != nil || edgeClient == nil {
		t.Fatalf("NewEdgeClient: (%v, %v)", edgeClient, err)
	}

	repo := &fakeEdgeFallbackRepo{
		files: map[string][]byte{
			"/acme/app/hit.txt":  hitData,
			"/acme/app/miss.txt": missData,
		},
	}
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tm := NewManager(repo, nil, &corev1.SliceRef{Account: "acme", Slice: "app"}, cache)
	tm.Edge = edgeClient

	res, err := tm.FetchFilesToCache(context.Background(), FetchRequest{
		CommitID: "c1",
		Targets: []RemoteReadTarget{
			{Path: "/acme/app/hit.txt", ContentHash: hitHash, Size: int64(len(hitData))},
			{Path: "/acme/app/miss.txt", ContentHash: missHash, Size: int64(len(missData))},
		},
	})
	if err != nil {
		t.Fatalf("FetchFilesToCache: %v", err)
	}
	if res.FetchedFiles != 2 {
		t.Fatalf("FetchedFiles = %d, want 2", res.FetchedFiles)
	}
	if tm.EdgeDisabled() {
		t.Fatal("partial miss should NOT trip edgeDisabled circuit breaker")
	}
	if repo.readFilesCalls != 1 || len(repo.readPaths[0]) != 1 || repo.readPaths[0][0] != "/acme/app/miss.txt" {
		t.Fatalf("expected gRPC ReadFiles only for missing target, got calls=%d paths=%v", repo.readFilesCalls, repo.readPaths)
	}
	if !cache.Exists(hitHash) || !cache.Exists(missHash) {
		t.Fatal("expected both hit and miss blobs in ObjectCache")
	}
}

func TestManagerFetchFilesToCache_CircuitBreakerOn404And503(t *testing.T) {
	t.Setenv("GS_DISABLE_EDGE_READ", "")
	for _, statusCode := range []int{http.StatusNotFound, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(statusCode), func(t *testing.T) {
			d1 := []byte("first batch blob")
			d2 := []byte("second batch blob")
			h1 := objectid.RawContentHash(d1)
			h2 := objectid.RawContentHash(d2)

			mock := newMockEdgeServer(t, nil)
			mock.mintStatus = statusCode

			edgeClient, err := NewEdgeClient(EdgeConfig{
				EdgeURL:  mock.edgeSrv.URL,
				Token:    "bearer-tok",
				SliceRef: &corev1.SliceRef{Account: "acme", Slice: "app"},
			})
			if err != nil || edgeClient == nil {
				t.Fatalf("NewEdgeClient: (%v, %v)", edgeClient, err)
			}

			repo := &fakeEdgeFallbackRepo{
				files: map[string][]byte{
					"/acme/app/1.txt": d1,
					"/acme/app/2.txt": d2,
				},
			}
			cache, err := clientcache.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			tm := NewManager(repo, nil, &corev1.SliceRef{Account: "acme", Slice: "app"}, cache)
			tm.Edge = edgeClient

			// First fetch trips the circuit breaker and falls back to gRPC.
			if _, err := tm.FetchFilesToCache(context.Background(), FetchRequest{
				CommitID: "c1",
				Targets:  []RemoteReadTarget{{Path: "/acme/app/1.txt", ContentHash: h1, Size: int64(len(d1))}},
			}); err != nil {
				t.Fatalf("first fetch: %v", err)
			}
			if !tm.EdgeDisabled() {
				t.Fatalf("expected edgeDisabled=true after HTTP %d on MintToken", statusCode)
			}
			if mock.mintCalls.Load() != 1 {
				t.Fatalf("mintCalls after first fetch = %d, want 1", mock.mintCalls.Load())
			}

			// Second fetch on the same Manager must skip edge completely.
			if _, err := tm.FetchFilesToCache(context.Background(), FetchRequest{
				CommitID: "c1",
				Targets:  []RemoteReadTarget{{Path: "/acme/app/2.txt", ContentHash: h2, Size: int64(len(d2))}},
			}); err != nil {
				t.Fatalf("second fetch: %v", err)
			}
			if mock.mintCalls.Load() != 1 {
				t.Fatalf("circuit breaker failed: mintCalls after second fetch = %d, want 1", mock.mintCalls.Load())
			}
			if repo.readFilesCalls != 2 {
				t.Fatalf("readFilesCalls = %d, want 2", repo.readFilesCalls)
			}
		})
	}
}

type fakeUploadStream struct {
	grpc.ClientStream
	buf  bytes.Buffer
	resp *corev1.UploadBlobResponse
}

func (s *fakeUploadStream) Send(chunk *corev1.UploadBlobChunk) error {
	if data := chunk.GetData(); len(data) > 0 {
		_, _ = s.buf.Write(data)
	}
	return nil
}

func (s *fakeUploadStream) CloseAndRecv() (*corev1.UploadBlobResponse, error) {
	data := s.buf.Bytes()
	h := objectid.RawContentHash(data)
	s.resp = &corev1.UploadBlobResponse{
		BlobId:      objectid.BlobID(data),
		ContentHash: h,
		Size:        int64(len(data)),
	}
	return s.resp, nil
}

type fakeUploadBlobClient struct {
	corev1.BlobServiceClient
	streamUploads atomic.Int32
	lastBytes     []byte
}

func (c *fakeUploadBlobClient) GetBlobStatus(_ context.Context, req *corev1.GetBlobStatusRequest, _ ...grpc.CallOption) (*corev1.GetBlobStatusResponse, error) {
	out := make([]*corev1.BlobRecord, 0, len(req.GetContentHashes()))
	for _, h := range req.GetContentHashes() {
		out = append(out, &corev1.BlobRecord{ContentHash: h, State: "missing"})
	}
	return &corev1.GetBlobStatusResponse{Blobs: out}, nil
}

func (c *fakeUploadBlobClient) UploadBlobStream(_ context.Context, _ ...grpc.CallOption) (corev1.BlobService_UploadBlobStreamClient, error) {
	c.streamUploads.Add(1)
	s := &fakeUploadStream{}
	return s, nil
}

func TestAttachAndUploadBlobs_StreamsLargeUncachedWorkingFileDirectly(t *testing.T) {
	dir := t.TempDir()
	largePath := filepath.Join(dir, "big.bin")
	largeData := bytes.Repeat([]byte("Z"), int(StreamThresholdBytes)+1024)
	if err := os.WriteFile(largePath, largeData, 0o644); err != nil {
		t.Fatal(err)
	}
	hash := objectid.RawContentHash(largeData)

	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	blobClient := &fakeUploadBlobClient{}
	tm := NewManager(nil, blobClient, &corev1.SliceRef{Account: "acme", Slice: "app"}, cache)
	edits := []*corev1.FileEdit{{
		Op:          "upsert",
		Path:        "/acme/app/big.bin",
		ContentHash: hash,
		Mode:        0o100644,
	}}
	working := map[string]WorkingFileRef{
		"/acme/app/big.bin": {AbsPath: largePath, Mode: 0o100644},
	}

	stats, err := tm.AttachAndUploadBlobs(context.Background(), edits, nil, working, 2)
	if err != nil {
		t.Fatalf("AttachAndUploadBlobs: %v", err)
	}
	if stats.UploadedBlobs != 1 || edits[0].BlobId == "" {
		t.Fatalf("unexpected upload result: stats=%+v edit=%+v", stats, edits[0])
	}
	if blobClient.streamUploads.Load() != 1 {
		t.Fatalf("streamUploads = %d, want 1", blobClient.streamUploads.Load())
	}
	if cache.Exists(hash) {
		t.Fatal("expected large uncached working file to stream directly without copying into ObjectCache")
	}
}

// Keep io import referenced cleanly if needed across builds.
var _ = io.EOF

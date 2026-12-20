package r2

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/server/storage"
)

func TestResolveObjectKey(t *testing.T) {
	tests := []struct {
		name    string
		prefix  string
		key     string
		want    string
		wantErr bool
	}{
		{
			name: "plain key",
			key:  "blobs/sha256/ab/cd/hash",
			want: "blobs/sha256/ab/cd/hash",
		},
		{
			name:   "prefix",
			prefix: "repo-objects",
			key:    "blobs/hash",
			want:   "repo-objects/blobs/hash",
		},
		{
			name:   "prefix with slashes",
			prefix: "/repo-objects/",
			key:    "blobs/hash",
			want:   "repo-objects/blobs/hash",
		},
		{
			name:   "nested prefix is cleaned",
			prefix: "repo//objects/",
			key:    "trees//sha256/hash.json",
			want:   "repo/objects/trees/sha256/hash.json",
		},
		{
			name:   "single leading slash matches filesystem store",
			prefix: "repo",
			key:    "/blobs/hash",
			want:   "repo/blobs/hash",
		},
		{
			name:    "empty key rejected",
			key:     "",
			wantErr: true,
		},
		{
			name:    "dot key rejected",
			key:     ".",
			wantErr: true,
		},
		{
			name:    "parent key rejected",
			key:     "..",
			wantErr: true,
		},
		{
			name:    "parent-prefixed key rejected",
			key:     "../blob",
			wantErr: true,
		},
		{
			name:    "parent after clean rejected",
			key:     "blob/../../other",
			wantErr: true,
		},
		{
			name:    "absolute key rejected after one leading slash is stripped",
			key:     "//blobs/hash",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveObjectKey(tt.prefix, tt.key)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("resolveObjectKey(%q, %q) error = nil, want error", tt.prefix, tt.key)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveObjectKey(%q, %q) error = %v", tt.prefix, tt.key, err)
			}
			if got != tt.want {
				t.Fatalf("resolveObjectKey(%q, %q) = %q, want %q", tt.prefix, tt.key, got, tt.want)
			}
		})
	}
}

func TestRangeHeader(t *testing.T) {
	tests := []struct {
		name    string
		offset  int64
		length  int64
		want    string
		wantErr bool
	}{
		{name: "full object", want: ""},
		{name: "offset only", offset: 5, want: "bytes=5-"},
		{name: "length only", length: 10, want: "bytes=0-9"},
		{name: "offset and length", offset: 5, length: 10, want: "bytes=5-14"},
		{name: "negative offset treated as zero", offset: -5, length: 10, want: "bytes=0-9"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := rangeHeader(tt.offset, tt.length)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("rangeHeader(%d, %d) error = nil, want error", tt.offset, tt.length)
				}
				return
			}
			if err != nil {
				t.Fatalf("rangeHeader(%d, %d) error = %v", tt.offset, tt.length, err)
			}
			if got != tt.want {
				t.Fatalf("rangeHeader(%d, %d) = %q, want %q", tt.offset, tt.length, got, tt.want)
			}
		})
	}
}

func TestPutStreamsReadSeekerWithContentLengthAndCopyUsesCopyObject(t *testing.T) {
	var gotMethod, gotPath, gotCopySource string
	var gotContentLength int64
	var gotBody []byte
	return404 := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotCopySource = r.Header.Get("X-Amz-Copy-Source")
		gotContentLength, _ = strconv.ParseInt(r.Header.Get("Content-Length"), 10, 64)
		body, _ := io.ReadAll(r.Body)
		gotBody = body
		if return404 {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code><Message>missing</Message></Error>`))
			return
		}
		if gotCopySource != "" {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><CopyObjectResult><ETag>"abc"</ETag></CopyObjectResult>`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	store, err := New(Config{
		Endpoint:        srv.URL,
		Region:          "auto",
		Bucket:          "gitslice-test",
		Prefix:          "env",
		AccessKeyID:     "test-key",
		SecretAccessKey: "test-secret",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	// Put via *os.File (io.ReadSeeker) sends explicit Content-Length without chunking.
	tmpPath := filepath.Join(t.TempDir(), "staged.bin")
	payload := bytes.Repeat([]byte("abcd"), 256)
	if err := os.WriteFile(tmpPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(tmpPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	if err := store.Put(context.Background(), "staging/u1", f); err != nil {
		t.Fatalf("Put(*os.File) error = %v", err)
	}
	if gotMethod != http.MethodPut || gotPath != "/gitslice-test/env/staging/u1" {
		t.Fatalf("Put request = %s %s", gotMethod, gotPath)
	}
	if gotContentLength != int64(len(payload)) {
		t.Fatalf("Content-Length = %d, want %d", gotContentLength, len(payload))
	}
	if !bytes.Equal(gotBody, payload) {
		t.Fatalf("Put body mismatch: got %d bytes, want %d", len(gotBody), len(payload))
	}

	// Copy sends server-side X-Amz-Copy-Source with encoded source key.
	if err := store.Copy(context.Background(), "blobs/sha256/ab/cd/abcd", "staging/u 1:2"); err != nil {
		t.Fatalf("Copy() error = %v", err)
	}
	if gotPath != "/gitslice-test/env/blobs/sha256/ab/cd/abcd" {
		t.Fatalf("Copy target path = %q", gotPath)
	}
	if want := "gitslice-test/env/staging/u%201:2"; gotCopySource != want {
		t.Fatalf("X-Amz-Copy-Source = %q, want %q", gotCopySource, want)
	}

	// Copy missing source maps to storage.ErrNotFound.
	return404 = true
	if err := store.Copy(context.Background(), "blobs/dst", "staging/missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Copy(missing) error = %v, want storage.ErrNotFound", err)
	}
}

func TestConfigFromEnvPrefersS3OverR2(t *testing.T) {
	t.Setenv("R2_ENDPOINT", "https://r2.example.com")
	t.Setenv("R2_REGION", "auto")
	t.Setenv("R2_BUCKET", "r2-bucket")
	t.Setenv("R2_PREFIX", "r2-prefix")
	t.Setenv("R2_ACCESS_KEY_ID", "r2-key")
	t.Setenv("R2_SECRET_ACCESS_KEY", "r2-secret")
	t.Setenv("R2_USE_PATH_STYLE", "false")

	gotR2 := ConfigFromEnv()
	if gotR2.Bucket != "r2-bucket" || gotR2.Endpoint != "https://r2.example.com" || gotR2.AccessKeyID != "r2-key" || gotR2.UsePathStyle {
		t.Fatalf("R2 fallback ConfigFromEnv() = %+v", gotR2)
	}

	t.Setenv("S3_ENDPOINT", "http://minio:9000")
	t.Setenv("S3_REGION", "us-west-2")
	t.Setenv("S3_BUCKET", "s3-bucket")
	t.Setenv("S3_PREFIX", "s3-prefix")
	t.Setenv("S3_ACCESS_KEY_ID", "s3-key")
	t.Setenv("S3_SECRET_ACCESS_KEY", "s3-secret")
	t.Setenv("S3_USE_PATH_STYLE", "true")

	gotS3 := ConfigFromEnv()
	if gotS3.Bucket != "s3-bucket" || gotS3.Region != "us-west-2" || gotS3.Endpoint != "http://minio:9000" ||
		gotS3.Prefix != "s3-prefix" || gotS3.AccessKeyID != "s3-key" || gotS3.SecretAccessKey != "s3-secret" || !gotS3.UsePathStyle {
		t.Fatalf("S3 ConfigFromEnv() = %+v", gotS3)
	}
}

func TestNewSupportsAmbientCredentialsAndOptionalEndpoint(t *testing.T) {
	if _, err := New(Config{Bucket: "b", AccessKeyID: "only-key"}); err == nil {
		t.Fatal("expected error when only AccessKeyID is set")
	}
	if _, err := New(Config{Bucket: "b", AccessKeyID: "k", SecretAccessKey: "s"}); err == nil {
		t.Fatal("expected error when both endpoint and region are unset")
	}
	// AWS S3 mode with optional endpoint and explicit region.
	if _, err := New(Config{Bucket: "aws-bucket", Region: "us-east-1", AccessKeyID: "k", SecretAccessKey: "s"}); err != nil {
		t.Fatalf("AWS S3 mode with static creds failed: %v", err)
	}
	// Ambient credentials path (AWS_* env vars / IRSA / IAM role).
	t.Setenv("AWS_ACCESS_KEY_ID", "ambient-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "ambient-secret")
	t.Setenv("AWS_REGION", "us-west-2")
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	store, err := New(Config{
		Endpoint:     srv.URL,
		Bucket:       "ambient-bucket",
		UsePathStyle: true,
	})
	if err != nil {
		t.Fatalf("New(ambient) error = %v", err)
	}
	if err := store.Put(context.Background(), "blobs/hello", bytes.NewReader([]byte("hi"))); err != nil {
		t.Fatalf("Put(ambient) error = %v", err)
	}
	if gotAuth == "" || !bytes.Contains([]byte(gotAuth), []byte("ambient-key")) {
		t.Fatalf("expected ambient credentials in Authorization header, got %q", gotAuth)
	}
}

type fakeS3MultipartServer struct {
	mu             sync.Mutex
	putCount       int
	createCount    int
	completeCount  int
	abortCount     int
	abortedIDs     []string
	failPartNumber int
	objects        map[string][]byte
	uploads        map[string]map[int][]byte
	nextID         atomic.Int64
}

func newFakeS3MultipartServer() *fakeS3MultipartServer {
	return &fakeS3MultipartServer{
		objects: make(map[string][]byte),
		uploads: make(map[string]map[int][]byte),
	}
}

func (f *fakeS3MultipartServer) handler(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	q := r.URL.Query()
	key := r.URL.Path

	f.mu.Lock()
	defer f.mu.Unlock()

	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		f.createCount++
		id := fmt.Sprintf("up-%d", f.nextID.Add(1))
		f.uploads[id] = make(map[int][]byte)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><InitiateMultipartUploadResult><Bucket>b</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, key, id)
	case r.Method == http.MethodPut && q.Has("uploadId"):
		id := q.Get("uploadId")
		partNum, _ := strconv.Atoi(q.Get("partNumber"))
		if f.failPartNumber > 0 && partNum == f.failPartNumber {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>InternalError</Code><Message>injected</Message></Error>`))
			return
		}
		cl, _ := strconv.ParseInt(r.Header.Get("Content-Length"), 10, 64)
		if cl != int64(len(body)) {
			w.WriteHeader(http.StatusLengthRequired)
			return
		}
		f.uploads[id][partNum] = body
		w.Header().Set("ETag", fmt.Sprintf(`"etag-%d"`, partNum))
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPost && q.Has("uploadId"):
		f.completeCount++
		id := q.Get("uploadId")
		var req struct {
			Parts []struct {
				PartNumber int    `xml:"PartNumber"`
				ETag       string `xml:"ETag"`
			} `xml:"Part"`
		}
		if err := xml.Unmarshal(body, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var assembled bytes.Buffer
		prev := 0
		for _, p := range req.Parts {
			if p.PartNumber <= prev {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			prev = p.PartNumber
			wantETag := fmt.Sprintf(`"etag-%d"`, p.PartNumber)
			if strings.TrimSpace(p.ETag) != wantETag {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			assembled.Write(f.uploads[id][p.PartNumber])
		}
		f.objects[key] = assembled.Bytes()
		delete(f.uploads, id)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><CompleteMultipartUploadResult><ETag>"final"</ETag></CompleteMultipartUploadResult>`)
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		f.abortCount++
		id := q.Get("uploadId")
		f.abortedIDs = append(f.abortedIDs, id)
		delete(f.uploads, id)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut:
		f.putCount++
		cl, _ := strconv.ParseInt(r.Header.Get("Content-Length"), 10, 64)
		if cl != int64(len(body)) {
			w.WriteHeader(http.StatusLengthRequired)
			return
		}
		f.objects[key] = body
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusNotImplemented)
	}
}

type nonSeekReader struct {
	r io.Reader
}

func (n nonSeekReader) Read(p []byte) (int, error) { return n.r.Read(p) }

type failingReader struct {
	data []byte
	pos  int
	err  error
}

func (f *failingReader) Read(p []byte) (int, error) {
	if f.pos >= len(f.data) {
		return 0, f.err
	}
	n := copy(p, f.data[f.pos:])
	f.pos += n
	return n, nil
}

func TestPutMultipartStreamingAndBoundaries(t *testing.T) {
	fake := newFakeS3MultipartServer()
	srv := httptest.NewServer(http.HandlerFunc(fake.handler))
	defer srv.Close()

	store, err := New(Config{
		Endpoint:             srv.URL,
		Region:               "auto",
		Bucket:               "b",
		AccessKeyID:          "k",
		SecretAccessKey:      "s",
		UsePathStyle:         true,
		MultipartPartBytes:   1024,
		MultipartConcurrency: 3,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	// 1. Small non-seekable objects (0 bytes and exact boundary 1024 bytes) use single PutObject.
	for _, tc := range []struct {
		key  string
		data []byte
	}{
		{key: "blobs/empty", data: nil},
		{key: "blobs/exact", data: bytes.Repeat([]byte("x"), 1024)},
	} {
		if err := store.Put(context.Background(), tc.key, nonSeekReader{r: bytes.NewReader(tc.data)}); err != nil {
			t.Fatalf("Put(%s) error = %v", tc.key, err)
		}
		got := fake.objects["/b/"+tc.key]
		if !bytes.Equal(got, tc.data) {
			t.Fatalf("Put(%s) body mismatch: got %d bytes, want %d", tc.key, len(got), len(tc.data))
		}
	}
	if fake.createCount != 0 || fake.putCount != 2 {
		t.Fatalf("small objects triggered multipart: create=%d put=%d", fake.createCount, fake.putCount)
	}

	// 2. Non-seekable stream > partSize (3500 bytes -> 4 parts) uses streaming multipart upload.
	nonSeekPayload := make([]byte, 3500)
	for i := range nonSeekPayload {
		nonSeekPayload[i] = byte((i*31 + 7) & 0xff)
	}
	pr, pw := io.Pipe()
	go func() {
		for off := 0; off < len(nonSeekPayload); off += 257 {
			end := min(off+257, len(nonSeekPayload))
			_, _ = pw.Write(nonSeekPayload[off:end])
		}
		_ = pw.Close()
	}()
	if err := store.Put(context.Background(), "blobs/pipe-big", pr); err != nil {
		t.Fatalf("Put(pipe-big) error = %v", err)
	}
	if !bytes.Equal(fake.objects["/b/blobs/pipe-big"], nonSeekPayload) {
		t.Fatalf("pipe-big reassembled payload mismatch")
	}
	if fake.createCount != 1 || fake.completeCount != 1 {
		t.Fatalf("pipe-big multipart counts: create=%d complete=%d, want 1/1", fake.createCount, fake.completeCount)
	}

	// 3. Seekable reader > partSize (5120 bytes -> 5 parts) also uses parallel multipart upload.
	seekPayload := make([]byte, 5120)
	for i := range seekPayload {
		seekPayload[i] = byte((i*17 + 3) & 0xff)
	}
	if err := store.Put(context.Background(), "blobs/seek-big", bytes.NewReader(seekPayload)); err != nil {
		t.Fatalf("Put(seek-big) error = %v", err)
	}
	if !bytes.Equal(fake.objects["/b/blobs/seek-big"], seekPayload) {
		t.Fatalf("seek-big reassembled payload mismatch")
	}
	if fake.createCount != 2 || fake.completeCount != 2 {
		t.Fatalf("seek-big multipart counts: create=%d complete=%d, want 2/2", fake.createCount, fake.completeCount)
	}
}

func TestPutMultipartAbortsOnPartOrReaderError(t *testing.T) {
	fake := newFakeS3MultipartServer()
	fake.failPartNumber = 2
	srv := httptest.NewServer(http.HandlerFunc(fake.handler))
	defer srv.Close()

	store, err := New(Config{
		Endpoint:             srv.URL,
		Region:               "auto",
		Bucket:               "b",
		AccessKeyID:          "k",
		SecretAccessKey:      "s",
		UsePathStyle:         true,
		MultipartPartBytes:   512,
		MultipartConcurrency: 2,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	// Part 2 fails -> must abort multipart upload.
	if err := store.Put(context.Background(), "blobs/fail-part", nonSeekReader{r: bytes.NewReader(bytes.Repeat([]byte("a"), 2000))}); err == nil {
		t.Fatal("expected error when part 2 fails")
	}
	if fake.abortCount != 1 {
		t.Fatalf("abortCount after part failure = %d, want 1", fake.abortCount)
	}

	// Reader fails mid-stream after part 1 -> must abort multipart upload.
	fake.failPartNumber = 0
	fr := &failingReader{data: bytes.Repeat([]byte("b"), 700), err: errors.New("broken pipe")}
	if err := store.Put(context.Background(), "blobs/fail-read", fr); err == nil {
		t.Fatal("expected error when reader fails mid-stream")
	}
	if fake.abortCount != 2 {
		t.Fatalf("abortCount after reader failure = %d, want 2", fake.abortCount)
	}
}

func TestPutOmitsAcceptEncodingFromSigV4SignedHeaders(t *testing.T) {
	var gotAuth, gotAcceptEnc string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAcceptEnc = r.Header.Get("Accept-Encoding")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	store, err := New(Config{
		Endpoint:        srv.URL,
		Region:          "us-west1",
		Bucket:          "gcs-interop-bucket",
		AccessKeyID:     "GOOG1ETEST",
		SecretAccessKey: "secret",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if err := store.Put(context.Background(), "trees/test.json", bytes.NewReader([]byte("{}"))); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if strings.Contains(strings.ToLower(gotAuth), "accept-encoding") {
		t.Fatalf("Accept-Encoding must not be in SigV4 SignedHeaders (breaks GCS S3-interop via GFE): %q", gotAuth)
	}
	if gotAcceptEnc == "identity" {
		t.Fatalf("Accept-Encoding should be stripped before signing, got %q", gotAcceptEnc)
	}
}

func TestListObjectsPaginationAndPrefixStripping(t *testing.T) {
	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 2, 11, 30, 0, 0, time.UTC)
	t3 := time.Date(2026, 12, 3, 12, 45, 0, 0, time.UTC)

	var gotPrefixes []string
	var gotTokens []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		if q.Get("list-type") != "2" {
			t.Errorf("expected list-type=2, got %q", q.Get("list-type"))
		}
		gotPrefixes = append(gotPrefixes, q.Get("prefix"))
		tok := q.Get("continuation-token")
		gotTokens = append(gotTokens, tok)
		w.Header().Set("Content-Type", "application/xml")
		if tok == "" {
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult>
  <Name>b</Name>
  <IsTruncated>true</IsTruncated>
  <NextContinuationToken>page-2</NextContinuationToken>
  <Contents>
    <Key>env/blobs/chunks/aa</Key>
    <Size>123</Size>
    <LastModified>%s</LastModified>
  </Contents>
  <Contents>
    <Key>env/blobs/chunks/bb</Key>
    <Size>456</Size>
    <LastModified>%s</LastModified>
  </Contents>
</ListBucketResult>`, t1.Format(time.RFC3339), t2.Format(time.RFC3339))
			return
		}
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult>
  <Name>b</Name>
  <IsTruncated>false</IsTruncated>
  <Contents>
    <Key>env/blobs/chunks/cc</Key>
    <Size>789</Size>
    <LastModified>%s</LastModified>
  </Contents>
</ListBucketResult>`, t3.Format(time.RFC3339))
	}))
	defer srv.Close()

	store, err := New(Config{
		Endpoint:        srv.URL,
		Region:          "auto",
		Bucket:          "b",
		Prefix:          "/env/",
		AccessKeyID:     "k",
		SecretAccessKey: "s",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	objs, err := store.ListObjects(context.Background(), "blobs/chunks/")
	if err != nil {
		t.Fatalf("ListObjects() error = %v", err)
	}
	if len(gotPrefixes) != 2 || gotPrefixes[0] != "env/blobs/chunks/" || gotPrefixes[1] != "env/blobs/chunks/" {
		t.Fatalf("prefixes = %v, want [env/blobs/chunks/ env/blobs/chunks/]", gotPrefixes)
	}
	if len(gotTokens) != 2 || gotTokens[0] != "" || gotTokens[1] != "page-2" {
		t.Fatalf("continuation tokens = %v, want [\"\" \"page-2\"]", gotTokens)
	}
	want := []storage.ObjectInfo{
		{Key: "blobs/chunks/aa", Size: 123, LastModified: t1},
		{Key: "blobs/chunks/bb", Size: 456, LastModified: t2},
		{Key: "blobs/chunks/cc", Size: 789, LastModified: t3},
	}
	if len(objs) != len(want) {
		t.Fatalf("ListObjects() len = %d, want %d: %+v", len(objs), len(want), objs)
	}
	for i := range want {
		if objs[i].Key != want[i].Key || objs[i].Size != want[i].Size || !objs[i].LastModified.Equal(want[i].LastModified) {
			t.Fatalf("objs[%d] = %+v, want %+v", i, objs[i], want[i])
		}
	}

	if _, err := store.ListObjects(context.Background(), "../escape"); err == nil {
		t.Fatal("expected error for parent-traversal prefix")
	}
}

func TestDeleteBatchChunkingAndErrorHandling(t *testing.T) {
	type deleteReq struct {
		Quiet   bool `xml:"Quiet"`
		Objects []struct {
			Key string `xml:"Key"`
		} `xml:"Object"`
	}

	var mu sync.Mutex
	var batchSizes []int
	var firstKeys []string
	returnNoSuchKey := true
	returnAccessDenied := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !r.URL.Query().Has("delete") {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req deleteReq
		if err := xml.Unmarshal(body, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		batchSizes = append(batchSizes, len(req.Objects))
		if len(req.Objects) > 0 {
			firstKeys = append(firstKeys, req.Objects[0].Key)
		}
		noSuch := returnNoSuchKey
		denied := returnAccessDenied
		mu.Unlock()

		w.Header().Set("Content-Type", "application/xml")
		if denied {
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<DeleteResult>
  <Error><Key>env/k/0</Key><Code>AccessDenied</Code><Message>denied</Message></Error>
</DeleteResult>`))
			return
		}
		if noSuch {
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<DeleteResult>
  <Error><Key>env/k/0</Key><Code>NoSuchKey</Code><Message>missing</Message></Error>
</DeleteResult>`))
			return
		}
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><DeleteResult></DeleteResult>`))
	}))
	defer srv.Close()

	store, err := New(Config{
		Endpoint:        srv.URL,
		Region:          "auto",
		Bucket:          "b",
		Prefix:          "env",
		AccessKeyID:     "k",
		SecretAccessKey: "s",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	// Empty batch makes 0 HTTP requests.
	if err := store.DeleteBatch(context.Background(), nil); err != nil {
		t.Fatalf("DeleteBatch(nil) error = %v", err)
	}
	if len(batchSizes) != 0 {
		t.Fatalf("expected 0 requests for empty batch, got %d", len(batchSizes))
	}

	// 2,500 unique keys + 5 duplicates -> 3 chunks (1000, 1000, 500), NoSuchKey ignored.
	keys := make([]string, 0, 2505)
	for i := 0; i < 2500; i++ {
		keys = append(keys, fmt.Sprintf("k/%d", i))
	}
	keys = append(keys, "k/0", "k/1", "k/2", "k/3", "k/4")

	if err := store.DeleteBatch(context.Background(), keys); err != nil {
		t.Fatalf("DeleteBatch(2505) error = %v", err)
	}
	if len(batchSizes) != 3 || batchSizes[0] != 1000 || batchSizes[1] != 1000 || batchSizes[2] != 500 {
		t.Fatalf("batchSizes = %v, want [1000 1000 500]", batchSizes)
	}
	if firstKeys[0] != "env/k/0" || firstKeys[1] != "env/k/1000" || firstKeys[2] != "env/k/2000" {
		t.Fatalf("firstKeys = %v", firstKeys)
	}

	// Non-NoSuchKey per-key error fails the call.
	mu.Lock()
	returnNoSuchKey = false
	returnAccessDenied = true
	mu.Unlock()
	if err := store.DeleteBatch(context.Background(), []string{"k/0"}); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("expected AccessDenied error, got %v", err)
	}
}

func TestPutIfAbsentSendsIfNoneMatchAndIgnores412(t *testing.T) {
	var mu sync.Mutex
	objects := map[string][]byte{}
	var ifNoneMatchHeaders []string
	var abortCount int
	failWith500 := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		q := r.URL.Query()
		mu.Lock()
		defer mu.Unlock()

		if failWith500 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>InternalError</Code><Message>boom</Message></Error>`))
			return
		}

		switch {
		case r.Method == http.MethodPost && q.Has("uploads"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><InitiateMultipartUploadResult><Bucket>b</Bucket><Key>k</Key><UploadId>up-1</UploadId></InitiateMultipartUploadResult>`))
		case r.Method == http.MethodPut && q.Has("uploadId"):
			partNum := q.Get("partNumber")
			w.Header().Set("ETag", fmt.Sprintf(`"etag-%s"`, partNum))
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && q.Has("uploadId"):
			inm := r.Header.Get("If-None-Match")
			ifNoneMatchHeaders = append(ifNoneMatchHeaders, inm)
			if inm == "*" {
				if _, exists := objects[r.URL.Path]; exists {
					w.WriteHeader(http.StatusPreconditionFailed)
					_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>PreconditionFailed</Code><Message>exists</Message></Error>`))
					return
				}
			}
			objects[r.URL.Path] = []byte("multipart-done")
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><CompleteMultipartUploadResult><ETag>"final"</ETag></CompleteMultipartUploadResult>`))
		case r.Method == http.MethodDelete && q.Has("uploadId"):
			abortCount++
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPut:
			inm := r.Header.Get("If-None-Match")
			ifNoneMatchHeaders = append(ifNoneMatchHeaders, inm)
			if inm == "*" {
				if _, exists := objects[r.URL.Path]; exists {
					w.WriteHeader(http.StatusPreconditionFailed)
					_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>PreconditionFailed</Code><Message>exists</Message></Error>`))
					return
				}
			}
			objects[r.URL.Path] = body
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotImplemented)
		}
	}))
	defer srv.Close()

	store, err := New(Config{
		Endpoint:           srv.URL,
		Region:             "auto",
		Bucket:             "b",
		AccessKeyID:        "k",
		SecretAccessKey:    "s",
		UsePathStyle:       true,
		MultipartPartBytes: 512,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	// First PutIfAbsent (seekable) creates the object.
	if err := store.PutIfAbsent(context.Background(), "automation-specs/v1/abc.json.gz", bytes.NewReader([]byte("v1"))); err != nil {
		t.Fatalf("PutIfAbsent(first) error = %v", err)
	}
	// Second PutIfAbsent (non-seekable) hits 412 PreconditionFailed -> nil, original bytes preserved.
	if err := store.PutIfAbsent(context.Background(), "automation-specs/v1/abc.json.gz", nonSeekReader{r: bytes.NewReader([]byte("v2"))}); err != nil {
		t.Fatalf("PutIfAbsent(duplicate) error = %v", err)
	}
	if got := string(objects["/b/automation-specs/v1/abc.json.gz"]); got != "v1" {
		t.Fatalf("existing object was overwritten: got %q, want %q", got, "v1")
	}

	// Multipart PutIfAbsent when key already exists hits 412 on CompleteMultipartUpload -> aborts & returns nil.
	objects["/b/automation-specs/v1/big.json.gz"] = []byte("already-there")
	if err := store.PutIfAbsent(context.Background(), "automation-specs/v1/big.json.gz", bytes.NewReader(bytes.Repeat([]byte("z"), 1200))); err != nil {
		t.Fatalf("PutIfAbsent(multipart duplicate) error = %v", err)
	}
	if abortCount != 1 {
		t.Fatalf("abortCount after multipart 412 = %d, want 1", abortCount)
	}
	for i, h := range ifNoneMatchHeaders {
		if h != "*" {
			t.Fatalf("request %d If-None-Match = %q, want %q", i, h, "*")
		}
	}

	// Non-412 server error still propagates.
	mu.Lock()
	failWith500 = true
	mu.Unlock()
	if err := store.PutIfAbsent(context.Background(), "automation-specs/v1/err.json.gz", bytes.NewReader([]byte("x"))); err == nil {
		t.Fatal("expected HTTP 500 error to propagate")
	}
}

func TestGetStatAndHeadObject(t *testing.T) {
	payload := bytes.Repeat([]byte("a"), 1234)
	var headCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			headCalls++
			if r.URL.Path == "/b/env/missing" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	store, err := New(Config{
		Endpoint:        srv.URL,
		Region:          "auto",
		Bucket:          "b",
		Prefix:          "env",
		AccessKeyID:     "k",
		SecretAccessKey: "s",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	rc, err := store.Get(context.Background(), "packs/blobs/p1.pack", 0, 0)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	defer rc.Close()
	statter, ok := rc.(interface{ Stat() (os.FileInfo, error) })
	if !ok {
		t.Fatalf("Get() reader %T does not implement Stat() (os.FileInfo, error)", rc)
	}
	fi, err := statter.Stat()
	if err != nil || fi.Size() != int64(len(payload)) {
		t.Fatalf("Stat() = (%v, %v), want size %d", fi, err, len(payload))
	}

	sz, err := store.Stat(context.Background(), "packs/blobs/p1.pack")
	if err != nil || sz != int64(len(payload)) {
		t.Fatalf("Store.Stat() = (%d, %v), want (%d, nil)", sz, err, len(payload))
	}
	if _, err := store.Stat(context.Background(), "missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Store.Stat(missing) err = %v, want storage.ErrNotFound", err)
	}
	if headCalls != 2 {
		t.Fatalf("headCalls = %d, want 2", headCalls)
	}
}

func TestPresignGetAndRange(t *testing.T) {
	store, err := New(Config{
		Endpoint:        "https://r2.example.com",
		Region:          "auto",
		Bucket:          "gitslice-test",
		Prefix:          "/env/prod/",
		AccessKeyID:     "test-key",
		SecretAccessKey: "test-secret",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	rawURL, ok, err := store.PresignGet(context.Background(), "blobs/sha256/ab/cd/abcd", 2*time.Minute)
	if err != nil || !ok {
		t.Fatalf("PresignGet() = (%q, %v, %v), want ok=true, err=nil", rawURL, ok, err)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", rawURL, err)
	}
	if parsed.Host != "r2.example.com" {
		t.Fatalf("presigned host = %q, want r2.example.com", parsed.Host)
	}
	if parsed.Path != "/gitslice-test/env/prod/blobs/sha256/ab/cd/abcd" {
		t.Fatalf("presigned path = %q", parsed.Path)
	}
	q := parsed.Query()
	if q.Get("X-Amz-Signature") == "" {
		t.Fatalf("missing X-Amz-Signature in %q", rawURL)
	}
	if q.Get("X-Amz-Expires") != "120" {
		t.Fatalf("X-Amz-Expires = %q, want 120", q.Get("X-Amz-Expires"))
	}
	if strings.Contains(strings.ToLower(q.Get("X-Amz-SignedHeaders")), "range") {
		t.Fatalf("full PresignGet should not sign range header: %q", q.Get("X-Amz-SignedHeaders"))
	}

	// Range presigning signs the Range header (offset=10, length=25 -> bytes=10-34).
	rangeURL, ok, err := store.PresignGetRange(context.Background(), "packs/blobs/p1.pack", 10, 25, 90*time.Second)
	if err != nil || !ok {
		t.Fatalf("PresignGetRange() = (%q, %v, %v)", rangeURL, ok, err)
	}
	parsedRange, err := url.Parse(rangeURL)
	if err != nil {
		t.Fatalf("url.Parse(rangeURL): %v", err)
	}
	if parsedRange.Path != "/gitslice-test/env/prod/packs/blobs/p1.pack" {
		t.Fatalf("range presigned path = %q", parsedRange.Path)
	}
	rq := parsedRange.Query()
	if rq.Get("X-Amz-Signature") == "" || rq.Get("X-Amz-Expires") != "90" {
		t.Fatalf("unexpected range presign query: %v", rq)
	}
	if !strings.Contains(strings.ToLower(rq.Get("X-Amz-SignedHeaders")), "range") {
		t.Fatalf("expected range in X-Amz-SignedHeaders, got %q", rq.Get("X-Amz-SignedHeaders"))
	}

	// Default TTL when ttl <= 0.
	defaultURL, ok, err := store.PresignGet(context.Background(), "blobs/default-ttl", 0)
	if err != nil || !ok {
		t.Fatalf("PresignGet(ttl=0) = (%q, %v, %v)", defaultURL, ok, err)
	}
	if dq, _ := url.Parse(defaultURL); dq.Query().Get("X-Amz-Expires") != "300" {
		t.Fatalf("default X-Amz-Expires = %q, want 300", dq.Query().Get("X-Amz-Expires"))
	}

	// Invalid key rejected.
	if _, ok, err := store.PresignGet(context.Background(), "../escape", time.Minute); err == nil || ok {
		t.Fatalf("expected error for invalid key, got ok=%v err=%v", ok, err)
	}
}

func TestDeleteBatchChunksQuietAndIgnoresNoSuchKey(t *testing.T) {
	var mu sync.Mutex
	var batchSizes []int
	var allDeleted []string
	var sawNonQuiet bool
	injectAccessDenied := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !r.URL.Query().Has("delete") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var req struct {
			Quiet   bool `xml:"Quiet"`
			Objects []struct {
				Key string `xml:"Key"`
			} `xml:"Object"`
		}
		if err := xml.Unmarshal(body, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		if !req.Quiet {
			sawNonQuiet = true
		}
		batchSizes = append(batchSizes, len(req.Objects))
		for _, o := range req.Objects {
			allDeleted = append(allDeleted, o.Key)
		}
		failDenied := injectAccessDenied
		mu.Unlock()

		w.Header().Set("Content-Type", "application/xml")
		if failDenied {
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><DeleteResult><Error><Key>env/blobs/k0</Key><Code>AccessDenied</Code><Message>denied</Message></Error></DeleteResult>`))
			return
		}
		// Include a NoSuchKey error entry to verify it is ignored cleanly.
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><DeleteResult><Error><Key>env/blobs/missing</Key><Code>NoSuchKey</Code><Message>not found</Message></Error></DeleteResult>`))
	}))
	defer srv.Close()

	store, err := New(Config{
		Endpoint:        srv.URL,
		Region:          "auto",
		Bucket:          "b",
		Prefix:          "env",
		AccessKeyID:     "k",
		SecretAccessKey: "s",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	// Empty batch is a no-op.
	if err := store.DeleteBatch(context.Background(), nil); err != nil {
		t.Fatalf("DeleteBatch(nil) error = %v", err)
	}
	if len(batchSizes) != 0 {
		t.Fatalf("expected 0 requests for empty DeleteBatch, got %v", batchSizes)
	}

	// 2,050 unique keys (+ 2 duplicates) -> 3 chunks: 1000, 1000, 50.
	keys := make([]string, 0, 2052)
	for i := 0; i < 2050; i++ {
		keys = append(keys, fmt.Sprintf("blobs/k%04d", i))
	}
	keys = append(keys, "blobs/k0000", "blobs/k0001")

	if err := store.DeleteBatch(context.Background(), keys); err != nil {
		t.Fatalf("DeleteBatch(2050) error = %v", err)
	}
	if sawNonQuiet {
		t.Fatal("DeleteBatch did not set Quiet=true")
	}
	if len(batchSizes) != 3 || batchSizes[0] != 1000 || batchSizes[1] != 1000 || batchSizes[2] != 50 {
		t.Fatalf("batchSizes = %v, want [1000 1000 50]", batchSizes)
	}
	if len(allDeleted) != 2050 || allDeleted[0] != "env/blobs/k0000" || allDeleted[2049] != "env/blobs/k2049" {
		t.Fatalf("unexpected deleted keys count=%d first=%q last=%q", len(allDeleted), allDeleted[0], allDeleted[len(allDeleted)-1])
	}

	// Invalid key fails closed before making any HTTP call.
	prevCalls := len(batchSizes)
	if err := store.DeleteBatch(context.Background(), []string{"blobs/ok", "../escape"}); err == nil {
		t.Fatal("expected error for invalid key in DeleteBatch")
	}
	if len(batchSizes) != prevCalls {
		t.Fatal("DeleteBatch issued HTTP request despite invalid key")
	}

	// Non-NoSuchKey error surfaces cleanly.
	mu.Lock()
	injectAccessDenied = true
	mu.Unlock()
	if err := store.DeleteBatch(context.Background(), []string{"blobs/k0"}); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("expected AccessDenied error, got %v", err)
	}
}

func TestWalkObjectsAndListObjectsPaginationAndPrefixStripping(t *testing.T) {
	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 2, 11, 30, 0, 0, time.UTC)
	t3 := time.Date(2026, 12, 3, 12, 45, 0, 0, time.UTC)

	var pageCalls atomic.Int32
	var gotPrefixes []string
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Query().Get("list-type") != "2" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		pageCalls.Add(1)
		q := r.URL.Query()
		mu.Lock()
		gotPrefixes = append(gotPrefixes, q.Get("prefix"))
		mu.Unlock()

		w.Header().Set("Content-Type", "application/xml")
		switch q.Get("continuation-token") {
		case "":
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult>
  <Name>b</Name>
  <IsTruncated>true</IsTruncated>
  <NextContinuationToken>tok-page-2</NextContinuationToken>
  <Contents><Key>env/prod/blobs/a</Key><Size>11</Size><LastModified>%s</LastModified></Contents>
  <Contents><Key>env/prod/blobs/b</Key><Size>22</Size><LastModified>%s</LastModified></Contents>
</ListBucketResult>`, t1.Format(time.RFC3339), t2.Format(time.RFC3339))
		case "tok-page-2":
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult>
  <Name>b</Name>
  <IsTruncated>false</IsTruncated>
  <Contents><Key>env/prod/blobs/c</Key><Size>33</Size><LastModified>%s</LastModified></Contents>
</ListBucketResult>`, t3.Format(time.RFC3339))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	store, err := New(Config{
		Endpoint:        srv.URL,
		Region:          "auto",
		Bucket:          "b",
		Prefix:          "/env//prod/",
		AccessKeyID:     "k",
		SecretAccessKey: "s",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	listed, err := store.ListObjects(context.Background(), "blobs/")
	if err != nil {
		t.Fatalf("ListObjects() error = %v", err)
	}
	if len(listed) != 3 {
		t.Fatalf("ListObjects() len = %d, want 3: %+v", len(listed), listed)
	}
	want := []storage.ObjectInfo{
		{Key: "blobs/a", Size: 11, LastModified: t1},
		{Key: "blobs/b", Size: 22, LastModified: t2},
		{Key: "blobs/c", Size: 33, LastModified: t3},
	}
	for i := range want {
		if listed[i].Key != want[i].Key || listed[i].Size != want[i].Size || !listed[i].LastModified.Equal(want[i].LastModified) {
			t.Fatalf("listed[%d] = %+v, want %+v", i, listed[i], want[i])
		}
	}
	if pageCalls.Load() != 2 {
		t.Fatalf("pageCalls = %d, want 2", pageCalls.Load())
	}
	if gotPrefixes[0] != "env/prod/blobs/" {
		t.Fatalf("ListObjectsV2 prefix = %q, want env/prod/blobs/", gotPrefixes[0])
	}
}

func TestNotFoundWrapsBothStorageErrNotFoundAndFSErrNotExist(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusNotFound)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`))
		}
	}))
	defer srv.Close()

	store, err := New(Config{
		Endpoint:        srv.URL,
		Region:          "auto",
		Bucket:          "b",
		Prefix:          "prod",
		AccessKeyID:     "k",
		SecretAccessKey: "s",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx := context.Background()
	checkNotFound := func(op string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected error, got nil", op)
		}
		if !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("%s: errors.Is(err, storage.ErrNotFound) = false (%v)", op, err)
		}
		if !errors.Is(err, fs.ErrNotExist) || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: errors.Is(err, fs.ErrNotExist/os.ErrNotExist) = false (%v)", op, err)
		}
		if !strings.HasPrefix(err.Error(), "not found: ") {
			t.Fatalf("%s: unexpected error string %q", op, err.Error())
		}
	}

	_, err = store.Get(ctx, "blobs/sha256:missing", 0, 0)
	checkNotFound("Get", err)

	_, err = store.Stat(ctx, "packs/trees/missing.pack")
	checkNotFound("Stat", err)

	err = store.Copy(ctx, "blobs/sha256:dst", "staging/missing")
	checkNotFound("Copy", err)
}

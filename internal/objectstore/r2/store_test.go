package r2

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"gitslice.io/gitslice/internal/storage"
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

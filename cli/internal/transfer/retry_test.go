package transfer

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func TestIsTransientRPCError(t *testing.T) {
	transient := []error{
		io.EOF,
		io.ErrUnexpectedEOF,
		grpcstatus.Error(codes.Unavailable, "connection closed"),
		grpcstatus.Error(codes.DeadlineExceeded, "hop timeout"),
		grpcstatus.Error(codes.Aborted, "conflict"),
		grpcstatus.Error(codes.Internal, "stream terminated by RST_STREAM"),
		grpcstatus.Error(codes.Unknown, "EOF"),
		errors.New("read tcp: connection reset by peer"),
	}
	for _, err := range transient {
		if !IsTransientRPCError(err) {
			t.Errorf("IsTransientRPCError(%v) = false, want true", err)
		}
	}

	nonTransient := []error{
		nil,
		context.Canceled,
		grpcstatus.Error(codes.InvalidArgument, "bad hash"),
		grpcstatus.Error(codes.PermissionDenied, "forbidden"),
		grpcstatus.Error(codes.Unauthenticated, "expired"),
		grpcstatus.Error(codes.NotFound, "missing"),
		grpcstatus.Error(codes.Unimplemented, "unsupported"),
		grpcstatus.Error(codes.ResourceExhausted, "blob too large"),
		grpcstatus.Error(codes.FailedPrecondition, "stale"),
		errors.New("hash mismatch"),
	}
	for _, err := range nonTransient {
		if IsTransientRPCError(err) {
			t.Errorf("IsTransientRPCError(%v) = true, want false", err)
		}
	}
}

func TestRetryTransientRetriesAndStopsOnNonTransient(t *testing.T) {
	prev := RetryBaseBackoff
	RetryBaseBackoff = time.Millisecond
	defer func() { RetryBaseBackoff = prev }()

	attempts := 0
	err := RetryTransient(context.Background(), 4, func() error {
		attempts++
		if attempts < 3 {
			return grpcstatus.Error(codes.Unavailable, "blip")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RetryTransient transient error failed: %v", err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}

	nonTransientAttempts := 0
	err = RetryTransient(context.Background(), 4, func() error {
		nonTransientAttempts++
		return grpcstatus.Error(codes.ResourceExhausted, "too big")
	})
	if grpcstatus.Code(err) != codes.ResourceExhausted {
		t.Fatalf("err = %v, want ResourceExhausted", err)
	}
	if nonTransientAttempts != 1 {
		t.Fatalf("nonTransientAttempts = %d, want 1", nonTransientAttempts)
	}
}

type flakyUploadBlobClient struct {
	corev1.BlobServiceClient
	batchAttempts int
	unaryAttempts int
}

func (c *flakyUploadBlobClient) UploadBlobs(_ context.Context, in *corev1.UploadBlobsRequest, _ ...grpc.CallOption) (*corev1.UploadBlobsResponse, error) {
	c.batchAttempts++
	if c.batchAttempts == 1 {
		return nil, grpcstatus.Error(codes.Unavailable, "transient reset")
	}
	out := make([]*corev1.UploadBlobResponse, len(in.Blobs))
	for i, b := range in.Blobs {
		out[i] = &corev1.UploadBlobResponse{BlobId: "blob_" + b.ContentHash, Size: int64(len(b.Data))}
	}
	return &corev1.UploadBlobsResponse{Blobs: out}, nil
}

func (c *flakyUploadBlobClient) UploadBlob(_ context.Context, in *corev1.UploadBlobRequest, _ ...grpc.CallOption) (*corev1.UploadBlobResponse, error) {
	c.unaryAttempts++
	if c.unaryAttempts == 1 {
		return nil, grpcstatus.Error(codes.Unknown, "EOF")
	}
	return &corev1.UploadBlobResponse{BlobId: "blob_" + in.ContentHash, Size: int64(len(in.Data))}, nil
}

func TestUploadBlobsAndUploadBlobBytesRetryTransientErrors(t *testing.T) {
	prev := RetryBaseBackoff
	RetryBaseBackoff = time.Millisecond
	defer func() { RetryBaseBackoff = prev }()

	client := &flakyUploadBlobClient{}
	uploaded, err := uploadBlobsInBatches(context.Background(), client, &corev1.SliceRef{Account: "acme", Slice: "app"}, []pendingBlobUpload{
		{
			hash: "sha256:abc",
			size: 5,
			read: func() ([]byte, error) { return []byte("hello"), nil },
		},
	}, 1)
	if err != nil {
		t.Fatalf("uploadBlobsInBatches: %v", err)
	}
	if client.batchAttempts != 2 || uploaded["sha256:abc"].GetBlobId() != "blob_sha256:abc" {
		t.Fatalf("unexpected batch retry result: attempts=%d uploaded=%+v", client.batchAttempts, uploaded)
	}

	resp, err := UploadBlobBytes(context.Background(), client, &corev1.SliceRef{Account: "acme", Slice: "app"}, "sha256:def", []byte("world"))
	if err != nil {
		t.Fatalf("UploadBlobBytes: %v", err)
	}
	if client.unaryAttempts != 2 || resp.GetBlobId() != "blob_sha256:def" {
		t.Fatalf("unexpected unary retry result: attempts=%d resp=%+v", client.unaryAttempts, resp)
	}
}

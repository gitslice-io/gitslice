package transfer

import (
	"bytes"
	"context"
	"io"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type stubAbortingUploadStream struct {
	grpc.ClientStream
	sendErr  error
	closeErr error
}

func (s *stubAbortingUploadStream) Send(*corev1.UploadBlobChunk) error { return s.sendErr }
func (s *stubAbortingUploadStream) CloseAndRecv() (*corev1.UploadBlobResponse, error) {
	return nil, s.closeErr
}
func (s *stubAbortingUploadStream) Header() (metadata.MD, error) { return nil, nil }
func (s *stubAbortingUploadStream) Trailer() metadata.MD         { return nil }
func (s *stubAbortingUploadStream) CloseSend() error             { return nil }
func (s *stubAbortingUploadStream) Context() context.Context     { return context.Background() }
func (s *stubAbortingUploadStream) SendMsg(any) error            { return nil }
func (s *stubAbortingUploadStream) RecvMsg(any) error            { return nil }

type stubUploadBlobClient struct {
	corev1.BlobServiceClient
	stream corev1.BlobService_UploadBlobStreamClient
}

func (c *stubUploadBlobClient) UploadBlobStream(context.Context, ...grpc.CallOption) (corev1.BlobService_UploadBlobStreamClient, error) {
	return c.stream, nil
}

func TestUploadBlobReaderSurfacesCloseAndRecvErrorOnSendEOF(t *testing.T) {
	wantErr := status.Error(codes.ResourceExhausted, "upload size exceeds 268435456 byte limit")
	client := &stubUploadBlobClient{
		stream: &stubAbortingUploadStream{
			sendErr:  io.EOF,
			closeErr: wantErr,
		},
	}
	_, err := UploadBlobReader(
		context.Background(),
		client,
		&corev1.SliceRef{Account: "acme", Slice: "app"},
		"sha256:0000000000000000000000000000000000000000000000000000000000000000",
		16,
		bytes.NewReader(bytes.Repeat([]byte("a"), 16)),
	)
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("UploadBlobReader err = %v (code %v), want ResourceExhausted", err, status.Code(err))
	}
}

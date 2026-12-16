package transfer

import (
	"bytes"
	"context"
	"errors"
	"io"

	"gitslice.io/gitslice/contracts/grpccomp"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

const (
	// StreamThresholdBytes is the blob size above which uploads and downloads
	// switch from unary/batch RPCs to streaming RPCs.
	StreamThresholdBytes = int64(4 << 20)
	// StreamChunkBytes is the chunk size for streaming blob uploads.
	StreamChunkBytes = 1 << 20

	// BatchFiles, BatchBytes, and BatchWorkers bound batched ReadFiles fetches.
	BatchFiles   = 256
	BatchBytes   = 4 << 20
	BatchWorkers = 4

	// LargeDownloadWorkers bounds parallel > 4 MiB streaming blob downloads.
	LargeDownloadWorkers = 8
)

// UploadBlobBytes uploads data via UploadBlob or streams it when above StreamThresholdBytes.
func UploadBlobBytes(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, contentHash string, data []byte) (*corev1.UploadBlobResponse, error) {
	var resp *corev1.UploadBlobResponse
	err := RetryTransient(ctx, DefaultRPCMaxAttempts, func() error {
		var callErr error
		if int64(len(data)) > StreamThresholdBytes {
			resp, callErr = UploadBlobReader(ctx, blobClient, sliceRef, contentHash, int64(len(data)), bytes.NewReader(data))
		} else {
			resp, callErr = blobClient.UploadBlob(ctx, &corev1.UploadBlobRequest{ContentHash: contentHash, Data: data, Slice: sliceRef})
		}
		return callErr
	})
	return resp, err
}

// UploadBlobReader streams a blob from r via UploadBlobStream.
func UploadBlobReader(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, contentHash string, size int64, r io.Reader) (*corev1.UploadBlobResponse, error) {
	stream, err := blobClient.UploadBlobStream(ctx, grpc.UseCompressor(grpccomp.ZstdName))
	if err != nil {
		return nil, err
	}
	init := &corev1.UploadBlobInit{Slice: sliceRef, ContentHash: contentHash}
	if size >= 0 {
		init.Size = &size
	}
	if err := stream.Send(&corev1.UploadBlobChunk{Payload: &corev1.UploadBlobChunk_Init{Init: init}}); err != nil {
		if _, closeErr := stream.CloseAndRecv(); closeErr != nil {
			return nil, closeErr
		}
		return nil, err
	}
	buf := make([]byte, StreamChunkBytes)
	for {
		n, readErr := r.Read(buf)
		if n > 0 {
			data := append([]byte(nil), buf[:n]...)
			if err := stream.Send(&corev1.UploadBlobChunk{Payload: &corev1.UploadBlobChunk_Data{Data: data}}); err != nil {
				if _, closeErr := stream.CloseAndRecv(); closeErr != nil {
					return nil, closeErr
				}
				return nil, err
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, readErr
		}
	}
	return stream.CloseAndRecv()
}

// ReadBlobStreamBytes reads a blob range into memory via ReadBlobStream.
func ReadBlobStreamBytes(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, contentHash string, offset, length int64) ([]byte, error) {
	var out []byte
	err := RetryTransient(ctx, DefaultRPCMaxAttempts, func() error {
		var b bytes.Buffer
		if err := WriteBlobStream(ctx, blobClient, sliceRef, contentHash, offset, length, &b); err != nil {
			return err
		}
		out = b.Bytes()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// WriteBlobStream streams a blob range into dst via ReadBlobStream.
func WriteBlobStream(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, contentHash string, offset, length int64, dst io.Writer) error {
	stream, err := blobClient.ReadBlobStream(ctx, &corev1.ReadBlobStreamRequest{
		Slice:       sliceRef,
		ContentHash: contentHash,
		Offset:      offset,
		Length:      length,
	})
	if err != nil {
		return err
	}
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(chunk.Data) == 0 {
			continue
		}
		if _, err := dst.Write(chunk.Data); err != nil {
			return err
		}
	}
}

// BlobStreamReader adapts a ReadBlobStream gRPC stream into an io.Reader.
type BlobStreamReader struct {
	stream corev1.BlobService_ReadBlobStreamClient
	buf    []byte
}

// NewBlobStreamReader returns an io.Reader over a ReadBlobStreamClient.
func NewBlobStreamReader(stream corev1.BlobService_ReadBlobStreamClient) *BlobStreamReader {
	return &BlobStreamReader{stream: stream}
}

func (r *BlobStreamReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		chunk, err := r.stream.Recv()
		if errors.Is(err, io.EOF) {
			return 0, io.EOF
		}
		if err != nil {
			return 0, err
		}
		r.buf = chunk.Data
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

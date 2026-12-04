package derived

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sync"

	"github.com/klauspost/compress/zstd"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/internal/storage"
)

// maxArtifactBytes bounds both compressed reads and zstd decompression so a
// corrupted or hostile object cannot exhaust memory.
const maxArtifactBytes = 64 << 20 // 64 MiB

var (
	zstdEncPool sync.Pool
	zstdDecPool sync.Pool
)

func getZstdEncoder() (*zstd.Encoder, error) {
	if v := zstdEncPool.Get(); v != nil {
		return v.(*zstd.Encoder), nil
	}
	return zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
}

func putZstdEncoder(enc *zstd.Encoder) {
	if enc != nil {
		zstdEncPool.Put(enc)
	}
}

func getZstdDecoder() (*zstd.Decoder, error) {
	if v := zstdDecPool.Get(); v != nil {
		return v.(*zstd.Decoder), nil
	}
	return zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxArtifactBytes))
}

func putZstdDecoder(dec *zstd.Decoder) {
	if dec != nil {
		zstdDecPool.Put(dec)
	}
}

func compressZstd(raw []byte) ([]byte, error) {
	enc, err := getZstdEncoder()
	if err != nil {
		return nil, err
	}
	defer putZstdEncoder(enc)
	return enc.EncodeAll(raw, make([]byte, 0, len(raw)/2+32)), nil
}

func decompressZstd(compressed []byte) ([]byte, error) {
	dec, err := getZstdDecoder()
	if err != nil {
		return nil, err
	}
	defer putZstdDecoder(dec)
	raw, err := dec.DecodeAll(compressed, nil)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxArtifactBytes {
		return nil, fmt.Errorf("derived artifact exceeds maximum size (%d bytes)", maxArtifactBytes)
	}
	return raw, nil
}

func readCompressedObject(ctx context.Context, objects objectstore.Store, key string) ([]byte, bool, error) {
	rc, err := objects.Get(ctx, key, 0, 0)
	if err != nil {
		if isNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer rc.Close()

	// Read to EOF (within cap) so wrapping object caches can populate.
	compressed, err := io.ReadAll(io.LimitReader(rc, maxArtifactBytes+1))
	if err != nil {
		return nil, false, err
	}
	if len(compressed) > maxArtifactBytes {
		return nil, false, fmt.Errorf("derived object %q exceeds maximum size (%d bytes)", key, maxArtifactBytes)
	}
	raw, err := decompressZstd(compressed)
	if err != nil {
		return nil, false, fmt.Errorf("decompress derived object %q: %w", key, err)
	}
	return raw, true, nil
}

func writeCompressedObject(ctx context.Context, objects objectstore.Store, key string, raw []byte) error {
	if len(raw) > maxArtifactBytes {
		return fmt.Errorf("derived artifact %q exceeds maximum size (%d bytes)", key, maxArtifactBytes)
	}
	compressed, err := compressZstd(raw)
	if err != nil {
		return fmt.Errorf("compress derived object %q: %w", key, err)
	}
	if err := objects.Put(ctx, key, bytes.NewReader(compressed)); err != nil {
		return fmt.Errorf("put derived object %q: %w", key, err)
	}
	return nil
}

func isNotFound(err error) bool {
	return errors.Is(err, storage.ErrNotFound) ||
		errors.Is(err, fs.ErrNotExist) ||
		errors.Is(err, treestore.ErrNotFound)
}

package resilient

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"path"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/core/objectstore"
)

// DefaultMaxBufferedPackBytes is the maximum packfile size buffered in memory
// during pack compaction so surviving live entries are sliced from a single
// sequential GetObject instead of issuing one ranged GetObject per entry.
const DefaultMaxBufferedPackBytes int64 = 64 << 20

type packReadBufferCtxKey struct{}

type packReadBuffer struct {
	maxBytes int64

	mu           sync.Mutex
	key          string
	data         []byte
	oversizedKey string
}

func newPackReadBuffer(maxBytes int64) *packReadBuffer {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBufferedPackBytes
	}
	return &packReadBuffer{maxBytes: maxBytes}
}

func withPackReadBuffer(ctx context.Context, buf *packReadBuffer) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, packReadBufferCtxKey{}, buf)
}

func packReadBufferFromContext(ctx context.Context) *packReadBuffer {
	if ctx == nil {
		return nil
	}
	buf, _ := ctx.Value(packReadBufferCtxKey{}).(*packReadBuffer)
	return buf
}

func (b *packReadBuffer) get(key string) ([]byte, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.key == key && b.data != nil {
		return b.data, true
	}
	return nil, false
}

func (b *packReadBuffer) set(key string, data []byte) {
	b.mu.Lock()
	b.key = key
	b.data = data
	if b.oversizedKey == key {
		b.oversizedKey = ""
	}
	b.mu.Unlock()
}

func (b *packReadBuffer) setOversized(key string) {
	b.mu.Lock()
	if b.key == key {
		b.key = ""
		b.data = nil
	}
	b.oversizedKey = key
	b.mu.Unlock()
}

func (b *packReadBuffer) isOversized(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.oversizedKey == key
}

func (b *packReadBuffer) evict(key string) {
	b.mu.Lock()
	if b.key == key {
		b.key = ""
		b.data = nil
	}
	if b.oversizedKey == key {
		b.oversizedKey = ""
	}
	b.mu.Unlock()
}

func (b *packReadBuffer) clear() {
	b.mu.Lock()
	b.key = ""
	b.data = nil
	b.oversizedKey = ""
	b.mu.Unlock()
}

type packReadBufferStore struct {
	base objectstore.Store
}

// WrapPackReadBuffer wraps base so that pack compaction invoked through
// resilient.Store.CompactWithOptions reads each compacting packfile (<= 64 MiB)
// in a single sequential GetObject and slices all surviving live entries in
// memory instead of issuing one ranged GetObject per surviving entry.
//
// Outside of CompactWithOptions, all calls pass straight through to base with
// zero allocation or buffering.
func WrapPackReadBuffer(base objectstore.Store) objectstore.Store {
	if base == nil {
		return nil
	}
	return &packReadBufferStore{base: base}
}

func (s *packReadBufferStore) Put(ctx context.Context, key string, r io.Reader) error {
	return s.base.Put(ctx, key, r)
}

func (s *packReadBufferStore) Delete(ctx context.Context, key string) error {
	if buf := packReadBufferFromContext(ctx); buf != nil {
		buf.evict(key)
	}
	return s.base.Delete(ctx, key)
}

func (s *packReadBufferStore) Copy(ctx context.Context, dstKey, srcKey string) error {
	if copier, ok := s.base.(objectCopier); ok {
		return copier.Copy(ctx, dstKey, srcKey)
	}
	rc, err := s.base.Get(ctx, srcKey, 0, 0)
	if err != nil {
		return err
	}
	defer rc.Close()
	return s.base.Put(ctx, dstKey, rc)
}

func (s *packReadBufferStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	buf := packReadBufferFromContext(ctx)
	if buf == nil || !strings.HasPrefix(key, "packs/") {
		return s.base.Get(ctx, key, offset, length)
	}

	if data, ok := buf.get(key); ok {
		if offset == 0 && length == 0 {
			return newStatBytesReader(key, data), nil
		}
		return io.NopCloser(bytes.NewReader(sliceRange(data, offset, length))), nil
	}

	if buf.isOversized(key) {
		return s.base.Get(ctx, key, offset, length)
	}

	if offset == 0 && length == 0 {
		rc, err := s.base.Get(ctx, key, 0, 0)
		if err != nil {
			return nil, err
		}
		head, readErr := io.ReadAll(io.LimitReader(rc, buf.maxBytes+1))
		if readErr != nil {
			_ = rc.Close()
			return nil, readErr
		}
		if int64(len(head)) <= buf.maxBytes {
			if closeErr := rc.Close(); closeErr != nil {
				return nil, closeErr
			}
			buf.set(key, head)
			return newStatBytesReader(key, head), nil
		}
		buf.setOversized(key)
		return &multiReadCloser{
			r:      io.MultiReader(bytes.NewReader(head), rc),
			closer: rc,
		}, nil
	}

	// Ranged read on a pack not yet buffered: attempt a single full read when
	// <= maxBytes so subsequent entry reads from the same pack hit RAM.
	rc, err := s.base.Get(ctx, key, 0, 0)
	if err != nil {
		return nil, err
	}
	head, readErr := io.ReadAll(io.LimitReader(rc, buf.maxBytes+1))
	if readErr != nil {
		_ = rc.Close()
		return nil, readErr
	}
	if int64(len(head)) <= buf.maxBytes {
		if closeErr := rc.Close(); closeErr != nil {
			return nil, closeErr
		}
		buf.set(key, head)
		return io.NopCloser(bytes.NewReader(sliceRange(head, offset, length))), nil
	}
	_ = rc.Close()
	buf.setOversized(key)
	return s.base.Get(ctx, key, offset, length)
}

type multiReadCloser struct {
	r      io.Reader
	closer io.Closer
}

func (m *multiReadCloser) Read(p []byte) (int, error) {
	return m.r.Read(p)
}

func (m *multiReadCloser) Close() error {
	return m.closer.Close()
}

// statBytesReader implements io.ReadCloser and Stat() (os.FileInfo, error) so
// packed.Store.measurePackSize can inspect the buffered pack length directly
// without copying to io.Discard.
type statBytesReader struct {
	*bytes.Reader
	name string
	size int64
}

func newStatBytesReader(key string, data []byte) *statBytesReader {
	return &statBytesReader{
		Reader: bytes.NewReader(data),
		name:   path.Base(key),
		size:   int64(len(data)),
	}
}

func (r *statBytesReader) Close() error { return nil }

func (r *statBytesReader) Stat() (fs.FileInfo, error) {
	return memFileInfo{name: r.name, size: r.size}, nil
}

type memFileInfo struct {
	name string
	size int64
}

func (fi memFileInfo) Name() string       { return fi.name }
func (fi memFileInfo) Size() int64        { return fi.size }
func (fi memFileInfo) Mode() fs.FileMode  { return 0o444 }
func (fi memFileInfo) ModTime() time.Time { return time.Time{} }
func (fi memFileInfo) IsDir() bool        { return false }
func (fi memFileInfo) Sys() any           { return nil }

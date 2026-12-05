// Package packed wraps an ObjectStore with packfile-style batched writes and
// transparent range-read decompression backed by an external index.
//
// Callers continue to address every blob and tree node by its normal content
// key (e.g. "blobs/sha256:..." or "trees/sha256:..."). Bulk writers (such as
// UploadBlobs and treestore.ApplyEditChain) can call PutPack to bundle many
// immutable objects into zstd-compressed pack objects (bounded to MaxPackBytes
// per sub-pack) in the backing store and record their byte ranges in Index.
// Subsequent Get calls resolve packed keys via HTTP range reads against the
// pack object and fall back to loose objects for keys not present in the index.
package packed

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"
	"gitslice.io/gitslice/core/objectstore"
	"golang.org/x/sync/singleflight"
)

const (
	CodecRaw  = "raw"
	CodecZstd = "zstd"

	// DefaultMaxPackBytes bounds peak heap memory during PutPack by splitting
	// oversized batches into sub-packs of at most 32 MiB of raw input bytes.
	DefaultMaxPackBytes int64 = 32 << 20

	minZstdCompressSize = 64
	singleflightTimeout = 30 * time.Second
)

// ObjectStore is the minimal object storage contract wrapped by Store.
type ObjectStore = objectstore.Store

type objectCopier interface {
	Copy(ctx context.Context, dstKey, srcKey string) error
}

// Location locates a single object inside a pack object.
type Location struct {
	PackKey   string
	Offset    int64
	Length    int64
	Codec     string
	RawLength int64
}

// IndexedEntry is one object recorded in a pack.
type IndexedEntry struct {
	ObjectKey string
	Offset    int64
	Length    int64
	Codec     string
	RawLength int64
}

// Index maps logical object keys to their pack byte ranges.
type Index interface {
	Lookup(ctx context.Context, objectKey string) (Location, bool, error)
	RecordPack(ctx context.Context, packKey string, entries []IndexedEntry) error
	DeleteKey(ctx context.Context, objectKey string) error
}

// BatchIndex is an optional extension to Index that resolves many object keys
// in a single batched lookup (e.g. one read-replica IN (...) query).
type BatchIndex interface {
	LookupBatch(ctx context.Context, keys []string) (map[string]Location, error)
}

// Options configures a packed.Store wrapper.
type Options struct {
	// LocCacheSize caps the 64-way lock-striped location LRU cache in entries.
	// Zero uses DefaultLocCacheSize; negative disables the location cache.
	LocCacheSize int
	// MaxPackBytes caps raw bytes packed into a single sub-pack by PutPack.
	// Zero or negative uses DefaultMaxPackBytes (32 MiB).
	MaxPackBytes int64
}

type lookupFlightResult struct {
	loc   Location
	found bool
}

// Store wraps base with pack-aware PutPack and transparent Get resolution.
type Store struct {
	base         ObjectStore
	index        Index
	locCache     *locCache
	maxPackBytes int64
	lookupGroup  singleflight.Group

	encPool sync.Pool
	decPool sync.Pool
}

// New wraps base with packed-object support backed by index using default
// options. If index is nil, base is returned directly without wrapping.
func New(base ObjectStore, index Index) ObjectStore {
	return NewWithOptions(base, index, Options{})
}

// NewWithOptions wraps base with packed-object support backed by index using
// the provided options. If index is nil, base is returned directly.
func NewWithOptions(base ObjectStore, index Index, opts Options) ObjectStore {
	if index == nil {
		return base
	}
	cacheSize := opts.LocCacheSize
	if cacheSize == 0 {
		cacheSize = DefaultLocCacheSize
	}
	var cache *locCache
	if cacheSize > 0 {
		cache = newLocCache(cacheSize)
	}
	maxPack := opts.MaxPackBytes
	if maxPack <= 0 {
		maxPack = DefaultMaxPackBytes
	}
	return &Store{
		base:         base,
		index:        index,
		locCache:     cache,
		maxPackBytes: maxPack,
	}
}

func isPackableKey(key string) bool {
	return strings.HasPrefix(key, "blobs/") || strings.HasPrefix(key, "trees/")
}

func (s *Store) getEncoder() (*zstd.Encoder, error) {
	if v := s.encPool.Get(); v != nil {
		return v.(*zstd.Encoder), nil
	}
	return zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
}

func (s *Store) putEncoder(enc *zstd.Encoder) {
	if enc != nil {
		s.encPool.Put(enc)
	}
}

func (s *Store) getDecoder() (*zstd.Decoder, error) {
	if v := s.decPool.Get(); v != nil {
		return v.(*zstd.Decoder), nil
	}
	return zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
}

func (s *Store) putDecoder(dec *zstd.Decoder) {
	if dec != nil {
		s.decPool.Put(dec)
	}
}

// Put writes a single loose object directly to the backing store.
func (s *Store) Put(ctx context.Context, key string, r io.Reader) error {
	if err := s.base.Put(ctx, key, r); err != nil {
		return err
	}
	if isPackableKey(key) && s.locCache != nil {
		s.locCache.add(key, cachedLoc{packed: false})
	}
	return nil
}

// PrefetchLocations resolves any uncached packable keys via BatchIndex (when
// supported by the backing index) in a single batched query and warms locCache
// so subsequent concurrent Get calls avoid per-key SQL lookups.
func (s *Store) PrefetchLocations(ctx context.Context, keys []string) error {
	if s == nil || s.locCache == nil || len(keys) == 0 {
		return nil
	}
	bi, ok := s.index.(BatchIndex)
	if !ok {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	seen := make(map[string]struct{}, len(keys))
	missing := make([]string, 0, len(keys))
	for _, key := range keys {
		if !isPackableKey(key) {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if s.locCache.contains(key) {
			continue
		}
		missing = append(missing, key)
	}
	if len(missing) == 0 {
		return nil
	}

	found, err := bi.LookupBatch(ctx, missing)
	if err != nil {
		return err
	}
	for _, key := range missing {
		if loc, ok := found[key]; ok {
			s.locCache.add(key, cachedLoc{packed: true, loc: loc})
		} else {
			// Speculatively mark as loose so loose objects avoid redundant
			// individual index lookups; Get falls back to index.Lookup if the
			// loose object is missing (e.g. packed concurrently on another replica).
			// Use addIfAbsent so a concurrent PutPack/Lookup that already populated
			// a packed location is never overwritten.
			s.locCache.addIfAbsent(key, cachedLoc{packed: false, speculative: true})
		}
	}
	return nil
}

func subPackKey(packKey string, part int) string {
	if strings.HasSuffix(packKey, ".pack") {
		return fmt.Sprintf("%s.part%04d.pack", strings.TrimSuffix(packKey, ".pack"), part)
	}
	return fmt.Sprintf("%s.part%04d", packKey, part)
}

func (s *Store) packByteLimit() int64 {
	if s.maxPackBytes > 0 {
		return s.maxPackBytes
	}
	return DefaultMaxPackBytes
}

// PutPack writes objects into pack object(s) in base and records their byte
// ranges in index. Oversized batches exceeding MaxPackBytes (default 32 MiB)
// are split into bounded sub-packs so peak heap memory stays capped. Each pack
// object is fully durable in base before its index rows become visible.
func (s *Store) PutPack(ctx context.Context, packKey string, objects map[string][]byte) error {
	if len(objects) == 0 {
		return nil
	}
	keys := make([]string, 0, len(objects))
	for k := range objects {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	limit := s.packByteLimit()
	var batches [][]string
	var cur []string
	var curBytes int64
	for _, k := range keys {
		objLen := int64(len(objects[k]))
		if len(cur) > 0 && curBytes+objLen > limit {
			batches = append(batches, cur)
			cur = nil
			curBytes = 0
		}
		cur = append(cur, k)
		curBytes += objLen
	}
	if len(cur) > 0 {
		batches = append(batches, cur)
	}

	if len(batches) == 1 {
		return s.putSinglePack(ctx, packKey, batches[0], objects)
	}
	for part, batchKeys := range batches {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if err := s.putSinglePack(ctx, subPackKey(packKey, part), batchKeys, objects); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) putSinglePack(ctx context.Context, packKey string, keys []string, objects map[string][]byte) error {
	totalRaw := 0
	for _, k := range keys {
		totalRaw += len(objects[k])
	}

	var packBuf []byte
	entries := make([]IndexedEntry, 0, len(keys))

	workers := min(runtime.GOMAXPROCS(0), len(keys))
	if workers > 1 && len(keys) >= 8 && totalRaw >= 64<<10 {
		type compressedObj struct {
			payload []byte
			codec   string
			rawLen  int64
		}
		results := make([]compressedObj, len(keys))
		var nextIdx atomic.Int64
		var errMu sync.Mutex
		var firstErr error
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				enc, err := s.getEncoder()
				if err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
					return
				}
				defer s.putEncoder(enc)
				for {
					idx := int(nextIdx.Add(1) - 1)
					if idx >= len(keys) {
						return
					}
					raw := objects[keys[idx]]
					codec := CodecRaw
					payload := raw
					if len(raw) >= minZstdCompressSize {
						compressed := enc.EncodeAll(raw, nil)
						if len(compressed) < len(raw) {
							codec = CodecZstd
							payload = compressed
						}
					}
					results[idx] = compressedObj{
						payload: payload,
						codec:   codec,
						rawLen:  int64(len(raw)),
					}
				}
			}()
		}
		wg.Wait()
		if firstErr != nil {
			return firstErr
		}
		totalPacked := 0
		for i := range results {
			totalPacked += len(results[i].payload)
		}
		packBuf = make([]byte, 0, totalPacked)
		for i, key := range keys {
			res := results[i]
			offset := int64(len(packBuf))
			packBuf = append(packBuf, res.payload...)
			entries = append(entries, IndexedEntry{
				ObjectKey: key,
				Offset:    offset,
				Length:    int64(len(res.payload)),
				Codec:     res.codec,
				RawLength: res.rawLen,
			})
		}
	} else {
		enc, err := s.getEncoder()
		if err != nil {
			return err
		}
		defer s.putEncoder(enc)

		packBuf = make([]byte, 0, min(totalRaw/2, 8<<20))
		scratch := make([]byte, 0, 64<<10)
		for _, key := range keys {
			raw := objects[key]
			offset := int64(len(packBuf))
			codec := CodecRaw
			payload := raw
			if len(raw) >= minZstdCompressSize {
				compressed := enc.EncodeAll(raw, scratch[:0])
				if len(compressed) < len(raw) {
					codec = CodecZstd
					payload = compressed
				}
			}
			packBuf = append(packBuf, payload...)
			entries = append(entries, IndexedEntry{
				ObjectKey: key,
				Offset:    offset,
				Length:    int64(len(payload)),
				Codec:     codec,
				RawLength: int64(len(raw)),
			})
		}
	}

	if err := s.base.Put(ctx, packKey, bytes.NewReader(packBuf)); err != nil {
		return err
	}
	if err := s.index.RecordPack(ctx, packKey, entries); err != nil {
		return err
	}
	if s.locCache != nil {
		for _, entry := range entries {
			s.locCache.add(entry.ObjectKey, cachedLoc{
				packed: true,
				loc: Location{
					PackKey:   packKey,
					Offset:    entry.Offset,
					Length:    entry.Length,
					Codec:     entry.Codec,
					RawLength: entry.RawLength,
				},
			})
		}
	}
	return nil
}

func (s *Store) lookupLocation(ctx context.Context, key string) (Location, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Location{}, false, err
	}

	ch := s.lookupGroup.DoChan(key, func() (any, error) {
		if s.locCache != nil {
			if cached, ok := s.locCache.get(key); ok && cached.packed {
				return lookupFlightResult{loc: cached.loc, found: true}, nil
			}
		}
		lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), singleflightTimeout)
		defer cancel()
		loc, found, err := s.index.Lookup(lookupCtx, key)
		if err != nil {
			return nil, err
		}
		if found && s.locCache != nil {
			s.locCache.add(key, cachedLoc{packed: true, loc: loc})
		}
		return lookupFlightResult{loc: loc, found: found}, nil
	})

	select {
	case <-ctx.Done():
		return Location{}, false, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return Location{}, false, res.Err
		}
		out := res.Val.(lookupFlightResult)
		return out.loc, out.found, nil
	}
}

// Get retrieves key (or its [offset, offset+length) byte range), transparently
// resolving packed objects via a range read on their pack object and falling
// back to loose objects in base.
func (s *Store) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if offset < 0 || length < 0 {
		return nil, fmt.Errorf("invalid range offset=%d length=%d", offset, length)
	}
	if !isPackableKey(key) {
		return s.base.Get(ctx, key, offset, length)
	}

	if s.locCache != nil {
		if cached, ok := s.locCache.get(key); ok {
			if cached.packed {
				return s.getPacked(ctx, cached.loc, offset, length)
			}
			if !cached.speculative {
				return s.base.Get(ctx, key, offset, length)
			}
			rc, err := s.base.Get(ctx, key, offset, length)
			if err == nil {
				s.locCache.add(key, cachedLoc{packed: false})
				return rc, nil
			}
			// A speculative loose entry (from PrefetchLocations) missed in base;
			// drop it and fall through to a live index lookup in case another
			// replica packed the object after the batch query.
			s.locCache.remove(key)
		}
	}

	loc, found, err := s.lookupLocation(ctx, key)
	if err != nil {
		return nil, err
	}
	if found {
		return s.getPacked(ctx, loc, offset, length)
	}

	rc, err := s.base.Get(ctx, key, offset, length)
	if err == nil && s.locCache != nil {
		s.locCache.add(key, cachedLoc{packed: false})
	}
	return rc, err
}

func (s *Store) getPacked(ctx context.Context, loc Location, offset, length int64) (io.ReadCloser, error) {
	if loc.Codec == CodecRaw || loc.Codec == "" {
		if offset >= loc.RawLength {
			return io.NopCloser(bytes.NewReader(nil)), nil
		}
		readOff := loc.Offset + offset
		remaining := loc.RawLength - offset
		readLen := remaining
		if length > 0 && length < readLen {
			readLen = length
		}
		if readLen <= 0 {
			return io.NopCloser(bytes.NewReader(nil)), nil
		}
		return s.base.Get(ctx, loc.PackKey, readOff, readLen)
	}
	if loc.Codec != CodecZstd {
		return nil, fmt.Errorf("unsupported packed object codec %q", loc.Codec)
	}

	rc, err := s.base.Get(ctx, loc.PackKey, loc.Offset, loc.Length)
	if err != nil {
		return nil, err
	}
	compressed, readErr := io.ReadAll(rc)
	closeErr := rc.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}

	dec, err := s.getDecoder()
	if err != nil {
		return nil, err
	}
	raw, err := dec.DecodeAll(compressed, make([]byte, 0, loc.RawLength))
	s.putDecoder(dec)
	if err != nil {
		return nil, fmt.Errorf("decompress packed object from %s: %w", loc.PackKey, err)
	}
	return io.NopCloser(bytes.NewReader(sliceRange(raw, offset, length))), nil
}

func sliceRange(data []byte, offset, length int64) []byte {
	if offset <= 0 && length <= 0 {
		return data
	}
	if offset >= int64(len(data)) {
		return nil
	}
	end := int64(len(data))
	if length > 0 && offset+length < end {
		end = offset + length
	}
	return data[offset:end]
}

// Delete removes key from the loose store and the packed index if present.
func (s *Store) Delete(ctx context.Context, key string) error {
	if isPackableKey(key) {
		if s.locCache != nil {
			s.locCache.remove(key)
		}
		if err := s.index.DeleteKey(ctx, key); err != nil {
			return err
		}
	}
	return s.base.Delete(ctx, key)
}

// Copy delegates server-side object copies to base when supported.
func (s *Store) Copy(ctx context.Context, dstKey, srcKey string) error {
	if copier, ok := s.base.(objectCopier); ok {
		if err := copier.Copy(ctx, dstKey, srcKey); err != nil {
			return err
		}
		if isPackableKey(dstKey) && s.locCache != nil {
			s.locCache.add(dstKey, cachedLoc{packed: false})
		}
		return nil
	}
	rc, err := s.Get(ctx, srcKey, 0, 0)
	if err != nil {
		return err
	}
	defer rc.Close()
	return s.Put(ctx, dstKey, rc)
}

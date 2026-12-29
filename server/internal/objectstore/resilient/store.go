// Package resilient wraps a packed.Store with two server-side safeguards against
// spurious S3/R2 404 NoSuchKey errors on packfile reads:
//
//  1. PutPack deduplication: skips keys already recorded in the primary
//     packed_objects index before writing a new pack. Because RecordPack uses
//     ON CONFLICT (object_key) DO NOTHING, packing an already-indexed key into a
//     second pack would otherwise leave the second pack unreferenced in SQL while
//     overwriting packed.Store's in-memory locCache with the second pack's key.
//     Once ObjectGC or pack compaction later deletes that unreferenced pack from
//     R2, every read hitting the stale locCache entry would fail with 404
//     NoSuchKey even though the original pack is still live.
//
//  2. Self-healing Get recovery: when inner.Get returns NotFound for a packable
//     key (due to stale locCache from concurrent/multi-replica compaction,
//     read-replica lag, or a concurrent PutPack race), Store re-queries the
//     authoritative primary packed_objects index (retrying briefly if a
//     compaction swap is mid-flight), reads from the live pack in raw (or falls
//     back to a loose object in raw), and remembers the healed location in a
//     bounded override table so subsequent reads avoid repeated 404s.
package resilient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/server/storage"
)

const (
	defaultMaxHealedEntries = 16384
	defaultRetryDelay       = 50 * time.Millisecond
	maxZstdPreallocBytes    = 4 << 20
)

// PrimaryLookupIndex is an optional extension to packed.Index that reads
// directly from the primary database, bypassing read replicas.
type PrimaryLookupIndex interface {
	LookupPrimary(ctx context.Context, objectKey string) (packed.Location, bool, error)
}

// PrimaryBatchLookupIndex is an optional extension to packed.Index that resolves
// many keys directly from the primary database, bypassing read replicas.
type PrimaryBatchLookupIndex interface {
	LookupBatchPrimary(ctx context.Context, keys []string) (map[string]packed.Location, error)
}

type packWriter interface {
	PutPack(ctx context.Context, packKey string, objects map[string][]byte) error
}

type locationPrefetcher interface {
	PrefetchLocations(ctx context.Context, keys []string) error
}

type packCompactor interface {
	CompactWithOptions(ctx context.Context, keep func(id string) bool, opts packed.CompactOptions) (packed.CompactStats, error)
}

type objectCopier interface {
	Copy(ctx context.Context, dstKey, srcKey string) error
}

// Options configures resilient Store recovery behavior.
type Options struct {
	// MaxHealedEntries caps the bounded healed-location override map.
	// Defaults to 16,384 when <= 0.
	MaxHealedEntries int
	// RetryDelay is the brief pause before a second primary lookup when a
	// concurrent pack compaction swap is in flight. Defaults to 50ms when <= 0;
	// negative disables the pause.
	RetryDelay time.Duration
}

type healedLoc struct {
	packed bool
	loc    packed.Location
}

// Store wraps a packed object store with PutPack deduplication and self-healing
// Get recovery on packfile NotFound errors.
type Store struct {
	inner      objectstore.Store
	raw        objectstore.Store
	index      packed.Index
	maxHealed  int
	retryDelay time.Duration

	hasHealed atomic.Bool
	mu        sync.RWMutex
	healed    map[string]healedLoc

	decPool sync.Pool
}

// Wrap wraps inner (typically *packed.Store) with resilient recovery backed by
// raw and index. If any argument is nil, inner is returned unwrapped.
func Wrap(inner, raw objectstore.Store, index packed.Index) objectstore.Store {
	return WrapWithOptions(inner, raw, index, Options{})
}

// WrapWithOptions wraps inner with explicit Options.
func WrapWithOptions(inner, raw objectstore.Store, index packed.Index, opts Options) objectstore.Store {
	if inner == nil || raw == nil || index == nil {
		return inner
	}
	maxHealed := opts.MaxHealedEntries
	if maxHealed <= 0 {
		maxHealed = defaultMaxHealedEntries
	}
	retryDelay := opts.RetryDelay
	if retryDelay == 0 {
		retryDelay = defaultRetryDelay
	} else if retryDelay < 0 {
		retryDelay = 0
	}
	return &Store{
		inner:      inner,
		raw:        raw,
		index:      index,
		maxHealed:  maxHealed,
		retryDelay: retryDelay,
		healed:     make(map[string]healedLoc),
	}
}

func isPackableKey(key string) bool {
	return strings.HasPrefix(key, "blobs/") || strings.HasPrefix(key, "trees/")
}

func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, storage.ErrNotFound) || errors.Is(err, fs.ErrNotExist)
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

func (s *Store) getHealed(key string) (healedLoc, bool) {
	if !s.hasHealed.Load() {
		return healedLoc{}, false
	}
	s.mu.RLock()
	h, ok := s.healed[key]
	s.mu.RUnlock()
	return h, ok
}

func (s *Store) setHealed(key string, h healedLoc) {
	s.mu.Lock()
	if len(s.healed) >= s.maxHealed {
		s.healed = make(map[string]healedLoc)
	}
	s.healed[key] = h
	s.hasHealed.Store(true)
	s.mu.Unlock()
}

func (s *Store) removeHealed(key string) {
	if !s.hasHealed.Load() {
		return
	}
	s.mu.Lock()
	delete(s.healed, key)
	if len(s.healed) == 0 {
		s.hasHealed.Store(false)
	}
	s.mu.Unlock()
}

// InvalidateKeys clears any healed location overrides for keys (e.g. after GC
// batch deletion).
func (s *Store) InvalidateKeys(keys []string) {
	if len(keys) == 0 || !s.hasHealed.Load() {
		return
	}
	s.mu.Lock()
	for _, k := range keys {
		delete(s.healed, k)
	}
	if len(s.healed) == 0 {
		s.hasHealed.Store(false)
	}
	s.mu.Unlock()
}

func (s *Store) clearHealed() {
	if !s.hasHealed.Load() {
		return
	}
	s.mu.Lock()
	s.healed = make(map[string]healedLoc)
	s.hasHealed.Store(false)
	s.mu.Unlock()
}

// Put delegates to inner and clears any healed override for key.
func (s *Store) Put(ctx context.Context, key string, r io.Reader) error {
	if err := s.inner.Put(ctx, key, r); err != nil {
		return err
	}
	if isPackableKey(key) {
		s.removeHealed(key)
	}
	return nil
}

// PutPack filters out keys already recorded in the primary packed_objects index
// before delegating to inner.PutPack so duplicate content-addressed objects do
// not create unreferenced packs or poison inner's in-memory locCache.
func (s *Store) PutPack(ctx context.Context, packKey string, objects map[string][]byte) error {
	if len(objects) == 0 {
		return nil
	}
	existing := s.lookupExistingBatchPrimary(ctx, objects)
	if len(existing) > 0 {
		filtered := make(map[string][]byte, len(objects)-len(existing))
		for k, v := range objects {
			if _, ok := existing[k]; !ok {
				filtered[k] = v
			}
		}
		if len(filtered) == 0 {
			return nil
		}
		objects = filtered
	}
	if pw, ok := s.inner.(packWriter); ok {
		if err := pw.PutPack(ctx, packKey, objects); err != nil {
			return err
		}
	} else {
		for k, data := range objects {
			if err := s.inner.Put(ctx, k, bytes.NewReader(data)); err != nil {
				return err
			}
		}
	}
	if s.hasHealed.Load() {
		s.mu.Lock()
		for k := range objects {
			delete(s.healed, k)
		}
		if len(s.healed) == 0 {
			s.hasHealed.Store(false)
		}
		s.mu.Unlock()
	}
	return nil
}

func (s *Store) lookupExistingBatchPrimary(ctx context.Context, objects map[string][]byte) map[string]packed.Location {
	keys := make([]string, 0, len(objects))
	for k := range objects {
		if isPackableKey(k) {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	if pbi, ok := s.index.(PrimaryBatchLookupIndex); ok {
		found, err := pbi.LookupBatchPrimary(ctx, keys)
		if err == nil {
			return found
		}
		return nil
	}
	if bi, ok := s.index.(packed.BatchIndex); ok {
		found, err := bi.LookupBatch(ctx, keys)
		if err == nil {
			return found
		}
	}
	return nil
}

// PrefetchLocations forwards batch location prefetching to inner when supported.
func (s *Store) PrefetchLocations(ctx context.Context, keys []string) error {
	if pf, ok := s.inner.(locationPrefetcher); ok {
		return pf.PrefetchLocations(ctx, keys)
	}
	return nil
}

// CompactWithOptions forwards pack compaction to inner with a per-pack
// sequential read buffer (so packs <= 64 MiB are fetched in 1 GetObject instead
// of 1 ranged GetObject per surviving entry) and clears any cached healed
// overrides if packs were rewritten or deleted.
func (s *Store) CompactWithOptions(ctx context.Context, keep func(id string) bool, opts packed.CompactOptions) (packed.CompactStats, error) {
	compactor, ok := s.inner.(packCompactor)
	if !ok {
		return packed.CompactStats{}, packed.ErrCompactionUnsupported
	}
	buf := newPackReadBuffer(DefaultMaxBufferedPackBytes)
	defer buf.clear()
	stats, err := compactor.CompactWithOptions(withPackReadBuffer(ctx, buf), keep, opts)
	if !opts.DryRun && (stats.PacksCompacted > 0 || stats.PacksDeleted > 0) {
		s.clearHealed()
	}
	return stats, err
}

// Get serves key via inner on the fast path, transparently recovering from
// packfile NotFound errors by re-querying the primary index and falling back to
// loose objects in raw.
func (s *Store) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if offset < 0 || length < 0 {
		return nil, fmt.Errorf("invalid range offset=%d length=%d", offset, length)
	}
	if !isPackableKey(key) {
		return s.inner.Get(ctx, key, offset, length)
	}

	if h, ok := s.getHealed(key); ok {
		rc, err := s.readHealed(ctx, key, h, offset, length)
		if err == nil {
			return rc, nil
		}
		if !isNotFound(err) {
			return nil, err
		}
		s.removeHealed(key)
		return s.recoverGet(ctx, key, offset, length, err)
	}

	rc, err := s.inner.Get(ctx, key, offset, length)
	if err == nil || !isNotFound(err) {
		return rc, err
	}
	return s.recoverGet(ctx, key, offset, length, err)
}

func (s *Store) readHealed(ctx context.Context, key string, h healedLoc, offset, length int64) (io.ReadCloser, error) {
	if h.packed {
		return s.getPackedFromRaw(ctx, h.loc, offset, length)
	}
	return s.raw.Get(ctx, key, offset, length)
}

func (s *Store) lookupPrimary(ctx context.Context, key string) (packed.Location, bool, error) {
	if pi, ok := s.index.(PrimaryLookupIndex); ok {
		return pi.LookupPrimary(ctx, key)
	}
	return s.index.Lookup(ctx, key)
}

func (s *Store) recoverGet(ctx context.Context, key string, offset, length int64, origErr error) (io.ReadCloser, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var lastPackKey string
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 && s.retryDelay > 0 {
			timer := time.NewTimer(s.retryDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}

		loc, found, lookupErr := s.lookupPrimary(ctx, key)
		if lookupErr != nil {
			return nil, lookupErr
		}
		if found {
			lastPackKey = loc.PackKey
			rc, err := s.getPackedFromRaw(ctx, loc, offset, length)
			if err == nil {
				s.setHealed(key, healedLoc{packed: true, loc: loc})
				slog.Info("objectstore recovered from stale pack location",
					"key", key,
					"pack_key", loc.PackKey,
					"attempt", attempt+1,
				)
				return rc, nil
			}
			if !isNotFound(err) {
				return nil, err
			}
			// Pack might be mid-compaction swap; retry primary lookup once.
			continue
		}
		break
	}

	// Fallback: check whether a loose object exists directly in raw.
	rc, looseErr := s.raw.Get(ctx, key, offset, length)
	if looseErr == nil {
		s.setHealed(key, healedLoc{packed: false})
		slog.Info("objectstore recovered via loose object fallback",
			"key", key,
			"stale_pack_key", lastPackKey,
		)
		return rc, nil
	}
	if !isNotFound(looseErr) {
		return nil, looseErr
	}
	return nil, origErr
}

func (s *Store) getPackedFromRaw(ctx context.Context, loc packed.Location, offset, length int64) (io.ReadCloser, error) {
	if loc.Codec == packed.CodecRaw || loc.Codec == "" {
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
		return s.raw.Get(ctx, loc.PackKey, readOff, readLen)
	}
	if loc.Codec != packed.CodecZstd {
		return nil, fmt.Errorf("unsupported packed object codec %q", loc.Codec)
	}

	rc, err := s.raw.Get(ctx, loc.PackKey, loc.Offset, loc.Length)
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
	prealloc := loc.RawLength
	if prealloc < 0 {
		prealloc = 0
	} else if prealloc > maxZstdPreallocBytes {
		prealloc = maxZstdPreallocBytes
	}
	rawBytes, err := dec.DecodeAll(compressed, make([]byte, 0, prealloc))
	s.putDecoder(dec)
	if err != nil {
		return nil, fmt.Errorf("decompress packed object from %s: %w", loc.PackKey, err)
	}
	return io.NopCloser(bytes.NewReader(sliceRange(rawBytes, offset, length))), nil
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

// Delete removes key from any healed override and delegates to inner.
func (s *Store) Delete(ctx context.Context, key string) error {
	if isPackableKey(key) {
		s.removeHealed(key)
	}
	return s.inner.Delete(ctx, key)
}

// Copy delegates to inner (preserving server-side S3 CopyObject when supported)
// and clears any healed override for dstKey.
func (s *Store) Copy(ctx context.Context, dstKey, srcKey string) error {
	if copier, ok := s.inner.(objectCopier); ok {
		if err := copier.Copy(ctx, dstKey, srcKey); err != nil {
			return err
		}
		if isPackableKey(dstKey) {
			s.removeHealed(dstKey)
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

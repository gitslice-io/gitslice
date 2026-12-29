// Package diskcache wraps an objectstore.Store with a bounded, crash-safe local
// SSD cache for immutable content-addressed objects.
//
// Only explicitly allowlisted immutable prefixes ("blobs/", "trees/",
// "codeintel/", "derived/", "packs/") are cached; mutable pointers such as
// "search/latest.json" and "search/commits/" always bypass the disk cache.
//
// Writes use unique temporary files under <dir>/.tmp/ followed by atomic
// os.Rename so concurrent readers and sibling blue/green server slots sharing
// the same cache directory never observe partial objects. All filesystem errors
// fail open to the backing store without failing caller requests.
package diskcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/core/objectstore"
)

const (
	// DefaultMaxBytes is the default 4 GiB disk cache budget when a cache
	// directory is configured.
	DefaultMaxBytes int64 = 4 << 30
	// DefaultMaxObjectBytes caps the largest single object stored in the disk
	// cache (16 MiB).
	DefaultMaxObjectBytes int64 = 16 << 20

	staleTempAge       = 10 * time.Minute
	touchInterval      = time.Minute
	warnLogMinInterval = 30 * time.Second
	tmpDirName         = ".tmp"
	objFileExt         = ".obj"
)

type objectCopier interface {
	Copy(ctx context.Context, dstKey, srcKey string) error
}

type packWriter interface {
	PutPack(ctx context.Context, packKey string, objects map[string][]byte) error
}

type locationPrefetcher interface {
	PrefetchLocations(ctx context.Context, keys []string) error
}

type keyInvalidator interface {
	InvalidateKeys(keys []string)
}

type entryMeta struct {
	size     int64
	lastUsed int64 // unix nanoseconds
}

// Store is a bounded, crash-safe local SSD LRU cache implementing objectstore.Store.
type Store struct {
	inner          objectstore.Store
	dir            string
	tmpDir         string
	maxBytes       int64
	maxObjectBytes int64
	now            func() time.Time

	totalBytes atomic.Int64
	tempSeq    atomic.Uint64
	lastWarnNs atomic.Int64

	mu      sync.Mutex
	entries map[string]entryMeta

	evictMu sync.Mutex
}

// IsCacheableKey reports whether key belongs to an immutable content-addressed
// prefix safe to cache on local SSD. Mutable pointers (such as
// "search/latest.json" and "search/commits/") and transient staging/log keys
// are explicitly excluded.
func IsCacheableKey(key string) bool {
	if key == "" || strings.HasPrefix(key, "/") || strings.ContainsAny(key, "\\\x00") {
		return false
	}
	if strings.Contains(key, "..") {
		return false
	}
	return strings.HasPrefix(key, "blobs/") ||
		strings.HasPrefix(key, "trees/") ||
		strings.HasPrefix(key, "codeintel/") ||
		strings.HasPrefix(key, "derived/") ||
		strings.HasPrefix(key, "packs/")
}

// New wraps inner with a local SSD disk cache rooted at dir bounded to maxBytes.
// Objects larger than maxObjectBytes are never cached on disk.
//
// When inner is nil, dir is empty, maxBytes <= 0, or dir cannot be initialized,
// inner is returned unwrapped (fail open).
func New(inner objectstore.Store, dir string, maxBytes, maxObjectBytes int64) objectstore.Store {
	return newStore(inner, dir, maxBytes, maxObjectBytes, time.Now)
}

func newStore(inner objectstore.Store, dir string, maxBytes, maxObjectBytes int64, nowFn func() time.Time) objectstore.Store {
	dir = strings.TrimSpace(dir)
	if inner == nil || dir == "" || maxBytes <= 0 {
		return inner
	}
	if maxObjectBytes <= 0 {
		maxObjectBytes = DefaultMaxObjectBytes
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	tmpDir := filepath.Join(dir, tmpDirName)
	if err := os.MkdirAll(tmpDir, 0o750); err != nil {
		slog.Warn("object disk cache disabled: failed to initialize cache directory", "dir", dir, "error", err)
		return inner
	}
	s := &Store{
		inner:          inner,
		dir:            dir,
		tmpDir:         tmpDir,
		maxBytes:       maxBytes,
		maxObjectBytes: maxObjectBytes,
		now:            nowFn,
		entries:        make(map[string]entryMeta),
	}
	s.scanExisting()
	s.evictIfNeeded("")
	return s
}

func digestKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func (s *Store) objectPath(digest string) string {
	return filepath.Join(s.dir, digest[:2], digest+objFileExt)
}

func (s *Store) warnDiskErr(op, key string, err error) {
	if err == nil {
		return
	}
	nowNs := s.now().UnixNano()
	prev := s.lastWarnNs.Load()
	if prev != 0 && nowNs-prev < int64(warnLogMinInterval) {
		return
	}
	if s.lastWarnNs.CompareAndSwap(prev, nowNs) {
		slog.Warn("object disk cache error; failing open to backing store", "op", op, "key", key, "error", err)
	}
}

// scanExisting accounts for already-cached files on startup (including files
// left by prior runs or sibling blue/green slots) and removes abandoned temp
// files older than staleTempAge.
func (s *Store) scanExisting() {
	now := s.now()
	if tmpEntries, err := os.ReadDir(s.tmpDir); err == nil {
		cutoff := now.Add(-staleTempAge)
		for _, de := range tmpEntries {
			if de.IsDir() {
				continue
			}
			fi, err := de.Info()
			if err != nil {
				continue
			}
			if fi.ModTime().Before(cutoff) {
				_ = os.Remove(filepath.Join(s.tmpDir, de.Name()))
			}
		}
	}

	topEntries, err := os.ReadDir(s.dir)
	if err != nil {
		s.warnDiskErr("scan", s.dir, err)
		return
	}
	var total int64
	scanned := make(map[string]entryMeta)
	for _, shardDir := range topEntries {
		name := shardDir.Name()
		if !shardDir.IsDir() || name == tmpDirName || len(name) != 2 {
			continue
		}
		files, err := os.ReadDir(filepath.Join(s.dir, name))
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), objFileExt) {
				continue
			}
			fi, err := f.Info()
			if err != nil {
				continue
			}
			digest := strings.TrimSuffix(f.Name(), objFileExt)
			if len(digest) != 64 {
				continue
			}
			sz := fi.Size()
			scanned[digest] = entryMeta{
				size:     sz,
				lastUsed: fi.ModTime().UnixNano(),
			}
			total += sz
		}
	}
	s.mu.Lock()
	s.entries = scanned
	s.totalBytes.Store(total)
	s.mu.Unlock()
}

// CachedBytes returns the current tracked byte usage of the disk cache.
func (s *Store) CachedBytes() int64 {
	return s.totalBytes.Load()
}

func (s *Store) hasEntry(key string) bool {
	if !IsCacheableKey(key) {
		return false
	}
	digest := digestKey(key)
	s.mu.Lock()
	_, ok := s.entries[digest]
	s.mu.Unlock()
	return ok
}

func (s *Store) recordHit(digest string, size int64, filePath string, modTime time.Time) {
	now := s.now()
	nowNs := now.UnixNano()
	var delta int64
	s.mu.Lock()
	if prev, ok := s.entries[digest]; ok {
		delta = size - prev.size
		prev.size = size
		prev.lastUsed = nowNs
		s.entries[digest] = prev
	} else {
		delta = size
		s.entries[digest] = entryMeta{size: size, lastUsed: nowNs}
	}
	s.mu.Unlock()
	if delta != 0 {
		s.totalBytes.Add(delta)
	}
	if now.Sub(modTime) >= touchInterval {
		_ = os.Chtimes(filePath, now, now)
	}
}

func (s *Store) recordInsert(digest string, size int64) {
	nowNs := s.now().UnixNano()
	var delta int64
	s.mu.Lock()
	if prev, ok := s.entries[digest]; ok {
		delta = size - prev.size
		prev.size = size
		prev.lastUsed = nowNs
		s.entries[digest] = prev
	} else {
		delta = size
		s.entries[digest] = entryMeta{size: size, lastUsed: nowNs}
	}
	s.mu.Unlock()
	if delta != 0 {
		s.totalBytes.Add(delta)
	}
	s.evictIfNeeded(digest)
}

func (s *Store) removeLocal(key string) {
	if !IsCacheableKey(key) {
		return
	}
	digest := digestKey(key)
	_ = os.Remove(s.objectPath(digest))
	s.mu.Lock()
	if prev, ok := s.entries[digest]; ok {
		delete(s.entries, digest)
		s.totalBytes.Add(-prev.size)
	}
	s.mu.Unlock()
}

func (s *Store) evictIfNeeded(keepDigest string) {
	if s.totalBytes.Load() <= s.maxBytes {
		return
	}
	s.evictMu.Lock()
	defer s.evictMu.Unlock()

	if s.totalBytes.Load() <= s.maxBytes {
		return
	}

	target := s.maxBytes
	if lowWater := (s.maxBytes * 9) / 10; lowWater > 0 {
		target = lowWater
	}

	type victim struct {
		digest   string
		size     int64
		lastUsed int64
	}

	s.mu.Lock()
	victims := make([]victim, 0, len(s.entries))
	for d, meta := range s.entries {
		if d == keepDigest {
			continue
		}
		victims = append(victims, victim{digest: d, size: meta.size, lastUsed: meta.lastUsed})
	}
	s.mu.Unlock()

	sort.Slice(victims, func(i, j int) bool {
		if victims[i].lastUsed != victims[j].lastUsed {
			return victims[i].lastUsed < victims[j].lastUsed
		}
		return victims[i].digest < victims[j].digest
	})

	for _, v := range victims {
		if s.totalBytes.Load() <= target {
			break
		}
		err := os.Remove(s.objectPath(v.digest))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			s.warnDiskErr("evict", v.digest, err)
			continue
		}
		s.mu.Lock()
		if cur, ok := s.entries[v.digest]; ok {
			delete(s.entries, v.digest)
			s.totalBytes.Add(-cur.size)
		}
		s.mu.Unlock()
	}
}

func (s *Store) createTempFile(digest string) (*os.File, string, error) {
	seq := s.tempSeq.Add(1)
	name := fmt.Sprintf("%s.%d.%d.tmp", digest, os.Getpid(), seq)
	p := filepath.Join(s.tmpDir, name)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o640)
	if err != nil {
		// In case .tmp was removed externally, try recreating once.
		if errors.Is(err, fs.ErrNotExist) {
			if mkErr := os.MkdirAll(s.tmpDir, 0o750); mkErr == nil {
				f, err = os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o640)
			}
		}
	}
	return f, p, err
}

func (s *Store) commitTempFile(key, digest, tmpPath string, size int64) {
	finalPath := s.objectPath(digest)
	if err := os.MkdirAll(filepath.Dir(finalPath), 0o750); err != nil {
		_ = os.Remove(tmpPath)
		s.warnDiskErr("mkdir", key, err)
		return
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		s.warnDiskErr("rename", key, err)
		return
	}
	s.recordInsert(digest, size)
}

// Get serves cacheable keys from local SSD on hit (including ranged reads),
// falling back to inner on miss or any local disk error. Full-object misses for
// cacheable keys <= maxObjectBytes stream directly into a temp file and commit
// atomically on clean EOF.
func (s *Store) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if offset < 0 || length < 0 {
		return s.inner.Get(ctx, key, offset, length)
	}
	if !IsCacheableKey(key) {
		return s.inner.Get(ctx, key, offset, length)
	}

	digest := digestKey(key)
	filePath := s.objectPath(digest)
	if rc, ok := s.openLocalRange(digest, filePath, offset, length); ok {
		return rc, nil
	}

	rc, err := s.inner.Get(ctx, key, offset, length)
	if err != nil || offset > 0 || length > 0 {
		return rc, err
	}
	return &fillingReader{
		store:  s,
		key:    key,
		digest: digest,
		inner:  rc,
		limit:  min(s.maxObjectBytes, s.maxBytes),
	}, nil
}

func (s *Store) openLocalRange(digest, filePath string, offset, length int64) (io.ReadCloser, bool) {
	f, err := os.Open(filePath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.warnDiskErr("open", digest, err)
		}
		return nil, false
	}
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		_ = f.Close()
		if err != nil {
			s.warnDiskErr("stat", digest, err)
		}
		return nil, false
	}

	size := fi.Size()
	s.recordHit(digest, size, filePath, fi.ModTime())

	if offset >= size {
		_ = f.Close()
		return io.NopCloser(bytes.NewReader(nil)), true
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			_ = f.Close()
			s.warnDiskErr("seek", digest, err)
			return nil, false
		}
	}
	if length > 0 {
		return &limitedFileReadCloser{
			r: io.LimitReader(f, length),
			f: f,
		}, true
	}
	return f, true
}

type limitedFileReadCloser struct {
	r io.Reader
	f *os.File
}

func (l *limitedFileReadCloser) Read(p []byte) (int, error) {
	return l.r.Read(p)
}

func (l *limitedFileReadCloser) Close() error {
	return l.f.Close()
}

type fillingReader struct {
	store    *Store
	key      string
	digest   string
	inner    io.ReadCloser
	limit    int64
	tmpFile  *os.File
	tmpPath  string
	written  int64
	aborted  bool
	finished bool
}

func (r *fillingReader) ensureTemp() bool {
	if r.tmpFile != nil {
		return true
	}
	f, p, err := r.store.createTempFile(r.digest)
	if err != nil {
		r.store.warnDiskErr("create_tmp", r.key, err)
		r.aborted = true
		return false
	}
	r.tmpFile = f
	r.tmpPath = p
	return true
}

func (r *fillingReader) abortTemp() {
	r.aborted = true
	if r.tmpFile != nil {
		_ = r.tmpFile.Close()
		r.tmpFile = nil
	}
	if r.tmpPath != "" {
		_ = os.Remove(r.tmpPath)
		r.tmpPath = ""
	}
}

func (r *fillingReader) Read(p []byte) (int, error) {
	n, err := r.inner.Read(p)
	if n > 0 && !r.aborted && !r.finished {
		if r.written+int64(n) > r.limit {
			r.abortTemp()
		} else if r.ensureTemp() {
			if wn, werr := r.tmpFile.Write(p[:n]); werr != nil || wn != n {
				if werr == nil {
					werr = io.ErrShortWrite
				}
				r.store.warnDiskErr("write_tmp", r.key, werr)
				r.abortTemp()
			} else {
				r.written += int64(n)
			}
		}
	}
	if err == io.EOF && !r.aborted && !r.finished {
		r.finished = true
		if r.ensureTemp() {
			f := r.tmpFile
			tmpPath := r.tmpPath
			r.tmpFile = nil
			r.tmpPath = ""
			if cerr := f.Close(); cerr != nil {
				_ = os.Remove(tmpPath)
				r.store.warnDiskErr("close_tmp", r.key, cerr)
			} else {
				r.store.commitTempFile(r.key, r.digest, tmpPath, r.written)
			}
		}
	} else if err != nil && err != io.EOF {
		r.abortTemp()
	}
	return n, err
}

func (r *fillingReader) Close() error {
	if !r.finished {
		r.abortTemp()
	}
	return r.inner.Close()
}

// Put writes key to inner and populates the local SSD cache (write-through) for
// cacheable keys up to maxObjectBytes. Disk errors fail open without failing Put.
func (s *Store) Put(ctx context.Context, key string, r io.Reader) error {
	if r == nil {
		return fmt.Errorf("object reader is required")
	}
	if !IsCacheableKey(key) {
		return s.inner.Put(ctx, key, r)
	}
	limit := min(s.maxObjectBytes, s.maxBytes)

	var (
		rs         io.ReadSeeker
		origPos    int64
		isSeekable bool
	)
	if seeker, ok := r.(io.ReadSeeker); ok {
		if pos, err := seeker.Seek(0, io.SeekCurrent); err == nil {
			if size, ok := seekableRemainingSize(seeker); ok {
				if size > limit {
					if err := s.inner.Put(ctx, key, seeker); err != nil {
						return err
					}
					s.removeLocal(key)
					return nil
				}
				rs = seeker
				origPos = pos
				isSeekable = true
			}
		}
	}

	digest := digestKey(key)
	f, tmpPath, err := s.createTempFile(digest)
	if err != nil {
		s.warnDiskErr("put_create_tmp", key, err)
		return s.inner.Put(ctx, key, r)
	}

	cleanup := func() {
		if f != nil {
			_ = f.Close()
			f = nil
		}
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
			tmpPath = ""
		}
	}

	var written int64
	buf := make([]byte, 32<<10)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if written+int64(n) > limit {
				// Exceeds cacheable object size: rewind temp file and stream
				// all already-read bytes + unread tail through to inner.
				var stream io.Reader
				if isSeekable {
					cleanup()
					if _, serr := rs.Seek(origPos, io.SeekStart); serr != nil {
						return serr
					}
					stream = rs
				} else {
					if _, serr := f.Seek(0, io.SeekStart); serr != nil {
						cleanup()
						return serr
					}
					stream = io.MultiReader(f, bytes.NewReader(buf[:n]), r)
				}
				putErr := s.inner.Put(ctx, key, stream)
				cleanup()
				if putErr != nil {
					return putErr
				}
				s.removeLocal(key)
				return nil
			}
			if wn, werr := f.Write(buf[:n]); werr != nil || wn != n {
				if werr == nil {
					werr = io.ErrShortWrite
				}
				s.warnDiskErr("put_write_tmp", key, werr)
				if isSeekable {
					cleanup()
					if _, serr := rs.Seek(origPos, io.SeekStart); serr != nil {
						return serr
					}
					return s.inner.Put(ctx, key, rs)
				}
				// Rewind whatever was flushed to temp before the write error.
				var prefix io.Reader = bytes.NewReader(nil)
				if written > 0 {
					if _, serr := f.Seek(0, io.SeekStart); serr == nil {
						prefix = io.LimitReader(f, written)
					}
				}
				putErr := s.inner.Put(ctx, key, io.MultiReader(prefix, bytes.NewReader(buf[:n]), r))
				cleanup()
				return putErr
			}
			written += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			cleanup()
			return rerr
		}
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		s.warnDiskErr("put_seek_tmp", key, err)
		if isSeekable {
			cleanup()
			if _, serr := rs.Seek(origPos, io.SeekStart); serr != nil {
				return serr
			}
			return s.inner.Put(ctx, key, rs)
		}
		cleanup()
		return err
	}

	// Pass the seekable temp *os.File to inner.Put so S3/R2 receives an exact
	// Content-Length and can rewind on retries without buffering in heap RAM.
	if err := s.inner.Put(ctx, key, f); err != nil {
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		f = nil
		cleanup()
		s.warnDiskErr("put_close_tmp", key, err)
		return nil
	}
	f = nil
	finalTmp := tmpPath
	tmpPath = ""
	s.commitTempFile(key, digest, finalTmp, written)
	return nil
}

func seekableRemainingSize(rs io.ReadSeeker) (int64, bool) {
	cur, err := rs.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, false
	}
	end, err := rs.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, false
	}
	if _, err := rs.Seek(cur, io.SeekStart); err != nil {
		return 0, false
	}
	if end < cur {
		return 0, false
	}
	return end - cur, true
}

// Delete deletes key from inner and removes any local disk cache entry.
func (s *Store) Delete(ctx context.Context, key string) error {
	err := s.inner.Delete(ctx, key)
	s.removeLocal(key)
	return err
}

// InvalidateKeys removes keys from the local disk cache and forwards
// invalidation to inner when supported.
func (s *Store) InvalidateKeys(keys []string) {
	for _, k := range keys {
		s.removeLocal(k)
	}
	if inv, ok := s.inner.(keyInvalidator); ok {
		inv.InvalidateKeys(keys)
	}
}

// PutPack forwards batched pack writes to inner when supported without thrashing
// the local SSD cache during bulk imports.
func (s *Store) PutPack(ctx context.Context, packKey string, objects map[string][]byte) error {
	if len(objects) == 0 {
		return nil
	}
	if pw, ok := s.inner.(packWriter); ok {
		return pw.PutPack(ctx, packKey, objects)
	}
	for k, data := range objects {
		if err := s.Put(ctx, k, bytes.NewReader(data)); err != nil {
			return err
		}
	}
	return nil
}

// PrefetchLocations skips keys already cached on local SSD and forwards
// remaining keys to inner when supported.
func (s *Store) PrefetchLocations(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	pf, ok := s.inner.(locationPrefetcher)
	if !ok {
		return nil
	}
	missing := make([]string, 0, len(keys))
	for _, k := range keys {
		if !s.hasEntry(k) {
			missing = append(missing, k)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return pf.PrefetchLocations(ctx, missing)
}

// Copy forwards server-side copies to inner when supported and clears any stale
// local entry for dstKey.
func (s *Store) Copy(ctx context.Context, dstKey, srcKey string) error {
	if copier, ok := s.inner.(objectCopier); ok {
		if err := copier.Copy(ctx, dstKey, srcKey); err != nil {
			return err
		}
		s.removeLocal(dstKey)
		return nil
	}
	rc, err := s.Get(ctx, srcKey, 0, 0)
	if err != nil {
		return err
	}
	defer rc.Close()
	return s.Put(ctx, dstKey, rc)
}

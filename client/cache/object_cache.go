package cache

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"

	"gitslice.io/gitslice/core/objectid"
)

const pathSep = string(os.PathSeparator)

var putReaderBufPool = sync.Pool{
	New: func() any {
		return bufio.NewWriterSize(nil, 64*1024)
	},
}

type Object struct {
	ContentHash string
	Size        int64
}

type ObjectCache struct {
	root       string
	objectsDir string
	tmpDir     string
}

func New(root string) (*ObjectCache, error) {
	if root == "" {
		return nil, fmt.Errorf("client object cache root is required")
	}
	cache := &ObjectCache{
		root:       root,
		objectsDir: filepath.Join(root, "objects", "sha256"),
		tmpDir:     filepath.Join(root, "tmp"),
	}
	if err := cache.EnsureDir(); err != nil {
		return nil, err
	}
	return cache, nil
}

// DefaultRoot resolves the canonical client object cache root directory shared
// by gs, agentd, and mountd. Explicit GS_CLIENT_CACHE_DIR / GITSLICE_CLIENT_CACHE_DIR
// env vars take precedence; otherwise <home>/.cache/gitslice when home is set,
// or os.UserCacheDir()/gitslice.
func DefaultRoot(home string, getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	for _, key := range []string{"GS_CLIENT_CACHE_DIR", "GITSLICE_CLIENT_CACHE_DIR"} {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
	}
	if home != "" {
		return filepath.Join(home, ".cache", "gitslice")
	}
	if cacheDir, err := os.UserCacheDir(); err == nil && cacheDir != "" {
		return filepath.Join(cacheDir, "gitslice")
	}
	fallbackHome, _ := os.UserHomeDir()
	return filepath.Join(fallbackHome, ".cache", "gitslice")
}

// EnsureDir creates and tightens the cache root and internal directories to 0700.
func (c *ObjectCache) EnsureDir() error {
	for _, dir := range []string{
		c.root,
		filepath.Join(c.root, "objects"),
		filepath.Join(c.root, "tmp"),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

func (c *ObjectCache) Root() string {
	if c == nil {
		return ""
	}
	return c.root
}

// Empty reports whether the cache holds no objects (a fresh machine or
// sandbox), from a single directory read.
func (c *ObjectCache) Empty() bool {
	f, err := os.Open(filepath.Join(c.root, "objects"))
	if err != nil {
		return true
	}
	defer f.Close()
	names, _ := f.Readdirnames(1)
	return len(names) == 0
}

func (c *ObjectCache) tempDir() string {
	if c.tmpDir != "" {
		return c.tmpDir
	}
	return filepath.Join(c.root, "tmp")
}

func (c *ObjectCache) objectsSHA256Dir() string {
	if c.objectsDir != "" {
		return c.objectsDir
	}
	return filepath.Join(c.root, "objects", "sha256")
}

func (c *ObjectCache) createTemp() (*os.File, error) {
	tmpDir := c.tempDir()
	tmp, err := os.CreateTemp(tmpDir, "object-*")
	if err == nil || !os.IsNotExist(err) {
		return tmp, err
	}
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		return nil, err
	}
	return os.CreateTemp(tmpDir, "object-*")
}

func (c *ObjectCache) PutBytes(data []byte) (Object, error) {
	contentHash := objectid.RawContentHash(data)
	size := int64(len(data))
	target, err := c.Path(contentHash)
	if err != nil {
		return Object{}, err
	}
	if info, err := os.Stat(target); err == nil {
		touch(target, info)
		return Object{ContentHash: contentHash, Size: size}, nil
	} else if !os.IsNotExist(err) {
		return Object{}, err
	}
	tmp, err := c.createTemp()
	if err != nil {
		return Object{}, err
	}
	tmpName := tmp.Name()
	removeTmp := true
	defer func() {
		if removeTmp {
			_ = removeCacheFile(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return Object{}, err
	}
	if err := tmp.Chmod(0o400); err != nil {
		_ = tmp.Close()
		return Object{}, err
	}
	if err := tmp.Close(); err != nil {
		return Object{}, err
	}
	return c.commitTempObject(tmpName, target, contentHash, size, &removeTmp)
}

func (c *ObjectCache) PutFile(path string) (Object, error) {
	f, err := os.Open(path)
	if err != nil {
		return Object{}, err
	}
	defer f.Close()
	return c.PutReader(f)
}

func (c *ObjectCache) PutReader(r io.Reader) (Object, error) {
	tmp, err := c.createTemp()
	if err != nil {
		return Object{}, err
	}
	tmpName := tmp.Name()
	removeTmp := true
	defer func() {
		if removeTmp {
			_ = removeCacheFile(tmpName)
		}
	}()

	bw := putReaderBufPool.Get().(*bufio.Writer)
	bw.Reset(tmp)
	contentHash, size, err := objectid.RawContentHashReader(io.TeeReader(r, bw))
	if err == nil {
		err = bw.Flush()
	}
	bw.Reset(nil)
	putReaderBufPool.Put(bw)
	if err == nil {
		err = tmp.Chmod(0o400)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return Object{}, err
	}

	target, err := c.Path(contentHash)
	if err != nil {
		return Object{}, err
	}
	if info, err := os.Stat(target); err == nil {
		touch(target, info)
		return Object{ContentHash: contentHash, Size: size}, nil
	} else if !os.IsNotExist(err) {
		return Object{}, err
	}
	return c.commitTempObject(tmpName, target, contentHash, size, &removeTmp)
}

// isShardDirRaceErr reports errors that can occur when a concurrent Prune
// removes an empty shard directory while a writer is creating or renaming into
// it (ENOENT on POSIX, EINVAL on macOS APFS when a parent dir is unlinked
// mid-syscall, or ERROR_ACCESS_DENIED on Windows when a directory or read-only
// object is deleted/renamed concurrently).
func isShardDirRaceErr(err error) bool {
	return os.IsNotExist(err) || errors.Is(err, syscall.EINVAL) || (runtime.GOOS == "windows" && os.IsPermission(err))
}

func removeCacheFile(path string) error {
	err := os.Remove(path)
	if err != nil && runtime.GOOS == "windows" && os.IsPermission(err) {
		_ = os.Chmod(path, 0o600)
		err = os.Remove(path)
	}
	return err
}

func (c *ObjectCache) commitTempObject(tmpName, target, contentHash string, size int64, removeTmp *bool) (Object, error) {
	err := os.Rename(tmpName, target)
	for attempt := 0; err != nil && isShardDirRaceErr(err) && attempt < 5; attempt++ {
		if _, statErr := os.Stat(target); statErr == nil {
			return Object{ContentHash: contentHash, Size: size}, nil
		}
		if mkErr := os.MkdirAll(filepath.Dir(target), 0o700); mkErr != nil {
			if isShardDirRaceErr(mkErr) {
				err = mkErr
				continue
			}
			return Object{}, mkErr
		}
		err = os.Rename(tmpName, target)
	}
	if err != nil {
		if _, statErr := os.Stat(target); statErr == nil {
			return Object{ContentHash: contentHash, Size: size}, nil
		}
		return Object{}, err
	}
	*removeTmp = false
	return Object{ContentHash: contentHash, Size: size}, nil
}

func (c *ObjectCache) Read(contentHash string) ([]byte, error) {
	f, err := c.Open(contentHash)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// Open opens an object, marking it as used (see Prune).
func (c *ObjectCache) Open(contentHash string) (*os.File, error) {
	p, err := c.Path(contentHash)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	if info, err := f.Stat(); err == nil {
		touch(p, info)
	}
	return f, nil
}

// Exists reports whether the cache has an object, marking it as used (see
// Prune): a caller that checks is about to read it, or to rely on it.
func (c *ObjectCache) Exists(contentHash string) bool {
	p, err := c.Path(contentHash)
	if err != nil {
		return false
	}
	info, err := os.Stat(p)
	if err != nil {
		return false
	}
	touch(p, info)
	return true
}

// Lookup returns the on-disk path and Lstat metadata of a cached regular file
// if it exists, marking it as used (see Prune).
func (c *ObjectCache) Lookup(contentHash string) (string, os.FileInfo, bool) {
	p, err := c.Path(contentHash)
	if err != nil {
		return "", nil, false
	}
	info, err := os.Lstat(p)
	if err != nil || !info.Mode().IsRegular() {
		return "", nil, false
	}
	touch(p, info)
	return p, info, true
}

func (c *ObjectCache) Path(contentHash string) (string, error) {
	digest, err := parseSHA256Digest(contentHash)
	if err != nil {
		return "", err
	}
	return c.objectsSHA256Dir() + pathSep + digest[:2] + pathSep + digest[2:4] + pathSep + digest, nil
}

func ObjectPath(contentHash string) (string, error) {
	digest, err := parseSHA256Digest(contentHash)
	if err != nil {
		return "", err
	}
	return "objects" + pathSep + "sha256" + pathSep + digest[:2] + pathSep + digest[2:4] + pathSep + digest, nil
}

func parseSHA256Digest(contentHash string) (string, error) {
	algorithm, digest, ok := strings.Cut(contentHash, ":")
	if !ok || algorithm != "sha256" || len(digest) != 64 {
		return "", fmt.Errorf("invalid content hash %q", contentHash)
	}
	for i := 0; i < len(digest); i++ {
		ch := digest[i]
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return "", fmt.Errorf("invalid content hash %q", contentHash)
		}
	}
	return digest, nil
}

package filesystem

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const defaultFilesystemIOConcurrency = 64

type Store struct {
	root  string
	ioSem chan struct{}
}

func New(root string) (*Store, error) {
	if root == "" {
		return nil, fmt.Errorf("object store root is required")
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	return &Store{
		root:  root,
		ioSem: make(chan struct{}, defaultFilesystemIOConcurrency),
	}, nil
}

func (s *Store) acquireIO(ctx context.Context) error {
	if s.ioSem == nil {
		return nil
	}
	select {
	case s.ioSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Store) releaseIO() {
	if s.ioSem != nil {
		<-s.ioSem
	}
}

func (s *Store) Put(ctx context.Context, key string, r io.Reader) error {
	target, err := s.pathForKey(key)
	if err != nil {
		return err
	}
	if err := s.acquireIO(ctx); err != nil {
		return err
	}
	defer s.releaseIO()
	return s.putTarget(ctx, target, r)
}

func (s *Store) putTarget(ctx context.Context, target string, r io.Reader) error {
	if _, err := os.Stat(target); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if os.IsNotExist(err) {
		if mkErr := os.MkdirAll(dir, 0o755); mkErr != nil {
			return mkErr
		}
		tmp, err = os.CreateTemp(dir, ".tmp-*")
	}
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := io.Copy(tmp, readerWithContext{ctx: ctx, r: r}); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if _, err := os.Stat(target); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	return os.Rename(tmpPath, target)
}

func (s *Store) Copy(ctx context.Context, dstKey, srcKey string) error {
	dstPath, err := s.pathForKey(dstKey)
	if err != nil {
		return err
	}
	srcPath, err := s.pathForKey(srcKey)
	if err != nil {
		return err
	}
	if err := s.acquireIO(ctx); err != nil {
		return err
	}
	defer s.releaseIO()
	if dstPath == srcPath {
		_, err := os.Stat(srcPath)
		return err
	}
	if _, err := os.Stat(srcPath); err != nil {
		return err
	}
	if _, err := os.Stat(dstPath); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}
	if err := os.Link(srcPath, dstPath); err == nil || os.IsExist(err) {
		return nil
	}
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer f.Close()
	return s.putTarget(ctx, dstPath, f)
}

func (s *Store) Get(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	target, err := s.pathForKey(key)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(target)
	if err != nil {
		return nil, err
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	if length > 0 {
		return struct {
			io.Reader
			io.Closer
		}{Reader: io.LimitReader(f, length), Closer: f}, nil
	}
	return f, nil
}

func (s *Store) Delete(_ context.Context, key string) error {
	target, err := s.pathForKey(key)
	if err != nil {
		return err
	}
	if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (s *Store) pathForKey(key string) (string, error) {
	key = filepath.Clean(strings.TrimPrefix(key, "/"))
	if key == "." || strings.HasPrefix(key, "..") || filepath.IsAbs(key) {
		return "", fmt.Errorf("invalid object key %q", key)
	}
	return filepath.Join(s.root, key), nil
}

type readerWithContext struct {
	ctx context.Context
	r   io.Reader
}

func (r readerWithContext) Read(p []byte) (int, error) {
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	default:
		return r.r.Read(p)
	}
}

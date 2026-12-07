package vfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/core/paths"
	"gitslice.io/gitslice/core/treestore"
)

// SnapshotFS exposes an immutable revision of a Versioned File System (or a
// path-scoped View) as a standard Go io/fs.FS, io/fs.ReadFileFS,
// io/fs.ReadDirFS, and io/fs.StatFS.
type SnapshotFS struct {
	ctx        context.Context
	vfs        *FS
	commit     Commit
	rootTreeID string
	prefixes   []string
}

// Snapshot returns a read-only io/fs.FS view of rev (commit ID, ref name, or ""
// for DefaultRef). The returned SnapshotFS is safe for concurrent reads.
func (f *FS) Snapshot(ctx context.Context, rev string) (*SnapshotFS, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	commit, rootID, err := f.rootTreeForRev(ctx, rev)
	if err != nil {
		return nil, err
	}
	return &SnapshotFS{
		ctx:        ctx,
		vfs:        f,
		commit:     commit,
		rootTreeID: rootID,
	}, nil
}

// Snapshot returns a read-only io/fs.FS view of rev restricted to this View's
// allowed prefixes. Ancestor directories leading to allowed prefixes remain
// traversable, while out-of-scope entries are hidden.
func (v *View) Snapshot(ctx context.Context, rev string) (*SnapshotFS, error) {
	snap, err := v.fs.Snapshot(ctx, rev)
	if err != nil {
		return nil, err
	}
	snap.prefixes = v.Prefixes()
	return snap, nil
}

// Commit returns the immutable commit pinned by this SnapshotFS.
func (s *SnapshotFS) Commit() Commit { return s.commit }

// RootTreeID returns the Merkle root tree ID pinned by this SnapshotFS.
func (s *SnapshotFS) RootTreeID() string { return s.rootTreeID }

func (s *SnapshotFS) repoPath(op, name string) (string, error) {
	if !fs.ValidPath(name) {
		return "", &fs.PathError{Op: op, Path: name, Err: fs.ErrInvalid}
	}
	if strings.ContainsRune(name, '\\') {
		return "", &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
	}
	if name == "." {
		return "/", nil
	}
	return "/" + name, nil
}

func (s *SnapshotFS) isPathVisible(p string) bool {
	if len(s.prefixes) == 0 {
		return true
	}
	if p == "/" {
		return true
	}
	if paths.InAnyPrefix(s.prefixes, p) {
		return true
	}
	// Allow traversing ancestor directories leading to an included prefix.
	for _, pref := range s.prefixes {
		if paths.Contains(p, pref) {
			return true
		}
	}
	return false
}

// Stat implements io/fs.StatFS.
func (s *SnapshotFS) Stat(name string) (fs.FileInfo, error) {
	p, err := s.repoPath("stat", name)
	if err != nil {
		return nil, err
	}
	if !s.isPathVisible(p) {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
	}
	if p == "/" {
		return snapshotFileInfo{
			name:    ".",
			mode:    fs.ModeDir | 0o755,
			modTime: s.commit.CreatedAt,
		}, nil
	}
	entry, err := s.vfs.StatAtTree(s.ctx, s.rootTreeID, p)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
		}
		return nil, &fs.PathError{Op: "stat", Path: name, Err: err}
	}
	return entryToFileInfo(path.Base(name), *entry, s.commit.CreatedAt), nil
}

// ReadFile implements io/fs.ReadFileFS.
func (s *SnapshotFS) ReadFile(name string) ([]byte, error) {
	p, err := s.repoPath("open", name)
	if err != nil {
		return nil, err
	}
	if p == "/" || !s.isPathVisible(p) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	entry, err := s.vfs.GetFileAtTree(s.ctx, s.rootTreeID, p)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
		}
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	data, err := s.vfs.readBlob(s.ctx, entry.ContentHash)
	if err != nil {
		return nil, &fs.PathError{Op: "read", Path: name, Err: err}
	}
	return data, nil
}

// ReadDir implements io/fs.ReadDirFS.
func (s *SnapshotFS) ReadDir(name string) ([]fs.DirEntry, error) {
	p, err := s.repoPath("readdir", name)
	if err != nil {
		return nil, err
	}
	if !s.isPathVisible(p) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
	}
	if p != "/" {
		st, err := s.vfs.StatAtTree(s.ctx, s.rootTreeID, p)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
			}
			return nil, &fs.PathError{Op: "readdir", Path: name, Err: err}
		}
		if st.Kind != "directory" {
			return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
		}
	}
	entries, err := s.vfs.ListDirAtTree(s.ctx, s.rootTreeID, p)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
		}
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: err}
	}
	out := make([]fs.DirEntry, 0, len(entries))
	for _, entry := range entries {
		if !s.isPathVisible(entry.Path) {
			continue
		}
		out = append(out, snapshotDirEntry{
			info: entryToFileInfo(entry.Name, entry, s.commit.CreatedAt),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out, nil
}

// Open implements io/fs.FS.
func (s *SnapshotFS) Open(name string) (fs.File, error) {
	p, err := s.repoPath("open", name)
	if err != nil {
		return nil, err
	}
	if !s.isPathVisible(p) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	if p == "/" {
		entries, err := s.ReadDir(".")
		if err != nil {
			return nil, err
		}
		return &snapshotDir{
			info: snapshotFileInfo{
				name:    ".",
				mode:    fs.ModeDir | 0o755,
				modTime: s.commit.CreatedAt,
			},
			entries: entries,
		}, nil
	}
	entry, err := s.vfs.StatAtTree(s.ctx, s.rootTreeID, p)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
		}
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	info := entryToFileInfo(path.Base(name), *entry, s.commit.CreatedAt)
	if entry.Kind == "directory" {
		entries, err := s.ReadDir(name)
		if err != nil {
			return nil, err
		}
		return &snapshotDir{info: info, entries: entries}, nil
	}
	data, err := s.vfs.readBlob(s.ctx, entry.ContentHash)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return &snapshotFile{
		info:   info,
		reader: bytes.NewReader(data),
	}, nil
}

type snapshotFileInfo struct {
	name    string
	size    int64
	mode    fs.FileMode
	modTime time.Time
}

func (i snapshotFileInfo) Name() string       { return i.name }
func (i snapshotFileInfo) Size() int64        { return i.size }
func (i snapshotFileInfo) Mode() fs.FileMode  { return i.mode }
func (i snapshotFileInfo) ModTime() time.Time { return i.modTime }
func (i snapshotFileInfo) IsDir() bool        { return i.mode.IsDir() }
func (i snapshotFileInfo) Sys() any           { return nil }

type snapshotDirEntry struct {
	info snapshotFileInfo
}

func (d snapshotDirEntry) Name() string               { return d.info.Name() }
func (d snapshotDirEntry) IsDir() bool                { return d.info.IsDir() }
func (d snapshotDirEntry) Type() fs.FileMode          { return d.info.Mode().Type() }
func (d snapshotDirEntry) Info() (fs.FileInfo, error) { return d.info, nil }

type snapshotFile struct {
	info   snapshotFileInfo
	reader *bytes.Reader
	closed bool
}

func (f *snapshotFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *snapshotFile) Read(p []byte) (int, error) {
	if f.closed {
		return 0, fs.ErrClosed
	}
	return f.reader.Read(p)
}
func (f *snapshotFile) Close() error {
	f.closed = true
	return nil
}

type snapshotDir struct {
	info    snapshotFileInfo
	entries []fs.DirEntry
	offset  int
	closed  bool
}

func (d *snapshotDir) Stat() (fs.FileInfo, error) { return d.info, nil }
func (d *snapshotDir) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.info.name, Err: fs.ErrInvalid}
}
func (d *snapshotDir) Close() error {
	d.closed = true
	return nil
}
func (d *snapshotDir) ReadDir(n int) ([]fs.DirEntry, error) {
	if d.closed {
		return nil, fs.ErrClosed
	}
	if n <= 0 {
		out := d.entries[d.offset:]
		d.offset = len(d.entries)
		return out, nil
	}
	if d.offset >= len(d.entries) {
		return nil, io.EOF
	}
	end := d.offset + n
	if end > len(d.entries) {
		end = len(d.entries)
	}
	out := d.entries[d.offset:end]
	d.offset = end
	return out, nil
}

func entryToFileInfo(name string, entry treestore.TreeEntry, modTime time.Time) snapshotFileInfo {
	mode := fs.FileMode(entry.Mode & 0o777)
	switch entry.Kind {
	case "directory":
		if mode == 0 {
			mode = 0o755
		}
		mode |= fs.ModeDir
	case "symlink":
		if mode == 0 {
			mode = 0o777
		}
		mode |= fs.ModeSymlink
	default:
		if mode == 0 {
			mode = 0o644
		}
	}
	if strings.TrimSpace(name) == "" {
		name = path.Base(entry.Path)
	}
	return snapshotFileInfo{
		name:    name,
		size:    entry.Size,
		mode:    mode,
		modTime: modTime,
	}
}

var (
	_ fs.FS          = (*SnapshotFS)(nil)
	_ fs.ReadFileFS  = (*SnapshotFS)(nil)
	_ fs.ReadDirFS   = (*SnapshotFS)(nil)
	_ fs.StatFS      = (*SnapshotFS)(nil)
	_ fs.ReadDirFile = (*snapshotDir)(nil)
)

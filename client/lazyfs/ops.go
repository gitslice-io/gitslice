package lazyfs

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"time"
)

// Attr describes a path in the merged view.
type Attr struct {
	Kind Kind
	Mode uint32
	Size int64
	// Ino is the stable 64-bit inode number (root is 1, others >= 2).
	Ino uint64
	// Gen is the monotonic generation number incremented when a path is
	// unlinked/replaced, changes kind, or changes base content across
	// Rebase/Switch/Restore.
	Gen uint64
	// Local is set when the content is in the local layer (an edited or new
	// file); otherwise it is base content, read by ContentHash.
	Local       bool
	ContentHash string
	Target      string // symlinks
	// ModTime is a local file's modification time; zero for base content.
	ModTime time.Time
	// LocalPath is the file holding a local file's content.
	LocalPath string
}

// DirEntry is one entry of a directory listing.
type DirEntry struct {
	Name string
	Attr
}

func (n node) attr() Attr {
	return Attr{
		Kind:        n.kind,
		Mode:        n.mode,
		Size:        n.size,
		Ino:         n.ino,
		Gen:         n.gen,
		Local:       n.local != "",
		ContentHash: n.hash,
		Target:      n.target,
		ModTime:     n.modTime,
	}
}

// preloadLazyBaseDir best-effort loads the base directory needed to inspect p
// outside f.mu when f.base is backed by a lazy TreeLoader.
func (f *FS) preloadLazyBaseDir(ctx context.Context, p string, isDir bool) {
	f.mu.RLock()
	base := f.base
	if !base.isLazy() {
		f.mu.RUnlock()
		return
	}
	target := p
	if !isDir {
		target = parentPath(p)
	}
	// Resolve any enclosing BaseOrigin (or exact entry BaseOrigin for dirs).
	if isDir {
		if entry := f.entries[p]; entry != nil && entry.Kind == entryDir && entry.BaseOrigin != "" {
			target = entry.BaseOrigin
		} else if mapped, ok := f.mappedBasePathLocked(p); ok {
			target = mapped
		} else {
			f.mu.RUnlock()
			return
		}
	} else {
		if mapped, ok := f.mappedBasePathLocked(p); ok {
			target = parentPath(mapped)
		} else {
			f.mu.RUnlock()
			return
		}
	}
	f.mu.RUnlock()
	base.ensureDir(ctx, target)
}

// Stat returns the attributes of p. It never reads content.
func (f *FS) Stat(p string) (Attr, error) {
	p, err := cleanPath(p)
	if err != nil {
		return Attr{}, err
	}
	f.preloadLazyBaseDir(context.Background(), p, false)
	const maxRetries = 3
	for attempt := 0; ; attempt++ {
		f.mu.RLock()
		n, err := f.resolveMetaLocked("stat", p)
		if err != nil {
			f.mu.RUnlock()
			return Attr{}, err
		}
		filesRoot := f.filesRoot
		if n.local == "" {
			attr := n.attr()
			f.mu.RUnlock()
			return attr, nil
		}
		if attempt >= maxRetries {
			size, modTime, serr := f.statLocalLocked(n.local)
			localPath := f.localPath(n.local)
			f.mu.RUnlock()
			if serr != nil {
				return Attr{}, &fs.PathError{Op: "stat", Path: p, Err: serr}
			}
			n.size, n.modTime = size, modTime
			attr := n.attr()
			attr.LocalPath = localPath
			return attr, nil
		}
		localPath := f.localPath(n.local)
		f.mu.RUnlock()

		size, modTime, serr := statLocalWithRoot(filesRoot, n.local)
		if serr != nil {
			if errors.Is(serr, fs.ErrNotExist) && !f.localStillBound(p, n.local) {
				continue
			}
			return Attr{}, &fs.PathError{Op: "stat", Path: p, Err: serr}
		}
		n.size, n.modTime = size, modTime
		attr := n.attr()
		attr.LocalPath = localPath
		return attr, nil
	}
}

// FileMode returns the native file mode of p from in-memory metadata without
// stating local content on disk. It reports ok == false when p does not exist
// or is not a regular file.
func (f *FS) FileMode(p string) (uint32, bool) {
	p, err := cleanPath(p)
	if err != nil {
		return 0, false
	}
	f.preloadLazyBaseDir(context.Background(), p, false)
	f.mu.RLock()
	n, ok := f.lookupMetaLocked(p)
	f.mu.RUnlock()
	if !ok || n.kind != KindFile {
		return 0, false
	}
	return n.mode, true
}

// ReadDir lists the directory p, sorted by name. It never reads content.
func (f *FS) ReadDir(p string) ([]DirEntry, error) {
	p, err := cleanPath(p)
	if err != nil {
		return nil, err
	}
	f.preloadLazyBaseDir(context.Background(), p, true)
	type pendingStat struct {
		idx   int
		path  string
		local string
	}
	const maxRetries = 3
	for attempt := 0; ; attempt++ {
		f.mu.RLock()
		n, err := f.resolveMetaLocked("readdir", p)
		if err != nil {
			f.mu.RUnlock()
			return nil, err
		}
		if n.kind != KindDir {
			f.mu.RUnlock()
			return nil, &fs.PathError{Op: "readdir", Path: p, Err: ErrNotDir}
		}
		filesRoot := f.filesRoot
		localChildren := f.children[p]
		baseDir, hasBase := f.baseDirPathLocked(p, n)
		// Fast path: pure-base directory with no local overlay children. Base
		// children in Manifest are already sorted, so no map allocation, no
		// per-child lookupMetaLocked, and no re-sorting are needed.
		if len(localChildren) == 0 {
			if !hasBase {
				f.mu.RUnlock()
				return []DirEntry{}, nil
			}
			baseEntries := f.base.childrenEntries(baseDir)
			out := make([]DirEntry, len(baseEntries))
			for i, be := range baseEntries {
				out[i] = DirEntry{
					Name: path.Base(be.Path),
					Attr: Attr{
						Kind:        be.Kind,
						Mode:        be.Mode,
						Size:        be.Size,
						ContentHash: be.ContentHash,
						Target:      be.Target,
					},
				}
			}
			f.inodes.fillBaseDirEntries(p, baseDir, out, f.originClaimedElsewhereLocked)
			f.mu.RUnlock()
			return out, nil
		}

		// Mixed/local path: collect merged entries in one pass and defer disk
		// Lstat of local files until after releasing f.mu.RLock().
		var baseEntries []BaseEntry
		if hasBase {
			baseEntries = f.base.childrenEntries(baseDir)
		}
		out := make([]DirEntry, 0, len(baseEntries)+len(localChildren))
		for _, be := range baseEntries {
			name := path.Base(be.Path)
			if _, shadowed := localChildren[name]; shadowed {
				continue
			}
			liveChild := joinPath(p, name)
			ino, gen := f.inodes.baseInoAndGen(liveChild, be.Path, f.originClaimedElsewhereLocked(liveChild, be.Path))
			out = append(out, DirEntry{
				Name: name,
				Attr: Attr{
					Kind:        be.Kind,
					Mode:        be.Mode,
					Size:        be.Size,
					Ino:         ino,
					Gen:         gen,
					ContentHash: be.ContentHash,
					Target:      be.Target,
				},
			})
		}
		var pending []pendingStat
		for name := range localChildren {
			childPath := joinPath(p, name)
			entry := f.entries[childPath]
			if entry == nil || entry.Kind == entryWhiteout {
				continue
			}
			gen := entry.Gen
			if gen == 0 {
				gen = 1
			}
			switch entry.Kind {
			case entryFile:
				if attempt >= maxRetries {
					size, modTime, serr := f.statLocalLocked(entry.Local)
					if serr != nil {
						f.mu.RUnlock()
						return nil, &fs.PathError{Op: "readdir", Path: childPath, Err: serr}
					}
					out = append(out, DirEntry{
						Name: name,
						Attr: Attr{Kind: KindFile, Mode: entry.Mode, Size: size, Ino: entry.Ino, Gen: gen, Local: true, ModTime: modTime},
					})
				} else {
					pending = append(pending, pendingStat{idx: len(out), path: childPath, local: entry.Local})
					out = append(out, DirEntry{
						Name: name,
						Attr: Attr{Kind: KindFile, Mode: entry.Mode, Ino: entry.Ino, Gen: gen, Local: true},
					})
				}
			case entryRef:
				out = append(out, DirEntry{
					Name: name,
					Attr: Attr{Kind: KindFile, Mode: entry.Mode, Size: entry.Size, Ino: entry.Ino, Gen: gen, ContentHash: entry.Hash},
				})
			case entryDir:
				out = append(out, DirEntry{
					Name: name,
					Attr: Attr{Kind: KindDir, Mode: ModeDir, Ino: entry.Ino, Gen: gen},
				})
			case entrySymlink:
				out = append(out, DirEntry{
					Name: name,
					Attr: Attr{Kind: KindSymlink, Mode: ModeSymlink, Size: int64(len(entry.Target)), Ino: entry.Ino, Gen: gen, Target: entry.Target},
				})
			}
		}
		f.mu.RUnlock()

		retry := false
		for _, st := range pending {
			size, modTime, serr := statLocalWithRoot(filesRoot, st.local)
			if serr != nil {
				if errors.Is(serr, fs.ErrNotExist) && !f.localStillBound(st.path, st.local) {
					retry = true
					break
				}
				return nil, &fs.PathError{Op: "readdir", Path: st.path, Err: serr}
			}
			out[st.idx].Size = size
			out[st.idx].ModTime = modTime
		}
		if retry {
			continue
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
		return out, nil
	}
}

// Readlink returns a symlink's target.
func (f *FS) Readlink(p string) (string, error) {
	attr, err := f.Stat(p)
	if err != nil {
		return "", err
	}
	if attr.Kind != KindSymlink {
		return "", &fs.PathError{Op: "readlink", Path: p, Err: fs.ErrInvalid}
	}
	return attr.Target, nil
}

// Open returns a reader for the file p: the local copy, or the base content
// (which Content may fetch).
func (f *FS) Open(ctx context.Context, p string) (io.ReadCloser, error) {
	p, err := cleanPath(p)
	if err != nil {
		return nil, err
	}
	f.preloadLazyBaseDir(ctx, p, false)
	const maxRetries = 3
	for attempt := 0; ; attempt++ {
		f.mu.RLock()
		n, err := f.resolveMetaLocked("open", p)
		filesRoot := f.filesRoot
		f.mu.RUnlock()
		switch {
		case err != nil:
			return nil, err
		case n.kind == KindDir:
			return nil, &fs.PathError{Op: "open", Path: p, Err: ErrIsDir}
		case n.kind != KindFile:
			return nil, &fs.PathError{Op: "open", Path: p, Err: fs.ErrInvalid}
		case n.local != "":
			rc, oerr := openLocalReadWithRoot(filesRoot, p, n.local)
			if oerr != nil && attempt < maxRetries && errors.Is(oerr, fs.ErrNotExist) && !f.localStillBound(p, n.local) {
				continue
			}
			return rc, oerr
		}
		return f.content.Open(ctx, n.hash)
	}
}

func openLocalReadWithRoot(filesRoot *os.Root, p, name string) (io.ReadCloser, error) {
	if _, _, err := statLocalWithRoot(filesRoot, name); err != nil {
		return nil, &fs.PathError{Op: "open", Path: p, Err: err}
	}
	file, err := filesRoot.Open(name)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, &fs.PathError{Op: "open", Path: p, Err: fs.ErrInvalid}
	}
	return file, nil
}

// ReadFile returns the content of the file p.
func (f *FS) ReadFile(ctx context.Context, p string) ([]byte, error) {
	r, err := f.Open(ctx, p)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

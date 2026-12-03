package lazyfs

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"sort"
	"time"
)

// Attr describes a path in the merged view.
type Attr struct {
	Kind Kind
	Mode uint32
	Size int64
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
	return Attr{Kind: n.kind, Mode: n.mode, Size: n.size, Local: n.local != "", ContentHash: n.hash, Target: n.target, ModTime: n.modTime}
}

// Stat returns the attributes of p. It never reads content.
func (f *FS) Stat(p string) (Attr, error) {
	p, err := cleanPath(p)
	if err != nil {
		return Attr{}, err
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	n, err := f.resolveLocked("stat", p)
	if err != nil {
		return Attr{}, err
	}
	attr := n.attr()
	if n.local != "" {
		attr.LocalPath = f.localPath(n.local)
	}
	return attr, nil
}

// FileMode returns the native file mode of p from in-memory metadata without
// stating local content on disk. It reports ok == false when p does not exist
// or is not a regular file.
func (f *FS) FileMode(p string) (uint32, bool) {
	p, err := cleanPath(p)
	if err != nil {
		return 0, false
	}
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
		localChildren := f.children[p]
		hasBase := f.baseDirVisibleLocked(p, n)
		// Fast path: pure-base directory with no local overlay children. Base
		// children in Manifest are already sorted, so no map allocation, no
		// per-child lookupMetaLocked, and no re-sorting are needed.
		if len(localChildren) == 0 {
			if !hasBase {
				f.mu.RUnlock()
				return []DirEntry{}, nil
			}
			baseNames := f.base.Children(p)
			out := make([]DirEntry, len(baseNames))
			for i, name := range baseNames {
				be := f.base.entries[joinPath(p, name)]
				out[i] = DirEntry{
					Name: name,
					Attr: Attr{
						Kind:        be.Kind,
						Mode:        be.Mode,
						Size:        be.Size,
						ContentHash: be.ContentHash,
						Target:      be.Target,
					},
				}
			}
			f.mu.RUnlock()
			return out, nil
		}

		// Mixed/local path: collect merged entries in one pass and defer disk
		// Lstat of local files until after releasing f.mu.RLock().
		var baseNames []string
		if hasBase {
			baseNames = f.base.Children(p)
		}
		out := make([]DirEntry, 0, len(baseNames)+len(localChildren))
		for _, name := range baseNames {
			if _, shadowed := localChildren[name]; shadowed {
				continue
			}
			be := f.base.entries[joinPath(p, name)]
			out = append(out, DirEntry{
				Name: name,
				Attr: Attr{
					Kind:        be.Kind,
					Mode:        be.Mode,
					Size:        be.Size,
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
			switch entry.Kind {
			case entryFile:
				if attempt >= maxRetries {
					size, modTime, serr := f.statLocal(entry.Local)
					if serr != nil {
						f.mu.RUnlock()
						return nil, &fs.PathError{Op: "readdir", Path: childPath, Err: serr}
					}
					out = append(out, DirEntry{
						Name: name,
						Attr: Attr{Kind: KindFile, Mode: entry.Mode, Size: size, Local: true, ModTime: modTime},
					})
				} else {
					pending = append(pending, pendingStat{idx: len(out), path: childPath, local: entry.Local})
					out = append(out, DirEntry{
						Name: name,
						Attr: Attr{Kind: KindFile, Mode: entry.Mode, Local: true},
					})
				}
			case entryRef:
				out = append(out, DirEntry{
					Name: name,
					Attr: Attr{Kind: KindFile, Mode: entry.Mode, Size: entry.Size, ContentHash: entry.Hash},
				})
			case entryDir:
				out = append(out, DirEntry{
					Name: name,
					Attr: Attr{Kind: KindDir, Mode: ModeDir},
				})
			case entrySymlink:
				out = append(out, DirEntry{
					Name: name,
					Attr: Attr{Kind: KindSymlink, Mode: ModeSymlink, Size: int64(len(entry.Target)), Target: entry.Target},
				})
			}
		}
		f.mu.RUnlock()

		retry := false
		for _, st := range pending {
			size, modTime, serr := f.statLocal(st.local)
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
	f.mu.RLock()
	n, err := f.resolveLocked("open", p)
	f.mu.RUnlock()
	switch {
	case err != nil:
		return nil, err
	case n.kind == KindDir:
		return nil, &fs.PathError{Op: "open", Path: p, Err: ErrIsDir}
	case n.kind != KindFile:
		return nil, &fs.PathError{Op: "open", Path: p, Err: fs.ErrInvalid}
	case n.local != "":
		return f.openLocalRead(p, n.local)
	}
	return f.content.Open(ctx, n.hash)
}

func (f *FS) openLocalRead(p, name string) (io.ReadCloser, error) {
	if _, _, err := f.statLocal(name); err != nil {
		return nil, &fs.PathError{Op: "open", Path: p, Err: err}
	}
	file, err := f.filesRoot.Open(name)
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

package lazyfs

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
)

// cowCloneCount and disableCowClone are test hooks to verify both the CoW
// reflink copy-up path and the io.Copy fallback.
var (
	cowCloneCount   atomic.Int64
	disableCowClone atomic.Bool
)

// WriteFile replaces the content of the file p, creating it if needed. mode 0
// keeps an existing file's mode (a new file gets ModeFile). It does not read
// the old content.
func (f *FS) WriteFile(p string, data []byte, mode uint32) error {
	p, err := cleanWritablePath(p)
	if err != nil {
		return err
	}
	f.preloadLazyBaseDir(context.Background(), p, false)
	// Pre-check under RLock so invalid paths/targets fail fast without touching
	// disk, and capture filesRoot safely before staging outside f.mu.
	f.mu.RLock()
	filesRoot := f.filesRoot
	if filesRoot == nil {
		f.mu.RUnlock()
		return &fs.PathError{Op: "write", Path: p, Err: fs.ErrClosed}
	}
	if err := f.resolveParentLocked("write", p); err != nil {
		f.mu.RUnlock()
		return err
	}
	if existing, exists := f.lookupMetaLocked(p); exists {
		if existing.kind == KindDir {
			f.mu.RUnlock()
			return &fs.PathError{Op: "write", Path: p, Err: ErrIsDir}
		}
		if existing.kind == KindSymlink {
			f.mu.RUnlock()
			return &fs.PathError{Op: "write", Path: p, Err: fs.ErrInvalid}
		}
	}
	f.mu.RUnlock()

	// Stage file bytes outside f.mu.Lock() so disk writes and fsync never block
	// concurrent reads or metadata operations.
	name, err := f.stageBytes(filesRoot, data)
	if err != nil {
		return err
	}

	var (
		plan         *compactPlan
		garbage      []string
		checkApplied bool
		cleanupName  string
	)
	defer func() {
		if cleanupName != "" {
			_ = filesRoot.Remove(cleanupName)
		}
		f.afterMutation(plan, garbage, checkApplied)
	}()

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.filesRoot == nil {
		cleanupName = name
		return &fs.PathError{Op: "write", Path: p, Err: fs.ErrClosed}
	}
	if err := f.resolveParentLocked("write", p); err != nil {
		cleanupName = name
		return err
	}
	existing, exists := f.lookupMetaLocked(p)
	if exists && existing.kind == KindDir {
		cleanupName = name
		return &fs.PathError{Op: "write", Path: p, Err: ErrIsDir}
	}
	if exists && existing.kind == KindSymlink {
		cleanupName = name
		return &fs.PathError{Op: "write", Path: p, Err: fs.ErrInvalid}
	}
	var ino, gen uint64
	op := "create"
	if exists {
		ino, gen = existing.ino, existing.gen
		op = "write"
	} else {
		ino = f.inodes.allocIno()
		gen = f.inodes.genForNewPath(p)
	}
	if mode == 0 {
		mode = ModeFile
		if exists {
			mode = existing.mode
		}
	}
	if err := f.at("content-written"); err != nil {
		return err
	}
	plan, garbage, err = f.replaceLocked(p, &localEntry{
		Kind:  entryFile,
		Mode:  normalizeFileMode(mode),
		Local: name,
		Ino:   ino,
		Gen:   gen,
	}, existing.local)
	if err != nil {
		return err
	}
	checkApplied = len(garbage) > 0
	f.changes.record(op, p, "")
	return nil
}

func (f *FS) stageBytes(filesRoot *os.Root, data []byte) (string, error) {
	name, err := newLocalName()
	if err != nil {
		return "", err
	}
	file, err := filesRoot.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	if len(data) > 0 {
		if _, err := file.Write(data); err != nil {
			_ = file.Close()
			_ = filesRoot.Remove(name)
			return "", err
		}
	}
	if !f.opts.NoSync {
		if err := file.Sync(); err != nil {
			_ = file.Close()
			_ = filesRoot.Remove(name)
			return "", err
		}
	}
	if err := file.Close(); err != nil {
		_ = filesRoot.Remove(name)
		return "", err
	}
	return name, nil
}

func (f *FS) stageEmptyFile(filesRoot *os.Root) (string, time.Time, error) {
	name, err := newLocalName()
	if err != nil {
		return "", time.Time{}, err
	}
	file, err := filesRoot.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", time.Time{}, err
	}
	if !f.opts.NoSync {
		if err := file.Sync(); err != nil {
			_ = file.Close()
			_ = filesRoot.Remove(name)
			return "", time.Time{}, err
		}
	}
	var modTime time.Time
	if info, err := file.Stat(); err == nil {
		modTime = info.ModTime()
	}
	if err := file.Close(); err != nil {
		_ = filesRoot.Remove(name)
		return "", time.Time{}, err
	}
	return name, modTime, nil
}

// CreateEmptyWritable creates or opens p as a writable local file in a single
// step, returning its attributes (including LocalPath, Ino, and Gen). If p does
// not exist, it creates an empty local file with mode; if p exists and excl is
// set, it fails with fs.ErrExist; otherwise it opens p writable (truncating
// when truncate is set, or copying up base content when not).
func (f *FS) CreateEmptyWritable(ctx context.Context, p string, mode uint32, excl, truncate bool) (Attr, error) {
	p, err := cleanWritablePath(p)
	if err != nil {
		return Attr{}, err
	}
	f.preloadLazyBaseDir(ctx, p, false)

	// Fast pre-check under RLock so errors fail immediately and existing local
	// files / base copy-ups avoid staging an unused empty file.
	f.mu.RLock()
	filesRoot := f.filesRoot
	if filesRoot == nil {
		f.mu.RUnlock()
		return Attr{}, &fs.PathError{Op: "create", Path: p, Err: fs.ErrClosed}
	}
	if err := f.resolveParentLocked("create", p); err != nil {
		f.mu.RUnlock()
		return Attr{}, err
	}
	existing, exists := f.lookupMetaLocked(p)
	if exists {
		if excl {
			f.mu.RUnlock()
			return Attr{}, &fs.PathError{Op: "create", Path: p, Err: fs.ErrExist}
		}
		if existing.kind == KindDir {
			f.mu.RUnlock()
			return Attr{}, &fs.PathError{Op: "create", Path: p, Err: ErrIsDir}
		}
		if existing.kind != KindFile {
			f.mu.RUnlock()
			return Attr{}, &fs.PathError{Op: "create", Path: p, Err: fs.ErrInvalid}
		}
		if existing.local != "" && !truncate {
			localPath := f.localPath(existing.local)
			f.mu.RUnlock()
			if size, modTime, serr := statLocalWithRoot(filesRoot, existing.local); serr == nil {
				return Attr{
					Kind:      KindFile,
					Mode:      existing.mode,
					Size:      size,
					Ino:       existing.ino,
					Gen:       existing.gen,
					Local:     true,
					ModTime:   modTime,
					LocalPath: localPath,
				}, nil
			}
			// Raced with replacement/removal; fall through to serialized path.
		} else if existing.local == "" && !truncate {
			f.mu.RUnlock()
			attr, _, err := f.openWritableInternal(ctx, p, false, false)
			return attr, err
		} else if existing.local != "" && truncate {
			f.mu.RUnlock()
			f.mu.Lock()
			if f.filesRoot == nil {
				f.mu.Unlock()
				return Attr{}, &fs.PathError{Op: "create", Path: p, Err: fs.ErrClosed}
			}
			if cur, ok := f.lookupMetaLocked(p); ok && cur.kind == KindFile && cur.local != "" {
				if err := f.truncateLocalLocked(cur.local); err != nil {
					f.mu.Unlock()
					return Attr{}, err
				}
				size, modTime, serr := f.statLocalLocked(cur.local)
				localPath := f.localPath(cur.local)
				f.changes.record("truncate", p, "")
				f.mu.Unlock()
				if serr != nil {
					return Attr{}, &fs.PathError{Op: "create", Path: p, Err: serr}
				}
				return Attr{
					Kind:      KindFile,
					Mode:      cur.mode,
					Size:      size,
					Ino:       cur.ino,
					Gen:       cur.gen,
					Local:     true,
					ModTime:   modTime,
					LocalPath: localPath,
				}, nil
			}
			f.mu.Unlock()
			// State changed concurrently; fall through to stage a fresh file.
		} else {
			f.mu.RUnlock()
		}
	} else {
		f.mu.RUnlock()
	}

	// Stage empty local file + fsync strictly outside f.mu.Lock().
	name, modTime, err := f.stageEmptyFile(filesRoot)
	if err != nil {
		return Attr{}, err
	}

	var (
		plan         *compactPlan
		garbage      []string
		checkApplied bool
		cleanupName  string
	)
	defer func() {
		if cleanupName != "" {
			_ = filesRoot.Remove(cleanupName)
		}
		f.afterMutation(plan, garbage, checkApplied)
	}()

	f.mu.Lock()
	if f.filesRoot == nil {
		cleanupName = name
		f.mu.Unlock()
		return Attr{}, &fs.PathError{Op: "create", Path: p, Err: fs.ErrClosed}
	}
	if err := f.resolveParentLocked("create", p); err != nil {
		cleanupName = name
		f.mu.Unlock()
		return Attr{}, err
	}
	existing, exists = f.lookupMetaLocked(p)
	if exists {
		if excl {
			cleanupName = name
			f.mu.Unlock()
			return Attr{}, &fs.PathError{Op: "create", Path: p, Err: fs.ErrExist}
		}
		if existing.kind == KindDir {
			cleanupName = name
			f.mu.Unlock()
			return Attr{}, &fs.PathError{Op: "create", Path: p, Err: ErrIsDir}
		}
		if existing.kind != KindFile {
			cleanupName = name
			f.mu.Unlock()
			return Attr{}, &fs.PathError{Op: "create", Path: p, Err: fs.ErrInvalid}
		}
		if existing.local != "" {
			cleanupName = name
			if truncate {
				if err := f.truncateLocalLocked(existing.local); err != nil {
					f.mu.Unlock()
					return Attr{}, err
				}
				f.changes.record("truncate", p, "")
			}
			size, mtime, serr := f.statLocalLocked(existing.local)
			localPath := f.localPath(existing.local)
			f.mu.Unlock()
			if serr != nil {
				return Attr{}, &fs.PathError{Op: "create", Path: p, Err: serr}
			}
			return Attr{
				Kind:      KindFile,
				Mode:      existing.mode,
				Size:      size,
				Ino:       existing.ino,
				Gen:       existing.gen,
				Local:     true,
				ModTime:   mtime,
				LocalPath: localPath,
			}, nil
		}
		if !truncate {
			cleanupName = name
			f.mu.Unlock()
			attr, _, err := f.openWritableInternal(ctx, p, false, false)
			return attr, err
		}
	}

	fileMode := normalizeFileMode(mode)
	if mode == 0 {
		fileMode = ModeFile
	}
	var ino, gen uint64
	op := "create"
	if exists {
		fileMode = existing.mode
		ino, gen = existing.ino, existing.gen
		op = "truncate"
	} else {
		ino = f.inodes.allocIno()
		gen = f.inodes.genForNewPath(p)
	}
	if err := f.at("content-written"); err != nil {
		f.mu.Unlock()
		return Attr{}, err
	}
	plan, garbage, err = f.replaceLocked(p, &localEntry{
		Kind:  entryFile,
		Mode:  fileMode,
		Local: name,
		Ino:   ino,
		Gen:   gen,
	}, existing.local)
	if err != nil {
		f.mu.Unlock()
		return Attr{}, err
	}
	checkApplied = len(garbage) > 0
	localPath := f.localPath(name)
	f.changes.record(op, p, "")
	f.mu.Unlock()
	return Attr{
		Kind:      KindFile,
		Mode:      fileMode,
		Size:      0,
		Ino:       ino,
		Gen:       gen,
		Local:     true,
		ModTime:   modTime,
		LocalPath: localPath,
	}, nil
}

// OpenWritable returns the path of a local file holding p's content, copying
// the base content up first (unless truncate is set, when the copy starts
// empty), so a file system adapter can write it in place. Writes there are
// local edits: Edits hashes the file when asked.
func (f *FS) OpenWritable(ctx context.Context, p string, truncate bool) (string, error) {
	attr, _, err := f.openWritableInternal(ctx, p, truncate, true)
	if err != nil {
		return "", err
	}
	return attr.LocalPath, nil
}

func (f *FS) openWritableInternal(ctx context.Context, p string, truncate, recordTruncate bool) (Attr, string, error) {
	p, err := cleanWritablePath(p)
	if err != nil {
		return Attr{}, "", err
	}
	f.preloadLazyBaseDir(ctx, p, false)
	var (
		n         node
		filesRoot *os.Root
	)
	const maxRetries = 3
	for attempt := 0; ; attempt++ {
		f.mu.RLock()
		filesRoot = f.filesRoot
		if filesRoot == nil {
			f.mu.RUnlock()
			return Attr{}, "", &fs.PathError{Op: "open", Path: p, Err: fs.ErrClosed}
		}
		var rerr error
		n, rerr = f.resolveMetaLocked("open", p)
		f.mu.RUnlock()
		switch {
		case rerr != nil:
			return Attr{}, "", rerr
		case n.kind == KindDir:
			return Attr{}, "", &fs.PathError{Op: "open", Path: p, Err: ErrIsDir}
		case n.kind != KindFile:
			return Attr{}, "", &fs.PathError{Op: "open", Path: p, Err: fs.ErrInvalid}
		case n.local != "" && !truncate:
			size, modTime, serr := statLocalWithRoot(filesRoot, n.local)
			if serr != nil {
				if attempt < maxRetries && errors.Is(serr, fs.ErrNotExist) && !f.localStillBound(p, n.local) {
					continue
				}
				return Attr{}, "", &fs.PathError{Op: "open", Path: p, Err: serr}
			}
			return Attr{
				Kind:      KindFile,
				Mode:      n.mode,
				Size:      size,
				Ino:       n.ino,
				Gen:       n.gen,
				Local:     true,
				ModTime:   modTime,
				LocalPath: f.localPath(n.local),
			}, n.local, nil
		}
		break
	}
	if n.local != "" && truncate {
		f.mu.Lock()
		if f.filesRoot == nil {
			f.mu.Unlock()
			return Attr{}, "", &fs.PathError{Op: "open", Path: p, Err: fs.ErrClosed}
		}
		current, rerr := f.resolveLocked("open", p)
		if rerr != nil {
			f.mu.Unlock()
			return Attr{}, "", rerr
		}
		if current.kind == KindDir {
			f.mu.Unlock()
			return Attr{}, "", &fs.PathError{Op: "open", Path: p, Err: ErrIsDir}
		}
		if current.kind != KindFile {
			f.mu.Unlock()
			return Attr{}, "", &fs.PathError{Op: "open", Path: p, Err: fs.ErrInvalid}
		}
		if current.local != "" {
			err := f.truncateLocalLocked(current.local)
			size, modTime, serr := f.statLocalLocked(current.local)
			local := f.localPath(current.local)
			if err == nil && recordTruncate {
				f.changes.record("truncate", p, "")
			}
			f.mu.Unlock()
			if err != nil {
				return Attr{}, "", err
			}
			if serr != nil {
				return Attr{}, "", &fs.PathError{Op: "open", Path: p, Err: serr}
			}
			return Attr{
				Kind:      KindFile,
				Mode:      current.mode,
				Size:      size,
				Ino:       current.ino,
				Gen:       current.gen,
				Local:     true,
				ModTime:   modTime,
				LocalPath: local,
			}, current.local, nil
		}
		n = current
		filesRoot = f.filesRoot
		f.mu.Unlock()
	}

	// Stage base-file copy-up (fetch/clone/copy, fsync, and atomic rename to
	// final name) strictly outside f.mu so concurrent operations never stall.
	name, modTime, err := f.stageLocalCopy(ctx, filesRoot, n.hash, truncate)
	if err != nil {
		return Attr{}, "", err
	}

	var (
		plan         *compactPlan
		garbage      []string
		checkApplied bool
		cleanupName  string
	)
	defer func() {
		if cleanupName != "" {
			_ = filesRoot.Remove(cleanupName)
		}
		f.afterMutation(plan, garbage, checkApplied)
	}()

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.filesRoot == nil {
		cleanupName = name
		return Attr{}, "", &fs.PathError{Op: "open", Path: p, Err: fs.ErrClosed}
	}
	current, rerr := f.resolveMetaLocked("open", p)
	if rerr != nil {
		cleanupName = name
		return Attr{}, "", rerr
	}
	if current.kind == KindDir {
		cleanupName = name
		return Attr{}, "", &fs.PathError{Op: "open", Path: p, Err: ErrIsDir}
	}
	if current.kind != KindFile {
		cleanupName = name
		return Attr{}, "", &fs.PathError{Op: "open", Path: p, Err: fs.ErrInvalid}
	}
	if current.local != "" {
		cleanupName = name
		size, mtime, serr := f.statLocalLocked(current.local)
		if serr != nil {
			return Attr{}, "", &fs.PathError{Op: "open", Path: p, Err: serr}
		}
		if truncate {
			if err := f.truncateLocalLocked(current.local); err != nil {
				return Attr{}, "", err
			}
			size, mtime, _ = f.statLocalLocked(current.local)
			if recordTruncate {
				f.changes.record("truncate", p, "")
			}
		}
		return Attr{
			Kind:      KindFile,
			Mode:      current.mode,
			Size:      size,
			Ino:       current.ino,
			Gen:       current.gen,
			Local:     true,
			ModTime:   mtime,
			LocalPath: f.localPath(current.local),
		}, current.local, nil
	}
	if current.hash != n.hash {
		cleanupName = name
		return Attr{}, "", &fs.PathError{Op: "open", Path: p, Err: fs.ErrInvalid}
	}
	if err := f.at("content-written"); err != nil {
		return Attr{}, "", err
	}
	plan, garbage, err = f.replaceLocked(p, &localEntry{
		Kind:  entryFile,
		Mode:  current.mode,
		Local: name,
		Ino:   current.ino,
		Gen:   current.gen,
	}, "")
	if err != nil {
		return Attr{}, "", err
	}
	checkApplied = len(garbage) > 0
	if truncate && recordTruncate {
		f.changes.record("truncate", p, "")
	}
	size := current.size
	if truncate {
		size = 0
	}
	return Attr{
		Kind:      KindFile,
		Mode:      current.mode,
		Size:      size,
		Ino:       current.ino,
		Gen:       current.gen,
		Local:     true,
		ModTime:   modTime,
		LocalPath: f.localPath(name),
	}, name, nil
}

func (f *FS) stageLocalCopy(ctx context.Context, filesRoot *os.Root, hash string, truncate bool) (string, time.Time, error) {
	var source io.ReadCloser
	if !truncate {
		var err error
		if source, err = f.content.Open(ctx, hash); err != nil {
			return "", time.Time{}, err
		}
		defer source.Close()
	}
	name, err := newLocalName()
	if err != nil {
		return "", time.Time{}, err
	}
	tmpName := name + ".tmp"
	var modTime time.Time
	clonedOK := false
	if source != nil && !disableCowClone.Load() {
		if srcFile, ok := source.(*os.File); ok {
			cloned, err := cloneLocalFile(srcFile, filesRoot, filepath.Join(f.dir, filesDir), tmpName, f.opts.NoSync)
			if err != nil {
				return "", time.Time{}, err
			}
			if cloned {
				cowCloneCount.Add(1)
				clonedOK = true
			}
		}
	}
	if !clonedOK {
		file, err := filesRoot.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return "", time.Time{}, err
		}
		if source != nil {
			if _, err := io.Copy(file, source); err != nil {
				_ = file.Close()
				_ = filesRoot.Remove(tmpName)
				return "", time.Time{}, err
			}
		}
		if !f.opts.NoSync {
			if err := file.Sync(); err != nil {
				_ = file.Close()
				_ = filesRoot.Remove(tmpName)
				return "", time.Time{}, err
			}
		}
		if info, err := file.Stat(); err == nil {
			modTime = info.ModTime()
		}
		if err := file.Close(); err != nil {
			_ = filesRoot.Remove(tmpName)
			return "", time.Time{}, err
		}
	} else if info, err := filesRoot.Lstat(tmpName); err == nil {
		modTime = info.ModTime()
	}
	if err := verifyRealDir(filepath.Join(f.dir, filesDir)); err != nil {
		_ = filesRoot.Remove(tmpName)
		return "", time.Time{}, err
	}
	if err := os.Rename(f.localPath(tmpName), f.localPath(name)); err != nil {
		_ = filesRoot.Remove(tmpName)
		return "", time.Time{}, err
	}
	return name, modTime, nil
}

func (f *FS) truncateLocalLocked(name string) error {
	if _, _, err := f.statLocalLocked(name); err != nil {
		return err
	}
	file, err := f.filesRoot.OpenFile(name, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	return file.Close()
}

func (f *FS) truncateLocalTo(name string, size int64) error {
	f.mu.RLock()
	filesRoot := f.filesRoot
	f.mu.RUnlock()
	if _, _, err := statLocalWithRoot(filesRoot, name); err != nil {
		return err
	}
	file, err := filesRoot.OpenFile(name, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	err = file.Truncate(size)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return err
}

// Truncate sets the size of the file p.
func (f *FS) Truncate(ctx context.Context, p string, size int64) error {
	clean, err := cleanWritablePath(p)
	if err != nil {
		return err
	}
	if size < 0 {
		return &fs.PathError{Op: "truncate", Path: clean, Err: fs.ErrInvalid}
	}
	const maxRetries = 4
	for attempt := 0; ; attempt++ {
		_, localName, err := f.openWritableInternal(ctx, clean, size == 0, false)
		if err != nil {
			return err
		}
		if size > 0 {
			if err := f.truncateLocalTo(localName, size); err != nil {
				if attempt < maxRetries && errors.Is(err, fs.ErrNotExist) && !f.localStillBound(clean, localName) {
					continue
				}
				return err
			}
		}
		f.changes.record("truncate", clean, "")
		return nil
	}
}

// replaceLocked puts entry at p and returns any compaction plan and replaced
// local content names to clean up after releasing f.mu.Lock().
func (f *FS) replaceLocked(p string, entry *localEntry, oldLocal string) (*compactPlan, []string, error) {
	// On failure the new content file stays: the record may have reached the
	// journal. If it did not, the next Open collects it.
	plan, err := f.commitLocked(map[string]*localEntry{p: entry})
	if err != nil {
		return nil, nil, err
	}
	var garbage []string
	if oldLocal != "" && oldLocal != entry.Local {
		delete(f.hashes, oldLocal)
		garbage = []string{oldLocal}
	}
	return plan, garbage, nil
}

// writeLocalLocked writes a new local content file and returns its name.
func (f *FS) writeLocalLocked(write func(io.Writer) error) (string, error) {
	name, _, err := f.writeLocalFileLocked(write)
	return name, err
}

func (f *FS) writeLocalFileLocked(write func(io.Writer) error) (string, time.Time, error) {
	name, err := newLocalName()
	if err != nil {
		return "", time.Time{}, err
	}
	file, err := f.filesRoot.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", time.Time{}, err
	}
	if err := write(file); err != nil {
		_ = file.Close()
		_ = f.filesRoot.Remove(name)
		return "", time.Time{}, err
	}
	if !f.opts.NoSync {
		if err := file.Sync(); err != nil {
			_ = file.Close()
			return "", time.Time{}, err
		}
	}
	var modTime time.Time
	if info, err := file.Stat(); err == nil {
		modTime = info.ModTime()
	}
	if err := file.Close(); err != nil {
		return "", time.Time{}, err
	}
	if err := f.at("content-written"); err != nil {
		return "", time.Time{}, err
	}
	return name, modTime, nil
}

func (f *FS) deleteLocal(names []string) {
	if f.at("applied") != nil {
		return
	}
	for _, name := range names {
		_ = f.filesRoot.Remove(name)
		delete(f.hashes, name)
	}
}

package nfsfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gitslice.io/gitslice/client/lazyfs"
)

const gsName = ".gs"

// openGsRoot validates that dir is a real directory (not a symlink) and opens
// a kernel-confined os.Root handle over it.
func openGsRoot(dir string) (*os.Root, string, error) {
	cleanDir := filepath.Clean(dir)
	info, err := os.Lstat(cleanDir)
	if err != nil {
		return nil, "", fmt.Errorf("nfsfs: GsDir %q: %w", dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, "", fmt.Errorf("nfsfs: GsDir %q is not a real directory: %w", dir, fs.ErrInvalid)
	}
	root, err := os.OpenRoot(cleanDir)
	if err != nil {
		return nil, "", fmt.Errorf("nfsfs: open GsDir %q: %w", dir, err)
	}
	return root, cleanDir, nil
}

// validateName checks a single NFSv3 directory entry filename.
// If allowDots is false, "." and ".." are rejected (returns existsCode for
// create-like operations or nfs3ErrInval for remove/rename operations).
func validateName(name string, allowDots bool, dotsErr uint32) uint32 {
	if name == "" {
		return nfs3ErrInval
	}
	if len(name) > nfs3MaxNameLen {
		return nfs3ErrNameTooLong
	}
	if strings.IndexByte(name, '/') >= 0 || strings.IndexByte(name, 0) >= 0 {
		return nfs3ErrAcces
	}
	if !allowDots && (name == "." || name == "..") {
		return dotsErr
	}
	return nfs3OK
}

// validateGsRel ensures rel is a clean, relative, single-slash path that
// cannot escape gsDir via "..", absolute prefixes, backslashes, or NUL bytes.
func validateGsRel(rel string) error {
	if rel == "" {
		return nil
	}
	if strings.HasPrefix(rel, "/") || strings.HasSuffix(rel, "/") || strings.IndexByte(rel, 0) >= 0 || strings.IndexByte(rel, '\\') >= 0 {
		return fs.ErrInvalid
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return fs.ErrInvalid
		}
	}
	return nil
}

// gsLstat stats rel inside s.gsRoot without following the final symlink.
func (s *Server) gsLstat(rel string) (os.FileInfo, error) {
	if err := validateGsRel(rel); err != nil {
		return nil, err
	}
	if rel == "" {
		return s.gsRoot.Lstat(".")
	}
	return s.gsRoot.Lstat(rel)
}

// gsSafeAbsPath resolves rel to an absolute OS path strictly beneath s.gsDir,
// verifying via s.gsRoot.Lstat that no ancestor component is a symlink.
// Used only for operations that os.Root does not expose directly in Go 1.24
// (Rename, Symlink, Readlink, Chtimes).
func (s *Server) gsSafeAbsPath(rel string) (string, error) {
	if err := validateGsRel(rel); err != nil {
		return "", err
	}
	if s.gsDir == "" || s.gsRoot == nil {
		return "", fs.ErrNotExist
	}
	// Verify gsDir itself has not been replaced with a symlink.
	if info, err := os.Lstat(s.gsDir); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", fs.ErrPermission
	}
	if rel == "" {
		return s.gsDir, nil
	}
	parts := strings.Split(rel, "/")
	// Every parent component MUST be a real directory inside gsRoot (never a symlink).
	for i := 0; i < len(parts)-1; i++ {
		prefix := strings.Join(parts[:i+1], "/")
		info, err := s.gsRoot.Lstat(prefix)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", fs.ErrPermission
		}
	}
	full := filepath.Join(s.gsDir, filepath.FromSlash(rel))
	if !strings.HasPrefix(full, s.gsDir+string(filepath.Separator)) {
		return "", fs.ErrPermission
	}
	return full, nil
}

func fileInfoToLazyKind(info os.FileInfo) lazyfs.Kind {
	m := info.Mode()
	switch {
	case m&os.ModeSymlink != 0:
		return lazyfs.KindSymlink
	case m.IsDir():
		return lazyfs.KindDir
	default:
		return lazyfs.KindFile
	}
}

func (s *Server) gsFattr3(info os.FileInfo, snap fhSnapshot) fattr3 {
	mode := info.Mode()
	ftype := nf3Reg
	nlink := uint32(1)
	switch {
	case mode&os.ModeSymlink != 0:
		ftype = nf3Lnk
	case mode.IsDir():
		ftype = nf3Dir
		nlink = 2
	case mode&os.ModeNamedPipe != 0:
		ftype = nf3FIFO
	case mode&os.ModeSocket != 0:
		ftype = nf3Sock
	case mode&os.ModeCharDevice != 0:
		ftype = nf3Chr
	case mode&os.ModeDevice != 0:
		ftype = nf3Blk
	}

	uid, gid := s.opts.UID, s.opts.GID
	if stNlink, stUID, stGID, ok := statNlinkOwner(info); ok {
		if stNlink > 0 {
			nlink = stNlink
		}
		if uid == 0 && gid == 0 {
			uid, gid = stUID, stGID
		}
	}

	size := uint64(0)
	if info.Size() > 0 {
		size = uint64(info.Size())
	}
	used := ((size + 511) / 512) * 512

	mtime := info.ModTime().UTC()
	if mtime.IsZero() {
		mtime = s.started
	}
	if snap.hasMtime {
		mtime = snap.mtimeSet
	} else if snap.bumpTime.After(mtime) {
		mtime = snap.bumpTime
	}
	ctime := mtime
	if snap.bumpTime.After(ctime) {
		ctime = snap.bumpTime
	}

	return fattr3{
		Type:   ftype,
		Mode:   uint32(mode.Perm()),
		Nlink:  nlink,
		UID:    uid,
		GID:    gid,
		Size:   size,
		Used:   used,
		FSID:   s.fsid,
		FileID: snap.id,
		Atime:  timeToNFS(mtime),
		Mtime:  timeToNFS(mtime),
		Ctime:  timeToNFS(ctime),
	}
}

// gsStatFattr returns fattr3 for an existing .gs handle snapshot.
func (s *Server) gsStatFattr(snap fhSnapshot) (fattr3, uint32) {
	info, err := s.gsLstat(snap.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			s.handles.evictByID(snap.id)
			return fattr3{}, nfs3ErrStale
		}
		return fattr3{}, mapError(err)
	}
	if snap.id != gsHandleID && fileInfoToLazyKind(info) != snap.entryKind {
		s.handles.evictByID(snap.id)
		return fattr3{}, nfs3ErrStale
	}
	return s.gsFattr3(info, snap), nfs3OK
}

// gsChmod changes permissions on rel using an os.Root FD to avoid symlink TOCTOU.
func (s *Server) gsChmod(rel string, perm os.FileMode) error {
	if err := validateGsRel(rel); err != nil {
		return err
	}
	info, err := s.gsLstat(rel)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	target := rel
	if target == "" {
		target = "."
	}
	f, err := s.gsRoot.OpenFile(target, os.O_RDONLY|noFollowFlag, 0)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			full, perr := s.gsSafeAbsPath(rel)
			if perr != nil {
				return perr
			}
			// Re-verify non-symlink right before fallback chmod.
			if reinfo, lerr := s.gsLstat(rel); lerr != nil || reinfo.Mode()&os.ModeSymlink != 0 {
				return fs.ErrPermission
			}
			return os.Chmod(full, perm&0o7777)
		}
		return err
	}
	defer f.Close()
	return f.Chmod(perm & 0o7777)
}

// gsTruncate truncates a regular file inside .gs using an os.Root FD.
func (s *Server) gsTruncate(rel string, size int64) error {
	if err := validateGsRel(rel); err != nil {
		return err
	}
	if rel == "" {
		return lazyfs.ErrIsDir
	}
	info, err := s.gsRoot.Lstat(rel)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return lazyfs.ErrIsDir
	}
	if !info.Mode().IsRegular() {
		return fs.ErrInvalid
	}
	f, err := s.gsRoot.OpenFile(rel, os.O_WRONLY|noFollowFlag, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	finfo, err := f.Stat()
	if err != nil {
		return err
	}
	if !finfo.Mode().IsRegular() {
		return fs.ErrInvalid
	}
	return f.Truncate(size)
}

// gsChtimes updates atime/mtime on a non-symlink entry inside .gs.
func (s *Server) gsChtimes(rel string, atime, mtime time.Time) error {
	info, err := s.gsLstat(rel)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	full, err := s.gsSafeAbsPath(rel)
	if err != nil {
		return err
	}
	return os.Chtimes(full, atime, mtime)
}

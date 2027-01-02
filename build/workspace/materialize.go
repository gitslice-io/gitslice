package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/build/graph"
)

// ImmutableTreeEpoch is the fixed normalized timestamp applied to every file
// and directory inside a materialized immutable sandbox input tree so host
// filesystem mtime/atime edits cannot cause cached and fresh runs to diverge.
var ImmutableTreeEpoch = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// MaxMaterializedTreeBytes caps total regular-file bytes copied into an
// immutable sandbox input tree before failing closed.
const MaxMaterializedTreeBytes int64 = 512 << 20 // 512 MiB

// EmptyModCacheDigest is the canonical digest for an empty materialized module
// cache (when a workspace has no external module dependencies).
const EmptyModCacheDigest = "sha256:empty-modcache-v1"

// MaterializedTree holds an immutable, timestamp- and permission-normalized
// copy of a workspace (excluding VCS metadata directories .gs and .git) or
// pinned dependency tree together with the exact content digests computed from
// the copied bytes and resulting filesystem modes.
type MaterializedTree struct {
	Dir                     string
	WorkspaceSnapshotDigest string
	FileDigests             map[string]graph.FileDigest
}

// StagingError records a sandbox input staging failure together with the stage
// ("workspace" or "pinned_deps") and offending relative/host path so callers
// can surface the exact staging error before launching any build tool.
type StagingError struct {
	Stage string
	Path  string
	Err   error
}

func (e *StagingError) Error() string {
	if e == nil {
		return ""
	}
	if e.Path != "" {
		return fmt.Sprintf("sandbox %s staging failed at %q: %v", e.Stage, e.Path, e.Err)
	}
	return fmt.Sprintf("sandbox %s staging failed: %v", e.Stage, e.Err)
}

func (e *StagingError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// StagedInputs is the single shared description of staged workspace and
// pinned-dependency inputs consumed identically by both the planner (for action
// keys and canonical env translation) and the sandbox executor (for bind mounts
// and command execution).
type StagedInputs struct {
	WorkspaceRoot           string
	SandboxWorkspaceMount   string
	SandboxModCacheMount    string
	WorkspaceTree           *MaterializedTree
	ModCacheTree            *MaterializedTree
	WorkspaceSnapshotDigest string
	FileDigests             map[string]graph.FileDigest
	PinnedDepsDigest        string
	ModCacheStaged          bool
}

// Cleanup removes both materialized temporary trees.
func (s *StagedInputs) Cleanup() {
	if s == nil {
		return
	}
	if s.WorkspaceTree != nil {
		s.WorkspaceTree.Cleanup()
	}
	if s.ModCacheTree != nil {
		s.ModCacheTree.Cleanup()
	}
}

// StageSandboxInputs materializes both the immutable workspace input tree and
// the content-verified pinned dependency tree once, returning a single shared
// StagedInputs description or a structured *StagingError if either step fails.
func StageSandboxInputs(workspaceRoot, workspaceMount, modCacheMount, depRoot string, depDirs, depFiles []string) (*StagedInputs, error) {
	wsTree, err := MaterializeImmutableTree(workspaceRoot)
	if err != nil {
		return nil, err
	}
	modTree, err := MaterializePinnedDepsTree(depRoot, depDirs, depFiles)
	if err != nil {
		wsTree.Cleanup()
		return nil, err
	}
	return &StagedInputs{
		WorkspaceRoot:           workspaceRoot,
		SandboxWorkspaceMount:   workspaceMount,
		SandboxModCacheMount:    modCacheMount,
		WorkspaceTree:           wsTree,
		ModCacheTree:            modTree,
		WorkspaceSnapshotDigest: wsTree.WorkspaceSnapshotDigest,
		FileDigests:             wsTree.FileDigests,
		PinnedDepsDigest:        modTree.WorkspaceSnapshotDigest,
		ModCacheStaged:          true,
	}, nil
}

// Cleanup removes the temporary materialized tree directory, restoring owner
// write/exec permissions on any read-only directories first so cleanup succeeds
// even when the source tree contained 0500/0400 directories.
func (m *MaterializedTree) Cleanup() {
	if m == nil || m.Dir == "" {
		return
	}
	if err := os.RemoveAll(m.Dir); err != nil {
		_ = filepath.WalkDir(m.Dir, func(p string, d fs.DirEntry, werr error) error {
			if werr == nil && d.IsDir() {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
		_ = os.RemoveAll(m.Dir)
	}
}

// MaterializeImmutableTree copies all non-VCS (.gs, .git) files, symlinks, and
// directories from workspaceRoot into a fresh private directory with fresh
// regular-file inodes (never hardlinks), restores exact directory and file
// permission bits (independent of process umask), normalizes all file and
// directory timestamps to ImmutableTreeEpoch, and computes the exact
// WorkspaceSnapshotDigest and per-file FileDigests from the resulting staged
// tree in one pass.
//
// It fails closed (returning an error and cleaning up) on unreadable entries,
// special non-file/non-dir/non-symlink entries, symlinks escaping workspaceRoot,
// or workspaces exceeding MaxWorkspaceSnapshotEntries or MaxMaterializedTreeBytes.
func MaterializeImmutableTree(workspaceRoot string) (*MaterializedTree, error) {
	rootCanon, err := canonicalDir(workspaceRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace root: %w", err)
	}
	stagedDir, err := os.MkdirTemp("", "gs-immutable-tree-*")
	if err != nil {
		return nil, fmt.Errorf("create materialized tree dir: %w", err)
	}
	mat := &MaterializedTree{Dir: stagedDir}
	success := false
	defer func() {
		if !success {
			mat.Cleanup()
		}
	}()

	type matEntry struct {
		rel    string
		isDir  bool
		mode   uint32
		digest graph.FileDigest
	}
	type dirRecord struct {
		dstAbs   string
		perm     fs.FileMode
		entryIdx int
	}
	var entries []matEntry
	var dirRecords []dirRecord
	fileDigests := make(map[string]graph.FileDigest)
	var totalBytes int64

	walkErr := filepath.WalkDir(rootCanon, func(abs string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if abs == rootCanon {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".gs":
				return filepath.SkipDir
			}
		}
		relOS, rerr := filepath.Rel(rootCanon, abs)
		if rerr != nil {
			return rerr
		}
		rel := filepath.ToSlash(relOS)
		if len(entries) >= MaxWorkspaceSnapshotEntries {
			return &StagingError{Stage: "workspace", Path: rel, Err: fmt.Errorf("workspace exceeds max materialized entry cap (%d)", MaxWorkspaceSnapshotEntries)}
		}

		dstAbs := filepath.Join(stagedDir, relOS)
		info, lerr := os.Lstat(abs)
		if lerr != nil {
			return &StagingError{Stage: "workspace", Path: rel, Err: lerr}
		}

		switch {
		case info.Mode().IsDir():
			// Create with owner rwx while staging children; the bottom-up pass
			// below restores the exact source permission bits via os.Chmod
			// (which ignores process umask) and hashes the resulting mode.
			if err := os.MkdirAll(dstAbs, 0o700); err != nil {
				return &StagingError{Stage: "workspace", Path: rel, Err: err}
			}
			idx := len(entries)
			entries = append(entries, matEntry{
				rel:   rel,
				isDir: true,
			})
			dirRecords = append(dirRecords, dirRecord{
				dstAbs:   dstAbs,
				perm:     info.Mode().Perm(),
				entryIdx: idx,
			})
			return nil

		case info.Mode()&os.ModeSymlink != 0:
			target, rerr := os.Readlink(abs)
			if rerr != nil {
				return &StagingError{Stage: "workspace", Path: rel, Err: rerr}
			}
			if filepath.IsAbs(target) || strings.HasPrefix(target, "/") || strings.HasPrefix(target, "\\") {
				return &StagingError{Stage: "workspace", Path: rel, Err: fmt.Errorf("symlink points to absolute path %q outside slice", target)}
			}
			lexTarget := filepath.Clean(filepath.Join(filepath.Dir(abs), filepath.FromSlash(target)))
			if !isWithinDir(rootCanon, lexTarget) {
				return &StagingError{Stage: "workspace", Path: rel, Err: fmt.Errorf("symlink escapes slice root")}
			}
			if resolved, eerr := filepath.EvalSymlinks(abs); eerr == nil {
				if !isWithinDir(rootCanon, filepath.Clean(resolved)) {
					return &StagingError{Stage: "workspace", Path: rel, Err: fmt.Errorf("symlink resolves outside slice root")}
				}
			}
			if err := os.MkdirAll(filepath.Dir(dstAbs), 0o700); err != nil {
				return &StagingError{Stage: "workspace", Path: rel, Err: err}
			}
			if err := os.Symlink(target, dstAbs); err != nil {
				return &StagingError{Stage: "workspace", Path: rel, Err: err}
			}
			sum := sha256.Sum256([]byte(target))
			hash := "symlink:" + hex.EncodeToString(sum[:])
			fd := graph.FileDigest{
				Path:   rel,
				SHA256: hash,
				Mode:   uint32(os.ModeSymlink | info.Mode().Perm()),
			}
			fileDigests[rel] = fd
			entries = append(entries, matEntry{rel: rel, isDir: false, digest: fd})
			return nil

		case info.Mode().IsRegular():
			if err := os.MkdirAll(filepath.Dir(dstAbs), 0o700); err != nil {
				return &StagingError{Stage: "workspace", Path: rel, Err: err}
			}
			src, oerr := os.Open(abs)
			if oerr != nil {
				return &StagingError{Stage: "workspace", Path: rel, Err: oerr}
			}
			perm := info.Mode().Perm()
			dst, cerr := os.OpenFile(dstAbs, os.O_CREATE|os.O_WRONLY|os.O_EXCL, perm|0o600)
			if cerr != nil {
				_ = src.Close()
				return &StagingError{Stage: "workspace", Path: rel, Err: cerr}
			}
			h := sha256.New()
			n, copyErr := io.Copy(io.MultiWriter(dst, h), io.LimitReader(src, MaxMaterializedTreeBytes-totalBytes+1))
			closeSrcErr := src.Close()
			closeDstErr := dst.Close()
			if copyErr != nil {
				return &StagingError{Stage: "workspace", Path: rel, Err: copyErr}
			}
			if closeSrcErr != nil {
				return &StagingError{Stage: "workspace", Path: rel, Err: closeSrcErr}
			}
			if closeDstErr != nil {
				return &StagingError{Stage: "workspace", Path: rel, Err: closeDstErr}
			}
			totalBytes += n
			if totalBytes > MaxMaterializedTreeBytes {
				return &StagingError{Stage: "workspace", Path: rel, Err: fmt.Errorf("workspace exceeds max materialized byte cap (%d)", MaxMaterializedTreeBytes)}
			}
			if err := os.Chtimes(dstAbs, ImmutableTreeEpoch, ImmutableTreeEpoch); err != nil {
				return &StagingError{Stage: "workspace", Path: rel, Err: err}
			}
			if err := os.Chmod(dstAbs, perm); err != nil {
				return &StagingError{Stage: "workspace", Path: rel, Err: err}
			}
			st, serr := os.Lstat(dstAbs)
			if serr != nil {
				return &StagingError{Stage: "workspace", Path: rel, Err: serr}
			}
			fd := graph.FileDigest{
				Path:   rel,
				SHA256: "sha256:" + hex.EncodeToString(h.Sum(nil)),
				Mode:   uint32(st.Mode().Perm()),
			}
			fileDigests[rel] = fd
			entries = append(entries, matEntry{rel: rel, isDir: false, digest: fd})
			return nil

		default:
			return &StagingError{Stage: "workspace", Path: rel, Err: fmt.Errorf("unsupported non-regular filesystem entry (mode %s)", info.Mode())}
		}
	})
	if walkErr != nil {
		return nil, walkErr
	}

	// Re-hash relative symlinks against the materialized tree BEFORE restricting
	// directory modes (in case a symlink targets a file inside a 0500 dir) so
	// the symlink target digest matches the exact bytes copied into stagedDir.
	for i := range entries {
		if entries[i].isDir || !strings.HasPrefix(entries[i].digest.SHA256, "symlink:") {
			continue
		}
		dstAbs := filepath.Join(stagedDir, filepath.FromSlash(entries[i].rel))
		target, rerr := os.Readlink(dstAbs)
		if rerr != nil {
			return nil, rerr
		}
		sum := sha256.Sum256([]byte(target))
		hash := "symlink:" + hex.EncodeToString(sum[:])
		if targetInfo, serr := os.Stat(dstAbs); serr == nil && targetInfo.Mode().IsRegular() {
			if raw, rerr := os.ReadFile(dstAbs); rerr == nil {
				csum := sha256.Sum256(raw)
				hash += ":" + hex.EncodeToString(csum[:])
			}
		}
		entries[i].digest.SHA256 = hash
		fileDigests[entries[i].rel] = entries[i].digest
	}

	// Restore directory timestamps AND exact permissions bottom-up (deepest first)
	// and hash the resulting staged modes from os.Lstat so the digest matches
	// the exact permissions visible inside the sandbox regardless of host umask.
	sort.Slice(dirRecords, func(i, j int) bool {
		if len(dirRecords[i].dstAbs) != len(dirRecords[j].dstAbs) {
			return len(dirRecords[i].dstAbs) > len(dirRecords[j].dstAbs)
		}
		return dirRecords[i].dstAbs > dirRecords[j].dstAbs
	})
	for _, dr := range dirRecords {
		if err := os.Chtimes(dr.dstAbs, ImmutableTreeEpoch, ImmutableTreeEpoch); err != nil {
			return nil, err
		}
		if err := os.Chmod(dr.dstAbs, dr.perm); err != nil {
			return nil, err
		}
		st, serr := os.Lstat(dr.dstAbs)
		if serr != nil {
			return nil, serr
		}
		entries[dr.entryIdx].mode = uint32(os.ModeDir | st.Mode().Perm())
	}
	if err := os.Chtimes(stagedDir, ImmutableTreeEpoch, ImmutableTreeEpoch); err != nil {
		return nil, err
	}
	if err := os.Chmod(stagedDir, 0o755); err != nil {
		return nil, err
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].rel != entries[j].rel {
			return entries[i].rel < entries[j].rel
		}
		return !entries[i].isDir && entries[j].isDir
	})

	h := sha256.New()
	_, _ = h.Write([]byte("ws-snap-v2\x00"))
	var modeBuf [4]byte
	for _, e := range entries {
		if e.isDir {
			_, _ = h.Write([]byte("d\x00"))
			_, _ = h.Write([]byte(e.rel))
			_, _ = h.Write([]byte{0})
			modeBuf[0] = byte(e.mode >> 24)
			modeBuf[1] = byte(e.mode >> 16)
			modeBuf[2] = byte(e.mode >> 8)
			modeBuf[3] = byte(e.mode)
			_, _ = h.Write(modeBuf[:])
			continue
		}
		_, _ = h.Write([]byte("f\x00"))
		_, _ = h.Write([]byte(e.rel))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(e.digest.SHA256))
		_, _ = h.Write([]byte{0})
		modeBuf[0] = byte(e.digest.Mode >> 24)
		modeBuf[1] = byte(e.digest.Mode >> 16)
		modeBuf[2] = byte(e.digest.Mode >> 8)
		modeBuf[3] = byte(e.digest.Mode)
		_, _ = h.Write(modeBuf[:])
	}

	success = true
	mat.WorkspaceSnapshotDigest = "sha256:" + hex.EncodeToString(h.Sum(nil))
	mat.FileDigests = fileDigests
	return mat, nil
}

// MaterializePinnedDepsTree materializes ONLY the explicitly resolved external
// dependency directories (depDirs) and metadata files (depFiles) under depRoot
// into a fresh private directory with independent regular-file inodes,
// normalized timestamps, and deterministic permissions, computing a content
// digest over every copied file, symlink, and directory.
//
// When depDirs and depFiles are both empty, an empty staged directory is
// created with EmptyModCacheDigest so no host module cache is exposed to the
// sandbox.
func MaterializePinnedDepsTree(depRoot string, depDirs, depFiles []string) (*MaterializedTree, error) {
	stagedDir, err := os.MkdirTemp("", "gs-pinned-deps-*")
	if err != nil {
		return nil, fmt.Errorf("create materialized deps dir: %w", err)
	}
	mat := &MaterializedTree{Dir: stagedDir}
	success := false
	defer func() {
		if !success {
			mat.Cleanup()
		}
	}()

	if len(depDirs) == 0 && len(depFiles) == 0 {
		if err := os.Chtimes(stagedDir, ImmutableTreeEpoch, ImmutableTreeEpoch); err != nil {
			return nil, err
		}
		if err := os.Chmod(stagedDir, 0o755); err != nil {
			return nil, err
		}
		success = true
		mat.WorkspaceSnapshotDigest = EmptyModCacheDigest
		return mat, nil
	}

	rootCanon, err := canonicalDir(depRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve pinned deps root: %w", err)
	}

	type depEntry struct {
		rel   string
		isDir bool
		mode  uint32
		hash  string
	}
	entriesByKey := make(map[string]depEntry)
	dirPerms := make(map[string]fs.FileMode)
	var totalBytes int64
	var entryCount int

	ensureParentDirs := func(relOS string) error {
		dir := filepath.Dir(relOS)
		if dir == "." || dir == "" {
			return nil
		}
		parts := strings.Split(filepath.ToSlash(dir), "/")
		curRel := ""
		for _, part := range parts {
			if part == "" || part == "." {
				continue
			}
			if curRel == "" {
				curRel = part
			} else {
				curRel += "/" + part
			}
			dstAbs := filepath.Join(stagedDir, filepath.FromSlash(curRel))
			if err := os.MkdirAll(dstAbs, 0o755); err != nil {
				return err
			}
			if _, ok := dirPerms[curRel]; !ok {
				dirPerms[curRel] = 0o755
			}
		}
		return nil
	}

	copyRegular := func(srcAbs, rel string, perm fs.FileMode) error {
		if _, exists := entriesByKey["f:"+rel]; exists {
			return nil
		}
		if entryCount >= MaxWorkspaceSnapshotEntries {
			return fmt.Errorf("pinned deps exceed max entry cap (%d)", MaxWorkspaceSnapshotEntries)
		}
		if err := ensureParentDirs(filepath.FromSlash(rel)); err != nil {
			return err
		}
		dstAbs := filepath.Join(stagedDir, filepath.FromSlash(rel))
		src, oerr := os.Open(srcAbs)
		if oerr != nil {
			return oerr
		}
		dst, cerr := os.OpenFile(dstAbs, os.O_CREATE|os.O_WRONLY|os.O_EXCL, perm|0o600)
		if cerr != nil {
			_ = src.Close()
			return cerr
		}
		h := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(dst, h), io.LimitReader(src, MaxMaterializedTreeBytes-totalBytes+1))
		closeSrcErr := src.Close()
		closeDstErr := dst.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeSrcErr != nil {
			return closeSrcErr
		}
		if closeDstErr != nil {
			return closeDstErr
		}
		totalBytes += n
		if totalBytes > MaxMaterializedTreeBytes {
			return fmt.Errorf("pinned deps exceed max byte cap (%d)", MaxMaterializedTreeBytes)
		}
		if err := os.Chtimes(dstAbs, ImmutableTreeEpoch, ImmutableTreeEpoch); err != nil {
			return err
		}
		if err := os.Chmod(dstAbs, perm); err != nil {
			return err
		}
		st, serr := os.Lstat(dstAbs)
		if serr != nil {
			return serr
		}
		entriesByKey["f:"+rel] = depEntry{
			rel:   rel,
			isDir: false,
			mode:  uint32(st.Mode().Perm()),
			hash:  "sha256:" + hex.EncodeToString(h.Sum(nil)),
		}
		entryCount++
		return nil
	}

	sortedDirs := append([]string(nil), depDirs...)
	sort.Strings(sortedDirs)
	for _, rawDir := range sortedDirs {
		dirCanon, derr := canonicalDir(rawDir)
		if derr != nil || !isWithinDir(rootCanon, dirCanon) {
			return nil, fmt.Errorf("pinned dep dir %q is outside root %q", rawDir, rootCanon)
		}
		werr := filepath.WalkDir(dirCanon, func(abs string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			relOS, rerr := filepath.Rel(rootCanon, abs)
			if rerr != nil {
				return rerr
			}
			rel := filepath.ToSlash(relOS)
			if rel == "." || rel == "" {
				return nil
			}
			info, lerr := os.Lstat(abs)
			if lerr != nil {
				return lerr
			}
			switch {
			case info.Mode().IsDir():
				if err := ensureParentDirs(relOS); err != nil {
					return err
				}
				dstAbs := filepath.Join(stagedDir, relOS)
				if err := os.MkdirAll(dstAbs, 0o700); err != nil {
					return err
				}
				dirPerms[rel] = info.Mode().Perm()
				return nil
			case info.Mode().IsRegular():
				return copyRegular(abs, rel, info.Mode().Perm())
			case info.Mode()&os.ModeSymlink != 0:
				target, rlErr := os.Readlink(abs)
				if rlErr != nil {
					return rlErr
				}
				if filepath.IsAbs(target) {
					return fmt.Errorf("pinned dep symlink %q points to absolute path %q", rel, target)
				}
				lex := filepath.Clean(filepath.Join(filepath.Dir(abs), filepath.FromSlash(target)))
				if !isWithinDir(dirCanon, lex) {
					return fmt.Errorf("pinned dep symlink %q escapes module dir %q", rel, dirCanon)
				}
				if _, exists := entriesByKey["f:"+rel]; exists {
					return nil
				}
				if err := ensureParentDirs(relOS); err != nil {
					return err
				}
				dstAbs := filepath.Join(stagedDir, relOS)
				if err := os.Symlink(target, dstAbs); err != nil {
					return err
				}
				sum := sha256.Sum256([]byte(target))
				entriesByKey["f:"+rel] = depEntry{
					rel:   rel,
					isDir: false,
					mode:  uint32(os.ModeSymlink | info.Mode().Perm()),
					hash:  "symlink:" + hex.EncodeToString(sum[:]),
				}
				entryCount++
				return nil
			default:
				return fmt.Errorf("unsupported pinned dep entry %q (mode %s)", rel, info.Mode())
			}
		})
		if werr != nil {
			return nil, werr
		}
	}

	sortedFiles := append([]string(nil), depFiles...)
	sort.Strings(sortedFiles)
	for _, rawFile := range sortedFiles {
		fileCanon, ferr := canonicalDir(rawFile)
		if ferr != nil || !isWithinDir(rootCanon, fileCanon) {
			return nil, fmt.Errorf("pinned dep file %q is outside root %q", rawFile, rootCanon)
		}
		info, lerr := os.Lstat(fileCanon)
		if lerr != nil {
			return nil, lerr
		}
		if !info.Mode().IsRegular() {
			continue
		}
		relOS, rerr := filepath.Rel(rootCanon, fileCanon)
		if rerr != nil {
			return nil, rerr
		}
		if err := copyRegular(fileCanon, filepath.ToSlash(relOS), info.Mode().Perm()); err != nil {
			return nil, err
		}
	}

	// Restore directory timestamps and exact modes bottom-up, and record actual modes.
	dirRels := make([]string, 0, len(dirPerms))
	for r := range dirPerms {
		dirRels = append(dirRels, r)
	}
	sort.Slice(dirRels, func(i, j int) bool {
		if len(dirRels[i]) != len(dirRels[j]) {
			return len(dirRels[i]) > len(dirRels[j])
		}
		return dirRels[i] > dirRels[j]
	})
	for _, rel := range dirRels {
		dstAbs := filepath.Join(stagedDir, filepath.FromSlash(rel))
		if err := os.Chtimes(dstAbs, ImmutableTreeEpoch, ImmutableTreeEpoch); err != nil {
			return nil, err
		}
		if err := os.Chmod(dstAbs, dirPerms[rel]); err != nil {
			return nil, err
		}
		st, serr := os.Lstat(dstAbs)
		if serr != nil {
			return nil, serr
		}
		entriesByKey["d:"+rel] = depEntry{
			rel:   rel,
			isDir: true,
			mode:  uint32(os.ModeDir | st.Mode().Perm()),
		}
	}
	if err := os.Chtimes(stagedDir, ImmutableTreeEpoch, ImmutableTreeEpoch); err != nil {
		return nil, err
	}
	if err := os.Chmod(stagedDir, 0o755); err != nil {
		return nil, err
	}

	all := make([]depEntry, 0, len(entriesByKey))
	for _, e := range entriesByKey {
		all = append(all, e)
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].rel != all[j].rel {
			return all[i].rel < all[j].rel
		}
		return !all[i].isDir && all[j].isDir
	})

	h := sha256.New()
	_, _ = h.Write([]byte("modcache-v1\x00"))
	var modeBuf [4]byte
	for _, e := range all {
		if e.isDir {
			_, _ = h.Write([]byte("d\x00"))
			_, _ = h.Write([]byte(e.rel))
			_, _ = h.Write([]byte{0})
			modeBuf[0] = byte(e.mode >> 24)
			modeBuf[1] = byte(e.mode >> 16)
			modeBuf[2] = byte(e.mode >> 8)
			modeBuf[3] = byte(e.mode)
			_, _ = h.Write(modeBuf[:])
			continue
		}
		_, _ = h.Write([]byte("f\x00"))
		_, _ = h.Write([]byte(e.rel))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(e.hash))
		_, _ = h.Write([]byte{0})
		modeBuf[0] = byte(e.mode >> 24)
		modeBuf[1] = byte(e.mode >> 16)
		modeBuf[2] = byte(e.mode >> 8)
		modeBuf[3] = byte(e.mode)
		_, _ = h.Write(modeBuf[:])
	}

	success = true
	mat.WorkspaceSnapshotDigest = "sha256:" + hex.EncodeToString(h.Sum(nil))
	return mat, nil
}

// ComputePinnedDepsDigest computes the exact same "modcache-v1" content digest
// as MaterializePinnedDepsTree without copying files to disk, so non-sandboxed
// strict actions (e.g. local vet/build) still bind resolved external modules
// into ActionKeyInputs.PinnedDepsDigest.
func ComputePinnedDepsDigest(depRoot string, depDirs, depFiles []string) (string, error) {
	if len(depDirs) == 0 && len(depFiles) == 0 {
		return EmptyModCacheDigest, nil
	}
	rootCanon, err := canonicalDir(depRoot)
	if err != nil {
		return "", &StagingError{Stage: "pinned_deps", Path: depRoot, Err: fmt.Errorf("resolve pinned deps root: %w", err)}
	}
	type depEntry struct {
		rel   string
		isDir bool
		mode  uint32
		hash  string
	}
	entriesByKey := make(map[string]depEntry)
	dirPerms := make(map[string]fs.FileMode)
	var totalBytes int64
	var entryCount int

	ensureParentDirs := func(relOS string) {
		dir := filepath.Dir(relOS)
		if dir == "." || dir == "" {
			return
		}
		parts := strings.Split(filepath.ToSlash(dir), "/")
		curRel := ""
		for _, part := range parts {
			if part == "" || part == "." {
				continue
			}
			if curRel == "" {
				curRel = part
			} else {
				curRel += "/" + part
			}
			if _, ok := dirPerms[curRel]; !ok {
				dirPerms[curRel] = 0o755
			}
		}
	}

	hashRegular := func(srcAbs, rel string, perm fs.FileMode) error {
		if _, exists := entriesByKey["f:"+rel]; exists {
			return nil
		}
		if entryCount >= MaxWorkspaceSnapshotEntries {
			return &StagingError{Stage: "pinned_deps", Path: rel, Err: fmt.Errorf("pinned deps exceed max entry cap (%d)", MaxWorkspaceSnapshotEntries)}
		}
		ensureParentDirs(filepath.FromSlash(rel))
		src, oerr := os.Open(srcAbs)
		if oerr != nil {
			return &StagingError{Stage: "pinned_deps", Path: rel, Err: oerr}
		}
		h := sha256.New()
		n, copyErr := io.Copy(h, io.LimitReader(src, MaxMaterializedTreeBytes-totalBytes+1))
		closeErr := src.Close()
		if copyErr != nil {
			return &StagingError{Stage: "pinned_deps", Path: rel, Err: copyErr}
		}
		if closeErr != nil {
			return &StagingError{Stage: "pinned_deps", Path: rel, Err: closeErr}
		}
		totalBytes += n
		if totalBytes > MaxMaterializedTreeBytes {
			return &StagingError{Stage: "pinned_deps", Path: rel, Err: fmt.Errorf("pinned deps exceed max byte cap (%d)", MaxMaterializedTreeBytes)}
		}
		entriesByKey["f:"+rel] = depEntry{
			rel:   rel,
			isDir: false,
			mode:  uint32(perm),
			hash:  "sha256:" + hex.EncodeToString(h.Sum(nil)),
		}
		entryCount++
		return nil
	}

	sortedDirs := append([]string(nil), depDirs...)
	sort.Strings(sortedDirs)
	for _, rawDir := range sortedDirs {
		dirCanon, derr := canonicalDir(rawDir)
		if derr != nil || !isWithinDir(rootCanon, dirCanon) {
			return "", &StagingError{Stage: "pinned_deps", Path: rawDir, Err: fmt.Errorf("pinned dep dir is outside root %q", rootCanon)}
		}
		werr := filepath.WalkDir(dirCanon, func(abs string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return &StagingError{Stage: "pinned_deps", Path: abs, Err: walkErr}
			}
			relOS, rerr := filepath.Rel(rootCanon, abs)
			if rerr != nil {
				return rerr
			}
			rel := filepath.ToSlash(relOS)
			if rel == "." || rel == "" {
				return nil
			}
			info, lerr := os.Lstat(abs)
			if lerr != nil {
				return &StagingError{Stage: "pinned_deps", Path: rel, Err: lerr}
			}
			switch {
			case info.Mode().IsDir():
				ensureParentDirs(relOS)
				dirPerms[rel] = info.Mode().Perm()
				return nil
			case info.Mode().IsRegular():
				return hashRegular(abs, rel, info.Mode().Perm())
			case info.Mode()&os.ModeSymlink != 0:
				target, rlErr := os.Readlink(abs)
				if rlErr != nil {
					return &StagingError{Stage: "pinned_deps", Path: rel, Err: rlErr}
				}
				if filepath.IsAbs(target) {
					return &StagingError{Stage: "pinned_deps", Path: rel, Err: fmt.Errorf("pinned dep symlink points to absolute path %q", target)}
				}
				lex := filepath.Clean(filepath.Join(filepath.Dir(abs), filepath.FromSlash(target)))
				if !isWithinDir(dirCanon, lex) {
					return &StagingError{Stage: "pinned_deps", Path: rel, Err: fmt.Errorf("pinned dep symlink escapes module dir %q", dirCanon)}
				}
				if _, exists := entriesByKey["f:"+rel]; exists {
					return nil
				}
				ensureParentDirs(relOS)
				sum := sha256.Sum256([]byte(target))
				entriesByKey["f:"+rel] = depEntry{
					rel:   rel,
					isDir: false,
					mode:  uint32(os.ModeSymlink | info.Mode().Perm()),
					hash:  "symlink:" + hex.EncodeToString(sum[:]),
				}
				entryCount++
				return nil
			default:
				return &StagingError{Stage: "pinned_deps", Path: rel, Err: fmt.Errorf("unsupported pinned dep entry (mode %s)", info.Mode())}
			}
		})
		if werr != nil {
			return "", werr
		}
	}

	sortedFiles := append([]string(nil), depFiles...)
	sort.Strings(sortedFiles)
	for _, rawFile := range sortedFiles {
		fileCanon, ferr := canonicalDir(rawFile)
		if ferr != nil || !isWithinDir(rootCanon, fileCanon) {
			return "", &StagingError{Stage: "pinned_deps", Path: rawFile, Err: fmt.Errorf("pinned dep file is outside root %q", rootCanon)}
		}
		info, lerr := os.Lstat(fileCanon)
		if lerr != nil {
			return "", &StagingError{Stage: "pinned_deps", Path: rawFile, Err: lerr}
		}
		if !info.Mode().IsRegular() {
			continue
		}
		relOS, rerr := filepath.Rel(rootCanon, fileCanon)
		if rerr != nil {
			return "", rerr
		}
		if err := hashRegular(fileCanon, filepath.ToSlash(relOS), info.Mode().Perm()); err != nil {
			return "", err
		}
	}

	for rel, perm := range dirPerms {
		entriesByKey["d:"+rel] = depEntry{
			rel:   rel,
			isDir: true,
			mode:  uint32(os.ModeDir | perm),
		}
	}

	all := make([]depEntry, 0, len(entriesByKey))
	for _, e := range entriesByKey {
		all = append(all, e)
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].rel != all[j].rel {
			return all[i].rel < all[j].rel
		}
		return !all[i].isDir && all[j].isDir
	})

	h := sha256.New()
	_, _ = h.Write([]byte("modcache-v1\x00"))
	var modeBuf [4]byte
	for _, e := range all {
		if e.isDir {
			_, _ = h.Write([]byte("d\x00"))
			_, _ = h.Write([]byte(e.rel))
			_, _ = h.Write([]byte{0})
			modeBuf[0] = byte(e.mode >> 24)
			modeBuf[1] = byte(e.mode >> 16)
			modeBuf[2] = byte(e.mode >> 8)
			modeBuf[3] = byte(e.mode)
			_, _ = h.Write(modeBuf[:])
			continue
		}
		_, _ = h.Write([]byte("f\x00"))
		_, _ = h.Write([]byte(e.rel))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(e.hash))
		_, _ = h.Write([]byte{0})
		modeBuf[0] = byte(e.mode >> 24)
		modeBuf[1] = byte(e.mode >> 16)
		modeBuf[2] = byte(e.mode >> 8)
		modeBuf[3] = byte(e.mode)
		_, _ = h.Write(modeBuf[:])
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

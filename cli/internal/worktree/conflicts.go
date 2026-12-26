package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	"io/fs"
	"strconv"
)

// NewConflict constructs a workspace.Conflict record from base, local, and remote states.
func NewConflict(oldBaseCommitID, newBaseCommitID, p string, base workspace.BaseSnapshotFile, baseOK bool, local workspace.BaseSnapshotFile, localOK bool, remote workspace.BaseSnapshotFile, remoteOK bool) workspace.Conflict {
	return workspace.Conflict{
		Path:              p,
		ConflictClass:     ConflictClass(baseOK, localOK, remoteOK),
		OldBaseCommitID:   oldBaseCommitID,
		NewBaseCommitID:   newBaseCommitID,
		BaseFingerprint:   FileFingerprint(base, baseOK),
		LocalFingerprint:  FileFingerprint(local, localOK),
		RemoteFingerprint: FileFingerprint(remote, remoteOK),
		BaseContentHash:   contentHashIfExists(base, baseOK),
		LocalContentHash:  contentHashIfExists(local, localOK),
		RemoteContentHash: contentHashIfExists(remote, remoteOK),
	}
}

// ConflictClass classifies a 3-way conflict based on presence of base, local, and remote sides.
func ConflictClass(baseOK, localOK, remoteOK bool) string {
	switch {
	case !baseOK && localOK && remoteOK:
		return "add/add"
	case baseOK && !localOK && remoteOK:
		return "delete/modify-local"
	case baseOK && localOK && !remoteOK:
		return "modify/delete-remote"
	case localOK && remoteOK:
		return "content"
	default:
		return "modify/delete"
	}
}

// FileFingerprint returns a stable hash:mode string or "missing".
func FileFingerprint(file workspace.BaseSnapshotFile, ok bool) string {
	if !ok {
		return "missing"
	}
	return fmt.Sprintf("%s:%o", file.ContentHash, NormalizedSnapshotMode(file.Mode))
}

func contentHashIfExists(file workspace.BaseSnapshotFile, ok bool) string {
	if !ok {
		return ""
	}
	return file.ContentHash
}

// MaterializeConflict writes 3-way conflict markers for conflict into root.
func MaterializeConflict(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, root string, ws workspace.Config, oldBaseCommitID, newBaseCommitID string, base workspace.BaseSnapshot, current map[string]WorkingFile, remote map[string]RemoteFile, conflict workspace.Conflict) error {
	rel, err := ResolveConfinedWorkspaceRel(root, ws, current, conflict.Path)
	if err != nil {
		return err
	}
	data, mode, ok, err := ConflictContentInRoot(ctx, repo, cache, root, oldBaseCommitID, newBaseCommitID, base, current, remote, conflict)
	if err != nil || !ok {
		return err
	}
	if workspace.IsSymlinkMode(mode) {
		mode = 0o100644
	}
	_, _, err = WriteConfinedFile(root, rel, mode, bytes.NewReader(data))
	return err
}

// ConflictContent builds a conflicted path's file with conflict markers around
// the three sides, and returns its mode. ok is false when a side is binary:
// the local file then stays as it is.
func ConflictContent(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, oldBaseCommitID, newBaseCommitID string, base workspace.BaseSnapshot, current map[string]WorkingFile, remote map[string]RemoteFile, conflict workspace.Conflict) ([]byte, uint32, bool, error) {
	return ConflictContentInRoot(ctx, repo, cache, "", oldBaseCommitID, newBaseCommitID, base, current, remote, conflict)
}

const (
	// MaxTextConflictBytes caps the per-side file size eligible for in-memory
	// 3-way text conflict marker materialization or line merging.
	MaxTextConflictBytes = int64(16 << 20)
	// BinaryProbeBytes is the header prefix inspected for NUL bytes before
	// loading full files into memory.
	BinaryProbeBytes = 8 << 10
)

// ProbeFileTextEligible checks size (<= MaxTextConflictBytes) and probes up to
// BinaryProbeBytes for NUL bytes without loading the full file into memory.
// Returns (eligible, binaryDetected).
func ProbeFileTextEligible(cache *clientcache.ObjectCache, absPath, contentHash string, mode uint32, declaredSize int64) (bool, bool) {
	if declaredSize > MaxTextConflictBytes {
		return false, probeHeaderBinary(cache, absPath, contentHash, mode)
	}
	if absPath != "" && !workspace.IsSymlinkMode(mode) {
		if info, err := os.Stat(absPath); err == nil {
			if info.Size() > MaxTextConflictBytes {
				return false, probePathBinary(absPath)
			}
			if probePathBinary(absPath) {
				return false, true
			}
			return true, false
		}
	}
	if cache != nil && contentHash != "" {
		if _, info, ok := cache.Lookup(contentHash); ok {
			if info.Size() > MaxTextConflictBytes {
				return false, probeCacheBinary(cache, contentHash)
			}
			if probeCacheBinary(cache, contentHash) {
				return false, true
			}
			return true, false
		}
	}
	return true, false
}

func probeHeaderBinary(cache *clientcache.ObjectCache, absPath, contentHash string, mode uint32) bool {
	if absPath != "" && !workspace.IsSymlinkMode(mode) {
		return probePathBinary(absPath)
	}
	if cache != nil && contentHash != "" {
		return probeCacheBinary(cache, contentHash)
	}
	return false
}

func probePathBinary(p string) bool {
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	return probeReaderBinary(f)
}

func probeCacheBinary(cache *clientcache.ObjectCache, hash string) bool {
	f, err := cache.Open(hash)
	if err != nil {
		return false
	}
	defer f.Close()
	return probeReaderBinary(f)
}

func probeReaderBinary(r io.Reader) bool {
	var buf [BinaryProbeBytes]byte
	n, _ := io.ReadFull(r, buf[:])
	return bytes.IndexByte(buf[:n], 0) >= 0
}

// ConflictContentInRoot builds 3-way conflict marker bytes while confining
// local reads to root when non-empty.
func ConflictContentInRoot(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, root, oldBaseCommitID, newBaseCommitID string, base workspace.BaseSnapshot, current map[string]WorkingFile, remote map[string]RemoteFile, conflict workspace.Conflict) ([]byte, uint32, bool, error) {
	baseFile, baseOK := base.Files[conflict.Path]
	localFile, localOK := current[conflict.Path]
	remoteFile, remoteOK := remote[conflict.Path]
	if baseOK {
		if ok, _ := ProbeFileTextEligible(cache, "", baseFile.ContentHash, baseFile.Mode, baseFile.Size); !ok {
			return nil, 0, false, nil
		}
	}
	if localOK {
		if ok, _ := ProbeFileTextEligible(cache, localFile.AbsPath, localFile.ContentHash, localFile.Mode, localFile.Size); !ok {
			return nil, 0, false, nil
		}
	}
	if remoteOK {
		if ok, _ := ProbeFileTextEligible(cache, "", remoteFile.ContentHash, remoteFile.Mode, remoteFile.Size); !ok {
			return nil, 0, false, nil
		}
	}
	baseData, baseExists, err := RemoteFileBytes(ctx, repo, cache, oldBaseCommitID, baseFile, baseOK)
	if err != nil {
		return nil, 0, false, err
	}
	localData, localExists, err := ConfinedLocalWorkspaceFileBytes(root, cache, localFile, localOK)
	if err != nil {
		return nil, 0, false, err
	}
	remoteData, remoteExists, err := RemoteFileBytes(ctx, repo, cache, newBaseCommitID, remoteFile.BaseSnapshotFile, remoteOK)
	if err != nil {
		return nil, 0, false, err
	}
	if !IsTextConflictSide(baseData, baseExists) || !IsTextConflictSide(localData, localExists) || !IsTextConflictSide(remoteData, remoteExists) {
		return nil, 0, false, nil
	}
	var b strings.Builder
	if len(conflict.Hunks) == 1 && strings.HasPrefix(conflict.Hunks[0].Symbol, "semantic: ") {
		reason := strings.TrimPrefix(conflict.Hunks[0].Symbol, "semantic: ")
		b.WriteString("<<<<<<< gitslice local (semantic conflict: ")
		b.WriteString(reason)
		b.WriteString(")\n")
	} else {
		b.WriteString("<<<<<<< gitslice local\n")
	}
	b.WriteString(conflictSideText("local", localData, localExists))
	b.WriteString("||||||| gitslice base\n")
	b.WriteString(conflictSideText("base", baseData, baseExists))
	b.WriteString("=======\n")
	b.WriteString(conflictSideText("remote", remoteData, remoteExists))
	b.WriteString(">>>>>>> gitslice remote\n")
	return []byte(b.String()), NormalizedSnapshotMode(FirstNonZeroMode(localFile.Mode, remoteFile.Mode, baseFile.Mode)), true, nil
}

// MaterializeStackRestackConflicts writes conflict markers for stack restack
// conflicts into the current workspace.
func MaterializeStackRestackConflicts(ctx context.Context, h Host, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, conflicts []workspace.Conflict) error {
	if len(conflicts) == 0 {
		return nil
	}
	root, err := h.workspaceRoot()
	if err != nil {
		return err
	}
	cache, err := h.objectCache()
	if err != nil {
		return err
	}
	blob := corev1.NewBlobServiceClient(conn)
	callCtx := h.authContext(ctx, cfg)
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	for _, conflict := range conflicts {
		if err := MaterializeStackRestackConflict(callCtx, blob, cache, sliceRef, root, ws, conflict); err != nil {
			return err
		}
	}
	return nil
}

// MaterializeStackRestackConflict writes conflict markers for a single stack restack conflict.
func MaterializeStackRestackConflict(ctx context.Context, blob corev1.BlobServiceClient, cache *clientcache.ObjectCache, sliceRef *corev1.SliceRef, root string, ws workspace.Config, conflict workspace.Conflict) error {
	rel, err := RelPath(ws, conflict.Path)
	if err != nil {
		return err
	}
	if existing, readErr := ReadConfinedFile(root, rel); readErr == nil && HasConflictMarkers(existing) {
		return nil
	}
	baseText, err := stackRestackConflictSide(ctx, blob, cache, sliceRef, "base", conflict.BaseContentHash)
	if err != nil {
		return err
	}
	localText, err := stackRestackConflictSide(ctx, blob, cache, sliceRef, "local", conflict.LocalContentHash)
	if err != nil {
		return err
	}
	remoteText, err := stackRestackConflictSide(ctx, blob, cache, sliceRef, "remote", conflict.RemoteContentHash)
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("<<<<<<< gitslice update local\n")
	b.WriteString(localText)
	b.WriteString("||||||| gitslice update base\n")
	b.WriteString(baseText)
	b.WriteString("=======\n")
	b.WriteString(remoteText)
	b.WriteString(">>>>>>> gitslice update remote\n")
	_, _, err = WriteConfinedFile(root, rel, 0o100644, strings.NewReader(b.String()))
	return err
}

func stackRestackConflictSide(ctx context.Context, blob corev1.BlobServiceClient, cache *clientcache.ObjectCache, sliceRef *corev1.SliceRef, label, contentHash string) (string, error) {
	contentHash = strings.TrimSpace(contentHash)
	if contentHash == "" {
		return "(" + label + " side content was not returned)\n", nil
	}
	data, ok, err := readConflictContentHash(ctx, blob, cache, sliceRef, contentHash)
	if err != nil {
		return "", err
	}
	if !ok {
		return "(" + label + " side content is unavailable: " + contentHash + ")\n", nil
	}
	if !utf8.Valid(data) || bytes.Contains(data, []byte{0}) {
		return "(" + label + " side is binary: " + contentHash + ")\n", nil
	}
	text := string(data)
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return text, nil
}

func readConflictContentHash(ctx context.Context, blob corev1.BlobServiceClient, cache *clientcache.ObjectCache, sliceRef *corev1.SliceRef, contentHash string) ([]byte, bool, error) {
	if cache.Exists(contentHash) {
		data, err := cache.Read(contentHash)
		if err != nil {
			return nil, false, err
		}
		if got := objectid.RawContentHash(data); got != contentHash {
			return nil, false, fmt.Errorf("conflict cached content hash mismatch: got %s, want %s", got, contentHash)
		}
		return data, true, nil
	}
	data, err := transfer.ReadBlobStreamBytes(ctx, blob, sliceRef, contentHash, 0, 0)
	if grpcstatus.Code(err) == codes.NotFound {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	cached, err := cache.PutBytes(data)
	if err != nil {
		return nil, false, err
	}
	if cached.ContentHash != contentHash {
		return nil, false, fmt.Errorf("conflict content hash mismatch: got %s, want %s", cached.ContentHash, contentHash)
	}
	return data, true, nil
}

// RemoteFileBytes reads a file's bytes from cache (verifying hash) or from repo.
func RemoteFileBytes(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, commitID string, file workspace.BaseSnapshotFile, exists bool) ([]byte, bool, error) {
	if !exists {
		return nil, false, nil
	}
	if file.ContentHash != "" && cache.Exists(file.ContentHash) {
		data, err := cache.Read(file.ContentHash)
		if err != nil {
			return nil, false, err
		}
		if got := objectid.RawContentHash(data); got != file.ContentHash {
			return nil, false, fmt.Errorf("cached content hash mismatch for %s: got %s, want %s", file.Path, got, file.ContentHash)
		}
		return data, true, nil
	}
	read, err := repo.ReadFile(ctx, &corev1.ReadFileRequest{CommitId: commitID, Path: file.Path})
	if grpcstatus.Code(err) == codes.NotFound {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	cached, err := cache.PutBytes(read.Data)
	if err != nil {
		return nil, false, err
	}
	if file.ContentHash != "" && cached.ContentHash != file.ContentHash {
		return nil, false, fmt.Errorf("remote content hash mismatch for %s: got %s, want %s", file.Path, cached.ContentHash, file.ContentHash)
	}
	return read.Data, true, nil
}

// LocalWorkspaceFileBytes reads a local working file's content bytes.
func LocalWorkspaceFileBytes(file WorkingFile, exists bool) ([]byte, bool, error) {
	if !exists {
		return nil, false, nil
	}
	if workspace.IsSymlinkMode(file.Mode) && file.AbsPath != "" {
		link, err := os.Readlink(file.AbsPath)
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		return []byte(link), true, nil
	}
	return ConfinedLocalWorkspaceFileBytes("", nil, file, exists)
}

// ConfinedLocalWorkspaceFileBytes reads a local working file safely inside root
// (when root is non-empty) or falls back to verified object cache bytes.
func ConfinedLocalWorkspaceFileBytes(root string, cache *clientcache.ObjectCache, file WorkingFile, exists bool) ([]byte, bool, error) {
	if !exists {
		return nil, false, nil
	}
	if file.AbsPath == "" {
		if data, ok, err := transfer.ReadVerifiedCachedBytes(cache, file.ContentHash); err != nil || ok {
			return data, ok, err
		}
		return nil, false, nil
	}
	if root != "" {
		absRoot, err := filepath.Abs(root)
		if err != nil {
			return nil, false, err
		}
		absLocal, err := filepath.Abs(file.AbsPath)
		if err != nil {
			return nil, false, err
		}
		rel, err := filepath.Rel(absRoot, absLocal)
		if err != nil {
			return nil, false, err
		}
		osRel, err := CleanConfinedRelPath(rel)
		if err != nil {
			return nil, false, err
		}
		osRoot, err := os.OpenRoot(absRoot)
		if err != nil {
			return nil, false, err
		}
		defer osRoot.Close()
		parentRel := filepath.Dir(osRel)
		if parentRel != "." {
			if err := workspace.EnsureNoAncestorSymlinksInRoot(osRoot, parentRel); err != nil {
				return nil, false, err
			}
		}
		info, err := osRoot.Lstat(osRel)
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		if info.Mode()&os.ModeSymlink != 0 || workspace.IsSymlinkMode(file.Mode) {
			link, lerr := os.Readlink(absLocal)
			if errors.Is(lerr, os.ErrNotExist) {
				return nil, false, nil
			}
			if lerr != nil {
				return nil, false, lerr
			}
			return []byte(link), true, nil
		}
		f, err := osRoot.Open(osRel)
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		defer f.Close()
		data, err := io.ReadAll(f)
		if err != nil {
			return nil, false, err
		}
		return data, true, nil
	}
	data, err := os.ReadFile(file.AbsPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

// IsTextConflictSide reports whether a conflict side is absent or valid non-binary UTF-8.
func IsTextConflictSide(data []byte, exists bool) bool {
	if !exists {
		return true
	}
	if !utf8.Valid(data) {
		return false
	}
	for _, b := range data {
		if b == 0 {
			return false
		}
	}
	return true
}

func conflictSideText(label string, data []byte, exists bool) string {
	if !exists {
		return "(" + label + " side deleted this file)\n"
	}
	text := string(data)
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return text
}

// ConflictsToProto converts workspace conflicts to proto PatchsetConflict messages.
func ConflictsToProto(conflicts []workspace.Conflict) []*corev1.PatchsetConflict {
	out := make([]*corev1.PatchsetConflict, 0, len(conflicts))
	for _, conflict := range conflicts {
		var hunks []*corev1.ConflictHunk
		if len(conflict.Hunks) > 0 {
			hunks = make([]*corev1.ConflictHunk, 0, len(conflict.Hunks))
			for _, h := range conflict.Hunks {
				hunks = append(hunks, &corev1.ConflictHunk{
					StartLine: int32(h.StartLine),
					EndLine:   int32(h.EndLine),
					Base:      h.Base,
					Ours:      h.Ours,
					Theirs:    h.Theirs,
					Symbol:    h.Symbol,
				})
			}
		}
		out = append(out, &corev1.PatchsetConflict{
			Path:              conflict.Path,
			ConflictClass:     conflict.ConflictClass,
			OldBaseCommitId:   conflict.OldBaseCommitID,
			NewBaseCommitId:   conflict.NewBaseCommitID,
			BaseFingerprint:   conflict.BaseFingerprint,
			LocalFingerprint:  conflict.LocalFingerprint,
			RemoteFingerprint: conflict.RemoteFingerprint,
			BaseContentHash:   conflict.BaseContentHash,
			LocalContentHash:  conflict.LocalContentHash,
			RemoteContentHash: conflict.RemoteContentHash,
			Hunks:             hunks,
		})
	}
	return out
}

// ConflictsFromProto converts proto PatchsetConflict messages to workspace conflicts.
func ConflictsFromProto(conflicts []*corev1.PatchsetConflict) []workspace.Conflict {
	out := make([]workspace.Conflict, 0, len(conflicts))
	for _, conflict := range conflicts {
		if conflict == nil {
			continue
		}
		var hunks []workspace.ConflictHunk
		if len(conflict.GetHunks()) > 0 {
			hunks = make([]workspace.ConflictHunk, 0, len(conflict.GetHunks()))
			for _, h := range conflict.GetHunks() {
				if h == nil {
					continue
				}
				hunks = append(hunks, workspace.ConflictHunk{
					StartLine: int(h.GetStartLine()),
					EndLine:   int(h.GetEndLine()),
					Base:      h.GetBase(),
					Ours:      h.GetOurs(),
					Theirs:    h.GetTheirs(),
					Symbol:    h.GetSymbol(),
				})
			}
		}
		out = append(out, workspace.Conflict{
			Path:              conflict.Path,
			ConflictClass:     conflict.ConflictClass,
			OldBaseCommitID:   conflict.OldBaseCommitId,
			NewBaseCommitID:   conflict.NewBaseCommitId,
			BaseFingerprint:   conflict.BaseFingerprint,
			LocalFingerprint:  conflict.LocalFingerprint,
			RemoteFingerprint: conflict.RemoteFingerprint,
			BaseContentHash:   conflict.BaseContentHash,
			LocalContentHash:  conflict.LocalContentHash,
			RemoteContentHash: conflict.RemoteContentHash,
			Hunks:             hunks,
		})
	}
	return out
}

// ConflictPaths returns the sorted conflict paths.
func ConflictPaths(conflicts []workspace.Conflict) []string {
	out := make([]string, 0, len(conflicts))
	for _, conflict := range conflicts {
		out = append(out, conflict.Path)
	}
	sort.Strings(out)
	return out
}

// ConflictStatePaths returns the sorted conflict paths in state.
func ConflictStatePaths(state workspace.ConflictState) []string {
	return ConflictPaths(state.Conflicts)
}

// UnresolvedConflictPaths returns sorted paths from state whose working files
// still contain conflict markers.
func UnresolvedConflictPaths(h Host, ws workspace.Config, state workspace.ConflictState) ([]string, error) {
	root, err := h.workspaceRoot()
	if err != nil {
		return nil, err
	}
	var unresolved []string
	for _, conflict := range state.Conflicts {
		rel, err := RelPath(ws, conflict.Path)
		if err != nil {
			return nil, err
		}
		data, err := ReadConfinedFile(root, rel)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if HasConflictMarkers(data) {
			unresolved = append(unresolved, conflict.Path)
		}
	}
	sort.Strings(unresolved)
	return unresolved, nil
}

// HasConflictMarkers reports whether data contains Gitslice conflict markers.
func HasConflictMarkers(data []byte) bool {
	text := string(data)
	return strings.Contains(text, "<<<<<<< gitslice local") ||
		strings.Contains(text, "||||||| gitslice base") ||
		strings.Contains(text, ">>>>>>> gitslice remote") ||
		strings.Contains(text, "<<<<<<< gitslice update local") ||
		strings.Contains(text, "||||||| gitslice update base") ||
		strings.Contains(text, ">>>>>>> gitslice update remote") ||
		strings.Contains(text, "<<<<<<< changeset") ||
		strings.Contains(text, ">>>>>>> upstream")
}

const (
	// MaxConflictScanBytes caps the per-file size inspected by the pre-upload
	// merge conflict marker guard. Larger files are skipped to keep pushes fast.
	MaxConflictScanBytes = int64(2 << 20)
	maxReportedConflicts = 10
)

// ConflictMarkerMatch identifies a file and the 1-based starting line numbers
// of complete VCS merge-conflict blocks found in it.
type ConflictMarkerMatch struct {
	Path  string
	Lines []int
}

// FindConflictMarkerLines scans text data for complete column-0 VCS conflict
// blocks (`<<<<<<<` / `<<<<<<< ...` followed later by `=======` followed later
// by `>>>>>>>` / `>>>>>>> ...`) and returns the 1-based line number of each
// block's opening `<<<<<<<` line. Binary content containing a NUL byte,
// isolated `=======` Markdown heading underlines, and lone `<<<<<<<` literals
// without matching `=======` and `>>>>>>>` markers are ignored.
func FindConflictMarkerLines(data []byte) []int {
	if len(data) == 0 || bytes.IndexByte(data, 0) >= 0 {
		return nil
	}
	if !bytes.Contains(data, []byte("<<<<<<<")) {
		return nil
	}
	const (
		stateNone = iota
		stateInOurs
		stateInTheirs
	)
	state := stateNone
	startLine := 0
	lineNum := 0
	var lines []int
	for len(data) > 0 {
		lineNum++
		idx := bytes.IndexByte(data, '\n')
		var line []byte
		if idx >= 0 {
			line = data[:idx]
			data = data[idx+1:]
		} else {
			line = data
			data = nil
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		switch {
		case isConflictStartLine(line):
			state = stateInOurs
			startLine = lineNum
		case state == stateInOurs && isConflictSepLine(line):
			state = stateInTheirs
		case state == stateInTheirs && isConflictEndLine(line):
			lines = append(lines, startLine)
			state = stateNone
			startLine = 0
		}
	}
	return lines
}

func isConflictStartLine(line []byte) bool {
	return bytes.Equal(line, []byte("<<<<<<<")) || bytes.HasPrefix(line, []byte("<<<<<<< "))
}

func isConflictSepLine(line []byte) bool {
	return bytes.Equal(line, []byte("======="))
}

func isConflictEndLine(line []byte) bool {
	return bytes.Equal(line, []byte(">>>>>>>")) || bytes.HasPrefix(line, []byte(">>>>>>> "))
}

// CheckEditsConflictMarkers inspects all upserted text files in found for
// complete VCS merge-conflict blocks before any blobs are uploaded, returning a
// structured `conflict_markers` UserError naming the offending file(s) and line
// number(s). Binary files, symlinks, and files larger than MaxConflictScanBytes
// are skipped.
func CheckEditsConflictMarkers(h Host, ws workspace.Config, found Edits) error {
	if len(found.Edits) == 0 {
		return nil
	}
	var (
		cache       *clientcache.ObjectCache
		cacheLoaded bool
		matches     []ConflictMarkerMatch
	)
	loadCache := func() *clientcache.ObjectCache {
		if !cacheLoaded {
			cacheLoaded = true
			cache, _ = h.objectCache()
		}
		return cache
	}
	for _, edit := range found.Edits {
		if edit == nil {
			continue
		}
		switch edit.Op {
		case "upsert":
		case "rename":
			if edit.ContentHash == "" {
				continue
			}
		default:
			continue
		}
		if workspace.IsSymlinkMode(edit.Mode) {
			continue
		}
		file, hasFile := found.Files[edit.Path]
		if hasFile && workspace.IsSymlinkMode(file.Mode) {
			continue
		}
		if hasFile && file.Size > MaxConflictScanBytes {
			continue
		}
		var (
			data []byte
			ok   bool
		)
		if hasFile && file.AbsPath != "" {
			data, ok = readConfinedFileLimited(file, MaxConflictScanBytes)
		} else {
			hash := edit.ContentHash
			if hasFile && file.ContentHash != "" {
				hash = file.ContentHash
			}
			if hash != "" {
				data, ok = readCachedFileLimited(loadCache(), hash, MaxConflictScanBytes)
			}
		}
		if !ok {
			continue
		}
		lines := FindConflictMarkerLines(data)
		if len(lines) == 0 {
			continue
		}
		displayPath := edit.Path
		if rel, err := RelPath(ws, edit.Path); err == nil && rel != "" {
			displayPath = rel
		}
		matches = append(matches, ConflictMarkerMatch{
			Path:  displayPath,
			Lines: lines,
		})
	}
	if len(matches) == 0 {
		return nil
	}
	return formatConflictMarkersError(matches)
}

func readConfinedFileLimited(file WorkingFile, maxBytes int64) ([]byte, bool) {
	rootDir, relPath := splitConfinedWorkingPath(file)
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, false
	}
	defer root.Close()
	f, err := root.Open(relPath)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxBytes {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		return nil, false
	}
	return data, true
}

func readCachedFileLimited(cache *clientcache.ObjectCache, hash string, maxBytes int64) ([]byte, bool) {
	if cache == nil || hash == "" {
		return nil, false
	}
	if _, info, ok := cache.Lookup(hash); ok {
		if info.Size() > maxBytes {
			return nil, false
		}
	}
	f, err := cache.Open(hash)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false
		}
		return nil, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		return nil, false
	}
	return data, true
}

func formatConflictMarkersError(matches []ConflictMarkerMatch) error {
	formatOne := func(m ConflictMarkerMatch) string {
		lineStrs := make([]string, len(m.Lines))
		for i, n := range m.Lines {
			lineStrs[i] = strconv.Itoa(n)
		}
		label := "line"
		if len(lineStrs) > 1 {
			label = "lines"
		}
		return fmt.Sprintf("%s (%s %s)", m.Path, label, strings.Join(lineStrs, ", "))
	}
	var msg string
	if len(matches) == 1 {
		msg = "unresolved merge conflict markers in " + formatOne(matches[0])
	} else {
		shown := matches
		extra := 0
		if len(shown) > maxReportedConflicts {
			extra = len(shown) - maxReportedConflicts
			shown = shown[:maxReportedConflicts]
		}
		parts := make([]string, len(shown))
		for i, m := range shown {
			parts[i] = formatOne(m)
		}
		msg = fmt.Sprintf("unresolved merge conflict markers in %d files: %s", len(matches), strings.Join(parts, ", "))
		if extra > 0 {
			msg += fmt.Sprintf(", and %d more", extra)
		}
	}
	return UserError(
		"conflict_markers",
		msg,
		"Resolve the <<<<<<< / ======= / >>>>>>> conflict markers and try again, or pass --allow-conflict-markers if intentional.",
	)
}

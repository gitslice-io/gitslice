package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"gitslice.io/gitslice/core/diffutil"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	maxDiffFileBytes        = 4 << 20
	diffBinarySniffBytes    = 8 << 10
	maxDiffOutputBytes      = 16 << 20
	diffBaseSelectorPrefix  = "base:"
	diffSingleflightTimeout = 2 * time.Minute
)

// diffEndpoint identifies one side of a changeset diff: either a patchset's
// result tree (useBase=false) or its recorded base tree (useBase=true, chosen
// via the "base:<selector>" prefix).
type diffEndpoint struct {
	patchset *corev1.Patchset
	useBase  bool
}

func selectDiffEndpoint(cs *corev1.Changeset, selector string) (diffEndpoint, error) {
	trimmed := strings.TrimSpace(selector)
	if strings.HasPrefix(trimmed, diffBaseSelectorPrefix) {
		inner := strings.TrimSpace(strings.TrimPrefix(trimmed, diffBaseSelectorPrefix))
		if inner == "" {
			return diffEndpoint{}, status.Error(codes.InvalidArgument, "base patchset selector is empty")
		}
		ps, err := selectChangesetPatchset(cs, inner)
		if err != nil {
			return diffEndpoint{}, err
		}
		return diffEndpoint{patchset: ps, useBase: true}, nil
	}
	ps, err := selectChangesetPatchset(cs, trimmed)
	if err != nil {
		return diffEndpoint{}, err
	}
	return diffEndpoint{patchset: ps, useBase: false}, nil
}

func firstChangesetPatchset(cs *corev1.Changeset) *corev1.Patchset {
	if cs == nil || len(cs.Patchsets) == 0 {
		return nil
	}
	first := cs.Patchsets[0]
	for _, ps := range cs.Patchsets[1:] {
		if ps != nil && (first == nil || ps.Number < first.Number) {
			first = ps
		}
	}
	return first
}

func diffEndpointID(ep diffEndpoint) string {
	if ep.patchset == nil {
		return ""
	}
	if ep.useBase {
		return diffBaseSelectorPrefix + ep.patchset.Id
	}
	return ep.patchset.Id
}

func (s *ChangesetService) DiffChangeset(ctx context.Context, req *corev1.DiffChangesetRequest) (*corev1.DiffChangesetResponse, error) {
	subjectID := optionalSubject(ctx)
	toSelector := req.Patchset
	if toSelector == "" {
		toSelector = req.ToPatchset
	}
	cs, err := s.getChangesetForDiff(ctx, subjectID, req.ChangesetId, req.FromPatchset, toSelector)
	if err != nil {
		return nil, err
	}
	return s.diffLoadedChangeset(ctx, cs, req.FromPatchset, toSelector, req.Paths, "", maxDiffOutputBytes, req.StatsOnly)
}

func (s *ChangesetService) getChangesetForDiff(ctx context.Context, subjectID, changesetID, fromSelector, toSelector string) (*corev1.Changeset, error) {
	var (
		cs  *corev1.Changeset
		err error
	)
	if loader, ok := s.Changesets.(storage.DiffChangesetLoader); ok {
		cs, err = loader.GetForDiff(ctx, changesetID, fromSelector, toSelector)
	} else {
		cs, err = s.Changesets.Get(ctx, changesetID)
	}
	if err != nil {
		return nil, grpcError(err)
	}
	authorized, _, err := s.authorizeChangesetWithSliceForAction(ctx, subjectID, cs, authz.ActionRead)
	return authorized, err
}

func acquireDiffSlot(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, grpcError(err)
	}
	select {
	case globalDiffFileSem <- struct{}{}:
		return func() { <-globalDiffFileSem }, nil
	case <-ctx.Done():
		return nil, grpcError(ctx.Err())
	}
}

func (s *ChangesetService) doDiffSingleflight(ctx context.Context, key string, fn func(context.Context) (any, error)) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, grpcError(err)
	}
	if key == "" || s == nil || s.changesetCore == nil {
		return fn(ctx)
	}
	ch := s.diffFlight.DoChan(key, func() (any, error) {
		bgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), diffSingleflightTimeout)
		defer cancel()
		return fn(bgCtx)
	})
	select {
	case <-ctx.Done():
		return nil, grpcError(ctx.Err())
	case res := <-ch:
		return res.Val, res.Err
	}
}

func (s *ChangesetService) diffLoadedChangeset(
	ctx context.Context,
	cs *corev1.Changeset,
	fromSelector, toSelector string,
	requestedPaths []string,
	accountRoot string,
	maxOutputBytes int,
	statsOnly bool,
) (*corev1.DiffChangesetResponse, error) {
	if maxOutputBytes <= 0 {
		maxOutputBytes = maxDiffOutputBytes
	}
	toEndpoint, err := selectDiffEndpoint(cs, toSelector)
	if err != nil {
		return nil, err
	}
	explicitFrom := strings.TrimSpace(fromSelector) != ""
	var fromEndpoint diffEndpoint
	if explicitFrom {
		fromEndpoint, err = selectDiffEndpoint(cs, fromSelector)
		if err != nil {
			return nil, err
		}
	} else if toEndpoint.useBase {
		fromEndpoint = diffEndpoint{patchset: firstChangesetPatchset(cs), useBase: true}
	} else {
		fromEndpoint = diffEndpoint{patchset: toEndpoint.patchset, useBase: true}
	}
	var pathFromPatchset *corev1.Patchset
	if explicitFrom || toEndpoint.useBase {
		pathFromPatchset = fromEndpoint.patchset
	}
	paths := changedPathsForDiff(pathFromPatchset, toEndpoint.patchset)
	if accountRoot != "" {
		prefix := strings.TrimRight(accountRoot, "/") + "/"
		scoped := make([]string, 0, len(paths))
		for _, p := range paths {
			if p == accountRoot || strings.HasPrefix(p, prefix) {
				scoped = append(scoped, p)
			}
		}
		paths = scoped
	}
	fromID := ""
	if explicitFrom || toEndpoint.useBase {
		fromID = diffEndpointID(fromEndpoint)
	}
	toID := diffEndpointID(toEndpoint)
	response := &corev1.DiffChangesetResponse{
		ChangesetId:    cs.Id,
		FromPatchsetId: fromID,
		ToPatchsetId:   toID,
		ChangedPaths:   paths,
	}

	diffPaths := paths
	if len(requestedPaths) > 0 {
		requested := make(map[string]struct{}, len(requestedPaths))
		for _, p := range requestedPaths {
			requested[p] = struct{}{}
		}
		diffPaths = make([]string, 0, len(paths))
		for _, p := range paths {
			if _, ok := requested[p]; ok {
				diffPaths = append(diffPaths, p)
			}
		}
	}

	var fromEdits map[string][]*corev1.FileEdit
	if !fromEndpoint.useBase {
		fromEdits = indexPatchsetEdits(fromEndpoint.patchset)
	}
	var toEdits map[string][]*corev1.FileEdit
	if !toEndpoint.useBase {
		toEdits = indexPatchsetEdits(toEndpoint.patchset)
	}

	if statsOnly {
		fullStats := len(requestedPaths) == 0 && accountRoot == ""
		computeStats := func(runCtx context.Context) ([]*corev1.DiffFileStat, error) {
			stats := make([]*corev1.DiffFileStat, len(diffPaths))
			group, groupCtx := errgroup.WithContext(runCtx)
			group.SetLimit(diffFileConcurrency)
			for i, p := range diffPaths {
				i, p := i, p
				group.Go(func() error {
					stat, err := s.diffSinglePathStat(groupCtx, fromEndpoint, toEndpoint, fromEdits, toEdits, p)
					if err != nil {
						return err
					}
					stats[i] = stat
					return nil
				})
			}
			if err := group.Wait(); err != nil {
				return nil, err
			}
			return stats, nil
		}
		if fullStats {
			statsKey := diffStatsCacheKey(cs.Id, fromID, toID)
			val, err := s.doDiffSingleflight(ctx, "stats:"+statsKey, func(flightCtx context.Context) (any, error) {
				if stats, ok := s.readDiffStatsCache(flightCtx, statsKey); ok {
					return stats, nil
				}
				stats, err := computeStats(flightCtx)
				if err != nil {
					return nil, err
				}
				s.writeDiffStatsCache(flightCtx, statsKey, stats)
				return stats, nil
			})
			if err != nil {
				return nil, err
			}
			response.FileStats = val.([]*corev1.DiffFileStat)
			return response, nil
		}
		stats, err := computeStats(ctx)
		if err != nil {
			return nil, err
		}
		response.FileStats = stats
		return response, nil
	}

	fullDiff := len(requestedPaths) == 0 && accountRoot == "" && maxOutputBytes == maxDiffOutputBytes
	computeDiff := func(runCtx context.Context) (string, error) {
		var out strings.Builder
		truncated := false
		for start := 0; start < len(diffPaths) && !truncated; start += diffFileConcurrency {
			end := min(start+diffFileConcurrency, len(diffPaths))
			batchPaths := diffPaths[start:end]
			chunks := make([]string, len(batchPaths))
			group, groupCtx := errgroup.WithContext(runCtx)
			group.SetLimit(diffFileConcurrency)
			for i, p := range batchPaths {
				i, p := i, p
				group.Go(func() error {
					chunk, err := s.diffSinglePath(groupCtx, fromEndpoint, toEndpoint, fromEdits, toEdits, p)
					if err != nil {
						return err
					}
					chunks[i] = chunk
					return nil
				})
			}
			if err := group.Wait(); err != nil {
				return "", err
			}
			for _, chunk := range chunks {
				if chunk == "" {
					continue
				}
				if out.Len()+len(chunk) > maxOutputBytes {
					truncated = true
					break
				}
				out.WriteString(chunk)
			}
		}
		if truncated {
			out.WriteString("# diff output truncated: exceeds total diff size limit\n")
		}
		return out.String(), nil
	}
	if fullDiff {
		cacheKey := diffCacheKey(cs.Id, fromID, toID)
		val, err := s.doDiffSingleflight(ctx, "diff:"+cacheKey, func(flightCtx context.Context) (any, error) {
			if diff, ok := s.readDiffCache(flightCtx, cacheKey); ok {
				return diff, nil
			}
			diffText, err := computeDiff(flightCtx)
			if err != nil {
				return "", err
			}
			s.writeDiffCache(flightCtx, cacheKey, diffText)
			return diffText, nil
		})
		if err != nil {
			return nil, err
		}
		response.Diff = val.(string)
		return response, nil
	}
	diffText, err := computeDiff(ctx)
	if err != nil {
		return nil, err
	}
	response.Diff = diffText
	return response, nil
}

func changedPathsForDiff(from, to *corev1.Patchset) []string {
	seen := map[string]struct{}{}
	for _, patchset := range []*corev1.Patchset{from, to} {
		if patchset == nil {
			continue
		}
		for _, edit := range patchset.FileEdits {
			if edit.GetOp() == "copy" {
				// The source of a copy is read, not changed.
				seen[edit.Path] = struct{}{}
				continue
			}
			for _, p := range editPaths(edit) {
				seen[p] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

type diffBaseFileKey struct {
	commitID string
	treeID   string
	path     string
}

type diffBlobData struct {
	data      []byte
	oversized bool
	binary    bool
}

type diffSide struct {
	file        diffutil.File
	contentHash string
	oversized   bool
	binary      bool
}

type diffContentReader func(ctx context.Context, contentHash string, knownSize int64) (diffBlobData, error)

type diffBaseFileReader func(context.Context, string, string, string) (diffSide, error)

func indexPatchsetEdits(patchset *corev1.Patchset) map[string][]*corev1.FileEdit {
	if patchset == nil || len(patchset.FileEdits) == 0 {
		return nil
	}
	index := make(map[string][]*corev1.FileEdit, len(patchset.FileEdits))
	for _, edit := range patchset.FileEdits {
		switch edit.Op {
		case "delete", "copy", "upsert", "add", "update":
			index[edit.Path] = append(index[edit.Path], edit)
		case "rename":
			if edit.OldPath != "" {
				index[edit.OldPath] = append(index[edit.OldPath], edit)
			}
			if edit.Path != "" && edit.Path != edit.OldPath {
				index[edit.Path] = append(index[edit.Path], edit)
			}
		}
	}
	return index
}

func (s *ChangesetService) diffSinglePath(
	ctx context.Context,
	from, to diffEndpoint,
	fromEdits, toEdits map[string][]*corev1.FileEdit,
	p string,
) (string, error) {
	release, err := acquireDiffSlot(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	oldSide, newSide, err := s.diffPathSides(ctx, from, to, fromEdits, toEdits, p)
	if err != nil {
		return "", err
	}
	if !oldSide.oversized && !newSide.oversized {
		return diffutil.UnifiedFileDiff(oldSide.file, newSide.file), nil
	}
	if oldSide.file.Exists && newSide.file.Exists && oldSide.contentHash != "" && oldSide.contentHash == newSide.contentHash {
		return "", nil
	}
	label := strings.TrimPrefix(p, "/")
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\n", label, label)
	if !oldSide.file.Exists && newSide.file.Exists {
		b.WriteString("new file mode 100644\n")
	}
	if oldSide.file.Exists && !newSide.file.Exists {
		b.WriteString("deleted file mode 100644\n")
	}
	if (oldSide.file.Exists && oldSide.binary) || (newSide.file.Exists && newSide.binary) {
		oldLabel := "/dev/null"
		if oldSide.file.Exists {
			oldLabel = "a/" + label
		}
		newLabel := "/dev/null"
		if newSide.file.Exists {
			newLabel = "b/" + label
		}
		fmt.Fprintf(&b, "Binary files %s and %s differ\n", oldLabel, newLabel)
		return b.String(), nil
	}
	fmt.Fprintf(&b, "Diff too large to render: a/%s and b/%s differ (exceeds %d MiB per-file diff limit)\n", label, label, maxDiffFileBytes>>20)
	return b.String(), nil
}

func (s *ChangesetService) diffSinglePathStat(
	ctx context.Context,
	from, to diffEndpoint,
	fromEdits, toEdits map[string][]*corev1.FileEdit,
	p string,
) (*corev1.DiffFileStat, error) {
	release, err := acquireDiffSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	oldSide, newSide, err := s.diffPathSides(ctx, from, to, fromEdits, toEdits, p)
	if err != nil {
		return nil, err
	}
	stat := &corev1.DiffFileStat{
		Path:       p,
		ChangeKind: diffChangeKind(oldSide.file.Exists, newSide.file.Exists),
	}
	if oldSide.file.Exists && newSide.file.Exists && oldSide.contentHash != "" && oldSide.contentHash == newSide.contentHash {
		return stat, nil
	}
	if oldSide.oversized || newSide.oversized {
		stat.Binary = (oldSide.file.Exists && oldSide.binary) || (newSide.file.Exists && newSide.binary)
		return stat, nil
	}
	var oldData, newData []byte
	if oldSide.file.Exists {
		oldData = oldSide.file.Data
	}
	if newSide.file.Exists {
		newData = newSide.file.Data
	}
	added, removed, binary := diffutil.LineStats(oldData, newData)
	stat.Additions = int32(added)
	stat.Deletions = int32(removed)
	stat.Binary = binary
	return stat, nil
}

func diffChangeKind(oldExists, newExists bool) string {
	switch {
	case !oldExists && newExists:
		return "added"
	case oldExists && !newExists:
		return "deleted"
	default:
		return "modified"
	}
}

func (s *ChangesetService) diffPathSides(
	ctx context.Context,
	from, to diffEndpoint,
	fromEdits, toEdits map[string][]*corev1.FileEdit,
	p string,
) (diffSide, diffSide, error) {
	contentByHash := map[string]diffBlobData{}
	readContent := func(ctx context.Context, contentHash string, knownSize int64) (diffBlobData, error) {
		if blob, ok := contentByHash[contentHash]; ok {
			return blob, nil
		}
		blob, err := s.readDiffContentHash(ctx, contentHash, knownSize)
		if err != nil {
			return diffBlobData{}, err
		}
		contentByHash[contentHash] = blob
		return blob, nil
	}

	// The object-store cache is write-through and does not cache read misses, so
	// this request-local dedup is what removes duplicate base fetches while
	// resolving the old and new sides for one changed path.
	baseFiles := map[diffBaseFileKey]diffSide{}
	readBase := func(ctx context.Context, commitID, treeID, p string) (diffSide, error) {
		key := diffBaseFileKey{commitID: commitID, treeID: treeID, path: p}
		if side, ok := baseFiles[key]; ok {
			return side, nil
		}
		side, err := s.baseFileWithReader(ctx, commitID, treeID, p, readContent)
		if err != nil {
			return diffSide{}, err
		}
		baseFiles[key] = side
		return side, nil
	}

	var oldSide diffSide
	var err error
	if from.useBase {
		oldSide, err = readBase(ctx, from.patchset.BaseCommitId, from.patchset.BaseTreeId, p)
	} else {
		oldSide, err = s.patchsetFileWithReaders(ctx, from.patchset, fromEdits, p, readBase, readContent)
	}
	if err != nil {
		return diffSide{}, diffSide{}, err
	}
	var newSide diffSide
	if to.useBase {
		newSide, err = readBase(ctx, to.patchset.BaseCommitId, to.patchset.BaseTreeId, p)
	} else {
		newSide, err = s.patchsetFileWithReaders(ctx, to.patchset, toEdits, p, readBase, readContent)
	}
	if err != nil {
		return diffSide{}, diffSide{}, err
	}
	return oldSide, newSide, nil
}

func (s *ChangesetService) patchsetFileWithReaders(
	ctx context.Context,
	patchset *corev1.Patchset,
	editsByPath map[string][]*corev1.FileEdit,
	p string,
	readBase diffBaseFileReader,
	readContent diffContentReader,
) (diffSide, error) {
	edits := patchset.FileEdits
	if editsByPath != nil {
		edits = editsByPath[p]
	}
	var side diffSide
	fileSet := false
	for _, edit := range edits {
		switch edit.Op {
		case "delete":
			if edit.Path == p {
				side = diffSide{file: diffutil.File{Path: p}}
				fileSet = true
			}
		case "copy":
			if edit.Path == p {
				oldSide, err := readBase(ctx, patchset.BaseCommitId, patchset.BaseTreeId, edit.OldPath)
				if err != nil {
					return diffSide{}, err
				}
				oldSide.file.Path = p
				side = oldSide
				fileSet = true
			}
		case "rename":
			if edit.OldPath == p {
				side = diffSide{file: diffutil.File{Path: p}}
				fileSet = true
			}
			if edit.Path == p {
				if edit.BlobId != "" || edit.ContentHash != "" {
					return s.editFileWithReader(ctx, edit, p, readContent)
				}
				oldSide, err := readBase(ctx, patchset.BaseCommitId, patchset.BaseTreeId, edit.OldPath)
				if err != nil {
					return diffSide{}, err
				}
				oldSide.file.Path = p
				side = oldSide
				fileSet = true
			}
		case "upsert", "add", "update":
			if edit.Path == p {
				return s.editFileWithReader(ctx, edit, p, readContent)
			}
		}
	}
	if !fileSet {
		return readBase(ctx, patchset.BaseCommitId, patchset.BaseTreeId, p)
	}
	return side, nil
}

func (s *ChangesetService) baseFileWithReader(ctx context.Context, commitID, treeID, p string, readContent diffContentReader) (diffSide, error) {
	var entry *storage.FileEntry
	var err error
	if treeID != "" {
		entry, err = s.Repository.GetFileAtTree(ctx, treeID, p)
	} else {
		entry, err = s.Repository.GetFile(ctx, commitID, p)
	}
	if errors.Is(err, storage.ErrNotFound) {
		return diffSide{file: diffutil.File{Path: p}}, nil
	}
	if err != nil {
		return diffSide{}, grpcError(err)
	}
	blob, err := readContent(ctx, entry.ContentHash, entry.Size)
	if err != nil {
		return diffSide{}, err
	}
	return diffSide{
		file:        diffutil.File{Path: p, Exists: true, Data: blob.data},
		contentHash: entry.ContentHash,
		oversized:   blob.oversized,
		binary:      blob.binary,
	}, nil
}

func (s *ChangesetService) editFileWithReader(ctx context.Context, edit *corev1.FileEdit, p string, readContent diffContentReader) (diffSide, error) {
	contentHash := edit.ContentHash
	var knownSize int64
	if contentHash == "" && edit.BlobId != "" {
		blob, err := s.Blobs.GetByID(ctx, edit.BlobId)
		if err != nil {
			return diffSide{}, grpcError(err)
		}
		contentHash = blob.ContentHash
		knownSize = blob.Size
	}
	if contentHash == "" {
		return diffSide{}, status.Errorf(codes.FailedPrecondition, "edit for %s has no content hash", p)
	}
	blob, err := readContent(ctx, contentHash, knownSize)
	if err != nil {
		return diffSide{}, err
	}
	return diffSide{
		file:        diffutil.File{Path: p, Exists: true, Data: blob.data},
		contentHash: contentHash,
		oversized:   blob.oversized,
		binary:      blob.binary,
	}, nil
}

func sniffDiffBinary(data []byte) bool {
	if len(data) > diffBinarySniffBytes {
		data = data[:diffBinarySniffBytes]
	}
	return bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data)
}

func (s *ChangesetService) readDiffContentHash(ctx context.Context, contentHash string, knownSize int64) (diffBlobData, error) {
	key := objectstore.BlobKey(contentHash)
	if knownSize > maxDiffFileBytes {
		rc, err := s.ObjectStore.Get(ctx, key, 0, diffBinarySniffBytes)
		if err != nil {
			return diffBlobData{}, grpcError(err)
		}
		defer rc.Close()
		sniff, err := io.ReadAll(io.LimitReader(rc, diffBinarySniffBytes))
		if err != nil {
			return diffBlobData{}, grpcError(err)
		}
		return diffBlobData{oversized: true, binary: sniffDiffBinary(sniff)}, nil
	}
	rc, err := s.ObjectStore.Get(ctx, key, 0, maxDiffFileBytes+1)
	if err != nil {
		return diffBlobData{}, grpcError(err)
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxDiffFileBytes+1))
	if err != nil {
		return diffBlobData{}, grpcError(err)
	}
	if len(data) > maxDiffFileBytes {
		return diffBlobData{oversized: true, binary: sniffDiffBinary(data)}, nil
	}
	return diffBlobData{data: data, binary: sniffDiffBinary(data)}, nil
}

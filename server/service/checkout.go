package service

import (
	"context"
	"io"
	"sort"
	"strings"
	"sync"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	checkoutEntriesPerMessage   = 1000
	checkoutContentMessageBytes = 1 << 20
	checkoutInlineFileBytes     = 4 << 20
	checkoutInlineTotalBytes    = 256 << 20
	checkoutObjectReads         = 64
	checkoutMergeBufferEntries  = 64
)

// Checkout streams what a new workspace of a slice needs in one call
// (design/28_benchmarks.md): the slice and the commit, everything under the
// slice's included paths, and, when asked, the content of its files (each
// distinct content once; files up to checkoutInlineFileBytes, up to
// checkoutInlineTotalBytes in all). A checkout over a slow link then costs one
// round trip rather than one each for the slice, the head, the listing and
// the files.
func (s *RepositoryService) Checkout(req *corev1.CheckoutRequest, stream corev1.RepositoryService_CheckoutServer) error {
	ctx := stream.Context()
	if root := strings.TrimSpace(req.GetRootTreeId()); root != "" {
		return s.checkoutTree(ctx, req, root, stream)
	}
	if req.GetSlice() == nil {
		return status.Error(codes.InvalidArgument, "slice is required")
	}
	slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, optionalSubject(ctx), req.GetSlice(), authz.ActionRead)
	if err != nil {
		return err
	}
	commitID := strings.TrimSpace(req.GetCommitId())
	if commitID == "" {
		targetRef, err := resolveSliceTargetRef(ctx, s.Auth, slice, "")
		if err != nil {
			return err
		}
		head, err := s.Repository.GetRef(ctx, targetRef)
		if err != nil {
			return grpcError(err)
		}
		commitID = head.CommitId
	}
	rootTreeID, err := s.Repository.RootTreeForCommit(ctx, commitID)
	if err != nil {
		return grpcError(err)
	}
	sinceRootTreeID := s.checkoutSinceRoot(ctx, req, slice)
	if err := stream.Send(&corev1.CheckoutResponse{Part: &corev1.CheckoutResponse_Header{Header: &corev1.CheckoutHeader{Slice: slice, CommitId: commitID, Delta: sinceRootTreeID != ""}}}); err != nil {
		return err
	}
	if sinceRootTreeID != "" {
		return s.checkoutDelta(ctx, req, slice, sinceRootTreeID, rootTreeID, stream)
	}

	prefixes, err := normalizeAndPruneCheckoutPrefixes(slice.GetDefinition().GetIncludedPaths())
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}

	includeContent := req.GetIncludeContent()
	var inline checkoutInlineCollector
	if includeContent {
		inline = newCheckoutInlineCollector()
	}

	batch := make([]*corev1.TreeEntry, 0, checkoutEntriesPerMessage)
	sendEntries := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := stream.Send(&corev1.CheckoutResponse{Part: &corev1.CheckoutResponse_Entries{Entries: &corev1.CheckoutEntries{Entries: batch}}})
		batch = make([]*corev1.TreeEntry, 0, checkoutEntriesPerMessage)
		return err
	}

	visit := func(entry storage.TreeEntry) (bool, error) {
		batch = append(batch, treeEntryFromRepositoryEntry(entry))
		if includeContent && entry.Kind == "file" {
			inline.add(entry)
		}
		if len(batch) >= checkoutEntriesPerMessage {
			if err := sendEntries(); err != nil {
				return false, err
			}
		}
		return true, nil
	}

	switch len(prefixes) {
	case 0:
	case 1:
		if err := s.Repository.WalkTreeAtTree(ctx, rootTreeID, prefixes[0], "", visit); err != nil {
			return checkoutWalkError(err)
		}
	default:
		if err := walkMergedPrefixes(ctx, s.Repository, rootTreeID, prefixes, visit); err != nil {
			return checkoutWalkError(err)
		}
	}
	if err := sendEntries(); err != nil {
		return err
	}
	if !includeContent {
		return nil
	}
	return s.streamCheckoutContentHashes(ctx, stream, inline.hashes)
}

func checkoutWalkError(err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	return grpcError(err)
}

// normalizeAndPruneCheckoutPrefixes canonicalizes slice included paths and
// drops duplicates or prefixes strictly contained within another included path.
func normalizeAndPruneCheckoutPrefixes(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	normalized := make([]string, 0, len(raw))
	for _, included := range raw {
		p, err := repositoryReadPath(included)
		if err != nil {
			return nil, err
		}
		normalized = append(normalized, p)
	}
	if len(normalized) == 1 {
		return normalized, nil
	}
	// Sort shortest-first so any containing ancestor is kept before its
	// descendants regardless of punctuation ordering (e.g. '-' vs '/').
	sort.Slice(normalized, func(i, j int) bool {
		if len(normalized[i]) != len(normalized[j]) {
			return len(normalized[i]) < len(normalized[j])
		}
		return normalized[i] < normalized[j]
	})
	pruned := make([]string, 0, len(normalized))
	for _, p := range normalized {
		contained := false
		for _, existing := range pruned {
			if repositoryPathContains(existing, p) {
				contained = true
				break
			}
		}
		if !contained {
			pruned = append(pruned, p)
		}
	}
	sort.Strings(pruned)
	return pruned, nil
}

type prefixWalkStream struct {
	ch      chan storage.TreeEntry
	head    storage.TreeEntry
	hasHead bool
}

// walkMergedPrefixes streams entries across multiple sorted WalkTreeAtTree
// iterators in canonical path order, deduplicating equal adjacent paths in O(1)
// memory without a global seen map.
func walkMergedPrefixes(
	ctx context.Context,
	repo storage.RepositoryStore,
	rootTreeID string,
	prefixes []string,
	visit func(storage.TreeEntry) (bool, error),
) error {
	mergeCtx, cancel := context.WithCancel(ctx)
	var (
		wg        sync.WaitGroup
		errMu     sync.Mutex
		walkErr   error
		recordErr = func(err error) {
			if err == nil {
				return
			}
			errMu.Lock()
			if walkErr == nil {
				walkErr = err
				cancel()
			}
			errMu.Unlock()
		}
	)
	defer func() {
		cancel()
		wg.Wait()
	}()

	streams := make([]*prefixWalkStream, len(prefixes))
	for i, p := range prefixes {
		st := &prefixWalkStream{ch: make(chan storage.TreeEntry, checkoutMergeBufferEntries)}
		streams[i] = st
		prefix := p
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(st.ch)
			err := repo.WalkTreeAtTree(mergeCtx, rootTreeID, prefix, "", func(entry storage.TreeEntry) (bool, error) {
				select {
				case st.ch <- entry:
					return true, nil
				case <-mergeCtx.Done():
					return false, mergeCtx.Err()
				}
			})
			if err != nil {
				recordErr(err)
			}
		}()
	}

	for _, st := range streams {
		if entry, ok := <-st.ch; ok {
			st.head = entry
			st.hasHead = true
		}
	}

	var lastPath string
	hasLast := false
	for {
		if mergeCtx.Err() != nil {
			break
		}
		best := -1
		for i, st := range streams {
			if !st.hasHead {
				continue
			}
			if best == -1 || st.head.Path < streams[best].head.Path {
				best = i
			}
		}
		if best == -1 {
			break
		}
		entry := streams[best].head
		if next, ok := <-streams[best].ch; ok {
			streams[best].head = next
		} else {
			streams[best].hasHead = false
		}
		if hasLast && entry.Path == lastPath {
			continue
		}
		lastPath, hasLast = entry.Path, true
		cont, err := visit(entry)
		if err != nil {
			return err
		}
		if !cont {
			return nil
		}
	}

	wg.Wait()
	if walkErr != nil {
		return walkErr
	}
	return ctx.Err()
}

type checkoutInlineCollector struct {
	hashes []string
	chosen map[string]bool
	total  int64
	full   bool
}

func newCheckoutInlineCollector() checkoutInlineCollector {
	return checkoutInlineCollector{chosen: make(map[string]bool)}
}

func (c *checkoutInlineCollector) add(file storage.TreeEntry) {
	if c.full || file.ContentHash == "" || file.Size > checkoutInlineFileBytes || c.chosen[file.ContentHash] {
		return
	}
	if c.total+file.Size > checkoutInlineTotalBytes {
		c.full = true
		return
	}
	c.chosen[file.ContentHash] = true
	c.total += file.Size
	c.hashes = append(c.hashes, file.ContentHash)
}

// checkoutSinceRoot returns the root tree of CheckoutRequest.since_commit_id
// when a delta can be sent: the client names the slice definition its
// listing was made under and it is still the slice's. Anything else (no
// since commit, another definition, a commit the server does not know) gets
// the whole listing, which is always correct.
func (s *RepositoryService) checkoutSinceRoot(ctx context.Context, req *corev1.CheckoutRequest, slice *corev1.Slice) string {
	since := strings.TrimSpace(req.GetSinceCommitId())
	if since == "" || req.GetSinceDefinitionHash() == "" || req.GetSinceDefinitionHash() != slice.GetDefinitionHash() {
		return ""
	}
	root, err := s.Repository.RootTreeForCommit(ctx, since)
	if err != nil {
		return ""
	}
	return root
}

// checkoutDelta streams what changed under the slice's included paths from
// sinceRootTreeID to rootTreeID: the entries added or changed, then the
// paths removed (CheckoutRemoved), then, when asked, the content of the
// changed files. The tree diff reads only the directories that differ, so a
// client that already has a listing pays for the change, not the slice.
func (s *RepositoryService) checkoutDelta(ctx context.Context, req *corev1.CheckoutRequest, slice *corev1.Slice, sinceRootTreeID, rootTreeID string, stream corev1.RepositoryService_CheckoutServer) error {
	seen := map[string]bool{}
	gone := map[string]bool{}
	var files []storage.TreeEntry
	var batch []*corev1.TreeEntry
	var removed []string
	for _, included := range slice.GetDefinition().GetIncludedPaths() {
		p, err := repositoryReadPath(included)
		if err != nil {
			return status.Error(codes.InvalidArgument, err.Error())
		}
		changed, removedHere, err := s.Repository.DiffTreeAtTree(ctx, sinceRootTreeID, rootTreeID, p)
		if err != nil {
			return grpcError(err)
		}
		for _, entry := range changed {
			if seen[entry.Path] {
				continue
			}
			seen[entry.Path] = true
			batch = append(batch, treeEntryFromRepositoryEntry(entry))
			if entry.Kind == "file" {
				files = append(files, entry)
			}
			if len(batch) >= checkoutEntriesPerMessage {
				if err := stream.Send(&corev1.CheckoutResponse{Part: &corev1.CheckoutResponse_Entries{Entries: &corev1.CheckoutEntries{Entries: batch}}}); err != nil {
					return err
				}
				batch = nil
			}
		}
		for _, p := range removedHere {
			if !gone[p] {
				gone[p] = true
				removed = append(removed, p)
			}
		}
	}
	if len(batch) > 0 {
		if err := stream.Send(&corev1.CheckoutResponse{Part: &corev1.CheckoutResponse_Entries{Entries: &corev1.CheckoutEntries{Entries: batch}}}); err != nil {
			return err
		}
	}
	for len(removed) > 0 {
		n := min(len(removed), checkoutEntriesPerMessage)
		if err := stream.Send(&corev1.CheckoutResponse{Part: &corev1.CheckoutResponse_Removed{Removed: &corev1.CheckoutRemoved{Paths: removed[:n]}}}); err != nil {
			return err
		}
		removed = removed[n:]
	}
	if !req.GetIncludeContent() {
		return nil
	}
	return s.streamCheckoutContents(ctx, stream, files)
}

// checkoutTreeMaxPaths bounds the paths of one tree checkout.
const checkoutTreeMaxPaths = 1000

// checkoutTree streams the given paths of a tree (CheckoutRequest.root_tree_id),
// each authorized as ReadFile authorizes a path without a slice.
func (s *RepositoryService) checkoutTree(ctx context.Context, req *corev1.CheckoutRequest, rootTreeID string, stream corev1.RepositoryService_CheckoutServer) error {
	if len(req.GetPaths()) == 0 || len(req.GetPaths()) > checkoutTreeMaxPaths {
		return status.Errorf(codes.InvalidArgument, "a tree checkout takes 1 to %d paths", checkoutTreeMaxPaths)
	}
	subjectID := optionalSubject(ctx)
	var wanted []string
	for _, raw := range req.GetPaths() {
		p, err := repositoryReadPath(raw)
		if err != nil {
			return status.Error(codes.InvalidArgument, err.Error())
		}
		if accountSlugForRepositoryPath(p) == "" {
			return status.Errorf(codes.InvalidArgument, "%s is not in an account", p)
		}
		if err := s.ensureRepositoryPathRead(ctx, subjectID, p); err != nil {
			return err
		}
		wanted = append(wanted, p)
	}
	if err := s.ensureAuthorizedRootTree(ctx, subjectID, rootTreeID); err != nil {
		return err
	}
	if err := stream.Send(&corev1.CheckoutResponse{Part: &corev1.CheckoutResponse_Header{Header: &corev1.CheckoutHeader{}}}); err != nil {
		return err
	}
	seen := map[string]bool{}
	includeContent := req.GetIncludeContent()
	var inline checkoutInlineCollector
	if includeContent {
		inline = newCheckoutInlineCollector()
	}
	batch := make([]*corev1.TreeEntry, 0, checkoutEntriesPerMessage)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := stream.Send(&corev1.CheckoutResponse{Part: &corev1.CheckoutResponse_Entries{Entries: &corev1.CheckoutEntries{Entries: batch}}})
		batch = make([]*corev1.TreeEntry, 0, checkoutEntriesPerMessage)
		return err
	}
	add := func(entry storage.TreeEntry) error {
		if seen[entry.Path] {
			return nil
		}
		seen[entry.Path] = true
		batch = append(batch, treeEntryFromRepositoryEntry(entry))
		if includeContent && entry.Kind == "file" {
			inline.add(entry)
		}
		if len(batch) >= checkoutEntriesPerMessage {
			return flush()
		}
		return nil
	}
	for _, p := range wanted {
		entry, err := s.Repository.GetEntryAtTree(ctx, rootTreeID, p)
		if err != nil {
			return grpcError(err)
		}
		if entry.Kind != "directory" {
			if err := add(*entry); err != nil {
				return err
			}
			continue
		}
		if err := s.Repository.WalkTreeAtTree(ctx, rootTreeID, p, "", func(e storage.TreeEntry) (bool, error) {
			if err := add(e); err != nil {
				return false, err
			}
			return true, nil
		}); err != nil {
			return checkoutWalkError(err)
		}
	}
	if err := flush(); err != nil {
		return err
	}
	if !includeContent {
		return nil
	}
	return s.streamCheckoutContentHashes(ctx, stream, inline.hashes)
}

// streamCheckoutContents reads the files' objects concurrently and sends
// them in messages of about checkoutContentMessageBytes.
func (s *RepositoryService) streamCheckoutContents(ctx context.Context, stream corev1.RepositoryService_CheckoutServer, files []storage.TreeEntry) error {
	inline := newCheckoutInlineCollector()
	for _, file := range files {
		inline.add(file)
		if inline.full {
			break
		}
	}
	return s.streamCheckoutContentHashes(ctx, stream, inline.hashes)
}

func (s *RepositoryService) streamCheckoutContentHashes(ctx context.Context, stream corev1.RepositoryService_CheckoutServer, hashes []string) error {
	if len(hashes) == 0 {
		return nil
	}
	readCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan *corev1.CheckoutContent, checkoutObjectReads)
	readErr := make(chan error, 1)
	go func() {
		group, groupCtx := errgroup.WithContext(readCtx)
		group.SetLimit(checkoutObjectReads)
		for _, hash := range hashes {
			group.Go(func() error {
				rc, err := s.ObjectStore.Get(groupCtx, objectstore.BlobKey(hash), 0, 0)
				if err != nil {
					return grpcError(err)
				}
				defer rc.Close()
				data, err := io.ReadAll(rc)
				if err != nil {
					return grpcError(err)
				}
				select {
				case results <- &corev1.CheckoutContent{ContentHash: hash, Data: data}:
					return nil
				case <-groupCtx.Done():
					return groupCtx.Err()
				}
			})
		}
		readErr <- group.Wait()
		close(results)
	}()

	var batch []*corev1.CheckoutContent
	var batchBytes int
	send := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := stream.Send(&corev1.CheckoutResponse{Part: &corev1.CheckoutResponse_Contents{Contents: &corev1.CheckoutContents{Contents: batch}}})
		batch, batchBytes = nil, 0
		return err
	}
	for content := range results {
		batch = append(batch, content)
		batchBytes += len(content.Data)
		if batchBytes >= checkoutContentMessageBytes {
			if err := send(); err != nil {
				return err
			}
		}
	}
	if err := <-readErr; err != nil {
		return err
	}
	return send()
}

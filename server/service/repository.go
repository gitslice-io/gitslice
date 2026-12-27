package service

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"
	"sync/atomic"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/derived"
	"gitslice.io/gitslice/server/internal/gitimport"
	"gitslice.io/gitslice/server/internal/searchshard"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// RepositoryService implements gitslice.core.v1.RepositoryService for path
// resolution, file and directory reads, commit history, blame, and Git import.
type RepositoryService struct {
	Auth        storage.AuthStore
	Blobs       storage.BlobStore
	Changesets  storage.ChangesetStore
	Repository  storage.RepositoryStore
	Slices      storage.SliceStore
	ObjectStore ObjectStore
	// Blames stores blame snapshots (design/27_blame.md); optional.
	Blames storage.BlameStore
	// Derived serves versioned derived data (fsnodes, skeleton_manifests); optional.
	Derived *derived.Manager
	// SearchIndex serves stateless range-read trigram & symbol shards (design/42); optional.
	SearchIndex *searchshard.Service
	// CodeIntel serves compiler-precise SCIP symbol lookups for `sym:` queries in SearchCode; optional.
	CodeIntel      *CodeIntelService
	validator      diffValidator
	changesetsCore *changesetCore

	// importClones keeps clones between attempts of a deep import.
	importClonesOnce sync.Once
	importClones     *gitimport.CloneCache
	// importFlights serializes imports of one source into one place.
	importFlights gitimport.Flights
	// blameFlight deduplicates concurrent identical BlameFile walks (e.g. hover prefetch + click).
	blameFlight singleflight.Group
	// lastBulkImportUnixNano records recent bulk import batch activity so
	// background blame warming pauses until the import finishes.
	lastBulkImportUnixNano atomic.Int64

	gate              *activity.Gate
	onCommitPublished func(targetRef string)

	publishedTreesMu   sync.Mutex
	publishedRootTrees map[string]struct{}
}

func (s *RepositoryService) activityGate() *activity.Gate {
	if s != nil && s.gate != nil {
		return s.gate
	}
	return activity.Default
}

func (s *RepositoryService) importCloneCache() *gitimport.CloneCache {
	s.importClonesOnce.Do(func() {
		if s.importClones == nil {
			s.importClones = gitimport.NewCloneCache()
		}
	})
	return s.importClones
}

func (s *RepositoryService) ResolvePath(ctx context.Context, req *corev1.ResolvePathRequest) (*corev1.ResolvePathResponse, error) {
	subjectID := optionalSubject(ctx)
	p, err := repositoryReadPath(req.Path)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	var resolvedSlice *corev1.Slice
	if req.Slice != nil {
		slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.Slice, authz.ActionRead)
		if err != nil {
			return nil, err
		}
		if err := ensureRepositoryPathInSlice(slice, p); err != nil {
			return nil, err
		}
		resolvedSlice = slice
	} else {
		if err := s.ensureRepositoryPathRead(ctx, subjectID, p); err != nil {
			return nil, err
		}
	}
	if err := s.ensureAuthorizedRootTree(ctx, subjectID, req.GetRootTreeId()); err != nil {
		return nil, err
	}
	req = cloneResolvePathRequest(req)
	req.Path = p
	if strings.TrimSpace(req.CommitId) == "" && strings.TrimSpace(req.RootTreeId) == "" {
		commitID, err := s.resolveReadHeadCommitID(ctx, resolvedSlice, accountSlugForRepositoryPath(p))
		if err != nil {
			return nil, err
		}
		req.CommitId = commitID
	}
	return resolvePath(ctx, s.Repository, req)
}

func (s *RepositoryService) resolveReadHeadCommitID(ctx context.Context, slice *corev1.Slice, account string) (string, error) {
	var (
		targetRef string
		err       error
	)
	if slice != nil {
		targetRef, err = resolveSliceTargetRef(ctx, s.Auth, slice, "")
	} else {
		targetRef, err = resolveAccountTargetRef(ctx, s.Auth, account, "")
	}
	if err != nil {
		return "", err
	}
	head, err := s.Repository.GetRef(ctx, targetRef)
	if err != nil {
		return "", grpcError(err)
	}
	return strings.TrimSpace(head.GetCommitId()), nil
}

func resolvePath(ctx context.Context, repository storage.RepositoryStore, req *corev1.ResolvePathRequest) (*corev1.ResolvePathResponse, error) {
	p, err := repositoryReadPath(req.Path)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if p == "/" {
		entries, err := repositoryListDirectoryAtSource(ctx, repository, req.CommitId, req.RootTreeId, p)
		if err != nil {
			return nil, grpcError(err)
		}
		if len(entries) == 0 {
			return nil, status.Error(codes.NotFound, "path not found")
		}
		return &corev1.ResolvePathResponse{Entry: &corev1.TreeEntry{
			Path:   p,
			Name:   path.Base(p),
			Kind:   corev1.EntryKind_ENTRY_KIND_DIRECTORY,
			TreeId: directoryTreeIDFromEntries(entries),
		}}, nil
	}
	entry, err := repositoryGetEntryAtSource(ctx, repository, req.CommitId, req.RootTreeId, p)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, status.Error(codes.NotFound, "path not found")
	}
	if err != nil {
		return nil, grpcError(err)
	}
	return &corev1.ResolvePathResponse{Entry: treeEntryFromRepositoryEntry(*entry)}, nil
}

// repositoryReadPath normalizes paths used by repository browsing APIs.
//
// This intentionally accepts "/" and account-level ancestors such as "/acme".
// Repository directory reads can browse through ancestors that are not valid
// file mutation targets. Do not replace this with paths.Canonical: that helper
// enforces account/slice depth and is appropriate for committed file paths,
// workspace edits, and slice included paths, not for directory navigation.
func repositoryReadPath(p string) (string, error) {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if p == "" {
		return "/", nil
	}
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("path must be absolute: %s", p)
	}
	cleaned := path.Clean(p)
	if cleaned == "." {
		return "/", nil
	}
	return cleaned, nil
}

func repositoryGetEntryAtSource(ctx context.Context, repository storage.RepositoryStore, commitID, rootTreeID, p string) (*storage.TreeEntry, error) {
	rootTreeID = strings.TrimSpace(rootTreeID)
	if rootTreeID != "" {
		return repository.GetEntryAtTree(ctx, rootTreeID, p)
	}
	return repository.GetEntry(ctx, commitID, p)
}

func repositoryListDirectoryAtSource(ctx context.Context, repository storage.RepositoryStore, commitID, rootTreeID, p string) ([]storage.TreeEntry, error) {
	rootTreeID = strings.TrimSpace(rootTreeID)
	if rootTreeID != "" {
		return repository.ListDirectoryAtTree(ctx, rootTreeID, p)
	}
	return repository.ListDirectory(ctx, commitID, p)
}

func repositoryGetFileAtSource(ctx context.Context, repository storage.RepositoryStore, commitID, rootTreeID, p string) (*storage.FileEntry, error) {
	rootTreeID = strings.TrimSpace(rootTreeID)
	if rootTreeID != "" {
		return repository.GetFileAtTree(ctx, rootTreeID, p)
	}
	return repository.GetFile(ctx, commitID, p)
}

func cloneResolvePathRequest(req *corev1.ResolvePathRequest) *corev1.ResolvePathRequest {
	if req == nil {
		return &corev1.ResolvePathRequest{}
	}
	return proto.Clone(req).(*corev1.ResolvePathRequest)
}

func (s *RepositoryService) authorizeAccountRefRead(ctx context.Context, subjectID, account string) error {
	authErr := authorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionRead)
	if authErr == nil {
		return nil
	}
	if s.Slices == nil {
		return authErr
	}
	authorizer := authz.New(s.Auth)
	if p, ok := authctx.PrincipalFrom(ctx); ok && p.KeyID != "" && p.SubjectID == subjectID && p.HasSliceScope {
		for _, sliceID := range p.SliceIDs {
			slice, err := s.Slices.Get(ctx, sliceID)
			if err != nil || slice == nil || slice.GetRef() == nil {
				continue
			}
			if strings.EqualFold(slice.GetRef().GetAccount(), account) && authorizer.AuthorizeAllowArchived(ctx, subjectID, slice, authz.ActionRead) == nil {
				return nil
			}
		}
		return authErr
	}
	visibilityMode := "public"
	if strings.TrimSpace(subjectID) != "" {
		visibilityMode = "visible"
	}
	slices, _, err := s.Slices.ListSorted(ctx, account, visibilityMode, subjectID, "", 1, true, storage.SliceSortName)
	if err != nil {
		return authErr
	}
	for _, slice := range slices {
		if authorizer.AuthorizeAllowArchived(ctx, subjectID, slice, authz.ActionRead) == nil {
			return nil
		}
	}
	return authErr
}

func (s *RepositoryService) GetRef(ctx context.Context, req *corev1.GetRefRequest) (*corev1.Ref, error) {
	subjectID := optionalSubject(ctx)
	refName := strings.TrimSpace(req.GetRefName())
	switch {
	case req.GetSlice() != nil && (strings.TrimSpace(req.GetSlice().GetAccount()) != "" || strings.TrimSpace(req.GetSlice().GetSlice()) != ""):
		slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionRead)
		if err != nil {
			return nil, err
		}
		resolved, err := resolveSliceTargetRef(ctx, s.Auth, slice, refName)
		if err != nil {
			return nil, err
		}
		refName = resolved
	case strings.TrimSpace(req.GetAccount()) != "":
		account := strings.TrimSpace(req.GetAccount())
		resolved, err := resolveAccountTargetRef(ctx, s.Auth, account, refName)
		if err != nil {
			return nil, err
		}
		if resolved != storage.DefaultTargetRef {
			if acct, ok := storage.ParseAccountMainRef(resolved); ok {
				if err := s.authorizeAccountRefRead(ctx, subjectID, acct); err != nil {
					return nil, err
				}
			}
		}
		refName = resolved
	default:
		if refName == "" {
			refName = storage.DefaultTargetRef
		}
		if refName != storage.DefaultTargetRef {
			account, ok := storage.ParseAccountMainRef(refName)
			if !ok {
				return nil, status.Errorf(codes.InvalidArgument, "target ref %q is not supported", refName)
			}
			if err := s.authorizeAccountRefRead(ctx, subjectID, account); err != nil {
				return nil, err
			}
		}
	}
	ref, err := s.Repository.GetRef(ctx, refName)
	if err != nil {
		return nil, grpcError(err)
	}
	return ref, nil
}

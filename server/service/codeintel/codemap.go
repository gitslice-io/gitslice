package codeintel

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	internalcodeintel "gitslice.io/gitslice/codeintel"
	"gitslice.io/gitslice/contracts/codesearch"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	defaultCodeMapMaxFiles       = 60
	maxCodeMapMaxFiles           = 200
	defaultCodeMapMaxSymsPerFile = 30
	maxCodeMapMaxSymsPerFile     = 100
	maxCodeMapVisitedEntries     = 2000
	maxCodeMapSourceBytes        = 8 << 20 // 8 MiB total source bytes per GetCodeMap request
	maxCodeMapConcurrency        = 8
)

var errStopCodeMapWalk = errors.New("codeintel: stop codemap walk")

// GetCodeMap returns a bounded, directory-scoped file and declaration signature
// outline across supported languages, enriched with exact-commit same-slice SCIP
// symbol identities when available without triggering full-index rebuilds.
func (s *Service) GetCodeMap(ctx context.Context, req *corev1.GetCodeMapRequest) (*corev1.GetCodeMapResponse, error) {
	if s == nil || s.Repository == nil || s.ObjectStore == nil {
		return nil, status.Error(codes.Unavailable, "code map service is not enabled on this server")
	}
	if req == nil || req.GetSlice() == nil {
		return nil, status.Error(codes.InvalidArgument, "slice is required")
	}
	subjectID := svckit.OptionalSubject(ctx)
	slice, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionRead)
	if err != nil {
		return nil, err
	}

	explicitCommit := strings.TrimSpace(req.GetCommitId())
	effCommit := explicitCommit
	if effCommit == "" {
		targetRef, rerr := svckit.ResolveSliceTargetRef(ctx, s.Auth, slice, "")
		if rerr != nil {
			return nil, rerr
		}
		if ref, gerr := s.Repository.GetRef(ctx, targetRef); gerr == nil && ref != nil {
			effCommit = strings.TrimSpace(ref.GetCommitId())
		}
	}
	if effCommit == "" {
		return nil, status.Error(codes.NotFound, "commit not found")
	}
	rootTreeID := s.rootTreeForCommit(ctx, effCommit)
	if rootTreeID == "" {
		return nil, status.Error(codes.NotFound, "commit tree not found")
	}

	// Derive explicit authorized traversal roots BEFORE touching the repository tree.
	roots, err := resolveAuthorizedMapRoots(slice, req.GetPathPrefix())
	if err != nil {
		return nil, err
	}

	maxFiles := int(req.GetMaxFiles())
	if maxFiles <= 0 {
		maxFiles = defaultCodeMapMaxFiles
	}
	if maxFiles > maxCodeMapMaxFiles {
		maxFiles = maxCodeMapMaxFiles
	}
	maxSymsPerFile := int(req.GetMaxSymbolsPerFile())
	if maxSymsPerFile <= 0 {
		maxSymsPerFile = defaultCodeMapMaxSymsPerFile
	}
	if maxSymsPerFile > maxCodeMapMaxSymsPerFile {
		maxSymsPerFile = maxCodeMapMaxSymsPerFile
	}

	// Bounded tree walk with early termination.
	type candidateFile struct {
		path        string
		contentHash string
		size        int64
	}
	var (
		selected    []candidateFile
		seenPaths   = make(map[string]struct{})
		visited     = 0
		truncated   = false
		limitations []string
	)
	for _, root := range roots {
		if len(selected) >= maxFiles || visited >= maxCodeMapVisitedEntries {
			truncated = true
			break
		}
		// Check if root itself is a single file.
		if entry, gerr := s.Repository.GetFileAtTree(ctx, rootTreeID, root); gerr == nil && entry != nil && entry.ContentHash != "" {
			if svckit.EnsureRepositoryPathInSlice(slice, root) == nil {
				if _, dup := seenPaths[root]; !dup && codesearch.SupportsSymbols(root) {
					seenPaths[root] = struct{}{}
					selected = append(selected, candidateFile{path: root, contentHash: entry.ContentHash, size: entry.Size})
				}
			}
			continue
		}

		walkErr := s.Repository.WalkTreeAtTree(ctx, rootTreeID, root, "", func(te storage.TreeEntry) (bool, error) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			visited++
			if visited > maxCodeMapVisitedEntries {
				truncated = true
				return false, errStopCodeMapWalk
			}
			if te.Kind != "file" || te.ContentHash == "" {
				return true, nil
			}
			if svckit.EnsureRepositoryPathInSlice(slice, te.Path) != nil {
				return true, nil
			}
			rel := strings.TrimPrefix(te.Path, strings.TrimRight(root, "/")+"/")
			if codesearch.IsDefaultIgnoredPath(rel) || codesearch.IsLikelyBinaryPath(te.Path) {
				return true, nil
			}
			if !codesearch.SupportsSymbols(te.Path) {
				return true, nil
			}
			if _, dup := seenPaths[te.Path]; dup {
				return true, nil
			}
			if len(selected) >= maxFiles {
				truncated = true
				return false, errStopCodeMapWalk
			}
			seenPaths[te.Path] = struct{}{}
			selected = append(selected, candidateFile{
				path:        te.Path,
				contentHash: te.ContentHash,
				size:        te.Size,
			})
			return true, nil
		})
		if walkErr != nil && !errors.Is(walkErr, errStopCodeMapWalk) {
			if errors.Is(walkErr, context.Canceled) || errors.Is(walkErr, context.DeadlineExceeded) {
				return nil, svckit.GRPCError(walkErr)
			}
			// A missing subdirectory prefix is simply empty.
		}
	}

	sort.Slice(selected, func(i, j int) bool {
		return selected[i].path < selected[j].path
	})

	// Optional same-slice exact-commit SCIP indexes for unambiguous symbol ID enrichment
	// (never triggers full-index catalog reconstruction!).
	var exactIndexes []*storage.CodeIntelIndexRecord
	if s.CodeIntel != nil {
		for _, rec := range s.listRecentIndexes(ctx, slice.GetId()) {
			if rec != nil && rec.Index != nil && strings.TrimSpace(rec.Index.GetCommitId()) == effCommit && strings.TrimSpace(rec.RootObjectKey) != "" {
				exactIndexes = append(exactIndexes, rec)
			}
		}
	}

	// Enforce total source-byte budget deterministically before concurrent reads.
	var totalBytes int64
	budgeted := make([]candidateFile, 0, len(selected))
	for _, cf := range selected {
		if cf.size > maxFileBytes {
			continue
		}
		if totalBytes+cf.size > maxCodeMapSourceBytes {
			truncated = true
			limitations = append(limitations, "source byte budget reached; remaining files omitted")
			break
		}
		totalBytes += cf.size
		budgeted = append(budgeted, cf)
	}

	outFiles := make([]*corev1.CodeMapFile, len(budgeted))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(maxCodeMapConcurrency)
	for i, cf := range budgeted {
		i, cf := i, cf
		g.Go(func() error {
			data, ok := s.readBlobByHashStrict(gctx, cf.contentHash, cf.size)
			if !ok || internalcodeintel.IsBinaryContent(data) {
				return nil
			}
			decls, lang, parsedOK := internalcodeintel.ExtractFileDeclarations(cf.path, data)
			if !parsedOK {
				return nil
			}

			// Optional exact-commit same-slice SCIP shard enrichment.
			var shard *internalcodeintel.FileShard
			for _, rec := range exactIndexes {
				if has, herr := s.shards().HasFile(gctx, rec.RootObjectKey, cf.path); herr == nil && has {
					if sh, serr := s.shards().GetFileShard(gctx, rec.RootObjectKey, cf.path); serr == nil && sh != nil {
						shard = sh
						break
					}
				}
			}

			filePrec := precisionHeuristic
			matchedAnySCIP := false
			syms := make([]*corev1.CodeMapSymbol, 0, len(decls))
			for _, d := range decls {
				if req.GetPublicOnly() && d.Visibility != internalcodeintel.VisibilityPublic {
					continue
				}
				scipSym := ""
				if shard != nil {
					if matched, ok := internalcodeintel.MatchDeclarationToSCIP(shard, d.NameRange, d.Name); ok {
						scipSym = matched
						matchedAnySCIP = true
					}
				}
				sig := d.DisplaySignature
				if req.GetSkipSignatures() {
					sig = ""
				}
				doc := ""
				if req.GetIncludeDocs() {
					doc = d.DocSummary
				}
				syms = append(syms, &corev1.CodeMapSymbol{
					Name:       d.Name,
					Kind:       d.Kind,
					Line:       d.NameRange.StartLine,
					Receiver:   d.Receiver,
					Visibility: d.Visibility,
					Signature:  sig,
					DocSummary: doc,
					ScipSymbol: scipSym,
				})
			}
			if matchedAnySCIP {
				filePrec = precisionPrecise
			}
			totalSyms := int32(len(syms))
			symsTrunc := false
			if len(syms) > maxSymsPerFile {
				syms = syms[:maxSymsPerFile]
				symsTrunc = true
			}
			outFiles[i] = &corev1.CodeMapFile{
				Path:             cf.path,
				Language:         lang,
				Precision:        filePrec,
				TotalSymbols:     totalSyms,
				SymbolsTruncated: symsTrunc,
				Symbols:          syms,
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, svckit.GRPCError(err)
	}

	files := make([]*corev1.CodeMapFile, 0, len(outFiles))
	var preciseCount, heurCount int
	for _, f := range outFiles {
		if f == nil {
			continue
		}
		files = append(files, f)
		if f.GetPrecision() == precisionPrecise {
			preciseCount++
		} else {
			heurCount++
		}
	}

	overallPrec := ""
	switch {
	case preciseCount > 0 && heurCount == 0:
		overallPrec = precisionPrecise
	case preciseCount > 0 && heurCount > 0:
		overallPrec = "mixed"
	case heurCount > 0:
		overallPrec = precisionHeuristic
	}
	if visited >= maxCodeMapVisitedEntries {
		limitations = append(limitations, fmt.Sprintf("tree walk stopped after visiting %d entries", maxCodeMapVisitedEntries))
	}

	return &corev1.GetCodeMapResponse{
		CommitId:      effCommit,
		PathPrefix:    strings.TrimSpace(req.GetPathPrefix()),
		Precision:     overallPrec,
		FilesReturned: int32(len(files)),
		Truncated:     truncated,
		Limitations:   limitations,
		Files:         files,
	}, nil
}

// resolveAuthorizedMapRoots validates path_prefix against the authorized slice's
// included/excluded roots BEFORE any tree traversal. Never returns an empty root
// that could walk global repository root.
func resolveAuthorizedMapRoots(slice *corev1.Slice, rawPrefix string) ([]string, error) {
	included := slice.GetDefinition().GetIncludedPaths()
	if len(included) == 0 {
		return nil, status.Error(codes.FailedPrecondition, "slice has no included paths")
	}
	trimmed := strings.TrimSpace(rawPrefix)
	if trimmed == "" {
		roots := make([]string, 0, len(included))
		for _, inc := range included {
			clean, err := paths.Canonical(inc)
			if err != nil {
				continue
			}
			roots = append(roots, clean)
		}
		return dedupContainedRoots(roots), nil
	}
	if strings.Contains(trimmed, "..") {
		return nil, status.Error(codes.InvalidArgument, "path_prefix must not contain '..'")
	}
	if strings.HasPrefix(trimmed, "/") {
		clean, err := paths.Canonical(trimmed)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		if svckit.EnsureRepositoryPathInSlice(slice, clean) != nil {
			return nil, status.Error(codes.PermissionDenied, "path_prefix is outside authorized slice")
		}
		return []string{clean}, nil
	}
	// Slice-relative prefix: expand against included roots and keep authorized ones.
	var roots []string
	for _, inc := range included {
		joined := path.Clean(strings.TrimRight(inc, "/") + "/" + strings.TrimLeft(trimmed, "/"))
		if !strings.HasPrefix(joined, "/") {
			joined = "/" + joined
		}
		if svckit.EnsureRepositoryPathInSlice(slice, joined) == nil {
			roots = append(roots, joined)
		}
	}
	if len(roots) == 0 {
		return nil, status.Error(codes.PermissionDenied, "path_prefix is outside authorized slice")
	}
	return dedupContainedRoots(roots), nil
}

func dedupContainedRoots(roots []string) []string {
	sort.Strings(roots)
	out := make([]string, 0, len(roots))
	for _, r := range roots {
		contained := false
		for _, prev := range out {
			if r == prev || strings.HasPrefix(r, strings.TrimRight(prev, "/")+"/") {
				contained = true
				break
			}
		}
		if !contained {
			out = append(out, r)
		}
	}
	return out
}

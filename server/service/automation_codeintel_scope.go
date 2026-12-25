package service

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type resolvedRunCodeIntelScope struct {
	runFolder  string
	slice      *corev1.Slice
	pathPrefix string
	allowPath  func(canonicalPath string) bool
}

func (s *AutomationRunService) resolveRunCodeIntelScope(
	ctx context.Context,
	call *runCall,
	opts runCodeIntelOptions,
) (*resolvedRunCodeIntelScope, error) {
	if s.CodeIntel == nil {
		return nil, status.Error(codes.Unavailable, "code intelligence storage is not enabled on this server")
	}
	if s.Slices == nil {
		return nil, status.Error(codes.Unavailable, "slice store is not configured")
	}
	run := call.run
	runFolder, err := paths.CanonicalPrefix(run.Folder)
	if err != nil || runFolder == "" || runFolder == "/" {
		return nil, status.Errorf(codes.FailedPrecondition, "automation run %s has invalid folder %q", run.ID, run.Folder)
	}

	var ev runCodeIntelEventPayload
	if len(run.Payload) > 0 {
		_ = json.Unmarshal(run.Payload, &ev)
	}

	// 1. Reject unlanded --from-changeset definitions unless triggered by an account admin.
	if (ev.Definition != nil && strings.TrimSpace(ev.Definition.ChangesetID) != "") || strings.TrimSpace(call.spec.DefinitionTree) != "" {
		if err := s.requireRunAdmin(ctx, run); err != nil {
			return nil, status.Error(codes.PermissionDenied, "code intelligence upload from an unlanded changeset definition requires an account admin")
		}
	}

	// 2. Resolve and strictly scope the target slice to (run.Account, runFolder).
	requestedSlice := strings.TrimSpace(opts.Slice)
	if requestedSlice == "" && call.spec.Inputs != nil {
		requestedSlice = strings.TrimSpace(call.spec.Inputs["slice"])
	}
	slice, err := s.resolveRunCodeIntelSlice(ctx, run, runFolder, requestedSlice, &ev)
	if err != nil {
		return nil, err
	}

	// 3. Reject untrusted external-draft runs that have not been CI-approved.
	if err := s.verifyRunCodeIntelTrust(ctx, run, slice); err != nil {
		return nil, err
	}

	// 4. Resolve path_prefix cleanly (explicit override > input > derived workdir/folder subpath).
	pathPrefix, err := resolveRunCodeIntelPathPrefix(runFolder, slice, opts.PathPrefix, call.spec.Inputs)
	if err != nil {
		return nil, err
	}

	// 5. Enforce per-document containment inside BOTH the target slice AND runFolder
	// so a subfolder automation can never read or poison sibling directories in a broader slice.
	allowPath := func(canonicalPath string) bool {
		return ensureRepositoryPathInSlice(slice, canonicalPath) == nil && pathWithinFolder(canonicalPath, runFolder)
	}

	return &resolvedRunCodeIntelScope{
		runFolder:  runFolder,
		slice:      slice,
		pathPrefix: pathPrefix,
		allowPath:  allowPath,
	}, nil
}

func (s *AutomationRunService) requireRunAdmin(ctx context.Context, run *storage.AutomationRun) error {
	if s.Auth == nil {
		return status.Error(codes.PermissionDenied, "auth store unavailable")
	}
	actor := strings.TrimSpace(run.TriggeredBy)
	if actor == "" {
		return status.Error(codes.PermissionDenied, "run has no triggering actor")
	}
	// Resolve username to subject ID when TriggeredBy stores a username.
	subjectID := actor
	if !strings.HasPrefix(subjectID, "user_") && !strings.HasPrefix(subjectID, "agent_") && !strings.HasPrefix(subjectID, "owner_") {
		if resolved, err := s.Auth.SubjectIDForUsername(ctx, actor); err == nil && strings.TrimSpace(resolved) != "" {
			subjectID = strings.TrimSpace(resolved)
		}
	}
	ok, err := canAuthorizeAccount(ctx, s.Auth, subjectID, run.Account, authz.ActionAdmin)
	if err != nil || !ok {
		return status.Error(codes.PermissionDenied, "account admin required")
	}
	return nil
}

func (s *AutomationRunService) verifyRunCodeIntelTrust(ctx context.Context, run *storage.AutomationRun, slice *corev1.Slice) error {
	if strings.TrimSpace(run.ChangesetID) == "" {
		return nil
	}
	if s.Changesets == nil {
		return status.Error(codes.PermissionDenied, "cannot verify draft changeset trust")
	}
	cs, err := s.Changesets.Get(ctx, run.ChangesetID)
	if err != nil {
		return status.Error(codes.PermissionDenied, "cannot verify draft changeset for code intelligence upload")
	}
	if cs.GetStatus() == "submitted" {
		return nil
	}
	if s.Auth == nil {
		return status.Error(codes.PermissionDenied, "untrusted draft changeset run is not authorized to upload code intelligence")
	}
	psAuthor := cs.GetAuthor()
	if run.PatchsetID != "" {
		for _, ps := range cs.GetPatchsets() {
			if ps.GetId() == run.PatchsetID && strings.TrimSpace(ps.GetAuthor()) != "" {
				psAuthor = ps.GetAuthor()
				break
			}
		}
	}
	allowed, aerr := authz.New(s.Auth).AllowsPublicSliceAutoCompute(ctx, psAuthor, cs.GetAuthor(), slice)
	if (aerr != nil || !allowed) && s.Checks != nil && run.PatchsetID != "" {
		if _, cerr := s.Checks.GetPatchsetCIAllowance(ctx, run.ChangesetID, run.PatchsetID); cerr == nil {
			allowed, aerr = true, nil
		}
	}
	if aerr != nil || !allowed {
		return status.Error(codes.PermissionDenied, "untrusted draft changeset run is not authorized to upload code intelligence")
	}
	return nil
}

func parseRunSliceRef(raw, defaultAccount string) (*corev1.SliceRef, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var acct, name string
	if i := strings.IndexAny(trimmed, ":/"); i >= 0 {
		acct = strings.TrimSpace(trimmed[:i])
		name = strings.TrimSpace(trimmed[i+1:])
	} else {
		acct = strings.TrimSpace(defaultAccount)
		name = trimmed
	}
	if acct == "" || name == "" || strings.ContainsAny(name, ":/\\") {
		return nil, status.Errorf(codes.InvalidArgument, "invalid slice reference %q (expected account/slice or account:slice)", raw)
	}
	return &corev1.SliceRef{Account: acct, Slice: name}, nil
}

func (s *AutomationRunService) resolveRunCodeIntelSlice(
	ctx context.Context,
	run *storage.AutomationRun,
	runFolder string,
	requestedSlice string,
	ev *runCodeIntelEventPayload,
) (*corev1.Slice, error) {
	if requestedSlice != "" {
		ref, err := parseRunSliceRef(requestedSlice, run.Account)
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(ref.GetAccount(), run.Account) {
			return nil, status.Errorf(codes.PermissionDenied, "automation in account %s cannot upload code intelligence to slice %s/%s", run.Account, ref.GetAccount(), ref.GetSlice())
		}
		slice, err := s.Slices.Resolve(ctx, ref)
		if err != nil {
			return nil, grpcError(err)
		}
		if !sliceOverlapsRunFolder(slice, runFolder) {
			return nil, status.Errorf(codes.PermissionDenied, "slice %s/%s does not overlap automation folder %s", slice.GetRef().GetAccount(), slice.GetRef().GetSlice(), model.FormatDepotPath(runFolder))
		}
		return slice, nil
	}

	// Next, check event.slice when present and strictly scoped to (run.Account, runFolder).
	if ev != nil && ev.Slice != nil {
		evRef := &corev1.SliceRef{
			Account: strings.TrimSpace(ev.Slice.Account),
			Slice:   strings.TrimSpace(ev.Slice.Name),
		}
		if (evRef.Account == "" || evRef.Slice == "") && strings.TrimSpace(ev.Slice.FullName) != "" {
			if parsed, perr := parseRunSliceRef(ev.Slice.FullName, run.Account); perr == nil && parsed != nil {
				evRef = parsed
			}
		}
		if evRef.Account != "" && evRef.Slice != "" && strings.EqualFold(evRef.Account, run.Account) {
			if slice, err := s.Slices.Resolve(ctx, evRef); err == nil && slice != nil && sliceOverlapsRunFolder(slice, runFolder) {
				return slice, nil
			}
		}
	}

	// Otherwise, automatically select the most-specific covering slice in run.Account for runFolder.
	covering, err := s.Slices.CoveringIDsByPath(ctx, []string{runFolder})
	if err != nil {
		return nil, grpcError(err)
	}
	var candidates []*corev1.Slice
	for _, sliceID := range covering[runFolder] {
		slice, err := s.Slices.Get(ctx, sliceID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			return nil, grpcError(err)
		}
		if slice == nil || !strings.EqualFold(slice.GetRef().GetAccount(), run.Account) {
			continue
		}
		if !sliceOverlapsRunFolder(slice, runFolder) {
			continue
		}
		candidates = append(candidates, slice)
	}
	if len(candidates) == 0 {
		return nil, status.Errorf(codes.NotFound, "no slice in account %s covers automation folder %s", run.Account, runFolder)
	}
	sort.Slice(candidates, func(i, j int) bool {
		si, sj := sliceFolderSpecificity(candidates[i], runFolder), sliceFolderSpecificity(candidates[j], runFolder)
		if si != sj {
			return si > sj
		}
		// Prefer non-home named slice when tied, then lexicographic slice name.
		iHome := strings.EqualFold(candidates[i].GetRef().GetSlice(), "home")
		jHome := strings.EqualFold(candidates[j].GetRef().GetSlice(), "home")
		if iHome != jHome {
			return !iHome
		}
		return candidates[i].GetRef().GetSlice() < candidates[j].GetRef().GetSlice()
	})
	return candidates[0], nil
}

func sliceFolderSpecificity(slice *corev1.Slice, runFolder string) int {
	if slice == nil || slice.GetDefinition() == nil {
		return 0
	}
	best := 0
	inc := slice.GetDefinition().GetIncludedPaths()
	for _, raw := range inc {
		clean, err := paths.CanonicalPrefix(raw)
		if err != nil {
			continue
		}
		if clean == runFolder {
			score := len(clean) + 10_000
			if len(inc) == 1 {
				score += 10_000
			}
			if score > best {
				best = score
			}
		} else if pathWithinFolder(runFolder, clean) {
			if len(clean) > best {
				best = len(clean)
			}
		}
	}
	return best
}

func sliceOverlapsRunFolder(slice *corev1.Slice, runFolder string) bool {
	if slice == nil || runFolder == "" {
		return false
	}
	if ensureRepositoryPathInSlice(slice, runFolder) == nil {
		return true
	}
	if slice.GetDefinition() == nil {
		return false
	}
	for _, raw := range slice.GetDefinition().GetIncludedPaths() {
		clean, err := paths.CanonicalPrefix(raw)
		if err != nil {
			continue
		}
		if pathWithinFolder(clean, runFolder) {
			return true
		}
	}
	return false
}

func pathWithinFolder(candidate, folder string) bool {
	c := path.Clean("/" + strings.TrimPrefix(strings.TrimSpace(candidate), "/"))
	f := path.Clean("/" + strings.TrimPrefix(strings.TrimSpace(folder), "/"))
	if f == "/" {
		return true
	}
	return c == f || strings.HasPrefix(c, f+"/")
}

func resolveRunCodeIntelPathPrefix(runFolder string, slice *corev1.Slice, explicit string, inputs map[string]string) (string, error) {
	prefix := strings.TrimSpace(explicit)
	if prefix == "" && inputs != nil {
		prefix = strings.TrimSpace(inputs["path_prefix"])
	}
	if prefix != "" {
		cleaned := strings.ReplaceAll(prefix, "\\", "/")
		for _, seg := range strings.Split(cleaned, "/") {
			if seg == ".." {
				return "", status.Errorf(codes.InvalidArgument, "path_prefix %q must not contain ..", prefix)
			}
		}
		if strings.HasPrefix(cleaned, "/") {
			canon, err := paths.CanonicalPrefix(cleaned)
			if err != nil {
				return "", status.Errorf(codes.InvalidArgument, "invalid path_prefix %q: %v", prefix, err)
			}
			if !pathWithinFolder(canon, runFolder) {
				return "", status.Errorf(codes.PermissionDenied, "path_prefix %q escapes automation folder %s", prefix, runFolder)
			}
			return canon, nil
		}
		// If the caller supplied a slice-relative path_prefix (e.g. path_prefix: "crates"
		// from runFolder "/org/repo/crates" targeting slice "/org/repo"), recognize it
		// directly when it stays strictly within runFolder so we don't double it into
		// "/org/repo/crates/crates".
		if slice != nil && slice.GetDefinition() != nil {
			for _, raw := range slice.GetDefinition().GetIncludedPaths() {
				incRoot, err := paths.CanonicalPrefix(raw)
				if err != nil {
					continue
				}
				candidate := path.Clean(path.Join(incRoot, cleaned))
				if pathWithinFolder(candidate, runFolder) {
					return candidate, nil
				}
			}
		}
		// Otherwise resolve relative path_prefix against runFolder so sub-folder
		// automations targeting a broader parent slice map cleanly into canonical
		// repository paths without escaping runFolder.
		joined := path.Clean(path.Join(runFolder, cleaned))
		if !pathWithinFolder(joined, runFolder) {
			return "", status.Errorf(codes.PermissionDenied, "path_prefix %q escapes automation folder %s", prefix, runFolder)
		}
		return joined, nil
	}

	// Derive effective base directory when workdir is a subdirectory or runFolder
	// sits deeper than the target slice's included root.
	effectiveBase := runFolder
	if inputs != nil {
		wd := strings.TrimSpace(inputs["workdir"])
		if wd != "" && wd != "." {
			cleaned := strings.ReplaceAll(wd, "\\", "/")
			if strings.HasPrefix(cleaned, "/") {
				return "", status.Errorf(codes.InvalidArgument, "workdir %q must be relative", wd)
			}
			for _, seg := range strings.Split(cleaned, "/") {
				if seg == ".." {
					return "", status.Errorf(codes.InvalidArgument, "workdir %q must not contain ..", wd)
				}
			}
			joined := path.Clean(path.Join(runFolder, cleaned))
			if !pathWithinFolder(joined, runFolder) {
				return "", status.Errorf(codes.PermissionDenied, "workdir %q escapes automation folder %s", wd, runFolder)
			}
			effectiveBase = joined
		}
	}

	// If effectiveBase exactly matches one of the slice's included roots, return ""
	// so NormalizeDocumentPath accepts both slice-relative and root-relative SCIP paths.
	if slice != nil && slice.GetDefinition() != nil {
		for _, raw := range slice.GetDefinition().GetIncludedPaths() {
			if clean, err := paths.CanonicalPrefix(raw); err == nil && clean == effectiveBase {
				return "", nil
			}
		}
	}
	return effectiveBase, nil
}

package service

import (
	"context"
	"errors"
	"strings"

	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s *AutomationService) resolveAccountSliceByHandleOrID(ctx context.Context, account, raw string) (*corev1.Slice, error) {
	if s.Slices == nil {
		return nil, status.Error(codes.Unavailable, "slice store is not configured")
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, status.Error(codes.InvalidArgument, "target_slice is required")
	}
	pctx := storage.WithPrimaryRead(ctx)
	var (
		sl  *corev1.Slice
		err error
	)
	if acct, slug, ok := model.SplitSliceHandle(raw); ok {
		if !strings.EqualFold(acct, account) {
			return nil, status.Errorf(codes.InvalidArgument, "target_slice %q belongs to account %q, not %q", raw, acct, account)
		}
		sl, err = s.Slices.Resolve(pctx, &corev1.SliceRef{Account: acct, Slice: slug})
	} else {
		sl, err = s.Slices.Get(pctx, raw)
		if errors.Is(err, storage.ErrNotFound) {
			sl, err = s.Slices.Resolve(pctx, &corev1.SliceRef{Account: account, Slice: raw})
		}
	}
	if err != nil {
		return nil, grpcError(err)
	}
	if sl == nil || sl.GetRef() == nil {
		return nil, status.Errorf(codes.NotFound, "target slice %q not found", raw)
	}
	if !strings.EqualFold(strings.TrimSpace(sl.GetRef().GetAccount()), account) {
		return nil, status.Errorf(codes.InvalidArgument, "target_slice %q belongs to account %q, not %q", raw, sl.GetRef().GetAccount(), account)
	}
	return sl, nil
}

func (s *AutomationService) ApproveAutomationSliceBinding(ctx context.Context, req *corev1.ApproveAutomationSliceBindingRequest) (*corev1.AutomationSliceBindingGrant, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	account := strings.TrimSpace(req.GetAccount())
	automationID := strings.TrimSpace(req.GetAutomationId())
	if account == "" || automationID == "" {
		return nil, status.Error(codes.InvalidArgument, "account and automation_id are required")
	}
	if err := authorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionAdmin); err != nil {
		return nil, status.Errorf(codes.PermissionDenied, "approving cross-folder slice bindings requires account admin access on %s", account)
	}

	targetSliceArg := strings.TrimSpace(req.GetTargetSlice())
	definingFolder := automations.FolderOf(account, automationID)

	// Best-effort / required definition lookup at authoritative ref so we can
	// infer target_slice when omitted and catch mismatched slice declarations.
	if s.Repository != nil {
		ref, rerr := resolveAccountTargetRef(ctx, s.Auth, account, req.GetRef())
		if rerr != nil {
			return nil, rerr
		}
		if head, herr := s.Repository.GetRef(ctx, ref); herr == nil && head != nil {
			if treeID, terr := s.Repository.RootTreeForCommit(ctx, head.GetCommitId()); terr == nil && treeID != "" {
				if matches, _, merr := automations.Resolve(ctx, s.Tree, treeID, automations.Event{
					Kind:    "",
					Account: account,
					Ref:     ref,
					Only:    automationID,
				}); merr == nil && len(matches) > 0 {
					definingFolder = matches[0].Folder
					declared := strings.TrimSpace(matches[0].Automation.Slice)
					if targetSliceArg == "" {
						targetSliceArg = declared
					} else if declared != "" {
						// Resolve both if needed to ensure caller is not approving a different slice than declared.
						if declSlice, derr := s.resolveAccountSliceByHandleOrID(ctx, account, declared); derr == nil && declSlice != nil {
							if reqSlice, rserr := s.resolveAccountSliceByHandleOrID(ctx, account, targetSliceArg); rserr == nil && reqSlice != nil && declSlice.GetId() != reqSlice.GetId() {
								return nil, status.Errorf(codes.InvalidArgument, "target_slice %q does not match workflow %s declared slice %q", targetSliceArg, automationID, declared)
							}
						}
					}
				}
			}
		}
	}
	if targetSliceArg == "" {
		return nil, status.Errorf(codes.InvalidArgument, "target_slice is required (workflow %s does not declare slice: at ref head)", automationID)
	}
	sl, err := s.resolveAccountSliceByHandleOrID(ctx, account, targetSliceArg)
	if err != nil {
		return nil, err
	}
	if sl.GetArchived() {
		return nil, status.Errorf(codes.FailedPrecondition, "target slice %s/%s is archived", sl.GetRef().GetAccount(), sl.GetRef().GetSlice())
	}
	prefixes, err := automations.NormalizeSliceCheckoutPrefixes(account, sl.GetDefinition().GetIncludedPaths())
	if err != nil {
		return nil, grpcError(err)
	}
	version := sl.GetDefinition().GetVersion()
	if version <= 0 {
		version = 1
	}
	scopeHash := automations.ComputeCheckoutScopeHash(prefixes)
	grant, err := s.Automations.UpsertAutomationSliceGrant(ctx, storage.AutomationSliceGrant{
		Account:            account,
		AutomationID:       automationID,
		DefiningFolder:     definingFolder,
		TargetSliceID:      sl.GetId(),
		TargetSliceVersion: version,
		CheckoutScopeHash:  scopeHash,
		ApprovedBy:         subjectID,
	})
	if err != nil {
		return nil, grpcError(err)
	}
	return automationSliceGrantProto(*grant, sl, prefixes), nil
}

func (s *AutomationService) RevokeAutomationSliceBinding(ctx context.Context, req *corev1.RevokeAutomationSliceBindingRequest) (*corev1.RevokeAutomationSliceBindingResponse, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	account := strings.TrimSpace(req.GetAccount())
	automationID := strings.TrimSpace(req.GetAutomationId())
	if account == "" || automationID == "" {
		return nil, status.Error(codes.InvalidArgument, "account and automation_id are required")
	}
	if err := authorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionAdmin); err != nil {
		return nil, status.Errorf(codes.PermissionDenied, "revoking slice bindings requires account admin access on %s", account)
	}
	targetSliceID := ""
	if raw := strings.TrimSpace(req.GetTargetSlice()); raw != "" {
		sl, serr := s.resolveAccountSliceByHandleOrID(ctx, account, raw)
		if serr != nil {
			// Allow revoking by raw slice ID even if the slice was already deleted.
			if status.Code(serr) == codes.NotFound && !strings.Contains(raw, "/") {
				targetSliceID = raw
			} else {
				return nil, serr
			}
		} else {
			targetSliceID = sl.GetId()
		}
	}
	count, err := s.Automations.RevokeAutomationSliceGrants(ctx, storage.AutomationSliceGrantFilter{
		Account:            account,
		AutomationID:       automationID,
		TargetSliceID:      targetSliceID,
		TargetSliceVersion: req.GetTargetSliceVersion(),
		CheckoutScopeHash:  strings.TrimSpace(req.GetCheckoutScopeHash()),
	})
	if err != nil {
		return nil, grpcError(err)
	}
	return &corev1.RevokeAutomationSliceBindingResponse{RevokedCount: int32(count)}, nil
}

func (s *AutomationService) ListAutomationSliceBindings(ctx context.Context, req *corev1.ListAutomationSliceBindingsRequest) (*corev1.ListAutomationSliceBindingsResponse, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	account := strings.TrimSpace(req.GetAccount())
	if account == "" {
		return nil, status.Error(codes.InvalidArgument, "account is required")
	}
	if err := authorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionRead); err != nil {
		return nil, err
	}
	targetSliceID := ""
	if raw := strings.TrimSpace(req.GetTargetSlice()); raw != "" {
		sl, serr := s.resolveAccountSliceByHandleOrID(ctx, account, raw)
		if serr != nil {
			return nil, serr
		}
		targetSliceID = sl.GetId()
	}
	grants, err := s.Automations.ListAutomationSliceGrants(ctx, storage.AutomationSliceGrantFilter{
		Account:        account,
		AutomationID:   strings.TrimSpace(req.GetAutomationId()),
		TargetSliceID:  targetSliceID,
		IncludeRevoked: req.GetIncludeRevoked(),
	})
	if err != nil {
		return nil, grpcError(err)
	}
	sliceCache := map[string]*corev1.Slice{}
	out := &corev1.ListAutomationSliceBindingsResponse{
		Grants: make([]*corev1.AutomationSliceBindingGrant, 0, len(grants)),
	}
	for _, g := range grants {
		sl, cached := sliceCache[g.TargetSliceID]
		if !cached && s.Slices != nil && g.TargetSliceID != "" {
			if loaded, lerr := s.Slices.Get(ctx, g.TargetSliceID); lerr == nil {
				sl = loaded
			}
			sliceCache[g.TargetSliceID] = sl
		}
		var prefixes []string
		if sl != nil && sl.GetDefinition().GetVersion() == g.TargetSliceVersion {
			if norm, nerr := automations.NormalizeSliceCheckoutPrefixes(account, sl.GetDefinition().GetIncludedPaths()); nerr == nil &&
				automations.ComputeCheckoutScopeHash(norm) == g.CheckoutScopeHash {
				prefixes = norm
			}
		}
		out.Grants = append(out.Grants, automationSliceGrantProto(g, sl, prefixes))
	}
	return out, nil
}

func automationSliceGrantProto(g storage.AutomationSliceGrant, sl *corev1.Slice, prefixes []string) *corev1.AutomationSliceBindingGrant {
	handle := ""
	if sl != nil && sl.GetRef() != nil {
		handle = model.FormatSliceRef(sl.GetRef().GetAccount(), sl.GetRef().GetSlice())
	}
	return &corev1.AutomationSliceBindingGrant{
		Account:            g.Account,
		AutomationId:       g.AutomationID,
		DefiningFolder:     g.DefiningFolder,
		TargetSliceId:      g.TargetSliceID,
		TargetSliceHandle:  handle,
		TargetSliceVersion: g.TargetSliceVersion,
		CheckoutScopeHash:  g.CheckoutScopeHash,
		CheckoutPrefixes:   append([]string(nil), prefixes...),
		ApprovedBy:         g.ApprovedBy,
		ApprovedAt:         formatTime(g.ApprovedAt),
		RevokedAt:          formatTime(g.RevokedAt),
		Active:             g.IsActive(),
	}
}

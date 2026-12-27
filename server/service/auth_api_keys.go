package service

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ListApiKeys lists a user's or agent's API keys, never their secrets. When
// --agent is omitted, the caller lists its own keys (filtered to self and
// descendants if calling with an attenuated or child key).
func (s *AuthService) ListApiKeys(ctx context.Context, req *corev1.ListApiKeysRequest) (*corev1.ListApiKeysResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	agentID, account, keys, err := s.Auth.ListAPIKeys(ctx, subjectID, req.GetAgent())
	if err != nil {
		return nil, grpcError(err)
	}
	refs := s.resolveKeySliceRefs(ctx, keys, nil)
	out := make([]*corev1.ApiKey, 0, len(keys))
	for _, key := range keys {
		out = append(out, apiKeyToProto(key, refs))
	}
	return &corev1.ListApiKeysResponse{AgentSubjectId: agentID, Account: account, Keys: out}, nil
}

// CreateApiKey issues a new API key for the caller or a managed agent. Its
// secret is in the response and nowhere else. When the caller authenticates
// with an API key, the new key is recorded as a child key that cannot exceed its
// parent's scope, role, write paths, remaining changeset quota, or expiry.
func (s *AuthService) CreateApiKey(ctx context.Context, req *corev1.CreateApiKeyRequest) (*corev1.CreateApiKeyResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	const maxAPIKeyExpirySeconds = math.MaxInt64 / int64(time.Second)
	if req.GetExpiresInSeconds() < 0 {
		return nil, status.Error(codes.InvalidArgument, "expires_in_seconds must be positive")
	}
	if req.GetExpiresInSeconds() > maxAPIKeyExpirySeconds {
		return nil, status.Errorf(codes.InvalidArgument, "expires_in_seconds must be %d or less", maxAPIKeyExpirySeconds)
	}
	if req.GetMaxChangesets() < 0 {
		return nil, status.Error(codes.InvalidArgument, "max_changesets must be non-negative")
	}
	lowerPurpose := strings.ToLower(strings.TrimSpace(req.GetPurpose()))
	if strings.HasPrefix(lowerPurpose, "automation:") || strings.HasPrefix(lowerPurpose, "trigger:") {
		return nil, status.Error(codes.InvalidArgument, "purpose prefixes \"automation:\" and \"trigger:\" are reserved")
	}
	maxRole, err := storage.NormalizeAPIKeyMaxRole(req.GetMaxRole())
	if err != nil {
		return nil, grpcError(err)
	}
	var expiresAt time.Time
	if req.GetExpiresInSeconds() > 0 {
		expiresAt = time.Now().UTC().Add(time.Duration(req.GetExpiresInSeconds()) * time.Second)
	}
	sliceIDs, hasSliceScope, preloadedRefs, resolvedSlices, err := s.resolveRequestedKeySlices(ctx, subjectID, req.GetSlices())
	if err != nil {
		return nil, err
	}
	writePaths, err := resolveRequestedKeyWritePaths(req.GetWritePaths(), resolvedSlices)
	if err != nil {
		return nil, err
	}
	parentKeyID := ""
	if p, ok := authctx.PrincipalFrom(ctx); ok && p.KeyID != "" && p.SubjectID == subjectID {
		parentKeyID = p.KeyID
	}
	key, secret, agentID, account, err := s.Auth.CreateAPIKey(ctx, storage.CreateAPIKeyInput{
		ActorID:            subjectID,
		AgentAccount:       req.GetAgent(),
		Name:               req.GetName(),
		HasSliceScope:      hasSliceScope,
		SliceIDs:           sliceIDs,
		MaxRole:            maxRole,
		WritePathGlobs:     writePaths,
		MaxChangesets:      req.GetMaxChangesets(),
		DelegatorSubjectID: subjectID,
		ExpiresAt:          expiresAt,
		ParentKeyID:        parentKeyID,
		Purpose:            req.GetPurpose(),
		DaemonID:           req.GetDaemonId(),
		ConversationID:     req.GetConversationId(),
	})
	if err != nil {
		return nil, grpcError(err)
	}
	refs := s.resolveKeySliceRefs(ctx, []storage.APIKey{key}, preloadedRefs)
	return &corev1.CreateApiKeyResponse{Key: apiKeyToProto(key, refs), Secret: secret, AgentSubjectId: agentID, Account: account}, nil
}

// RevokeApiKey ends an agent's or user's API key (and all descendant keys) at once.
func (s *AuthService) RevokeApiKey(ctx context.Context, req *corev1.RevokeApiKeyRequest) (*corev1.RevokeApiKeyResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	key, err := s.Auth.RevokeAPIKey(ctx, subjectID, req.GetAgent(), req.GetKeyId())
	if err != nil {
		return nil, grpcError(err)
	}
	refs := s.resolveKeySliceRefs(ctx, []storage.APIKey{key}, nil)
	return &corev1.RevokeApiKeyResponse{Key: apiKeyToProto(key, refs)}, nil
}

func (s *AuthService) resolveRequestedKeySlices(ctx context.Context, subjectID string, rawSlices []string) ([]string, bool, map[string]string, []*corev1.Slice, error) {
	if len(rawSlices) == 0 {
		return nil, false, nil, nil, nil
	}
	if s.Slices == nil {
		return nil, false, nil, nil, status.Error(codes.Internal, "slice store is not configured")
	}
	// Resolve using the caller's underlying identity so unreadable private slices
	// still return NotFound, while slices readable to the subject but excluded
	// from an attenuated parent API key fall through to PermissionDenied in store
	// attenuation.
	unattenuatedCtx := authctx.WithPrincipal(ctx, authctx.Principal{SubjectID: subjectID})
	sliceIDs := make([]string, 0, len(rawSlices))
	refs := make(map[string]string, len(rawSlices))
	resolved := make([]*corev1.Slice, 0, len(rawSlices))
	for _, raw := range rawSlices {
		account, slug, ok := storage.SplitSliceHandle(raw)
		if !ok {
			return nil, false, nil, nil, status.Errorf(codes.InvalidArgument, "invalid slice %q: expected <account>/<slice>", raw)
		}
		ref, err := normalizeServiceSliceRef(&corev1.SliceRef{Account: account, Slice: slug})
		if err != nil {
			return nil, false, nil, nil, err
		}
		slice, err := resolveAuthorizedSlice(unattenuatedCtx, s.Auth, s.Slices, subjectID, ref, authz.ActionRead)
		if err != nil {
			if status.Code(err) == codes.PermissionDenied {
				return nil, false, nil, nil, status.Errorf(codes.NotFound, "slice %s/%s not found", ref.Account, ref.Slice)
			}
			return nil, false, nil, nil, err
		}
		sliceIDs = append(sliceIDs, slice.GetId())
		refs[slice.GetId()] = fmt.Sprintf("%s/%s", slice.GetRef().GetAccount(), slice.GetRef().GetSlice())
		resolved = append(resolved, slice)
	}
	return sliceIDs, true, refs, resolved, nil
}

// resolveRequestedKeyWritePaths resolves write_paths globs into canonical repo
// path globs. Patterns starting with '//' (or '/') are normalized directly;
// relative patterns are expanded against the single slice's included path when
// exactly one single-prefix slice was requested.
func resolveRequestedKeyWritePaths(rawPaths []string, resolvedSlices []*corev1.Slice) ([]string, error) {
	if len(rawPaths) == 0 {
		return nil, nil
	}
	singlePrefix := ""
	if len(resolvedSlices) == 1 && len(resolvedSlices[0].GetDefinition().GetIncludedPaths()) == 1 {
		if cp, err := paths.CanonicalPrefix(resolvedSlices[0].GetDefinition().GetIncludedPaths()[0]); err == nil {
			singlePrefix = cp
		}
	}
	expanded := make([]string, 0, len(rawPaths))
	for _, raw := range rawPaths {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return nil, status.Error(codes.InvalidArgument, "write_path cannot be empty")
		}
		if strings.HasPrefix(trimmed, "/") {
			expanded = append(expanded, trimmed)
			continue
		}
		if singlePrefix == "" {
			return nil, status.Errorf(codes.InvalidArgument, "write_path %q must start with '//' (or '/') (or specify a single --slice with one included path)", trimmed)
		}
		trimmed = strings.TrimPrefix(trimmed, "./")
		if "/"+trimmed == singlePrefix || strings.HasPrefix("/"+trimmed, singlePrefix+"/") {
			expanded = append(expanded, "/"+trimmed)
		} else {
			expanded = append(expanded, singlePrefix+"/"+trimmed)
		}
	}
	normalized, err := storage.NormalizeAPIKeyWritePaths(expanded)
	if err != nil {
		return nil, grpcError(err)
	}
	return normalized, nil
}

func (s *AuthService) resolveKeySliceRefs(ctx context.Context, keys []storage.APIKey, preloaded map[string]string) map[string]string {
	refs := make(map[string]string, len(preloaded))
	for id, ref := range preloaded {
		refs[id] = ref
	}
	if s.Slices == nil {
		return refs
	}
	for _, key := range keys {
		for _, id := range key.SliceIDs {
			if id == "" {
				continue
			}
			if _, ok := refs[id]; ok {
				continue
			}
			slice, err := s.Slices.Get(ctx, id)
			if err != nil || slice.GetRef() == nil {
				refs[id] = ""
				continue
			}
			account, slug := slice.GetRef().GetAccount(), slice.GetRef().GetSlice()
			if account != "" && slug != "" {
				refs[id] = fmt.Sprintf("%s/%s", account, slug)
			} else {
				refs[id] = ""
			}
		}
	}
	return refs
}

func apiKeyToProto(key storage.APIKey, sliceRefs map[string]string) *corev1.ApiKey {
	sliceIDs := slices.Clone(key.SliceIDs)
	var sliceNames []string
	if len(sliceIDs) > 0 {
		sliceNames = make([]string, 0, len(sliceIDs))
		for _, id := range sliceIDs {
			if ref := sliceRefs[id]; ref != "" {
				sliceNames = append(sliceNames, ref)
			}
		}
	}
	return &corev1.ApiKey{
		Id:                 key.ID,
		Name:               key.Name,
		CreatedAt:          formatTime(key.CreatedAt),
		LastUsedAt:         formatTime(key.LastUsedAt),
		ExpiresAt:          formatTime(key.ExpiresAt),
		RevokedAt:          formatTime(key.RevokedAt),
		SliceIds:           sliceIDs,
		Slices:             sliceNames,
		MaxRole:            key.MaxRole,
		ParentKeyId:        key.ParentKeyID,
		Purpose:            key.Purpose,
		DaemonId:           key.DaemonID,
		ConversationId:     key.ConversationID,
		WritePaths:         slices.Clone(key.WritePathGlobs),
		MaxChangesets:      key.MaxChangesets,
		ChangesetsUsed:     key.ChangesetsUsed,
		DelegatorSubjectId: key.DelegatorSubjectID,
	}
}

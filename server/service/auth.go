package service

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/gitmirror"
	"gitslice.io/gitslice/server/internal/analytics"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// AuthService implements gitslice.core.v1.AuthService for CLI login, tokens,
// accounts, organizations, groups, invitations, and agent registration.
type AuthService struct {
	Auth      storage.AuthStore
	Slices    storage.SliceStore
	Analytics analytics.Client
	// AgentSignupEnabled gates the unauthenticated RegisterAgent RPC. Off by
	// default; see design/20_agent_signup_and_claim.md.
	AgentSignupEnabled bool
	// ClerkUsers reads verified emails for Clerk-authenticated callers during
	// agent claims. Nil when the server has no Clerk secret key.
	ClerkUsers ClerkUserDirectory
	// OperatorSubjects may create organization accounts
	// (GITSLICE_OPERATOR_SUBJECTS).
	OperatorSubjects []string
	// ObjectStore holds uploaded account pictures. Without it, uploads are
	// refused and every account shows its generated picture.
	ObjectStore ObjectStore
	// GitHubUserVerifier overrides live GitHub token verification in tests.
	// Nil verifies against the real GitHub REST API via outbound.Policy.
	GitHubUserVerifier func(ctx context.Context, host, token string) (*gitmirror.GitHubUserInfo, error)

	watch *notification.WatchHub
}

// ClerkUserDirectory looks up a Clerk user's verified email addresses.
type ClerkUserDirectory interface {
	VerifiedEmails(ctx context.Context, userID string) ([]string, error)
}

func (s *AuthService) StartCliLogin(ctx context.Context, req *corev1.StartCliLoginRequest) (*corev1.StartCliLoginResponse, error) {
	code, expiresAt, err := s.Auth.StartCliLogin(ctx)
	if err != nil {
		return nil, grpcError(err)
	}
	return &corev1.StartCliLoginResponse{
		Code:                code,
		ExpiresAt:           expiresAt.UTC().Format(time.RFC3339),
		PollIntervalSeconds: 2,
	}, nil
}

func (s *AuthService) PollCliLogin(ctx context.Context, req *corev1.PollCliLoginRequest) (*corev1.PollCliLoginResponse, error) {
	loginStatus, token, subjectID, err := s.Auth.PollCliLogin(ctx, req.Code)
	if err != nil {
		return nil, grpcError(err)
	}
	return &corev1.PollCliLoginResponse{
		Status:    loginStatus,
		Token:     token,
		SubjectId: subjectID,
	}, nil
}

func (s *AuthService) CompleteCliLogin(ctx context.Context, req *corev1.CompleteCliLoginRequest) (*corev1.CompleteCliLoginResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return nil, err
	}
	if err := s.Auth.CompleteCliLogin(ctx, req.Code, subjectID); err != nil {
		return nil, grpcError(err)
	}
	captureAnalytics(ctx, s.Analytics, analytics.EventCLILoginCompleted, nil)
	return &corev1.CompleteCliLoginResponse{SubjectId: subjectID}, nil
}

func (s *AuthService) GetAuthStatus(ctx context.Context, req *corev1.GetAuthStatusRequest) (*corev1.GetAuthStatusResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	accounts, err := s.Auth.ListSubjectAccountSlugs(ctx, subjectID)
	if err != nil {
		return nil, grpcError(err)
	}
	// A claimed agent account is a membership but not the caller's own personal
	// account, so "needs username" asks the store for the personal account.
	username, err := newSubjectDirectory(s.Auth).username(ctx, subjectID)
	if err != nil {
		return nil, grpcError(err)
	}
	memberships, err := s.memberships(ctx, subjectID, username, accounts)
	if err != nil {
		return nil, err
	}
	needsUsername := username == ""
	if needsUsername && len(accounts) > 0 {
		if subjects, subErr := s.Auth.SubjectsByIDs(ctx, []string{subjectID}); subErr == nil {
			if subj, ok := subjects[subjectID]; ok && subj.Kind == "agent" {
				needsUsername = false
			}
		}
	}
	return &corev1.GetAuthStatusResponse{SubjectId: subjectID, Accounts: accounts, NeedsUsername: needsUsername, Memberships: memberships}, nil
}

// memberships describes each of the subject's accounts: the subject's own
// personal account, an organization, or the personal account of an agent the
// subject claimed; and the subject's role in it. An account that vanished
// between the two reads is left out.
func (s *AuthService) memberships(ctx context.Context, subjectID, username string, accounts []string) ([]*corev1.AccountMembership, error) {
	out := make([]*corev1.AccountMembership, 0, len(accounts))
	for _, account := range accounts {
		kind, err := s.Auth.AccountKind(ctx, account)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, grpcError(err)
		}
		role, err := s.Auth.AccountRole(ctx, subjectID, account)
		if errors.Is(err, storage.ErrNotFound) || errors.Is(err, storage.ErrUnauthorized) {
			continue
		}
		if err != nil {
			return nil, grpcError(err)
		}
		if kind == storage.AccountKindPersonal && account != username {
			kind = "agent"
		}
		out = append(out, &corev1.AccountMembership{Account: account, Kind: kind, Role: strings.ToLower(role)})
	}
	return out, nil
}

func (s *AuthService) CheckUsernameAvailable(ctx context.Context, req *corev1.CheckUsernameAvailableRequest) (*corev1.CheckUsernameAvailableResponse, error) {
	if _, err := requireSubject(ctx); err != nil {
		return nil, err
	}
	available, normalized, reason, err := s.Auth.UsernameAvailable(ctx, req.Username)
	if err != nil {
		return nil, grpcError(err)
	}
	return &corev1.CheckUsernameAvailableResponse{
		Available:  available,
		Normalized: normalized,
		Reason:     reason,
	}, nil
}

func (s *AuthService) ChooseUsername(ctx context.Context, req *corev1.ChooseUsernameRequest) (*corev1.ChooseUsernameResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return nil, err
	}
	account, err := s.Auth.ChooseUsername(ctx, subjectID, req.Username)
	if err != nil {
		return nil, grpcError(err)
	}
	return &corev1.ChooseUsernameResponse{SubjectId: subjectID, Account: account}, nil
}

// RegisterAgent is unauthenticated: it creates a new agent subject rather than
// acting as an existing one. The server applies a dedicated per-IP limit.
func (s *AuthService) RegisterAgent(ctx context.Context, req *corev1.RegisterAgentRequest) (*corev1.RegisterAgentResponse, error) {
	if !s.AgentSignupEnabled {
		return nil, status.Error(codes.FailedPrecondition, "agent sign-up is disabled on this server")
	}
	var reqSliceAccount, reqSliceSlug, reqSliceRole string
	if req.GetRequestedSlice() != nil {
		ref, err := normalizeServiceSliceRef(req.GetRequestedSlice())
		if err != nil {
			return nil, err
		}
		reqSliceAccount = ref.GetAccount()
		reqSliceSlug = ref.GetSlice()
		roleInput := strings.TrimSpace(req.GetRequestedRole())
		if roleInput == "" {
			roleInput = "writer"
		}
		role, err := storage.NormalizeDelegatedAgentSliceRole("requested", roleInput)
		if err != nil {
			return nil, grpcError(err)
		}
		reqSliceRole = role
	} else if strings.TrimSpace(req.GetRequestedRole()) != "" {
		return nil, status.Error(codes.InvalidArgument, "requested_role requires requested_slice")
	}

	agent, err := s.Auth.RegisterAgent(ctx, storage.RegisterAgentInput{
		Username:              req.GetUsername(),
		OwnerEmail:            req.GetOwnerEmail(),
		DisplayName:           req.GetDisplayName(),
		RegistrationToken:     req.GetRegistrationToken(),
		RequestedSliceAccount: reqSliceAccount,
		RequestedSliceSlug:    reqSliceSlug,
		RequestedSliceRole:    reqSliceRole,
	})
	if err != nil {
		return nil, grpcError(err)
	}
	if s.Analytics != nil {
		s.Analytics.Capture(ctx, analytics.Event{Name: analytics.EventAgentRegistered, DistinctID: agent.SubjectID})
	}
	return &corev1.RegisterAgentResponse{
		SubjectId: agent.SubjectID,
		Account:   agent.Account,
		ApiKey:    agent.APIKey,
	}, nil
}

// ListPendingClaims refreshes the caller's verified emails from their identity
// provider, then lists the agent registrations they may claim.
func (s *AuthService) ListPendingClaims(ctx context.Context, req *corev1.ListPendingClaimsRequest) (*corev1.ListPendingClaimsResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return nil, err
	}
	if err := s.refreshVerifiedEmails(ctx, subjectID); err != nil {
		return nil, err
	}
	claims, err := s.Auth.ListPendingClaims(ctx, subjectID)
	if err != nil {
		return nil, grpcError(err)
	}
	out := make([]*corev1.PendingClaim, 0, len(claims))
	for _, claim := range claims {
		pc := &corev1.PendingClaim{
			AgentSubjectId:   claim.AgentSubjectID,
			AgentDisplayName: claim.AgentDisplayName,
			Account:          claim.Account,
			OwnerEmail:       claim.OwnerEmail,
			CreatedAt:        claim.CreatedAt.UTC().Format(time.RFC3339),
			RequestedRole:    claim.RequestedSliceRole,
		}
		if claim.RequestedSliceAccount != "" && claim.RequestedSliceSlug != "" {
			pc.RequestedSlice = &corev1.SliceRef{
				Account: claim.RequestedSliceAccount,
				Slice:   claim.RequestedSliceSlug,
			}
		}
		out = append(out, pc)
	}
	emails, err := s.Auth.VerifiedEmails(ctx, subjectID)
	if err != nil {
		return nil, grpcError(err)
	}
	return &corev1.ListPendingClaimsResponse{Claims: out, VerifiedEmails: emails}, nil
}

// AcceptClaim re-checks the caller's verified emails and makes them an owner of
// the agent's account. When grant_requested_slice is set and the claim named a
// slice, it also grants that slice role if the caller can manage its members.
func (s *AuthService) AcceptClaim(ctx context.Context, req *corev1.AcceptClaimRequest) (*corev1.AcceptClaimResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return nil, err
	}
	agentSubjectID := strings.TrimSpace(req.GetAgentSubjectId())
	if agentSubjectID == "" {
		return nil, status.Error(codes.InvalidArgument, "agent_subject_id is required")
	}
	if err := s.refreshVerifiedEmails(ctx, subjectID); err != nil {
		return nil, err
	}

	var (
		grantSlice *corev1.Slice
		grantRole  string
	)
	if req.GetGrantRequestedSlice() {
		claims, err := s.Auth.ListPendingClaims(ctx, subjectID)
		if err != nil {
			return nil, grpcError(err)
		}
		for _, claim := range claims {
			if claim.AgentSubjectID != agentSubjectID {
				continue
			}
			if claim.RequestedSliceAccount != "" && claim.RequestedSliceSlug != "" {
				if s.Slices == nil {
					return nil, status.Error(codes.Internal, "slice store is not configured")
				}
				ref := &corev1.SliceRef{Account: claim.RequestedSliceAccount, Slice: claim.RequestedSliceSlug}
				slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, ref, authz.ActionManageMembers)
				if err != nil {
					return nil, err
				}
				role := claim.RequestedSliceRole
				if role == "" {
					role = "writer"
				}
				grantSlice = slice
				grantRole = role
			}
			break
		}
	}

	account, err := s.Auth.AcceptClaim(ctx, subjectID, agentSubjectID)
	if err != nil {
		return nil, grpcError(err)
	}
	var grantedRef *corev1.SliceRef
	var grantedRole string
	if grantSlice != nil {
		addedBy := subjectID
		if name, err := newSubjectDirectory(s.Auth).username(ctx, subjectID); err == nil && name != "" {
			addedBy = name
		}
		if _, err := s.Slices.SetMember(ctx, grantSlice.GetId(), agentSubjectID, grantRole, addedBy); err != nil {
			return nil, grpcError(err)
		}
		grantedRef = grantSlice.GetRef()
		grantedRole = grantRole
	}
	captureAnalytics(ctx, s.Analytics, analytics.EventAgentClaimed, nil)
	return &corev1.AcceptClaimResponse{
		Account:      account,
		GrantedSlice: grantedRef,
		GrantedRole:  grantedRole,
	}, nil
}

// ListOwnedAgents lists the agents whose accounts the caller owns.
func (s *AuthService) ListOwnedAgents(ctx context.Context, req *corev1.ListOwnedAgentsRequest) (*corev1.ListOwnedAgentsResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	agents, err := s.Auth.ListOwnedAgents(ctx, subjectID)
	if err != nil {
		return nil, grpcError(err)
	}
	out := make([]*corev1.OwnedAgent, 0, len(agents))
	for _, agent := range agents {
		out = append(out, &corev1.OwnedAgent{
			AgentSubjectId:     agent.AgentSubjectID,
			AgentDisplayName:   agent.AgentDisplayName,
			Account:            agent.Account,
			RegisteredAt:       formatTime(agent.RegisteredAt),
			ClaimedAt:          formatTime(agent.ClaimedAt),
			LastActiveAt:       formatTime(agent.LastActiveAt),
			DefaultModel:       agent.DefaultModel,
			DefaultModelFamily: agent.DefaultModelFamily,
		})
	}
	return &corev1.ListOwnedAgentsResponse{Agents: out}, nil
}

// CreateDelegatedAgent creates an agent owned and controlled by the signed-in
// human caller, optionally adding it to a slice, and returns its initial API
// key once.
func (s *AuthService) CreateDelegatedAgent(ctx context.Context, req *corev1.CreateDelegatedAgentRequest) (*corev1.CreateDelegatedAgentResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return nil, err
	}
	subjects, err := s.Auth.SubjectsByIDs(ctx, []string{subjectID})
	if err != nil {
		return nil, grpcError(err)
	}
	subj, ok := subjects[subjectID]
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "subject not found")
	}
	if subj.Kind != "user" {
		return nil, status.Error(codes.PermissionDenied, "only human users can create delegated agents")
	}

	var (
		sliceID   string
		sliceRef  *corev1.SliceRef
		sliceRole string
	)
	if req.GetSlice() != nil {
		if s.Slices == nil {
			return nil, status.Error(codes.Internal, "slice store is not configured")
		}
		ref, err := normalizeServiceSliceRef(req.GetSlice())
		if err != nil {
			return nil, err
		}
		slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, ref, authz.ActionManageMembers)
		if err != nil {
			return nil, err
		}
		sliceID = slice.GetId()
		sliceRef = slice.GetRef()
		if sliceRole, err = storage.NormalizeDelegatedAgentSliceRole(sliceID, req.GetRole()); err != nil {
			return nil, grpcError(err)
		}
	} else if strings.TrimSpace(req.GetRole()) != "" {
		return nil, status.Error(codes.InvalidArgument, "role requires a slice")
	}

	res, err := s.Auth.CreateDelegatedAgent(ctx, storage.CreateDelegatedAgentInput{
		ActorID:     subjectID,
		Username:    req.GetUsername(),
		DisplayName: req.GetDisplayName(),
		SliceID:     sliceID,
		SliceRole:   sliceRole,
	})
	if err != nil {
		return nil, grpcError(err)
	}
	return &corev1.CreateDelegatedAgentResponse{
		AgentSubjectId: res.AgentSubjectID,
		Account:        res.Account,
		Key:            apiKeyToProto(res.Key, nil),
		Secret:         res.Secret,
		Slice:          sliceRef,
		Role:           res.Role,
	}, nil
}

// EnrollAgent directly enrolls an agent inside an account owned or administered
// by the caller without creating a separate personal <agent>/home account or
// claim flow, optionally grants slice memberships, and mints a scoped
// capability API key.
func (s *AuthService) EnrollAgent(ctx context.Context, req *corev1.EnrollAgentRequest) (*corev1.EnrollAgentResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return nil, err
	}
	subjects, err := s.Auth.SubjectsByIDs(ctx, []string{subjectID})
	if err != nil {
		return nil, grpcError(err)
	}
	subj, ok := subjects[subjectID]
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "subject not found")
	}
	if subj.Kind != "user" {
		return nil, status.Error(codes.PermissionDenied, "only human users can enroll agents")
	}

	account := strings.TrimSpace(req.GetAccount())
	if account == "" {
		personal, err := newSubjectDirectory(s.Auth).username(ctx, subjectID)
		if err != nil {
			return nil, grpcError(err)
		}
		account = strings.TrimSpace(personal)
		if account == "" {
			if slugs, slugErr := s.Auth.ListSubjectAccountSlugs(ctx, subjectID); slugErr == nil && len(slugs) > 0 {
				account = slugs[0]
			}
		}
	}
	account, err = normalizeServiceSlug(account, "account")
	if err != nil {
		return nil, err
	}
	if err := authorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionAdmin); err != nil {
		return nil, err
	}

	role, err := storage.NormalizeEnrollAgentRole(req.GetRole())
	if err != nil {
		return nil, grpcError(err)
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
	var expiresAt time.Time
	if req.GetExpiresInSeconds() > 0 {
		expiresAt = time.Now().UTC().Add(time.Duration(req.GetExpiresInSeconds()) * time.Second)
	}

	var (
		sliceIDs       []string
		hasSliceScope  bool
		resolvedSlices []*corev1.Slice
	)
	if len(req.GetSlices()) > 0 {
		if s.Slices == nil {
			return nil, status.Error(codes.Internal, "slice store is not configured")
		}
		seen := make(map[string]struct{}, len(req.GetSlices()))
		for _, raw := range req.GetSlices() {
			sliceAccount, sliceSlug, ok := storage.SplitSliceHandle(raw)
			if !ok {
				return nil, status.Errorf(codes.InvalidArgument, "invalid slice %q: expected <account>/<slice>", raw)
			}
			ref, err := normalizeServiceSliceRef(&corev1.SliceRef{Account: sliceAccount, Slice: sliceSlug})
			if err != nil {
				return nil, err
			}
			slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, ref, authz.ActionManageMembers)
			if err != nil {
				return nil, err
			}
			if _, dup := seen[slice.GetId()]; dup {
				continue
			}
			seen[slice.GetId()] = struct{}{}
			sliceIDs = append(sliceIDs, slice.GetId())
			resolvedSlices = append(resolvedSlices, slice)
		}
		hasSliceScope = true
	}

	writePaths, err := resolveRequestedKeyWritePaths(req.GetWritePaths(), resolvedSlices)
	if err != nil {
		return nil, err
	}

	res, err := s.Auth.EnrollAgent(ctx, storage.EnrollAgentInput{
		ActorID:        subjectID,
		Account:        account,
		Name:           req.GetName(),
		DisplayName:    req.GetDisplayName(),
		Role:           role,
		SliceIDs:       sliceIDs,
		HasSliceScope:  hasSliceScope,
		WritePathGlobs: writePaths,
		MaxChangesets:  req.GetMaxChangesets(),
		ExpiresAt:      expiresAt,
		DefaultModel:   req.GetDefaultModel(),
	})
	if err != nil {
		return nil, grpcError(err)
	}
	expiresAtStr := ""
	if !res.Key.ExpiresAt.IsZero() {
		expiresAtStr = res.Key.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return &corev1.EnrollAgentResponse{
		AgentSubjectId:     res.AgentSubjectID,
		Username:           res.Username,
		Account:            res.Account,
		Role:               res.Role,
		ApiKey:             res.Secret,
		KeyId:              res.Key.ID,
		ExpiresAt:          expiresAtStr,
		DefaultModel:       res.DefaultModel,
		DefaultModelFamily: res.DefaultModelFamily,
	}, nil
}

// refreshVerifiedEmails syncs the caller's verified emails from Clerk. Service
// token subjects record theirs at sign-in; other subjects have none.
func (s *AuthService) refreshVerifiedEmails(ctx context.Context, subjectID string) error {
	provider, externalID, err := s.Auth.ExternalIdentity(ctx, subjectID)
	if err != nil {
		return grpcError(err)
	}
	if provider != storage.ProviderClerk || externalID == "" {
		return nil
	}
	if s.ClerkUsers == nil {
		return status.Error(codes.FailedPrecondition, "agent claims need CLERK_SECRET_KEY on the server to verify your email")
	}
	emails, err := s.ClerkUsers.VerifiedEmails(ctx, externalID)
	if err != nil {
		return status.Error(codes.Unavailable, "could not verify your email with the identity provider")
	}
	if err := s.Auth.SetVerifiedEmails(ctx, subjectID, storage.ProviderClerk, emails); err != nil {
		return grpcError(err)
	}
	return nil
}

func requireSubject(ctx context.Context) (string, error) {
	return svckit.RequireSubject(ctx)
}

func optionalSubject(ctx context.Context) string {
	return svckit.OptionalSubject(ctx)
}

func hasRestrictedKey(ctx context.Context, subjectID string) bool {
	return svckit.HasRestrictedKey(ctx, subjectID)
}

func requireUnrestrictedKey(ctx context.Context, subjectID string) error {
	return svckit.RequireUnrestrictedKey(ctx, subjectID)
}

package service

import (
	"context"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func agentPauseStateProto(st storage.AgentPauseState, pausedByUsername string) *corev1.AgentPauseState {
	out := &corev1.AgentPauseState{
		ScopeKind:          st.ScopeKind,
		ScopeId:            st.ScopeID,
		AutomationsPaused:  st.AutomationsPaused,
		AgentSubmitsPaused: st.AgentSubmitsPaused,
		Reason:             st.Reason,
		PausedBySubjectId:  st.PausedBySubjectID,
		PausedByUsername:   pausedByUsername,
	}
	if !st.PausedAt.IsZero() {
		out.PausedAt = st.PausedAt.UTC().Format(time.RFC3339Nano)
	}
	if !st.UpdatedAt.IsZero() {
		out.UpdatedAt = st.UpdatedAt.UTC().Format(time.RFC3339Nano)
	}
	return out
}

func (s *SliceService) GetAgentPauseState(ctx context.Context, req *corev1.GetAgentPauseStateRequest) (*corev1.AgentPauseState, error) {
	if s.AgentPause == nil {
		return nil, status.Error(codes.Unavailable, "agent pause controls are not enabled on this server")
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	var st storage.AgentPauseState
	if req.GetSlice() != nil {
		slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionRead)
		if err != nil {
			return nil, err
		}
		st, err = s.AgentPause.EffectiveAgentPauseState(ctx, slice.GetRef().GetAccount(), slice.GetId())
		if err != nil {
			return nil, grpcError(err)
		}
	} else {
		account := strings.TrimSpace(req.GetAccount())
		if account == "" {
			return nil, status.Error(codes.InvalidArgument, "account or slice is required")
		}
		if err := authorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionRead); err != nil {
			return nil, err
		}
		st, err = s.AgentPause.GetAgentPauseState(ctx, storage.AgentPauseScopeAccount, account)
		if err != nil {
			return nil, grpcError(err)
		}
	}
	return agentPauseStateProto(st, resolveSingleUsername(ctx, s.Auth, st.PausedBySubjectID)), nil
}

func (s *SliceService) SetAgentPauseState(ctx context.Context, req *corev1.SetAgentPauseStateRequest) (*corev1.AgentPauseState, error) {
	if s.AgentPause == nil {
		return nil, status.Error(codes.Unavailable, "agent pause controls are not enabled on this server")
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	in := storage.SetAgentPauseInput{
		AutomationsPaused:  req.GetAutomationsPaused(),
		AgentSubmitsPaused: req.GetAgentSubmitsPaused(),
		Reason:             strings.TrimSpace(req.GetReason()),
		ActorSubjectID:     subjectID,
	}
	if req.GetSlice() != nil {
		slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionAdmin)
		if err != nil {
			return nil, err
		}
		in.ScopeKind = storage.AgentPauseScopeSlice
		in.ScopeID = slice.GetId()
	} else {
		account := strings.TrimSpace(req.GetAccount())
		if account == "" {
			return nil, status.Error(codes.InvalidArgument, "account or slice is required")
		}
		if err := authorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionAdmin); err != nil {
			return nil, err
		}
		in.ScopeKind = storage.AgentPauseScopeAccount
		in.ScopeID = account
	}
	st, err := s.AgentPause.SetAgentPauseState(ctx, in)
	if err != nil {
		return nil, grpcError(err)
	}
	return agentPauseStateProto(st, resolveSingleUsername(ctx, s.Auth, st.PausedBySubjectID)), nil
}

func resolveSingleUsername(ctx context.Context, auth storage.AuthStore, subjectID string) string {
	sid := strings.TrimSpace(subjectID)
	if auth == nil || sid == "" {
		return ""
	}
	m, err := svckit.NewSubjectDirectory(auth).Usernames(ctx, sid)
	if err != nil {
		return ""
	}
	return m[sid]
}

// isAutonomousAgentCaller reports whether the caller is an agent subject, an
// automation ephemeral key, or a runner daemon token — distinguishing autonomous
// agent actions from human operators who must still be able to land emergency
// fixes while the agent kill-switch is engaged.
func isAutonomousAgentCaller(ctx context.Context, auth storage.AuthStore, subjectID string) bool {
	if p, ok := authctx.PrincipalFrom(ctx); ok {
		if strings.EqualFold(strings.TrimSpace(p.SubjectKind), "agent") ||
			strings.TrimSpace(p.DaemonID) != "" ||
			strings.HasPrefix(strings.TrimSpace(p.Purpose), "automation:") {
			return true
		}
	}
	if auth != nil && strings.TrimSpace(subjectID) != "" {
		if subs, err := auth.SubjectsByIDs(ctx, []string{subjectID}); err == nil {
			if sub, ok := subs[subjectID]; ok && strings.EqualFold(strings.TrimSpace(sub.Kind), "agent") {
				return true
			}
		}
	}
	return false
}

// checkAgentSubmitsNotPaused enforces the autonomous-agent kill-switch on
// submits and CAS writes for autonomous callers while leaving human operators
// unblocked for emergency fixes.
func checkAgentSubmitsNotPaused(ctx context.Context, pauseStore storage.AgentPauseStore, auth storage.AuthStore, slices storage.SliceStore, sliceRef *corev1.SliceRef, sliceID, subjectID string) error {
	if pauseStore == nil || !isAutonomousAgentCaller(ctx, auth, subjectID) {
		return nil
	}
	account := ""
	if sliceRef != nil {
		account = strings.TrimSpace(sliceRef.GetAccount())
	}
	sid := strings.TrimSpace(sliceID)
	if sid == "" && slices != nil && sliceRef != nil {
		if sl, err := slices.Resolve(ctx, sliceRef); err == nil && sl != nil {
			sid = sl.GetId()
			if account == "" && sl.GetRef() != nil {
				account = sl.GetRef().GetAccount()
			}
		}
	}
	if account == "" && sid == "" {
		return nil
	}
	st, err := pauseStore.EffectiveAgentPauseState(ctx, account, sid)
	if err != nil {
		return grpcError(err)
	}
	if !st.AgentSubmitsPaused {
		return nil
	}
	msg := "autonomous agent submits are paused"
	if st.Reason != "" {
		msg += ": " + st.Reason
	}
	return status.Error(codes.FailedPrecondition, msg)
}

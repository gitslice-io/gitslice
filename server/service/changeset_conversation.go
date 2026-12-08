package service

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/secretmask"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	maxConversationTurns          = 500
	maxConversationPayloadBytes   = 4 << 20 // 4 MiB uncompressed protobuf payload
	maxConversationContentChars   = 64 << 10
	maxConversationThinkingChars  = 32 << 10
	maxConversationToolOutputSize = 8 << 10
	maxConversationToolCalls      = 200
)

var validConversationHarness = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

func conversationObjectKey(payloadHash string) string {
	hexHash := strings.TrimPrefix(payloadHash, "sha256:")
	return "conversations/v1/" + hexHash + ".pb.gz"
}

func normalizeConversationHarness(raw string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(raw))
	switch h {
	case "claude-code", "claude_code", "claudecode":
		h = "claude"
	case "codex-cli", "codex_cli", "openai-codex":
		h = "codex"
	case "antigravity":
		h = "agy"
	case "open-code", "open_code":
		h = "opencode"
	}
	if h == "" {
		return "", status.Error(codes.InvalidArgument, "harness is required")
	}
	if !validConversationHarness.MatchString(h) {
		return "", status.Errorf(codes.InvalidArgument, "invalid harness %q", raw)
	}
	return h, nil
}

func normalizeConversationMode(raw string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(raw))
	if m == "" {
		return "messages", nil
	}
	switch m {
	case "messages", "full":
		return m, nil
	default:
		return "", status.Errorf(codes.InvalidArgument, "unsupported conversation mode %q (want messages or full)", raw)
	}
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	// Walk back so we never split a UTF-8 rune.
	end := maxBytes
	for end > 0 && (s[end]&0xc0) == 0x80 {
		end--
	}
	return s[:end] + "\n…[truncated]"
}

func sanitizeConversationTurns(turns []*corev1.ConversationTurn, mode string) ([]*corev1.ConversationTurn, []string, int64, int64, bool, error) {
	if len(turns) == 0 {
		return nil, nil, 0, 0, false, status.Error(codes.InvalidArgument, "conversation must contain at least one turn")
	}
	if len(turns) > maxConversationTurns {
		return nil, nil, 0, 0, false, status.Errorf(codes.InvalidArgument, "conversation exceeds %d turn limit", maxConversationTurns)
	}
	out := make([]*corev1.ConversationTurn, 0, len(turns))
	var models []string
	seenModels := map[string]bool{}
	var totalIn, totalOut int64
	redactedAny := false

	for i, turn := range turns {
		if turn == nil {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(turn.GetRole()))
		switch role {
		case "user", "assistant", "system":
		default:
			return nil, nil, 0, 0, false, status.Errorf(codes.InvalidArgument, "turn %d has invalid role %q", i, turn.GetRole())
		}
		content, cRedacted := secretmask.RedactCommonSecrets(truncateUTF8(turn.GetContent(), maxConversationContentChars))
		thinking, tRedacted := secretmask.RedactCommonSecrets(truncateUTF8(turn.GetThinking(), maxConversationThinkingChars))
		if cRedacted || tRedacted {
			redactedAny = true
		}

		var calls []*corev1.ConversationToolCall
		rawCalls := turn.GetToolCalls()
		if len(rawCalls) > maxConversationToolCalls {
			rawCalls = rawCalls[:maxConversationToolCalls]
		}
		for _, tc := range rawCalls {
			if tc == nil {
				continue
			}
			name := strings.TrimSpace(tc.GetName())
			if name == "" {
				continue
			}
			summary, sRed := secretmask.RedactCommonSecrets(truncateUTF8(tc.GetSummary(), 2048))
			output := ""
			oRed := false
			if mode == "full" && tc.GetOutput() != "" {
				output, oRed = secretmask.RedactCommonSecrets(truncateUTF8(tc.GetOutput(), maxConversationToolOutputSize))
			}
			if sRed || oRed {
				redactedAny = true
			}
			calls = append(calls, &corev1.ConversationToolCall{
				Name:    name,
				Path:    strings.TrimSpace(tc.GetPath()),
				Summary: summary,
				Output:  output,
				IsError: tc.GetIsError(),
			})
		}

		model := strings.TrimSpace(turn.GetModel())
		if model != "" && !seenModels[model] {
			seenModels[model] = true
			models = append(models, model)
		}
		inTok := max(turn.GetInputTokens(), int64(0))
		outTok := max(turn.GetOutputTokens(), int64(0))
		totalIn += inTok
		totalOut += outTok

		out = append(out, &corev1.ConversationTurn{
			Index:         int32(len(out)),
			Role:          role,
			Timestamp:     strings.TrimSpace(turn.GetTimestamp()),
			Model:         model,
			Provider:      strings.TrimSpace(turn.GetProvider()),
			Content:       content,
			Thinking:      thinking,
			ToolCalls:     calls,
			InputTokens:   inTok,
			OutputTokens:  outTok,
			SourceEventId: strings.TrimSpace(turn.GetSourceEventId()),
		})
	}
	if len(out) == 0 {
		return nil, nil, 0, 0, false, status.Error(codes.InvalidArgument, "conversation must contain at least one valid turn")
	}
	return out, models, totalIn, totalOut, redactedAny, nil
}

func (s *ChangesetService) AttachPatchsetConversation(ctx context.Context, req *corev1.AttachPatchsetConversationRequest) (*corev1.PatchsetConversationSummary, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if s.ObjectStore == nil {
		return nil, status.Error(codes.FailedPrecondition, "object store is not configured")
	}
	cs, err := s.getChangesetForAction(ctx, subjectID, req.GetChangesetId(), authz.ActionPropose)
	if err != nil {
		return nil, err
	}

	ps, err := selectChangesetPatchset(cs, req.GetPatchsetId())
	if err != nil {
		return nil, err
	}

	harness, err := normalizeConversationHarness(req.GetHarness())
	if err != nil {
		return nil, err
	}
	mode, err := normalizeConversationMode(req.GetMode())
	if err != nil {
		return nil, err
	}
	turns, models, totalIn, totalOut, serverRedacted, err := sanitizeConversationTurns(req.GetTurns(), mode)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	summary := &corev1.PatchsetConversationSummary{
		ChangesetId:       cs.GetId(),
		PatchsetId:        ps.GetId(),
		Harness:           harness,
		HarnessVersion:    truncateUTF8(strings.TrimSpace(req.GetHarnessVersion()), 64),
		ExternalSessionId: truncateUTF8(strings.TrimSpace(req.GetExternalSessionId()), 255),
		Models:            models,
		TurnCount:         int32(len(turns)),
		Mode:              mode,
		Redacted:          req.GetRedacted() || serverRedacted || true,
		StartCursor:       truncateUTF8(strings.TrimSpace(req.GetStartCursor()), 255),
		EndCursor:         truncateUTF8(strings.TrimSpace(req.GetEndCursor()), 255),
		CreatedAt:         now,
		InputTokens:       totalIn,
		OutputTokens:      totalOut,
	}

	payload := &corev1.PatchsetConversation{
		Summary: summary,
		Turns:   turns,
	}
	rawBytes, err := proto.Marshal(payload)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "marshal conversation: %v", err)
	}
	if len(rawBytes) > maxConversationPayloadBytes {
		return nil, status.Errorf(codes.InvalidArgument, "conversation payload exceeds %d bytes", maxConversationPayloadBytes)
	}

	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	if _, err := gzw.Write(rawBytes); err != nil {
		return nil, status.Errorf(codes.Internal, "compress conversation: %v", err)
	}
	if err := gzw.Close(); err != nil {
		return nil, status.Errorf(codes.Internal, "finalize compressed conversation: %v", err)
	}
	compressed := gzBuf.Bytes()
	digest := sha256.Sum256(compressed)
	payloadHash := "sha256:" + hex.EncodeToString(digest[:])

	if err := s.ObjectStore.Put(ctx, conversationObjectKey(payloadHash), bytes.NewReader(compressed)); err != nil {
		return nil, grpcError(err)
	}
	saved, err := s.Changesets.UpsertPatchsetConversation(ctx, storage.PatchsetConversationRecord{
		Summary:     summary,
		PayloadHash: payloadHash,
	})
	if err != nil {
		return nil, grpcError(err)
	}
	return saved, nil
}

func (s *ChangesetService) GetPatchsetConversation(ctx context.Context, req *corev1.GetPatchsetConversationRequest) (*corev1.GetPatchsetConversationResponse, error) {
	subjectID := optionalSubject(ctx)
	cs, err := s.getAuthorizedChangeset(ctx, subjectID, req.GetChangesetId())
	if err != nil {
		return nil, err
	}
	ps, err := selectChangesetPatchset(cs, req.GetPatchsetId())
	if err != nil {
		return nil, err
	}
	rec, err := s.Changesets.GetPatchsetConversationRecord(ctx, cs.GetId(), ps.GetId())
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, status.Error(codes.NotFound, "no conversation attached to this patchset")
		}
		return nil, grpcError(err)
	}
	if s.ObjectStore == nil {
		return nil, status.Error(codes.FailedPrecondition, "object store is not configured")
	}
	r, err := s.ObjectStore.Get(ctx, conversationObjectKey(rec.PayloadHash), 0, 0)
	if err != nil {
		return nil, grpcError(err)
	}
	defer r.Close()
	gzr, err := gzip.NewReader(r)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "decompress conversation: %v", err)
	}
	defer gzr.Close()
	rawBytes, err := io.ReadAll(io.LimitReader(gzr, maxConversationPayloadBytes+1))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read conversation payload: %v", err)
	}
	if len(rawBytes) > maxConversationPayloadBytes {
		return nil, status.Error(codes.Internal, fmt.Sprintf("stored conversation exceeds %d bytes", maxConversationPayloadBytes))
	}
	var conv corev1.PatchsetConversation
	if err := proto.Unmarshal(rawBytes, &conv); err != nil {
		return nil, status.Errorf(codes.Internal, "unmarshal conversation: %v", err)
	}
	conv.Summary = rec.Summary
	return &corev1.GetPatchsetConversationResponse{Conversation: &conv}, nil
}

func (s *ChangesetService) DeletePatchsetConversation(ctx context.Context, req *corev1.DeletePatchsetConversationRequest) (*corev1.Empty, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	cs, err := s.getChangesetForAction(ctx, subjectID, req.GetChangesetId(), authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	ps, err := selectChangesetPatchset(cs, req.GetPatchsetId())
	if err != nil {
		return nil, err
	}
	if err := s.Changesets.DeletePatchsetConversation(ctx, cs.GetId(), ps.GetId()); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, status.Error(codes.NotFound, "no conversation attached to this patchset")
		}
		return nil, grpcError(err)
	}
	return &corev1.Empty{}, nil
}

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/internal/cmd/changeset"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type attachConversationFake struct {
	corev1.UnimplementedChangesetServiceServer

	attached []*corev1.AttachPatchsetConversationRequest
	deleted  []*corev1.DeletePatchsetConversationRequest
}

func (f *attachConversationFake) GetChangeset(ctx context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	return &corev1.Changeset{
		Id:                    "cs_0123456789abcdef0123456789abcdef",
		Handle:                "cs_0123456789",
		Status:                "draft",
		CurrentPatchsetId:     "ps_1",
		CurrentPatchsetNumber: 1,
		Patchsets: []*corev1.Patchset{
			{
				Id:           "ps_1",
				Number:       1,
				ChangedPaths: []string{"/acme/app/feature_b.go"},
			},
			{
				Id:           "ps_2",
				Number:       2,
				ChangedPaths: []string{"/acme/app/feature_c.go"},
			},
		},
	}, nil
}

func (f *attachConversationFake) AttachPatchsetConversation(ctx context.Context, req *corev1.AttachPatchsetConversationRequest) (*corev1.PatchsetConversationSummary, error) {
	f.attached = append(f.attached, req)
	models := []string{}
	seen := map[string]bool{}
	var inTok, outTok int64
	for _, t := range req.GetTurns() {
		if t.GetModel() != "" && !seen[t.GetModel()] {
			seen[t.GetModel()] = true
			models = append(models, t.GetModel())
		}
		inTok += t.GetInputTokens()
		outTok += t.GetOutputTokens()
	}
	return &corev1.PatchsetConversationSummary{
		ChangesetId:       req.GetChangesetId(),
		PatchsetId:        req.GetPatchsetId(),
		Harness:           req.GetHarness(),
		HarnessVersion:    req.GetHarnessVersion(),
		ExternalSessionId: req.GetExternalSessionId(),
		Models:            models,
		TurnCount:         int32(len(req.GetTurns())),
		Mode:              req.GetMode(),
		Redacted:          req.GetRedacted(),
		StartCursor:       req.GetStartCursor(),
		EndCursor:         req.GetEndCursor(),
		InputTokens:       inTok,
		OutputTokens:      outTok,
	}, nil
}

func (f *attachConversationFake) DeletePatchsetConversation(ctx context.Context, req *corev1.DeletePatchsetConversationRequest) (*corev1.Empty, error) {
	f.deleted = append(f.deleted, req)
	return &corev1.Empty{}, nil
}

func TestAttachConversationCLIAndMultiFeatureHookScoping(t *testing.T) {
	fake := &attachConversationFake{}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	corev1.RegisterChangesetServiceServer(srv, fake)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	home := t.TempDir()
	wsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wsDir, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(wsDir, ".gs", "slice.json"), WorkspaceConfig{
		Account:       "acme",
		Slice:         "app",
		IncludedPaths: []string{"/acme/app"},
		BaseCommitID:  "sha256:base",
	}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(wsDir, ".gs", "state.json"), WorkspaceState{
		CurrentChangesetID: "cs_0123456789abcdef0123456789abcdef",
		CurrentPatchsetID:  "ps_1",
		BaseCommitID:       "sha256:base",
	}, 0o644); err != nil {
		t.Fatal(err)
	}

	transcriptPath := filepath.Join(home, "claude-session.jsonl")
	featureBFile := filepath.Join(wsDir, "acme", "app", "feature_b.go")
	featureCFile := filepath.Join(wsDir, "acme", "app", "feature_c.go")

	writeLines := func(lines ...string) {
		t.Helper()
		f, err := os.OpenFile(transcriptPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		for _, line := range lines {
			if _, err := f.WriteString(line + "\n"); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Feature A happens earlier in the same session (must be excluded).
	writeLines(
		`{"type":"user","uuid":"u1","timestamp":"2026-12-07T10:00:00Z","sessionId":"sess-cli","version":"2.1.42","message":{"role":"user","content":"Implement feature A"}}`,
		`{"type":"assistant","uuid":"a1","timestamp":"2026-12-07T10:00:05Z","sessionId":"sess-cli","version":"2.1.42","message":{"id":"m1","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"Implemented A"}],"usage":{"input_tokens":100,"output_tokens":50}}}`,
	)

	var stdout, stderr bytes.Buffer
	r := Runner{Home: home, Dir: wsDir, Stdout: &stdout, Stderr: &stderr}
	if err := r.writeUserConfig(UserConfig{ServerAddr: lis.Addr().String(), Token: fakeToken, SubjectID: "user_alice"}); err != nil {
		t.Fatal(err)
	}

	// Simulate Claude hooks firing for session start (pins floor after Feature A),
	// then prompt + file edit for Feature B.
	hookRun := func(event, payload string) {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		hr := r
		hr.Stdin = strings.NewReader(payload)
		if err := hr.Run(context.Background(), []string{"workspace", "agent-hook", "claude", event}); err != nil {
			t.Fatalf("agent-hook %s failed: %v\nstderr: %s", event, err, stderr.String())
		}
	}

	hookRun("session-start", `{"session_id":"sess-cli","transcript_path":`+jsonQuote(transcriptPath)+`,"version":"2.1.42"}`)
	hookRun("prompt", `{"session_id":"sess-cli","transcript_path":`+jsonQuote(transcriptPath)+`}`)
	writeLines(
		`{"type":"user","uuid":"u2","timestamp":"2026-12-07T10:05:00Z","sessionId":"sess-cli","version":"2.1.42","message":{"role":"user","content":"Add feature B with token ghp_1234567890abcdef1234567890abcdef1234"}}`,
		`{"type":"assistant","uuid":"a2","timestamp":"2026-12-07T10:05:10Z","sessionId":"sess-cli","version":"2.1.42","message":{"id":"m2","role":"assistant","model":"claude-opus-4-6","content":[{"type":"text","text":"Adding feature B now"},{"type":"tool_use","id":"t1","name":"Edit","input":{"file_path":`+jsonQuote(featureBFile)+`}}],"usage":{"input_tokens":320,"output_tokens":140}}}`,
	)
	hookRun("edit", `{"session_id":"sess-cli","transcript_path":`+jsonQuote(transcriptPath)+`,"tool_name":"Edit","tool_input":{"file_path":`+jsonQuote(featureBFile)+`}}`)

	// Dry-run should preview without calling AttachPatchsetConversation or advancing floor.
	stdout.Reset()
	if err := r.Run(context.Background(), []string{"cs", "attach-conversation", "--dry-run", "--json"}); err != nil {
		t.Fatalf("attach-conversation --dry-run failed: %v\nstderr: %s", err, stderr.String())
	}
	if len(fake.attached) != 0 {
		t.Fatalf("dry-run should not call RPC, got %d calls", len(fake.attached))
	}
	var dryOut changeset.AttachConversationOutput
	if err := json.Unmarshal(stdout.Bytes(), &dryOut); err != nil {
		t.Fatalf("decode dry-run output: %v\n%s", err, stdout.String())
	}
	if !dryOut.DryRun || dryOut.TurnCount != 2 || dryOut.Harness != "claude" || dryOut.HarnessVersion != "2.1.42" {
		t.Fatalf("unexpected dry-run output: %+v", dryOut)
	}

	// Real attach for patchset 1 uploads strictly Feature B (2 turns), redacts secret, and advances floor.
	stdout.Reset()
	if err := r.Run(context.Background(), []string{"cs", "attach-conversation", "--json"}); err != nil {
		t.Fatalf("attach-conversation failed: %v\nstderr: %s", err, stderr.String())
	}
	if len(fake.attached) != 1 {
		t.Fatalf("expected 1 RPC call, got %d", len(fake.attached))
	}
	req1 := fake.attached[0]
	if req1.GetPatchsetId() != "ps_1" || len(req1.GetTurns()) != 2 {
		t.Fatalf("unexpected attach req1: patchset=%q turns=%d", req1.GetPatchsetId(), len(req1.GetTurns()))
	}
	if strings.Contains(req1.GetTurns()[0].GetContent(), "ghp_") {
		t.Fatalf("secret was not redacted from user turn: %q", req1.GetTurns()[0].GetContent())
	}
	if req1.GetTurns()[1].GetModel() != "claude-opus-4-6" || req1.GetTurns()[1].GetProvider() != "anthropic" {
		t.Fatalf("unexpected assistant turn model metadata: %+v", req1.GetTurns()[1])
	}

	// Now Feature C happens later in the SAME session; attaching to patchset 2 must exclude both A and B.
	hookRun("prompt", `{"session_id":"sess-cli","transcript_path":`+jsonQuote(transcriptPath)+`}`)
	writeLines(
		`{"type":"user","uuid":"u3","timestamp":"2026-12-07T10:10:00Z","sessionId":"sess-cli","version":"2.1.42","message":{"role":"user","content":"Follow up with feature C"}}`,
		`{"type":"assistant","uuid":"a3","timestamp":"2026-12-07T10:10:08Z","sessionId":"sess-cli","version":"2.1.42","message":{"id":"m3","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"Added feature C"},{"type":"tool_use","id":"t2","name":"Write","input":{"file_path":`+jsonQuote(featureCFile)+`}}],"usage":{"input_tokens":200,"output_tokens":90}}}`,
	)
	hookRun("edit", `{"session_id":"sess-cli","transcript_path":`+jsonQuote(transcriptPath)+`,"tool_name":"Write","tool_input":{"file_path":`+jsonQuote(featureCFile)+`}}`)

	stdout.Reset()
	if err := r.Run(context.Background(), []string{"cs", "attach-conversation", "--patchset", "2", "--json"}); err != nil {
		t.Fatalf("attach-conversation patchset 2 failed: %v\nstderr: %s", err, stderr.String())
	}
	if len(fake.attached) != 2 {
		t.Fatalf("expected 2 RPC calls, got %d", len(fake.attached))
	}
	req2 := fake.attached[1]
	if req2.GetPatchsetId() != "ps_2" || len(req2.GetTurns()) != 2 {
		t.Fatalf("unexpected attach req2: patchset=%q turns=%d", req2.GetPatchsetId(), len(req2.GetTurns()))
	}
	if !strings.Contains(req2.GetTurns()[0].GetContent(), "feature C") {
		t.Fatalf("expected feature C turn only, got: %q", req2.GetTurns()[0].GetContent())
	}
	if req2.GetTurns()[1].GetModel() != "claude-sonnet-4-6" {
		t.Fatalf("expected claude-sonnet-4-6 on feature C reply, got %q", req2.GetTurns()[1].GetModel())
	}

	// Detach conversation from patchset 1 via CLI.
	stdout.Reset()
	if err := r.Run(context.Background(), []string{"cs", "detach-conversation", "--patchset", "1", "--json"}); err != nil {
		t.Fatalf("detach-conversation failed: %v\nstderr: %s", err, stderr.String())
	}
	var detachOut changeset.DetachConversationOutput
	if err := json.Unmarshal(stdout.Bytes(), &detachOut); err != nil {
		t.Fatalf("decode detach output: %v\n%s", err, stdout.String())
	}
	if !detachOut.Detached || detachOut.PatchsetID != "ps_1" || len(fake.deleted) != 1 || fake.deleted[0].GetPatchsetId() != "ps_1" {
		t.Fatalf("unexpected detach result: out=%+v deleted=%+v", detachOut, fake.deleted)
	}
}

func TestWorkspaceAgentSetupConversationHooksProjection(t *testing.T) {
	projectDir := t.TempDir()
	cfgDir := filepath.Join(projectDir, ".gitslice")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte("version: 1\nagent:\n  harnesses: [all]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	r := Runner{Home: t.TempDir(), Dir: projectDir, Stdout: &stdout, Stderr: &stderr}
	if err := r.Run(context.Background(), []string{"workspace", "agent-setup", "--conversation-hooks", "--json"}); err != nil {
		t.Fatalf("agent-setup --conversation-hooks failed: %v\nstderr: %s", err, stderr.String())
	}
	var out workspaceAgentSetupOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode output: %v\n%s", err, stdout.String())
	}
	if len(out.HookProjections) != 3 {
		t.Fatalf("expected 3 hook projections (claude, codex, cursor), got %+v", out.HookProjections)
	}
	for _, rel := range []string{
		".claude/settings.json",
		".codex/hooks.json",
		".cursor/hooks.json",
	} {
		raw, err := os.ReadFile(filepath.Join(projectDir, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("missing projected hooks file %s: %v", rel, err)
		}
		if !strings.Contains(string(raw), "gs workspace agent-hook") {
			t.Fatalf("%s missing gs workspace agent-hook command:\n%s", rel, string(raw))
		}
	}

	// Second run must be completely idempotent ("unchanged").
	stdout.Reset()
	if err := r.Run(context.Background(), []string{"workspace", "agent-setup", "--conversation-hooks", "--json"}); err != nil {
		t.Fatalf("second agent-setup failed: %v", err)
	}
	var secondOut workspaceAgentSetupOutput
	if err := json.Unmarshal(stdout.Bytes(), &secondOut); err != nil {
		t.Fatal(err)
	}
	for _, proj := range secondOut.HookProjections {
		if proj.Action != "unchanged" {
			t.Fatalf("expected unchanged on second run, got %+v", proj)
		}
	}
}

func TestConfigAttachConversationKeys(t *testing.T) {
	home := t.TempDir()
	var stdout, stderr bytes.Buffer
	r := Runner{Home: home, Stdout: &stdout, Stderr: &stderr}

	if err := r.Run(context.Background(), []string{"config", "set", "attach_conversation", "true"}); err != nil {
		t.Fatalf("config set attach_conversation failed: %v\nstderr: %s", err, stderr.String())
	}
	if err := r.Run(context.Background(), []string{"config", "set", "conversation_mode", "full"}); err != nil {
		t.Fatalf("config set conversation_mode failed: %v\nstderr: %s", err, stderr.String())
	}
	stdout.Reset()
	if err := r.Run(context.Background(), []string{"config", "get", "attach_conversation"}); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(stdout.String()) != "true" {
		t.Fatalf("attach_conversation = %q, want true", stdout.String())
	}
	stdout.Reset()
	if err := r.Run(context.Background(), []string{"config", "get", "conversation_mode"}); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(stdout.String()) != "full" {
		t.Fatalf("conversation_mode = %q, want full", stdout.String())
	}

	// Explicitly setting false persists attach_conversation: false (distinct from unset).
	stdout.Reset()
	if err := r.Run(context.Background(), []string{"config", "set", "attach_conversation", "false"}); err != nil {
		t.Fatalf("config set attach_conversation false failed: %v\nstderr: %s", err, stderr.String())
	}
	stdout.Reset()
	if err := r.Run(context.Background(), []string{"config", "list"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "attach_conversation: false\n") {
		t.Fatalf("config list = %q, want explicit attach_conversation: false", stdout.String())
	}
	stdout.Reset()
	if err := r.Run(context.Background(), []string{"config", "get", "attach_conversation"}); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(stdout.String()) != "false" {
		t.Fatalf("attach_conversation = %q, want false", stdout.String())
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

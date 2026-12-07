package transcripts

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gitslice.io/gitslice/contracts/secretmask"
)

func TestClaudeMultiFeatureSessionStrictScoping(t *testing.T) {
	tmp := t.TempDir()
	wsRoot := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(filepath.Join(wsRoot, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	transcriptPath := filepath.Join(tmp, "sess-1.jsonl")
	writeLines := func(lines ...string) {
		t.Helper()
		if err := os.WriteFile(transcriptPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Feature A (turns 1-2), then unrelated Q&A (turns 3-4), then Feature B (turns 5-6) with multi-model replies + secret.
	featureA := []string{
		`{"type":"user","uuid":"u1","sessionId":"sess-1","version":"2.1.42","cwd":"` + wsRoot + `","timestamp":"2026-12-07T10:00:00Z","message":{"role":"user","content":"Implement feature A"}}`,
		`{"type":"assistant","uuid":"a1","sessionId":"sess-1","version":"2.1.42","timestamp":"2026-12-07T10:00:10Z","message":{"id":"msg_1","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"Added feature A."},{"type":"tool_use","id":"tu_1","name":"Edit","input":{"file_path":"` + filepath.Join(wsRoot, "a.go") + `"}}],"usage":{"input_tokens":500,"output_tokens":120}}}`,
	}
	writeLines(featureA...)

	// Simulate hooks during Feature A.
	if err := RecordHookEvent(wsRoot, "claude", "UserPromptSubmit", []byte(`{"session_id":"sess-1","transcript_path":"`+transcriptPath+`"}`)); err != nil {
		t.Fatal(err)
	}
	if err := RecordHookEvent(wsRoot, "claude", "PostToolUse", []byte(`{"session_id":"sess-1","transcript_path":"`+transcriptPath+`","tool_name":"Edit","tool_input":{"file_path":"`+filepath.Join(wsRoot, "a.go")+`"}}`)); err != nil {
		t.Fatal(err)
	}

	sliceA, err := ExtractScopedSlice(ExtractOptions{WorkspaceRoot: wsRoot, AffectedPaths: []string{"a.go"}})
	if err != nil {
		t.Fatalf("ExtractScopedSlice(A): %v", err)
	}
	if sliceA.Harness != HarnessClaude || sliceA.HarnessVersion != "2.1.42" {
		t.Fatalf("sliceA harness = %q %q", sliceA.Harness, sliceA.HarnessVersion)
	}
	if len(sliceA.Turns) != 2 || sliceA.Turns[0].Content != "Implement feature A" {
		t.Fatalf("sliceA turns = %+v", sliceA.Turns)
	}
	if sliceA.Turns[1].Model != "claude-sonnet-4-5" || sliceA.Turns[1].ToolCalls[0].Path != "a.go" {
		t.Fatalf("sliceA assistant turn = %+v", sliceA.Turns[1])
	}

	// Feature A lands -> floor advances!
	if err := AdvanceWorkspaceFloor(wsRoot, sliceA.Harness, sliceA.ExternalSessionID, sliceA.TranscriptPath, &CursorPoint{
		EventID: sliceA.EndCursor, Line: sliceA.EndLine, Timestamp: sliceA.EndTimestamp,
	}); err != nil {
		t.Fatal(err)
	}

	// Unrelated Q&A in the same session (no file edits!).
	qaAndFeatureB := append([]string{}, featureA...)
	qaAndFeatureB = append(qaAndFeatureB,
		`{"type":"user","uuid":"u2","sessionId":"sess-1","version":"2.1.42","timestamp":"2026-12-07T10:05:00Z","message":{"role":"user","content":"What is our deploy schedule?"}}`,
		`{"type":"assistant","uuid":"a2","sessionId":"sess-1","version":"2.1.42","timestamp":"2026-12-07T10:05:05Z","message":{"id":"msg_2","role":"assistant","model":"claude-haiku-4-5","content":"Deploys run on push to main."}}`,
	)
	writeLines(qaAndFeatureB...)
	_ = RecordHookEvent(wsRoot, "claude", "UserPromptSubmit", []byte(`{"session_id":"sess-1","transcript_path":"`+transcriptPath+`"}`))

	// Now Feature B starts at u3 (before u3 is written, hook captures u3 boundary; then edit happens).
	qaAndFeatureB = append(qaAndFeatureB,
		`{"type":"user","uuid":"u3","sessionId":"sess-1","version":"2.1.42","timestamp":"2026-12-07T10:10:00Z","message":{"role":"user","content":"Now build feature B with key gsk_secretvalue1234567890"}}`,
	)
	writeLines(qaAndFeatureB...)
	_ = RecordHookEvent(wsRoot, "claude", "UserPromptSubmit", []byte(`{"session_id":"sess-1","transcript_path":"`+transcriptPath+`"}`))

	qaAndFeatureB = append(qaAndFeatureB,
		`{"type":"assistant","uuid":"a3a","sessionId":"sess-1","version":"2.1.42","timestamp":"2026-12-07T10:10:10Z","message":{"id":"msg_3","role":"assistant","model":"claude-opus-4-6","content":[{"type":"thinking","thinking":"Plan feature B"},{"type":"tool_use","id":"tu_2","name":"Write","input":{"file_path":"`+filepath.Join(wsRoot, "b.go")+`"}}],"usage":{"input_tokens":900,"output_tokens":200}}}`,
		`{"type":"assistant","uuid":"a3b","sessionId":"sess-1","version":"2.1.42","timestamp":"2026-12-07T10:10:12Z","message":{"id":"msg_3","role":"assistant","model":"claude-opus-4-6","content":[{"type":"text","text":"Implemented feature B."}]}}`,
		`{"type":"user","uuid":"u3_res","sessionId":"sess-1","version":"2.1.42","timestamp":"2026-12-07T10:10:13Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_2","content":"wrote b.go"}]}}`,
		`{"type":"assistant","uuid":"a4","sessionId":"sess-1","version":"2.1.42","timestamp":"2026-12-07T10:10:20Z","message":{"id":"msg_4","role":"assistant","model":"claude-haiku-4-5","content":"Ran tests for feature B.","usage":{"input_tokens":100,"output_tokens":40}}}`,
	)
	writeLines(qaAndFeatureB...)
	_ = RecordHookEvent(wsRoot, "claude", "PostToolUse", []byte(`{"session_id":"sess-1","transcript_path":"`+transcriptPath+`","tool_name":"Write","tool_input":{"file_path":"`+filepath.Join(wsRoot, "b.go")+`"}}`))

	sliceB, err := ExtractScopedSlice(ExtractOptions{WorkspaceRoot: wsRoot, AffectedPaths: []string{"b.go"}})
	if err != nil {
		t.Fatalf("ExtractScopedSlice(B): %v", err)
	}
	// Strictly contains ONLY Feature B (u3, coalesced msg_3, msg_4) — excludes Feature A (u1/a1) AND unrelated Q&A (u2/a2)!
	if len(sliceB.Turns) != 3 {
		t.Fatalf("len(sliceB.Turns) = %d, want 3: %+v", len(sliceB.Turns), sliceB.Turns)
	}
	if !strings.Contains(sliceB.Turns[0].Content, "Now build feature B") || strings.Contains(sliceB.Turns[0].Content, "gsk_secretvalue") {
		t.Fatalf("unexpected/unredacted turn 0: %q", sliceB.Turns[0].Content)
	}
	if !strings.Contains(sliceB.Turns[0].Content, secretmask.RedactedPlaceholder) {
		t.Fatalf("expected redaction placeholder in %q", sliceB.Turns[0].Content)
	}
	if !slices.Equal(sliceB.Models, []string{"claude-opus-4-6", "claude-haiku-4-5"}) {
		t.Fatalf("sliceB.Models = %v", sliceB.Models)
	}
	if sliceB.Turns[1].Model != "claude-opus-4-6" || sliceB.Turns[2].Model != "claude-haiku-4-5" {
		t.Fatalf("per-reply models mismatch: %+v", sliceB.Turns)
	}
	if sliceB.Turns[1].Thinking != "Plan feature B" || sliceB.Turns[1].Content != "Implemented feature B." {
		t.Fatalf("coalesced message mismatch: %+v", sliceB.Turns[1])
	}
}

func TestZeroHookFallbackScopesToEarliestRelevantEdit(t *testing.T) {
	tmp := t.TempDir()
	wsRoot := filepath.Join(tmp, "ws")
	transcriptPath := filepath.Join(tmp, "rollout-2026-12-07-sess-codex.jsonl")
	lines := []string{
		`{"type":"session_meta","timestamp":"2026-12-07T11:00:00Z","payload":{"id":"codex_1","cli_version":"0.48.0","cwd":"` + wsRoot + `"}}`,
		`{"type":"turn_context","timestamp":"2026-12-07T11:00:01Z","payload":{"model":"gpt-5.4-mini"}}`,
		`{"type":"event_msg","id":"e1","timestamp":"2026-12-07T11:00:02Z","payload":{"type":"user_message","message":"Earlier unrelated chat"}}`,
		`{"type":"event_msg","id":"e2","timestamp":"2026-12-07T11:00:05Z","payload":{"type":"agent_message","message":"Sure, here is an explanation."}}`,
		`{"type":"turn_context","timestamp":"2026-12-07T11:05:00Z","payload":{"model":"gpt-5.4"}}`,
		`{"type":"event_msg","id":"e3","timestamp":"2026-12-07T11:05:01Z","payload":{"type":"user_message","message":"Fix bug in server/auth.go"}}`,
		`{"type":"response_item","id":"e4","timestamp":"2026-12-07T11:05:10Z","payload":{"type":"custom_tool_call","call_id":"c1","name":"apply_patch","input":"*** Begin Patch\n*** Update File: server/auth.go\n@@\n-old\n+new\n*** End Patch"}}`,
		`{"type":"event_msg","id":"e5","timestamp":"2026-12-07T11:05:12Z","payload":{"type":"agent_message","message":"Fixed auth.go."}}`,
		`{"type":"event_msg","id":"e6","timestamp":"2026-12-07T11:05:13Z","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":2000,"output_tokens":450}}}}`,
	}
	if err := os.WriteFile(transcriptPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	slice, err := ExtractScopedSlice(ExtractOptions{
		WorkspaceRoot:  wsRoot,
		Harness:        "codex",
		TranscriptPath: transcriptPath,
		AffectedPaths:  []string{"/gitslice/src/server/auth.go"},
	})
	if err != nil {
		t.Fatalf("ExtractScopedSlice(codex): %v", err)
	}
	if slice.Harness != HarnessCodex || slice.HarnessVersion != "0.48.0" {
		t.Fatalf("codex harness = %q %q", slice.Harness, slice.HarnessVersion)
	}
	// Must start at e3 ("Fix bug in server/auth.go"), skipping e1/e2 unrelated chat!
	if len(slice.Turns) < 2 || slice.Turns[0].Content != "Fix bug in server/auth.go" {
		t.Fatalf("expected scoping to start at e3, got %+v", slice.Turns)
	}
	if !slices.Equal(slice.Models, []string{"gpt-5.4"}) {
		t.Fatalf("slice.Models = %v, want [gpt-5.4]", slice.Models)
	}
	if slice.InputTokens != 2000 || slice.OutputTokens != 450 {
		t.Fatalf("tokens = %d/%d, want 2000/450", slice.InputTokens, slice.OutputTokens)
	}
}

func TestCursorOpenCodeAndAntigravityParsers(t *testing.T) {
	tmp := t.TempDir()

	// Cursor
	cursorPath := filepath.Join(tmp, "cursor.jsonl")
	cursorData := `{"uuid":"c1","cursorVersion":"1.8.2","role":"user","content":"Update header","timestamp":"2026-12-07T12:00:00Z"}` + "\n" +
		`{"uuid":"c2","cursorVersion":"1.8.2","role":"assistant","model":"claude-sonnet-4-5","content":"Updated header.","toolCalls":[{"name":"StrReplace","input":{"path":"web/Header.tsx"}}],"timestamp":"2026-12-07T12:00:08Z"}` + "\n"
	if err := os.WriteFile(cursorPath, []byte(cursorData), 0o644); err != nil {
		t.Fatal(err)
	}
	curSlice, err := ExtractScopedSlice(ExtractOptions{Harness: "cursor", TranscriptPath: cursorPath, AffectedPaths: []string{"web/Header.tsx"}})
	if err != nil || curSlice.Harness != HarnessCursor || curSlice.HarnessVersion != "1.8.2" || len(curSlice.Turns) != 2 || curSlice.Turns[1].Model != "claude-sonnet-4-5" {
		t.Fatalf("cursor slice = %+v, err=%v", curSlice, err)
	}

	// OpenCode export JSON
	ocPath := filepath.Join(tmp, "opencode.json")
	ocData := `{"info":{"id":"oc_1","version":"0.14.1","directory":"` + tmp + `"},"messages":[{"info":{"id":"m1","role":"user"},"parts":[{"type":"text","text":"Add endpoint"}]},{"info":{"id":"m2","role":"assistant","modelID":"gpt-5.4","providerID":"openai","tokens":{"input":800,"output":220}},"parts":[{"type":"reasoning","text":"Check router"},{"type":"tool","tool":"edit","state":{"input":{"file_path":"api.go"},"output":"ok"}},{"type":"text","text":"Added endpoint."}]}]}`
	if err := os.WriteFile(ocPath, []byte(ocData), 0o644); err != nil {
		t.Fatal(err)
	}
	ocSlice, err := ExtractScopedSlice(ExtractOptions{Harness: "opencode", TranscriptPath: ocPath, AffectedPaths: []string{"api.go"}})
	if err != nil || ocSlice.Harness != HarnessOpenCode || ocSlice.HarnessVersion != "0.14.1" || len(ocSlice.Turns) != 2 || ocSlice.Turns[1].Model != "gpt-5.4" || ocSlice.Turns[1].Provider != "openai" {
		t.Fatalf("opencode slice = %+v, err=%v", ocSlice, err)
	}

	// Antigravity
	agyDir := filepath.Join(tmp, "brain", "conv-xyz", ".system_generated", "logs")
	if err := os.MkdirAll(agyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agyPath := filepath.Join(agyDir, "transcript.jsonl")
	agyData := `{"id":"s1","agy_version":"2.0.1","role":"user","content":"Fix timeline","timestamp":"2026-12-07T12:10:00Z"}` + "\n" +
		`{"id":"s2","agy_version":"2.0.1","role":"model","model":"gemini-3-pro","content":"Fixed timeline.","tool_calls":[{"name":"edit_file","input":{"Path":"PatchsetTimeline.tsx"}}],"timestamp":"2026-12-07T12:10:15Z"}` + "\n"
	if err := os.WriteFile(agyPath, []byte(agyData), 0o644); err != nil {
		t.Fatal(err)
	}
	agySlice, err := ExtractScopedSlice(ExtractOptions{Harness: "agy", TranscriptPath: agyPath, AffectedPaths: []string{"PatchsetTimeline.tsx"}})
	if err != nil || agySlice.Harness != HarnessAGY || agySlice.HarnessVersion != "2.0.1" || agySlice.ExternalSessionID != "conv-xyz" || agySlice.Turns[1].Model != "gemini-3-pro" {
		t.Fatalf("agy slice = %+v, err=%v", agySlice, err)
	}
}

func TestAntigravityCLIDiscoveryAndLineFromCursor(t *testing.T) {
	t.Setenv("AGY_TRANSCRIPT_PATH", "")
	t.Setenv("ANTIGRAVITY_TRANSCRIPT_PATH", "")
	t.Setenv("AGY_APP_DATA_DIR", "")
	t.Setenv("AGY_CONVERSATION_ID", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")

	home := t.TempDir()
	ws := filepath.Join(home, "work-demo")
	agyDir := filepath.Join(home, ".gemini", "antigravity-cli", "brain", "conv-cli-1", ".system_generated", "logs")
	if err := os.MkdirAll(agyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agyPath := filepath.Join(agyDir, "transcript.jsonl")
	lines := strings.Join([]string{
		`{"step_index":0,"type":"USER_INPUT","content":"Earlier unrelated task in ` + filepath.ToSlash(ws) + `","created_at":"2026-12-07T12:00:00Z"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","model":"gemini-4-neon-high","content":"Done earlier.","created_at":"2026-12-07T12:00:10Z"}`,
		`{"step_index":2,"type":"USER_INPUT","content":"Prompt on upgrade","created_at":"2026-12-07T12:05:00Z"}`,
		`{"step_index":3,"type":"PLANNER_RESPONSE","model":"gemini-4-neon-high","content":"Added upgrade prompt.","created_at":"2026-12-07T12:05:15Z"}`,
		`{"step_index":4,"type":"USER_INPUT","content":"Follow up question","created_at":"2026-12-07T12:06:00Z"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(agyPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	// Auto-discovers ~/.gemini/antigravity-cli/brain/... and honors --from-cursor line:3.
	scoped, err := ExtractScopedSlice(ExtractOptions{
		WorkspaceRoot: ws,
		HomeDir:       home,
		Harness:       "agy",
		FromCursor:    "line:3",
	})
	if err != nil {
		t.Fatalf("ExtractScopedSlice: %v", err)
	}
	if scoped.ExternalSessionID != "conv-cli-1" {
		t.Fatalf("ExternalSessionID = %q, want conv-cli-1", scoped.ExternalSessionID)
	}
	if scoped.StartCursor != "line:3" || len(scoped.Turns) != 3 {
		t.Fatalf("scoped = start:%q turns:%d, want start:line:3 turns:3", scoped.StartCursor, len(scoped.Turns))
	}
	if !strings.Contains(scoped.Turns[0].Content, "Prompt on upgrade") {
		t.Fatalf("first turn = %q, want Prompt on upgrade", scoped.Turns[0].Content)
	}
}

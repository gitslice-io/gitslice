package transcripts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtractFromReaderFormatsAndRedaction(t *testing.T) {
	wsRoot := t.TempDir()

	// 1. JSON array of turns with secret redaction and path normalization.
	jsonArray := `[
		{"role":"user","content":"Fix the cache key in ` + filepath.Join(wsRoot, "src/cache.go") + `"},
		{"role":"assistant","model":"claude-sonnet-4","content":"Done. Never leak gsk_1234567890abcdef1234567890abcdef.","usage":{"input_tokens":100,"output_tokens":50}}
	]`
	out, err := ExtractFromReader(strings.NewReader(jsonArray), ReaderExtractOptions{
		WorkspaceRoot: wsRoot,
		Harness:       "agy",
		Mode:          "messages",
	})
	if err != nil {
		t.Fatalf("ExtractFromReader(json array): %v", err)
	}
	if out.Harness != HarnessAGY || len(out.Turns) != 2 {
		t.Fatalf("unexpected slice: harness=%q turns=%d", out.Harness, len(out.Turns))
	}
	if out.InputTokens != 100 || out.OutputTokens != 50 {
		t.Fatalf("tokens = (%d, %d), want (100, 50)", out.InputTokens, out.OutputTokens)
	}
	if strings.Contains(out.Turns[1].Content, "gsk_1234567890abcdef1234567890abcdef") {
		t.Fatalf("expected secret to be redacted in turn content: %q", out.Turns[1].Content)
	}

	// 2. JSONL lines.
	jsonl := "{\"role\":\"user\",\"content\":\"hello\"}\n{\"role\":\"assistant\",\"model\":\"gemini-2.5-pro\",\"content\":\"hi\"}\n"
	outJSONL, err := ExtractFromReader(strings.NewReader(jsonl), ReaderExtractOptions{WorkspaceRoot: wsRoot})
	if err != nil {
		t.Fatalf("ExtractFromReader(jsonl): %v", err)
	}
	if outJSONL.Harness != "custom" || len(outJSONL.Turns) != 2 || len(outJSONL.Models) != 1 || outJSONL.Models[0] != "gemini-2.5-pro" {
		t.Fatalf("unexpected jsonl slice: %+v", outJSONL)
	}

	// 3. Plain Markdown summary fallback.
	md := "## Summary\nFixed stacked cache key mismatch and added tests.\n"
	outMD, err := ExtractFromReader(strings.NewReader(md), ReaderExtractOptions{WorkspaceRoot: wsRoot})
	if err != nil {
		t.Fatalf("ExtractFromReader(markdown): %v", err)
	}
	if len(outMD.Turns) != 1 || outMD.Turns[0].Role != "assistant" || !strings.Contains(outMD.Turns[0].Content, "Fixed stacked cache key") {
		t.Fatalf("unexpected markdown slice: %+v", outMD)
	}

	// 4. Empty input fails cleanly.
	if _, err := ExtractFromReader(strings.NewReader("   \n\t "), ReaderExtractOptions{}); err == nil {
		t.Fatal("expected error for empty stdin input")
	}
}

func TestExtractScopedSliceGenericEnvFallbacks(t *testing.T) {
	wsRoot := t.TempDir()
	transcriptPath := filepath.Join(t.TempDir(), "session.jsonl")
	body := `{"role":"user","content":"Update foo.go"}` + "\n" +
		`{"role":"assistant","model":"gemini-2.5-pro","content":"Updated foo.go"}` + "\n"
	if err := os.WriteFile(transcriptPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GS_TRANSCRIPT_PATH", transcriptPath)
	t.Setenv("GS_CONVERSATION_HARNESS", "agy")

	scoped, err := ExtractScopedSlice(ExtractOptions{
		WorkspaceRoot: wsRoot,
		CWD:           wsRoot,
		HomeDir:       t.TempDir(),
	})
	if err != nil {
		t.Fatalf("ExtractScopedSlice with GS_TRANSCRIPT_PATH: %v", err)
	}
	if scoped.Harness != HarnessAGY || len(scoped.Turns) != 2 {
		t.Fatalf("unexpected scoped slice: harness=%q turns=%d", scoped.Harness, len(scoped.Turns))
	}
}

func TestMarkNoTranscriptWarnedDeduplicatesAndResetsOnAttach(t *testing.T) {
	wsRoot := t.TempDir()
	if !MarkNoTranscriptWarned(wsRoot) {
		t.Fatal("expected first MarkNoTranscriptWarned to return true")
	}
	if MarkNoTranscriptWarned(wsRoot) {
		t.Fatal("expected second MarkNoTranscriptWarned to return false")
	}

	// Advancing an attached session floor clears the warned flag.
	if err := AdvanceWorkspaceFloor(wsRoot, HarnessAGY, "sess_1", "/tmp/transcript.jsonl", &CursorPoint{EventID: "ev1", Line: 2}); err != nil {
		t.Fatalf("AdvanceWorkspaceFloor: %v", err)
	}
	if !MarkNoTranscriptWarned(wsRoot) {
		t.Fatal("expected MarkNoTranscriptWarned to return true again after session floor advance")
	}
}

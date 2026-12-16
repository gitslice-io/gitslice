package transcripts

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenJSONLLinesFromFloorSkipsHistoricalLinesBeforeUnmarshal(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "session.jsonl")
	var b strings.Builder
	for i := 1; i <= 500; i++ {
		fmt.Fprintf(&b, `{"uuid":"ev-%04d","type":"user","message":{"role":"user","content":"historical turn %d"}}`+"\n", i, i)
	}
	fmt.Fprintf(&b, `{"uuid":"ev-floor","type":"assistant","message":{"role":"assistant","content":"floor turn"}}`+"\n")
	fmt.Fprintf(&b, `{"uuid":"ev-new-1","type":"user","message":{"role":"user","content":"new user turn"}}`+"\n")
	fmt.Fprintf(&b, `{"uuid":"ev-new-2","type":"assistant","message":{"role":"assistant","content":"new assistant turn"}}`+"\n")
	if err := os.WriteFile(logPath, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	var parsedLines []int
	err := openJSONLLinesFromFloor(logPath, &CursorPoint{EventID: "ev-floor"}, func(lineNum int, raw []byte) error {
		parsedLines = append(parsedLines, lineNum)
		return nil
	})
	if err != nil {
		t.Fatalf("openJSONLLinesFromFloor: %v", err)
	}
	// Must only invoke callback for floor line (501) and subsequent lines (502, 503).
	if len(parsedLines) != 3 || parsedLines[0] != 501 || parsedLines[1] != 502 || parsedLines[2] != 503 {
		t.Fatalf("parsedLines = %v, want [501 502 503]", parsedLines)
	}
}

func TestExtractScopedSliceWithFloorFastScan(t *testing.T) {
	wsDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "claude.jsonl")

	var b strings.Builder
	for i := 1; i <= 200; i++ {
		fmt.Fprintf(&b, `{"uuid":"old-%04d","sessionId":"sess-fast","type":"user","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"old prompt %d"}}`+"\n", i, i)
	}
	fmt.Fprintf(&b, `{"uuid":"floor-ev","sessionId":"sess-fast","type":"assistant","timestamp":"2026-01-01T01:00:00Z","message":{"role":"assistant","content":"done with old feature"}}`+"\n")
	fmt.Fprintf(&b, `{"uuid":"new-user","sessionId":"sess-fast","type":"user","timestamp":"2026-01-01T02:00:00Z","message":{"role":"user","content":"implement new feature in main.go"}}`+"\n")
	fmt.Fprintf(&b, `{"uuid":"new-asst","sessionId":"sess-fast","type":"assistant","timestamp":"2026-01-01T02:00:05Z","message":{"id":"msg-2","role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"updated main.go"}]}}`+"\n")
	if err := os.WriteFile(logPath, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	wc := &WorkspaceCursors{
		Version:          1,
		ActiveSessionKey: sessionKey(HarnessClaude, "sess-fast"),
		Sessions: map[string]*SessionCursor{
			sessionKey(HarnessClaude, "sess-fast"): {
				Harness:        HarnessClaude,
				SessionID:      "sess-fast",
				TranscriptPath: logPath,
				Floor:          &CursorPoint{EventID: "floor-ev", Line: 201},
			},
		},
	}
	if err := SaveWorkspaceCursors(wsDir, wc); err != nil {
		t.Fatal(err)
	}

	slice, err := ExtractScopedSlice(ExtractOptions{
		WorkspaceRoot:  wsDir,
		Harness:        HarnessClaude,
		TranscriptPath: logPath,
		AffectedPaths:  []string{"/acme/app/main.go"},
	})
	if err != nil {
		t.Fatalf("ExtractScopedSlice: %v", err)
	}
	if len(slice.Turns) != 2 {
		t.Fatalf("len(Turns) = %d, want 2 (%+v)", len(slice.Turns), slice.Turns)
	}
	if slice.Turns[0].EventID != "new-user" || slice.Turns[1].EventID != "new-asst" {
		t.Fatalf("unexpected turns: %+v", slice.Turns)
	}
}

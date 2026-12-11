package transcripts

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const cursorRelPath = ".gs/transcript_cursor.json"

// CursorPoint marks a specific position within a harness transcript.
type CursorPoint struct {
	EventID   string `json:"event_id,omitempty"`
	Line      int    `json:"line,omitempty"`
	Timestamp string `json:"timestamp,omitempty"`
}

func (c *CursorPoint) isEmpty() bool {
	return c == nil || (c.EventID == "" && c.Line <= 0 && c.Timestamp == "")
}

// SessionCursor tracks the workspace-scoped watermarks for one external
// harness session so multi-feature sessions only attach turns for the active
// changeset/patchset.
type SessionCursor struct {
	Harness        string `json:"harness"`
	HarnessVersion string `json:"harness_version,omitempty"`
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path,omitempty"`
	UpdatedAt      string `json:"updated_at"`
	// Floor is advanced whenever a changeset/patchset is created, modified,
	// submitted, or attached — preventing previous features in the same session
	// from ever being re-attached.
	Floor *CursorPoint `json:"floor,omitempty"`
	// LatestPrompt records the most recent user prompt boundary seen by hooks.
	LatestPrompt *CursorPoint `json:"latest_prompt,omitempty"`
	// ChangesetStart is pinned to LatestPrompt on the first file mutation inside
	// this workspace after Floor, strictly excluding unrelated Q&A turns.
	ChangesetStart *CursorPoint `json:"changeset_start,omitempty"`
}

// WorkspaceCursors is persisted under <wsRoot>/.gs/transcript_cursor.json.
type WorkspaceCursors struct {
	Version            int                       `json:"version"`
	ActiveSessionKey   string                    `json:"active_session_key,omitempty"`
	WarnedNoTranscript bool                      `json:"warned_no_transcript,omitempty"`
	Sessions           map[string]*SessionCursor `json:"sessions,omitempty"`
}

func sessionKey(harness, sessionID string) string {
	h := NormalizeHarness(harness)
	if sessionID == "" {
		return h + ":default"
	}
	return h + ":" + sessionID
}

// LoadWorkspaceCursors reads <wsRoot>/.gs/transcript_cursor.json, returning an
// initialized empty state when the file does not yet exist.
func LoadWorkspaceCursors(wsRoot string) (*WorkspaceCursors, error) {
	p := filepath.Join(wsRoot, filepath.FromSlash(cursorRelPath))
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return &WorkspaceCursors{Version: 1, Sessions: map[string]*SessionCursor{}}, nil
		}
		return nil, err
	}
	var wc WorkspaceCursors
	if err := json.Unmarshal(data, &wc); err != nil {
		return &WorkspaceCursors{Version: 1, Sessions: map[string]*SessionCursor{}}, nil
	}
	if wc.Sessions == nil {
		wc.Sessions = map[string]*SessionCursor{}
	}
	if wc.Version == 0 {
		wc.Version = 1
	}
	return &wc, nil
}

// SaveWorkspaceCursors atomically writes <wsRoot>/.gs/transcript_cursor.json.
func SaveWorkspaceCursors(wsRoot string, wc *WorkspaceCursors) error {
	if wc == nil || wsRoot == "" {
		return nil
	}
	wc.Version = 1
	p := filepath.Join(wsRoot, filepath.FromSlash(cursorRelPath))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(wc, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, encoded, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// ActiveSession returns the most recently updated session cursor for wsRoot.
func (wc *WorkspaceCursors) ActiveSession() *SessionCursor {
	if wc == nil || len(wc.Sessions) == 0 {
		return nil
	}
	if wc.ActiveSessionKey != "" {
		if sc := wc.Sessions[wc.ActiveSessionKey]; sc != nil {
			return sc
		}
	}
	var best *SessionCursor
	for _, sc := range wc.Sessions {
		if sc == nil {
			continue
		}
		if best == nil || sc.UpdatedAt > best.UpdatedAt {
			best = sc
		}
	}
	return best
}

// FindSession looks up a cursor by harness and session ID (or transcript path).
func (wc *WorkspaceCursors) FindSession(harness, sessionID, transcriptPath string) *SessionCursor {
	if wc == nil {
		return nil
	}
	h := NormalizeHarness(harness)
	if sessionID != "" {
		if sc := wc.Sessions[sessionKey(h, sessionID)]; sc != nil {
			return sc
		}
	}
	if transcriptPath != "" {
		clean := filepath.Clean(transcriptPath)
		for _, sc := range wc.Sessions {
			if sc != nil && sc.TranscriptPath != "" && filepath.Clean(sc.TranscriptPath) == clean {
				return sc
			}
		}
	}
	return nil
}

// HookPayload is the normalized subset of fields sent on stdin by Claude Code,
// Codex CLI, Cursor, OpenCode, and Antigravity lifecycle hooks.
type HookPayload struct {
	SessionID      string         `json:"session_id"`
	ConversationID string         `json:"conversation_id"`
	ThreadID       string         `json:"thread_id"`
	TranscriptPath string         `json:"transcript_path"`
	CWD            string         `json:"cwd"`
	Version        string         `json:"version"`
	ToolName       string         `json:"tool_name"`
	ToolInput      map[string]any `json:"tool_input"`
	FilePath       string         `json:"file_path"`
	EventID        string         `json:"event_id"`
	HookEventName  string         `json:"hook_event_name"`
}

// RecordHookEvent updates <wsRoot>/.gs/transcript_cursor.json from a single
// harness lifecycle hook event. It runs purely locally in a few milliseconds
// and never fails the caller on missing optional fields.
func RecordHookEvent(wsRoot, harness, eventName string, rawPayload []byte) error {
	if wsRoot == "" {
		return nil
	}
	h := NormalizeHarness(harness)
	if h == "" {
		return nil
	}
	var payload HookPayload
	if len(strings.TrimSpace(string(rawPayload))) > 0 {
		_ = json.Unmarshal(rawPayload, &payload)
	}
	sessionID := firstNonEmpty(payload.SessionID, payload.ConversationID, payload.ThreadID)
	if sessionID == "" && payload.TranscriptPath != "" {
		sessionID = strings.TrimSuffix(filepath.Base(payload.TranscriptPath), filepath.Ext(payload.TranscriptPath))
	}
	if sessionID == "" {
		return nil
	}

	wc, err := LoadWorkspaceCursors(wsRoot)
	if err != nil {
		return err
	}
	key := sessionKey(h, sessionID)
	sc := wc.Sessions[key]
	if sc == nil {
		sc = &SessionCursor{
			Harness:   h,
			SessionID: sessionID,
		}
		wc.Sessions[key] = sc
	}
	if payload.TranscriptPath != "" {
		sc.TranscriptPath = payload.TranscriptPath
	}
	if payload.Version != "" {
		sc.HarnessVersion = payload.Version
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	sc.UpdatedAt = now
	wc.ActiveSessionKey = key

	curLine, curEventID := currentTranscriptTail(sc.TranscriptPath)
	if payload.EventID != "" {
		curEventID = payload.EventID
	}
	pt := &CursorPoint{
		EventID:   curEventID,
		Line:      curLine,
		Timestamp: now,
	}

	ev := strings.ToLower(strings.TrimSpace(firstNonEmpty(eventName, payload.HookEventName)))
	ev = strings.ReplaceAll(ev, "-", "_")
	switch ev {
	case "sessionstart", "session_start", "session.start":
		if sc.Floor.isEmpty() && (curLine > 0 || curEventID != "") {
			sc.Floor = pt
		}
	case "userpromptsubmit", "user_prompt_submit", "beforesubmitprompt", "prompt":
		sc.LatestPrompt = pt
	case "posttooluse", "post_tool_use", "afterfileedit", "after_file_edit", "file_edit", "edit":
		editedPath := extractHookFilePath(payload)
		isEdit := ev == "afterfileedit" || ev == "after_file_edit" || ev == "file_edit" || ev == "edit" || isWriteToolName(payload.ToolName)
		if isEdit && (editedPath == "" || pathUnderRoot(editedPath, wsRoot)) {
			if sc.ChangesetStart.isEmpty() {
				if !sc.LatestPrompt.isEmpty() {
					cp := *sc.LatestPrompt
					sc.ChangesetStart = &cp
				} else {
					sc.ChangesetStart = pt
				}
			}
		}
	case "stop", "sessionend", "session_end":
	}

	return SaveWorkspaceCursors(wsRoot, wc)
}

// AdvanceWorkspaceFloor marks all turns up to the given point (or current
// transcript tail when point is empty) as consumed by a completed changeset or
// patchset, clearing ChangesetStart so the next feature starts fresh.
func AdvanceWorkspaceFloor(wsRoot, harness, sessionID, transcriptPath string, pt *CursorPoint) error {
	if wsRoot == "" {
		return nil
	}
	wc, err := LoadWorkspaceCursors(wsRoot)
	if err != nil {
		return err
	}
	sc := wc.FindSession(harness, sessionID, transcriptPath)
	if sc == nil && harness != "" && (sessionID != "" || transcriptPath != "") {
		if sessionID == "" {
			sessionID = strings.TrimSuffix(filepath.Base(transcriptPath), filepath.Ext(transcriptPath))
		}
		key := sessionKey(harness, sessionID)
		sc = &SessionCursor{
			Harness:        NormalizeHarness(harness),
			SessionID:      sessionID,
			TranscriptPath: transcriptPath,
		}
		wc.Sessions[key] = sc
		wc.ActiveSessionKey = key
	}
	if sc == nil {
		sc = wc.ActiveSession()
	}
	if sc == nil {
		return nil
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if pt.isEmpty() {
		line, evID := currentTranscriptTail(sc.TranscriptPath)
		pt = &CursorPoint{EventID: evID, Line: line, Timestamp: now}
	}
	sc.Floor = pt
	sc.ChangesetStart = nil
	sc.UpdatedAt = now
	if harness != "" || sessionID != "" || transcriptPath != "" {
		wc.WarnedNoTranscript = false
	}
	return SaveWorkspaceCursors(wsRoot, wc)
}

// MarkNoTranscriptWarned records that the workspace has already emitted a
// missing-transcript warning under global attach_conversation config. It
// returns true the first time (caller should warn) and false on subsequent
// calls until a conversation is successfully attached.
func MarkNoTranscriptWarned(wsRoot string) bool {
	if strings.TrimSpace(wsRoot) == "" {
		return true
	}
	wc, err := LoadWorkspaceCursors(wsRoot)
	if err != nil {
		return true
	}
	if wc.WarnedNoTranscript {
		return false
	}
	wc.WarnedNoTranscript = true
	_ = SaveWorkspaceCursors(wsRoot, wc)
	return true
}

func extractHookFilePath(p HookPayload) string {
	if p.FilePath != "" {
		return p.FilePath
	}
	if p.ToolInput == nil {
		return ""
	}
	for _, key := range []string{"file_path", "path", "Path", "TargetFile", "target_file", "filename"} {
		if v, ok := p.ToolInput[key].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// currentTranscriptTail counts lines and extracts the last event UUID/ID from
// a JSONL transcript file without reading large payloads into memory.
func currentTranscriptTail(path string) (int, string) {
	if strings.TrimSpace(path) == "" {
		return 0, ""
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, ""
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	lines := 0
	lastID := ""
	for scanner.Scan() {
		lines++
		raw := strings.TrimSpace(scanner.Text())
		if raw == "" || raw[0] != '{' {
			continue
		}
		var header struct {
			UUID    string `json:"uuid"`
			ID      string `json:"id"`
			EventID string `json:"event_id"`
		}
		if json.Unmarshal([]byte(raw), &header) == nil {
			if id := firstNonEmpty(header.UUID, header.EventID, header.ID); id != "" {
				lastID = id
			}
		}
	}
	return lines, lastID
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

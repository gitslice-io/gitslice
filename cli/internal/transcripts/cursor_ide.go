package transcripts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

func discoverCursorTranscript(wsRoot, cwd, homeDir string) (string, bool) {
	if envPath := strings.TrimSpace(os.Getenv("CURSOR_TRANSCRIPT_PATH")); envPath != "" {
		return envPath, true
	}
	if homeDir == "" {
		return "", false
	}
	projectsRoot := filepath.Join(homeDir, ".cursor", "projects")
	sessionID := strings.TrimSpace(os.Getenv("CURSOR_SESSION_ID"))

	var dirs []string
	seen := map[string]bool{}
	addDir := func(p string) {
		if p == "" {
			return
		}
		// Cursor encodes project folders similarly to Claude (strip leading / and replace / with -).
		encoded := strings.TrimPrefix(encodeClaudeProjectDir(p), "-")
		for _, candidate := range []string{
			filepath.Join(projectsRoot, encoded, "agent-transcripts"),
			filepath.Join(projectsRoot, "-"+encoded, "agent-transcripts"),
		} {
			if !seen[candidate] {
				seen[candidate] = true
				dirs = append(dirs, candidate)
			}
		}
	}
	addDir(cwd)
	addDir(wsRoot)

	if sessionID != "" {
		for _, d := range dirs {
			for _, candidate := range []string{
				filepath.Join(d, sessionID+".jsonl"),
				filepath.Join(d, sessionID, sessionID+".jsonl"),
			} {
				if _, err := os.Stat(candidate); err == nil {
					return candidate, true
				}
			}
		}
	}
	best := newestMatchingFile(dirs, func(name, _ string) bool {
		return strings.HasSuffix(name, ".jsonl")
	})
	return best, best != "" && sessionID != ""
}

func parseCursorTranscript(path string) (*SessionTranscript, error) {
	return parseCursorTranscriptWithFloor(path, nil)
}

func parseCursorTranscriptWithFloor(path string, floor *CursorPoint) (*SessionTranscript, error) {
	session := &SessionTranscript{
		Harness:        HarnessCursor,
		TranscriptPath: path,
	}
	activeModel := ""

	err := openJSONLLinesFromFloor(path, floor, func(lineNum int, raw []byte) error {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil
		}
		if v := stringField(m, "cursorVersion", "cursor_version", "version"); v != "" {
			session.HarnessVersion = v
		}
		if sid := stringField(m, "sessionId", "session_id"); sid != "" && session.ExternalSessionID == "" {
			session.ExternalSessionID = sid
		}
		if c := stringField(m, "cwd"); c != "" && session.CWD == "" {
			session.CWD = c
		}
		if model := stringField(m, "model", "modelName", "model_name"); model != "" {
			activeModel = model
		}

		// Handle either flat {role, content, ...} or nested {message: {role, content, model, ...}}.
		msgObj := m
		if nested, ok := m["message"].(map[string]any); ok {
			msgObj = nested
		}
		role := strings.ToLower(firstNonEmpty(stringField(msgObj, "role"), stringField(m, "role", "type")))
		if role != "user" && role != "assistant" {
			return nil
		}
		text, thinking, calls := extractTextFromContent(msgObj["content"])
		if text == "" {
			text = stringField(msgObj, "text", "prompt")
		}
		if thinking == "" {
			thinking = stringField(msgObj, "thinking", "thought")
		}
		if rawCalls, ok := msgObj["toolCalls"].([]any); ok {
			calls = append(calls, parseGenericToolCalls(rawCalls)...)
		}
		if rawCalls, ok := msgObj["tool_calls"].([]any); ok {
			calls = append(calls, parseGenericToolCalls(rawCalls)...)
		}
		if text == "" && thinking == "" && len(calls) == 0 {
			return nil
		}

		model := ""
		if role == "assistant" {
			model = firstNonEmpty(stringField(msgObj, "model", "modelName", "model_name"), activeModel)
		}
		var inTok, outTok int64
		if usage, ok := msgObj["usage"].(map[string]any); ok {
			inTok = int64Field(usage, "input_tokens", "inputTokens", "prompt_tokens")
			outTok = int64Field(usage, "output_tokens", "outputTokens", "completion_tokens")
		}

		session.Turns = append(session.Turns, Turn{
			EventID:      firstNonEmpty(stringField(m, "uuid", "id", "event_id"), stringField(msgObj, "id")),
			LineOffset:   lineNum,
			Role:         role,
			Timestamp:    firstNonEmpty(stringField(m, "timestamp", "createdAt"), stringField(msgObj, "timestamp")),
			Model:        model,
			Provider:     inferProvider(model),
			Content:      text,
			Thinking:     thinking,
			ToolCalls:    calls,
			InputTokens:  inTok,
			OutputTokens: outTok,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if session.ExternalSessionID == "" {
		session.ExternalSessionID = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	return session, nil
}

func parseGenericToolCalls(raw []any) []ToolCall {
	var out []ToolCall
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name := stringField(m, "name", "tool", "tool_name")
		if fn, ok := m["function"].(map[string]any); ok && name == "" {
			name = stringField(fn, "name")
		}
		if name == "" {
			continue
		}
		var input map[string]any
		if in, ok := m["input"].(map[string]any); ok {
			input = in
		} else if args, ok := m["arguments"].(map[string]any); ok {
			input = args
		} else if argStr, ok := m["arguments"].(string); ok {
			_ = json.Unmarshal([]byte(argStr), &input)
		} else if args, ok := m["args"].(map[string]any); ok {
			input = args
		} else if argStr, ok := m["args"].(string); ok {
			_ = json.Unmarshal([]byte(argStr), &input)
		} else if fn, ok := m["function"].(map[string]any); ok {
			if argStr, ok := fn["arguments"].(string); ok {
				_ = json.Unmarshal([]byte(argStr), &input)
			}
		}
		toolPath := firstNonEmpty(stringField(m, "path", "file_path"), extractToolInputPath(input))
		out = append(out, ToolCall{
			Name:    name,
			Path:    toolPath,
			Summary: firstNonEmpty(stringField(m, "summary"), summarizeToolInput(name, input)),
			Output:  stringField(m, "output", "result"),
			IsWrite: isWriteToolName(name),
		})
	}
	return out
}

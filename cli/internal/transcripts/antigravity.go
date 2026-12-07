package transcripts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

func discoverAntigravityTranscript(wsRoot, cwd, homeDir string) (string, bool) {
	if envPath := strings.TrimSpace(firstNonEmpty(os.Getenv("AGY_TRANSCRIPT_PATH"), os.Getenv("ANTIGRAVITY_TRANSCRIPT_PATH"))); envPath != "" {
		return envPath, true
	}
	if homeDir == "" {
		return "", false
	}
	var brainRoots []string
	if appData := strings.TrimSpace(os.Getenv("AGY_APP_DATA_DIR")); appData != "" {
		brainRoots = []string{filepath.Join(appData, "brain")}
	} else {
		brainRoots = []string{
			filepath.Join(homeDir, ".gemini", "antigravity-cli", "brain"),
			filepath.Join(homeDir, ".gemini", "antigravity", "brain"),
		}
	}
	convID := strings.TrimSpace(firstNonEmpty(os.Getenv("AGY_CONVERSATION_ID"), os.Getenv("ANTIGRAVITY_CONVERSATION_ID")))
	if convID != "" {
		for _, brainRoot := range brainRoots {
			candidate := filepath.Join(brainRoot, convID, ".system_generated", "logs", "transcript.jsonl")
			if _, err := os.Stat(candidate); err == nil {
				return candidate, true
			}
		}
	}
	var bestPath string
	var bestMod int64
	for _, brainRoot := range brainRoots {
		entries, err := os.ReadDir(brainRoot)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			candidate := filepath.Join(brainRoot, entry.Name(), ".system_generated", "logs", "transcript.jsonl")
			info, statErr := os.Stat(candidate)
			if statErr != nil || info.IsDir() {
				continue
			}
			mt := info.ModTime().UnixNano()
			if bestPath != "" && mt <= bestMod {
				continue
			}
			if agyTranscriptMentionsWorkspace(candidate, wsRoot, cwd) {
				bestPath = candidate
				bestMod = mt
			}
		}
	}
	return bestPath, false
}

func agyTranscriptMentionsWorkspace(path, wsRoot, cwd string) bool {
	if wsRoot == "" && cwd == "" {
		return false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	s := string(raw)
	if wsRoot != "" && strings.Contains(s, filepath.ToSlash(filepath.Clean(wsRoot))) {
		return true
	}
	if cwd != "" && strings.Contains(s, filepath.ToSlash(filepath.Clean(cwd))) {
		return true
	}
	return false
}

func parseAntigravityTranscript(path string) (*SessionTranscript, error) {
	session := &SessionTranscript{
		Harness:        HarnessAGY,
		TranscriptPath: path,
	}
	// Derive conversation ID from .../<conversation-id>/.system_generated/logs/transcript.jsonl.
	parts := strings.Split(filepath.ToSlash(path), "/")
	for i := len(parts) - 1; i >= 1; i-- {
		if parts[i] == ".system_generated" {
			session.ExternalSessionID = parts[i-1]
			break
		}
	}

	activeModel := ""
	err := openJSONLLines(path, func(lineNum int, raw []byte) error {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil
		}
		if v := stringField(m, "harness_version", "agy_version", "version"); v != "" {
			session.HarnessVersion = v
		}
		if sid := stringField(m, "conversation_id", "conversationId", "session_id"); sid != "" && session.ExternalSessionID == "" {
			session.ExternalSessionID = sid
		}
		if model := stringField(m, "model", "model_name", "modelName"); model != "" {
			activeModel = model
		}

		role := strings.ToLower(firstNonEmpty(stringField(m, "role", "author", "type")))
		switch role {
		case "user", "user_input", "user_request":
			role = "user"
		case "assistant", "model", "planner_response", "agent":
			role = "assistant"
		default:
			return nil
		}

		text := stringField(m, "content", "text", "response", "user_response", "message")
		thinking := stringField(m, "thought", "thinking", "reasoning")
		var calls []ToolCall
		if rawCalls, ok := m["tool_calls"].([]any); ok {
			calls = append(calls, parseGenericToolCalls(rawCalls)...)
		}
		if rawCalls, ok := m["toolCalls"].([]any); ok {
			calls = append(calls, parseGenericToolCalls(rawCalls)...)
		}
		if text == "" && thinking == "" && len(calls) == 0 {
			if c, th, tc := extractTextFromContent(m["content"]); c != "" || th != "" || len(tc) > 0 {
				text, thinking, calls = c, th, append(calls, tc...)
			}
		}
		if text == "" && thinking == "" && len(calls) == 0 {
			return nil
		}

		model := ""
		if role == "assistant" {
			model = firstNonEmpty(stringField(m, "model", "model_name", "modelName"), activeModel)
		}
		var inTok, outTok int64
		if usage, ok := m["usage"].(map[string]any); ok {
			inTok = int64Field(usage, "input_tokens", "prompt_tokens")
			outTok = int64Field(usage, "output_tokens", "completion_tokens")
		}

		session.Turns = append(session.Turns, Turn{
			EventID:      firstNonEmpty(stringField(m, "id", "step_id", "uuid", "event_id")),
			LineOffset:   lineNum,
			Role:         role,
			Timestamp:    stringField(m, "timestamp", "created_at"),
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

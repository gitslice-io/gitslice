package transcripts

import (
	"encoding/json"
	"io/fs"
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
	seenRoots := map[string]bool{}
	addBrainRoot := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		cleaned := filepath.Clean(dir)
		if !seenRoots[cleaned] {
			seenRoots[cleaned] = true
			brainRoots = append(brainRoots, cleaned)
		}
	}
	for _, envKey := range []string{"AGY_APP_DATA_DIR", "ANTIGRAVITY_APP_DATA_DIR", "JETSKI_APP_DATA_DIR"} {
		if appData := strings.TrimSpace(os.Getenv(envKey)); appData != "" {
			addBrainRoot(filepath.Join(appData, "brain"))
		}
	}
	addBrainRoot(filepath.Join(homeDir, ".gemini", "antigravity-cli", "brain"))
	addBrainRoot(filepath.Join(homeDir, ".gemini", "antigravity", "brain"))
	addBrainRoot(filepath.Join(homeDir, ".gemini", "jetski", "brain"))
	convID := strings.TrimSpace(firstNonEmpty(os.Getenv("AGY_CONVERSATION_ID"), os.Getenv("ANTIGRAVITY_CONVERSATION_ID")))
	if convID != "" {
		convRel := filepath.FromSlash(strings.Trim(convID, "/"))
		for _, brainRoot := range brainRoots {
			candidate := filepath.Join(brainRoot, convRel, ".system_generated", "logs", "transcript.jsonl")
			if _, err := os.Stat(candidate); err == nil {
				return candidate, true
			}
		}
	}
	var bestPath string
	var bestMod int64
	for _, brainRoot := range brainRoots {
		if _, err := os.Stat(brainRoot); err != nil {
			continue
		}
		_ = filepath.WalkDir(brainRoot, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if d.IsDir() {
				switch d.Name() {
				case ".git", "node_modules", "scratch", "browser_sandbox":
					return filepath.SkipDir
				}
				return nil
			}
			if d.Name() != "transcript.jsonl" {
				return nil
			}
			slash := filepath.ToSlash(p)
			if !strings.HasSuffix(slash, "/.system_generated/logs/transcript.jsonl") {
				return nil
			}
			info, statErr := d.Info()
			if statErr != nil || info.IsDir() {
				return nil
			}
			mt := info.ModTime().UnixNano()
			if bestPath != "" && mt <= bestMod {
				return nil
			}
			if agyTranscriptMentionsWorkspace(p, wsRoot, cwd) {
				bestPath = p
				bestMod = mt
			}
			return nil
		})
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
	for _, target := range []string{wsRoot, cwd} {
		target = strings.TrimSpace(target)
		if target == "" {
			continue
		}
		cleaned := filepath.Clean(target)
		if strings.Contains(s, cleaned) || strings.Contains(s, filepath.ToSlash(cleaned)) {
			return true
		}
	}
	return false
}

func parseAntigravityTranscript(path string) (*SessionTranscript, error) {
	return parseAntigravityTranscriptWithFloor(path, nil)
}

func parseAntigravityTranscriptWithFloor(path string, floor *CursorPoint) (*SessionTranscript, error) {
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
	err := openJSONLLinesFromFloor(path, floor, func(lineNum int, raw []byte) error {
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

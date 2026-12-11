package transcripts

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

const maxStdinTranscriptBytes = 16 << 20

// ReaderExtractOptions configures attaching a conversation read from an
// io.Reader (such as `gs cs attach-conversation --from-stdin`).
type ReaderExtractOptions struct {
	WorkspaceRoot string
	Harness       string
	Mode          string // "messages" (default) or "full"
}

// ExtractFromReader parses a conversation transcript or summary from r,
// normalizes workspace paths, aggregates model/token metadata, and scrubs
// common secrets. Accepted formats:
//   - JSON object containing a "turns" array (optional harness/version/session)
//   - JSON array of turn objects (role/content/...)
//   - JSONL lines of turn objects
//   - Plain text or Markdown summary (wrapped as a single assistant turn)
func ExtractFromReader(r io.Reader, opts ReaderExtractOptions) (*ScopedSlice, error) {
	if r == nil {
		return nil, fmt.Errorf("no input provided on stdin")
	}
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = "messages"
	}
	if mode != "messages" && mode != "full" {
		return nil, fmt.Errorf("unsupported conversation mode %q (want messages or full)", mode)
	}

	raw, err := io.ReadAll(io.LimitReader(r, maxStdinTranscriptBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read conversation from stdin: %w", err)
	}
	if len(raw) > maxStdinTranscriptBytes {
		return nil, fmt.Errorf("conversation input exceeds %d MiB limit", maxStdinTranscriptBytes>>20)
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, fmt.Errorf("conversation input on stdin is empty")
	}

	preferredHarness := NormalizeHarness(firstNonEmpty(opts.Harness, os.Getenv("GS_CONVERSATION_HARNESS")))
	session := &SessionTranscript{
		Harness: preferredHarness,
	}

	parsedJSON := false
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		if ok := parseStructuredTranscriptBytes([]byte(trimmed), session); ok {
			parsedJSON = true
		}
	}
	if !parsedJSON {
		session.Turns = []Turn{{
			LineOffset: 1,
			Role:       "assistant",
			Content:    trimmed,
		}}
	}
	if len(session.Turns) == 0 {
		return nil, fmt.Errorf("no conversation turns found in stdin input")
	}
	if preferredHarness != "" {
		session.Harness = preferredHarness
	}
	if strings.TrimSpace(session.Harness) == "" {
		session.Harness = "custom"
	}

	return finalizeScopedSlice(session, session.Turns, mode, opts.WorkspaceRoot, "", "", len(session.Turns), ""), nil
}

func parseStructuredTranscriptBytes(data []byte, session *SessionTranscript) bool {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return false
	}

	// Case 1: Single JSON array of turn objects.
	if trimmed[0] == '[' {
		var items []map[string]any
		if err := json.Unmarshal(trimmed, &items); err == nil {
			activeModel := ""
			for i, item := range items {
				if turn, ok := parseGenericTurnMap(item, i+1, &activeModel, session); ok {
					session.Turns = append(session.Turns, turn)
				}
			}
			return len(session.Turns) > 0
		}
	}

	// Case 2: Single JSON object with "turns" array (or a single turn object).
	if trimmed[0] == '{' {
		var obj map[string]any
		if err := json.Unmarshal(trimmed, &obj); err == nil {
			if h := NormalizeHarness(stringField(obj, "harness")); h != "" && session.Harness == "" {
				session.Harness = h
			}
			if v := stringField(obj, "harness_version", "version"); v != "" && session.HarnessVersion == "" {
				session.HarnessVersion = v
			}
			if sid := stringField(obj, "external_session_id", "session_id", "conversation_id"); sid != "" && session.ExternalSessionID == "" {
				session.ExternalSessionID = sid
			}
			activeModel := stringField(obj, "model", "model_name", "modelName")
			if rawTurns, ok := obj["turns"].([]any); ok {
				for i, item := range rawTurns {
					if m, ok := item.(map[string]any); ok {
						if turn, ok := parseGenericTurnMap(m, i+1, &activeModel, session); ok {
							session.Turns = append(session.Turns, turn)
						}
					}
				}
				return len(session.Turns) > 0
			}
			if turn, ok := parseGenericTurnMap(obj, 1, &activeModel, session); ok {
				session.Turns = append(session.Turns, turn)
				return true
			}
			return false
		}
	}

	// Case 3: JSONL (one JSON object per non-empty line).
	scanner := bufio.NewScanner(bytes.NewReader(trimmed))
	scanner.Buffer(make([]byte, 64*1024), maxStdinTranscriptBytes)
	activeModel := ""
	lineNum := 0
	parsedLines := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if line[0] != '{' {
			return false
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			return false
		}
		parsedLines++
		if turn, ok := parseGenericTurnMap(m, lineNum, &activeModel, session); ok {
			session.Turns = append(session.Turns, turn)
		}
	}
	return parsedLines > 0 && len(session.Turns) > 0
}

func parseGenericTurnMap(m map[string]any, lineNum int, activeModel *string, session *SessionTranscript) (Turn, bool) {
	if h := NormalizeHarness(stringField(m, "harness")); h != "" && session.Harness == "" {
		session.Harness = h
	}
	if v := stringField(m, "harness_version", "agy_version", "version"); v != "" && session.HarnessVersion == "" {
		session.HarnessVersion = v
	}
	if sid := stringField(m, "external_session_id", "conversation_id", "conversationId", "session_id"); sid != "" && session.ExternalSessionID == "" {
		session.ExternalSessionID = sid
	}
	if model := stringField(m, "model", "model_name", "modelName"); model != "" && activeModel != nil {
		*activeModel = model
	}

	role := strings.ToLower(firstNonEmpty(stringField(m, "role", "author", "type")))
	switch role {
	case "user", "user_input", "user_request", "human":
		role = "user"
	case "assistant", "model", "planner_response", "agent":
		role = "assistant"
	case "system":
		role = "system"
	default:
		return Turn{}, false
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
		return Turn{}, false
	}

	model := ""
	if role == "assistant" {
		fallbackModel := ""
		if activeModel != nil {
			fallbackModel = *activeModel
		}
		model = firstNonEmpty(stringField(m, "model", "model_name", "modelName"), fallbackModel)
	}
	inTok := int64Field(m, "input_tokens", "prompt_tokens")
	outTok := int64Field(m, "output_tokens", "completion_tokens")
	if usage, ok := m["usage"].(map[string]any); ok {
		if inTok == 0 {
			inTok = int64Field(usage, "input_tokens", "prompt_tokens")
		}
		if outTok == 0 {
			outTok = int64Field(usage, "output_tokens", "completion_tokens")
		}
	}

	return Turn{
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
	}, true
}

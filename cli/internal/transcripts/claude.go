package transcripts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// encodeClaudeProjectDir mirrors Claude Code's ~/.claude/projects/<encoded>
// directory naming (replacing path separators and underscores with '-').
func encodeClaudeProjectDir(dir string) string {
	cleaned := filepath.Clean(dir)
	r := strings.NewReplacer("/", "-", "\\", "-", "_", "-")
	return r.Replace(cleaned)
}

func discoverClaudeTranscript(wsRoot, cwd, homeDir string) (string, bool) {
	if envPath := strings.TrimSpace(os.Getenv("CLAUDE_TRANSCRIPT_PATH")); envPath != "" {
		return envPath, true
	}
	if homeDir == "" {
		return "", false
	}
	projectsRoot := filepath.Join(homeDir, ".claude", "projects")
	sessionID := strings.TrimSpace(os.Getenv("CLAUDE_SESSION_ID"))

	var dirs []string
	seen := map[string]bool{}
	addDir := func(p string) {
		for _, variant := range canonicalPathVariants(p) {
			encoded := filepath.Join(projectsRoot, encodeClaudeProjectDir(variant))
			if !seen[encoded] {
				seen[encoded] = true
				dirs = append(dirs, encoded)
			}
		}
	}
	addDir(cwd)
	addDir(wsRoot)

	if sessionID != "" {
		for _, d := range dirs {
			candidate := filepath.Join(d, sessionID+".jsonl")
			if _, err := os.Stat(candidate); err == nil {
				return candidate, true
			}
		}
	}
	best := newestMatchingFile(dirs, func(name, _ string) bool {
		return strings.HasSuffix(name, ".jsonl") && !strings.HasPrefix(name, "agent-")
	})
	return best, best != "" && sessionID != ""
}

type claudeLine struct {
	Type        string `json:"type"`
	UUID        string `json:"uuid"`
	SessionID   string `json:"sessionId"`
	Version     string `json:"version"`
	CWD         string `json:"cwd"`
	Timestamp   string `json:"timestamp"`
	IsMeta      bool   `json:"isMeta"`
	IsSidechain bool   `json:"isSidechain"`
	Message     struct {
		ID      string `json:"id"`
		Role    string `json:"role"`
		Model   string `json:"model"`
		Content any    `json:"content"`
		Usage   struct {
			InputTokens              int64 `json:"input_tokens"`
			OutputTokens             int64 `json:"output_tokens"`
			CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

func parseClaudeTranscript(path string) (*SessionTranscript, error) {
	return parseClaudeTranscriptWithFloor(path, nil)
}

func parseClaudeTranscriptWithFloor(path string, floor *CursorPoint) (*SessionTranscript, error) {
	session := &SessionTranscript{
		Harness:        HarnessClaude,
		TranscriptPath: path,
	}
	// Claude Code writes multiple JSONL lines per assistant message (e.g.
	// thinking block, text block, tool_use blocks) sharing message.id.
	// Coalesce them into a single clean Turn preserving per-reply model & usage.
	msgIdxByID := map[string]int{}
	toolIdxByUseID := map[string][2]int{} // tool_use_id -> [turnIdx, callIdx]

	err := openJSONLLinesFromFloor(path, floor, func(lineNum int, raw []byte) error {
		var entry claudeLine
		if err := json.Unmarshal(raw, &entry); err != nil {
			return nil
		}
		if entry.Version != "" {
			session.HarnessVersion = entry.Version
		}
		if entry.SessionID != "" && session.ExternalSessionID == "" {
			session.ExternalSessionID = entry.SessionID
		}
		if entry.CWD != "" && session.CWD == "" {
			session.CWD = entry.CWD
		}
		if entry.IsMeta || entry.IsSidechain {
			return nil
		}

		role := strings.ToLower(firstNonEmpty(entry.Message.Role, entry.Type))
		switch role {
		case "user":
			// Attach tool_result outputs back to their originating ToolCall;
			// skip pure tool_result user wrapper lines from user prompt list.
			if attachClaudeToolResults(entry.Message.Content, session.Turns, toolIdxByUseID) {
				return nil
			}
			text, _, _ := extractTextFromContent(entry.Message.Content)
			if strings.TrimSpace(text) == "" {
				return nil
			}
			session.Turns = append(session.Turns, Turn{
				EventID:    entry.UUID,
				LineOffset: lineNum,
				Role:       "user",
				Timestamp:  entry.Timestamp,
				Content:    text,
			})
		case "assistant":
			text, thinking, calls := extractClaudeAssistantBlocks(entry.Message.Content)
			if text == "" && thinking == "" && len(calls) == 0 {
				return nil
			}
			inTok := entry.Message.Usage.InputTokens + entry.Message.Usage.CacheReadInputTokens + entry.Message.Usage.CacheCreationInputTokens
			outTok := entry.Message.Usage.OutputTokens

			if entry.Message.ID != "" {
				if idx, exists := msgIdxByID[entry.Message.ID]; exists {
					t := &session.Turns[idx]
					t.Content = appendNonEmptyLine(t.Content, text)
					t.Thinking = appendNonEmptyLine(t.Thinking, thinking)
					if entry.Message.Model != "" {
						t.Model = entry.Message.Model
						t.Provider = inferProvider(entry.Message.Model)
					}
					if inTok > t.InputTokens {
						t.InputTokens = inTok
					}
					if outTok > t.OutputTokens {
						t.OutputTokens = outTok
					}
					if entry.UUID != "" {
						t.EventID = entry.UUID
					}
					t.LineOffset = lineNum
					for _, c := range calls {
						callIdx := len(t.ToolCalls)
						t.ToolCalls = append(t.ToolCalls, c.call)
						if c.useID != "" {
							toolIdxByUseID[c.useID] = [2]int{idx, callIdx}
						}
					}
					return nil
				}
			}

			turnIdx := len(session.Turns)
			toolCalls := make([]ToolCall, 0, len(calls))
			for _, c := range calls {
				callIdx := len(toolCalls)
				toolCalls = append(toolCalls, c.call)
				if c.useID != "" {
					toolIdxByUseID[c.useID] = [2]int{turnIdx, callIdx}
				}
			}
			session.Turns = append(session.Turns, Turn{
				EventID:      entry.UUID,
				LineOffset:   lineNum,
				Role:         "assistant",
				Timestamp:    entry.Timestamp,
				Model:        entry.Message.Model,
				Provider:     inferProvider(entry.Message.Model),
				Content:      text,
				Thinking:     thinking,
				ToolCalls:    toolCalls,
				InputTokens:  inTok,
				OutputTokens: outTok,
			})
			if entry.Message.ID != "" {
				msgIdxByID[entry.Message.ID] = turnIdx
			}
		}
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

type claudeToolUse struct {
	useID string
	call  ToolCall
}

func extractClaudeAssistantBlocks(raw any) (string, string, []claudeToolUse) {
	if s, ok := raw.(string); ok {
		return strings.TrimSpace(s), "", nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return "", "", nil
	}
	var textParts, thinkParts []string
	var calls []claudeToolUse
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		switch strings.ToLower(stringField(m, "type")) {
		case "text":
			if s := stringField(m, "text"); s != "" {
				textParts = append(textParts, s)
			}
		case "thinking":
			if s := stringField(m, "thinking", "text"); s != "" {
				thinkParts = append(thinkParts, s)
			}
		case "tool_use":
			name := stringField(m, "name")
			if name == "" {
				continue
			}
			input, _ := m["input"].(map[string]any)
			calls = append(calls, claudeToolUse{
				useID: stringField(m, "id"),
				call: ToolCall{
					Name:    name,
					Path:    extractToolInputPath(input),
					Summary: summarizeToolInput(name, input),
					IsWrite: isWriteToolName(name),
				},
			})
		}
	}
	return strings.Join(textParts, "\n"), strings.Join(thinkParts, "\n"), calls
}

// attachClaudeToolResults attaches tool_result blocks from a user wrapper entry
// to their corresponding assistant ToolCall. Returns true when the entry
// contained ONLY tool_result blocks (so it shouldn't emit a synthetic user turn).
func attachClaudeToolResults(raw any, turns []Turn, index map[string][2]int) bool {
	arr, ok := raw.([]any)
	if !ok || len(arr) == 0 {
		return false
	}
	sawToolResult := false
	sawUserText := false
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		switch strings.ToLower(stringField(m, "type")) {
		case "tool_result":
			sawToolResult = true
			useID := stringField(m, "tool_use_id")
			if loc, found := index[useID]; found && loc[0] < len(turns) && loc[1] < len(turns[loc[0]].ToolCalls) {
				outText, _, _ := extractTextFromContent(m["content"])
				tc := &turns[loc[0]].ToolCalls[loc[1]]
				if outText != "" {
					tc.Output = outText
				}
				if isErr, ok := m["is_error"].(bool); ok && isErr {
					tc.IsError = true
				}
			}
		case "text":
			if strings.TrimSpace(stringField(m, "text")) != "" {
				sawUserText = true
			}
		}
	}
	return sawToolResult && !sawUserText
}

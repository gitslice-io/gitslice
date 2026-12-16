package transcripts

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

func discoverCodexTranscript(wsRoot, cwd, homeDir string) (string, bool) {
	if envPath := strings.TrimSpace(os.Getenv("CODEX_TRANSCRIPT_PATH")); envPath != "" {
		return envPath, true
	}
	if homeDir == "" {
		return "", false
	}
	codexHome := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if codexHome == "" {
		codexHome = filepath.Join(homeDir, ".codex")
	}
	sessionsRoot := filepath.Join(codexHome, "sessions")
	threadID := strings.TrimSpace(firstNonEmpty(os.Getenv("CODEX_THREAD_ID"), os.Getenv("CODEX_SESSION_ID")))

	var bestPath string
	var bestMod int64
	bestExact := false

	_ = filepath.WalkDir(sessionsRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		if threadID != "" {
			if strings.Contains(d.Name(), threadID) {
				info, statErr := d.Info()
				if statErr == nil && (!bestExact || info.ModTime().UnixNano() > bestMod) {
					bestPath = p
					bestMod = info.ModTime().UnixNano()
					bestExact = true
				}
			}
			return nil
		}
		info, statErr := d.Info()
		if statErr != nil {
			return nil
		}
		mt := info.ModTime().UnixNano()
		if bestPath != "" && mt <= bestMod {
			return nil
		}
		if codexSessionMatchesWorkspace(p, wsRoot, cwd) {
			bestPath = p
			bestMod = mt
		}
		return nil
	})
	return bestPath, bestExact
}

func codexSessionMatchesWorkspace(path, wsRoot, cwd string) bool {
	matched := false
	_ = openJSONLLines(path, func(lineNum int, raw []byte) error {
		if lineNum > 5 {
			return nil
		}
		var env struct {
			Type    string         `json:"type"`
			Payload map[string]any `json:"payload"`
		}
		if json.Unmarshal(raw, &env) != nil || env.Type != "session_meta" {
			return nil
		}
		scwd := stringField(env.Payload, "cwd")
		if sessionCWDMatchesWorkspace(scwd, wsRoot, cwd) {
			matched = true
		}
		return nil
	})
	return matched
}

func parseCodexTranscript(path string) (*SessionTranscript, error) {
	return parseCodexTranscriptWithFloor(path, nil)
}

func parseCodexTranscriptWithFloor(path string, floor *CursorPoint) (*SessionTranscript, error) {
	session := &SessionTranscript{
		Harness:        HarnessCodex,
		TranscriptPath: path,
	}
	activeModel := ""
	callIdxByID := map[string][2]int{}

	err := openJSONLLinesFromFloor(path, floor, func(lineNum int, raw []byte) error {
		var env struct {
			ID        string         `json:"id"`
			Timestamp string         `json:"timestamp"`
			Type      string         `json:"type"`
			Payload   map[string]any `json:"payload"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil
		}
		p := env.Payload
		if p == nil {
			return nil
		}
		eventID := firstNonEmpty(env.ID, stringField(p, "id", "call_id"))

		switch env.Type {
		case "session_meta":
			if v := stringField(p, "cli_version", "version"); v != "" {
				session.HarnessVersion = v
			}
			if id := stringField(p, "id"); id != "" {
				session.ExternalSessionID = id
			}
			if c := stringField(p, "cwd"); c != "" {
				session.CWD = c
			}
			if m := stringField(p, "model"); m != "" {
				activeModel = m
			}
		case "turn_context":
			if m := stringField(p, "model"); m != "" {
				activeModel = m
			}
			if c := stringField(p, "cwd"); c != "" && session.CWD == "" {
				session.CWD = c
			}
		case "event_msg":
			subType := stringField(p, "type")
			switch subType {
			case "user_message":
				msg := stringField(p, "message", "text")
				if msg != "" {
					session.Turns = append(session.Turns, Turn{
						EventID:    eventID,
						LineOffset: lineNum,
						Role:       "user",
						Timestamp:  env.Timestamp,
						Content:    msg,
					})
				}
			case "agent_message":
				msg := stringField(p, "message", "text")
				if msg != "" {
					model := firstNonEmpty(stringField(p, "model"), activeModel)
					session.Turns = append(session.Turns, Turn{
						EventID:    eventID,
						LineOffset: lineNum,
						Role:       "assistant",
						Timestamp:  env.Timestamp,
						Model:      model,
						Provider:   inferProvider(model),
						Content:    msg,
					})
				}
			case "agent_reasoning":
				text := stringField(p, "text")
				if text != "" && len(session.Turns) > 0 && session.Turns[len(session.Turns)-1].Role == "assistant" {
					t := &session.Turns[len(session.Turns)-1]
					t.Thinking = appendNonEmptyLine(t.Thinking, text)
				}
			case "token_count":
				if info, ok := p["info"].(map[string]any); ok {
					if last, ok := info["last_token_usage"].(map[string]any); ok && len(session.Turns) > 0 {
						t := &session.Turns[len(session.Turns)-1]
						if t.Role == "assistant" {
							t.InputTokens = int64Field(last, "input_tokens")
							t.OutputTokens = int64Field(last, "output_tokens")
						}
					}
				}
			}
		case "response_item":
			subType := stringField(p, "type")
			switch subType {
			case "message":
				role := strings.ToLower(stringField(p, "role"))
				if role != "user" && role != "assistant" {
					return nil
				}
				text, thinking, calls := extractTextFromContent(p["content"])
				if text == "" && thinking == "" && len(calls) == 0 {
					return nil
				}
				// Deduplicate identical consecutive messages when Codex emits
				// both event_msg and response_item for the same turn.
				if len(session.Turns) > 0 {
					last := &session.Turns[len(session.Turns)-1]
					if last.Role == role && strings.TrimSpace(last.Content) == strings.TrimSpace(text) && len(calls) == 0 {
						if thinking != "" {
							last.Thinking = appendNonEmptyLine(last.Thinking, thinking)
						}
						return nil
					}
				}
				model := ""
				if role == "assistant" {
					model = firstNonEmpty(stringField(p, "model"), activeModel)
				}
				session.Turns = append(session.Turns, Turn{
					EventID:    eventID,
					LineOffset: lineNum,
					Role:       role,
					Timestamp:  env.Timestamp,
					Model:      model,
					Provider:   inferProvider(model),
					Content:    text,
					Thinking:   thinking,
					ToolCalls:  calls,
				})
			case "function_call", "custom_tool_call":
				name := stringField(p, "name")
				if name == "" {
					return nil
				}
				var input map[string]any
				var rawArgStr string
				if rawArgs, ok := p["arguments"].(string); ok {
					rawArgStr = rawArgs
					_ = json.Unmarshal([]byte(rawArgs), &input)
				} else if rawIn, ok := p["input"].(string); ok {
					rawArgStr = rawIn
					_ = json.Unmarshal([]byte(rawIn), &input)
				}
				toolPath := extractToolInputPath(input)
				if toolPath == "" && (strings.EqualFold(name, "apply_patch") || strings.Contains(rawArgStr, "*** Update File:") || strings.Contains(rawArgStr, "*** Add File:")) {
					toolPath = extractApplyPatchPath(rawArgStr)
				}
				summary := summarizeToolInput(name, input)
				if summary == "" && rawArgStr != "" {
					summary = rawArgStr
					if len(summary) > 240 {
						summary = summary[:240] + "…"
					}
				}
				tc := ToolCall{
					Name:    name,
					Path:    toolPath,
					Summary: summary,
					IsWrite: isWriteToolName(name) || strings.EqualFold(name, "apply_patch"),
				}
				// Attach to current assistant turn or create one for this model step.
				if len(session.Turns) == 0 || session.Turns[len(session.Turns)-1].Role != "assistant" {
					model := firstNonEmpty(stringField(p, "model"), activeModel)
					session.Turns = append(session.Turns, Turn{
						EventID:    eventID,
						LineOffset: lineNum,
						Role:       "assistant",
						Timestamp:  env.Timestamp,
						Model:      model,
						Provider:   inferProvider(model),
					})
				}
				turnIdx := len(session.Turns) - 1
				callIdx := len(session.Turns[turnIdx].ToolCalls)
				session.Turns[turnIdx].ToolCalls = append(session.Turns[turnIdx].ToolCalls, tc)
				if callID := stringField(p, "call_id"); callID != "" {
					callIdxByID[callID] = [2]int{turnIdx, callIdx}
				}
			case "function_call_output", "custom_tool_call_output":
				callID := stringField(p, "call_id")
				if loc, ok := callIdxByID[callID]; ok && loc[0] < len(session.Turns) && loc[1] < len(session.Turns[loc[0]].ToolCalls) {
					out := stringField(p, "output")
					session.Turns[loc[0]].ToolCalls[loc[1]].Output = out
				}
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

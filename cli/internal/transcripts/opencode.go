package transcripts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func discoverOpenCodeTranscript(wsRoot, cwd, homeDir string) (string, bool) {
	if envPath := strings.TrimSpace(os.Getenv("OPENCODE_TRANSCRIPT_PATH")); envPath != "" {
		return envPath, true
	}
	if homeDir == "" {
		return "", false
	}
	dataHome := strings.TrimSpace(os.Getenv("XDG_DATA_HOME"))
	if dataHome == "" {
		dataHome = filepath.Join(homeDir, ".local", "share")
	}
	storageRoot := filepath.Join(dataHome, "opencode", "storage")
	sessionDir := filepath.Join(storageRoot, "session")
	sessionID := strings.TrimSpace(os.Getenv("OPENCODE_SESSION_ID"))

	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		return "", false
	}
	var bestPath string
	var bestMod int64
	bestExact := false

	for _, proj := range entries {
		subDir := sessionDir
		if proj.IsDir() {
			subDir = filepath.Join(sessionDir, proj.Name())
		}
		files, err := os.ReadDir(subDir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			full := filepath.Join(subDir, f.Name())
			raw, readErr := os.ReadFile(full)
			if readErr != nil {
				continue
			}
			var meta struct {
				ID        string `json:"id"`
				Directory string `json:"directory"`
			}
			if json.Unmarshal(raw, &meta) != nil {
				continue
			}
			if sessionID != "" && meta.ID == sessionID {
				return full, true
			}
			if meta.Directory != "" && (pathUnderRoot(meta.Directory, wsRoot) || pathUnderRoot(cwd, meta.Directory)) {
				info, infoErr := f.Info()
				if infoErr == nil && info.ModTime().UnixNano() > bestMod {
					bestPath = full
					bestMod = info.ModTime().UnixNano()
				}
			}
		}
	}
	return bestPath, bestExact
}

// parseOpenCodeTranscript supports BOTH:
//  1. Standalone `opencode export <id>` JSON documents ({ info, messages: [{ info, parts }] })
//  2. OpenCode's on-disk storage/session/<proj>/<id>.json with sibling message/ and part/ dirs
func parseOpenCodeTranscript(path string) (*SessionTranscript, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}

	session := &SessionTranscript{
		Harness:        HarnessOpenCode,
		TranscriptPath: path,
	}

	// Case 1: `opencode export` JSON format with top-level `info` and `messages`.
	if messages, ok := doc["messages"].([]any); ok {
		if info, ok := doc["info"].(map[string]any); ok {
			session.ExternalSessionID = stringField(info, "id")
			session.HarnessVersion = stringField(info, "version")
			session.CWD = stringField(info, "directory", "cwd")
		}
		if session.HarnessVersion == "" {
			session.HarnessVersion = stringField(doc, "version")
		}
		for i, item := range messages {
			msgMap, ok := item.(map[string]any)
			if !ok {
				continue
			}
			turn, ok := parseOpenCodeMessage(msgMap, i+1)
			if ok {
				session.Turns = append(session.Turns, turn)
			}
		}
		if session.ExternalSessionID == "" {
			session.ExternalSessionID = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		}
		return session, nil
	}

	// Case 2: On-disk OpenCode storage/session/<proj>/<sessionID>.json.
	session.ExternalSessionID = firstNonEmpty(stringField(doc, "id"), strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
	session.HarnessVersion = stringField(doc, "version")
	session.CWD = stringField(doc, "directory", "cwd")

	storageRoot := findOpenCodeStorageRoot(path)
	if storageRoot == "" {
		return session, nil
	}
	msgDir := filepath.Join(storageRoot, "message", session.ExternalSessionID)
	msgFiles, err := os.ReadDir(msgDir)
	if err != nil {
		return session, nil
	}
	var names []string
	for _, f := range msgFiles {
		if !f.IsDir() && strings.HasSuffix(f.Name(), ".json") {
			names = append(names, f.Name())
		}
	}
	sort.Strings(names)

	for i, name := range names {
		msgRaw, err := os.ReadFile(filepath.Join(msgDir, name))
		if err != nil {
			continue
		}
		var info map[string]any
		if json.Unmarshal(msgRaw, &info) != nil {
			continue
		}
		msgID := firstNonEmpty(stringField(info, "id"), strings.TrimSuffix(name, ".json"))
		var parts []any
		partDir := filepath.Join(storageRoot, "part", msgID)
		if partFiles, err := os.ReadDir(partDir); err == nil {
			var pNames []string
			for _, pf := range partFiles {
				if !pf.IsDir() && strings.HasSuffix(pf.Name(), ".json") {
					pNames = append(pNames, pf.Name())
				}
			}
			sort.Strings(pNames)
			for _, pName := range pNames {
				if pRaw, err := os.ReadFile(filepath.Join(partDir, pName)); err == nil {
					var part map[string]any
					if json.Unmarshal(pRaw, &part) == nil {
						parts = append(parts, part)
					}
				}
			}
		}
		turn, ok := parseOpenCodeMessage(map[string]any{"info": info, "parts": parts}, i+1)
		if ok {
			session.Turns = append(session.Turns, turn)
		}
	}
	return session, nil
}

func findOpenCodeStorageRoot(sessionFile string) string {
	dir := filepath.Dir(sessionFile)
	for i := 0; i < 4; i++ {
		if filepath.Base(dir) == "storage" {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return ""
}

func parseOpenCodeMessage(msgMap map[string]any, lineNum int) (Turn, bool) {
	info, _ := msgMap["info"].(map[string]any)
	if info == nil {
		info = msgMap
	}
	role := strings.ToLower(stringField(info, "role"))
	if role != "user" && role != "assistant" {
		return Turn{}, false
	}
	model := stringField(info, "modelID", "model_id", "model")
	provider := firstNonEmpty(stringField(info, "providerID", "provider_id", "provider"), inferProvider(model))
	var inTok, outTok int64
	if tokens, ok := info["tokens"].(map[string]any); ok {
		inTok = int64Field(tokens, "input")
		outTok = int64Field(tokens, "output")
	}

	var textParts, thinkParts []string
	var calls []ToolCall
	if parts, ok := msgMap["parts"].([]any); ok {
		for _, item := range parts {
			p, ok := item.(map[string]any)
			if !ok {
				continue
			}
			switch strings.ToLower(stringField(p, "type")) {
			case "text":
				if s := stringField(p, "text"); s != "" {
					textParts = append(textParts, s)
				}
			case "reasoning":
				if s := stringField(p, "text", "reasoning"); s != "" {
					thinkParts = append(thinkParts, s)
				}
			case "tool":
				name := stringField(p, "tool", "name")
				if name == "" {
					continue
				}
				var input map[string]any
				var output string
				isErr := false
				if state, ok := p["state"].(map[string]any); ok {
					input, _ = state["input"].(map[string]any)
					output = stringField(state, "output", "error")
					isErr = strings.EqualFold(stringField(state, "status"), "error")
				}
				calls = append(calls, ToolCall{
					Name:    name,
					Path:    extractToolInputPath(input),
					Summary: summarizeToolInput(name, input),
					Output:  output,
					IsError: isErr,
					IsWrite: isWriteToolName(name),
				})
			}
		}
	}
	content := strings.Join(textParts, "\n")
	if content == "" {
		content = stringField(info, "content", "text")
	}
	thinking := strings.Join(thinkParts, "\n")
	if content == "" && thinking == "" && len(calls) == 0 {
		return Turn{}, false
	}

	return Turn{
		EventID:      stringField(info, "id"),
		LineOffset:   lineNum,
		Role:         role,
		Timestamp:    stringField(info, "createdAt", "timestamp"),
		Model:        model,
		Provider:     provider,
		Content:      content,
		Thinking:     thinking,
		ToolCalls:    calls,
		InputTokens:  inTok,
		OutputTokens: outTok,
	}, true
}

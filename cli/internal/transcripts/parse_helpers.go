package transcripts

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func openJSONLLines(path string, fn func(lineNum int, raw []byte) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		raw := strings.TrimSpace(scanner.Text())
		if raw == "" || raw[0] != '{' {
			continue
		}
		if err := fn(lineNum, []byte(raw)); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func newestMatchingFile(dirs []string, match func(name string, fullPath string) bool) string {
	var bestPath string
	var bestMod int64
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			full := filepath.Join(dir, entry.Name())
			if !match(entry.Name(), full) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				continue
			}
			mt := info.ModTime().UnixNano()
			if bestPath == "" || mt > bestMod {
				bestPath = full
				bestMod = mt
			}
		}
	}
	return bestPath
}

func extractToolInputPath(input map[string]any) string {
	if input == nil {
		return ""
	}
	for _, key := range []string{"file_path", "path", "Path", "TargetFile", "target_file", "AbsolutePath", "filename", "notebook_path"} {
		if v, ok := input[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func summarizeToolInput(name string, input map[string]any) string {
	if input == nil {
		return ""
	}
	for _, key := range []string{"command", "CommandLine", "cmd", "query", "pattern", "description", "file_path", "path", "Path"} {
		if v, ok := input[key].(string); ok && strings.TrimSpace(v) != "" {
			s := strings.TrimSpace(v)
			if len(s) > 240 {
				s = s[:240] + "…"
			}
			return s
		}
	}
	// Fall back to compact JSON for small inputs.
	if b, err := json.Marshal(input); err == nil && len(b) > 2 {
		s := string(b)
		if len(s) > 240 {
			s = s[:240] + "…"
		}
		return s
	}
	return ""
}

func extractApplyPatchPath(patchText string) string {
	for _, line := range strings.Split(patchText, "\n") {
		line = strings.TrimSpace(line)
		for _, prefix := range []string{"*** Update File: ", "*** Add File: ", "*** Delete File: ", "+++ b/"} {
			if strings.HasPrefix(line, prefix) {
				return strings.TrimSpace(strings.TrimPrefix(line, prefix))
			}
		}
	}
	return ""
}

func appendNonEmptyLine(existing, addition string) string {
	addition = strings.TrimSpace(addition)
	if addition == "" {
		return existing
	}
	if strings.TrimSpace(existing) == "" {
		return addition
	}
	return existing + "\n" + addition
}

func stringField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func int64Field(m map[string]any, keys ...string) int64 {
	for _, k := range keys {
		switch v := m[k].(type) {
		case float64:
			return int64(v)
		case int64:
			return v
		case json.Number:
			if n, err := v.Int64(); err == nil {
				return n
			}
		}
	}
	return 0
}

func extractTextFromContent(raw any) (text string, thinking string, calls []ToolCall) {
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v), "", nil
	case []any:
		var textParts, thinkParts []string
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			blockType := strings.ToLower(stringField(m, "type"))
			switch blockType {
			case "text", "output_text", "input_text":
				if s := stringField(m, "text", "content"); s != "" {
					textParts = append(textParts, s)
				}
			case "thinking", "reasoning":
				if s := stringField(m, "thinking", "text", "summary"); s != "" {
					thinkParts = append(thinkParts, s)
				}
			case "tool_use", "tool_call":
				name := stringField(m, "name", "tool")
				if name == "" {
					continue
				}
				var input map[string]any
				if rawIn, ok := m["input"].(map[string]any); ok {
					input = rawIn
				} else if rawArgs, ok := m["arguments"].(map[string]any); ok {
					input = rawArgs
				} else if rawStr, ok := m["arguments"].(string); ok {
					_ = json.Unmarshal([]byte(rawStr), &input)
				}
				p := extractToolInputPath(input)
				if p == "" && strings.EqualFold(name, "apply_patch") {
					if rawPatch, ok := m["input"].(string); ok {
						p = extractApplyPatchPath(rawPatch)
					} else if input != nil {
						if ps, ok := input["patch"].(string); ok {
							p = extractApplyPatchPath(ps)
						}
					}
				}
				calls = append(calls, ToolCall{
					Name:    name,
					Path:    p,
					Summary: summarizeToolInput(name, input),
					IsWrite: isWriteToolName(name),
				})
			}
		}
		return strings.Join(textParts, "\n"), strings.Join(thinkParts, "\n"), calls
	default:
		if raw != nil {
			return fmt.Sprintf("%v", raw), "", nil
		}
		return "", "", nil
	}
}

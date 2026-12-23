package transcripts

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

var sessionMetaMarker = []byte(`"session_meta"`)

func openJSONLLines(path string, fn func(lineNum int, raw []byte) error) error {
	return openJSONLLinesFromFloor(path, nil, fn)
}

// openJSONLLinesFromFloor streams JSONL object lines from path to fn. When
// floor names an EventID or Line, historical lines strictly before the floor
// are fast-scanned as raw bytes (using bytes.Contains for EventID) without
// invoking fn / json.Unmarshal, allowing multi-hundred-MB logs to skip prior
// turns in milliseconds.
func openJSONLLinesFromFloor(path string, floor *CursorPoint, fn func(lineNum int, raw []byte) error) error {
	if floor != nil && !floor.isEmpty() {
		if floor.EventID != "" {
			matched, err := scanJSONLLinesWithFloorNeedle(path, []byte(floor.EventID), fn)
			if err != nil {
				return err
			}
			if matched {
				return nil
			}
			// EventID not present (e.g. rotated/compacted log): fall back to Line if set, else full scan.
			if floor.Line > 0 {
				return scanJSONLLinesFromLine(path, floor.Line, fn)
			}
		} else if floor.Line > 0 {
			return scanJSONLLinesFromLine(path, floor.Line, fn)
		}
	}
	return scanJSONLLinesFromLine(path, 0, fn)
}

func scanJSONLLinesWithFloorNeedle(path string, needle []byte, fn func(lineNum int, raw []byte) error) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	lineNum := 0
	reachedFloor := false
	for scanner.Scan() {
		lineNum++
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 || raw[0] != '{' {
			continue
		}
		if !reachedFloor {
			if bytes.Contains(raw, needle) {
				reachedFloor = true
			} else if lineNum == 1 && bytes.Contains(raw, sessionMetaMarker) {
				// Preserve Codex session_meta header on line 1 without parsing turns.
			} else {
				continue
			}
		}
		if err := fn(lineNum, raw); err != nil {
			return reachedFloor, err
		}
	}
	return reachedFloor, scanner.Err()
}

func scanJSONLLinesFromLine(path string, minLine int, fn func(lineNum int, raw []byte) error) error {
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
		if minLine > 0 && lineNum < minLine {
			if lineNum != 1 {
				continue
			}
			raw := bytes.TrimSpace(scanner.Bytes())
			if len(raw) == 0 || raw[0] != '{' || !bytes.Contains(raw, sessionMetaMarker) {
				continue
			}
			if err := fn(lineNum, raw); err != nil {
				return err
			}
			continue
		}
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 || raw[0] != '{' {
			continue
		}
		if err := fn(lineNum, raw); err != nil {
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

// truncateUTF8 shortens s to at most maxBytes bytes without splitting a
// multi-byte UTF-8 rune, appending suffix when truncation occurs.
func truncateUTF8(s string, maxBytes int, suffix string) string {
	s = sanitizeUTF8(s)
	if maxBytes <= 0 {
		if s == "" {
			return ""
		}
		return suffix
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + suffix
}

func summarizeToolInput(name string, input map[string]any) string {
	if input == nil {
		return ""
	}
	for _, key := range []string{"command", "CommandLine", "cmd", "query", "pattern", "description", "file_path", "path", "Path"} {
		if v, ok := input[key].(string); ok && strings.TrimSpace(v) != "" {
			return truncateUTF8(strings.TrimSpace(v), 240, "…")
		}
	}
	// Fall back to compact JSON for small inputs.
	if b, err := json.Marshal(input); err == nil && len(b) > 2 {
		return truncateUTF8(string(b), 240, "…")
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

package runnerd

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

const (
	maxBufferedAGYTextDeltaBytes = 16 * 1024
	maxAGYErrorSnippetRunes      = 240
)

// HarnessStreamFormatter converts raw JSONL/text lines from an agent harness
// stream into human-readable log lines, coalescing incremental agy text_delta
// chunks to line and turn boundaries.
type HarnessStreamFormatter struct {
	harness            string
	textBuf            strings.Builder
	textStepType       string
	textStepKey        string
	lastActiveStepKey  string
	lastActiveStepLine string
}

// NewHarnessStreamFormatter constructs a stateful formatter for one harness
// output stream (stdout or stderr).
func NewHarnessStreamFormatter(harness string) *HarnessStreamFormatter {
	return &HarnessStreamFormatter{
		harness: NormalizeAgentHarness(harness),
	}
}

// FormatLine consumes one raw line from the harness stream and returns zero or
// more formatted log lines ready to emit.
func (f *HarnessStreamFormatter) FormatLine(rawLine string) []string {
	if f.harness != "agy" {
		if line := FormatHarnessStreamLine(f.harness, rawLine); line != "" {
			return []string{line}
		}
		return nil
	}
	trimmed := strings.TrimSpace(rawLine)
	if trimmed == "" {
		return nil
	}
	if !strings.HasPrefix(trimmed, "{") {
		out := f.flushTextBuf()
		f.clearActiveStep()
		return append(out, trimmed)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		out := f.flushTextBuf()
		f.clearActiveStep()
		return append(out, trimmed)
	}

	eventType := strings.ToLower(strings.TrimSpace(asString(obj["event"])))
	if eventType == "step_update" {
		if su, ok := obj["step_update"].(map[string]any); ok {
			return f.formatAGYStepUpdateStream(su)
		}
		return f.flushTextBuf()
	}

	out := f.flushTextBuf()
	f.clearActiveStep()
	if line, handled := formatAGYEvent(obj); handled {
		if line != "" {
			out = append(out, line)
		}
		return out
	}
	return append(out, trimmed)
}

// Flush emits any remaining buffered text_delta content at stream EOF.
func (f *HarnessStreamFormatter) Flush() []string {
	f.clearActiveStep()
	return f.flushTextBuf()
}

func (f *HarnessStreamFormatter) clearActiveStep() {
	f.lastActiveStepKey = ""
	f.lastActiveStepLine = ""
}

func (f *HarnessStreamFormatter) formatAGYStepUpdateStream(su map[string]any) []string {
	stepType := strings.TrimSpace(asString(su["step_type"]))
	state := strings.TrimSpace(asString(su["state"]))
	stepKey := agyStepKey(su)
	delta, hasDelta := su["text_delta"].(string)
	isErr, _, _ := agyStepErrorDetail(su)

	var out []string
	if hasDelta && delta != "" {
		if f.textBuf.Len() > 0 && f.textStepChanged(stepType, stepKey) {
			out = append(out, f.flushTextBuf()...)
		}
		f.clearActiveStep()
		if f.textBuf.Len() == 0 {
			f.textStepType = stepType
			f.textStepKey = stepKey
		}
		f.textBuf.WriteString(delta)
		out = append(out, f.drainCompleteTextLines()...)
		if isAGYTerminalStepState(state) || isErr || f.textBuf.Len() >= maxBufferedAGYTextDeltaBytes {
			out = append(out, f.flushTextBuf()...)
		}
		if isErr {
			if line := formatAGYStepUpdate(su); line != "" {
				out = append(out, line)
			}
		}
		return out
	}

	// Keep buffered text intact across empty ACTIVE heartbeats on the same text step.
	if f.textBuf.Len() > 0 && !isErr && strings.EqualFold(state, "ACTIVE") &&
		!f.textStepChanged(stepType, stepKey) && agyStepToolName(su) == "" &&
		(stepType == "" || stepType == f.textStepType) {
		return nil
	}

	out = append(out, f.flushTextBuf()...)
	if isAGYTerminalStepState(state) {
		f.clearActiveStep()
	}

	line := formatAGYStepUpdate(su)
	if line == "" {
		return out
	}
	if strings.EqualFold(state, "ACTIVE") && !isErr && stepKey != "" {
		if stepKey == f.lastActiveStepKey && line == f.lastActiveStepLine {
			return out
		}
		f.lastActiveStepKey = stepKey
		f.lastActiveStepLine = line
	} else {
		f.clearActiveStep()
	}
	return append(out, line)
}

func (f *HarnessStreamFormatter) textStepChanged(stepType, stepKey string) bool {
	if f.textStepType != "" && stepType != "" && f.textStepType != stepType {
		return true
	}
	if f.textStepKey != "" && stepKey != "" && f.textStepKey != stepKey {
		return true
	}
	return false
}

func (f *HarnessStreamFormatter) drainCompleteTextLines() []string {
	s := f.textBuf.String()
	idx := strings.LastIndexByte(s, '\n')
	if idx < 0 {
		return nil
	}
	complete := s[:idx]
	rest := s[idx+1:]
	f.textBuf.Reset()
	if rest != "" {
		f.textBuf.WriteString(rest)
	} else {
		f.textStepType = ""
		f.textStepKey = ""
	}
	return splitNonEmptyStreamLines(complete)
}

func (f *HarnessStreamFormatter) flushTextBuf() []string {
	if f.textBuf.Len() == 0 {
		f.textStepType = ""
		f.textStepKey = ""
		return nil
	}
	s := f.textBuf.String()
	f.textBuf.Reset()
	f.textStepType = ""
	f.textStepKey = ""
	return splitNonEmptyStreamLines(s)
}

func splitNonEmptyStreamLines(s string) []string {
	var out []string
	for _, part := range strings.Split(s, "\n") {
		line := strings.TrimRight(part, " \t\r")
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

func formatAGYEvent(obj map[string]any) (string, bool) {
	eventType := strings.ToLower(strings.TrimSpace(asString(obj["event"])))
	switch eventType {
	case "init":
		if initObj, ok := obj["init"].(map[string]any); ok {
			if model := strings.TrimSpace(asString(initObj["model"])); model != "" {
				return "[init] model=" + model, true
			}
		}
		return "", true
	case "step_update":
		if su, ok := obj["step_update"].(map[string]any); ok {
			if delta := strings.TrimSpace(asString(su["text_delta"])); delta != "" {
				if isErr, _, _ := agyStepErrorDetail(su); isErr {
					if stepLine := formatAGYStepUpdate(su); stepLine != "" {
						return delta + " | " + stepLine, true
					}
				}
				return delta, true
			}
			return formatAGYStepUpdate(su), true
		}
		return "", true
	case "result":
		if res, ok := obj["result"].(map[string]any); ok {
			return formatAGYResult(res), true
		}
		return "", true
	case "error":
		return formatAGYError(obj), true
	default:
		return "", false
	}
}

func formatAGYStepUpdate(su map[string]any) string {
	stepType := strings.TrimSpace(asString(su["step_type"]))
	state := strings.TrimSpace(asString(su["state"]))
	toolName := agyStepToolName(su)
	isErr, errTag, errMsg := agyStepErrorDetail(su)

	label := stepType
	if toolName != "" {
		if label == "" || strings.EqualFold(label, "tool") {
			label = "tool: " + toolName
		} else {
			label = label + ": " + toolName
		}
	}
	if label == "" {
		label = "step"
	}

	if isErr {
		if errMsg != "" {
			return fmt.Sprintf("[step] %s [%s]: %s", label, errTag, singleLineSnippet(errMsg, maxAGYErrorSnippetRunes))
		}
		return fmt.Sprintf("[step] %s [%s]", label, errTag)
	}

	if toolName == "" && (stepType == "" || stepType == "user_input" || stepType == "agent_response") {
		return ""
	}
	if strings.EqualFold(state, "ACTIVE") {
		return "[step] " + label
	}
	return ""
}

func formatAGYResult(res map[string]any) string {
	status := strings.TrimSpace(asString(res["status"]))
	isErr := asBool(res["is_error"]) || asBool(res["isError"])
	errMsg := extractAGYErrorMessage(res)
	resp := strings.TrimSpace(asString(res["response"]))
	nonSuccess := status != "" && !isAGYSuccessStatus(status)

	if !isErr && errMsg == "" && !nonSuccess {
		if resp != "" {
			return "[result] " + resp
		}
		if status != "" {
			return "[result] " + status
		}
		return ""
	}

	var badge string
	if status != "" {
		if (isErr || errMsg != "") && !isAGYErrorStatus(status) {
			badge = status + ", error"
		} else {
			badge = status
		}
	} else {
		badge = "error"
	}

	var detail string
	switch {
	case errMsg != "" && resp != "" && errMsg != resp:
		detail = singleLineSnippet(errMsg, maxAGYErrorSnippetRunes) + " | " + resp
	case errMsg != "":
		detail = singleLineSnippet(errMsg, maxAGYErrorSnippetRunes)
	default:
		detail = resp
	}

	if detail != "" {
		return fmt.Sprintf("[result] [%s] %s", badge, detail)
	}
	return fmt.Sprintf("[result] [%s]", badge)
}

func formatAGYError(obj map[string]any) string {
	msg := firstNonEmptyStrings(extractAGYErrorMessage(obj), asString(obj["message"]))
	if msg != "" {
		return "[error] " + singleLineSnippet(msg, maxAGYErrorSnippetRunes)
	}
	return "[error] agy emitted an error event"
}

func agyStepToolName(su map[string]any) string {
	if name := firstNonEmptyStrings(asString(su["tool_name"]), asString(su["toolName"])); name != "" {
		return name
	}
	if ti, ok := su["tool_info"].(map[string]any); ok {
		if name := firstNonEmptyStrings(asString(ti["name"]), asString(ti["tool_name"]), asString(ti["toolName"])); name != "" {
			return name
		}
	}
	if name := strings.TrimSpace(asString(su["tool"])); name != "" {
		return name
	}
	if tm, ok := su["tool"].(map[string]any); ok {
		if name := firstNonEmptyStrings(asString(tm["name"]), asString(tm["tool_name"]), asString(tm["toolName"])); name != "" {
			return name
		}
	}
	return ""
}

func agyStepErrorDetail(su map[string]any) (bool, string, string) {
	ti, _ := su["tool_info"].(map[string]any)
	isErr := asBool(su["is_error"]) || asBool(su["isError"])
	if ti != nil {
		isErr = isErr || asBool(ti["is_error"]) || asBool(ti["isError"])
	}
	errMsg := extractAGYErrorMessage(su)
	if errMsg == "" && ti != nil {
		errMsg = extractAGYErrorMessage(ti)
	}
	state := strings.TrimSpace(asString(su["state"]))
	status := strings.TrimSpace(asString(su["status"]))
	toolStatus := ""
	if ti != nil {
		toolStatus = strings.TrimSpace(asString(ti["status"]))
	}
	hasErr := isErr || errMsg != "" || isAGYErrorStatus(state) || isAGYErrorStatus(status) || isAGYErrorStatus(toolStatus)
	if !hasErr {
		return false, "", ""
	}
	if errMsg == "" && ti != nil {
		errMsg = firstNonEmptyStrings(asString(ti["output"]), asString(ti["result"]))
	}
	tag := "error"
	switch {
	case isAGYErrorStatus(state):
		tag = strings.ToLower(state)
	case isAGYErrorStatus(status):
		tag = strings.ToLower(status)
	case isAGYErrorStatus(toolStatus):
		tag = strings.ToLower(toolStatus)
	}
	return true, tag, errMsg
}

func extractAGYErrorMessage(m map[string]any) string {
	if m == nil {
		return ""
	}
	if msg := firstNonEmptyStrings(asString(m["error"]), asString(m["error_message"]), asString(m["errorMessage"])); msg != "" {
		return msg
	}
	if errObj, ok := m["error"].(map[string]any); ok {
		return firstNonEmptyStrings(asString(errObj["message"]), asString(errObj["detail"]), asString(errObj["error"]))
	}
	return ""
}

func agyStepKey(su map[string]any) string {
	for _, k := range []string{"step_index", "stepIndex", "index", "step_id", "stepId", "id"} {
		v, ok := su[k]
		if !ok || v == nil {
			continue
		}
		switch t := v.(type) {
		case string:
			if trimmed := strings.TrimSpace(t); trimmed != "" {
				return trimmed
			}
		case float64:
			if !math.IsNaN(t) && !math.IsInf(t, 0) {
				if math.Trunc(t) == t {
					return strconv.FormatInt(int64(t), 10)
				}
				return strconv.FormatFloat(t, 'f', -1, 64)
			}
		case int:
			return strconv.Itoa(t)
		case int64:
			return strconv.FormatInt(t, 10)
		case json.Number:
			if trimmed := strings.TrimSpace(t.String()); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func isAGYTerminalStepState(state string) bool {
	s := strings.TrimSpace(state)
	return s != "" && !strings.EqualFold(s, "ACTIVE") && !strings.EqualFold(s, "RUNNING") && !strings.EqualFold(s, "IN_PROGRESS")
}

func isAGYSuccessStatus(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "SUCCESS", "OK", "SUCCEEDED", "COMPLETED":
		return true
	default:
		return false
	}
}

func isAGYErrorStatus(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "ERROR", "FAILED", "ABORTED", "DENIED", "CANCELED", "CANCELLED":
		return true
	default:
		return false
	}
}

func asBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func singleLineSnippet(s string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if collapsed == "" || maxRunes <= 0 {
		return collapsed
	}
	runes := []rune(collapsed)
	if len(runes) <= maxRunes {
		return collapsed
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

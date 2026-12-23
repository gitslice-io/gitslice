// Package transcripts discovers, parses, strictly scopes, and redacts local
// coding-agent session transcripts across major harnesses (Claude Code, Codex
// CLI, Cursor, OpenCode, and Antigravity) so Gitslice can attach only the
// conversation turns that produced a specific changeset patchset.
package transcripts

import (
	"path/filepath"
	"strings"
	"unicode/utf8"

	"gitslice.io/gitslice/contracts/secretmask"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	HarnessClaude   = "claude"
	HarnessCodex    = "codex"
	HarnessCursor   = "cursor"
	HarnessOpenCode = "opencode"
	HarnessAGY      = "agy"
)

// SupportedHarnesses lists all harnesses supported for transcript capture.
var SupportedHarnesses = []string{
	HarnessClaude,
	HarnessCodex,
	HarnessCursor,
	HarnessOpenCode,
	HarnessAGY,
}

// NormalizeHarness canonicalizes user- or hook-supplied harness aliases.
func NormalizeHarness(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "claude", "claude-code", "claude_code", "claudecode":
		return HarnessClaude
	case "codex", "codex-cli", "codex_cli", "openai-codex":
		return HarnessCodex
	case "cursor":
		return HarnessCursor
	case "opencode", "open-code", "open_code":
		return HarnessOpenCode
	case "agy", "antigravity":
		return HarnessAGY
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// SupportedHarness normalizes raw and reports whether it is one of the
// built-in supported harnesses (claude, codex, cursor, opencode, agy).
func SupportedHarness(raw string) (string, bool) {
	norm := NormalizeHarness(raw)
	for _, h := range SupportedHarnesses {
		if norm == h {
			return norm, true
		}
	}
	return "", false
}

// ToolCall describes a single tool invocation observed inside an assistant turn.
type ToolCall struct {
	Name    string
	Path    string
	Summary string
	Output  string
	IsError bool
	IsWrite bool
}

// Turn is one normalized conversation turn from a harness transcript.
type Turn struct {
	EventID      string
	LineOffset   int
	Role         string // "user", "assistant", or "system"
	Timestamp    string
	Model        string
	Provider     string
	Content      string
	Thinking     string
	ToolCalls    []ToolCall
	InputTokens  int64
	OutputTokens int64
}

// SessionTranscript is a full normalized transcript read from a harness store.
type SessionTranscript struct {
	Harness           string
	HarnessVersion    string
	ExternalSessionID string
	CWD               string
	TranscriptPath    string
	Turns             []Turn
}

// ScopedSlice is a redacted, strictly bounded conversation slice ready to
// attach to a single changeset patchset.
type ScopedSlice struct {
	Harness           string   `json:"harness"`
	HarnessVersion    string   `json:"harness_version,omitempty"`
	ExternalSessionID string   `json:"external_session_id,omitempty"`
	TranscriptPath    string   `json:"transcript_path,omitempty"`
	Mode              string   `json:"mode"`
	Redacted          bool     `json:"redacted"`
	StartCursor       string   `json:"start_cursor,omitempty"`
	EndCursor         string   `json:"end_cursor,omitempty"`
	EndLine           int      `json:"end_line,omitempty"`
	EndTimestamp      string   `json:"end_timestamp,omitempty"`
	Models            []string `json:"models,omitempty"`
	InputTokens       int64    `json:"input_tokens,omitempty"`
	OutputTokens      int64    `json:"output_tokens,omitempty"`
	Turns             []Turn   `json:"turns"`
}

func sanitizeUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

// ToAttachRequest converts a ScopedSlice into the protobuf RPC request,
// sanitizing all string fields to valid UTF-8 so gRPC protobuf marshaling
// never rejects a transcript containing broken UTF-8 sequences.
func (s *ScopedSlice) ToAttachRequest(changesetID, patchsetID string) *corev1.AttachPatchsetConversationRequest {
	turns := make([]*corev1.ConversationTurn, 0, len(s.Turns))
	for i, t := range s.Turns {
		calls := make([]*corev1.ConversationToolCall, 0, len(t.ToolCalls))
		for _, tc := range t.ToolCalls {
			calls = append(calls, &corev1.ConversationToolCall{
				Name:    sanitizeUTF8(tc.Name),
				Path:    sanitizeUTF8(tc.Path),
				Summary: sanitizeUTF8(tc.Summary),
				Output:  sanitizeUTF8(tc.Output),
				IsError: tc.IsError,
			})
		}
		turns = append(turns, &corev1.ConversationTurn{
			Index:         int32(i),
			Role:          sanitizeUTF8(t.Role),
			Timestamp:     sanitizeUTF8(t.Timestamp),
			Model:         sanitizeUTF8(t.Model),
			Provider:      sanitizeUTF8(t.Provider),
			Content:       sanitizeUTF8(t.Content),
			Thinking:      sanitizeUTF8(t.Thinking),
			ToolCalls:     calls,
			InputTokens:   t.InputTokens,
			OutputTokens:  t.OutputTokens,
			SourceEventId: sanitizeUTF8(t.EventID),
		})
	}
	return &corev1.AttachPatchsetConversationRequest{
		ChangesetId:       sanitizeUTF8(changesetID),
		PatchsetId:        sanitizeUTF8(patchsetID),
		Harness:           sanitizeUTF8(s.Harness),
		HarnessVersion:    sanitizeUTF8(s.HarnessVersion),
		ExternalSessionId: sanitizeUTF8(s.ExternalSessionID),
		Mode:              sanitizeUTF8(s.Mode),
		Redacted:          s.Redacted,
		StartCursor:       sanitizeUTF8(s.StartCursor),
		EndCursor:         sanitizeUTF8(s.EndCursor),
		Turns:             turns,
	}
}

// Redact scrubs common credentials from every turn in s in place.
func (s *ScopedSlice) Redact() {
	if s == nil {
		return
	}
	for i := range s.Turns {
		t := &s.Turns[i]
		t.Content, _ = secretmask.RedactCommonSecrets(t.Content)
		t.Thinking, _ = secretmask.RedactCommonSecrets(t.Thinking)
		for j := range t.ToolCalls {
			tc := &t.ToolCalls[j]
			tc.Summary, _ = secretmask.RedactCommonSecrets(tc.Summary)
			if s.Mode == "full" {
				tc.Output, _ = secretmask.RedactCommonSecrets(tc.Output)
			} else {
				tc.Output = ""
			}
		}
	}
	s.Redacted = true
}

// inferProvider derives a canonical model provider label from a model identifier.
func inferProvider(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case m == "":
		return ""
	case strings.Contains(m, "/"):
		prefix, _, _ := strings.Cut(m, "/")
		return prefix
	case strings.HasPrefix(m, "claude"):
		return "anthropic"
	case strings.HasPrefix(m, "gpt-"), strings.HasPrefix(m, "o1"), strings.HasPrefix(m, "o3"), strings.HasPrefix(m, "o4"), strings.HasPrefix(m, "codex"):
		return "openai"
	case strings.HasPrefix(m, "gemini"):
		return "google"
	default:
		return ""
	}
}

// isWriteToolName reports whether a harness tool name mutates workspace files.
func isWriteToolName(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	switch n {
	case "edit", "write", "multiedit", "notebookedit", "apply_patch", "patch",
		"strreplace", "str_replace", "edit_file", "write_file", "create_file",
		"delete_file", "replace_file_content", "multi_replace_file_content",
		"write_to_file", "file_edit", "file_write":
		return true
	default:
		return false
	}
}

// normalizeToolPath converts an absolute path inside wsRoot to a clean slash
// path relative to wsRoot, avoiding leaking local machine home prefixes.
func normalizeToolPath(rawPath, wsRoot string) string {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return ""
	}
	if wsRoot != "" && filepath.IsAbs(p) {
		cleanWS := filepath.Clean(wsRoot)
		cleanP := filepath.Clean(p)
		if rel, err := filepath.Rel(cleanWS, cleanP); err == nil && rel != "" && rel != "." && !strings.HasPrefix(rel, "..") {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(p)
}

func pathUnderRoot(candidate, root string) bool {
	candidate = strings.TrimSpace(candidate)
	root = strings.TrimSpace(root)
	if candidate == "" || root == "" {
		return false
	}
	if !filepath.IsAbs(candidate) {
		// Relative paths inside a session whose CWD is inside wsRoot count as in-workspace.
		return !strings.HasPrefix(filepath.Clean(candidate), "..")
	}
	cleanRoot := filepath.Clean(root)
	cleanCand := filepath.Clean(candidate)
	rel, err := filepath.Rel(cleanRoot, cleanCand)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// sessionCWDMatchesWorkspace reports whether a harness session's recorded CWD
// belongs to this workspace. It intentionally requires sessionCWD to be inside
// wsRoot (never matching an ancestor directory like $HOME or / that merely
// contains wsRoot).
func canonicalPathVariants(p string) []string {
	p = strings.TrimSpace(p)
	if p == "" {
		return nil
	}
	cleaned := filepath.Clean(p)
	out := []string{cleaned}
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		resolved = filepath.Clean(resolved)
		if resolved != "" && resolved != cleaned {
			out = append(out, resolved)
		}
	}
	return out
}

func sessionCWDMatchesWorkspace(sessionCWD, wsRoot, cwd string) bool {
	sessionCWD = strings.TrimSpace(sessionCWD)
	if sessionCWD == "" || !filepath.IsAbs(sessionCWD) {
		return false
	}
	target := strings.TrimSpace(wsRoot)
	if target == "" {
		target = strings.TrimSpace(cwd)
	}
	if target == "" {
		return false
	}
	for _, s := range canonicalPathVariants(sessionCWD) {
		for _, r := range canonicalPathVariants(target) {
			if pathUnderRoot(s, r) {
				return true
			}
		}
	}
	return false
}

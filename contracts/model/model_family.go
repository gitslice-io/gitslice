package model

import "strings"

// Canonical AI model family identifiers used by agent approval policies,
// actor attribution, and review-loop routing.
const (
	ModelFamilyOpenAI    = "openai"
	ModelFamilyAnthropic = "anthropic"
	ModelFamilyGoogle    = "google"
	ModelFamilyDeepSeek  = "deepseek"
	ModelFamilyQwen      = "qwen"
	ModelFamilyMeta      = "meta"
	ModelFamilyXAI       = "xai"
	ModelFamilyMistral   = "mistral"
)

// NormalizeModelFamily maps a raw model identifier, provider-prefixed model
// string, or family alias (e.g. "gpt-5.2-codex", "claude-sonnet-4-6",
// "gemini-4-neon-high", "openai/o3") to its canonical lowercase model family.
// Both gemini-* and neon-* models normalize to "google". Returns "" for empty
// input.
func NormalizeModelFamily(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	// Strip provider prefix like "openai/gpt-5.2" or "vertex/gemini-2.5-pro",
	// checking both the prefix and model name so aliases map consistently.
	prefix := ""
	name := s
	if slash := strings.IndexByte(s, '/'); slash >= 0 {
		prefix = strings.TrimSpace(s[:slash])
		name = strings.TrimSpace(s[slash+1:])
	}
	if fam := matchKnownModelFamily(name); fam != "" {
		return fam
	}
	if prefix != "" {
		if fam := matchKnownModelFamily(prefix); fam != "" {
			return fam
		}
		return sanitizeFamilyToken(prefix)
	}
	return sanitizeFamilyToken(firstModelToken(name))
}

func matchKnownModelFamily(token string) string {
	if token == "" {
		return ""
	}
	switch {
	case token == ModelFamilyOpenAI || token == "gpt" || token == "chatgpt" || token == "codex" ||
		strings.HasPrefix(token, "gpt-") || strings.HasPrefix(token, "gpt4") || strings.HasPrefix(token, "gpt5") ||
		strings.HasPrefix(token, "o1") && isVersionBoundary(token, 2) ||
		strings.HasPrefix(token, "o3") && isVersionBoundary(token, 2) ||
		strings.HasPrefix(token, "o4") && isVersionBoundary(token, 2) ||
		strings.HasPrefix(token, "codex-") || strings.HasPrefix(token, "openai-"):
		return ModelFamilyOpenAI
	case token == ModelFamilyAnthropic || token == "claude" ||
		strings.HasPrefix(token, "claude-") || strings.HasPrefix(token, "anthropic-"):
		return ModelFamilyAnthropic
	case token == ModelFamilyGoogle || token == "gemini" || token == "neon" || token == "gemma" ||
		strings.HasPrefix(token, "gemini-") || strings.HasPrefix(token, "neon-") ||
		strings.HasPrefix(token, "gemma-") || strings.HasPrefix(token, "google-") ||
		strings.HasPrefix(token, "models/gemini-") || strings.HasPrefix(token, "models/neon-"):
		return ModelFamilyGoogle
	case token == ModelFamilyDeepSeek || strings.HasPrefix(token, "deepseek-"):
		return ModelFamilyDeepSeek
	case token == ModelFamilyQwen || strings.HasPrefix(token, "qwen-") || strings.HasPrefix(token, "qwen2") || strings.HasPrefix(token, "qwen3"):
		return ModelFamilyQwen
	case token == ModelFamilyMeta || token == "llama" || strings.HasPrefix(token, "llama-") || strings.HasPrefix(token, "llama3") || strings.HasPrefix(token, "llama4") || strings.HasPrefix(token, "meta-"):
		return ModelFamilyMeta
	case token == ModelFamilyXAI || token == "grok" || strings.HasPrefix(token, "grok-") || strings.HasPrefix(token, "xai-"):
		return ModelFamilyXAI
	case token == ModelFamilyMistral || token == "codestral" || token == "devstral" || token == "mixtral" ||
		strings.HasPrefix(token, "mistral-") || strings.HasPrefix(token, "codestral-") ||
		strings.HasPrefix(token, "devstral-") || strings.HasPrefix(token, "mixtral-"):
		return ModelFamilyMistral
	default:
		return ""
	}
}

func isVersionBoundary(s string, idx int) bool {
	if len(s) == idx {
		return true
	}
	c := s[idx]
	return c == '-' || c == '.' || c == '_' || c == ':'
}

func firstModelToken(s string) string {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '-', '_', ':', '.':
			if i > 0 {
				return s[:i]
			}
		}
	}
	return s
}

func sanitizeFamilyToken(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		}
	}
	return strings.Trim(b.String(), "-_")
}

// IsValidModelFamilyToken reports whether raw is a non-empty valid family token
// containing only lowercase letters, digits, hyphens, or underscores.
func IsValidModelFamilyToken(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return false
	}
	return sanitizeFamilyToken(s) == s
}

package model

import "testing"

func TestNormalizeModelFamily(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"gpt-5.2-codex", ModelFamilyOpenAI},
		{"GPT-4o", ModelFamilyOpenAI},
		{"openai/o3-mini", ModelFamilyOpenAI},
		{"o4-mini", ModelFamilyOpenAI},
		{"codex-mini-latest", ModelFamilyOpenAI},
		{"gpt", ModelFamilyOpenAI},
		{"claude-sonnet-4-6", ModelFamilyAnthropic},
		{"anthropic/claude-opus-4-1", ModelFamilyAnthropic},
		{"claude", ModelFamilyAnthropic},
		{"gemini-4-neon-high", ModelFamilyGoogle},
		{"gemini-2.5-pro", ModelFamilyGoogle},
		{"neon-high", ModelFamilyGoogle},
		{"google/gemini-2.5-flash", ModelFamilyGoogle},
		{"vertex/gemini-2.5-pro", ModelFamilyGoogle},
		{"gemma-3-27b", ModelFamilyGoogle},
		{"deepseek-r1", ModelFamilyDeepSeek},
		{"qwen3-coder-480b", ModelFamilyQwen},
		{"meta-llama/llama-4-maverick", ModelFamilyMeta},
		{"grok-3-mini", ModelFamilyXAI},
		{"codestral-latest", ModelFamilyMistral},
		{"acme/internal-coder-v2", "acme"},
		{"custom-coder-1", "custom"},
	}
	for _, tc := range cases {
		if got := NormalizeModelFamily(tc.raw); got != tc.want {
			t.Errorf("NormalizeModelFamily(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

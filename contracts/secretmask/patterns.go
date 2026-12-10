package secretmask

import (
	"regexp"
	"strings"
)

const RedactedPlaceholder = "[REDACTED]"

var commonSecretPatterns = []*regexp.Regexp{
	// PEM private key blocks.
	regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
	// Gitslice API keys, session tokens, agent invites, run tokens, and edge read tokens.
	regexp.MustCompile(`\b(?:gsk|clitok|websess|gsi)_[A-Za-z0-9_-]{16,}\b`),
	regexp.MustCompile(`\b(?:gsar|gstr)_[A-Za-z0-9._-]{15,}[A-Za-z0-9_-]\b`),
	regexp.MustCompile(`\bgse1\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{16,}\b`),
	// Anthropic & OpenAI API keys.
	regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{16,}\b`),
	regexp.MustCompile(`\bsk-(?:proj-|svcacct-)?[A-Za-z0-9_-]{20,}\b`),
	// GitHub tokens.
	regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{22,}\b`),
	// AWS access key IDs.
	regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
	// Google API keys.
	regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`),
	// Slack tokens.
	regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}\b`),
	// JWTs (header.payload.signature).
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`),
}

// bearerHeaderPattern redacts "Authorization: Bearer <token>" while preserving the header label.
var bearerHeaderPattern = regexp.MustCompile(`(?i)(\b(?:authorization\s*[:=]\s*)?bearer\s+)([A-Za-z0-9._~+/=-]{12,})`)

// urlCredentialsPattern redacts passwords in connection URLs (e.g. postgres://user:pass@host).
var urlCredentialsPattern = regexp.MustCompile(`\b([a-z][a-z0-9+.-]*://[^/\s:@]+:)([^/\s@]+)(@)`)

// envSecretPattern redacts KEY=VALUE assignments for common secret variable names.
var envSecretPattern = regexp.MustCompile(`(?i)\b([A-Z0-9_]*(?:SECRET|TOKEN|PASSWORD|PASSWD|API_KEY|APIKEY|PRIVATE_KEY|ACCESS_KEY|AUTH_KEY)[A-Z0-9_]*\s*[:=]\s*["']?)([^\s"'` + "`" + `,;]{8,})(["']?)`)

// RedactCommonSecrets scrubs well-known credential patterns (API keys, JWTs,
// PEM private keys, Bearer headers, URL passwords, and secret env assignments)
// from text. It reports whether any replacement was made.
func RedactCommonSecrets(text string) (string, bool) {
	if text == "" {
		return "", false
	}
	out := text
	for _, re := range commonSecretPatterns {
		out = re.ReplaceAllString(out, RedactedPlaceholder)
	}
	out = bearerHeaderPattern.ReplaceAllString(out, "${1}"+RedactedPlaceholder)
	out = urlCredentialsPattern.ReplaceAllString(out, "${1}"+RedactedPlaceholder+"${3}")
	out = envSecretPattern.ReplaceAllStringFunc(out, func(match string) string {
		sub := envSecretPattern.FindStringSubmatch(match)
		if len(sub) < 4 {
			return match
		}
		val := sub[2]
		// Skip obvious placeholders and env variable references like $TOKEN or ${SECRET}.
		if strings.HasPrefix(val, "$") || strings.Contains(val, RedactedPlaceholder) || strings.HasPrefix(val, "<") {
			return match
		}
		return sub[1] + RedactedPlaceholder + sub[3]
	})
	return out, out != text
}

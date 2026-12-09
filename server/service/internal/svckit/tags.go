package svckit

import (
	"fmt"
	"strings"
)

// MaxTagNameLength bounds Git-compatible slice tag and release tag names.
const MaxTagNameLength = 200

// ValidateTagName applies the subset of git check-ref-format rules a tag
// needs, so every tag can be published as refs/tags/<name>.
func ValidateTagName(name string) error {
	if name == "" {
		return fmt.Errorf("name is required")
	}
	if len(name) > MaxTagNameLength {
		return fmt.Errorf("name must be %d characters or fewer", MaxTagNameLength)
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '_', r == '-', r == '+', r == '/':
		default:
			return fmt.Errorf("only letters, digits, '.', '_', '-', '+' and '/' are allowed")
		}
	}
	if strings.Contains(name, "..") || strings.Contains(name, "//") {
		return fmt.Errorf("'..' and '//' are not allowed")
	}
	if strings.HasPrefix(name, "-") || strings.HasSuffix(name, ".") {
		return fmt.Errorf("must not start with '-' or end with '.'")
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return fmt.Errorf("each '/'-separated part must be non-empty, not start with '.', and not end with '.lock'")
		}
	}
	return nil
}

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPublicCommandsAreDocumentedInCLIReference ensures every non-hidden
// top-level Cobra command (excluding built-ins like help/completion) is
// mentioned in web/src/routes/doc/cliReferenceData.ts so new CLI commands
// never ship without CLI reference documentation (see AGENTS.md).
func TestPublicCommandsAreDocumentedInCLIReference(t *testing.T) {
	refPath := filepath.Join("..", "..", "web", "src", "routes", "doc", "cliReferenceData.ts")
	raw, err := os.ReadFile(refPath)
	if err != nil {
		t.Fatalf("read %s: %v", refPath, err)
	}
	corpus := string(raw)

	// Built-in or intentionally omitted top-level commands.
	allowUnlisted := map[string]bool{
		"help":       true,
		"completion": true,
	}

	root := (Runner{}).rootCommand()
	for _, cmd := range root.Commands() {
		if cmd.Hidden || allowUnlisted[cmd.Name()] {
			continue
		}
		candidates := append([]string{cmd.Name()}, cmd.Aliases...)
		found := false
		for _, name := range candidates {
			if strings.Contains(corpus, "gs "+name) || strings.Contains(corpus, "| "+name) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("public CLI command %q (aliases: %v) is not documented in web/src/routes/doc/cliReferenceData.ts (see AGENTS.md Feature Surface Checklist)", cmd.Name(), cmd.Aliases)
		}
	}
}

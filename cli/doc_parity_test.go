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
	var raw []byte
	var err error
	for _, candidate := range []string{
		filepath.Join("..", "web", "src", "routes", "doc", "cliReferenceData.ts"),
		filepath.Join("..", "..", "web", "src", "routes", "doc", "cliReferenceData.ts"),
	} {
		if raw, err = os.ReadFile(candidate); err == nil {
			break
		}
	}
	if err != nil {
		t.Skipf("web/src/routes/doc/cliReferenceData.ts not present in this checkout (narrow cli slice): %v", err)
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

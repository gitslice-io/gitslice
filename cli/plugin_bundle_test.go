package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDistributableGitslicePluginBundleValidAndSynced(t *testing.T) {
	var pluginRoot string
	for _, candidate := range []string{
		filepath.Join("..", "plugins", "gitslice"),
		filepath.Join("..", "..", "plugins", "gitslice"),
	} {
		if _, err := os.Stat(candidate); err == nil {
			pluginRoot = candidate
			break
		}
	}
	if pluginRoot == "" {
		t.Skip("plugins/gitslice not present in this checkout (narrow cli slice)")
	}

	// Validate JSON manifests parse cleanly.
	for _, rel := range []string{
		".claude-plugin/plugin.json",
		".mcp.json",
		"hooks/hooks.json",
	} {
		full := filepath.Join(pluginRoot, filepath.FromSlash(rel))
		raw, err := os.ReadFile(full)
		if err != nil {
			t.Fatalf("read %s: %v", full, err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("invalid JSON in %s: %v", full, err)
		}
		if len(doc) == 0 {
			t.Fatalf("empty JSON object in %s", full)
		}
	}

	// Verify plugin.json points to existing relative files.
	pluginManifestRaw, err := os.ReadFile(filepath.Join(pluginRoot, ".claude-plugin", "plugin.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Name       string `json:"name"`
		Skills     string `json:"skills"`
		Hooks      string `json:"hooks"`
		MCPServers string `json:"mcpServers"`
	}
	if err := json.Unmarshal(pluginManifestRaw, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Name != "gitslice" {
		t.Fatalf("plugin name = %q, want gitslice", manifest.Name)
	}
	for _, relRef := range []string{manifest.Skills, manifest.Hooks, manifest.MCPServers} {
		target := filepath.Join(pluginRoot, filepath.FromSlash(relRef))
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("plugin.json references missing path %q (%s): %v", relRef, target, err)
		}
	}

	// Verify plugin SKILL.md stays in sync with web/public/SKILL.md.
	pluginSkill, err := os.ReadFile(filepath.Join(pluginRoot, "skills", "gitslice", "SKILL.md"))
	if err != nil {
		t.Fatalf("read plugin SKILL.md: %v", err)
	}
	var pubSkill []byte
	for _, candidate := range []string{
		filepath.Join("..", "web", "public", "SKILL.md"),
		filepath.Join("..", "..", "web", "public", "SKILL.md"),
	} {
		if pubSkill, err = os.ReadFile(candidate); err == nil {
			break
		}
	}
	if err != nil {
		t.Skipf("web/public/SKILL.md not present in this checkout: %v", err)
	}
	if string(pluginSkill) != string(pubSkill) {
		t.Fatalf("plugins/gitslice/skills/gitslice/SKILL.md is out of sync with web/public/SKILL.md")
	}

	// Verify README documents all 5 harnesses.
	readme, err := os.ReadFile(filepath.Join(pluginRoot, "README.md"))
	if err != nil {
		t.Fatalf("read plugin README.md: %v", err)
	}
	readmeText := string(readme)
	for _, want := range []string{".claude/skills/", ".agents/skills/", ".codex/skills/", ".agent/skills/", ".opencode/skills/", ".pi/skills/"} {
		if !strings.Contains(readmeText, want) {
			t.Errorf("plugins/gitslice/README.md missing skill path %q", want)
		}
	}
}

package agentconfig

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseValidAgentConfig(t *testing.T) {
	src := []byte(`version: 1
harnesses: [claude, codex, agy, opencode, pi]
guides:
  - docs/architecture.md
  - ./api/README.md
  - docs/architecture.md
ignore:
  - "**/*.pb.go"
  - "web/dist/**"
verify:
  - name: unit
    run: "go test ./internal/..."
    working_dir: "gitslice"
  - "go vet ./..."
skills:
  - skills/gitslice/SKILL.md
mcp:
  enabled: true
  endpoint: https://gitslice.io/mcp
  slice: acme/payments
`)
	got, err := Parse("/acme/payments", src)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if got.Dir != "/acme/payments" {
		t.Fatalf("Dir = %q, want /acme/payments", got.Dir)
	}
	if want := []string{"docs/architecture.md", "api/README.md"}; !reflect.DeepEqual(got.Guides, want) {
		t.Fatalf("Guides = %v, want %v", got.Guides, want)
	}
	if want := []string{"**/*.pb.go", "web/dist/**"}; !reflect.DeepEqual(got.Ignore, want) {
		t.Fatalf("Ignore = %v, want %v", got.Ignore, want)
	}
	if len(got.Verify) != 2 {
		t.Fatalf("Verify len = %d, want 2", len(got.Verify))
	}
	if got.Verify[0] != (VerifyCommand{Name: "unit", Run: "go test ./internal/...", WorkingDir: "gitslice"}) {
		t.Fatalf("Verify[0] = %+v", got.Verify[0])
	}
	if got.Verify[1] != (VerifyCommand{Run: "go vet ./..."}) {
		t.Fatalf("Verify[1] = %+v", got.Verify[1])
	}
	if want := []string{"skills/gitslice/SKILL.md"}; !reflect.DeepEqual(got.Skills, want) {
		t.Fatalf("Skills = %v, want %v", got.Skills, want)
	}
	if got.MCP == nil || !got.MCP.Enabled || got.MCP.Endpoint != "https://gitslice.io/mcp" || got.MCP.Slice != "acme/payments" {
		t.Fatalf("MCP = %+v", got.MCP)
	}
	if !reflect.DeepEqual(got.Harnesses, AllHarnesses) {
		t.Fatalf("Harnesses = %v, want %v", got.Harnesses, AllHarnesses)
	}
}

func TestParseMCPShorthandAndHarnessesAll(t *testing.T) {
	t.Run("bool true", func(t *testing.T) {
		got, err := Parse("", []byte("version: 1\nharnesses: [all]\nmcp: true\n"))
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		if got.MCP == nil || !got.MCP.Enabled || got.MCP.Endpoint != "" {
			t.Fatalf("MCP = %+v", got.MCP)
		}
		if !reflect.DeepEqual(got.Harnesses, AllHarnesses) {
			t.Fatalf("Harnesses = %v, want %v", got.Harnesses, AllHarnesses)
		}
	})
	t.Run("bool false", func(t *testing.T) {
		got, err := Parse("", []byte("version: 1\nmcp: false\n"))
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		if got.MCP == nil || got.MCP.Enabled {
			t.Fatalf("MCP = %+v, want Enabled=false", got.MCP)
		}
	})
	t.Run("endpoint string shorthand", func(t *testing.T) {
		got, err := Parse("", []byte("version: 1\nmcp: https://gitslice.io/mcp\n"))
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		if got.MCP == nil || !got.MCP.Enabled || got.MCP.Endpoint != "https://gitslice.io/mcp" {
			t.Fatalf("MCP = %+v", got.MCP)
		}
	})
	t.Run("stdio endpoint", func(t *testing.T) {
		got, err := Parse("", []byte("version: 1\nmcp:\n  endpoint: stdio\n"))
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		if got.MCP == nil || !got.MCP.Enabled || got.MCP.Endpoint != "stdio" {
			t.Fatalf("MCP = %+v", got.MCP)
		}
	})
}

func TestParseInvalidAgentConfig(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name:    "missing version",
			yaml:    "guides: [README.md]\n",
			wantErr: "version must be 1",
		},
		{
			name:    "unknown top-level field",
			yaml:    "version: 1\nbogus: true\n",
			wantErr: "not found in type",
		},
		{
			name:    "guide parent traversal",
			yaml:    "version: 1\nguides: [../secrets.md]\n",
			wantErr: "must stay inside the folder",
		},
		{
			name:    "guide absolute path",
			yaml:    "version: 1\nguides: [/etc/passwd]\n",
			wantErr: "relative path",
		},
		{
			name:    "ignore leading slash",
			yaml:    "version: 1\nignore: [\"/vendor/**\"]\n",
			wantErr: "invalid path glob",
		},
		{
			name:    "ignore parent traversal",
			yaml:    "version: 1\nignore: [\"../vendor/**\"]\n",
			wantErr: "invalid path glob",
		},
		{
			name:    "verify empty run",
			yaml:    "version: 1\nverify:\n  - name: lint\n    run: \"\"\n",
			wantErr: "run command is required",
		},
		{
			name:    "verify unknown field",
			yaml:    "version: 1\nverify:\n  - run: \"go test\"\n    extra: 1\n",
			wantErr: "not found in type",
		},
		{
			name:    "verify working_dir escapes",
			yaml:    "version: 1\nverify:\n  - run: \"go test\"\n    working_dir: \"../other\"\n",
			wantErr: "relative path inside the folder",
		},
		{
			name:    "duplicate verify name",
			yaml:    "version: 1\nverify:\n  - name: unit\n    run: \"go test ./...\"\n  - name: unit\n    run: \"go vet ./...\"\n",
			wantErr: "duplicate verify command name",
		},
		{
			name:    "invalid mcp endpoint",
			yaml:    "version: 1\nmcp:\n  endpoint: ftp://bad.example.com\n",
			wantErr: "mcp.endpoint",
		},
		{
			name:    "unknown harness",
			yaml:    "version: 1\nharnesses: [claude, mystery]\n",
			wantErr: "unknown harness",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse("/acme/app", []byte(tc.yaml))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestHarnessSkillDirs(t *testing.T) {
	want := map[string][]string{
		HarnessClaude:   {".claude/skills"},
		HarnessCodex:    {".agents/skills", ".codex/skills"},
		HarnessAGY:      {".agent/skills"},
		HarnessOpenCode: {".opencode/skills"},
		HarnessPi:       {".pi/skills"},
	}
	for h, expected := range want {
		if got := HarnessSkillDirs(h); !reflect.DeepEqual(got, expected) {
			t.Errorf("HarnessSkillDirs(%q) = %v, want %v", h, got, expected)
		}
	}
}

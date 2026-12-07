package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/internal/cmd/skill"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func readPublicSkillMD(t *testing.T) []byte {
	t.Helper()
	var pubBytes []byte
	var err error
	for _, candidate := range []string{
		filepath.Join("..", "web", "public", "SKILL.md"),
		filepath.Join("..", "..", "web", "public", "SKILL.md"),
	} {
		if pubBytes, err = os.ReadFile(candidate); err == nil {
			return pubBytes
		}
	}
	t.Skipf("web/public/SKILL.md not present in this checkout (narrow cli slice): %v", err)
	return nil
}

func servePublicSkill(t *testing.T) (string, string) {
	t.Helper()
	pubBytes := readPublicSkillMD(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/SKILL.md" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		_, _ = w.Write(pubBytes)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, string(pubBytes)
}

func TestPublicSKILLMDFrontmatter(t *testing.T) {
	pubBytes := readPublicSkillMD(t)
	if !strings.HasPrefix(string(pubBytes), "---\nname: gitslice\n") {
		t.Fatalf("SKILL.md missing YAML frontmatter with name: gitslice")
	}
}

func TestSkillInstallAndPrint(t *testing.T) {
	webURL, wantSkill := servePublicSkill(t)
	t.Setenv("GS_WEB_URL", webURL)

	t.Run("print text and json", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		r := Runner{Home: t.TempDir(), Stdout: &stdout, Stderr: &stderr}
		if err := r.Run(context.Background(), []string{"skill", "print"}); err != nil {
			t.Fatalf("skill print: %v\n%s", err, stderr.String())
		}
		if stdout.String() != wantSkill {
			t.Fatalf("skill print output did not match public SKILL.md")
		}

		stdout.Reset()
		if err := r.Run(context.Background(), []string{"skill", "print", "--json"}); err != nil {
			t.Fatalf("skill print --json: %v", err)
		}
		var payload struct {
			Name      string `json:"name"`
			SourceURL string `json:"source_url"`
			Content   string `json:"content"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if payload.Name != "gitslice" || payload.Content != wantSkill || payload.SourceURL != webURL+"/SKILL.md" {
			t.Fatalf("unexpected json payload: name=%q source=%q len=%d", payload.Name, payload.SourceURL, len(payload.Content))
		}
	})

	t.Run("install auto detects existing harness dirs and falls back to .agents", func(t *testing.T) {
		home := t.TempDir()
		var stdout, stderr bytes.Buffer
		r := Runner{Home: home, Stdout: &stdout, Stderr: &stderr}
		if err := r.Run(context.Background(), []string{"skill", "install", "--json"}); err != nil {
			t.Fatalf("skill install fallback: %v\n%s", err, stderr.String())
		}
		var res skill.InstallResult
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		wantFallback := filepath.Join(home, ".agents", "skills", "gitslice", "SKILL.md")
		if len(res.Installed) != 1 || res.Installed[0] != wantFallback || res.SourceURL != webURL+"/SKILL.md" {
			t.Fatalf("fallback installed = %+v, want [%s]", res, wantFallback)
		}

		// Now add ~/.claude and ~/.gemini and re-run auto.
		for _, dir := range []string{".claude", ".gemini"} {
			if err := os.MkdirAll(filepath.Join(home, dir), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		stdout.Reset()
		if err := r.Run(context.Background(), []string{"skill", "install", "--json"}); err != nil {
			t.Fatalf("skill install detected: %v", err)
		}
		res = skill.InstallResult{}
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		if len(res.Installed) != 3 {
			t.Fatalf("expected 3 installed targets (.agents, .claude, .gemini), got %v", res.Installed)
		}
		for _, p := range res.Installed {
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("read installed skill %s: %v", p, err)
			}
			if string(data) != wantSkill {
				t.Fatalf("installed skill content mismatch at %s", p)
			}
		}
	})

	t.Run("install project", func(t *testing.T) {
		projectDir := t.TempDir()
		var stdout, stderr bytes.Buffer
		r := Runner{Home: t.TempDir(), Dir: projectDir, Stdout: &stdout, Stderr: &stderr}
		if err := r.Run(context.Background(), []string{"skill", "install", "--project", "--json"}); err != nil {
			t.Fatalf("skill install --project: %v", err)
		}
		want := filepath.Join(projectDir, ".agents", "skills", "gitslice", "SKILL.md")
		if _, err := os.Stat(want); err != nil {
			t.Fatalf("expected project skill at %s: %v", want, err)
		}
	})

	t.Run("update and upgrade aliases work", func(t *testing.T) {
		for _, alias := range []string{"update", "upgrade"} {
			home := t.TempDir()
			var stdout, stderr bytes.Buffer
			r := Runner{Home: home, Stdout: &stdout, Stderr: &stderr}
			if err := r.Run(context.Background(), []string{"skill", alias, "--json"}); err != nil {
				t.Fatalf("skill %s: %v\n%s", alias, err, stderr.String())
			}
			var res skill.InstallResult
			if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
				t.Fatal(err)
			}
			if len(res.Installed) != 1 {
				t.Fatalf("skill %s installed = %v, want 1 path", alias, res.Installed)
			}
		}
	})

	t.Run("rejects non-skill HTTP responses", func(t *testing.T) {
		badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("<html>not a skill</html>"))
		}))
		t.Cleanup(badSrv.Close)
		var stdout, stderr bytes.Buffer
		r := Runner{Home: t.TempDir(), Stdout: &stdout, Stderr: &stderr}
		err := r.Run(context.Background(), []string{"skill", "print", "--web-url", badSrv.URL})
		if err == nil || !isUserErrorCode(err, "skill_invalid") {
			t.Fatalf("expected skill_invalid error, got %v", err)
		}
	})
}

func TestSchemaCommandFilterAndRemediationFields(t *testing.T) {
	var stdout, stderr bytes.Buffer
	r := Runner{Home: t.TempDir(), Stdout: &stdout, Stderr: &stderr}
	if err := r.Run(context.Background(), []string{"schema", "auth", "join"}); err != nil {
		t.Fatalf("gs schema auth join: %v\n%s", err, stderr.String())
	}
	var doc parsedSchemaDoc
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(doc.Commands) != 1 || !strings.HasPrefix(doc.Commands[0].Use, "gs auth join") {
		t.Fatalf("filtered commands = %+v; want only gs auth join", doc.Commands)
	}
	shape, _ := doc.ErrorOutput["shape"].(map[string]any)
	errFields, _ := shape["error"].(map[string]any)
	if errFields["remediation_command"] == nil || errFields["remediation_url"] == nil {
		t.Fatalf("error_output missing remediation fields: %+v", errFields)
	}

	stdout.Reset()
	err := r.Run(context.Background(), []string{"schema", "definitely-not-a-command"})
	if err == nil || !isUserErrorCode(err, "not_found") {
		t.Fatalf("expected not_found error for unknown schema filter, got %v", err)
	}
}

func TestStructuredErrorRemediationFields(t *testing.T) {
	r := Runner{Home: t.TempDir()}

	unauthErr := r.unauthenticatedCommandError(grpcstatus.Error(codes.Unauthenticated, "unauthenticated"))
	classified := classifyError(unauthErr)
	if classified.Error.RemediationCommand == "" || classified.Error.RemediationURL == "" {
		t.Fatalf("unauthenticated error missing remediation: %+v", classified.Error)
	}

	permErr := r.permissionDeniedCommandError(grpcstatus.Error(codes.PermissionDenied, "permission denied"))
	classified = classifyError(permErr)
	if classified.Error.RemediationCommand != "gs doctor" || !strings.HasSuffix(classified.Error.RemediationURL, "/claims") {
		t.Fatalf("permission_denied remediation unexpected: %+v", classified.Error)
	}

	mcpErr := mcpToolError(userError("not_in_workspace", "not in a gitslice workspace", "Run gs init"))
	if mcpErr["remediation_command"] != "gs init <account/slice>" {
		t.Fatalf("mcpToolError remediation_command = %v", mcpErr["remediation_command"])
	}
}

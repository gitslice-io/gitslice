package skill

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"google.golang.org/grpc"
)

type stubApp struct {
	stdout bytes.Buffer
	stderr bytes.Buffer
	home   string
	cwd    string
}

func (a *stubApp) Stdin() io.Reader                              { return strings.NewReader("") }
func (a *stubApp) Stdout() io.Writer                             { return &a.stdout }
func (a *stubApp) Stderr() io.Writer                             { return &a.stderr }
func (a *stubApp) Cwd() string                                   { return a.cwd }
func (a *stubApp) HomeDir() string                               { return a.home }
func (a *stubApp) UserConfigPath() string                        { return filepath.Join(a.home, ".gitslice", "config.json") }
func (a *stubApp) Version() string                               { return "dev" }
func (a *stubApp) Getenv(key string) string                      { return os.Getenv(key) }
func (a *stubApp) ColorEnabled(clibase.Options) bool             { return false }
func (a *stubApp) ReadUserConfig() (workspace.UserConfig, error) { return workspace.UserConfig{}, nil }
func (a *stubApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return workspace.UserConfig{}, nil
}
func (a *stubApp) WriteUserConfig(workspace.UserConfig) error { return nil }
func (a *stubApp) ReadWorkspaceConfig() (workspace.Config, error) {
	return workspace.Config{}, os.ErrNotExist
}
func (a *stubApp) ResolveCommitLogPath(raw string) (string, error) { return raw, nil }
func (a *stubApp) WithSession(context.Context, func(clibase.Session) error) error {
	return nil
}
func (a *stubApp) DialServer(context.Context, string) (*grpc.ClientConn, error) { return nil, nil }
func (a *stubApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return clibase.WriteJSONOutput(&a.stdout, opts, v)
}

func TestSkillPrintInstallAndRefresh(t *testing.T) {
	const (
		skillV1 = "---\nname: gitslice\n---\n# v1\n"
		skillV2 = "---\nname: gitslice\n---\n# v2\n"
		etagV1  = `"v1"`
		etagV2  = `"v2"`
	)
	var currentContent atomic.Value
	var currentETag atomic.Value
	currentContent.Store(skillV1)
	currentETag.Store(etagV1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/SKILL.md" {
			http.NotFound(w, r)
			return
		}
		etag := currentETag.Load().(string)
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write([]byte(currentContent.Load().(string)))
	}))
	t.Cleanup(srv.Close)

	home := t.TempDir()
	projectDir := t.TempDir()
	app := &stubApp{home: home, cwd: projectDir}

	// Print text.
	opts := &clibase.Options{Format: "text"}
	cmd := NewCommand(app, opts)
	cmd.SetArgs([]string{"print", "--web-url", srv.URL})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("skill print: %v", err)
	}
	if app.stdout.String() != skillV1 {
		t.Fatalf("print output = %q, want %q", app.stdout.String(), skillV1)
	}

	// Install fallback into ~/.agents when no harness directories exist.
	app.stdout.Reset()
	opts = &clibase.Options{Format: "json"}
	cmd = NewCommand(app, opts)
	cmd.SetArgs([]string{"install", "--web-url", srv.URL})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("skill install: %v", err)
	}
	var res InstallResult
	if err := json.Unmarshal(app.stdout.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal install: %v", err)
	}
	wantPath := filepath.Join(home, ".agents", "skills", "gitslice", "SKILL.md")
	if len(res.Installed) != 1 || res.Installed[0] != wantPath {
		t.Fatalf("installed = %v, want [%s]", res.Installed, wantPath)
	}

	// Project install via alias "update".
	app.stdout.Reset()
	cmd = NewCommand(app, opts)
	cmd.SetArgs([]string{"update", "--project", "--web-url", srv.URL})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("skill update --project: %v", err)
	}
	projPath := filepath.Join(projectDir, ".agents", "skills", "gitslice", "SKILL.md")
	if data, err := os.ReadFile(projPath); err != nil || string(data) != skillV1 {
		t.Fatalf("project skill = %q, err=%v", string(data), err)
	}

	// RefreshInstalled respects 304 Not Modified, then updates when content changes.
	updated, gotETag, ok := RefreshInstalled(home, context.Background(), srv.URL, etagV1, 5*time.Second)
	if !ok || len(updated) != 0 || gotETag != etagV1 {
		t.Fatalf("expected 304 no-op, got updated=%v etag=%q ok=%v", updated, gotETag, ok)
	}
	currentContent.Store(skillV2)
	currentETag.Store(etagV2)
	updated = RefreshAndRecord(home, context.Background(), srv.URL, 5*time.Second)
	if len(updated) != 1 || updated[0] != wantPath {
		t.Fatalf("RefreshAndRecord updated = %v, want [%s]", updated, wantPath)
	}
	if data, err := os.ReadFile(wantPath); err != nil || string(data) != skillV2 {
		t.Fatalf("refreshed skill = %q, err=%v", string(data), err)
	}

	// Invalid document returns skill_invalid.
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html>not a skill</html>"))
	}))
	t.Cleanup(badSrv.Close)
	if _, _, err := FetchMarkdown(context.Background(), badSrv.URL); !clibase.IsUserErrorCode(err, "skill_invalid") {
		t.Fatalf("expected skill_invalid, got %v", err)
	}
}

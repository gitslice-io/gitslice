package upgrade

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/selfupdate"
	"gitslice.io/gitslice/cli/internal/workspace"
	"google.golang.org/grpc"
)

type stubApp struct {
	stdout  bytes.Buffer
	stderr  bytes.Buffer
	home    string
	version string
}

func (a *stubApp) Stdin() io.Reader                              { return strings.NewReader("") }
func (a *stubApp) Stdout() io.Writer                             { return &a.stdout }
func (a *stubApp) Stderr() io.Writer                             { return &a.stderr }
func (a *stubApp) Cwd() string                                   { return a.home }
func (a *stubApp) HomeDir() string                               { return a.home }
func (a *stubApp) UserConfigPath() string                        { return filepath.Join(a.home, ".gitslice", "config.json") }
func (a *stubApp) Version() string                               { return a.version }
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

func TestVersionCommandTextAndJSON(t *testing.T) {
	app := &stubApp{home: t.TempDir(), version: "v0.1.0"}
	opts := &clibase.Options{Format: "text"}
	deps := VersionDeps{
		Info: func() VersionOutput {
			return VersionOutput{Version: "v0.1.0", Commit: "abc123", GoVersion: "go1.26"}
		},
		LatestKnownRelease: func(context.Context) string { return "v9.9.9" },
		UpgradeHint:        func() string { return "gs upgrade" },
	}
	cmd := NewVersionCommand(app, opts, deps)
	if _, ok := clibase.SchemaOutputTypeForCommand(cmd); !ok {
		t.Fatal("expected version command to register schema output type")
	}
	if err := cmd.Execute(); err != nil {
		t.Fatalf("version text failed: %v", err)
	}
	text := app.stdout.String()
	if !strings.Contains(text, "gs version v0.1.0\n") || !strings.Contains(text, "update: v9.9.9 is available; run gs upgrade\n") {
		t.Fatalf("unexpected text output:\n%s", text)
	}

	app.stdout.Reset()
	opts = &clibase.Options{Format: "json", JSONFields: []string{"version", "go_version"}}
	cmd = NewVersionCommand(app, opts, deps)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("version json failed: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(app.stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal json: %v\n%s", err, app.stdout.String())
	}
	if len(got) != 2 || got["version"] != "v0.1.0" || got["go_version"] != "go1.26" {
		t.Fatalf("unexpected json output: %#v", got)
	}
}

func TestUpgradeCheckAndReplace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake release")
	}
	asset, err := selfupdate.ReleaseAsset(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skip(err)
	}
	script := []byte("#!/bin/sh\necho '{\"version\":\"v9.9.9\"}'\n")
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "gs", Mode: 0o755, Size: int64(len(script)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(script); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	archive := buf.Bytes()
	sum := sha256.Sum256(archive)
	sums := hex.EncodeToString(sum[:]) + "  " + asset + "\n"

	mux := http.NewServeMux()
	mux.HandleFunc("/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/releases/tag/v9.9.9", http.StatusFound)
	})
	mux.HandleFunc("/releases/tag/v9.9.9", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("/releases/download/v9.9.9/"+asset, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(archive) })
	mux.HandleFunc("/releases/download/v9.9.9/checksums.txt", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(sums)) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Setenv("GS_DOWNLOAD_BASE", srv.URL+"/releases")
	t.Setenv("GS_DISABLE_SELF_UPDATE", "")

	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	targetBin := filepath.Join(dir, "gs")
	oldScript := "#!/bin/sh\necho '{\"version\":\"v1.2.3\"}'\n"
	if err := os.WriteFile(targetBin, []byte(oldScript), 0o755); err != nil {
		t.Fatal(err)
	}

	app := &stubApp{home: t.TempDir(), version: "v1.2.3"}
	opts := &clibase.Options{Format: "text"}
	cmd := NewUpgradeCommand(app, opts, UpgradeDeps{
		RefreshSkills: func(context.Context) []string { return []string{"/tmp/SKILL.md"} },
	})
	cmd.SetArgs([]string{"--check", "--path", targetBin})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("upgrade --check: %v", err)
	}
	if !strings.Contains(app.stdout.String(), "gs v1.2.3 is installed; v9.9.9 is available") {
		t.Fatalf("unexpected check output: %s", app.stdout.String())
	}

	app.stdout.Reset()
	opts = &clibase.Options{Format: "json"}
	cmd = NewUpgradeCommand(app, opts, UpgradeDeps{
		RefreshSkills: func(context.Context) []string { return []string{"/tmp/SKILL.md"} },
	})
	cmd.SetArgs([]string{"--path", targetBin})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("upgrade replace: %v", err)
	}
	var out Output
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal upgrade: %v\n%s", err, app.stdout.String())
	}
	if !out.Upgraded || out.Current != "v1.2.3" || out.Target != "v9.9.9" || len(out.SkillsUpdated) != 1 {
		t.Fatalf("unexpected upgrade output: %+v", out)
	}
	gotBin, _ := os.ReadFile(targetBin)
	if !strings.Contains(string(gotBin), "v9.9.9") {
		t.Fatalf("binary not replaced: %q", string(gotBin))
	}

	// GS_DISABLE_SELF_UPDATE disables upgrade cleanly.
	t.Setenv("GS_DISABLE_SELF_UPDATE", "1")
	err = RunUpgrade(app, context.Background(), clibase.Options{Format: "text"}, Request{Check: true, Path: targetBin})
	if !clibase.IsUserErrorCode(err, "self_update_disabled") {
		t.Fatalf("expected self_update_disabled, got %v", err)
	}
}

func TestVersionInfoFallback(t *testing.T) {
	info := VersionInfo("", "", "")
	if info.Version == "" || info.GoVersion == "" {
		t.Fatalf("unexpected VersionInfo: %+v", info)
	}
	explicit := VersionInfo("v1.0.0", "deadbeef", "2026-01-01")
	if explicit.Version != "v1.0.0" || explicit.Commit != "deadbeef" || explicit.BuildDate != "2026-01-01" {
		t.Fatalf("unexpected explicit VersionInfo: %+v", explicit)
	}
}

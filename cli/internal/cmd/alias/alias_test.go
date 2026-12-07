package alias

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"google.golang.org/grpc"
)

type stubApp struct {
	stdout bytes.Buffer
	stderr bytes.Buffer
	home   string
	cfg    workspace.UserConfig
}

func (a *stubApp) Stdin() io.Reader                                     { return strings.NewReader("") }
func (a *stubApp) Stdout() io.Writer                                    { return &a.stdout }
func (a *stubApp) Stderr() io.Writer                                    { return &a.stderr }
func (a *stubApp) Cwd() string                                          { return a.home }
func (a *stubApp) HomeDir() string                                      { return a.home }
func (a *stubApp) UserConfigPath() string                               { return filepath.Join(a.home, ".gitslice", "config.json") }
func (a *stubApp) Version() string                                      { return "dev" }
func (a *stubApp) Getenv(key string) string                             { return os.Getenv(key) }
func (a *stubApp) ColorEnabled(clibase.Options) bool                    { return false }
func (a *stubApp) ReadUserConfig() (workspace.UserConfig, error)        { return a.cfg, nil }
func (a *stubApp) ReadPartialUserConfig() (workspace.UserConfig, error) { return a.cfg, nil }
func (a *stubApp) WriteUserConfig(cfg workspace.UserConfig) error       { a.cfg = cfg; return nil }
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

func TestAliasCommandLifecycleAndExpansion(t *testing.T) {
	app := &stubApp{home: t.TempDir()}
	opts := &clibase.Options{Format: "json"}

	run := func(args ...string) error {
		app.stdout.Reset()
		app.stderr.Reset()
		root := &cobra.Command{Use: "gs", SilenceUsage: true, SilenceErrors: true}
		root.AddCommand(&cobra.Command{Use: "customcmd", Aliases: []string{"cc"}, Short: "custom"})
		root.AddCommand(NewCommand(app, opts))
		root.SetArgs(args)
		return root.Execute()
	}

	if err := run("alias", "list"); err != nil {
		t.Fatalf("alias list failed: %v", err)
	}
	var listed struct {
		Aliases []EntryOutput `json:"aliases"`
	}
	if err := json.Unmarshal(app.stdout.Bytes(), &listed); err != nil {
		t.Fatalf("unmarshal list: %v\n%s", err, app.stdout.String())
	}
	if len(listed.Aliases) != 0 {
		t.Fatalf("expected empty aliases, got %#v", listed.Aliases)
	}

	opts.Format = "text"
	if err := run("alias", "set", "who", `status --local --json "hello world"`); err != nil {
		t.Fatalf("alias set failed: %v", err)
	}
	if !strings.Contains(app.stdout.String(), "set alias who:") {
		t.Fatalf("unexpected set output: %q", app.stdout.String())
	}

	expanded, err := ExpandArgs(app, []string{"--json=version", "who", "--extra"})
	if err != nil {
		t.Fatalf("ExpandArgs failed: %v", err)
	}
	want := []string{"--json=version", "status", "--local", "--json", "hello world", "--extra"}
	if !reflect.DeepEqual(expanded, want) {
		t.Fatalf("expanded = %#v, want %#v", expanded, want)
	}

	// Rejects built-in reserved name and custom root command alias.
	for _, reserved := range []string{"status", "customcmd", "cc"} {
		err := run("alias", "set", reserved, "version")
		if !clibase.IsUserErrorCode(err, "reserved_alias") {
			t.Fatalf("expected reserved_alias for %q, got %v", reserved, err)
		}
	}

	opts.Format = "json"
	if err := run("alias", "delete", "who"); err != nil {
		t.Fatalf("alias delete failed: %v", err)
	}
	var deleted map[string]any
	if err := json.Unmarshal(app.stdout.Bytes(), &deleted); err != nil {
		t.Fatalf("unmarshal delete: %v", err)
	}
	if deleted["name"] != "who" || deleted["deleted"] != true {
		t.Fatalf("unexpected delete payload: %#v", deleted)
	}
}

func TestSplitExpansionErrors(t *testing.T) {
	if _, err := SplitExpansion(`status "unterminated`); !clibase.IsUserErrorCode(err, "invalid_alias") {
		t.Fatalf("expected invalid_alias for unterminated quote, got %v", err)
	}
	if err := ValidateName("-bad"); !clibase.IsUserErrorCode(err, "invalid_alias") {
		t.Fatalf("expected invalid_alias for leading dash, got %v", err)
	}
	if idx := ExpansionIndex([]string{"--format", "json", "--quiet", "myalias", "arg"}); idx != 3 {
		t.Fatalf("ExpansionIndex = %d, want 3", idx)
	}
}

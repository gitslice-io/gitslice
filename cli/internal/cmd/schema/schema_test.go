package schema

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"slices"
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
}

func (a *stubApp) Stdin() io.Reader                              { return strings.NewReader("") }
func (a *stubApp) Stdout() io.Writer                             { return &a.stdout }
func (a *stubApp) Stderr() io.Writer                             { return &a.stderr }
func (a *stubApp) Cwd() string                                   { return "" }
func (a *stubApp) HomeDir() string                               { return "" }
func (a *stubApp) UserConfigPath() string                        { return "" }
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

type sampleOut struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func buildTestRoot(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	root := &cobra.Command{Use: "gs", SilenceUsage: true, SilenceErrors: true}
	root.PersistentFlags().String("format", "text", "output format")
	root.PersistentFlags().StringP("directory", "C", "", "working dir")

	group := &cobra.Command{Use: "widget", Aliases: []string{"w"}, Short: "Manage widgets", RunE: clibase.RequireSubcommand("widget")}
	clibase.MarkSchemaGroup(group)
	getCmd := &cobra.Command{
		Use:   "get <id>",
		Short: "Fetch one widget",
		RunE:  func(*cobra.Command, []string) error { return nil },
	}
	getCmd.Flags().BoolP("all", "a", false, "include hidden")
	clibase.WithSchemaOutput[sampleOut](getCmd)
	group.AddCommand(getCmd)

	hidden := &cobra.Command{Use: "secret-debug", Hidden: true, RunE: func(*cobra.Command, []string) error { return nil }}
	root.AddCommand(group, hidden, NewCommand(app, opts, deps))
	return root
}

func TestSchemaCommandAndFiltering(t *testing.T) {
	app := &stubApp{}
	opts := &clibase.Options{Format: "text"}
	deps := Deps{
		HelpTopics: []HelpTopic{{Name: "paths", Summary: "Path syntax"}},
	}
	root := buildTestRoot(app, opts, deps)
	root.SetArgs([]string{"schema"})
	if err := root.Execute(); err != nil {
		t.Fatalf("schema failed: %v", err)
	}

	var doc struct {
		SchemaVersion string           `json:"schema_version"`
		GlobalFlags   []map[string]any `json:"global_flags"`
		Commands      []struct {
			Use           string   `json:"use"`
			Aliases       []string `json:"aliases"`
			Args          []string `json:"args"`
			Flags         []string `json:"flags"`
			MachineOutput []string `json:"machine_output"`
		} `json:"commands"`
		HelpTopics []map[string]string `json:"help_topics"`
	}
	if err := json.Unmarshal(app.stdout.Bytes(), &doc); err != nil {
		t.Fatalf("unmarshal schema: %v\n%s", err, app.stdout.String())
	}
	if doc.SchemaVersion != "v1" {
		t.Fatalf("schema_version = %q, want v1", doc.SchemaVersion)
	}
	if len(doc.HelpTopics) != 1 || doc.HelpTopics[0]["name"] != "paths" {
		t.Fatalf("unexpected help topics: %#v", doc.HelpTopics)
	}
	var found bool
	for _, cmd := range doc.Commands {
		if strings.Contains(cmd.Use, "secret-debug") {
			t.Fatal("hidden command leaked into schema")
		}
		if cmd.Use == "gs widget get <id>" {
			found = true
			if !slices.Contains(cmd.Aliases, "gs w get <id>") {
				t.Fatalf("missing alias: %v", cmd.Aliases)
			}
			if !slices.Equal(cmd.Args, []string{"id"}) {
				t.Fatalf("args = %v, want [id]", cmd.Args)
			}
			if !slices.Contains(cmd.Flags, "--all") || !slices.Contains(cmd.Flags, "-a") {
				t.Fatalf("flags = %v", cmd.Flags)
			}
			if !slices.Equal(cmd.MachineOutput, []string{"id", "name"}) {
				t.Fatalf("machine_output = %v", cmd.MachineOutput)
			}
		}
	}
	if !found {
		t.Fatalf("expected gs widget get <id> in schema commands: %+v", doc.Commands)
	}

	// Filter by alias works, unknown filter fails with not_found.
	app.stdout.Reset()
	root = buildTestRoot(app, opts, deps)
	root.SetArgs([]string{"schema", "w", "get"})
	if err := root.Execute(); err != nil {
		t.Fatalf("filtered schema failed: %v", err)
	}
	if !strings.Contains(app.stdout.String(), `"filter": "w get"`) {
		t.Fatalf("missing filter field:\n%s", app.stdout.String())
	}

	root = buildTestRoot(app, opts, deps)
	root.SetArgs([]string{"schema", "nonexistent"})
	if err := root.Execute(); !clibase.IsUserErrorCode(err, "not_found") {
		t.Fatalf("expected not_found error, got %v", err)
	}

	if !HasDefaultCommandOutput("gs alias list") {
		t.Fatal("expected gs alias list in default command outputs")
	}
}

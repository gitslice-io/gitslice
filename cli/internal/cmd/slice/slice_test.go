package slice

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type stubApp struct {
	cwd string
	out bytes.Buffer
	err bytes.Buffer
}

func (a *stubApp) Stdin() io.Reader                              { return strings.NewReader("") }
func (a *stubApp) Stdout() io.Writer                             { return &a.out }
func (a *stubApp) Stderr() io.Writer                             { return &a.err }
func (a *stubApp) Cwd() string                                   { return a.cwd }
func (a *stubApp) HomeDir() string                               { return "" }
func (a *stubApp) UserConfigPath() string                        { return "" }
func (a *stubApp) Version() string                               { return "test" }
func (a *stubApp) Getenv(string) string                          { return "" }
func (a *stubApp) ColorEnabled(clibase.Options) bool             { return false }
func (a *stubApp) ReadUserConfig() (workspace.UserConfig, error) { return workspace.UserConfig{}, nil }
func (a *stubApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return workspace.UserConfig{}, nil
}
func (a *stubApp) WriteUserConfig(workspace.UserConfig) error { return nil }
func (a *stubApp) ReadWorkspaceConfig() (workspace.Config, error) {
	return workspace.Config{}, nil
}
func (a *stubApp) ResolveCommitLogPath(raw string) (string, error) { return raw, nil }
func (a *stubApp) WithSession(context.Context, func(clibase.Session) error) error {
	return nil
}
func (a *stubApp) DialServer(context.Context, string) (*grpc.ClientConn, error) { return nil, nil }
func (a *stubApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return clibase.WriteJSONOutput(&a.out, opts, v)
}

func TestNewCommandStructureAndSchema(t *testing.T) {
	opts := &clibase.Options{Format: "text"}
	secretStub := &cobra.Command{Use: "secret", Short: "Manage the CI secrets of one slice"}
	cmd := NewCommand(&stubApp{}, opts, Deps{SliceSecretCmd: secretStub})

	if cmd.Use != "slice" {
		t.Fatalf("Use = %q, want slice", cmd.Use)
	}
	if !clibase.IsSchemaGroupCommand(cmd) {
		t.Fatal("slice command should be marked as a schema group")
	}

	wantSubs := []string{
		"create", "list", "info", "paths", "history", "update", "delete",
		"set-runner", "secret", "share", "unshare", "leave", "members",
		"rename", "archive", "unarchive", "mirror",
	}
	seen := map[string]*cobra.Command{}
	for _, sub := range cmd.Commands() {
		seen[sub.Name()] = sub
	}
	for _, name := range wantSubs {
		if _, ok := seen[name]; !ok {
			t.Errorf("missing expected subcommand %q", name)
		}
	}

	// Verify `gs slice show` alias resolves to `slice info` and preserves schema output.
	infoCmd := seen["info"]
	if len(infoCmd.Aliases) != 1 || infoCmd.Aliases[0] != "show" {
		t.Errorf("slice info aliases = %v, want [show]", infoCmd.Aliases)
	}
	foundShow, _, err := cmd.Find([]string{"show"})
	if err != nil || foundShow != infoCmd {
		t.Errorf("cmd.Find([show]) = (%v, %v), want slice info command", foundShow, err)
	}

	// Verify schema output types on annotated subcommands.
	for _, name := range []string{"create", "info", "update", "set-runner"} {
		got, ok := clibase.SchemaOutputTypeForCommand(seen[name])
		if !ok || got != reflect.TypeFor[Output]() {
			t.Errorf("%s schema output type = (%v, %v), want Output", name, got, ok)
		}
	}
	if got, ok := clibase.SchemaOutputTypeForCommand(seen["share"]); !ok || got != reflect.TypeFor[MemberOutput]() {
		t.Errorf("share schema output type = (%v, %v), want MemberOutput", got, ok)
	}
	if got, ok := clibase.SchemaOutputTypeForCommand(seen["members"]); !ok || got != reflect.TypeFor[MembersOutput]() {
		t.Errorf("members schema output type = (%v, %v), want MembersOutput", got, ok)
	}

	// Nil SliceSecretCmd should not panic and should omit secret.
	cmdNoSecret := NewCommand(&stubApp{}, opts, Deps{})
	for _, sub := range cmdNoSecret.Commands() {
		if sub.Name() == "secret" {
			t.Fatal("unexpected secret subcommand when Deps.SliceSecretCmd is nil")
		}
	}
}

func TestExpandAndDefaultIncludedPaths(t *testing.T) {
	if got := defaultSliceIncludedPaths(&corev1.SliceRef{Account: "acme", Slice: "home"}); !reflect.DeepEqual(got, []string{"/acme"}) {
		t.Fatalf("home default paths = %v, want [/acme]", got)
	}
	if got := defaultSliceIncludedPaths(&corev1.SliceRef{Account: "acme", Slice: "api"}); !reflect.DeepEqual(got, []string{"/acme/api"}) {
		t.Fatalf("api default paths = %v, want [/acme/api]", got)
	}
	got, err := expandSliceIncludedPaths([]string{"/acme/a, /acme/b", "/acme/c"})
	if err != nil {
		t.Fatalf("expandSliceIncludedPaths: %v", err)
	}
	if !reflect.DeepEqual(got, []string{"/acme/a", "/acme/b", "/acme/c"}) {
		t.Fatalf("expanded = %v", got)
	}
	if _, err := expandSliceIncludedPaths([]string{"/acme/a,"}); !clibase.IsUserErrorCode(err, "invalid_include") {
		t.Fatalf("expected invalid_include, got %v", err)
	}
}

func TestParseOnOff(t *testing.T) {
	for _, v := range []string{"on", "ON", "true", "yes", "1"} {
		got, err := parseOnOff(v)
		if err != nil || !got {
			t.Fatalf("parseOnOff(%q) = (%v, %v), want (true, nil)", v, got, err)
		}
	}
	for _, v := range []string{"off", "false", "no", "0"} {
		got, err := parseOnOff(v)
		if err != nil || got {
			t.Fatalf("parseOnOff(%q) = (%v, %v), want (false, nil)", v, got, err)
		}
	}
	if _, err := parseOnOff("maybe"); err == nil {
		t.Fatal("expected error for invalid on/off value")
	}
}

func TestFollowRenamedWorkspace(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, ".gs", "slice.json")
	if err := workspace.WriteJSONFile(cfgPath, workspace.Config{Account: "acme", Slice: "old"}, 0o644); err != nil {
		t.Fatal(err)
	}
	app := &stubApp{cwd: dir}

	// Non-matching slice should leave slice.json unchanged.
	followRenamedWorkspace(app, &corev1.SliceRef{Account: "acme", Slice: "other"}, &corev1.SliceRef{Account: "acme", Slice: "renamed"})
	var got workspace.Config
	if err := workspace.ReadJSONFile(cfgPath, &got); err != nil {
		t.Fatal(err)
	}
	if got.Slice != "old" {
		t.Fatalf("non-matching rename mutated slice to %q", got.Slice)
	}

	// Matching slice should update slice.json.
	followRenamedWorkspace(app, &corev1.SliceRef{Account: "acme", Slice: "old"}, &corev1.SliceRef{Account: "acme", Slice: "new-name"})
	if err := workspace.ReadJSONFile(cfgPath, &got); err != nil {
		t.Fatal(err)
	}
	if got.Slice != "new-name" {
		t.Fatalf("matching rename wrote slice = %q, want new-name", got.Slice)
	}
}

func TestOutputJSONAndText(t *testing.T) {
	sl := &corev1.Slice{
		Id:             "sl_1",
		Ref:            &corev1.SliceRef{Account: "acme", Slice: "api"},
		DefinitionHash: "hash123",
		Description:    "API service",
		MergeOnSubmit:  true,
		Definition: &corev1.SliceDefinition{
			Version:                2,
			Visibility:             "private",
			IncludedPaths:          []string{"/acme/api"},
			RequiredApprovals:      1,
			RequiredHumanApprovals: 1,
			Approvers:              "@acme/reviewers",
		},
	}
	out := ToOutput(sl)
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"id", "ref", "account", "slice", "version", "visibility", "included_paths", "required_approvals", "required_human_approvals", "approvers", "definition_hash", "description", "merge_on_submit"} {
		if _, ok := decoded[key]; !ok {
			t.Errorf("missing JSON key %q in %s", key, raw)
		}
	}

	var buf bytes.Buffer
	if err := WriteText(&buf, sl); err != nil {
		t.Fatal(err)
	}
	text := buf.String()
	for _, want := range []string{"ref: acme/api", "id: sl_1", "merge_on_submit: on", "approvers: @acme/reviewers", "//acme/api"} {
		if !strings.Contains(text, want) {
			t.Errorf("WriteText output missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "git_import:") {
		t.Errorf("WriteText unexpectedly included git_import when nil:\n%s", text)
	}

	// Verify git_import provenance rendering in both JSON and text output.
	out.GitImport = gitImportStatusToOutput(&corev1.GetGitImportStatusResponse{
		Found:               true,
		ImportId:            "gimp_1",
		Source:              "https://github.com/okou-ai/okou",
		MountPath:           "/okou-ai/okou",
		AuthoringSlice:      &corev1.SliceRef{Account: "okou-ai", Slice: "home"},
		Mode:                "deep",
		Status:              "completed",
		ImportedCount:       33369,
		TotalCommits:        33369,
		LastGitCommitId:     "1234567890abcdef1234567890abcdef12345678",
		FinalNativeCommitId: "sha256:native999",
	})
	rawWithImport, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var decodedWithImport map[string]any
	if err := json.Unmarshal(rawWithImport, &decodedWithImport); err != nil {
		t.Fatal(err)
	}
	if _, ok := decodedWithImport["git_import"]; !ok {
		t.Fatalf("expected git_import key in JSON: %s", rawWithImport)
	}
	buf.Reset()
	if err := WriteOutputText(&buf, out); err != nil {
		t.Fatal(err)
	}
	wantLine := "git_import: https://github.com/okou-ai/okou @ 1234567890ab (deep, 33369 commits)"
	if !strings.Contains(buf.String(), wantLine) {
		t.Fatalf("WriteOutputText missing %q:\n%s", wantLine, buf.String())
	}
}

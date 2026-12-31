package policy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type fakeWorkflowClient struct {
	corev1.WorkflowServiceClient
	resp *corev1.FolderPolicyResponse
	req  *corev1.GetFolderPolicyRequest
}

func (f *fakeWorkflowClient) GetFolderPolicy(_ context.Context, req *corev1.GetFolderPolicyRequest, _ ...grpc.CallOption) (*corev1.FolderPolicyResponse, error) {
	f.req = req
	return f.resp, nil
}

type stubSession struct {
	clibase.Session
	wf corev1.WorkflowServiceClient
}

func (s stubSession) Ctx() context.Context                   { return context.Background() }
func (s stubSession) Workflow() corev1.WorkflowServiceClient { return s.wf }

type stubApp struct {
	stdout bytes.Buffer
	stderr bytes.Buffer
	cwd    string
	sess   clibase.Session
}

func (a *stubApp) Stdin() io.Reader                              { return strings.NewReader("") }
func (a *stubApp) Stdout() io.Writer                             { return &a.stdout }
func (a *stubApp) Stderr() io.Writer                             { return &a.stderr }
func (a *stubApp) Cwd() string                                   { return a.cwd }
func (a *stubApp) HomeDir() string                               { return a.cwd }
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
func (a *stubApp) WithSession(_ context.Context, fn func(clibase.Session) error) error {
	return fn(a.sess)
}
func (a *stubApp) DialServer(context.Context, string) (*grpc.ClientConn, error) { return nil, nil }
func (a *stubApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return clibase.WriteJSONOutput(&a.stdout, opts, v)
}

func samplePolicyResponse() *corev1.FolderPolicyResponse {
	mergeOnSubmit := true
	return &corev1.FolderPolicyResponse{
		Folder:            "/acme/web",
		Account:           "acme",
		Ref:               "refs/accounts/acme/main",
		CommitId:          "commit_123",
		OwnerConfigPath:   "/acme/.gitslice/config.yaml",
		OwnerSourceFolder: "/acme",
		OwnerRules: []*corev1.FolderOwnerRule{
			{Paths: []string{"**"}, Owners: []string{"alice", "@acme/web"}, Require: 1, RequireHuman: 1},
		},
		Checks: []*corev1.FolderCheckDefinition{
			{CheckKey: "lint", Name: "lint", Folder: "/acme", ConfigPath: "/acme/.gitslice/config.yaml", ProducerWorkflowId: "lint", ProducerMode: "workflow", Required: true, InheritedFrom: "/acme"},
			{CheckKey: "web/build", Name: "build", Folder: "/acme/web", ConfigPath: "/acme/web/.gitslice/config.yaml", ProducerWorkflowId: "web/build", ProducerMode: "workflow", Required: false},
		},
		MergeConfigPath:   "/acme/.gitslice/config.yaml",
		MergeSourceFolder: "/acme",
		MergeOnSubmit:     &mergeOnSubmit,
		MergeRules: []*corev1.FolderMergeRule{
			{Paths: []string{"**/pnpm-lock.yaml"}, Strategy: "recheck", Recheck: []string{"web/build"}},
		},
		SchemaConfigPath:   "/acme/web/.gitslice/config.yaml",
		SchemaSourceFolder: "/acme/web",
		SchemaRules: []*corev1.FolderSchemaRule{
			{Paths: []string{"config/*.json"}, Schema: "schemas/config.json"},
		},
		Secrets: []*corev1.FolderSecretEntry{
			{Name: "SHARED_KEY", SecretId: "sec_1", SourceFolder: "/acme", Paths: []string{"/acme"}},
			{Name: "WEB_TOKEN", SecretId: "sec_2", SourceFolder: "/acme/web", Paths: []string{"/acme/web"}},
		},
		CanViewSecrets:   true,
		CanManageSecrets: true,
		Problems: []*corev1.FolderPolicyProblem{
			{Kind: "workflows", Folder: "/acme/web", File: "/acme/web/.gitslice/workflows/bad.yaml", Message: "bad syntax"},
		},
	}
}

func TestFromProtoAndPrint(t *testing.T) {
	out := FromProto(samplePolicyResponse())
	var stdout, stderr bytes.Buffer
	if err := Print(&stdout, &stderr, out); err != nil {
		t.Fatalf("Print: %v", err)
	}
	text := stdout.String()
	for _, want := range []string{
		"folder: //acme/web",
		"ref: refs/accounts/acme/main",
		"source: //acme/.gitslice/config.yaml",
		"require=1 require_human=1",
		"lint [required, from //acme]",
		"web/build\tworkflow=web/build",
		"Merge:",
		"merge_on_submit: true",
		"**/pnpm-lock.yaml\trecheck\t(recheck=web/build)",
		"Schemas:",
		"config/*.json\tschemas/config.json",
		"SHARED_KEY\t(inherited from //acme)",
		"WEB_TOKEN\t(defined here)",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("Print output missing %q:\n%s", want, text)
		}
	}
	for _, unwanted := range []string{"Workflows:", "Runners:"} {
		if strings.Contains(text, unwanted) {
			t.Fatalf("Print output should not include %q:\n%s", unwanted, text)
		}
	}
	if !strings.Contains(stderr.String(), "problem (workflows) /acme/web/.gitslice/workflows/bad.yaml: bad syntax") {
		t.Fatalf("stderr missing problem: %q", stderr.String())
	}
}

func TestPolicyCommandJSONAndSchemaOutput(t *testing.T) {
	fake := &fakeWorkflowClient{resp: samplePolicyResponse()}
	app := &stubApp{cwd: t.TempDir(), sess: stubSession{wf: fake}}
	opts := &clibase.Options{Format: "json"}
	cmd := NewCommand(app, opts)

	if _, ok := clibase.SchemaOutputTypeForCommand(cmd); !ok {
		t.Fatal("expected policy command to register schema output type")
	}
	cmd.SetArgs([]string{"/acme/web", "--ref", "refs/global/main"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute policy: %v", err)
	}
	if fake.req.GetPath() != "/acme/web" || fake.req.GetRef() != "refs/global/main" {
		t.Fatalf("unexpected request: %+v", fake.req)
	}
	var got Output
	if err := json.Unmarshal(app.stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal JSON: %v\n%s", err, app.stdout.String())
	}
	if got.Folder != "/acme/web" || got.Ref != "refs/accounts/acme/main" || !got.CanViewSecrets || got.MergeOnSubmit == nil || !*got.MergeOnSubmit || len(got.MergeRules) != 1 || len(got.SchemaRules) != 1 {
		t.Fatalf("unexpected output: %+v", got)
	}
}

func TestPrintSecretsRestrictedVsEmpty(t *testing.T) {
	restricted := Output{Folder: "/acme/web", Account: "acme", CanViewSecrets: false}
	var out1, err1 bytes.Buffer
	if err := Print(&out1, &err1, restricted); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out1.String(), "Secrets:\n  (restricted)\n") {
		t.Fatalf("expected restricted secrets output, got:\n%s", out1.String())
	}

	empty := Output{Folder: "/acme/web", Account: "acme", CanViewSecrets: true}
	var out2, err2 bytes.Buffer
	if err := Print(&out2, &err2, empty); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out2.String(), "Secrets:\n  (none)\n") {
		t.Fatalf("expected empty secrets output, got:\n%s", out2.String())
	}
}

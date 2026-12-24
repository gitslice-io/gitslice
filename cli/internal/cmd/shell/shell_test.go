package shell

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/remoteshell"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type stubApp struct {
	stdin    io.Reader
	stdout   *bytes.Buffer
	stderr   *bytes.Buffer
	env      map[string]string
	wsCfg    workspace.Config
	wsCfgErr error
	sess     clibase.Session
}

func (a *stubApp) Stdin() io.Reader                              { return a.stdin }
func (a *stubApp) Stdout() io.Writer                             { return a.stdout }
func (a *stubApp) Stderr() io.Writer                             { return a.stderr }
func (a *stubApp) Cwd() string                                   { return "" }
func (a *stubApp) HomeDir() string                               { return "" }
func (a *stubApp) UserConfigPath() string                        { return "" }
func (a *stubApp) Version() string                               { return "test" }
func (a *stubApp) Getenv(k string) string                        { return a.env[k] }
func (a *stubApp) ColorEnabled(clibase.Options) bool             { return false }
func (a *stubApp) ReadUserConfig() (workspace.UserConfig, error) { return workspace.UserConfig{}, nil }
func (a *stubApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return workspace.UserConfig{}, nil
}
func (a *stubApp) WriteUserConfig(workspace.UserConfig) error      { return nil }
func (a *stubApp) ReadWorkspaceConfig() (workspace.Config, error)  { return a.wsCfg, a.wsCfgErr }
func (a *stubApp) ResolveCommitLogPath(raw string) (string, error) { return raw, nil }
func (a *stubApp) WithSession(_ context.Context, fn func(clibase.Session) error) error {
	return fn(a.sess)
}
func (a *stubApp) DialServer(context.Context, string) (*grpc.ClientConn, error) {
	return nil, errors.New("not implemented")
}
func (a *stubApp) WriteJSONOutput(clibase.Options, any) error { return nil }

type stubSession struct {
	ctx          context.Context
	personalSlug string
	personalErr  error
	resolveRefFn func(value string, fallback bool) (*corev1.SliceRef, error)
	sliceClient  corev1.SliceServiceClient
	repoClient   corev1.RepositoryServiceClient
}

func (s *stubSession) Config() workspace.UserConfig                { return workspace.UserConfig{} }
func (s *stubSession) Conn() *grpc.ClientConn                      { return nil }
func (s *stubSession) Ctx() context.Context                        { return s.ctx }
func (s *stubSession) AuthCtx(ctx context.Context) context.Context { return ctx }
func (s *stubSession) DefaultAccount() (string, error)             { return s.personalSlug, nil }
func (s *stubSession) ResolveAccount(raw string) (string, error)   { return raw, nil }
func (s *stubSession) ActiveAccount() (string, error)              { return s.personalSlug, nil }
func (s *stubSession) PersonalAccountSlug() (string, error)        { return s.personalSlug, s.personalErr }
func (s *stubSession) ResolveSliceRef(value string, fallback bool) (*corev1.SliceRef, error) {
	if s.resolveRefFn != nil {
		return s.resolveRefFn(value, fallback)
	}
	return clibase.ParseSliceRef(value)
}
func (s *stubSession) ResolveOptionalSliceRef(value string) (*corev1.SliceRef, error) {
	return s.ResolveSliceRef(value, true)
}
func (s *stubSession) GetChangeset(string) (*corev1.Changeset, error)     { return nil, nil }
func (s *stubSession) Auth() corev1.AuthServiceClient                     { return nil }
func (s *stubSession) Slice() corev1.SliceServiceClient                   { return s.sliceClient }
func (s *stubSession) Changeset() corev1.ChangesetServiceClient           { return nil }
func (s *stubSession) ChangesetStack() corev1.ChangesetStackServiceClient { return nil }
func (s *stubSession) Repository() corev1.RepositoryServiceClient         { return s.repoClient }
func (s *stubSession) Blob() corev1.BlobServiceClient                     { return nil }
func (s *stubSession) Runner() corev1.RunnerServiceClient                 { return nil }
func (s *stubSession) Check() corev1.CheckServiceClient                   { return nil }
func (s *stubSession) Secret() corev1.SecretServiceClient                 { return nil }
func (s *stubSession) Automation() corev1.AutomationServiceClient         { return nil }
func (s *stubSession) Notification() corev1.NotificationServiceClient     { return nil }
func (s *stubSession) Issue() corev1.IssueServiceClient                   { return nil }

type fakeSliceClient struct {
	corev1.SliceServiceClient
	slices map[string]*corev1.Slice
}

func (f *fakeSliceClient) ResolveSlice(_ context.Context, req *corev1.ResolveSliceRequest, _ ...grpc.CallOption) (*corev1.Slice, error) {
	key := req.GetRef().GetAccount() + ":" + req.GetRef().GetSlice()
	if sl, ok := f.slices[key]; ok {
		return sl, nil
	}
	return nil, grpcstatus.Error(codes.NotFound, "not found")
}

type fakeRepoClient struct {
	corev1.RepositoryServiceClient
	headCommit    string
	sliceCommits  map[string]string
	lastGetRefReq *corev1.GetRefRequest
	trees         map[string][]*corev1.TreeEntry
}

func (f *fakeRepoClient) GetRef(_ context.Context, req *corev1.GetRefRequest, _ ...grpc.CallOption) (*corev1.Ref, error) {
	f.lastGetRefReq = req
	if req.GetSlice() != nil {
		key := req.GetSlice().GetAccount() + ":" + req.GetSlice().GetSlice()
		if cid, ok := f.sliceCommits[key]; ok {
			return &corev1.Ref{CommitId: cid}, nil
		}
	}
	return &corev1.Ref{CommitId: f.headCommit}, nil
}

func (f *fakeRepoClient) ResolvePath(_ context.Context, req *corev1.ResolvePathRequest, _ ...grpc.CallOption) (*corev1.ResolvePathResponse, error) {
	if _, ok := f.trees[req.GetPath()]; ok {
		return &corev1.ResolvePathResponse{
			Entry: &corev1.TreeEntry{
				Path: req.GetPath(),
				Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY,
			},
		}, nil
	}
	return nil, grpcstatus.Error(codes.NotFound, "not found")
}

func (f *fakeRepoClient) ListDirectory(_ context.Context, req *corev1.ListDirectoryRequest, _ ...grpc.CallOption) (*corev1.ListDirectoryResponse, error) {
	return &corev1.ListDirectoryResponse{Entries: f.trees[req.GetPath()]}, nil
}

type noopMutator struct{}

func (noopMutator) WriteFile(context.Context, string, []byte) (remoteshell.MutationResult, error) {
	return remoteshell.MutationResult{}, nil
}
func (noopMutator) Apply(context.Context, string, []*corev1.FileEdit) (remoteshell.MutationResult, error) {
	return remoteshell.MutationResult{}, nil
}

func TestShellCommandRejectsJSONOutput(t *testing.T) {
	app := &stubApp{stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}, stdin: strings.NewReader("")}
	opts := clibase.Options{Format: "json"}
	cmd := NewCommand(app, &opts, Deps{})
	cmd.SetOut(app.stdout)
	cmd.SetErr(app.stderr)
	cmd.SetArgs(nil)
	err := cmd.ExecuteContext(context.Background())
	if !clibase.IsUserErrorCode(err, "unsupported_format") {
		t.Fatalf("err = %v; want unsupported_format", err)
	}
}

func TestCanonicalIncludedRootAndProjectionRoots(t *testing.T) {
	if _, err := canonicalIncludedRoot("/"); err == nil {
		t.Fatal("expected error for repository root")
	}
	got, err := canonicalIncludedRoot("/acme/app/")
	if err != nil || got != "/acme/app" {
		t.Fatalf("canonicalIncludedRoot = %q, %v; want /acme/app", got, err)
	}

	sl := &corev1.Slice{
		Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/acme/a", "/acme/b"}},
	}
	// Workspace-scoped without explicit --slice returns nil projection roots.
	roots, err := shellProjectionRoots("", sl, true)
	if err != nil || roots != nil {
		t.Fatalf("workspace-scoped projection = %v, %v; want nil", roots, err)
	}
	// Explicit --slice returns all canonical included roots.
	roots, err = shellProjectionRoots("acme:app", sl, true)
	if err != nil || !slices.Equal(roots, []string{"/acme/a", "/acme/b"}) {
		t.Fatalf("explicit projection = %v, %v", roots, err)
	}
}

func TestTerminalHelperGuards(t *testing.T) {
	app := &stubApp{stdin: strings.NewReader(""), stdout: &bytes.Buffer{}, env: map[string]string{}}
	if stickyHeaderEnabled(app, clibase.Options{}) {
		t.Fatal("expected stickyHeaderEnabled=false for non-terminal buffers")
	}
	if lineEditorEnabled(app, clibase.Options{}) {
		t.Fatal("expected lineEditorEnabled=false for non-terminal buffers")
	}
	if stickyHeaderEnabled(app, clibase.Options{NoColor: true}) {
		t.Fatal("expected stickyHeaderEnabled=false when NoColor")
	}
	if lineEditorEnabled(app, clibase.Options{NonInteractive: true}) {
		t.Fatal("expected lineEditorEnabled=false when NonInteractive")
	}
}

func TestShellScopeModes(t *testing.T) {
	homeSlice := &corev1.Slice{
		Ref:        &corev1.SliceRef{Account: "nic", Slice: "home"},
		Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/nic"}},
	}
	appSlice := &corev1.Slice{
		Ref:        &corev1.SliceRef{Account: "acme", Slice: "app"},
		Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/acme/app"}},
	}
	sess := &stubSession{
		ctx:          context.Background(),
		personalSlug: "nic",
		sliceClient: &fakeSliceClient{slices: map[string]*corev1.Slice{
			"nic:home": homeSlice,
			"acme:app": appSlice,
		}},
	}

	// 1. Explicit --slice (legacy account:slice input still resolves to canonical account/slice)
	app := &stubApp{wsCfgErr: clibase.UserError("not_in_workspace", "not in workspace", "")}
	root, label, scoped, synth, mutSlice, err := shellScope(app, Deps{}, sess, "acme:app")
	if err != nil || root != "/" || label != "acme/app" || !scoped || synth != nil || mutSlice != appSlice {
		t.Fatalf("explicit scope = (%q, %q, %v, %v, %v, %v)", root, label, scoped, synth, mutSlice, err)
	}

	// 2. Outside workspace -> default personal home slice
	root, label, scoped, synth, mutSlice, err = shellScope(app, Deps{}, sess, "")
	if err != nil || root != "/" || label != "nic/home" || scoped || mutSlice != homeSlice || synth["/nic"] == nil {
		t.Fatalf("personal home scope = (%q, %q, %v, %v, %v, %v)", root, label, scoped, synth, mutSlice, err)
	}

	// 3. Outside workspace with no home slice -> falls back to read-only root "/"
	noHomeSess := &stubSession{
		ctx:          context.Background(),
		personalSlug: "ghost",
		sliceClient:  &fakeSliceClient{slices: map[string]*corev1.Slice{}},
	}
	root, label, scoped, synth, mutSlice, err = shellScope(app, Deps{}, noHomeSess, "")
	if err != nil || root != "/" || label != "/" || scoped || synth != nil || mutSlice != nil {
		t.Fatalf("no-home scope = (%q, %q, %v, %v, %v, %v)", root, label, scoped, synth, mutSlice, err)
	}

	// 4. Inside workspace -> workspace slice root
	wsApp := &stubApp{wsCfg: workspace.Config{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}}}
	root, label, scoped, synth, mutSlice, err = shellScope(wsApp, Deps{}, sess, "")
	if err != nil || root != "/acme/app" || label != "acme/app" || !scoped || synth != nil || mutSlice != appSlice {
		t.Fatalf("workspace scope = (%q, %q, %v, %v, %v, %v)", root, label, scoped, synth, mutSlice, err)
	}
}

func TestShellRunScannerAndMutatorWiring(t *testing.T) {
	appSlice := &corev1.Slice{
		Ref:        &corev1.SliceRef{Account: "acme", Slice: "app"},
		Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/acme/app"}},
	}
	sess := &stubSession{
		ctx:          context.Background(),
		personalSlug: "acme",
		sliceClient:  &fakeSliceClient{slices: map[string]*corev1.Slice{"acme:app": appSlice}},
		repoClient: &fakeRepoClient{
			headCommit: "c_head",
			trees: map[string][]*corev1.TreeEntry{
				"/acme/app": {{Path: "/acme/app/README.md", Name: "README.md", Kind: corev1.EntryKind_ENTRY_KIND_FILE}},
			},
		},
	}

	mutatorCalls := 0
	deps := Deps{
		NewMutator: func(_ clibase.Session, sl *corev1.Slice) remoteshell.Mutator {
			mutatorCalls++
			if sl != appSlice {
				t.Errorf("unexpected slice passed to NewMutator: %v", sl)
			}
			return noopMutator{}
		},
	}

	// Non-pinned run invokes NewMutator and executes scanner commands.
	app := &stubApp{
		stdin:  strings.NewReader("pwd\nls\nexit\n"),
		stdout: &bytes.Buffer{},
		stderr: &bytes.Buffer{},
		wsCfg:  workspace.Config{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}},
		sess:   sess,
	}
	opts := clibase.Options{Quiet: true}
	cmd := NewCommand(app, &opts, deps)
	cmd.SetArgs(nil)
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("shell run failed: %v", err)
	}
	if mutatorCalls != 1 {
		t.Fatalf("mutatorCalls = %d, want 1", mutatorCalls)
	}
	out := app.stdout.String()
	if out != "/\nREADME.md\n" {
		t.Fatalf("unexpected shell output: %q, want %q", out, "/\nREADME.md\n")
	}

	// Pinned --commit run must stay read-only and NOT call NewMutator.
	mutatorCalls = 0
	app.stdin = strings.NewReader("pwd\nexit\n")
	app.stdout = &bytes.Buffer{}
	cmd = NewCommand(app, &opts, deps)
	cmd.SetArgs([]string{"--commit", "c_pinned"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("shell --commit run failed: %v", err)
	}
	if mutatorCalls != 0 {
		t.Fatalf("pinned --commit run called NewMutator %d times, want 0", mutatorCalls)
	}
}

func TestShellResolvesPerAccountRefForSlice(t *testing.T) {
	// 1. When ResolveSlice does not return HeadCommitId, shell passes Slice to GetRef.
	appSlice := &corev1.Slice{
		Ref:        &corev1.SliceRef{Account: "arvoredo", Slice: "showcase"},
		Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/arvoredo/showcase"}},
	}
	repoClient := &fakeRepoClient{
		headCommit:   "c_global_empty",
		sliceCommits: map[string]string{"arvoredo:showcase": "c_arvoredo_head"},
		trees: map[string][]*corev1.TreeEntry{
			"/arvoredo/showcase": {{Path: "/arvoredo/showcase/README.md", Name: "README.md", Kind: corev1.EntryKind_ENTRY_KIND_FILE}},
		},
	}
	sess := &stubSession{
		ctx:          context.Background(),
		personalSlug: "arvoredo",
		sliceClient:  &fakeSliceClient{slices: map[string]*corev1.Slice{"arvoredo:showcase": appSlice}},
		repoClient:   repoClient,
	}
	app := &stubApp{
		stdin:    strings.NewReader("ref\nexit\n"),
		stdout:   &bytes.Buffer{},
		stderr:   &bytes.Buffer{},
		wsCfgErr: clibase.UserError("not_in_workspace", "not in workspace", ""),
		sess:     sess,
	}
	opts := clibase.Options{Quiet: true}
	cmd := NewCommand(app, &opts, Deps{})
	cmd.SetArgs([]string{"--slice", "arvoredo/showcase"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("shell --slice failed: %v", err)
	}
	if repoClient.lastGetRefReq == nil || repoClient.lastGetRefReq.GetSlice().GetAccount() != "arvoredo" || repoClient.lastGetRefReq.GetSlice().GetSlice() != "showcase" {
		t.Fatalf("expected GetRef to include Slice arvoredo/showcase, got %+v", repoClient.lastGetRefReq)
	}
	if !strings.Contains(app.stdout.String(), "c_arvoredo_head") {
		t.Fatalf("shell ref output = %q, want c_arvoredo_head", app.stdout.String())
	}

	// 2. When ResolveSlice populates HeadCommitId, shell uses it directly without GetRef.
	appSlice.HeadCommitId = "c_from_resolve_slice"
	repoClient.lastGetRefReq = nil
	app.stdin = strings.NewReader("ref\nexit\n")
	app.stdout = &bytes.Buffer{}
	cmd = NewCommand(app, &opts, Deps{})
	cmd.SetArgs([]string{"--slice", "arvoredo/showcase"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("shell --slice with HeadCommitId failed: %v", err)
	}
	if repoClient.lastGetRefReq != nil {
		t.Fatalf("expected no GetRef call when HeadCommitId is populated, got %+v", repoClient.lastGetRefReq)
	}
	if !strings.Contains(app.stdout.String(), "c_from_resolve_slice") {
		t.Fatalf("shell ref output = %q, want c_from_resolve_slice", app.stdout.String())
	}
}

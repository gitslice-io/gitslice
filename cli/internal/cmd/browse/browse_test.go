package browse

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcstatus "google.golang.org/grpc/status"
)

type stubApp struct {
	stdin      io.Reader
	stdout     *bytes.Buffer
	stderr     *bytes.Buffer
	cwd        string
	home       string
	userCfg    workspace.UserConfig
	userCfgErr error
	wsCfg      workspace.Config
	wsCfgErr   error
	dialFn     func(ctx context.Context, addr string) (*grpc.ClientConn, error)
}

func (a *stubApp) Stdin() io.Reader                              { return a.stdin }
func (a *stubApp) Stdout() io.Writer                             { return a.stdout }
func (a *stubApp) Stderr() io.Writer                             { return a.stderr }
func (a *stubApp) Cwd() string                                   { return a.cwd }
func (a *stubApp) HomeDir() string                               { return a.home }
func (a *stubApp) UserConfigPath() string                        { return "" }
func (a *stubApp) Version() string                               { return "test" }
func (a *stubApp) Getenv(string) string                          { return "" }
func (a *stubApp) ColorEnabled(clibase.Options) bool             { return false }
func (a *stubApp) ReadUserConfig() (workspace.UserConfig, error) { return a.userCfg, a.userCfgErr }
func (a *stubApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return a.userCfg, a.userCfgErr
}
func (a *stubApp) WriteUserConfig(workspace.UserConfig) error      { return nil }
func (a *stubApp) ReadWorkspaceConfig() (workspace.Config, error)  { return a.wsCfg, a.wsCfgErr }
func (a *stubApp) ResolveCommitLogPath(raw string) (string, error) { return raw, nil }
func (a *stubApp) WithSession(context.Context, func(clibase.Session) error) error {
	return errors.New("not implemented")
}
func (a *stubApp) DialServer(ctx context.Context, addr string) (*grpc.ClientConn, error) {
	if a.dialFn != nil {
		return a.dialFn(ctx, addr)
	}
	return nil, errors.New("dial not configured")
}
func (a *stubApp) WriteJSONOutput(clibase.Options, any) error { return nil }

func execBrowse(t *testing.T, app *stubApp, opts clibase.Options, deps Deps, args ...string) (string, string, error) {
	t.Helper()
	app.stdout = &bytes.Buffer{}
	app.stderr = &bytes.Buffer{}
	cmd := NewCommand(app, &opts, deps)
	cmd.SetOut(app.stdout)
	cmd.SetErr(app.stderr)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(context.Background())
	return strings.TrimSpace(app.stdout.String()), app.stderr.String(), err
}

func TestValidateAndOpenBrowserURL(t *testing.T) {
	for _, badURL := range []string{
		"",
		"javascript:alert(1)",
		"file:///etc/passwd",
		"-aCalculator",
		"--new-window",
		"http://-evil.example.com/path",
		"http:///no-host",
		"https://gitslice.io/path\ninjected",
	} {
		if _, err := ValidateBrowserURL(badURL); err == nil {
			t.Fatalf("ValidateBrowserURL(%q) unexpectedly succeeded", badURL)
		}
		if err := OpenBrowserURL(badURL); err == nil {
			t.Fatalf("OpenBrowserURL(%q) unexpectedly succeeded", badURL)
		}
	}
	for _, goodURL := range []string{
		"https://gitslice.io/slices/acme/app",
		"http://127.0.0.1:8082/cli-login?code=abc",
	} {
		if got, err := ValidateBrowserURL(goodURL); err != nil || got != goodURL {
			t.Fatalf("ValidateBrowserURL(%q) = %q, err=%v", goodURL, got, err)
		}
	}

	var opened string
	restore := SetOpenBrowserForTest(func(safeURL string) error {
		opened = safeURL
		return nil
	})
	defer restore()

	app := &stubApp{
		cwd:        t.TempDir(),
		userCfgErr: clibase.UserError("not_logged_in", "not logged in", ""),
		wsCfgErr:   clibase.UserError("not_in_workspace", "not in workspace", ""),
	}
	stdout, stderr, err := execBrowse(t, app, clibase.Options{}, Deps{}, "--web-url", "https://gitslice.test", "acme:app")
	if err != nil {
		t.Fatalf("browse open failed: %v", err)
	}
	if stdout != "" {
		t.Fatalf("stdout = %q, want empty when opening browser", stdout)
	}
	if opened != "https://gitslice.test/slices/acme/app" {
		t.Fatalf("opened URL = %q, want https://gitslice.test/slices/acme/app", opened)
	}
	if !strings.Contains(stderr, "opened https://gitslice.test/slices/acme/app") {
		t.Fatalf("stderr = %q, want opened confirmation", stderr)
	}

	// Browser failure returns structured browser_open_failed error with hint.
	SetOpenBrowserForTest(func(string) error { return errors.New("no DISPLAY") })
	_, _, err = execBrowse(t, app, clibase.Options{}, Deps{}, "--web-url", "https://gitslice.test", "acme:app")
	if !clibase.IsUserErrorCode(err, "browser_open_failed") || !strings.Contains(err.Error(), "gs browse --print acme:app") {
		t.Fatalf("err = %v, want browser_open_failed with --print hint", err)
	}
}

func TestBrowseTargetResolutionAndWorkspaceRelativePaths(t *testing.T) {
	app := &stubApp{
		cwd:        t.TempDir(),
		userCfgErr: clibase.UserError("not_logged_in", "not logged in", ""),
		wsCfgErr:   clibase.UserError("not_in_workspace", "not in workspace", ""),
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"home page", nil, "https://gitslice.test/"},
		{"canonical slice ref", []string{"acme/app"}, "https://gitslice.test/slices/acme/app"},
		{"legacy slice ref", []string{"acme:app"}, "https://gitslice.test/slices/acme/app"},
		{"legacy slice ref heibot", []string{"heibot:home"}, "https://gitslice.test/slices/heibot/home"},
		{"canonical slice ref with depot path", []string{"acme/app", "--path", "//acme/app/main.go"}, "https://gitslice.test/slices/acme/app?path=%2Facme%2Fapp%2Fmain.go"},
		{"legacy slice ref with legacy path", []string{"heibot:home", "--path", "/heibot/jev-pricing"}, "https://gitslice.test/slices/heibot/home?path=%2Fheibot%2Fjev-pricing"},
		{"canonical depot path", []string{"//acme/app/main.go"}, "https://gitslice.test/slices/acme/home?path=%2Facme%2Fapp%2Fmain.go"},
		{"depot path matching web route prefix", []string{"//doc/foo"}, "https://gitslice.test/slices/doc/home?path=%2Fdoc%2Ffoo"},
		{"depot path matching slices route prefix", []string{"//slices/foo"}, "https://gitslice.test/slices/slices/home?path=%2Fslices%2Ffoo"},
		{"legacy absolute source path", []string{"/acme/app/main.go"}, "https://gitslice.test/slices/acme/home?path=%2Facme%2Fapp%2Fmain.go"},
		{"legacy absolute source path heibot", []string{"/heibot/jev-pricing"}, "https://gitslice.test/slices/heibot/home?path=%2Fheibot%2Fjev-pricing"},
		{"path flag only", []string{"--path", "//heibot/jev-pricing/README.md"}, "https://gitslice.test/slices/heibot/home?path=%2Fheibot%2Fjev-pricing%2FREADME.md"},
		{"web page cs", []string{"cs/abc123"}, "https://gitslice.test/cs/abc123"},
		{"web page runs arun", []string{"runs/arun_01abc"}, "https://gitslice.test/runs/arun_01abc"},
		{"web page runs check", []string{"/runs/run_01xyz"}, "https://gitslice.test/runs/run_01xyz"},
		{"bare arun id", []string{"arun_01abc"}, "https://gitslice.test/runs/arun_01abc"},
		{"bare check run id", []string{"run_01xyz"}, "https://gitslice.test/runs/run_01xyz"},
		{"bare arun id with query", []string{"arun_01abc?tab=logs"}, "https://gitslice.test/runs/arun_01abc?tab=logs"},
		{"depot path matching runs route prefix", []string{"//runs/foo"}, "https://gitslice.test/slices/runs/home?path=%2Fruns%2Ffoo"},
		{"web page doc", []string{"doc/concepts"}, "https://gitslice.test/doc/concepts"},
		{"slice page route", []string{"slices/heibot/home?path=/heibot/x"}, "https://gitslice.test/slices/heibot/home?path=%2Fheibot%2Fx"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--print", "--web-url", "https://gitslice.test"}, tc.args...)
			got, stderr, err := execBrowse(t, app, clibase.Options{}, Deps{}, args...)
			if err != nil {
				t.Fatalf("browse %v: %v", tc.args, err)
			}
			if got != tc.want {
				t.Fatalf("browse %v = %q, want %q", tc.args, got, tc.want)
			}
			if strings.Contains(tc.want, "/slices/") && !strings.Contains(stderr, "not signed in") {
				t.Fatalf("stderr = %q; want not-signed-in note", stderr)
			}
		})
	}

	if _, _, err := execBrowse(t, app, clibase.Options{}, Deps{}, "--print", "jev-pricing"); !clibase.IsUserErrorCode(err, "invalid_path") {
		t.Fatalf("bare word outside workspace err = %v; want invalid_path", err)
	}
	if _, _, err := execBrowse(t, app, clibase.Options{}, Deps{}, "--print", "https://gitslice.io/x"); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("full URL err = %v; want invalid_args", err)
	}
	if _, _, err := execBrowse(t, app, clibase.Options{}, Deps{}, "--print", "/heibot/a", "--path", "/heibot/b"); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("--path with non-slice target err = %v; want invalid_args", err)
	}
	if _, _, err := execBrowse(t, app, clibase.Options{}, Deps{}, "--print", "//heibot/a", "--path", "//heibot/b"); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("--path with depot path target err = %v; want invalid_args", err)
	}

	// Workspace-relative path resolution (nested workspace).
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	wsCfg := workspace.Config{Account: "heibot", Slice: "pricing", IncludedPaths: []string{"/heibot/jev-pricing"}}
	if err := workspace.WriteJSONFile(filepath.Join(root, ".gs", "slice.json"), wsCfg, 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "heibot", "jev-pricing")
	if err := os.MkdirAll(filepath.Join(sub, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "src", "foo"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "run_test.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wsApp := &stubApp{
		cwd:        sub,
		userCfgErr: clibase.UserError("not_logged_in", "not logged in", ""),
		wsCfg:      wsCfg,
	}
	got, _, err := execBrowse(t, wsApp, clibase.Options{}, Deps{}, "--print", "--web-url", "https://gitslice.test")
	if err != nil || got != "https://gitslice.test/slices/heibot/pricing" {
		t.Fatalf("browse in workspace = %q, %v", got, err)
	}
	got, _, err = execBrowse(t, wsApp, clibase.Options{}, Deps{}, "--print", "--web-url", "https://gitslice.test", "model.py")
	if err != nil || got != "https://gitslice.test/slices/heibot/pricing?path=%2Fheibot%2Fjev-pricing%2Fmodel.py" {
		t.Fatalf("browse relative = %q, %v", got, err)
	}
	// Existing local file matching two-segment slug shape ("src/foo") resolves as a local workspace path, not slice src/foo.
	got, _, err = execBrowse(t, wsApp, clibase.Options{}, Deps{}, "--print", "--web-url", "https://gitslice.test", "src/foo")
	if err != nil || got != "https://gitslice.test/slices/heibot/pricing?path=%2Fheibot%2Fjev-pricing%2Fsrc%2Ffoo" {
		t.Fatalf("browse local existing src/foo = %q, %v", got, err)
	}
	// Existing local file starting with "run_" resolves as a workspace path, while bare run IDs open /runs/<id>.
	got, _, err = execBrowse(t, wsApp, clibase.Options{}, Deps{}, "--print", "--web-url", "https://gitslice.test", "run_test.go")
	if err != nil || got != "https://gitslice.test/slices/heibot/pricing?path=%2Fheibot%2Fjev-pricing%2Frun_test.go" {
		t.Fatalf("browse local existing run_test.go = %q, %v", got, err)
	}
	got, _, err = execBrowse(t, wsApp, clibase.Options{}, Deps{}, "--print", "--web-url", "https://gitslice.test", "arun_01ws")
	if err != nil || got != "https://gitslice.test/runs/arun_01ws" {
		t.Fatalf("browse bare arun in workspace = %q, %v", got, err)
	}
	got, _, err = execBrowse(t, wsApp, clibase.Options{}, Deps{}, "--print", "--web-url", "https://gitslice.test", "run_01ws")
	if err != nil || got != "https://gitslice.test/runs/run_01ws" {
		t.Fatalf("browse bare run in workspace = %q, %v", got, err)
	}

	// Flat workspace: acme/app --path main.go resolves relative to the workspace root prefix.
	flatRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(flatRoot, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	flatCfg := workspace.Config{Account: "acme", Slice: "app", Layout: workspace.LayoutFlat, RootPrefix: "/acme/app", IncludedPaths: []string{"/acme/app"}}
	if err := workspace.WriteJSONFile(filepath.Join(flatRoot, ".gs", "slice.json"), flatCfg, 0o644); err != nil {
		t.Fatal(err)
	}
	flatApp := &stubApp{
		cwd:        flatRoot,
		userCfgErr: clibase.UserError("not_logged_in", "not logged in", ""),
		wsCfg:      flatCfg,
	}
	got, _, err = execBrowse(t, flatApp, clibase.Options{}, Deps{}, "--print", "--web-url", "https://gitslice.test", "acme/app", "--path", "main.go")
	if err != nil || got != "https://gitslice.test/slices/acme/app?path=%2Facme%2Fapp%2Fmain.go" {
		t.Fatalf("browse acme/app --path main.go = %q, %v", got, err)
	}
}

type fakeBrowseServer struct {
	corev1.UnimplementedSliceServiceServer
	corev1.UnimplementedRepositoryServiceServer
	corev1.UnimplementedChangesetServiceServer

	slices        []*corev1.Slice
	resolved      map[string]*corev1.Slice
	changesets    map[string]*corev1.Changeset
	csErr         map[string]error
	paths         map[string]bool
	pathsByCommit map[string]map[string]bool
	refBySlice    map[string]string
	lastGetRefReq *corev1.GetRefRequest
}

func (s *fakeBrowseServer) ListSlices(_ context.Context, req *corev1.ListSlicesRequest) (*corev1.ListSlicesResponse, error) {
	if req.Cursor == "" && len(s.slices) > 1 {
		return &corev1.ListSlicesResponse{Slices: s.slices[:1], NextCursor: "page2"}, nil
	}
	if req.Cursor == "page2" {
		return &corev1.ListSlicesResponse{Slices: s.slices[1:]}, nil
	}
	return &corev1.ListSlicesResponse{Slices: s.slices}, nil
}

func (s *fakeBrowseServer) ResolveSlice(_ context.Context, req *corev1.ResolveSliceRequest) (*corev1.Slice, error) {
	key := req.GetRef().GetAccount() + ":" + req.GetRef().GetSlice()
	if sl, ok := s.resolved[key]; ok {
		return sl, nil
	}
	return nil, grpcstatus.Error(codes.NotFound, "slice not found")
}

func (s *fakeBrowseServer) GetRef(_ context.Context, req *corev1.GetRefRequest) (*corev1.Ref, error) {
	s.lastGetRefReq = req
	if req.GetSlice() != nil {
		key := req.GetSlice().GetAccount() + ":" + req.GetSlice().GetSlice()
		if cid, ok := s.refBySlice[key]; ok {
			return &corev1.Ref{CommitId: cid}, nil
		}
	}
	return &corev1.Ref{CommitId: "c1"}, nil
}

func (s *fakeBrowseServer) ResolvePath(_ context.Context, req *corev1.ResolvePathRequest) (*corev1.ResolvePathResponse, error) {
	if s.pathsByCommit != nil {
		if m, ok := s.pathsByCommit[req.GetCommitId()]; ok && m[req.GetPath()] {
			return &corev1.ResolvePathResponse{}, nil
		}
		return nil, grpcstatus.Error(codes.NotFound, "not found")
	}
	if s.paths[req.GetPath()] {
		return &corev1.ResolvePathResponse{}, nil
	}
	return nil, grpcstatus.Error(codes.NotFound, "not found")
}

func (s *fakeBrowseServer) GetChangeset(_ context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	if err, ok := s.csErr[req.GetChangesetId()]; ok {
		return nil, err
	}
	if cs, ok := s.changesets[req.GetChangesetId()]; ok {
		return cs, nil
	}
	return nil, grpcstatus.Error(codes.NotFound, "not found")
}

func startFakeBrowseServer(t *testing.T, srv *fakeBrowseServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := grpc.NewServer()
	corev1.RegisterSliceServiceServer(grpcServer, srv)
	corev1.RegisterRepositoryServiceServer(grpcServer, srv)
	corev1.RegisterChangesetServiceServer(grpcServer, srv)
	go func() { _ = grpcServer.Serve(lis) }()
	t.Cleanup(func() {
		grpcServer.Stop()
		_ = lis.Close()
	})
	return lis.Addr().String()
}

func TestBrowseServerChecksMostSpecificSliceNotesAndChangesets(t *testing.T) {
	homeSlice := &corev1.Slice{
		Ref:        &corev1.SliceRef{Account: "acme", Slice: "home"},
		Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/acme"}, Visibility: "public"},
	}
	appSlice := &corev1.Slice{
		Ref:        &corev1.SliceRef{Account: "acme", Slice: "app"},
		Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/acme/app"}, Visibility: "private"},
	}
	srv := &fakeBrowseServer{
		slices: []*corev1.Slice{homeSlice, appSlice},
		resolved: map[string]*corev1.Slice{
			"acme:home": homeSlice,
			"acme:app":  appSlice,
		},
		changesets: map[string]*corev1.Changeset{
			"deadbeef0123": {Id: "cs_1234567890abcdef"},
		},
		csErr: map[string]error{
			"secret1234": grpcstatus.Error(codes.PermissionDenied, "denied"),
		},
		paths: map[string]bool{"/acme/app/present.go": true},
	}
	addr := startFakeBrowseServer(t, srv)

	app := &stubApp{
		cwd:      t.TempDir(),
		userCfg:  workspace.UserConfig{ServerAddr: addr, Token: "tok"},
		wsCfgErr: clibase.UserError("not_in_workspace", "not in workspace", ""),
		dialFn: func(_ context.Context, target string) (*grpc.ClientConn, error) {
			return grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
		},
	}

	// Picks most specific slice across paginated ListSlices, warns about missing path and private visibility.
	got, stderr, err := execBrowse(t, app, clibase.Options{}, Deps{}, "--print", "--web-url", "https://gitslice.test", "/acme/app/missing.go")
	if err != nil {
		t.Fatalf("browse path: %v", err)
	}
	if got != "https://gitslice.test/slices/acme/app?path=%2Facme%2Fapp%2Fmissing.go" {
		t.Fatalf("got = %q", got)
	}
	if !strings.Contains(stderr, "does not exist in acme/app") || !strings.Contains(stderr, "acme/app is private") {
		t.Fatalf("stderr = %q; want missing-path warning and private note", stderr)
	}

	// Commit-shaped ID resolves to changeset handle with explanatory note on stderr.
	got, stderr, err = execBrowse(t, app, clibase.Options{}, Deps{}, "--print", "--web-url", "https://gitslice.test", "cs/deadbeef0123?tab=diff")
	if err != nil {
		t.Fatalf("browse cs commit: %v", err)
	}
	if got != "https://gitslice.test/cs/1234567890?tab=diff" {
		t.Fatalf("got = %q, want https://gitslice.test/cs/1234567890?tab=diff", got)
	}
	if !strings.Contains(stderr, "linking the changeset") {
		t.Fatalf("stderr = %q; want landed-commit note", stderr)
	}

	// Missing and forbidden changesets return structured user errors.
	if _, _, err := execBrowse(t, app, clibase.Options{}, Deps{}, "--print", "cs/missing123"); !clibase.IsUserErrorCode(err, "changeset_not_found") {
		t.Fatalf("missing cs err = %v; want changeset_not_found", err)
	}
	if _, _, err := execBrowse(t, app, clibase.Options{}, Deps{}, "--print", "cs/secret1234"); !clibase.IsUserErrorCode(err, "changeset_not_visible") {
		t.Fatalf("forbidden cs err = %v; want changeset_not_visible", err)
	}
}

func TestBrowseChecksPerAccountRefWithoutFalseMissingWarning(t *testing.T) {
	showcaseSlice := &corev1.Slice{
		Ref:        &corev1.SliceRef{Account: "arvoredo", Slice: "showcase"},
		Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/arvoredo/showcase"}, Visibility: "public"},
	}
	srv := &fakeBrowseServer{
		slices: []*corev1.Slice{showcaseSlice},
		resolved: map[string]*corev1.Slice{
			"arvoredo:showcase": showcaseSlice,
		},
		refBySlice: map[string]string{
			"arvoredo:showcase": "commit-arvoredo",
		},
		pathsByCommit: map[string]map[string]bool{
			"commit-arvoredo": {"/arvoredo/showcase/README.md": true},
		},
	}
	addr := startFakeBrowseServer(t, srv)

	app := &stubApp{
		cwd:      t.TempDir(),
		userCfg:  workspace.UserConfig{ServerAddr: addr, Token: "tok"},
		wsCfgErr: clibase.UserError("not_in_workspace", "not in workspace", ""),
		dialFn: func(_ context.Context, target string) (*grpc.ClientConn, error) {
			return grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
		},
	}

	got, stderr, err := execBrowse(t, app, clibase.Options{}, Deps{}, "--print", "--web-url", "https://gitslice.test", "/arvoredo/showcase/README.md")
	if err != nil {
		t.Fatalf("browse per-account path: %v", err)
	}
	if got != "https://gitslice.test/slices/arvoredo/showcase?path=%2Farvoredo%2Fshowcase%2FREADME.md" {
		t.Fatalf("got = %q", got)
	}
	if strings.Contains(stderr, "does not exist") {
		t.Fatalf("unexpected false missing-path warning on per-account ref: %q", stderr)
	}
	if srv.lastGetRefReq == nil || srv.lastGetRefReq.GetSlice().GetAccount() != "arvoredo" || srv.lastGetRefReq.GetSlice().GetSlice() != "showcase" {
		t.Fatalf("expected GetRef to pass Slice arvoredo/showcase, got %+v", srv.lastGetRefReq)
	}
}

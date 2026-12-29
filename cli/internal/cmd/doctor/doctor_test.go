package doctor

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/configvalidate"
	configv2 "gitslice.io/gitslice/proto/config/v2"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type stubApp struct {
	stdout  bytes.Buffer
	stderr  bytes.Buffer
	cwd     string
	home    string
	version string
	cfg     workspace.UserConfig
	cfgErr  error
}

func (a *stubApp) Stdin() io.Reader  { return strings.NewReader("") }
func (a *stubApp) Stdout() io.Writer { return &a.stdout }
func (a *stubApp) Stderr() io.Writer { return &a.stderr }
func (a *stubApp) Cwd() string       { return a.cwd }
func (a *stubApp) HomeDir() string   { return a.home }
func (a *stubApp) UserConfigPath() string {
	return filepath.Join(a.home, ".gitslice", "config.json")
}
func (a *stubApp) Version() string                   { return a.version }
func (a *stubApp) Getenv(key string) string          { return os.Getenv(key) }
func (a *stubApp) ColorEnabled(clibase.Options) bool { return false }
func (a *stubApp) ReadUserConfig() (workspace.UserConfig, error) {
	if a.cfgErr != nil {
		return workspace.UserConfig{}, a.cfgErr
	}
	return a.cfg, nil
}
func (a *stubApp) ReadPartialUserConfig() (workspace.UserConfig, error) { return a.ReadUserConfig() }
func (a *stubApp) WriteUserConfig(cfg workspace.UserConfig) error {
	a.cfg = cfg
	return workspace.WriteJSONFile(a.UserConfigPath(), cfg, 0o600)
}
func (a *stubApp) ReadWorkspaceConfig() (workspace.Config, error) {
	return workspace.Config{}, os.ErrNotExist
}
func (a *stubApp) ResolveCommitLogPath(raw string) (string, error) { return raw, nil }
func (a *stubApp) WithSession(context.Context, func(clibase.Session) error) error {
	return errors.New("unused in stub")
}
func (a *stubApp) DialServer(ctx context.Context, addr string) (*grpc.ClientConn, error) {
	return grpc.DialContext(ctx, addr, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithBlock())
}
func (a *stubApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return clibase.WriteJSONOutput(&a.stdout, opts, v)
}

type fakeServer struct {
	corev1.UnimplementedAuthServiceServer
	corev1.UnimplementedSliceServiceServer
	corev1.UnimplementedRepositoryServiceServer
}

func (f *fakeServer) GetAuthStatus(ctx context.Context, _ *corev1.GetAuthStatusRequest) (*corev1.GetAuthStatusResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	vals := md.Get("authorization")
	if len(vals) == 0 || vals[0] != "Bearer valid-token" {
		return nil, status.Error(codes.Unauthenticated, "invalid token")
	}
	return &corev1.GetAuthStatusResponse{
		SubjectId: "user_alice",
		Accounts:  []string{"alice"},
		Memberships: []*corev1.AccountMembership{
			{Account: "alice", Kind: "personal", Role: "owner"},
		},
	}, nil
}

func (f *fakeServer) ResolveSlice(_ context.Context, req *corev1.ResolveSliceRequest) (*corev1.Slice, error) {
	if req.GetRef().GetAccount() == "alice" && req.GetRef().GetSlice() == "home" {
		return &corev1.Slice{
			Ref:        req.GetRef(),
			Definition: &corev1.SliceDefinition{Visibility: "public"},
		}, nil
	}
	return nil, status.Error(codes.NotFound, "not found")
}

func startFakeServer(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	hs := health.NewServer()
	hs.SetServingStatus("", healthv1.HealthCheckResponse_SERVING)
	healthv1.RegisterHealthServer(srv, hs)
	f := &fakeServer{}
	corev1.RegisterAuthServiceServer(srv, f)
	corev1.RegisterSliceServiceServer(srv, f)
	corev1.RegisterRepositoryServiceServer(srv, f)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

func TestDescribeToken(t *testing.T) {
	if kind, exp := DescribeToken("gsk_abc"); kind != "agent API key" || !exp.IsZero() {
		t.Fatalf("gsk token: got (%q, %v)", kind, exp)
	}
	if kind, exp := DescribeToken("clitok_abc"); kind != "CLI session token" || !exp.IsZero() {
		t.Fatalf("clitok token: got (%q, %v)", kind, exp)
	}
	wantExp := time.Unix(1893456000, 0)
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"exp":1893456000}`))
	if kind, exp := DescribeToken("hdr." + payload + ".sig"); kind != "session token" || !exp.Equal(wantExp) {
		t.Fatalf("jwt token: got (%q, %v)", kind, exp)
	}
	if kind, exp := DescribeToken("opaque"); kind != "token" || !exp.IsZero() {
		t.Fatalf("opaque token: got (%q, %v)", kind, exp)
	}
}

func TestCheckFUSEState(t *testing.T) {
	notCalled := func() (bool, error) {
		t.Fatal("probe should not be called when not installed")
		return false, nil
	}
	if c := CheckFUSEState(false, notCalled); c.Status != "skip" || !strings.Contains(c.Hint, "gs init") {
		t.Fatalf("not installed: %+v", c)
	}
	if c := CheckFUSEState(true, func() (bool, error) { return false, nil }); c.Status != "ok" {
		t.Fatalf("working: %+v", c)
	}
	if c := CheckFUSEState(true, func() (bool, error) { return true, errors.New("timeout") }); c.Status != "warn" || !strings.Contains(c.Summary, "not approved") {
		t.Fatalf("timed out: %+v", c)
	}
	if c := CheckFUSEState(true, func() (bool, error) { return false, errors.New("boom") }); c.Status != "warn" || !strings.Contains(c.Summary, "boom") {
		t.Fatalf("failed: %+v", c)
	}
}

func TestNewDoctorCommandJSON(t *testing.T) {
	t.Setenv("GS_NO_SELF_UPDATE", "1")
	t.Setenv("GS_SERVER_ADDR", "")
	addr := startFakeServer(t)

	app := &stubApp{
		cwd:     t.TempDir(),
		home:    t.TempDir(),
		version: "v1.0.0",
	}
	if err := os.MkdirAll(filepath.Dir(app.UserConfigPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := app.WriteUserConfig(workspace.UserConfig{ServerAddr: addr, Token: "valid-token", SubjectID: "user_alice"}); err != nil {
		t.Fatal(err)
	}

	opts := &clibase.Options{Format: "json"}
	cmd := NewDoctorCommand(app, opts, Deps{})
	cmd.SetArgs([]string{"alice/home"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("doctor command failed: %v\nstdout=%s", err, app.stdout.String())
	}

	var out Output
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v\nout=%s", err, app.stdout.String())
	}
	if !out.OK {
		t.Fatalf("expected OK=true, got %+v", out)
	}
	seen := map[string]Check{}
	for _, c := range out.Checks {
		seen[c.Name] = c
	}
	if seen["server"].Status != "ok" || seen["auth"].Status != "ok" || seen["slice"].Status != "ok" {
		t.Fatalf("unexpected checks: %+v", seen)
	}
}

func TestNewValidateCommandLocalAndServer(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	cfgPath := filepath.Join(root, ".gitslice", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("version: 2\nmerge:\n  rules:\n    - paths: [\"go.sum\"]\n      merge: union\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/config/validate" {
			http.NotFound(w, r)
			return
		}
		var req serverSingleFileValidateReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		res := configvalidate.ValidateFile(req.Path, configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, []byte(req.Content), configvalidate.Options{})
		var issues []map[string]any
		for _, iss := range res.GetIssues() {
			issues = append(issues, map[string]any{
				"file":    iss.GetPath(),
				"name":    iss.GetEntry(),
				"code":    iss.GetCode(),
				"message": iss.GetMessage(),
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"valid":  res.GetValid(),
			"issues": issues,
		})
	}))
	t.Cleanup(srv.Close)

	app := &stubApp{
		cwd:     root,
		home:    home,
		version: "v1.0.0",
		cfg:     workspace.UserConfig{ServerAddr: srv.URL, Token: "tok"},
	}
	opts := &clibase.Options{Format: "json"}
	cmd := NewValidateCommand(app, opts, Deps{Insecure: true})
	if _, ok := clibase.SchemaOutputTypeForCommand(cmd); !ok {
		t.Fatal("expected schema output type registered on validate command")
	}
	cmd.SetArgs([]string{"--target=both"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("validate failed: %v\nstdout=%s\nstderr=%s", err, app.stdout.String(), app.stderr.String())
	}

	var out ConfigValidateOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !out.Valid || !out.LocalValidated || !out.ServerValidated || len(out.Files) != 1 {
		t.Fatalf("unexpected validate output: %+v", out)
	}
}

func TestDoctorFUSECheckSaysWhatState(t *testing.T) {
	run := func(installed bool, probe func() (bool, error)) Check {
		d := doctor{}
		d.addFUSECheck(installed, probe)
		if len(d.checks) != 1 {
			t.Fatalf("got %d checks, want 1", len(d.checks))
		}
		return d.checks[0]
	}
	notCalled := func() (bool, error) { t.Fatal("probed without macFUSE installed"); return false, nil }

	if c := run(false, notCalled); c.Status != "skip" || !strings.Contains(c.Hint, "gs init") {
		t.Fatalf("not installed: %+v", c)
	}
	if c := run(true, func() (bool, error) { return false, nil }); c.Status != "ok" {
		t.Fatalf("working: %+v", c)
	}
	timedOut := run(true, func() (bool, error) { return true, errors.New("timeout") })
	if timedOut.Status != "warn" || !strings.Contains(timedOut.Summary, "not approved") || !strings.Contains(timedOut.Hint, "Privacy & Security") {
		t.Fatalf("approval pending: %+v", timedOut)
	}
	if c := run(true, func() (bool, error) { return false, errors.New("mount failed") }); c.Status != "warn" || !strings.Contains(c.Summary, "mount failed") {
		t.Fatalf("broken: %+v", c)
	}
}

func TestValidateLocalBuildPaths(t *testing.T) {
	root := t.TempDir()
	gitsliceDir := filepath.Join(root, ".gitslice")
	subDir := filepath.Join(root, "sub")
	if err := os.MkdirAll(filepath.Join(gitsliceDir, "workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "Dockerfile.ci"), []byte("FROM busybox\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Valid relative dockerfile inside context.
	validYAML := []byte(`version: 2
on:
  manual: {}
bash:
  container:
    build:
      context: sub
      dockerfile: Dockerfile.ci
  run: echo ok
`)
	validPath := filepath.Join(gitsliceDir, "workflows", "ok.yaml")
	if err := os.WriteFile(validPath, validYAML, 0o644); err != nil {
		t.Fatal(err)
	}
	validRes := configvalidate.ValidateFile(".gitslice/workflows/ok.yaml", configv2.ConfigKind_CONFIG_KIND_WORKFLOW, validYAML, configvalidate.Options{IncludeParsed: true})
	checkLocalWorkflowScripts(validPath, validRes, configv2.ValidationSeverity_VALIDATION_SEVERITY_ERROR)
	if !validRes.GetValid() || len(validRes.GetIssues()) != 0 {
		t.Fatalf("expected valid build config, got issues: %+v", validRes.GetIssues())
	}

	// Dockerfile prefixed with build.context triggers missing_dockerfile with relative-path hint.
	dupPrefixYAML := []byte(`version: 2
on:
  manual: {}
bash:
  container:
    build:
      context: sub
      dockerfile: sub/Dockerfile.ci
  run: echo ok
`)
	dupPath := filepath.Join(gitsliceDir, "workflows", "dup.yaml")
	if err := os.WriteFile(dupPath, dupPrefixYAML, 0o644); err != nil {
		t.Fatal(err)
	}
	dupRes := configvalidate.ValidateFile(".gitslice/workflows/dup.yaml", configv2.ConfigKind_CONFIG_KIND_WORKFLOW, dupPrefixYAML, configvalidate.Options{IncludeParsed: true})
	checkLocalWorkflowScripts(dupPath, dupRes, configv2.ValidationSeverity_VALIDATION_SEVERITY_ERROR)
	if dupRes.GetValid() || len(dupRes.GetIssues()) != 1 {
		t.Fatalf("expected 1 missing_dockerfile issue, got valid=%v issues=%+v", dupRes.GetValid(), dupRes.GetIssues())
	}
	if got := dupRes.GetIssues()[0]; got.GetCode() != "missing_dockerfile" || !strings.Contains(got.GetMessage(), `use dockerfile: "Dockerfile.ci"`) {
		t.Fatalf("unexpected dockerfile issue: %+v", got)
	}

	// Missing build.context directory triggers missing_build_context.
	missingCtxYAML := []byte(`version: 2
on:
  manual: {}
bash:
  container:
    build:
      context: does-not-exist
      dockerfile: Dockerfile
  run: echo ok
`)
	missingPath := filepath.Join(gitsliceDir, "workflows", "missing.yaml")
	if err := os.WriteFile(missingPath, missingCtxYAML, 0o644); err != nil {
		t.Fatal(err)
	}
	missingRes := configvalidate.ValidateFile(".gitslice/workflows/missing.yaml", configv2.ConfigKind_CONFIG_KIND_WORKFLOW, missingCtxYAML, configvalidate.Options{IncludeParsed: true})
	checkLocalWorkflowScripts(missingPath, missingRes, configv2.ValidationSeverity_VALIDATION_SEVERITY_ERROR)
	if missingRes.GetValid() || len(missingRes.GetIssues()) != 1 || missingRes.GetIssues()[0].GetCode() != "missing_build_context" {
		t.Fatalf("expected missing_build_context issue, got valid=%v issues=%+v", missingRes.GetValid(), missingRes.GetIssues())
	}
}

func TestDoctorHonorsGSTokenWithoutSavedConfig(t *testing.T) {
	t.Setenv("GITSLICE_NO_UPDATE_CHECK", "1")
	addr := startFakeServer(t)
	home := t.TempDir()
	t.Setenv("GS_TOKEN", "valid-token")
	t.Setenv("GS_SERVER_ADDR", addr)

	app := &stubApp{home: home, cwd: home, version: "v0.4.74"}
	opts := clibase.Options{Format: "json", NonInteractive: true}
	deps := Deps{
		DefaultServerAddr: func() string { return "api.gitslice.io:443" },
		AuthContext: func(ctx context.Context, cfg workspace.UserConfig) context.Context {
			return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+cfg.Token)
		},
		ResolveDialTarget: func(a string) (string, bool) { return a, false },
	}
	if err := runDoctor(app, deps, context.Background(), opts, "alice/home"); err != nil {
		t.Fatalf("runDoctor with GS_TOKEN failed: %v\nstdout:\n%s", err, app.stdout.String())
	}
	var out Output
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal doctor json: %v", err)
	}
	if !out.OK {
		t.Fatalf("expected doctor OK=true with GS_TOKEN, got %+v", out)
	}
	sawConfig, sawAuth := false, false
	for _, chk := range out.Checks {
		if chk.Name == "config" && chk.Status == "ok" && strings.Contains(chk.Summary, "GS_TOKEN") {
			sawConfig = true
		}
		if chk.Name == "auth" && chk.Status == "ok" && strings.Contains(chk.Summary, "user_alice") {
			sawAuth = true
		}
	}
	if !sawConfig || !sawAuth {
		t.Fatalf("expected config and auth checks to validate GS_TOKEN, got %+v", out.Checks)
	}
}

func TestValidateMigrateUpgradesBasicV1Configs(t *testing.T) {
	dir := t.TempDir()
	appCfg := filepath.Join(dir, "app", ".gitslice", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(appCfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(appCfg, []byte("version: 1\nmerge:\n  merge_on_submit: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	app := &stubApp{home: dir, cwd: dir, version: "v0.5.0"}
	opts := clibase.Options{Format: "json", NonInteractive: true}

	// Without --migrate: valid with advisory deprecation warning.
	outBefore, err := EvaluateConfigValidation(app, Deps{}, context.Background(), opts, ConfigValidateParams{
		Target: "local",
	})
	if err != nil {
		t.Fatalf("EvaluateConfigValidation before migrate: %v", err)
	}
	if !outBefore.Valid || outBefore.WarningCount != 1 || len(outBefore.MigratedFiles) != 0 {
		t.Fatalf("before migrate = %+v, want valid=true warnings=1 migrated=0", outBefore)
	}

	// With --migrate: upgrades basic v1 config to v2 in place with 0 warnings.
	outAfter, err := EvaluateConfigValidation(app, Deps{}, context.Background(), opts, ConfigValidateParams{
		Target:  "local",
		Migrate: true,
	})
	if err != nil {
		t.Fatalf("EvaluateConfigValidation with --migrate: %v", err)
	}
	if !outAfter.Valid || outAfter.WarningCount != 0 || len(outAfter.MigratedFiles) != 1 {
		t.Fatalf("after migrate = %+v, want valid=true warnings=0 migrated=1", outAfter)
	}
	got, err := os.ReadFile(appCfg)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "version: 2\nmerge:\n  merge_on_submit: true\n" {
		t.Fatalf("migrated file content = %q", string(got))
	}
}

package importcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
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
	grpcstatus "google.golang.org/grpc/status"
)

type stubApp struct {
	stdout bytes.Buffer
	stderr bytes.Buffer
	cfg    workspace.UserConfig
	cfgErr error
	env    map[string]string
}

func (a *stubApp) Stdin() io.Reader                       { return strings.NewReader("") }
func (a *stubApp) Stdout() io.Writer                      { return &a.stdout }
func (a *stubApp) Stderr() io.Writer                      { return &a.stderr }
func (a *stubApp) Cwd() string                            { return "" }
func (a *stubApp) HomeDir() string                        { return "" }
func (a *stubApp) UserConfigPath() string                 { return "" }
func (a *stubApp) Version() string                        { return "test" }
func (a *stubApp) ColorEnabled(opts clibase.Options) bool { return false }
func (a *stubApp) Getenv(key string) string {
	if a.env != nil {
		return a.env[key]
	}
	return os.Getenv(key)
}
func (a *stubApp) ReadUserConfig() (workspace.UserConfig, error) {
	return a.cfg, a.cfgErr
}
func (a *stubApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return a.cfg, a.cfgErr
}
func (a *stubApp) WriteUserConfig(workspace.UserConfig) error { return nil }
func (a *stubApp) ReadWorkspaceConfig() (workspace.Config, error) {
	return workspace.Config{}, errors.New("no workspace")
}
func (a *stubApp) ResolveCommitLogPath(raw string) (string, error) { return raw, nil }
func (a *stubApp) WithSession(context.Context, func(clibase.Session) error) error {
	return errors.New("unexpected WithSession call")
}
func (a *stubApp) DialServer(context.Context, string) (*grpc.ClientConn, error) {
	return nil, errors.New("unexpected DialServer call")
}
func (a *stubApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return clibase.WriteJSONOutput(&a.stdout, opts, v)
}

func TestNewImportCommandFlagsAndMetadata(t *testing.T) {
	app := &stubApp{}
	opts := &clibase.Options{}
	cmd := NewImportCommand(app, opts, Deps{})

	if cmd.Use != "import <source>" {
		t.Fatalf("Use = %q, want %q", cmd.Use, "import <source>")
	}
	wantDefaults := map[string]string{
		"mount":       "",
		"slice":       "",
		"mode":        "shallow",
		"deep":        "false",
		"max-commits": "0",
		"resume":      "true",
		"retries":     "8",
		"local":       "false",
		"batch-size":  "250",
		"dry-run":     "false",
		"force":       "false",
		"cache-dir":   "",
		"no-cache":    "false",
		"follow":      "false",
	}
	for name, want := range wantDefaults {
		f := cmd.Flags().Lookup(name)
		if f == nil {
			t.Fatalf("missing flag --%s", name)
		}
		if f.DefValue != want {
			t.Errorf("flag --%s default = %q, want %q", name, f.DefValue, want)
		}
	}

	syncCmd, _, err := cmd.Find([]string{"sync"})
	if err != nil || syncCmd == nil || syncCmd.Name() != "sync" {
		t.Fatalf("expected sync subcommand, got %v, %v", syncCmd, err)
	}
	wantSyncDefaults := map[string]string{
		"source":      "",
		"mode":        "",
		"max-commits": "0",
		"resume":      "true",
		"retries":     "8",
		"local":       "true",
		"batch-size":  "250",
		"dry-run":     "false",
		"force":       "false",
		"cache-dir":   "",
		"no-cache":    "false",
		"follow":      "false",
	}
	for name, want := range wantSyncDefaults {
		f := syncCmd.Flags().Lookup(name)
		if f == nil {
			t.Fatalf("missing sync flag --%s", name)
		}
		if f.DefValue != want {
			t.Errorf("sync flag --%s default = %q, want %q", name, f.DefValue, want)
		}
	}
}

func TestParseSyncTargetAndGuards(t *testing.T) {
	ctx := context.Background()
	cfg := workspace.UserConfig{}

	// Mount path formats (/ and //)
	for _, raw := range []string{"/okou-ai/okou", "//okou-ai/okou"} {
		mp, ref, err := parseSyncTarget(ctx, cfg, nil, Deps{}, raw)
		if err != nil || mp != "/okou-ai/okou" || ref != nil {
			t.Fatalf("parseSyncTarget(%q) = (%q, %v, %v), want (/okou-ai/okou, nil, nil)", raw, mp, ref, err)
		}
	}
	// Slice ref formats (/ and :)
	for _, raw := range []string{"okou-ai/okou", "okou-ai:okou"} {
		mp, ref, err := parseSyncTarget(ctx, cfg, nil, Deps{}, raw)
		if err != nil || mp != "" || ref == nil || ref.Account != "okou-ai" || ref.Slice != "okou" {
			t.Fatalf("parseSyncTarget(%q) = (%q, %v, %v), want (\"\", okou-ai/okou, nil)", raw, mp, ref, err)
		}
	}

	// Guard tests
	existing := existingImportInfo{
		Found:           true,
		Source:          "https://github.com/okou-ai/okou",
		MountPath:       "/okou-ai/okou",
		Slice:           &corev1.SliceRef{Account: "okou-ai", Slice: "okou"},
		LastGitCommitID: "abcdef1234567890",
	}
	// --resume=false without --force must refuse with actionable hint
	err := checkPreImportGuard(importRunOptions{
		Source:    "https://github.com/okou-ai/okou",
		MountPath: "/okou-ai/okou",
		Resume:    false,
		Force:     false,
	}, existing)
	if !clibase.IsUserErrorCode(err, "existing_import_conflict") {
		t.Fatalf("expected existing_import_conflict, got %v", err)
	}
	if !strings.Contains(err.Error(), "gs import sync okou-ai/okou") || !strings.Contains(err.Error(), "abcdef123456") {
		t.Fatalf("missing actionable hint in guard error: %v", err)
	}

	// --force overrides guard
	if err := checkPreImportGuard(importRunOptions{
		Source:    "https://github.com/okou-ai/okou",
		MountPath: "/okou-ai/okou",
		Resume:    false,
		Force:     true,
	}, existing); err != nil {
		t.Fatalf("expected --force to bypass pre-guard, got %v", err)
	}

	// Post-begin guard: completed==0 on occupied mount must refuse unless --force
	err = checkPostBeginGuard(importRunOptions{
		Source:    "https://github.com/okou-ai/okou",
		MountPath: "/okou-ai/okou",
		Mode:      "deep",
		Resume:    true,
	}, existing, 0, 0)
	if !clibase.IsUserErrorCode(err, "existing_import_conflict") {
		t.Fatalf("expected post-begin existing_import_conflict, got %v", err)
	}

	// Shallow -> deep upgrade must not use up-to-date fast path
	shallowStatus := &corev1.GetGitImportStatusResponse{
		Found:           true,
		Mode:            "shallow",
		LastGitCommitId: "abcdef1234567890",
	}
	if canUseUpToDateFastPath(true, "deep", shallowStatus) {
		t.Fatal("expected shallow->deep upgrade to bypass up-to-date fast path")
	}
	if !canUseUpToDateFastPath(true, "shallow", shallowStatus) {
		t.Fatal("expected shallow->shallow to allow up-to-date fast path")
	}
}

type fakeSliceClientForFollow struct {
	corev1.SliceServiceClient
	existingSlices map[string]bool
	lastSetReq     *corev1.SetSliceGitMirrorRequest
	setErr         error
}

func (f *fakeSliceClientForFollow) ResolveSlice(_ context.Context, req *corev1.ResolveSliceRequest, _ ...grpc.CallOption) (*corev1.Slice, error) {
	key := req.GetRef().GetAccount() + "/" + req.GetRef().GetSlice()
	if !f.existingSlices[key] {
		return nil, grpcstatus.Error(codes.NotFound, "not found")
	}
	return &corev1.Slice{Ref: req.GetRef()}, nil
}

func (f *fakeSliceClientForFollow) SetSliceGitMirror(_ context.Context, req *corev1.SetSliceGitMirrorRequest, _ ...grpc.CallOption) (*corev1.SliceGitMirror, error) {
	f.lastSetReq = req
	if f.setErr != nil {
		return nil, f.setErr
	}
	return &corev1.SliceGitMirror{
		Slice:            req.GetSlice(),
		Url:              req.GetUrl(),
		Branch:           "main",
		Mode:             req.GetMode(),
		LastPushedCommit: "1234567890abcdef",
		Pending:          true,
	}, nil
}

func TestConfigureFollowMirrorTargetsNamedSliceNotHome(t *testing.T) {
	client := &fakeSliceClientForFollow{
		existingSlices: map[string]bool{"okou-ai/okou": true},
	}
	// Even when authoringSlice is okou-ai/home and explicitSlice is nil,
	// mount /okou-ai/okou resolves to the dedicated slice okou-ai/okou.
	summary, err := configureFollowMirror(
		context.Background(),
		client,
		"/okou-ai/okou",
		"https://github.com/okou-ai/okou",
		"main",
		nil,
		&corev1.SliceRef{Account: "okou-ai", Slice: "home"},
	)
	if err != nil {
		t.Fatalf("configureFollowMirror: %v", err)
	}
	if client.lastSetReq == nil || client.lastSetReq.GetSlice().GetAccount() != "okou-ai" || client.lastSetReq.GetSlice().GetSlice() != "okou" {
		t.Fatalf("SetSliceGitMirror target = %+v, want okou-ai/okou", client.lastSetReq.GetSlice())
	}
	if client.lastSetReq.GetMode() != "follow" || client.lastSetReq.GetUrl() != "https://github.com/okou-ai/okou" {
		t.Fatalf("unexpected SetSliceGitMirror req: %+v", client.lastSetReq)
	}
	if summary.Slice != "okou-ai/okou" || summary.LastPushedCommit != "1234567890abcdef" {
		t.Fatalf("unexpected follow summary: %+v", summary)
	}

	// If no dedicated slice exists, refuse to attach follow mirror to home slice.
	clientNoSlice := &fakeSliceClientForFollow{existingSlices: map[string]bool{}}
	if _, err := configureFollowMirror(
		context.Background(),
		clientNoSlice,
		"/okou-ai/okou",
		"https://github.com/okou-ai/okou",
		"main",
		nil,
		&corev1.SliceRef{Account: "okou-ai", Slice: "home"},
	); err == nil || clientNoSlice.lastSetReq != nil {
		t.Fatalf("expected refusal when only home slice exists, got err=%v req=%+v", err, clientNoSlice.lastSetReq)
	}
}

func TestNewMigrateCommandFlagsAndMetadata(t *testing.T) {
	app := &stubApp{}
	opts := &clibase.Options{}
	cmd := NewMigrateCommand(app, opts, Deps{})

	if cmd.Use != "migrate" {
		t.Fatalf("Use = %q, want %q", cmd.Use, "migrate")
	}
	if cmd.RunE == nil {
		t.Fatal("expected group command migrate to set RunE")
	}
	ghCmd, _, err := cmd.Find([]string{"github"})
	if err != nil || ghCmd == nil || ghCmd.Name() != "github" {
		t.Fatalf("expected github subcommand, got %v, %v", ghCmd, err)
	}
	wantDefaults := map[string]string{
		"account":              "",
		"slice":                "",
		"path":                 "",
		"branch":               "main",
		"visibility":           "private",
		"token-secret":         "GITHUB_MIRROR_TOKEN",
		"token-env":            "",
		"token-file":           "",
		"mirror-changesets":    "true",
		"changeset-ref-prefix": defaultChangesetRefPrefix,
		"check-name":           "github-ci",
		"gh-checks":            "",
		"template-ref":         defaultGitHubActionsTemplateRef,
		"skip-import":          "false",
		"shallow":              "false",
		"dry-run":              "false",
	}
	for name, want := range wantDefaults {
		f := ghCmd.Flags().Lookup(name)
		if f == nil {
			t.Fatalf("missing flag --%s", name)
		}
		if f.DefValue != want {
			t.Errorf("flag --%s default = %q, want %q", name, f.DefValue, want)
		}
	}
}

func TestImportAccountFromMount(t *testing.T) {
	got, err := ImportAccountFromMount("/acme/payment/vendor/repo")
	if err != nil || got != "acme" {
		t.Fatalf("ImportAccountFromMount = (%q, %v), want (\"acme\", nil)", got, err)
	}
	for _, bad := range []string{"", "/", "/acme"} {
		if _, err := ImportAccountFromMount(bad); !clibase.IsUserErrorCode(err, "invalid_mount") {
			t.Fatalf("ImportAccountFromMount(%q): expected invalid_mount error, got %v", bad, err)
		}
	}
}

func TestParseGitHubRepoSpec(t *testing.T) {
	cases := []struct {
		in        string
		wantOwner string
		wantRepo  string
		wantURL   string
		wantErr   bool
	}{
		{in: "acme/app", wantOwner: "acme", wantRepo: "app", wantURL: "https://github.com/acme/app.git"},
		{in: "https://github.com/acme/app", wantOwner: "acme", wantRepo: "app", wantURL: "https://github.com/acme/app.git"},
		{in: "https://github.com/acme/app.git", wantOwner: "acme", wantRepo: "app", wantURL: "https://github.com/acme/app.git"},
		{in: "https://gitlab.com/acme/app", wantErr: true},
		{in: "just-one-segment", wantErr: true},
		{in: "", wantErr: true},
	}
	for _, tc := range cases {
		owner, repo, cloneURL, err := ParseGitHubRepoSpec(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseGitHubRepoSpec(%q) expected error, got %s/%s", tc.in, owner, repo)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ParseGitHubRepoSpec(%q): %v", tc.in, err)
		}
		if owner != tc.wantOwner || repo != tc.wantRepo || cloneURL != tc.wantURL {
			t.Fatalf("ParseGitHubRepoSpec(%q) = (%q, %q, %q), want (%q, %q, %q)", tc.in, owner, repo, cloneURL, tc.wantOwner, tc.wantRepo, tc.wantURL)
		}
	}
}

func TestBuildMigrateSnippets(t *testing.T) {
	wf := BuildMigrateWorkflowSnippet("", "")
	if !strings.Contains(wf, "- main\n") || !strings.Contains(wf, `"gitslice/cs-*"`) {
		t.Fatalf("unexpected default workflow snippet:\n%s", wf)
	}
	wfFile := BuildMigrateWorkflowFileSnippet("", "", "", "")
	if !strings.Contains(wfFile, "GITHUB_TOKEN: GITHUB_MIRROR_TOKEN") ||
		!strings.Contains(wfFile, defaultGitHubActionsTemplateRef) ||
		!strings.Contains(wfFile, "# checks:") {
		t.Fatalf("unexpected default workflow file snippet:\n%s", wfFile)
	}
	if res := configvalidate.ValidateFile(".gitslice/workflows/github-ci.yaml", configv2.ConfigKind_CONFIG_KIND_WORKFLOW, []byte(wfFile), configvalidate.Options{}); !res.GetValid() {
		t.Fatalf("default snippet must validate as v2 .gitslice/workflows/*.yaml, issues=%+v", res.GetIssues())
	}
	custom := BuildMigrateWorkflowFileSnippet("ci", "PAT", "//custom/ref@v1", "unit,lint")
	if !strings.Contains(custom, `checks: "unit,lint"`) || !strings.Contains(custom, "GITHUB_TOKEN: PAT") {
		t.Fatalf("unexpected custom workflow file snippet:\n%s", custom)
	}
	if res := configvalidate.ValidateFile(".gitslice/workflows/ci.yaml", configv2.ConfigKind_CONFIG_KIND_WORKFLOW, []byte(custom), configvalidate.Options{}); !res.GetValid() {
		t.Fatalf("custom snippet must validate as v2 .gitslice/workflows/*.yaml, issues=%+v", res.GetIssues())
	}
}

func TestMigrateGitHubDryRunJSONAndText(t *testing.T) {
	app := &stubApp{cfgErr: errors.New("not signed in")}
	opts := &clibase.Options{Format: "json"}
	cmd := NewMigrateCommand(app, opts, Deps{})
	cmd.SetArgs([]string{
		"github", "acme/payments",
		"--account", "acme",
		"--token-secret", "GH_PAT",
		"--gh-checks", "test,lint",
		"--changeset-ref-prefix", "ci/cs-",
		"--dry-run",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("migrate github --dry-run json: %v", err)
	}
	var got MigrateGitHubResult
	if err := json.Unmarshal(app.stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal json: %v\n%s", err, app.stdout.String())
	}
	if got.Repository != "acme/payments" || got.Slice != "acme/payments" || got.MountPath != "/acme/payments" || !got.DryRun {
		t.Fatalf("unexpected dry-run result: %+v", got)
	}
	if !strings.Contains(got.WorkflowSnippet, `"ci/cs-*"`) {
		t.Fatalf("workflow snippet missing custom prefix:\n%s", got.WorkflowSnippet)
	}
	if !strings.Contains(got.WorkflowFileSnippet, "GITHUB_TOKEN: GH_PAT") || !strings.Contains(got.WorkflowFileSnippet, `checks: "test,lint"`) {
		t.Fatalf("workflow file snippet missing bindings/checks:\n%s", got.WorkflowFileSnippet)
	}

	app.stdout.Reset()
	opts.Format = "text"
	cmdText := NewMigrateCommand(app, opts, Deps{})
	cmdText.SetArgs([]string{"github", "https://github.com/acme/payments.git", "--account", "acme", "--dry-run"})
	if err := cmdText.Execute(); err != nil {
		t.Fatalf("migrate github --dry-run text: %v", err)
	}
	if !strings.Contains(app.stdout.String(), "gs slice mirror rm acme/payments") {
		t.Fatalf("expected reversibility note in text output:\n%s", app.stdout.String())
	}
	if !strings.Contains(app.stdout.String(), ".gitslice/workflows/") {
		t.Fatalf("expected v2 .gitslice/workflows/ instruction in text output:\n%s", app.stdout.String())
	}
}

func fastImportRetries(t *testing.T) {
	t.Helper()
	base, maxDelay := importRetryBaseDelay, importRetryMaxDelay
	importRetryBaseDelay, importRetryMaxDelay = time.Millisecond, 4*time.Millisecond
	t.Cleanup(func() { importRetryBaseDelay, importRetryMaxDelay = base, maxDelay })
}

var errDropped = grpcstatus.Error(codes.Unavailable, "error reading from server: EOF")

func TestImportRetriesWhileTheImportMakesProgress(t *testing.T) {
	fastImportRetries(t)
	var out bytes.Buffer
	attempts := 0
	res, err := importWithRetries(context.Background(), importRetryPolicy{retries: 2, resume: true}, &out, func(progress *int64) (*corev1.ImportGitRepositoryResponse, error) {
		attempts++
		if attempts < 6 {
			*progress = int64(attempts * 100)
			return nil, errDropped
		}
		return &corev1.ImportGitRepositoryResponse{FinalCommitId: "done"}, nil
	})
	if err != nil || res.GetFinalCommitId() != "done" {
		t.Fatalf("import = %v, %v; want it to finish after 6 attempts", res, err)
	}
	if !strings.Contains(out.String(), "connection lost at commit 500 (error reading from server: EOF); reconnecting") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestImportGivesUpAfterRetriesWithoutProgress(t *testing.T) {
	fastImportRetries(t)
	attempts := 0
	_, err := importWithRetries(context.Background(), importRetryPolicy{retries: 3, resume: true}, nil, func(*int64) (*corev1.ImportGitRepositoryResponse, error) {
		attempts++
		return nil, errDropped
	})
	if !errors.Is(err, errDropped) || attempts != 4 {
		t.Fatalf("err %v after %d attempts, want the drop after 1+3", err, attempts)
	}
}

func TestImportDoesNotRetryItsOwnErrors(t *testing.T) {
	fastImportRetries(t)
	attempts := 0
	bad := grpcstatus.Error(codes.InvalidArgument, "clone git repository: remote: Repository not found.")
	_, err := importWithRetries(context.Background(), importRetryPolicy{retries: 5, resume: true}, nil, func(*int64) (*corev1.ImportGitRepositoryResponse, error) {
		attempts++
		return nil, bad
	})
	if err != bad || attempts != 1 {
		t.Fatalf("err %v after %d attempts, want no retry", err, attempts)
	}
}

func TestImportWithoutResumeStopsOncePublished(t *testing.T) {
	fastImportRetries(t)
	attempts := 0
	_, err := importWithRetries(context.Background(), importRetryPolicy{retries: 5}, nil, func(progress *int64) (*corev1.ImportGitRepositoryResponse, error) {
		attempts++
		if attempts == 1 {
			return nil, errDropped
		}
		*progress = 3
		return nil, errDropped
	})
	if attempts != 2 || err == nil || !strings.Contains(err.Error(), "3 commit(s) were published") {
		t.Fatalf("err %v after %d attempts", err, attempts)
	}
}

func TestImportRetryableErrors(t *testing.T) {
	cases := map[error]bool{
		errDropped: true,
		grpcstatus.Error(codes.Internal, "stream terminated by RST_STREAM with error code: INTERNAL_ERROR"): true,
		grpcstatus.Error(codes.Canceled, "context canceled"):                                                true,
		grpcstatus.Error(codes.InvalidArgument, "import mode must be shallow or deep"):                      false,
		grpcstatus.Error(codes.PermissionDenied, "denied"):                                                  false,
		errors.New("plain"): false,
	}
	for err, want := range cases {
		if got := importRetryable(err); got != want {
			t.Errorf("importRetryable(%v) = %v, want %v", err, got, want)
		}
	}
}

type fakeImportClient struct {
	corev1.RepositoryServiceClient
	serve func(ctx context.Context, send func(*corev1.ImportGitRepositoryProgress)) error
}

func (f fakeImportClient) ImportGitRepositoryStream(ctx context.Context, _ *corev1.ImportGitRepositoryRequest, _ ...grpc.CallOption) (corev1.RepositoryService_ImportGitRepositoryStreamClient, error) {
	events := make(chan *corev1.ImportGitRepositoryProgress, 16)
	done := make(chan error, 1)
	go func() {
		done <- f.serve(ctx, func(e *corev1.ImportGitRepositoryProgress) { events <- e })
		close(events)
	}()
	return &fakeImportStream{ctx: ctx, events: events, done: done}, nil
}

type fakeImportStream struct {
	grpc.ClientStream
	ctx    context.Context
	events chan *corev1.ImportGitRepositoryProgress
	done   chan error
}

func (s *fakeImportStream) Recv() (*corev1.ImportGitRepositoryProgress, error) {
	select {
	case e, ok := <-s.events:
		if !ok {
			if err := <-s.done; err != nil {
				return nil, err
			}
			return nil, io.EOF
		}
		return e, nil
	case <-s.ctx.Done():
		return nil, grpcstatus.FromContextError(s.ctx.Err()).Err()
	}
}

func fastStall(t *testing.T) {
	t.Helper()
	saved := importStallTimeout
	importStallTimeout = 80 * time.Millisecond
	t.Cleanup(func() { importStallTimeout = saved })
}

func TestImportAttemptGivesUpOnAServerThatWentSilent(t *testing.T) {
	fastStall(t)
	client := fakeImportClient{serve: func(ctx context.Context, send func(*corev1.ImportGitRepositoryProgress)) error {
		send(&corev1.ImportGitRepositoryProgress{Phase: "published", Current: 7, Total: 9})
		send(&corev1.ImportGitRepositoryProgress{Phase: "working", Current: 7, Total: 9})
		<-ctx.Done()
		return ctx.Err()
	}}
	progress := int64(0)
	start := time.Now()
	_, err := importAttempt(context.Background(), client, &corev1.ImportGitRepositoryRequest{}, &importProgressReporter{quiet: true}, &progress)
	if !errors.Is(err, errImportStalled) || !importRetryable(err) {
		t.Fatalf("err = %v, want a retryable stall", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("took %s to notice", took)
	}
	if progress != 7 {
		t.Fatalf("progress = %d, want 7", progress)
	}
}

func TestImportAttemptWaitsForAServerWithoutHeartbeats(t *testing.T) {
	fastStall(t)
	client := fakeImportClient{serve: func(ctx context.Context, send func(*corev1.ImportGitRepositoryProgress)) error {
		send(&corev1.ImportGitRepositoryProgress{Phase: "uploading_blobs", Current: 1, Total: 1})
		time.Sleep(5 * importStallTimeout)
		send(&corev1.ImportGitRepositoryProgress{Phase: "done", Result: &corev1.ImportGitRepositoryResponse{FinalCommitId: "c1"}})
		return nil
	}}
	progress := int64(0)
	res, err := importAttempt(context.Background(), client, &corev1.ImportGitRepositoryRequest{}, &importProgressReporter{quiet: true}, &progress)
	if err != nil || res.GetFinalCommitId() != "c1" {
		t.Fatalf("import = %v, %v; want it to finish", res, err)
	}
}

func TestImportAttemptStopsWhenTheUserCancels(t *testing.T) {
	fastStall(t)
	ctx, cancel := context.WithCancel(context.Background())
	client := fakeImportClient{serve: func(ctx context.Context, send func(*corev1.ImportGitRepositoryProgress)) error {
		send(&corev1.ImportGitRepositoryProgress{Phase: "working"})
		<-ctx.Done()
		return ctx.Err()
	}}
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	progress := int64(0)
	_, err := importAttempt(ctx, client, &corev1.ImportGitRepositoryRequest{}, &importProgressReporter{quiet: true}, &progress)
	if errors.Is(err, errImportStalled) || err == nil {
		t.Fatalf("err = %v, want cancellation, not stall", err)
	}
}

func TestImportReporterNamesWhatItWaitsFor(t *testing.T) {
	var out bytes.Buffer
	r := importProgressReporter{w: &out}
	r.report(&corev1.ImportGitRepositoryProgress{Phase: "waiting"})
	r.report(&corev1.ImportGitRepositoryProgress{Phase: "working", Current: 3, Total: 9})
	if got := out.String(); got != "waiting for the previous connection of this import to finish its commit...\n" {
		t.Fatalf("output = %q", got)
	}
}

func TestLocalImportHelpers(t *testing.T) {
	meta := parseLocalImportCommitMeta("abcdef1234567890", "Alice", "alice@example.com", "2026-01-02T03:04:05-05:00", "", "subject\n\nbody line\n")
	if meta.Subject != "Import git commit abcdef123456" {
		t.Fatalf("Subject = %q", meta.Subject)
	}
	if meta.Body != "body line" {
		t.Fatalf("Body = %q", meta.Body)
	}
	if meta.AuthoredAt != "2026-01-02T08:04:05Z" {
		t.Fatalf("AuthoredAt = %q", meta.AuthoredAt)
	}

	raw := []byte("100644 blob deadbeef\ta.txt\x00100755 blob cafebabe\tdir/b.sh\x00")
	snapshot := map[string]localImportFile{}
	seen := map[string]struct{}{}
	blobIDs, err := parseLocalGitTreeRecords(raw, "/acme/repo", snapshot, seen, nil)
	if err != nil {
		t.Fatalf("parseLocalGitTreeRecords: %v", err)
	}
	if len(blobIDs) != 2 || snapshot["/acme/repo/dir/b.sh"].Mode != 0o100755 {
		t.Fatalf("unexpected snapshot=%+v blobIDs=%v", snapshot, blobIDs)
	}

	known := map[string]localImportBlobMeta{
		"deadbeef": {BlobID: "b1", ContentHash: "h1", Size: 3},
		"cafebabe": {BlobID: "b2", ContentHash: "h2", Size: 4},
	}
	prev := map[string]localImportMountedFile{
		"/acme/repo/a.txt":   {ContentHash: "h1", Mode: 0o100644}, // unchanged
		"/acme/repo/old.txt": {ContentHash: "h0", Mode: 0o100644}, // deleted
	}
	edits, err := diffInitialLocalSnapshot(prev, snapshot, known)
	if err != nil {
		t.Fatalf("diffInitialLocalSnapshot: %v", err)
	}
	if len(edits) != 2 || edits[0].Path != "/acme/repo/dir/b.sh" || edits[0].Op != "upsert" || edits[1].Path != "/acme/repo/old.txt" || edits[1].Op != "delete" {
		t.Fatalf("unexpected initial edits: %+v", edits)
	}
}

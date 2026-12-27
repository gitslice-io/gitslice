package auto

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type fakeStage2CatalogServer struct {
	corev1.UnimplementedAutomationServiceServer
	corev1.UnimplementedChangesetServiceServer

	mu           sync.Mutex
	listReqs     []*corev1.ListAutomationsRequest
	listRunsReqs []*corev1.ListAutomationRunsRequest
	runAutoReqs  []*corev1.RunAutomationRequest
	listResp     *corev1.ListAutomationsResponse
	listErr      error
	listFn       func(req *corev1.ListAutomationsRequest) (*corev1.ListAutomationsResponse, error)
	listRunsResp *corev1.ListAutomationRunsResponse
	runAutoErr   error
	runAutoResp  *corev1.AutomationRun
}

func (s *fakeStage2CatalogServer) ListAutomations(_ context.Context, req *corev1.ListAutomationsRequest) (*corev1.ListAutomationsResponse, error) {
	s.mu.Lock()
	s.listReqs = append(s.listReqs, req)
	fn := s.listFn
	resp := s.listResp
	err := s.listErr
	s.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	if err != nil {
		return nil, err
	}
	if resp != nil {
		return resp, nil
	}
	return &corev1.ListAutomationsResponse{}, nil
}

func (s *fakeStage2CatalogServer) ListAutomationRuns(_ context.Context, req *corev1.ListAutomationRunsRequest) (*corev1.ListAutomationRunsResponse, error) {
	s.mu.Lock()
	s.listRunsReqs = append(s.listRunsReqs, req)
	resp := s.listRunsResp
	s.mu.Unlock()
	if resp != nil {
		return resp, nil
	}
	return &corev1.ListAutomationRunsResponse{}, nil
}

func (s *fakeStage2CatalogServer) RunAutomation(_ context.Context, req *corev1.RunAutomationRequest) (*corev1.AutomationRun, error) {
	s.mu.Lock()
	s.runAutoReqs = append(s.runAutoReqs, req)
	err := s.runAutoErr
	resp := s.runAutoResp
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if resp != nil {
		return resp, nil
	}
	return &corev1.AutomationRun{Id: "arun_ok", AutomationId: req.GetAutomationId(), Status: "queued"}, nil
}

func startFakeStage2App(t *testing.T, srv *fakeStage2CatalogServer, cwd string, outsideWS bool) *rerunDialApp {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	corev1.RegisterAutomationServiceServer(gs, srv)
	corev1.RegisterChangesetServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	base := newStubApp(cwd)
	if outsideWS {
		base.wsErr = workspace.ErrNotInWorkspace
	}
	base.userCfg = workspace.UserConfig{ServerAddr: lis.Addr().String(), Token: "tok"}
	return &rerunDialApp{stubApp: base, addr: lis.Addr().String()}
}

func boolPtr(v bool) *bool { return &v }

type noDefaultAccountApp struct {
	*rerunDialApp
}

type noDefaultAccountSession struct {
	*rerunStubSession
}

func (s *noDefaultAccountSession) ResolveAccount(raw string) (string, error) {
	if strings.TrimSpace(raw) != "" {
		return strings.TrimSpace(raw), nil
	}
	return "", clibase.UserError("account_required", "no default account", "")
}

func (a *noDefaultAccountApp) WithSession(ctx context.Context, fn func(clibase.Session) error) error {
	conn, err := a.DialServer(ctx, a.addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	return fn(&noDefaultAccountSession{rerunStubSession: &rerunStubSession{ctx: ctx, conn: conn}})
}

func TestAutoListOutsideWorkspaceDefaultsToAccountCatalogAndFormatsTextAndJSON(t *testing.T) {
	t.Setenv("GS_WEB_URL", "https://gitslice.test")
	now := time.Now().UTC()
	twoHoursAgo := now.Add(-2 * time.Hour).Format(time.RFC3339)

	srv := &fakeStage2CatalogServer{
		listResp: &corev1.ListAutomationsResponse{
			CommitId:            "sha256:abc123",
			SourceRef:           "refs/accounts/gitslice/main",
			ProjectionCommitId:  "sha256:abc123",
			ProjectionStatus:    "fresh",
			ProjectionUpdatedAt: now.Format(time.RFC3339),
			Automations: []*corev1.AutomationDefinition{
				{
					Id:               "daily-security-review",
					Name:             "daily-security-review",
					Folder:           "/gitslice",
					SourceOrigin:     "workflow_file",
					ConfigFile:       "/gitslice/.gitslice/workflows/daily-security-review.yaml",
					DisplayName:      "Daily Security Review",
					Description:      "Audit dependencies and authz boundaries",
					TargetSlice:      "gitslice/home",
					Enabled:          boolPtr(true),
					Required:         false,
					RunsOn:           []string{"agent-linux"},
					On:               []string{"schedule", "manual"},
					Action:           "agent",
					Schedule:         &corev1.AutomationScheduleInfo{Cron: "0 9 * * *", Timezone: "UTC", NextFireAt: now.Add(22 * time.Hour).Format(time.RFC3339)},
					LastRun:          &corev1.AutomationRunSummary{Id: "arun_last_1", Status: "succeeded", EventKind: "schedule", FinishedAt: twoHoursAgo},
					DefinitionCommit: "sha256:abc123",
				},
				{
					Id:           "ops/legacy-cleanup",
					Name:         "legacy-cleanup",
					Folder:       "/gitslice/ops",
					SourceOrigin: "automations",
					ConfigFile:   "/gitslice/ops/.gitslice/config.yaml",
					Description:  "Disabled maintenance job",
					Enabled:      boolPtr(false),
					Required:     true,
					On:           []string{"manual"},
					Action:       "bash",
				},
			},
		},
	}

	app := startFakeStage2App(t, srv, t.TempDir(), true)

	// 1. Outside a workspace with no args or flags -> defaults to account_catalog (no path_required error!).
	opts := clibase.Options{Format: "text"}
	cmd := NewCommand(app, &opts, Deps{})
	cmd.SetArgs([]string{"ls"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("gs auto ls outside workspace failed: %v", err)
	}
	if len(srv.listReqs) != 1 {
		t.Fatalf("expected 1 ListAutomations call, got %d", len(srv.listReqs))
	}
	req := srv.listReqs[0]
	if req.GetScope() != "account_catalog" || req.GetAccount() != "gitslice" || req.GetPath() != "" {
		t.Fatalf("unexpected request: scope=%q account=%q path=%q", req.GetScope(), req.GetAccount(), req.GetPath())
	}

	textOut := app.stdout.String()
	for _, want := range []string{
		"ID",
		"TRIGGERS / SCHEDULE",
		"LAST RUN",
		"FOLDER / SLICE",
		"DESCRIPTION",
		"daily-security-review",
		"schedule (0 9 * * *), manual",
		"succeeded 2h ago",
		"//gitslice (gitslice/home)",
		"Audit dependencies and authz boundaries",
		"ops/legacy-cleanup [disabled]",
	} {
		if !strings.Contains(textOut, want) {
			t.Fatalf("gs auto ls text output missing %q:\n%s", want, textOut)
		}
	}

	// 2. --json emits all enriched Stage 2 fields including enabled:false.
	app.stdout.Reset()
	jsonOpts := clibase.Options{Format: "json"}
	cmdJSON := NewCommand(app, &jsonOpts, Deps{})
	cmdJSON.SetArgs([]string{"ls"})
	if err := cmdJSON.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("gs auto ls --json failed: %v", err)
	}
	var payload AutomationListOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal ls json: %v\n%s", err, app.stdout.String())
	}
	if payload.Scope != "account_catalog" || payload.Account != "gitslice" || payload.ProjectionStatus != "fresh" || payload.SourceRef != "refs/accounts/gitslice/main" {
		t.Fatalf("unexpected list metadata: %+v", payload)
	}
	if len(payload.Automations) != 2 {
		t.Fatalf("got %d automations, want 2", len(payload.Automations))
	}
	first := payload.Automations[0]
	if first.SourceOrigin != "workflow_file" ||
		first.ConfigFile != "/gitslice/.gitslice/workflows/daily-security-review.yaml" ||
		first.DisplayName != "Daily Security Review" ||
		first.TargetSlice != "gitslice/home" ||
		first.Enabled == nil || !*first.Enabled ||
		len(first.RunsOn) != 1 || first.RunsOn[0] != "agent-linux" ||
		first.Schedule == nil || first.Schedule.Cron != "0 9 * * *" ||
		first.LastRun == nil || first.LastRun.ID != "arun_last_1" || first.LastRun.WebURL != "https://gitslice.test/runs/arun_last_1" {
		t.Fatalf("unexpected first enriched automation JSON: %+v", first)
	}
	second := payload.Automations[1]
	if second.Enabled == nil || *second.Enabled || !second.Required {
		t.Fatalf("expected second automation enabled=false and required=true, got %+v", second)
	}
	if !strings.Contains(app.stdout.String(), `"enabled": false`) {
		t.Fatalf("expected explicit enabled:false in JSON output:\n%s", app.stdout.String())
	}
}

func TestAutoListCatalogFlagsSliceRelatedAndValidation(t *testing.T) {
	srv := &fakeStage2CatalogServer{
		listResp: &corev1.ListAutomationsResponse{},
	}
	app := startFakeStage2App(t, srv, t.TempDir(), true)

	// 1. All catalog filter flags map onto ListAutomationsRequest.
	opts := clibase.Options{Format: "json"}
	cmd := NewCommand(app, &opts, Deps{})
	cmd.SetArgs([]string{
		"ls", "--all", "--account", "acme", "--on", "manual",
		"--scheduled", "--manual", "--checks", "--search", "deploy",
		"--include-disabled", "--limit", "25", "--ref", "refs/accounts/acme/main",
	})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("ls with catalog flags failed: %v", err)
	}
	req := srv.listReqs[len(srv.listReqs)-1]
	if req.GetScope() != "account_catalog" ||
		req.GetAccount() != "acme" ||
		req.GetTrigger() != "manual" ||
		!req.GetHasSchedule() ||
		!req.GetHasManual() ||
		!req.GetIsCheck() ||
		req.GetQuery() != "deploy" ||
		!req.GetIncludeDisabled() ||
		req.GetPageSize() != 25 ||
		req.GetRef() != "refs/accounts/acme/main" {
		t.Fatalf("unexpected catalog request: %+v", req)
	}

	// 2. --slice uses slice_related scope and expands bare slice slugs.
	app.stdout.Reset()
	cmdSlice := NewCommand(app, &opts, Deps{})
	cmdSlice.SetArgs([]string{"ls", "--slice", "acme/cli"})
	if err := cmdSlice.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("ls --slice acme/cli failed: %v", err)
	}
	reqSlice := srv.listReqs[len(srv.listReqs)-1]
	if reqSlice.GetScope() != "slice_related" || reqSlice.GetSlice() != "acme/cli" || reqSlice.GetAccount() != "acme" {
		t.Fatalf("unexpected slice_related request: %+v", reqSlice)
	}

	app.stdout.Reset()
	cmdBareSlice := NewCommand(app, &opts, Deps{})
	cmdBareSlice.SetArgs([]string{"ls", "--slice", "cli"})
	if err := cmdBareSlice.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("ls --slice cli failed: %v", err)
	}
	reqBare := srv.listReqs[len(srv.listReqs)-1]
	if reqBare.GetScope() != "slice_related" || reqBare.GetSlice() != "gitslice/cli" || reqBare.GetAccount() != "gitslice" {
		t.Fatalf("unexpected bare slice request: %+v", reqBare)
	}

	// Explicit slice ID (`sl_...`) passes through unchanged without rewriting to `<account>/sl_...`
	// and succeeds even when no default account is available.
	app.stdout.Reset()
	cmdSliceID := NewCommand(app, &opts, Deps{})
	cmdSliceID.SetArgs([]string{"ls", "--slice", "sl_01abc123"})
	if err := cmdSliceID.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("ls --slice sl_01abc123 failed: %v", err)
	}
	reqSliceID := srv.listReqs[len(srv.listReqs)-1]
	if reqSliceID.GetScope() != "slice_related" || reqSliceID.GetSlice() != "sl_01abc123" {
		t.Fatalf("unexpected sl_ slice ID request: %+v", reqSliceID)
	}

	noAcctApp := &noDefaultAccountApp{rerunDialApp: app}
	noAcctApp.stdout.Reset()
	cmdSliceIDNoAcct := NewCommand(noAcctApp, &opts, Deps{})
	cmdSliceIDNoAcct.SetArgs([]string{"ls", "--slice", "sl_01noacct"})
	if err := cmdSliceIDNoAcct.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("ls --slice sl_01noacct without default account failed: %v", err)
	}
	reqSliceIDNoAcct := srv.listReqs[len(srv.listReqs)-1]
	if reqSliceIDNoAcct.GetScope() != "slice_related" || reqSliceIDNoAcct.GetSlice() != "sl_01noacct" || reqSliceIDNoAcct.GetAccount() != "" {
		t.Fatalf("unexpected sl_ slice ID (no default account) request: %+v", reqSliceIDNoAcct)
	}

	// 3. Canonical folder + catalog flag scopes catalog with folder_prefix and inferred account.
	app.stdout.Reset()
	cmdFolderFilter := NewCommand(app, &opts, Deps{})
	cmdFolderFilter.SetArgs([]string{"ls", "//acme/ops", "--manual"})
	if err := cmdFolderFilter.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("ls //acme/ops --manual failed: %v", err)
	}
	reqFF := srv.listReqs[len(srv.listReqs)-1]
	if reqFF.GetScope() != "account_catalog" || reqFF.GetAccount() != "acme" || reqFF.GetFolderPrefix() != "/acme/ops" || !reqFF.GetHasManual() {
		t.Fatalf("unexpected folder+filter request: %+v", reqFF)
	}

	// 4. Invalid --limit returns invalid_argument.
	for _, bad := range []string{"0", "201"} {
		cmdBad := NewCommand(app, &opts, Deps{})
		cmdBad.SetArgs([]string{"ls", "--limit", bad})
		if err := cmdBad.ExecuteContext(context.Background()); !clibase.IsUserErrorCode(err, "invalid_argument") {
			t.Fatalf("--limit %s: err = %v, want invalid_argument", bad, err)
		}
	}
}

func TestAutoListInsideWorkspaceFolderShowsInheritedFrom(t *testing.T) {
	wsRoot := t.TempDir()
	gsDir := filepath.Join(wsRoot, ".gs")
	folderDir := filepath.Join(wsRoot, "gitslice", "src", "cli")
	if err := os.MkdirAll(gsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(folderDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gsDir, "slice.json"), []byte(`{"account":"gitslice","slice":"cli","included_paths":["/gitslice/src/cli"]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := &fakeStage2CatalogServer{
		listResp: &corev1.ListAutomationsResponse{
			CommitId: "sha256:def456",
			Automations: []*corev1.AutomationDefinition{
				{
					Id:            "src/cli-unit",
					Folder:        "/gitslice/src",
					InheritedFrom: "/gitslice/src",
					On:            []string{"changeset.created", "changeset.updated"},
					Action:        "bash",
					Required:      true,
					Description:   "Run CLI unit tests",
				},
			},
		},
	}
	app := startFakeStage2App(t, srv, folderDir, false)
	app.wsCfg = workspace.Config{Account: "gitslice", Slice: "cli", IncludedPaths: []string{"/gitslice/src/cli"}}

	opts := clibase.Options{Format: "text"}
	cmd := NewCommand(app, &opts, Deps{})
	cmd.SetArgs([]string{"ls"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("ls inside workspace failed: %v", err)
	}
	req := srv.listReqs[0]
	if req.GetScope() != "" || req.GetPath() != "/gitslice/src/cli" {
		t.Fatalf("expected clean folder discovery (scope='', path='/gitslice/src/cli'), got scope=%q path=%q", req.GetScope(), req.GetPath())
	}
	if !strings.Contains(app.stdout.String(), "inherited from //gitslice/src") {
		t.Fatalf("expected inherited_from indicator in output:\n%s", app.stdout.String())
	}
	if !strings.Contains(app.stdout.String(), "on changeset.created,changeset.updated") {
		t.Fatalf("expected legacy folder discovery trigger format in output:\n%s", app.stdout.String())
	}
}

func TestAutoRunsFolderAndStatusFilters(t *testing.T) {
	srv := &fakeStage2CatalogServer{
		listRunsResp: &corev1.ListAutomationRunsResponse{
			Runs: []*corev1.AutomationRun{
				{Id: "arun_match", Account: "acme", AutomationId: "ops/deploy", Folder: "/acme/ops", EventKind: "manual", Status: "failed", CreatedAt: "2026-12-27T00:00:00Z"},
				{Id: "arun_wrong_status", Account: "acme", AutomationId: "ops/deploy", Folder: "/acme/ops", EventKind: "manual", Status: "succeeded", CreatedAt: "2026-12-27T00:00:00Z"},
				{Id: "arun_wrong_folder", Account: "acme", AutomationId: "web/build", Folder: "/acme/web", EventKind: "manual", Status: "failed", CreatedAt: "2026-12-27T00:00:00Z"},
			},
		},
	}
	app := startFakeStage2App(t, srv, t.TempDir(), true)

	opts := clibase.Options{Format: "json"}
	cmd := NewCommand(app, &opts, Deps{})
	cmd.SetArgs([]string{"runs", "--folder", "//acme/ops", "--status", "FAILED", "--event", "manual", "--limit", "10"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("gs auto runs --folder --status failed: %v", err)
	}
	if len(srv.listRunsReqs) != 1 {
		t.Fatalf("expected 1 ListAutomationRuns call, got %d", len(srv.listRunsReqs))
	}
	req := srv.listRunsReqs[0]
	if req.GetAccount() != "acme" || req.GetFolder() != "/acme/ops" || req.GetStatus() != "failed" || req.GetEventKind() != "manual" {
		t.Fatalf("unexpected ListAutomationRunsRequest: %+v", req)
	}
	var out struct {
		Runs []AutomationRunOutput `json:"runs"`
	}
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode runs json: %v", err)
	}
	if len(out.Runs) != 1 || out.Runs[0].ID != "arun_match" {
		t.Fatalf("filtered runs = %+v, want only arun_match", out.Runs)
	}
}

func TestAutoRunNotFoundSuggestsUpToFiveClosestManualIDs(t *testing.T) {
	srv := &fakeStage2CatalogServer{
		runAutoErr: grpcstatus.Error(codes.NotFound, "automation \"deploy-web\" not found"),
		listFn: func(req *corev1.ListAutomationsRequest) (*corev1.ListAutomationsResponse, error) {
			if req.GetScope() == "account_catalog" {
				return &corev1.ListAutomationsResponse{
					Automations: []*corev1.AutomationDefinition{
						{Id: "web/deploy-web", On: []string{"manual"}},
						{Id: "ops/deploy-vm", On: []string{"manual"}},
						{Id: "ops/deploy-api", On: []string{"manual"}},
						{Id: "ops/deploy-worker", On: []string{"manual"}},
						{Id: "ops/deploy-staging", On: []string{"manual"}},
						{Id: "ops/deploy-canary", On: []string{"manual"}},
						{Id: "src/unit-tests", On: []string{"manual"}},
					},
				}, nil
			}
			return &corev1.ListAutomationsResponse{}, nil
		},
	}
	app := startFakeStage2App(t, srv, t.TempDir(), true)

	opts := clibase.Options{Format: "text", NonInteractive: true}
	cmd := NewCommand(app, &opts, Deps{})
	cmd.SetArgs([]string{"run", "deploy-web", "--account", "gitslice"})
	err := cmd.ExecuteContext(context.Background())
	if err == nil {
		t.Fatal("expected not_found error")
	}
	cmdErr, ok := clibase.AsError(err)
	if !ok || cmdErr.Code != "not_found" {
		t.Fatalf("expected structured not_found error, got %v", err)
	}
	if !strings.Contains(cmdErr.Hint, "Did you mean: web/deploy-web") {
		t.Fatalf("expected web/deploy-web ranked first in Did you mean hint, got %q", cmdErr.Hint)
	}
	// Verify catalog query used scope=account_catalog & has_manual=true.
	var sawCatalog bool
	for _, r := range srv.listReqs {
		if r.GetScope() == "account_catalog" && r.GetHasManual() && r.GetAccount() == "gitslice" {
			sawCatalog = true
		}
	}
	if !sawCatalog {
		t.Fatalf("expected account_catalog has_manual=true lookup, saw reqs: %+v", srv.listReqs)
	}
	// Verify at most 5 suggestions are included.
	after := strings.TrimPrefix(cmdErr.Hint, "Did you mean: ")
	listPart, _, _ := strings.Cut(after, "?")
	parts := strings.Split(listPart, ", ")
	if len(parts) > 5 {
		t.Fatalf("got %d suggestions (%v), want at most 5", len(parts), parts)
	}
	if parts[0] != "web/deploy-web" {
		t.Fatalf("first suggestion = %q, want web/deploy-web", parts[0])
	}

	// Verify typo matching (Levenshtein) works too.
	typoSuggestions := suggestClosestAutomationIDs("ops/dploy-vm", []*corev1.AutomationDefinition{
		{Id: "ops/deploy-vm"},
		{Id: "web/build"},
	}, 5)
	if len(typoSuggestions) != 1 || typoSuggestions[0] != "ops/deploy-vm" {
		t.Fatalf("typo suggestions = %v, want [ops/deploy-vm]", typoSuggestions)
	}
}

func TestAutoWorkflowAliasesOnCommand(t *testing.T) {
	app := newStubApp(t.TempDir())
	opts := &clibase.Options{}
	cmd := NewCommand(app, opts, Deps{})
	hasAlias := func(want string) bool {
		for _, a := range cmd.Aliases {
			if a == want {
				return true
			}
		}
		return false
	}
	for _, want := range []string{"automation", "automations", "workflow", "workflows"} {
		if !hasAlias(want) {
			t.Fatalf("auto command missing alias %q (aliases=%v)", want, cmd.Aliases)
		}
	}
}

func TestFindLocalAutomationLoadsWorkflowsDir(t *testing.T) {
	root := t.TempDir()
	wfDir := filepath.Join(root, "acme", "ops", ".gitslice", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wfDir, "deploy.yaml"), []byte(`version: 1
display_name: Deploy Ops
on: [manual]
action:
  worker: deploy.js
`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, name, def, err := findLocalAutomation(filepath.Join(root, "acme", "ops"), "acme", "ops/deploy")
	if err != nil {
		t.Fatalf("findLocalAutomation workflows/*.yaml: %v", err)
	}
	if name != "deploy" || def.Action.Worker != "deploy.js" {
		t.Fatalf("unexpected local workflow: name=%q def=%+v", name, def)
	}
}

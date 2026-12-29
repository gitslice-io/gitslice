package changeset

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type fakeSymmetryServer struct {
	*fakePushLandServer
	corev1.UnimplementedCheckServiceServer

	symMu         sync.Mutex
	events        []string
	allowCalls    []*corev1.AllowPatchsetSecretsRequest
	allowErr      error
	allowRunIDs   []string
	diffCalls     []*corev1.DiffChangesetRequest
	diffResp      *corev1.DiffChangesetResponse
	getCalls      []string
	updateCalls   []*corev1.UpdateChangesetRequest
	unchangedNext bool
}

func newFakeSymmetryServer() *fakeSymmetryServer {
	return &fakeSymmetryServer{
		fakePushLandServer: newFakePushLandServer(),
	}
}

func (s *fakeSymmetryServer) recordEvent(e string) {
	s.symMu.Lock()
	defer s.symMu.Unlock()
	s.events = append(s.events, e)
}

func (s *fakeSymmetryServer) CreateChangeset(_ context.Context, req *corev1.CreateChangesetRequest) (*corev1.Changeset, error) {
	s.recordEvent("CreateChangeset")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextCSSeq++
	csID := fmt.Sprintf("cs_200000000%d", s.nextCSSeq)
	cs := &corev1.Changeset{
		Id:             csID,
		AuthoringSlice: req.GetAuthoringSlice(),
		TargetRef:      req.GetTargetRef(),
		BaseCommitId:   req.GetBaseCommitId(),
		Title:          req.GetTitle(),
		Description:    req.GetDescription(),
		Status:         "draft",
	}
	s.changesets[csID] = cs
	return cs, nil
}

func (s *fakeSymmetryServer) GetChangeset(ctx context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	s.symMu.Lock()
	s.getCalls = append(s.getCalls, req.GetChangesetId())
	s.symMu.Unlock()
	s.recordEvent("GetChangeset:" + req.GetChangesetId())
	return s.fakePushLandServer.GetChangeset(ctx, req)
}

func (s *fakeSymmetryServer) UpdateChangeset(ctx context.Context, req *corev1.UpdateChangesetRequest) (*corev1.Patchset, error) {
	s.symMu.Lock()
	s.updateCalls = append(s.updateCalls, req)
	unchanged := s.unchangedNext
	s.unchangedNext = false
	s.symMu.Unlock()
	s.recordEvent("UpdateChangeset:" + req.GetChangesetId())

	if unchanged {
		s.mu.Lock()
		defer s.mu.Unlock()
		cs, ok := s.changesets[req.GetChangesetId()]
		if !ok {
			return nil, grpcstatus.Errorf(codes.NotFound, "changeset %s not found", req.GetChangesetId())
		}
		if cur := CurrentPatchset(cs); cur != nil {
			return cur, nil
		}
	}
	return s.fakePushLandServer.UpdateChangeset(ctx, req)
}

func (s *fakeSymmetryServer) EnqueueLand(ctx context.Context, req *corev1.EnqueueLandRequest) (*corev1.LandQueueEntry, error) {
	s.recordEvent("EnqueueLand:" + req.GetChangesetId() + ":" + req.GetExpectedCurrentPatchsetId())
	return s.fakePushLandServer.EnqueueLand(ctx, req)
}

func (s *fakeSymmetryServer) SubmitChangeset(ctx context.Context, req *corev1.SubmitChangesetRequest) (*corev1.SubmitChangesetResponse, error) {
	s.recordEvent("SubmitChangeset:" + req.GetChangesetId())
	return s.fakePushLandServer.SubmitChangeset(ctx, req)
}

func (s *fakeSymmetryServer) SubmitStack(_ context.Context, req *corev1.SubmitStackRequest) (*corev1.SubmitStackResponse, error) {
	s.recordEvent("SubmitStack:" + req.GetStackId())
	return &corev1.SubmitStackResponse{
		StackId: req.GetStackId(),
		Status:  "submitted",
	}, nil
}

func (s *fakeSymmetryServer) ListChecks(_ context.Context, _ *corev1.ListChecksRequest) (*corev1.ListChecksResponse, error) {
	return &corev1.ListChecksResponse{EvaluationStatus: "ok"}, nil
}

func (s *fakeSymmetryServer) AllowPatchsetSecrets(_ context.Context, req *corev1.AllowPatchsetSecretsRequest) (*corev1.AllowPatchsetSecretsResponse, error) {
	s.symMu.Lock()
	s.allowCalls = append(s.allowCalls, req)
	err := s.allowErr
	runIDs := append([]string(nil), s.allowRunIDs...)
	s.symMu.Unlock()
	s.recordEvent("AllowPatchsetSecrets:" + req.GetChangesetId() + ":" + req.GetPatchsetId())
	if err != nil {
		return nil, err
	}
	return &corev1.AllowPatchsetSecretsResponse{
		ChangesetId:       req.GetChangesetId(),
		PatchsetId:        req.GetPatchsetId(),
		RetriggeredRunIds: runIDs,
	}, nil
}

func (s *fakeSymmetryServer) DiffChangeset(_ context.Context, req *corev1.DiffChangesetRequest) (*corev1.DiffChangesetResponse, error) {
	s.symMu.Lock()
	s.diffCalls = append(s.diffCalls, req)
	resp := s.diffResp
	s.symMu.Unlock()
	s.recordEvent("DiffChangeset:" + req.GetChangesetId())
	if resp != nil {
		return resp, nil
	}
	return &corev1.DiffChangesetResponse{
		ChangedPaths: []string{"/acme/app/a.go", "/acme/app/b.go"},
		Diff:         "diff --git a/acme/app/a.go b/acme/app/a.go\n--- a/acme/app/a.go\n+++ b/acme/app/a.go\n@@ -1,1 +1,2 @@\n package app\n+// added\n",
	}, nil
}

func startFakeSymmetryGRPC(t *testing.T, srv *fakeSymmetryServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer()
	corev1.RegisterChangesetServiceServer(gs, srv)
	corev1.RegisterChangesetStackServiceServer(gs, srv)
	corev1.RegisterBlobServiceServer(gs, srv)
	corev1.RegisterWorkflowServiceServer(gs, srv)
	corev1.RegisterCheckServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	return lis.Addr().String()
}

func TestSymmetryCommandFlagsRegistered(t *testing.T) {
	app := newStubApp()
	opts := &clibase.Options{Format: "text"}
	csCmd := NewCSCommand(app, opts, Deps{})
	top := NewTopLevelCommands(app, opts, Deps{})

	findTop := func(name string) *cobra.Command {
		for _, c := range top {
			if c.Name() == name {
				return c
			}
		}
		t.Fatalf("missing top-level command %q", name)
		return nil
	}
	findCS := func(name string) *cobra.Command {
		sub, _, err := csCmd.Find([]string{name})
		if err != nil || sub == nil || sub.Name() != name {
			t.Fatalf("missing cs subcommand %q: sub=%v err=%v", name, sub, err)
		}
		return sub
	}

	// 1. `gs cs update [changeset] [--all] [--allow]`
	csUpdate := findCS("update")
	if csUpdate.Use != "update [changeset]" {
		t.Fatalf("cs update Use = %q, want %q", csUpdate.Use, "update [changeset]")
	}
	for _, flagName := range []string{"all", "allow", "exclude"} {
		if csUpdate.Flags().Lookup(flagName) == nil {
			t.Fatalf("cs update missing --%s flag", flagName)
		}
	}
	if err := csUpdate.Args(csUpdate, []string{"cs_1"}); err != nil {
		t.Fatalf("cs update should accept 1 positional arg, got err: %v", err)
	}
	if err := csUpdate.Args(csUpdate, []string{"cs_1", "cs_2"}); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("cs update should reject 2 positional args, got err: %v", err)
	}

	// 2. `--allow` on create, cs create, cs update, push, modify, land
	for _, tc := range []struct {
		name string
		cmd  *cobra.Command
	}{
		{"gs create", findTop("create")},
		{"gs cs create", findCS("create")},
		{"gs cs update", csUpdate},
		{"gs push", findTop("push")},
		{"gs modify", findTop("modify")},
		{"gs land", findTop("land")},
	} {
		if tc.cmd.Flags().Lookup("allow") == nil {
			t.Fatalf("%s missing --allow flag", tc.name)
		}
	}

	// 3. `gs cs show` diff flags matching `gs show`
	csShow := findCS("show")
	for _, flagName := range []string{"brief", "no-edits", "name-only", "stat", "patch", "unified"} {
		if csShow.Flags().Lookup(flagName) == nil {
			t.Fatalf("cs show missing --%s flag", flagName)
		}
	}
	if f := csShow.Flags().ShorthandLookup("p"); f == nil || f.Name != "patch" {
		t.Fatalf("cs show -p shorthand = %v, want patch", f)
	}
	if f := csShow.Flags().ShorthandLookup("U"); f == nil || f.Name != "unified" {
		t.Fatalf("cs show -U shorthand = %v, want unified", f)
	}
}

func TestCSUpdate_ExplicitTargetAndAllow(t *testing.T) {
	srv := newFakeSymmetryServer()
	addr := startFakeSymmetryGRPC(t, srv)
	app, deps, root := setupPushLandWorkspace(t, addr)

	// Seed two changesets: active workspace changeset and another standalone changeset.
	srv.changesets["cs_active0001"] = &corev1.Changeset{
		Id:                    "cs_active0001",
		Status:                "draft",
		AuthoringSlice:        &corev1.SliceRef{Account: "acme", Slice: "app"},
		CurrentPatchsetId:     "ps_active_1",
		CurrentPatchsetNumber: 1,
		Patchsets:             []*corev1.Patchset{{Id: "ps_active_1", Number: 1}},
	}
	srv.changesets["cs_target0002"] = &corev1.Changeset{
		Id:                    "cs_target0002",
		Status:                "draft",
		AuthoringSlice:        &corev1.SliceRef{Account: "acme", Slice: "app"},
		CurrentPatchsetId:     "ps_target_1",
		CurrentPatchsetNumber: 1,
		Patchsets:             []*corev1.Patchset{{Id: "ps_target_1", Number: 1}},
	}
	initialState := workspace.State{
		BaseCommitID:       "base-commit-1",
		CurrentChangesetID: "cs_active0001",
		CurrentPatchsetID:  "ps_active_1",
	}
	if err := workspace.WriteJSONFile(filepath.Join(root, ".gs", "state.json"), initialState, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(root, ".gs", "conflicts.json"), workspace.ConflictState{
		ChangesetID: "cs_active0001",
		Conflicts:   []workspace.Conflict{{Path: "/acme/app/conflict.go"}},
	}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "acme", "app", "edit.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Execute `gs cs update cs_target0002 --all --allow` via Cobra command wiring.
	opts := &clibase.Options{Format: "json"}
	csCmd := NewCSCommand(app, opts, deps)
	csCmd.SetArgs([]string{"update", "cs_target0002", "--all", "--allow"})
	if err := csCmd.Execute(); err != nil {
		t.Fatalf("gs cs update cs_target0002 --all --allow failed: %v", err)
	}

	var out ChangesetOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode JSON output: %v\nraw: %s", err, app.stdout.String())
	}
	if out.ChangesetID != "cs_target0002" || out.PatchsetNumber != 2 || !out.SecretsAllowed {
		t.Fatalf("unexpected output: %+v", out)
	}
	if len(srv.allowCalls) != 1 || srv.allowCalls[0].GetChangesetId() != "cs_target0002" || srv.allowCalls[0].GetPatchsetId() != out.PatchsetID {
		t.Fatalf("unexpected allowCalls: %+v", srv.allowCalls)
	}

	// Workspace state and active conflict state must remain untouched for non-active target.
	var afterState workspace.State
	if err := workspace.ReadJSONFile(filepath.Join(root, ".gs", "state.json"), &afterState); err != nil {
		t.Fatal(err)
	}
	if afterState.CurrentChangesetID != "cs_active0001" || afterState.CurrentPatchsetID != "ps_active_1" {
		t.Fatalf("workspace state mutated for non-active update: %+v", afterState)
	}
	if _, err := os.Stat(filepath.Join(root, ".gs", "conflicts.json")); err != nil {
		t.Fatalf("active changeset conflicts.json should not be cleared when updating another changeset: %v", err)
	}

	// Now test unchanged patchset with `--allow` on the active changeset (after clearing conflict file).
	if err := os.Remove(filepath.Join(root, ".gs", "conflicts.json")); err != nil {
		t.Fatal(err)
	}
	srv.unchangedNext = true
	app.stdout.Reset()
	csCmd2 := NewCSCommand(app, &clibase.Options{Format: "text"}, deps)
	csCmd2.SetArgs([]string{"update", "--allow"})
	if err := csCmd2.Execute(); err != nil {
		t.Fatalf("gs cs update --allow (unchanged) failed: %v", err)
	}
	if len(srv.allowCalls) != 2 || srv.allowCalls[1].GetChangesetId() != "cs_active0001" || srv.allowCalls[1].GetPatchsetId() != "ps_active_1" {
		t.Fatalf("expected AllowPatchsetSecrets even when patchset unchanged, got: %+v", srv.allowCalls)
	}
}

func TestAllowFlagAcrossCreatePushModifyAndLand(t *testing.T) {
	t.Run("gs cs create --allow invokes AllowPatchsetSecrets on created patchset", func(t *testing.T) {
		srv := newFakeSymmetryServer()
		addr := startFakeSymmetryGRPC(t, srv)
		app, deps, root := setupPushLandWorkspace(t, addr)
		if err := os.WriteFile(filepath.Join(root, "acme", "app", "a.go"), []byte("package app\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		csCmd := NewCSCommand(app, &clibase.Options{Format: "json"}, deps)
		csCmd.SetArgs([]string{"create", "-m", "Allow on cs create", "--allow"})
		if err := csCmd.Execute(); err != nil {
			t.Fatalf("gs cs create --allow failed: %v", err)
		}
		var out ChangesetOutput
		if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
			t.Fatalf("decode json: %v", err)
		}
		if !out.SecretsAllowed || len(srv.allowCalls) != 1 || srv.allowCalls[0].GetChangesetId() != out.ChangesetID || srv.allowCalls[0].GetPatchsetId() != out.PatchsetID {
			t.Fatalf("unexpected allow result: out=%+v calls=%+v", out, srv.allowCalls)
		}
	})

	t.Run("gs create --allow --submit calls AllowPatchsetSecrets before SubmitStack", func(t *testing.T) {
		srv := newFakeSymmetryServer()
		addr := startFakeSymmetryGRPC(t, srv)
		app, deps, root := setupPushLandWorkspace(t, addr)
		if err := os.WriteFile(filepath.Join(root, "acme", "app", "b.go"), []byte("package app\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		rootCmd := &cobra.Command{Use: "gs", SilenceErrors: true, SilenceUsage: true}
		rootCmd.AddCommand(NewTopLevelCommands(app, &clibase.Options{Format: "text"}, deps)...)
		rootCmd.SetArgs([]string{"create", "-m", "Allow before submit", "--allow", "--submit"})
		if err := rootCmd.Execute(); err != nil {
			t.Fatalf("gs create --allow --submit failed: %v", err)
		}
		if len(srv.allowCalls) != 1 {
			t.Fatalf("expected 1 allow call, got %d", len(srv.allowCalls))
		}
		allowIdx := slices.IndexFunc(srv.events, func(e string) bool { return strings.HasPrefix(e, "AllowPatchsetSecrets:") })
		submitIdx := slices.IndexFunc(srv.events, func(e string) bool {
			return strings.HasPrefix(e, "SubmitChangeset:") || strings.HasPrefix(e, "SubmitStack:")
		})
		if allowIdx < 0 || submitIdx < 0 || allowIdx > submitIdx {
			t.Fatalf("expected AllowPatchsetSecrets before submit, events = %v", srv.events)
		}
	})

	t.Run("gs push --allow --land calls AllowPatchsetSecrets once before EnqueueLand", func(t *testing.T) {
		srv := newFakeSymmetryServer()
		addr := startFakeSymmetryGRPC(t, srv)
		app, deps, root := setupPushLandWorkspace(t, addr)
		if err := os.WriteFile(filepath.Join(root, "acme", "app", "c.go"), []byte("package app\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		rootCmd := &cobra.Command{Use: "gs", SilenceErrors: true, SilenceUsage: true}
		rootCmd.AddCommand(NewTopLevelCommands(app, &clibase.Options{Format: "text"}, deps)...)
		rootCmd.SetArgs([]string{"push", "-m", "Push allow land", "--allow", "--land"})
		if err := rootCmd.Execute(); err != nil {
			t.Fatalf("gs push --allow --land failed: %v", err)
		}
		if len(srv.allowCalls) != 1 {
			t.Fatalf("expected exactly 1 AllowPatchsetSecrets call (no duplicate), got %d: %+v", len(srv.allowCalls), srv.allowCalls)
		}
		allowIdx := slices.IndexFunc(srv.events, func(e string) bool { return strings.HasPrefix(e, "AllowPatchsetSecrets:") })
		enqueueIdx := slices.IndexFunc(srv.events, func(e string) bool { return strings.HasPrefix(e, "EnqueueLand:") })
		if allowIdx < 0 || enqueueIdx < 0 || allowIdx > enqueueIdx {
			t.Fatalf("expected AllowPatchsetSecrets before EnqueueLand, events = %v", srv.events)
		}
	})

	t.Run("gs modify --allow calls AllowPatchsetSecrets on updated patchset", func(t *testing.T) {
		srv := newFakeSymmetryServer()
		addr := startFakeSymmetryGRPC(t, srv)
		app, deps, root := setupPushLandWorkspace(t, addr)
		if err := os.WriteFile(filepath.Join(root, "acme", "app", "m.go"), []byte("package app\n// v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := RunPush(app, deps, context.Background(), clibase.Options{Format: "text"}, PushOptions{Message: "Initial"}); err != nil {
			t.Fatalf("initial push failed: %v", err)
		}
		if err := os.WriteFile(filepath.Join(root, "acme", "app", "m.go"), []byte("package app\n// v2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		app.stdout.Reset()
		rootCmd := &cobra.Command{Use: "gs", SilenceErrors: true, SilenceUsage: true}
		rootCmd.AddCommand(NewTopLevelCommands(app, &clibase.Options{Format: "json"}, deps)...)
		rootCmd.SetArgs([]string{"modify", "--allow"})
		if err := rootCmd.Execute(); err != nil {
			t.Fatalf("gs modify --allow failed: %v", err)
		}
		var out ChangesetOutput
		if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
			t.Fatalf("decode json: %v", err)
		}
		if out.PatchsetNumber != 2 || !out.SecretsAllowed || len(srv.allowCalls) != 1 || srv.allowCalls[0].GetPatchsetId() != out.PatchsetID {
			t.Fatalf("unexpected modify --allow result: out=%+v calls=%+v", out, srv.allowCalls)
		}
	})

	t.Run("gs land --allow auto-pushes v2 then allows v2 before EnqueueLand", func(t *testing.T) {
		srv := newFakeSymmetryServer()
		addr := startFakeSymmetryGRPC(t, srv)
		app, deps, root := setupPushLandWorkspace(t, addr)
		if err := os.WriteFile(filepath.Join(root, "acme", "app", "l.go"), []byte("package app\n// v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := RunPush(app, deps, context.Background(), clibase.Options{Format: "text"}, PushOptions{Message: "Initial"}); err != nil {
			t.Fatalf("initial push failed: %v", err)
		}
		if err := os.WriteFile(filepath.Join(root, "acme", "app", "l.go"), []byte("package app\n// v2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		srv.events = nil
		app.stdout.Reset()

		rootCmd := &cobra.Command{Use: "gs", SilenceErrors: true, SilenceUsage: true}
		rootCmd.AddCommand(NewTopLevelCommands(app, &clibase.Options{Format: "json"}, deps)...)
		rootCmd.SetArgs([]string{"land", "--allow"})
		if err := rootCmd.Execute(); err != nil {
			t.Fatalf("gs land --allow failed: %v", err)
		}
		var out LandQueueEntryOutput
		if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
			t.Fatalf("decode json: %v\nraw: %s", err, app.stdout.String())
		}
		if !out.PushedBeforeLand || !out.SecretsAllowed {
			t.Fatalf("expected PushedBeforeLand=true and SecretsAllowed=true, got %+v", out)
		}
		if len(srv.allowCalls) != 1 {
			t.Fatalf("expected exactly 1 AllowPatchsetSecrets call, got %d: %+v", len(srv.allowCalls), srv.allowCalls)
		}
		if !strings.HasSuffix(srv.allowCalls[0].GetPatchsetId(), "_2") {
			t.Fatalf("expected AllowPatchsetSecrets on auto-pushed v2 patchset, got %q", srv.allowCalls[0].GetPatchsetId())
		}
		updateIdx := slices.IndexFunc(srv.events, func(e string) bool { return strings.HasPrefix(e, "UpdateChangeset:") })
		allowIdx := slices.IndexFunc(srv.events, func(e string) bool { return strings.HasPrefix(e, "AllowPatchsetSecrets:") })
		enqueueIdx := slices.IndexFunc(srv.events, func(e string) bool { return strings.HasPrefix(e, "EnqueueLand:") })
		if updateIdx < 0 || allowIdx < 0 || enqueueIdx < 0 || !(updateIdx < allowIdx && allowIdx < enqueueIdx) {
			t.Fatalf("expected UpdateChangeset < AllowPatchsetSecrets < EnqueueLand, events = %v", srv.events)
		}
	})

	t.Run("gs land without --allow does not call AllowPatchsetSecrets and --allow fails clearly on PermissionDenied", func(t *testing.T) {
		srv := newFakeSymmetryServer()
		addr := startFakeSymmetryGRPC(t, srv)
		app, deps, root := setupPushLandWorkspace(t, addr)
		if err := os.WriteFile(filepath.Join(root, "acme", "app", "p.go"), []byte("package app\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Plain gs land must not call AllowPatchsetSecrets.
		if err := RunLand(app, deps, context.Background(), clibase.Options{Format: "text"}, "", LandOptions{Message: "Plain land", AutoMerge: true, WaitForChecks: true}); err != nil {
			t.Fatalf("plain gs land failed: %v", err)
		}
		if len(srv.allowCalls) != 0 {
			t.Fatalf("plain gs land should not call AllowPatchsetSecrets, got %+v", srv.allowCalls)
		}

		// With --allow and server PermissionDenied, gs land must fail clearly and not EnqueueLand.
		srv.allowErr = grpcstatus.Error(codes.PermissionDenied, "account-admin permission required to allow secrets")
		enqueueBefore := len(srv.enqueueCalls)
		err := RunLand(app, deps, context.Background(), clibase.Options{Format: "text"}, "", LandOptions{
			NoPush:        true,
			AutoMerge:     true,
			WaitForChecks: true,
			AllowSecrets:  true,
		})
		if grpcstatus.Code(err) != codes.PermissionDenied {
			t.Fatalf("expected PermissionDenied error, got %v", err)
		}
		if len(srv.enqueueCalls) != enqueueBefore {
			t.Fatalf("EnqueueLand should not be called after AllowPatchsetSecrets PermissionDenied")
		}
	})

	t.Run("gs land --allow rejected with --status", func(t *testing.T) {
		app := newStubApp()
		err := RunLand(app, Deps{}, context.Background(), clibase.Options{Format: "text"}, "cs_1", LandOptions{
			Status:       true,
			AllowSecrets: true,
		})
		if !clibase.IsUserErrorCode(err, "invalid_args") {
			t.Fatalf("expected invalid_args for --allow --status, got %v", err)
		}
	})
}

func TestCSShowDiffFlagsDelegateToDiffChangeset(t *testing.T) {
	srv := newFakeSymmetryServer()
	addr := startFakeSymmetryGRPC(t, srv)
	app, deps, _ := setupPushLandWorkspace(t, addr)

	srv.changesets["cs_diff0001"] = &corev1.Changeset{
		Id:                    "cs_diff0001",
		Status:                "submitted",
		Title:                 "Diff me",
		CurrentPatchsetId:     "ps_1",
		CurrentPatchsetNumber: 1,
	}
	var gotContextLines int
	deps.CompactUnifiedDiff = func(diff string, contextLines int) string {
		gotContextLines = contextLines
		return diff
	}

	cases := []struct {
		name        string
		args        []string
		wantSubstr  string
		wantContext int
	}{
		{
			name:       "--name-only",
			args:       []string{"show", "cs_diff0001", "--name-only"},
			wantSubstr: "/acme/app/a.go\n/acme/app/b.go\n",
		},
		{
			name:       "--stat",
			args:       []string{"show", "cs_diff0001", "--stat"},
			wantSubstr: "2 changed path(s)",
		},
		{
			name:        "-p",
			args:        []string{"show", "cs_diff0001", "-p"},
			wantSubstr:  "+// added",
			wantContext: clibase.DefaultDiffContextLines,
		},
		{
			name:        "-U 1",
			args:        []string{"show", "cs_diff0001", "-U", "1"},
			wantSubstr:  "+// added",
			wantContext: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app.stdout.Reset()
			gotContextLines = -99
			beforeDiffs := len(srv.diffCalls)
			beforeGets := len(srv.getCalls)

			csCmd := NewCSCommand(app, &clibase.Options{Format: "text"}, deps)
			csCmd.SetArgs(tc.args)
			if err := csCmd.Execute(); err != nil {
				t.Fatalf("cs %v failed: %v", tc.args, err)
			}
			if len(srv.diffCalls) != beforeDiffs+1 {
				t.Fatalf("expected DiffChangeset call for %v, diffCalls=%d", tc.args, len(srv.diffCalls))
			}
			if len(srv.getCalls) != beforeGets {
				t.Fatalf("expected no GetChangeset call when diff flag is set, getCalls=%v", srv.getCalls)
			}
			if !strings.Contains(app.stdout.String(), tc.wantSubstr) {
				t.Fatalf("output %q missing %q", app.stdout.String(), tc.wantSubstr)
			}
			if tc.wantContext != 0 && gotContextLines != tc.wantContext {
				t.Fatalf("CompactUnifiedDiff contextLines = %d, want %d", gotContextLines, tc.wantContext)
			}
		})
	}

	// Plain `gs cs show cs_diff0001` without diff flags still calls GetChangeset.
	app.stdout.Reset()
	beforeGets := len(srv.getCalls)
	beforeDiffs := len(srv.diffCalls)
	csCmd := NewCSCommand(app, &clibase.Options{Format: "text"}, deps)
	csCmd.SetArgs([]string{"show", "cs_diff0001"})
	if err := csCmd.Execute(); err != nil {
		t.Fatalf("plain cs show failed: %v", err)
	}
	if len(srv.getCalls) != beforeGets+1 || len(srv.diffCalls) != beforeDiffs {
		t.Fatalf("expected plain cs show to call GetChangeset only; getCalls=%d diffCalls=%d", len(srv.getCalls), len(srv.diffCalls))
	}
}

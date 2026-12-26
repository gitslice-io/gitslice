package changeset

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type fakeGuardrailsServer struct {
	*fakeSymmetryServer
	blobUploads atomic.Int64
	listReqs    []*corev1.ListChangesetsRequest
}

func newFakeGuardrailsServer() *fakeGuardrailsServer {
	return &fakeGuardrailsServer{
		fakeSymmetryServer: newFakeSymmetryServer(),
	}
}

func (s *fakeGuardrailsServer) UploadBlob(ctx context.Context, req *corev1.UploadBlobRequest) (*corev1.UploadBlobResponse, error) {
	s.blobUploads.Add(1)
	return s.fakeSymmetryServer.UploadBlob(ctx, req)
}

func (s *fakeGuardrailsServer) UploadBlobs(ctx context.Context, req *corev1.UploadBlobsRequest) (*corev1.UploadBlobsResponse, error) {
	s.blobUploads.Add(int64(len(req.GetBlobs())))
	return s.fakeSymmetryServer.UploadBlobs(ctx, req)
}

func (s *fakeGuardrailsServer) ListChangesets(_ context.Context, req *corev1.ListChangesetsRequest) (*corev1.ListChangesetsResponse, error) {
	s.symMu.Lock()
	s.listReqs = append(s.listReqs, req)
	s.symMu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*corev1.Changeset
	statusFilter := strings.TrimSpace(req.GetStatus())
	for _, cs := range s.changesets {
		if statusFilter != "" && cs.GetStatus() != statusFilter {
			continue
		}
		out = append(out, cs)
	}
	slices.SortFunc(out, func(a, b *corev1.Changeset) int {
		return strings.Compare(a.GetId(), b.GetId())
	})
	return &corev1.ListChangesetsResponse{Changesets: out}, nil
}

func startFakeGuardrailsGRPC(t *testing.T, srv *fakeGuardrailsServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer()
	corev1.RegisterChangesetServiceServer(gs, srv)
	corev1.RegisterChangesetStackServiceServer(gs, srv)
	corev1.RegisterBlobServiceServer(gs, srv)
	corev1.RegisterAutomationServiceServer(gs, srv)
	corev1.RegisterCheckServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	return lis.Addr().String()
}

func TestConflictMarkersGuardBlocksPushCreateAndUpdateBeforeBlobUpload(t *testing.T) {
	conflictContent := "package app\n\n<<<<<<< HEAD\nvar v = 1\n=======\nvar v = 2\n>>>>>>> main\n"

	t.Run("gs push rejects conflict block before uploading blobs and allows override flag", func(t *testing.T) {
		srv := newFakeGuardrailsServer()
		addr := startFakeGuardrailsGRPC(t, srv)
		app, deps, root := setupPushLandWorkspace(t, addr)
		if err := os.WriteFile(filepath.Join(root, "acme", "app", "conflict.go"), []byte(conflictContent), 0o644); err != nil {
			t.Fatal(err)
		}

		rootCmd := &cobra.Command{Use: "gs", SilenceErrors: true, SilenceUsage: true}
		rootCmd.AddCommand(NewTopLevelCommands(app, &clibase.Options{Format: "text"}, deps)...)
		rootCmd.SetArgs([]string{"push", "-m", "Should fail"})
		err := rootCmd.Execute()
		if !clibase.IsUserErrorCode(err, "conflict_markers") {
			t.Fatalf("expected conflict_markers error from gs push, got %v", err)
		}
		if !strings.Contains(err.Error(), "conflict.go") || !strings.Contains(err.Error(), "line 3") {
			t.Fatalf("expected file+line in error, got %q", err.Error())
		}
		if srv.blobUploads.Load() != 0 {
			t.Fatalf("expected 0 blob uploads when blocked by conflict_markers, got %d", srv.blobUploads.Load())
		}

		// With --allow-conflict-markers, push proceeds.
		app.stdout.Reset()
		rootCmd2 := &cobra.Command{Use: "gs", SilenceErrors: true, SilenceUsage: true}
		rootCmd2.AddCommand(NewTopLevelCommands(app, &clibase.Options{Format: "text"}, deps)...)
		rootCmd2.SetArgs([]string{"push", "-m", "Allowed fixture", "--allow-conflict-markers"})
		if err := rootCmd2.Execute(); err != nil {
			t.Fatalf("expected gs push --allow-conflict-markers to succeed, got %v", err)
		}
	})

	t.Run("gs create and gs cs create reject conflict block before uploading blobs", func(t *testing.T) {
		srv := newFakeGuardrailsServer()
		addr := startFakeGuardrailsGRPC(t, srv)
		app, deps, root := setupPushLandWorkspace(t, addr)
		if err := os.WriteFile(filepath.Join(root, "acme", "app", "merge.txt"), []byte(conflictContent), 0o644); err != nil {
			t.Fatal(err)
		}

		rootCmd := &cobra.Command{Use: "gs", SilenceErrors: true, SilenceUsage: true}
		rootCmd.AddCommand(NewTopLevelCommands(app, &clibase.Options{Format: "text"}, deps)...)
		rootCmd.SetArgs([]string{"create", "-m", "Should fail"})
		err := rootCmd.Execute()
		if !clibase.IsUserErrorCode(err, "conflict_markers") {
			t.Fatalf("expected conflict_markers from gs create, got %v", err)
		}

		csCmd := NewCSCommand(app, &clibase.Options{Format: "text"}, deps)
		csCmd.SetArgs([]string{"create", "-m", "Should fail"})
		err = csCmd.Execute()
		if !clibase.IsUserErrorCode(err, "conflict_markers") {
			t.Fatalf("expected conflict_markers from gs cs create, got %v", err)
		}
		if srv.blobUploads.Load() != 0 {
			t.Fatalf("expected 0 blob uploads, got %d", srv.blobUploads.Load())
		}
	})

	t.Run("gs cs update rejects conflict block before uploading blobs", func(t *testing.T) {
		srv := newFakeGuardrailsServer()
		addr := startFakeGuardrailsGRPC(t, srv)
		app, deps, root := setupPushLandWorkspace(t, addr)
		srv.changesets["cs_upd0001"] = &corev1.Changeset{
			Id:                    "cs_upd0001",
			Status:                "draft",
			AuthoringSlice:        &corev1.SliceRef{Account: "acme", Slice: "app"},
			CurrentPatchsetId:     "ps_upd_1",
			CurrentPatchsetNumber: 1,
			Patchsets:             []*corev1.Patchset{{Id: "ps_upd_1", Number: 1}},
		}
		if err := workspace.WriteJSONFile(filepath.Join(root, ".gs", "state.json"), workspace.State{
			BaseCommitID:       "base-commit-1",
			CurrentChangesetID: "cs_upd0001",
			CurrentPatchsetID:  "ps_upd_1",
		}, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "acme", "app", "bad.go"), []byte(conflictContent), 0o644); err != nil {
			t.Fatal(err)
		}

		csCmd := NewCSCommand(app, &clibase.Options{Format: "text"}, deps)
		csCmd.SetArgs([]string{"update"})
		err := csCmd.Execute()
		if !clibase.IsUserErrorCode(err, "conflict_markers") {
			t.Fatalf("expected conflict_markers from gs cs update, got %v", err)
		}
		if srv.blobUploads.Load() != 0 {
			t.Fatalf("expected 0 blob uploads, got %d", srv.blobUploads.Load())
		}
	})

	t.Run("safe files with markdown underlines, single literals, and binary NUL bytes pass gs push", func(t *testing.T) {
		srv := newFakeGuardrailsServer()
		addr := startFakeGuardrailsGRPC(t, srv)
		app, deps, root := setupPushLandWorkspace(t, addr)
		if err := os.WriteFile(filepath.Join(root, "acme", "app", "DOC.md"), []byte("Heading\n=======\n\n<<<<<<< note only\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "acme", "app", "sample.go"), []byte("package app\nvar marker = \"<<<<<<< HEAD\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "acme", "app", "blob.bin"), []byte("\x00<<<<<<< HEAD\na\n=======\nb\n>>>>>>> main\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		rootCmd := &cobra.Command{Use: "gs", SilenceErrors: true, SilenceUsage: true}
		rootCmd.AddCommand(NewTopLevelCommands(app, &clibase.Options{Format: "text"}, deps)...)
		rootCmd.SetArgs([]string{"push", "-m", "Clean docs and binary"})
		if err := rootCmd.Execute(); err != nil {
			t.Fatalf("expected gs push to accept safe files, got %v", err)
		}
	})
}

func TestCSListStatusAllReturnsAllStatusesAndDocumentsHelp(t *testing.T) {
	srv := newFakeGuardrailsServer()
	addr := startFakeGuardrailsGRPC(t, srv)
	app, deps, _ := setupPushLandWorkspace(t, addr)

	srv.changesets["cs_list0001"] = &corev1.Changeset{
		Id:     "cs_list0001",
		Status: "draft",
		Title:  "Draft change",
	}
	srv.changesets["cs_list0002"] = &corev1.Changeset{
		Id:     "cs_list0002",
		Status: "submitted",
		Title:  "Submitted change",
	}
	srv.changesets["cs_list0003"] = &corev1.Changeset{
		Id:     "cs_list0003",
		Status: "abandoned",
		Title:  "Abandoned change",
	}

	for _, statusArg := range []string{"all", "ALL", "All"} {
		t.Run("status="+statusArg, func(t *testing.T) {
			app.stdout.Reset()
			csCmd := NewCSCommand(app, &clibase.Options{Format: "json"}, deps)
			csCmd.SetArgs([]string{"list", "--status", statusArg})
			if err := csCmd.Execute(); err != nil {
				t.Fatalf("gs cs list --status %s failed: %v", statusArg, err)
			}
			var res corev1.ListChangesetsResponse
			if err := json.Unmarshal(app.stdout.Bytes(), &res); err != nil {
				t.Fatalf("decode json: %v\nraw: %s", err, app.stdout.String())
			}
			if len(res.GetChangesets()) != 3 {
				t.Fatalf("got %d changesets for --status %s, want 3 (all statuses): %+v", len(res.GetChangesets()), statusArg, res.GetChangesets())
			}
			lastReq := srv.listReqs[len(srv.listReqs)-1]
			if lastReq.GetStatus() != "" {
				t.Fatalf("expected empty RPC status filter for --status %s, got %q", statusArg, lastReq.GetStatus())
			}
		})
	}

	// Verify --status draft still filters to draft only.
	app.stdout.Reset()
	csCmd := NewCSCommand(app, &clibase.Options{Format: "json"}, deps)
	csCmd.SetArgs([]string{"list", "--status", "draft"})
	if err := csCmd.Execute(); err != nil {
		t.Fatalf("gs cs list --status draft failed: %v", err)
	}
	var draftRes corev1.ListChangesetsResponse
	if err := json.Unmarshal(app.stdout.Bytes(), &draftRes); err != nil {
		t.Fatalf("decode json: %v", err)
	}
	if len(draftRes.GetChangesets()) != 1 || draftRes.GetChangesets()[0].GetStatus() != "draft" {
		t.Fatalf("expected only draft changeset, got %+v", draftRes.GetChangesets())
	}

	// Verify help text documents "all" alongside draft/submitted/abandoned.
	helpCmd := NewCSCommand(app, &clibase.Options{Format: "text"}, deps)
	listSub, _, err := helpCmd.Find([]string{"list"})
	if err != nil || listSub == nil {
		t.Fatalf("find list subcommand: %v", err)
	}
	flag := listSub.Flags().Lookup("status")
	if flag == nil {
		t.Fatal("missing --status flag on gs cs list")
	}
	for _, kw := range []string{"all", "draft", "submitted", "abandoned"} {
		if !strings.Contains(flag.Usage, kw) {
			t.Fatalf("--status help %q missing %q", flag.Usage, kw)
		}
	}
}

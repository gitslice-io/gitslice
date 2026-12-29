package climem

import (
	"bytes"
	"context"
	"encoding/json"
	"gitslice.io/gitslice/cli"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/service"
	"gitslice.io/gitslice/server/storage"
)

func TestCheckAllowCLIAndSchema(t *testing.T) {
	ctx := context.Background()
	const (
		aliceToken = "alice-allow-tok"
		bobToken   = "bob-allow-tok"
		danaToken  = "dana-allow-tok"
	)
	serverAddr, mem := startAgentSignupServerWithStores(t, false, map[string]string{
		aliceToken: "user_alice",
		bobToken:   "user_bob",
		danaToken:  "user_dana",
	})

	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddPersonalAccount("user_bob", "bob")
	mem.AddPersonalAccount("user_dana", "dana")
	mem.AddAccountRole("user_alice", "acme", "owner")

	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "payment"}, []string{"/acme/payment"}, "private")
	if _, err := mem.Slices.SetMember(ctx, slice.GetId(), "user_bob", "contributor", "user_alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Slices.SetMember(ctx, slice.GetId(), "user_dana", "writer", "user_alice"); err != nil {
		t.Fatal(err)
	}

	cfgYAML := []byte("version: 2\nchecks:\n  unit:\n    runs_on: pool\n    container:\n      image: alpine\n    run: echo ok\n")
	cfgHash := objectid.RawContentHash(cfgYAML)
	mem.PutObject(objectstore.BlobKey(cfgHash), cfgYAML)
	mem.PutCommitWithFiles("commit_cli_allow_seed", []storage.FileEntry{{
		Path:        "/acme/payment/.gitslice/config.yaml",
		BlobID:      objectid.BlobID(cfgYAML),
		ContentHash: cfgHash,
		Mode:        0o100644,
		Size:        int64(len(cfgYAML)),
	}}, []string{"/acme/payment/.gitslice/config.yaml"})

	runner, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "cli-allow-ci",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Runners.ExposeRunner(ctx, runner.GetId(), slice.GetId(), "user_alice"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mem.Runners.SetSliceRunnerPool(ctx, slice.GetId(), []string{runner.GetId()}); err != nil {
		t.Fatal(err)
	}

	handlers := service.New(service.Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Runners:    mem.Runners,
		Workflows:  mem.Workflows,
	}, mem.Objects, nil)
	ref, err := mem.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	bobCtx := authctx.WithSubjectID(ctx, "user_bob")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}

	createPatch := func(title string) (*corev1.Changeset, *corev1.Patchset, *corev1.Patchset) {
		t.Helper()
		cs, err := handlers.Changeset.CreateChangeset(bobCtx, &corev1.CreateChangesetRequest{
			AuthoringSlice: sliceRef,
			TargetRef:      storage.DefaultTargetRef,
			BaseCommitId:   ref.CommitId,
			Title:          title,
		})
		if err != nil {
			t.Fatal(err)
		}
		up := func(path, content string) *corev1.Patchset {
			upload, err := handlers.Blob.UploadBlob(bobCtx, &corev1.UploadBlobRequest{Data: []byte(content), Slice: sliceRef})
			if err != nil {
				t.Fatal(err)
			}
			ps, err := handlers.Changeset.UpdateChangeset(bobCtx, &corev1.UpdateChangesetRequest{
				ChangesetId:  cs.GetId(),
				BaseCommitId: ref.CommitId,
				FileEdits: []*corev1.FileEdit{{
					Op:          "upsert",
					Path:        path,
					BlobId:      upload.BlobId,
					ContentHash: upload.ContentHash,
					Mode:        0o100644,
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			return ps
		}
		ps1 := up("/acme/payment/app.go", "package payment\nconst V = 1\n")
		ps2 := up("/acme/payment/app.go", "package payment\nconst V = 2\n")
		return cs, ps1, ps2
	}

	csA, ps1A, ps2A := createPatch("allow cli A")
	csB, ps1B, _ := createPatch("allow cli B")

	setupHome := func(token, subjectID string) string {
		home := t.TempDir()
		r := cli.Runner{Home: home}
		if err := r.WriteUserConfig(cli.UserConfig{ServerAddr: serverAddr, Token: token, SubjectID: subjectID}); err != nil {
			t.Fatal(err)
		}
		return home
	}
	runCLI := func(home, dir string, args ...string) (string, string, error) {
		var stdout, stderr bytes.Buffer
		r := cli.Runner{Home: home, Dir: dir, Stdout: &stdout, Stderr: &stderr}
		err := r.Run(ctx, args)
		return stdout.String(), stderr.String(), err
	}

	bobHome := setupHome(bobToken, "user_bob")
	danaHome := setupHome(danaToken, "user_dana")

	// Contributor cannot run gs cs allow-secrets.
	if _, _, err := runCLI(bobHome, "", "cs", "allow-secrets", csA.GetId()); err == nil || !strings.Contains(strings.ToLower(err.Error()), "permission denied") {
		t.Fatalf("contributor gs cs allow-secrets err = %v, want permission denied", err)
	}

	// Writer runs gs cs allow-secrets --patchset <ps1> <cs> in text mode.
	outText, stderr, err := runCLI(danaHome, "", "cs", "allow-secrets", csA.GetId(), "--patchset", ps1A.GetId())
	if err != nil {
		t.Fatalf("writer gs cs allow-secrets text failed: %v\nstderr:\n%s", err, stderr)
	}
	if !strings.Contains(outText, "allowed secrets for "+storage.ShortChangesetID(csA.GetId())) {
		t.Fatalf("unexpected text output:\n%s", outText)
	}

	// Writer runs gs cs allow-secrets <cs> --json for current patchset (ps2A).
	outJSON, stderr, err := runCLI(danaHome, "", "cs", "allow-secrets", csA.GetId(), "--json")
	if err != nil {
		t.Fatalf("writer gs cs allow-secrets json failed: %v\nstderr:\n%s", err, stderr)
	}
	var got cli.TestAllowPatchsetSecretsOutput
	if err := json.Unmarshal([]byte(outJSON), &got); err != nil {
		t.Fatalf("json parse error: %v\n%s", err, outJSON)
	}
	if got.ChangesetID != csA.GetId() || got.PatchsetID != ps2A.GetId() || got.AllowedBySubjectID != "user_dana" || len(got.RetriggeredRunIDs) != 1 {
		t.Fatalf("json output = %+v", got)
	}

	// Workspace-default gs cs allow-secrets without positional arg resolves state.CurrentChangesetID.
	wsDir := t.TempDir()
	gsDir := filepath.Join(wsDir, ".gs")
	if err := os.MkdirAll(gsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cli.WriteJSONFile(filepath.Join(gsDir, "slice.json"), cli.WorkspaceConfig{Account: "acme", Slice: "payment", SliceID: slice.GetId()}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cli.WriteJSONFile(filepath.Join(gsDir, "state.json"), cli.WorkspaceState{CurrentChangesetID: csB.GetId(), CurrentPatchsetID: ps1B.GetId()}, 0o644); err != nil {
		t.Fatal(err)
	}
	wsOut, stderr, err := runCLI(danaHome, wsDir, "cs", "allow-secrets", "--json")
	if err != nil {
		t.Fatalf("workspace-default gs cs allow-secrets failed: %v\nstderr:\n%s", err, stderr)
	}
	var wsGot cli.TestAllowPatchsetSecretsOutput
	if err := json.Unmarshal([]byte(wsOut), &wsGot); err != nil {
		t.Fatalf("ws json parse error: %v\n%s", err, wsOut)
	}
	if wsGot.ChangesetID != csB.GetId() || wsGot.AllowedBySubjectID != "user_dana" {
		t.Fatalf("ws output = %+v, want cs=%s", wsGot, csB.GetId())
	}

	// Verify gs schema documents gs cs allow-secrets [changeset].
	schemaOut, stderr, err := runCLI(danaHome, "", "schema")
	if err != nil {
		t.Fatalf("gs schema failed: %v\nstderr:\n%s", err, stderr)
	}
	var doc struct {
		Commands []struct {
			Use           string   `json:"use"`
			Flags         []string `json:"flags"`
			MachineOutput []string `json:"machine_output"`
		} `json:"commands"`
	}
	if err := json.Unmarshal([]byte(schemaOut), &doc); err != nil {
		t.Fatalf("schema json error: %v\n%s", err, schemaOut)
	}
	found := false
	for _, cmd := range doc.Commands {
		if cmd.Use == "gs cs allow-secrets [changeset]" {
			found = true
			if !slices.Contains(cmd.Flags, "--patchset") {
				t.Fatalf("gs cs allow-secrets flags = %v, missing --patchset", cmd.Flags)
			}
			for _, field := range []string{"changeset_id", "patchset_id", "allowed_by_subject_id", "allowed_at", "retriggered_run_ids"} {
				if !slices.Contains(cmd.MachineOutput, field) {
					t.Fatalf("gs cs allow-secrets machine_output = %v, missing %s", cmd.MachineOutput, field)
				}
			}
		}
	}
	if !found {
		t.Fatal("gs schema missing command gs cs allow-secrets [changeset]")
	}
}

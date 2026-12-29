package climem

import (
	"bytes"
	"context"
	"encoding/json"
	"gitslice.io/gitslice/cli"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/service"
	"gitslice.io/gitslice/server/storage"
)

func TestApprovePatchsetCICLI(t *testing.T) {
	ctx := context.Background()
	const (
		aliceToken    = "alice-ci-tok"
		outsiderToken = "outsider-ci-tok"
	)
	serverAddr, mem := startAgentSignupServerWithStores(t, false, map[string]string{
		aliceToken:    "user_alice",
		outsiderToken: "user_outsider",
	})

	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddPersonalAccount("user_outsider", "outsider")
	mem.AddAccountRole("user_alice", "acme", "owner")

	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "docs"}, []string{"/acme/docs"}, "public")

	seedData := []byte("hello\n")
	seedHash := objectid.RawContentHash(seedData)
	mem.PutObject(objectstore.BlobKey(seedHash), seedData)
	mem.PutCommitWithFiles("commit_cli_ci_seed", []storage.FileEntry{{
		Path:        "/acme/docs/README.md",
		BlobID:      objectid.BlobID(seedData),
		ContentHash: seedHash,
		Mode:        0o100644,
		Size:        int64(len(seedData)),
	}}, []string{"/acme/docs/README.md"})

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
	outsiderCtx := authctx.WithSubjectID(ctx, "user_outsider")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "docs"}

	cs, err := handlers.Changeset.CreateChangeset(outsiderCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "external docs fix",
	})
	if err != nil {
		t.Fatal(err)
	}
	upload, err := handlers.Blob.UploadBlob(outsiderCtx, &corev1.UploadBlobRequest{Data: []byte("updated\n"), Slice: sliceRef})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := handlers.Changeset.UpdateChangeset(outsiderCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/docs/README.md",
			BlobId:      upload.BlobId,
			ContentHash: upload.ContentHash,
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	setupHome := func(token, subjectID string) string {
		home := t.TempDir()
		r := cli.Runner{Home: home}
		if err := r.WriteUserConfig(cli.UserConfig{ServerAddr: serverAddr, Token: token, SubjectID: subjectID}); err != nil {
			t.Fatal(err)
		}
		return home
	}
	runCLI := func(home string, args ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		runner := cli.Runner{
			Home:     home,
			Stdout:   &stdout,
			Stderr:   &stderr,
			Insecure: true,
		}
		err := runner.Run(ctx, args)
		return stdout.String(), err
	}

	aliceHome := setupHome(aliceToken, "user_alice")
	outsiderHome := setupHome(outsiderToken, "user_outsider")

	// Outsider cannot approve CI.
	if _, err := runCLI(outsiderHome, "cs", "approve-ci", cs.GetId()); err == nil {
		t.Fatalf("expected outsider gs cs approve-ci to fail")
	}

	// Owner approves CI and gets structured JSON output.
	out, err := runCLI(aliceHome, "cs", "approve-ci", cs.GetId(), "--json")
	if err != nil {
		t.Fatalf("alice gs cs approve-ci: %v", err)
	}
	var got cli.TestApprovePatchsetCIOutput
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("decode JSON %q: %v", out, err)
	}
	if got.ChangesetID != cs.GetId() || got.PatchsetID != ps.GetId() || !got.Created || got.AllowedBySubjectID != "user_alice" {
		t.Fatalf("unexpected approve-ci output: %+v", got)
	}
}

package remoteshell

import (
	"bytes"
	"context"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type fakeMutationRepoClient struct {
	corev1.RepositoryServiceClient
	getRefCommit string
	getRefCalls  int
}

func (f *fakeMutationRepoClient) GetRef(_ context.Context, _ *corev1.GetRefRequest, _ ...grpc.CallOption) (*corev1.Ref, error) {
	f.getRefCalls++
	return &corev1.Ref{CommitId: f.getRefCommit}, nil
}

type fakeShellMutator struct {
	result MutationResult
}

func (f *fakeShellMutator) WriteFile(_ context.Context, _ string, _ []byte) (MutationResult, error) {
	return f.result, nil
}

func (f *fakeShellMutator) Apply(_ context.Context, _ string, _ []*corev1.FileEdit) (MutationResult, error) {
	return f.result, nil
}

func TestFinishMutationPropagatesNewRefCommitIDAndFallsBackToGetRef(t *testing.T) {
	repo := &fakeMutationRepoClient{getRefCommit: "sha256:fallback"}
	mutator := &fakeShellMutator{
		result: MutationResult{
			Changeset:      "cs_direct",
			ChangesetURL:   "https://example.test/cs/cs_direct",
			NewRefCommitID: "sha256:from_submit",
		},
	}
	var stdout, stderr bytes.Buffer
	sh := New(Config{
		Stdout:   &stdout,
		Stderr:   &stderr,
		Repo:     repo,
		Mutator:  mutator,
		Root:     "/acme/app",
		CommitID: "sha256:initial",
		Scope:    "acme/app",
		Scoped:   true,
	})

	if _, err := sh.Exec(context.Background(), "write hello.txt hi"); err != nil {
		t.Fatalf("Exec write failed: %v", err)
	}
	if sh.commitID != "sha256:from_submit" {
		t.Fatalf("commitID = %q, want sha256:from_submit", sh.commitID)
	}
	if repo.getRefCalls != 0 {
		t.Fatalf("GetRef called %d times when NewRefCommitID was populated, want 0", repo.getRefCalls)
	}
	if !strings.Contains(stdout.String(), "cs_direct") {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}

	// Empty NewRefCommitID falls back to GetRef.
	mutator.result = MutationResult{
		Changeset:      "cs_fallback",
		NewRefCommitID: "",
	}
	if _, err := sh.Exec(context.Background(), "write hello.txt hi2"); err != nil {
		t.Fatalf("Exec fallback write failed: %v", err)
	}
	if sh.commitID != "sha256:fallback" {
		t.Fatalf("commitID after fallback = %q, want sha256:fallback", sh.commitID)
	}
	if repo.getRefCalls != 1 {
		t.Fatalf("GetRef called %d times on fallback, want 1", repo.getRefCalls)
	}
}

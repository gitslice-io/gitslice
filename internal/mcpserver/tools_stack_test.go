package mcpserver

import (
	"context"
	"encoding/json"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type fakeStackMCPClients struct {
	parentCS       *corev1.Changeset
	createdReq     *corev1.CreateChangesetRequest
	updatedReq     *corev1.UpdateChangesetRequest
	stack          *corev1.ChangesetStack
	restackReq     *corev1.RestackRequest
	submitStackReq *corev1.SubmitStackRequest
}

func (f *fakeStackMCPClients) ResolveSlice(_ context.Context, req *corev1.ResolveSliceRequest) (*corev1.Slice, error) {
	return &corev1.Slice{
		Ref:        req.GetRef(),
		Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/acme/app"}},
	}, nil
}

func (f *fakeStackMCPClients) GetRef(_ context.Context, _ *corev1.GetRefRequest) (*corev1.Ref, error) {
	return &corev1.Ref{CommitId: "sha256:head1"}, nil
}
func (f *fakeStackMCPClients) ListDirectory(_ context.Context, _ *corev1.ListDirectoryRequest) (*corev1.ListDirectoryResponse, error) {
	return &corev1.ListDirectoryResponse{}, nil
}
func (f *fakeStackMCPClients) ReadTrees(_ context.Context, _ *corev1.ReadTreesRequest) (*corev1.ReadTreesResponse, error) {
	return &corev1.ReadTreesResponse{}, nil
}
func (f *fakeStackMCPClients) ListCommits(_ context.Context, _ *corev1.ListCommitsRequest) (*corev1.ListCommitsResponse, error) {
	return &corev1.ListCommitsResponse{}, nil
}
func (f *fakeStackMCPClients) BlameFile(_ context.Context, _ *corev1.BlameFileRequest) (*corev1.BlameFileResponse, error) {
	return &corev1.BlameFileResponse{}, nil
}

func (f *fakeStackMCPClients) CreateChangeset(_ context.Context, req *corev1.CreateChangesetRequest) (*corev1.Changeset, error) {
	f.createdReq = req
	return &corev1.Changeset{
		Id:                "cs_child1234567",
		Title:             req.Title,
		StackId:           req.StackId,
		ParentChangesetId: req.ParentChangesetId,
		Status:            "draft",
	}, nil
}
func (f *fakeStackMCPClients) UpdateChangeset(_ context.Context, req *corev1.UpdateChangesetRequest) (*corev1.Patchset, error) {
	f.updatedReq = req
	return &corev1.Patchset{Id: "ps_child_1", Number: 1, ChangedPaths: []string{"/acme/app/b.go"}}, nil
}
func (f *fakeStackMCPClients) AbandonChangeset(_ context.Context, _ *corev1.AbandonChangesetRequest) (*corev1.Empty, error) {
	return &corev1.Empty{}, nil
}
func (f *fakeStackMCPClients) GetChangeset(_ context.Context, _ *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	return f.parentCS, nil
}
func (f *fakeStackMCPClients) ListChangesets(_ context.Context, _ *corev1.ListChangesetsRequest) (*corev1.ListChangesetsResponse, error) {
	return &corev1.ListChangesetsResponse{}, nil
}
func (f *fakeStackMCPClients) ListPathIntents(_ context.Context, _ *corev1.ListPathIntentsRequest) (*corev1.ListPathIntentsResponse, error) {
	return &corev1.ListPathIntentsResponse{}, nil
}
func (f *fakeStackMCPClients) SubmitChangeset(_ context.Context, _ *corev1.SubmitChangesetRequest) (*corev1.SubmitChangesetResponse, error) {
	return &corev1.SubmitChangesetResponse{Status: "pending_publish"}, nil
}

func (f *fakeStackMCPClients) GetStack(_ context.Context, _ *corev1.GetStackRequest) (*corev1.ChangesetStack, error) {
	return f.stack, nil
}
func (f *fakeStackMCPClients) ListStacks(_ context.Context, _ *corev1.ListStacksRequest) (*corev1.ListStacksResponse, error) {
	return &corev1.ListStacksResponse{Stacks: []*corev1.ChangesetStack{f.stack}}, nil
}
func (f *fakeStackMCPClients) Restack(_ context.Context, req *corev1.RestackRequest) (*corev1.RestackResponse, error) {
	f.restackReq = req
	return &corev1.RestackResponse{
		StackId: req.StackId,
		Status:  "clean",
		Entries: []*corev1.Changeset{{Id: "cs_child1234567", Title: "child", CurrentPatchsetNumber: 2}},
	}, nil
}
func (f *fakeStackMCPClients) SubmitStack(_ context.Context, req *corev1.SubmitStackRequest) (*corev1.SubmitStackResponse, error) {
	f.submitStackReq = req
	return &corev1.SubmitStackResponse{
		StackId: req.StackId,
		Status:  "submitted",
		Results: []*corev1.SubmitStackEntryResult{
			{ChangesetId: "cs_parent123456", Status: "pending_publish"},
			{ChangesetId: "cs_child1234567", Status: "pending_publish"},
		},
	}, nil
}

func TestMCPStackedChangesetsTools(t *testing.T) {
	fake := &fakeStackMCPClients{
		parentCS: &corev1.Changeset{
			Id:                "cs_parent123456",
			StackId:           "stk_1",
			CurrentPatchsetId: "ps_parent_1",
			BaseCommitId:      "sha256:base0",
			Patchsets:         []*corev1.Patchset{{Id: "ps_parent_1", Number: 1, BaseCommitId: "sha256:base0"}},
		},
		stack: &corev1.ChangesetStack{
			Id:           "stk_1",
			Status:       "open",
			BaseCommitId: "sha256:base0",
			Entries: []*corev1.ChangesetStackEntry{
				{ChangesetId: "cs_parent123456", Depth: 0, State: "clean", Changeset: &corev1.Changeset{Id: "cs_parent123456", Title: "part 1", Status: "draft", CurrentPatchsetNumber: 1}},
				{ChangesetId: "cs_child1234567", ParentChangesetId: "cs_parent123456", Depth: 1, State: "clean", Changeset: &corev1.Changeset{Id: "cs_child1234567", Title: "part 2", Status: "draft", CurrentPatchsetNumber: 1}},
			},
		},
	}
	b := NewBackend(BackendDeps{
		Slices:       fake,
		Repo:         fake,
		Changesets:   fake,
		Stacks:       fake,
		DefaultSlice: "acme/app",
		ResolveSliceRef: func(_ context.Context, _ string) (*corev1.SliceRef, error) {
			return &corev1.SliceRef{Account: "acme", Slice: "app"}, nil
		},
		UploadEdits: func(_ context.Context, _ *corev1.SliceRef, _ []*corev1.FileEdit, _ map[string][]byte) error {
			return nil
		},
		WebResourceURL: func(p string) string { return "https://gitslice.io" + p },
	})

	// 1. create_changeset with parent_changeset stacks onto parent patchset.
	res, err := b.createChangeset(context.Background(), json.RawMessage(`{
		"title": "part 2",
		"parent_changeset": "parent123456",
		"edits": [{"op": "write", "path": "b.go", "content": "package app\n"}]
	}`))
	if err != nil {
		t.Fatalf("createChangeset stacked: %v", err)
	}
	if fake.createdReq.StackId != "stk_1" || fake.createdReq.ParentChangesetId != "cs_parent123456" {
		t.Fatalf("createdReq = %+v", fake.createdReq)
	}
	if fake.updatedReq.BaseKind != "patchset" || fake.updatedReq.BasePatchsetId != "ps_parent_1" || fake.updatedReq.ExpectedParentPatchsetId != "ps_parent_1" {
		t.Fatalf("updatedReq = %+v", fake.updatedReq)
	}
	resMap := res.(map[string]any)
	if resMap["stack_id"] != "stk_1" || resMap["parent_changeset_id"] != "cs_parent123456" {
		t.Fatalf("createChangeset output = %+v", resMap)
	}

	// 2. get_stack by changeset resolves stack and formats entries.
	gotStack, err := b.getStack(context.Background(), json.RawMessage(`{"changeset":"parent123456"}`))
	if err != nil {
		t.Fatalf("getStack: %v", err)
	}
	stMap := gotStack.(map[string]any)
	if stMap["stack_id"] != "stk_1" || len(stMap["entries"].([]map[string]any)) != 2 {
		t.Fatalf("getStack = %+v", stMap)
	}

	// 3. restack by changeset.
	gotRestack, err := b.restack(context.Background(), json.RawMessage(`{"changeset":"parent123456"}`))
	if err != nil {
		t.Fatalf("restack: %v", err)
	}
	if fake.restackReq.StackId != "stk_1" || fake.restackReq.StartChangesetId != "cs_parent123456" {
		t.Fatalf("restackReq = %+v", fake.restackReq)
	}
	if gotRestack.(map[string]any)["status"] != "clean" {
		t.Fatalf("restack output = %+v", gotRestack)
	}

	// 4. submit_stack by stack id.
	gotSubmit, err := b.submitStack(context.Background(), json.RawMessage(`{"stack":"stk_1"}`))
	if err != nil {
		t.Fatalf("submitStack: %v", err)
	}
	if fake.submitStackReq.StackId != "stk_1" || gotSubmit.(map[string]any)["status"] != "submitted" {
		t.Fatalf("submitStack = %+v", gotSubmit)
	}
}

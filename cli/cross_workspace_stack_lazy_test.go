package cli

import (
	"context"
	"reflect"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestCrossWorkspaceCreateBaseInLazyWorkspace(t *testing.T) {
	ctx := context.Background()
	addr, fake := startFakeFastPathServer(t)
	fx := setupLiveLazyFixture(t, addr, map[string]string{
		"/acme/app/main.go": "package main\nfunc main() {}\n",
	})

	// Seed a parent changeset in a stack on the fake server, while the lazy
	// workspace itself has NO ActiveStackID yet (fresh lazy workspace).
	parentCS := &corev1.Changeset{
		Id:                "cs_parent_lazy",
		Handle:            "parent-lazy",
		AuthoringSlice:    &corev1.SliceRef{Account: "acme", Slice: "app"},
		BaseCommitId:      "commit-1",
		Status:            "draft",
		StackId:           "stk_remote",
		CurrentPatchsetId: "ps_parent_1",
		Patchsets: []*corev1.Patchset{{
			Id:           "ps_parent_1",
			Number:       1,
			BaseCommitId: "commit-1",
			FileEdits: []*corev1.FileEdit{{
				Op:          "upsert",
				Path:        "/acme/app/parent_only.go",
				ContentHash: "sha256:parent_only",
				Mode:        0o100644,
			}},
		}},
	}
	fake.mu.Lock()
	fake.changesets[parentCS.Id] = parentCS
	fake.changesets[parentCS.Handle] = parentCS
	fake.stacks["stk_remote"] = &corev1.ChangesetStack{
		Id:             "stk_remote",
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "app"},
		BaseCommitId:   "commit-1",
		Status:         "open",
		RootEntryId:    parentCS.Id,
		Entries: []*corev1.ChangesetStackEntry{{
			StackId:     "stk_remote",
			ChangesetId: parentCS.Id,
			Changeset:   parentCS,
		}},
	}
	fake.mu.Unlock()

	// Only edit a child file in the lazy workspace (parent_only.go is NOT in local layer).
	if err := fx.layer.WriteFile("/acme/app/child_lazy.go", []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Run gs create --base parent-lazy (using handle!).
	if err := fx.r.runStackCreate(ctx, commandOptions{}, "lazy child", "", "parent-lazy", false, false, false, createSubmitOptions{}, emptyChangesetOptions{}, reviewOptions{}); err != nil {
		t.Fatalf("lazy cross-workspace create --base failed: %v", err)
	}
	if got := changedPathsFromEdits(fake.lastEdits); !reflect.DeepEqual(got, []string{"/acme/app/child_lazy.go"}) {
		t.Fatalf("lazy cross-workspace edits = %v, want [/acme/app/child_lazy.go]", got)
	}
	st, err := fx.r.readWorkspaceState()
	if err != nil {
		t.Fatal(err)
	}
	if st.ActiveStackID != "stk_remote" || st.CurrentChangesetID == "" {
		t.Fatalf("lazy workspace state after cross-workspace create = %+v", st)
	}
}

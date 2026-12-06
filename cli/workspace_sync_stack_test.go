package cli

import (
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestSelectSyncPreSnapshotPatchsetPrefersWorkspaceBaseOverServerRestack(t *testing.T) {
	ps1 := &corev1.Patchset{
		Id:             "ps_1",
		Number:         1,
		BaseCommitId:   "sha256:old_base",
		BaseKind:       "patchset",
		BasePatchsetId: "ps_parent_1",
	}
	ps2 := &corev1.Patchset{
		Id:             "ps_2",
		Number:         2,
		Kind:           "restack",
		BaseCommitId:   "sha256:new_base",
		BaseKind:       "patchset",
		BasePatchsetId: "ps_parent_2",
	}
	cs := &corev1.Changeset{
		Id:                "cs_child",
		CurrentPatchsetId: "ps_2",
		Patchsets:         []*corev1.Patchset{ps1, ps2},
	}

	// When workspace base is still old_base, pick ps_1 instead of server-restacked ps_2.
	got := selectSyncPreSnapshotPatchset(cs, "", "sha256:old_base")
	if got == nil || got.Id != "ps_1" {
		t.Fatalf("got %+v, want ps_1", got)
	}

	// Explicit wantPatchsetID (walking child's BasePatchsetId chain) takes precedence.
	gotExplicit := selectSyncPreSnapshotPatchset(cs, "ps_1", "sha256:other")
	if gotExplicit == nil || gotExplicit.Id != "ps_1" {
		t.Fatalf("got explicit %+v, want ps_1", gotExplicit)
	}

	// When workspace base matches new_base, pick current patchset ps_2.
	gotCurrent := selectSyncPreSnapshotPatchset(cs, "", "sha256:new_base")
	if gotCurrent == nil || gotCurrent.Id != "ps_2" {
		t.Fatalf("got current %+v, want ps_2", gotCurrent)
	}
}

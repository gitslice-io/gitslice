package clibase

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestChangesetSelectorsAndStackHelpers(t *testing.T) {
	fullID := "cs_a1b2c3d4e5f6a7b8c9d0"
	cs := &corev1.Changeset{
		Id:                fullID,
		CurrentPatchsetId: "ps_2",
		Patchsets: []*corev1.Patchset{
			{Id: "ps_1"},
			{Id: "ps_2", Conflicts: []*corev1.PatchsetConflict{{Path: "/acme/app/a.go"}}},
		},
	}

	if got := DisplayChangesetID(nil); got != "" {
		t.Fatalf("DisplayChangesetID(nil) = %q, want empty", got)
	}
	short := DisplayChangesetID(cs)
	if short == "" {
		t.Fatalf("DisplayChangesetID returned empty for %q", fullID)
	}

	if !SameChangesetSelector(fullID, short) {
		t.Fatalf("expected SameChangesetSelector(%q, %q) = true", fullID, short)
	}
	if !SameChangesetSelector("a1b2c3d4", fullID) {
		t.Fatalf("expected short prefix to match full ID")
	}
	if SameChangesetSelector("", fullID) || SameChangesetSelector("deadbeef", fullID) {
		t.Fatalf("unexpected match for empty or mismatched selector")
	}

	if ps := CurrentPatchset(cs); ps == nil || ps.Id != "ps_2" {
		t.Fatalf("CurrentPatchset = %v, want ps_2", ps)
	}
	fallbackCS := &corev1.Changeset{
		Id:                fullID,
		CurrentPatchsetId: "ps_missing",
		Patchsets:         []*corev1.Patchset{{Id: "ps_1"}, {Id: "ps_last"}},
	}
	if ps := CurrentPatchset(fallbackCS); ps == nil || ps.Id != "ps_last" {
		t.Fatalf("CurrentPatchset fallback = %v, want ps_last", ps)
	}

	stack := &corev1.ChangesetStack{
		Entries: []*corev1.ChangesetStackEntry{
			{ChangesetId: fullID, Changeset: cs},
			{ChangesetId: "cs_99887766554433221100"},
		},
	}
	if entry := StackEntryByChangesetSelector(stack, short); entry == nil || entry.ChangesetId != fullID {
		t.Fatalf("StackEntryByChangesetSelector = %v, want %q", entry, fullID)
	}
	if entry := StackEntryByChangesetSelector(stack, "no-such-id"); entry != nil {
		t.Fatalf("expected nil entry, got %v", entry)
	}

	excluded := ExcludeChangesetIDsFromStack(fullID, stack)
	wantExcluded := []string{fullID, "cs_99887766554433221100"}
	if !reflect.DeepEqual(excluded, wantExcluded) {
		t.Fatalf("ExcludeChangesetIDsFromStack = %v, want %v", excluded, wantExcluded)
	}

	conflictCS, conflictPS := FirstRestackConflict([]*corev1.Changeset{fallbackCS, cs})
	if conflictCS != cs || conflictPS == nil || conflictPS.Id != "ps_2" {
		t.Fatalf("FirstRestackConflict = (%v, %v), want (%v, ps_2)", conflictCS, conflictPS, cs)
	}
	var buf bytes.Buffer
	PrintRestackConflictGuidance(&buf, conflictCS, conflictPS)
	if !strings.Contains(buf.String(), "/acme/app/a.go") || !strings.Contains(buf.String(), "gs restack --continue") {
		t.Fatalf("unexpected conflict guidance output:\n%s", buf.String())
	}
}

func TestChangedPathsFromEdits(t *testing.T) {
	edits := []*corev1.FileEdit{
		nil,
		{Op: "update", Path: "/acme/b.go"},
		{Op: "rename", OldPath: "/acme/old.go", Path: "/acme/new.go"},
		{Op: "delete", Path: "/acme/b.go"},
		{Op: "create", Path: "/acme/a.go"},
	}
	got := ChangedPathsFromEdits(edits)
	want := []string{"/acme/a.go", "/acme/b.go", "/acme/new.go", "/acme/old.go"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ChangedPathsFromEdits = %v, want %v", got, want)
	}
}

func TestTranslateWorkspaceErrorAndPreStackGuard(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantCode string
	}{
		{name: "reserved", err: &workspace.ReservedPathError{Path: ".gs/state.json"}, wantCode: "reserved_path"},
		{name: "damaged", err: &workspace.DamagedError{GsDir: "/tmp/.gs"}, wantCode: "workspace_damaged"},
		{name: "not_in_ws", err: workspace.ErrNotInWorkspace, wantCode: "not_in_workspace"},
		{name: "outside", err: &workspace.OutsideSliceError{Path: "/other/a.go"}, wantCode: "outside_slice"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := TranslateWorkspaceError(tc.err)
			if !IsUserErrorCode(got, tc.wantCode) {
				t.Fatalf("TranslateWorkspaceError(%v) = %v, want code %q", tc.err, got, tc.wantCode)
			}
		})
	}
	sentinel := errors.New("other error")
	if got := TranslateWorkspaceError(sentinel); got != sentinel {
		t.Fatalf("unexpected wrapping of non-workspace error: %v", got)
	}

	if err := RejectPreStackWorkspaceState(workspace.State{CurrentChangesetID: "cs_123"}); !IsUserErrorCode(err, "unsupported_workspace_state") {
		t.Fatalf("expected unsupported_workspace_state, got %v", err)
	}
	if err := RejectPreStackWorkspaceState(workspace.State{ActiveStackID: "stk_1", CurrentChangesetID: "cs_123"}); err != nil {
		t.Fatalf("unexpected error for valid stack state: %v", err)
	}
}

package cli

import (
	"bytes"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// gs status hides internal stk_* headers for single-changeset stacks, shows
// dependencies: stk_* once for multi-changeset stacks, and formats revisions
// as v1/v2 so "status:" is only ever the workspace's own changes.
func TestPrintWorkspaceStackOnce(t *testing.T) {
	single := &corev1.ChangesetStack{
		Id:            "stk_1",
		Status:        "closed",
		ActiveEntryId: "cs_old",
		Entries:       []*corev1.ChangesetStackEntry{{ChangesetId: "cs_1", State: "landed"}},
	}
	var b bytes.Buffer
	printWorkspaceStack(&b, single, "cs_1")
	got := b.String()
	want := "active: 1\nchangesets:\n  1 landed\n"
	if got != want {
		t.Fatalf("single-entry printWorkspaceStack =\n%s\nwant\n%s", got, want)
	}
	if strings.Contains(got, "stk_1") || strings.Contains(got, "status:") {
		t.Fatalf("single-entry stack should hide stk_* and status:\n%s", got)
	}

	multi := &corev1.ChangesetStack{
		Id:            "stk_1",
		Status:        "open",
		ActiveEntryId: "cs_2",
		Entries: []*corev1.ChangesetStackEntry{
			{ChangesetId: "cs_1", State: "open", Changeset: &corev1.Changeset{Id: "cs_1", Status: "draft", CurrentPatchsetNumber: 1}},
			{ChangesetId: "cs_2", State: "open", Depth: 1, Changeset: &corev1.Changeset{Id: "cs_2", Status: "draft", CurrentPatchsetNumber: 2}},
		},
	}
	b.Reset()
	printWorkspaceStack(&b, multi, "cs_2")
	gotMulti := b.String()
	wantMulti := "dependencies: stk_1 (open)\nactive: 2\nchangesets:\n  1 v1 draft\n    2 v2 draft\n"
	if gotMulti != wantMulti {
		t.Fatalf("multi-entry printWorkspaceStack =\n%s\nwant\n%s", gotMulti, wantMulti)
	}
	if strings.Contains(gotMulti, "status:") {
		t.Fatalf("tree state printed as status:\n%s", gotMulti)
	}
}

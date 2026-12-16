package stack

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

func TestNewCommandsStructureAndAnnotations(t *testing.T) {
	opts := &clibase.Options{}
	cmds := NewCommands(nil, opts, Deps{})
	wantOrder := []string{
		"stack",
		"deps",
		"update-dependents",
		"switch",
		"up",
		"down",
		"top",
		"bottom",
		"move",
		"reorder",
		"insert",
		"detach",
	}
	if len(cmds) != len(wantOrder) {
		t.Fatalf("NewCommands returned %d commands, want %d", len(cmds), len(wantOrder))
	}
	byName := make(map[string]*cobra.Command, len(cmds))
	for i, cmd := range cmds {
		if cmd.Name() != wantOrder[i] {
			t.Fatalf("command[%d] = %q, want %q", i, cmd.Name(), wantOrder[i])
		}
		byName[cmd.Name()] = cmd
	}

	// Verify restack alias on update-dependents.
	restackCmd := byName["update-dependents"]
	if len(restackCmd.Aliases) != 1 || restackCmd.Aliases[0] != "restack" {
		t.Fatalf("update-dependents aliases = %v, want [restack]", restackCmd.Aliases)
	}
	for _, flag := range []string{"children", "all", "continue"} {
		if restackCmd.Flags().Lookup(flag) == nil {
			t.Fatalf("update-dependents missing --%s flag", flag)
		}
	}

	// Verify schema annotations on stack and reorder.
	if _, ok := clibase.SchemaOutputTypeForCommand(byName["stack"]); !ok {
		t.Fatal("stack command missing schema output annotation")
	}
	if _, ok := clibase.SchemaOutputTypeForCommand(byName["reorder"]); !ok {
		t.Fatal("reorder command missing schema output annotation")
	}

	// Verify move flags.
	for _, flag := range []string{"onto", "before", "up", "down", "order"} {
		if byName["move"].Flags().Lookup(flag) == nil {
			t.Fatalf("move missing --%s flag", flag)
		}
	}

	// Verify --continue cannot be combined with --all.
	root := &cobra.Command{Use: "gs", SilenceErrors: true, SilenceUsage: true}
	root.AddCommand(NewCommands(nil, &clibase.Options{}, Deps{})...)
	root.SetArgs([]string{"restack", "--continue", "--all"})
	if err := root.Execute(); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("restack --continue --all err = %v, want invalid_args", err)
	}

	// Verify --message and --title conflict on insert.
	root2 := &cobra.Command{Use: "gs", SilenceErrors: true, SilenceUsage: true}
	root2.AddCommand(NewCommands(nil, &clibase.Options{}, Deps{})...)
	root2.SetArgs([]string{"insert", "--base", "cs_1", "--message", "a", "--title", "b"})
	if err := root2.Execute(); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("insert conflicting message/title err = %v, want invalid_args", err)
	}
}

func TestStackChildrenAndOpenStackChildrenOrdering(t *testing.T) {
	st := &corev1.ChangesetStack{
		Id: "stk_1",
		Entries: []*corev1.ChangesetStackEntry{
			{ChangesetId: "cs_c", ParentChangesetId: "cs_root", SiblingOrder: 2, Changeset: &corev1.Changeset{Id: "cs_c", Status: "draft"}},
			{ChangesetId: "cs_b", ParentChangesetId: "cs_root", SiblingOrder: 1, Changeset: &corev1.Changeset{Id: "cs_b", Status: "draft"}},
			{ChangesetId: "cs_a", ParentChangesetId: "cs_root", SiblingOrder: 1, Changeset: &corev1.Changeset{Id: "cs_a", Status: "submitted"}},
			{ChangesetId: "cs_d", ParentChangesetId: "cs_root", SiblingOrder: 3, Changeset: &corev1.Changeset{Id: "cs_d", Status: "abandoned"}},
			{ChangesetId: "cs_other", ParentChangesetId: "cs_b", SiblingOrder: 1, Changeset: &corev1.Changeset{Id: "cs_other", Status: "draft"}},
		},
	}

	all := StackChildren(st, "cs_root")
	wantAll := []string{"cs_a", "cs_b", "cs_c", "cs_d"}
	if len(all) != len(wantAll) {
		t.Fatalf("StackChildren len = %d, want %d", len(all), len(wantAll))
	}
	for i, want := range wantAll {
		if all[i].ChangesetId != want {
			t.Fatalf("StackChildren[%d] = %q, want %q", i, all[i].ChangesetId, want)
		}
	}

	open := OpenStackChildren(st, "cs_root")
	wantOpen := []string{"cs_b", "cs_c"}
	if len(open) != len(wantOpen) {
		t.Fatalf("OpenStackChildren len = %d, want %d", len(open), len(wantOpen))
	}
	for i, want := range wantOpen {
		if open[i].ChangesetId != want {
			t.Fatalf("OpenStackChildren[%d] = %q, want %q", i, open[i].ChangesetId, want)
		}
	}
}

func TestStackEntryByChangesetSelector(t *testing.T) {
	fullID := "cs_0123456789abcdef0123456789abcdef"
	st := &corev1.ChangesetStack{
		Id: "stk_1",
		Entries: []*corev1.ChangesetStackEntry{
			{
				ChangesetId: fullID,
				Changeset:   &corev1.Changeset{Id: fullID, Status: "draft"},
			},
		},
	}

	for _, sel := range []string{fullID, "cs_01234567", "01234567", "  cs_0123456789ab  "} {
		got := StackEntryByChangesetSelector(st, sel)
		if got == nil || got.ChangesetId != fullID {
			t.Fatalf("StackEntryByChangesetSelector(%q) = %v, want %q", sel, got, fullID)
		}
	}
	if got := StackEntryByChangesetSelector(st, "cs_ffffffff"); got != nil {
		t.Fatalf("expected nil for unknown selector, got %v", got)
	}
	if got := StackEntryByChangesetSelector(nil, fullID); got != nil {
		t.Fatalf("expected nil for nil stack, got %v", got)
	}
	if got := StackEntryByChangesetSelector(st, "   "); got != nil {
		t.Fatalf("expected nil for blank selector, got %v", got)
	}
}

func TestStackMoveOptionsValidate(t *testing.T) {
	cases := []struct {
		name             string
		opts             StackMoveOptions
		hasExplicitEntry bool
		wantErrCode      string
	}{
		{
			name:             "no mode and no entry",
			opts:             StackMoveOptions{},
			hasExplicitEntry: false,
			wantErrCode:      "invalid_args",
		},
		{
			name:             "explicit entry with default onto root",
			opts:             StackMoveOptions{},
			hasExplicitEntry: true,
		},
		{
			name:             "single up mode without entry",
			opts:             StackMoveOptions{Up: true},
			hasExplicitEntry: false,
		},
		{
			name:             "multiple modes rejected",
			opts:             StackMoveOptions{Up: true, Down: true},
			hasExplicitEntry: false,
			wantErrCode:      "invalid_args",
		},
		{
			name:             "onto and before rejected",
			opts:             StackMoveOptions{Onto: "root", OntoSet: true, Before: "cs_2"},
			hasExplicitEntry: true,
			wantErrCode:      "invalid_args",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.opts.Validate(tc.hasExplicitEntry)
			if tc.wantErrCode == "" {
				if err != nil {
					t.Fatalf("Validate() unexpected error: %v", err)
				}
				return
			}
			if !clibase.IsUserErrorCode(err, tc.wantErrCode) {
				t.Fatalf("Validate() err = %v, want code %q", err, tc.wantErrCode)
			}
		})
	}
}

func TestStackPrintAndOutputFromProto(t *testing.T) {
	st := &corev1.ChangesetStack{
		Id:            "stk_1",
		Status:        "open",
		ActiveEntryId: "cs_aaaaaaaaaa",
		RootEntryId:   "cs_aaaaaaaaaa",
		Entries: []*corev1.ChangesetStackEntry{
			{
				ChangesetId:  "cs_aaaaaaaaaa",
				DisplayOrder: 1,
				SiblingOrder: 1,
				Depth:        0,
				State:        "clean",
				Changeset: &corev1.Changeset{
					Id:                    "cs_aaaaaaaaaa",
					CurrentPatchsetId:     "ps_1",
					CurrentPatchsetNumber: 1,
					Status:                "draft",
				},
			},
			{
				ChangesetId:       "cs_bbbbbbbbbb",
				ParentChangesetId: "cs_aaaaaaaaaa",
				ParentPatchsetId:  "ps_1",
				DisplayOrder:      2,
				SiblingOrder:      1,
				Depth:             1,
				State:             "needs_restack",
			},
		},
	}

	out := StackOutputFromProto(st)
	if out.StackID != "stk_1" || len(out.Entries) != 2 {
		t.Fatalf("unexpected StackOutput: %+v", out)
	}
	if out.Entries[1].State != "needs_base_update" {
		t.Fatalf("entry[1].State = %q, want needs_base_update", out.Entries[1].State)
	}

	var buf bytes.Buffer
	PrintStackWithActive(&buf, st, "cs_aaaaaaaaaa")
	got := buf.String()
	for _, want := range []string{
		"dependencies: stk_1\n",
		"status: open\n",
		"active: aaaaaaaaaa\n",
		"changesets:\n",
		"  aaaaaaaaaa v1 draft\n",
		"    bbbbbbbbbb needs_base_update\n",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("PrintStackWithActive missing %q in:\n%s", want, got)
		}
	}

	buf.Reset()
	PrintWorkspaceStack(&buf, st, "cs_aaaaaaaaaa")
	wsGot := buf.String()
	if !strings.HasPrefix(wsGot, "dependencies: stk_1 (open)\n") {
		t.Fatalf("PrintWorkspaceStack header mismatch:\n%s", wsGot)
	}

	// Single-changeset stack hides internal dependencies: stk_* header.
	singleSt := &corev1.ChangesetStack{
		Id:            "stk_single",
		Status:        "open",
		ActiveEntryId: "cs_aaaaaaaaaa",
		Entries:       st.Entries[:1],
	}
	buf.Reset()
	PrintStackWithActive(&buf, singleSt, "cs_aaaaaaaaaa")
	if strings.Contains(buf.String(), "stk_single") || strings.Contains(buf.String(), "dependencies:") {
		t.Fatalf("single-CS PrintStackWithActive should hide stk_*: %s", buf.String())
	}
	if !strings.Contains(buf.String(), "  aaaaaaaaaa v1 draft\n") {
		t.Fatalf("single-CS PrintStackWithActive missing v1 entry: %s", buf.String())
	}
	buf.Reset()
	PrintWorkspaceStack(&buf, singleSt, "cs_aaaaaaaaaa")
	if strings.Contains(buf.String(), "stk_single") || strings.Contains(buf.String(), "dependencies:") {
		t.Fatalf("single-CS PrintWorkspaceStack should hide stk_*: %s", buf.String())
	}
}

func TestOverviewFormattingAndSummaries(t *testing.T) {
	if got := SummarizeChecksOneLine(nil); got != "" {
		t.Fatalf("SummarizeChecksOneLine(nil) = %q, want empty", got)
	}
	if got := SummarizeChecksOneLine([]CheckOutput{
		{Name: "unit", Status: "passed"},
		{Name: "lint", Status: "success"},
	}); got != "2/2 passed" {
		t.Fatalf("all passed = %q", got)
	}
	if got := SummarizeChecksOneLine([]CheckOutput{
		{Name: "unit", Status: "passed"},
		{Name: "lint", Status: "failed"},
		{Name: "e2e", Status: "running"},
	}); got != "1/3 passed (1 failed)" {
		t.Fatalf("with failure = %q", got)
	}
	if got := SummarizeChecksOneLine([]CheckOutput{
		{Name: "unit", Status: "passed"},
		{Name: "e2e", Status: "queued"},
	}); got != "1/2 passed (1 pending)" {
		t.Fatalf("with pending = %q", got)
	}

	if got := SummarizeApprovalsOneLine(&corev1.Changeset{SubmitBlockedReason: "NeedsRestack"}); got != "blocked: needs base update" {
		t.Fatalf("blocked NeedsRestack = %q", got)
	}
	if got := SummarizeApprovalsOneLine(&corev1.Changeset{SubmitBlockedReason: "BlockedOnStackParent"}); got != "blocked: base changeset has not landed" {
		t.Fatalf("blocked BlockedOnStackParent = %q", got)
	}
	if got := SummarizeApprovalsOneLine(&corev1.Changeset{
		CurrentPatchsetId: "ps_1",
		Patchsets: []*corev1.Patchset{
			{Id: "ps_1", SubmitRequirements: &corev1.SubmitRequirements{RequiredHumanApprovals: 2}},
		},
	}); got != "requires 2 human" {
		t.Fatalf("human approvals = %q", got)
	}

	var buf bytes.Buffer
	PrintOverviewText(&buf, StackOverviewOutput{
		DependencyID:      "stk_1",
		Status:            "open",
		ActiveChangesetID: "cs_2",
		Entries: []StackOverviewEntry{
			{
				ChangesetID:     "cs_1",
				ChangesetHandle: "cs_1",
				Depth:           0,
				PatchsetNumber:  1,
				Status:          "draft",
				State:           "clean",
				Title:           "Base change",
				ChecksSummary:   "2/2 passed",
				WebURL:          "https://gitslice.io/cs/cs_1",
			},
			{
				ChangesetID:     "cs_2",
				ChangesetHandle: "cs_2",
				Active:          true,
				Depth:           1,
				PatchsetNumber:  2,
				Status:          "draft",
				State:           "needs_base_update",
				Title:           "Dependent change",
				ApprovalSummary: "requires 1",
			},
		},
	})
	got := buf.String()
	for _, want := range []string{
		"stack: stk_1 (open)\n",
		"  cs_1  v1  draft  \"Base change\"\n",
		"    checks: 2/2 passed  |  https://gitslice.io/cs/cs_1\n",
		"  * cs_2  v2  draft (needs_base_update)  \"Dependent change\"\n",
		"      approvals: requires 1\n",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("PrintOverviewText missing %q in:\n%s", want, got)
		}
	}

	// Single-changeset overview hides stack: stk_* header.
	buf.Reset()
	PrintOverviewText(&buf, StackOverviewOutput{
		DependencyID:      "stk_only1",
		Status:            "open",
		ActiveChangesetID: "cs_1",
		Entries: []StackOverviewEntry{
			{
				ChangesetID:     "cs_1",
				ChangesetHandle: "cs_1",
				Active:          true,
				Depth:           0,
				PatchsetNumber:  1,
				Status:          "draft",
				State:           "clean",
				Title:           "Solo change",
			},
		},
	})
	soloGot := buf.String()
	if strings.Contains(soloGot, "stk_only1") || strings.Contains(soloGot, "stack:") {
		t.Fatalf("single-CS PrintOverviewText should hide stack header:\n%s", soloGot)
	}
	if !strings.Contains(soloGot, "* cs_1  v1  draft  \"Solo change\"\n") {
		t.Fatalf("single-CS PrintOverviewText missing v1 entry:\n%s", soloGot)
	}
}

func TestFirstRestackConflictAndPreStackState(t *testing.T) {
	cs, ps := FirstRestackConflict([]*corev1.Changeset{
		{
			Id:                "cs_clean",
			CurrentPatchsetId: "ps_1",
			Patchsets:         []*corev1.Patchset{{Id: "ps_1"}},
		},
		{
			Id:                "cs_conflict",
			CurrentPatchsetId: "ps_2",
			Patchsets: []*corev1.Patchset{
				{
					Id: "ps_2",
					Conflicts: []*corev1.PatchsetConflict{
						{Path: "/acme/a.go"},
					},
				},
			},
		},
	})
	if cs == nil || cs.Id != "cs_conflict" || ps == nil || ps.Id != "ps_2" {
		t.Fatalf("FirstRestackConflict = (%v, %v), want (cs_conflict, ps_2)", cs, ps)
	}

	var buf bytes.Buffer
	PrintRestackConflictGuidance(&buf, cs, ps)
	if !strings.Contains(buf.String(), "/acme/a.go") || !strings.Contains(buf.String(), "gs restack --continue") {
		t.Fatalf("unexpected conflict guidance:\n%s", buf.String())
	}

	err := RejectPreStackWorkspaceState(workspace.State{
		CurrentChangesetID: "cs_123",
		CurrentPatchsetID:  "ps_123",
		BaseCommitID:       "cmt_123",
	})
	if !clibase.IsUserErrorCode(err, "unsupported_workspace_state") {
		t.Fatalf("RejectPreStackWorkspaceState err = %v, want unsupported_workspace_state", err)
	}
}

type fakeStackTopoClient struct {
	corev1.ChangesetStackServiceClient
	stack *corev1.ChangesetStack
	calls []*corev1.ReparentStackEntryRequest
}

func (f *fakeStackTopoClient) ReparentStackEntry(_ context.Context, req *corev1.ReparentStackEntryRequest, _ ...grpc.CallOption) (*corev1.ChangesetStack, error) {
	f.calls = append(f.calls, req)
	for _, entry := range f.stack.Entries {
		if entry.ChangesetId == req.ChangesetId {
			entry.ParentChangesetId = req.NewParentChangesetId
			entry.ParentPatchsetId = req.NewParentPatchsetId
			entry.SiblingOrder = req.SiblingOrder
		}
	}
	// Recompute depths from roots so MoveStackEntryBefore can pick the shallowest touched entry.
	byID := map[string]*corev1.ChangesetStackEntry{}
	for _, e := range f.stack.Entries {
		byID[e.ChangesetId] = e
	}
	for _, e := range f.stack.Entries {
		depth := int64(0)
		cur := e
		for cur != nil && cur.ParentChangesetId != "" && depth < 10 {
			depth++
			cur = byID[cur.ParentChangesetId]
		}
		e.Depth = depth
	}
	return f.stack, nil
}

func TestSwapAdjacentStackEntriesAndMoveBefore(t *testing.T) {
	makeLinearStack := func() *corev1.ChangesetStack {
		return &corev1.ChangesetStack{
			Id: "stk_1",
			Entries: []*corev1.ChangesetStackEntry{
				{
					ChangesetId:  "cs_1",
					SiblingOrder: 1,
					Depth:        0,
					Changeset:    &corev1.Changeset{Id: "cs_1", CurrentPatchsetId: "ps_1", Status: "draft"},
				},
				{
					ChangesetId:       "cs_2",
					ParentChangesetId: "cs_1",
					ParentPatchsetId:  "ps_1",
					SiblingOrder:      1,
					Depth:             1,
					Changeset:         &corev1.Changeset{Id: "cs_2", CurrentPatchsetId: "ps_2", Status: "draft"},
				},
				{
					ChangesetId:       "cs_3",
					ParentChangesetId: "cs_2",
					ParentPatchsetId:  "ps_2",
					SiblingOrder:      1,
					Depth:             2,
					Changeset:         &corev1.Changeset{Id: "cs_3", CurrentPatchsetId: "ps_3", Status: "draft"},
				},
			},
		}
	}

	t.Run("SwapAdjacentStackEntries swaps cs_1 and cs_2 and reattaches cs_3", func(t *testing.T) {
		st := makeLinearStack()
		client := &fakeStackTopoClient{stack: st}
		startID, err := SwapAdjacentStackEntries(context.Background(), client, nil, st, st.Entries[0], st.Entries[1])
		if err != nil {
			t.Fatalf("SwapAdjacentStackEntries failed: %v", err)
		}
		if startID != "cs_2" {
			t.Fatalf("startID = %q, want cs_2", startID)
		}
		if len(client.calls) != 3 {
			t.Fatalf("ReparentStackEntry calls = %d, want 3", len(client.calls))
		}
		if st.Entries[1].ParentChangesetId != "" || st.Entries[0].ParentChangesetId != "cs_2" || st.Entries[2].ParentChangesetId != "cs_1" {
			t.Fatalf("unexpected final parents: cs_1->%q, cs_2->%q, cs_3->%q",
				st.Entries[0].ParentChangesetId, st.Entries[1].ParentChangesetId, st.Entries[2].ParentChangesetId)
		}
	})

	t.Run("MoveStackEntryBefore splices cs_3 before cs_1", func(t *testing.T) {
		st := makeLinearStack()
		client := &fakeStackTopoClient{stack: st}
		startID, err := MoveStackEntryBefore(context.Background(), client, nil, st, st.Entries[2], st.Entries[0])
		if err != nil {
			t.Fatalf("MoveStackEntryBefore failed: %v", err)
		}
		if startID != "cs_3" {
			t.Fatalf("startID = %q, want cs_3", startID)
		}
		if st.Entries[2].ParentChangesetId != "" || st.Entries[0].ParentChangesetId != "cs_3" || st.Entries[1].ParentChangesetId != "cs_1" {
			t.Fatalf("unexpected final parents: cs_1->%q, cs_2->%q, cs_3->%q",
				st.Entries[0].ParentChangesetId, st.Entries[1].ParentChangesetId, st.Entries[2].ParentChangesetId)
		}
	})

	t.Run("MoveStackEntryBefore rejects self-move", func(t *testing.T) {
		st := makeLinearStack()
		client := &fakeStackTopoClient{stack: st}
		_, err := MoveStackEntryBefore(context.Background(), client, nil, st, st.Entries[0], st.Entries[0])
		if !clibase.IsUserErrorCode(err, "invalid_args") {
			t.Fatalf("self-move err = %v, want invalid_args", err)
		}
	})
}

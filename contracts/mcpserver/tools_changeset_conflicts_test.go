package mcpserver

import (
	"context"
	"encoding/json"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type fakeConflictCheckClient struct{}

func (fakeConflictCheckClient) ListChecks(_ context.Context, _ *corev1.ListChecksRequest) (*corev1.ListChecksResponse, error) {
	return &corev1.ListChecksResponse{}, nil
}
func (fakeConflictCheckClient) GetCheckEvidenceLog(_ context.Context, _ *corev1.GetCheckEvidenceLogRequest) (*corev1.GetCheckEvidenceLogResponse, error) {
	return &corev1.GetCheckEvidenceLogResponse{}, nil
}

func TestGetChangesetSurfacesStructuredConflictHunks(t *testing.T) {
	fake := &fakeStackMCPClients{
		parentCS: &corev1.Changeset{
			Id:                "cs_conflict1234",
			Title:             "conflicted change",
			Status:            "open",
			CurrentPatchsetId: "ps_2",
			Patchsets: []*corev1.Patchset{
				{
					Id:           "ps_2",
					Number:       2,
					Kind:         "conflict",
					ChangedPaths: []string{"/acme/app/calc.go"},
					Conflicts: []*corev1.PatchsetConflict{
						{
							Path:          "/acme/app/calc.go",
							ConflictClass: "restack_content",
							Hunks: []*corev1.ConflictHunk{
								{
									StartLine: 6,
									EndLine:   10,
									Base:      "\treturn a * b\n",
									Ours:      "\treturn a * b * 2\n",
									Theirs:    "\treturn a * b * 3\n",
									Symbol:    "(*Calc).Multiply",
								},
							},
						},
					},
				},
			},
		},
	}

	b := NewBackend(BackendDeps{
		Slices:     fake,
		Repo:       fake,
		Changesets: fake,
		Stacks:     fake,
		Checks:     fakeConflictCheckClient{},
	})

	res, err := b.getChangeset(context.Background(), json.RawMessage(`{"changeset":"cs_conflict1234"}`))
	if err != nil {
		t.Fatalf("getChangeset: %v", err)
	}
	out, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("unexpected result type %T", res)
	}
	paths, ok := out["conflicts"].([]string)
	if !ok || len(paths) != 1 || paths[0] != "/acme/app/calc.go" {
		t.Fatalf("conflicts = %#v, want [/acme/app/calc.go]", out["conflicts"])
	}
	details, ok := out["conflict_details"].([]map[string]any)
	if !ok || len(details) != 1 {
		t.Fatalf("conflict_details = %#v, want 1 entry", out["conflict_details"])
	}
	if details[0]["path"] != "/acme/app/calc.go" || details[0]["conflict_class"] != "restack_content" {
		t.Fatalf("unexpected detail metadata: %#v", details[0])
	}
	hunks, ok := details[0]["hunks"].([]map[string]any)
	if !ok || len(hunks) != 1 {
		t.Fatalf("detail hunks = %#v, want 1 hunk", details[0]["hunks"])
	}
	if hunks[0]["symbol"] != "(*Calc).Multiply" || hunks[0]["start_line"] != int32(6) || hunks[0]["end_line"] != int32(10) {
		t.Fatalf("unexpected hunk payload: %#v", hunks[0])
	}
}

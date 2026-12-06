package cli

import (
	"reflect"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestFilterExcludedWorkspaceEdits(t *testing.T) {
	ws := WorkspaceConfig{
		Account:       "gitslice",
		Slice:         "gitslice",
		IncludedPaths: []string{"/gitslice/gitslice"},
	}
	found := workspaceEdits{
		edits: []*corev1.FileEdit{
			{Path: "/gitslice/gitslice/.gitslice/automations.yaml", Op: "upsert"},
			{Path: "/gitslice/gitslice/design/42_free_tier_ci.md", Op: "upsert"},
			{Path: "/gitslice/gitslice/scratch/tmp/a.txt", Op: "upsert"},
			{Path: "/gitslice/gitslice/service/foo.go", Op: "upsert"},
		},
	}
	patterns, err := validateExcludePatterns([]string{"design/42_free_tier_ci.md", "scratch/**"})
	if err != nil {
		t.Fatalf("validateExcludePatterns: %v", err)
	}
	filtered := filterExcludedWorkspaceEdits(ws, found, patterns)
	var got []string
	for _, e := range filtered.edits {
		got = append(got, e.Path)
	}
	want := []string{
		"/gitslice/gitslice/.gitslice/automations.yaml",
		"/gitslice/gitslice/service/foo.go",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("filtered = %v, want %v", got, want)
	}
}

func TestSplitDiffArgs(t *testing.T) {
	cases := []struct {
		name      string
		args      []string
		dashIdx   int
		wantRefs  []string
		wantPaths []string
		wantErr   bool
	}{
		{
			name:      "workspace single path",
			args:      []string{".gitslice/automations.yaml"},
			dashIdx:   -1,
			wantPaths: []string{".gitslice/automations.yaml"},
		},
		{
			name:      "workspace multiple paths",
			args:      []string{"service/a.go", "internal/cli/diff.go"},
			dashIdx:   -1,
			wantPaths: []string{"service/a.go", "internal/cli/diff.go"},
		},
		{
			name:     "commit range",
			args:     []string{"501f862e7efe", "49610972a51c"},
			dashIdx:  -1,
			wantRefs: []string{"501f862e7efe", "49610972a51c"},
		},
		{
			name:      "changeset plus path",
			args:      []string{"cba32f0206", ".gitslice/automations.yaml"},
			dashIdx:   -1,
			wantRefs:  []string{"cba32f0206"},
			wantPaths: []string{".gitslice/automations.yaml"},
		},
		{
			name:      "explicit dash separator",
			args:      []string{"501f862e7efe", "abcdef01"},
			dashIdx:   1,
			wantRefs:  []string{"501f862e7efe"},
			wantPaths: []string{"abcdef01"},
		},
		{
			name:    "too many refs before dash",
			args:    []string{"a", "b", "c", "file.go"},
			dashIdx: 3,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			refs, paths, err := splitDiffArgs(tc.args, tc.dashIdx)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(refs, tc.wantRefs) || !reflect.DeepEqual(paths, tc.wantPaths) {
				t.Fatalf("got refs=%v paths=%v, want refs=%v paths=%v", refs, paths, tc.wantRefs, tc.wantPaths)
			}
		})
	}
}

func TestFilterUnifiedDiffByPaths(t *testing.T) {
	raw := strings.Join([]string{
		"diff --git a/gitslice/gitslice/a.go b/gitslice/gitslice/a.go",
		"--- a/gitslice/gitslice/a.go",
		"+++ b/gitslice/gitslice/a.go",
		"@@ -1 +1 @@",
		"-old",
		"+new",
		"diff --git a/gitslice/gitslice/b.go b/gitslice/gitslice/b.go",
		"--- a/gitslice/gitslice/b.go",
		"+++ b/gitslice/gitslice/b.go",
		"@@ -1 +1 @@",
		"-foo",
		"+bar",
		"",
	}, "\n")
	out := filterUnifiedDiffByPaths(raw, map[string]bool{"/gitslice/gitslice/b.go": true})
	if strings.Contains(out, "a.go") || !strings.Contains(out, "+bar") {
		t.Fatalf("filtered diff =\n%s", out)
	}
}

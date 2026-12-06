package main

import (
	"context"
	"path/filepath"
	"slices"
	"sort"
	"testing"
)

func TestEvaluateJobsSyncedWithProtoChecks(t *testing.T) {
	t.Skip("temporarily skipped while moving repo to /gitslice/src")
	repoRoot := filepath.Clean("../../..")

	rules, err := loadJobPatterns(repoRoot)
	if err != nil {
		t.Fatalf("loadJobPatterns: %v", err)
	}
	rootProto, err := loadAutomationsProto(repoRoot, "")
	if err != nil {
		t.Fatalf("loadAutomationsProto: %v", err)
	}
	for jobKey, group := range rootCheckGroups {
		for _, checkName := range group.checkNames {
			auto := rootProto.GetAutomations()[checkName]
			for _, pat := range auto.GetPaths() {
				if !slices.Contains(rules[jobKey], pat) {
					t.Errorf("job %q missing proto path %q from automation %q (got %v)", jobKey, pat, checkName, rules[jobKey])
				}
			}
		}
	}

	cases := []struct {
		name     string
		files    []string
		forceAll bool
		want     []string
	}{
		{
			name:  "web only",
			files: []string{"web/src/routes/DocPage.tsx"},
			want:  []string{"selfhost_e2e", "web"},
		},
		{
			name:  "docs only",
			files: []string{"docs/design/00_product.md"},
			want:  nil,
		},
		{
			name:  "go cli only",
			files: []string{"internal/cli/commands_workspace.go"},
			want:  []string{"go", "postgres", "selfhost_e2e"},
		},
		{
			name:  "postgres store triggers mysql and tidb too",
			files: []string{"internal/postgres/store.go"},
			want:  []string{"go", "mysql", "postgres", "selfhost_e2e", "tidb"},
		},
		{
			name:  "single worker only",
			files: []string{"workers/agents/src/index.ts"},
			want:  []string{"worker_agents"},
		},
		{
			name:  "edge cache only",
			files: []string{"workers/edge-cache/src/index.js"},
			want:  []string{"edge_cache"},
		},
		{
			name:  "proto change triggers proto job",
			files: []string{"proto/core/v1/slice.proto"},
			want:  []string{"proto"},
		},
		{
			name:  "deploy only triggers selfhost_e2e",
			files: []string{"deploy/docker-compose/docker-compose.yml"},
			want:  []string{"selfhost_e2e"},
		},
		{
			name:  "ci workflow triggers all jobs",
			files: []string{".github/workflows/ci.yml"},
			want: []string{
				"edge_cache",
				"go",
				"mysql",
				"postgres",
				"proto",
				"selfhost_e2e",
				"tidb",
				"web",
				"worker_agents",
				"worker_automation_dispatch",
				"worker_doorbell",
			},
		},
		{
			name:  "filter tool itself triggers all jobs",
			files: []string{"ops/ci/gh-path-filter/main.go"},
			want: []string{
				"edge_cache",
				"go",
				"mysql",
				"postgres",
				"proto",
				"selfhost_e2e",
				"tidb",
				"web",
				"worker_agents",
				"worker_automation_dispatch",
				"worker_doorbell",
			},
		},
		{
			name:     "workflow_dispatch forceAll triggers all jobs",
			forceAll: true,
			want: []string{
				"edge_cache",
				"go",
				"mysql",
				"postgres",
				"proto",
				"selfhost_e2e",
				"tidb",
				"web",
				"worker_agents",
				"worker_automation_dispatch",
				"worker_doorbell",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotMap, err := evaluateJobs(context.Background(), repoRoot, tc.files, tc.forceAll)
			if err != nil {
				t.Fatalf("evaluateJobs(%v): %v", tc.files, err)
			}
			var got []string
			for k, enabled := range gotMap {
				if enabled {
					got = append(got, k)
				}
			}
			sort.Strings(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("files=%v enabled jobs = %v, want %v", tc.files, got, tc.want)
			}
		})
	}
}

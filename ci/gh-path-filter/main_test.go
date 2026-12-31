package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"testing"
)

func TestEvaluateJobsSyncedWithProtoChecks(t *testing.T) {
	repoRoot := filepath.Clean("../..")

	rules, err := loadJobPatterns(repoRoot)
	if err != nil {
		t.Fatalf("loadJobPatterns: %v", err)
	}
	rootWFs, err := loadFolderWorkflows(context.Background(), repoRoot, "")
	if err != nil {
		t.Fatalf("loadFolderWorkflows: %v", err)
	}
	for jobKey, group := range rootCheckGroups {
		for _, checkName := range group.checkNames {
			wf := rootWFs[checkName]
			for _, pat := range workflowPaths(wf) {
				if !slices.Contains(rules[jobKey], pat) {
					t.Errorf("job %q missing proto path %q from check %q (got %v)", jobKey, pat, checkName, rules[jobKey])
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
			name:  "docs only",
			files: []string{"docs/design/00_product.md"},
			want:  nil,
		},
		{
			name:  "cli and postgres AGENTS.md docs do not trigger Go or DB CI",
			files: []string{"cli/AGENTS.md", "cli/README.md", "server/postgres/AGENTS.md"},
			want:  nil,
		},
		{
			name:  "sql migration still triggers postgres mysql and tidb",
			files: []string{"server/postgres/migrations/0120_workflows_v2_column_widths.sql"},
			want:  []string{"go", "mysql", "postgres", "tidb"},
		},
		{
			name:  "go cli only",
			files: []string{"cli/commands_workspace.go"},
			want:  []string{"go", "postgres"},
		},
		{
			name:  "postgres store triggers mysql and tidb too",
			files: []string{"server/postgres/store.go"},
			want:  []string{"go", "mysql", "postgres", "tidb"},
		},
		{
			name:  "workflow engine change triggers mysql and tidb too",
			files: []string{"server/service/workflow_engine.go"},
			want:  []string{"go", "mysql", "postgres", "tidb"},
		},
		{
			name:  "workflow scheduler change triggers mysql and tidb too",
			files: []string{"server/internal/workflows/scheduler.go"},
			want:  []string{"go", "mysql", "postgres", "tidb"},
		},
		{
			name:  "proto change triggers proto job",
			files: []string{"proto/core/v1/slice.proto"},
			want:  []string{"proto"},
		},
		{
			name:  "ci workflow triggers all jobs",
			files: []string{".github/workflows/ci.yml"},
			want: []string{
				"go",
				"mysql",
				"postgres",
				"proto",
				"tidb",
			},
		},
		{
			name:  "filter tool itself triggers all jobs",
			files: []string{"ci/gh-path-filter/main.go"},
			want: []string{
				"go",
				"mysql",
				"postgres",
				"proto",
				"tidb",
			},
		},
		{
			name:     "workflow_dispatch forceAll triggers all jobs",
			forceAll: true,
			want: []string{
				"go",
				"mysql",
				"postgres",
				"proto",
				"tidb",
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

func TestEvaluateJobsUnifiedConfigAndSplitWorkflows(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite(".gitslice/config.yaml", `version: 2
defaults:
  runs_on: pool
  container:
    image: golang:1.24
checks:
  gofmt:
    paths: ["**/*.go"]
    run: "gofmt -l ."
  vet:
    paths: ["**/*.go"]
    run: "go vet ./..."
  test:
    paths: ["**/*.go"]
    run: "go test ./..."
  build:
    paths: ["**/*.go"]
    run: "go build ./..."
  proto:
    paths: ["proto/**"]
    run: "buf lint"
  e2e-postgres:
    paths: ["server/**"]
    run: "go test ./server/..."
  e2e-cli:
    paths: ["cli/**"]
    run: "go test ./cli/..."
  e2e-rpc:
    paths: ["server/**"]
    run: "go test ./server/..."
`)
	mustWrite(".gitslice/workflows/e2e-mysql.yaml", `version: 2
on:
  changeset:
    paths: ["server/postgres/**"]
checks:
  e2e-mysql:
    required: true
bash:
  run: "go test ./postgres"
`)
	mustWrite(".gitslice/workflows/e2e-tidb.yaml", `version: 2
on:
  changeset:
    paths: ["server/postgres/**"]
checks:
  e2e-tidb:
    required: true
bash:
  run: "go test ./postgres"
`)

	got, err := evaluateJobs(context.Background(), dir, []string{"server/postgres/store.go"}, false)
	if err != nil {
		t.Fatalf("evaluateJobs unified+split: %v", err)
	}
	for _, wantTrue := range []string{"go", "postgres", "mysql", "tidb"} {
		if !got[wantTrue] {
			t.Errorf("expected %s=true, got %+v", wantTrue, got)
		}
	}
	if got["proto"] {
		t.Errorf("expected proto=false, got %+v", got)
	}

	// Touching .gitslice/config.yaml or a split workflow file forces all jobs.
	for _, cfgFile := range []string{".gitslice/config.yaml", ".gitslice/workflows/e2e-mysql.yaml"} {
		all, err := evaluateJobs(context.Background(), dir, []string{cfgFile}, false)
		if err != nil {
			t.Fatalf("evaluateJobs(%s): %v", cfgFile, err)
		}
		for k, v := range all {
			if !v {
				t.Errorf("%s should force %s=true", cfgFile, k)
			}
		}
	}
}

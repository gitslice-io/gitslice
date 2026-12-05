package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func putCachedSyncBytes(t *testing.T, cache *clientcache.ObjectCache, data string) string {
	t.Helper()
	entry, err := cache.PutBytes([]byte(data))
	if err != nil {
		t.Fatalf("PutBytes: %v", err)
	}
	return entry.ContentHash
}

func TestWorkspaceSyncStructuredAutoMergeAndConflictHunks(t *testing.T) {
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatalf("clientcache.Open: %v", err)
	}
	workDir := t.TempDir()

	writeLocal := func(name, content string) workingFile {
		t.Helper()
		abs := filepath.Join(workDir, name)
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return workingFile{
			BaseSnapshotFile: BaseSnapshotFile{
				Path:        "/acme/app/" + name,
				RelPath:     name,
				ContentHash: putCachedSyncBytes(t, cache, content),
				Mode:        0o100644,
				Size:        int64(len(content)),
			},
			AbsPath: abs,
		}
	}

	// 1. Go file: concurrent imports + EOF functions -> auto-merged cleanly!
	goPath := "/acme/app/handler.go"
	baseGo := "package app\n\nimport \"fmt\"\n\nfunc Base() { fmt.Println() }\n"
	localGo := "package app\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc Base() { fmt.Println() }\n\nfunc Local(s string) string { return strings.TrimSpace(s) }\n"
	remoteGo := "package app\n\nimport (\n\t\"fmt\"\n\t\"strconv\"\n)\n\nfunc Base() { fmt.Println() }\n\nfunc Remote(n int) string { return strconv.Itoa(n) }\n"

	// 2. JSON file: concurrent sibling keys -> auto-merged cleanly!
	jsonPath := "/acme/app/package.json"
	baseJSON := "{\n  \"name\": \"app\",\n  \"scripts\": {\n    \"build\": \"vite\"\n  }\n}\n"
	localJSON := "{\n  \"name\": \"app\",\n  \"scripts\": {\n    \"build\": \"vite\",\n    \"lint\": \"eslint\"\n  }\n}\n"
	remoteJSON := "{\n  \"name\": \"app\",\n  \"scripts\": {\n    \"build\": \"vite\",\n    \"test\": \"vitest\"\n  }\n}\n"

	// 3. Go file with same-function body conflict -> falls back to conflict with symbol-enriched Hunk!
	conflictGoPath := "/acme/app/calc.go"
	baseCalc := "package app\n\nfunc Compute(x int) int {\n\treturn x + 1\n}\n"
	localCalc := "package app\n\nfunc Compute(x int) int {\n\treturn x + 10\n}\n"
	remoteCalc := "package app\n\nfunc Compute(x int) int {\n\treturn x + 20\n}\n"

	baseSnap := BaseSnapshot{
		CommitID: "sha256:old",
		Files: map[string]BaseSnapshotFile{
			goPath:         {Path: goPath, ContentHash: putCachedSyncBytes(t, cache, baseGo), Mode: 0o100644},
			jsonPath:       {Path: jsonPath, ContentHash: putCachedSyncBytes(t, cache, baseJSON), Mode: 0o100644},
			conflictGoPath: {Path: conflictGoPath, ContentHash: putCachedSyncBytes(t, cache, baseCalc), Mode: 0o100644},
		},
	}
	current := map[string]workingFile{
		goPath:         writeLocal("handler.go", localGo),
		jsonPath:       writeLocal("package.json", localJSON),
		conflictGoPath: writeLocal("calc.go", localCalc),
	}
	remote := map[string]remoteWorkspaceFile{
		goPath:         {BaseSnapshotFile: BaseSnapshotFile{Path: goPath, ContentHash: putCachedSyncBytes(t, cache, remoteGo), Mode: 0o100644}},
		jsonPath:       {BaseSnapshotFile: BaseSnapshotFile{Path: jsonPath, ContentHash: putCachedSyncBytes(t, cache, remoteJSON), Mode: 0o100644}},
		conflictGoPath: {BaseSnapshotFile: BaseSnapshotFile{Path: conflictGoPath, ContentHash: putCachedSyncBytes(t, cache, remoteCalc), Mode: 0o100644}},
	}

	plan := buildWorkspaceSyncPlan("sha256:old", "sha256:new", baseSnap, current, remote)
	if len(plan.Conflicts) != 3 {
		t.Fatalf("expected 3 initial conflicts, got %d", len(plan.Conflicts))
	}

	if err := (Runner{}).applyWorkspaceSyncMergeStrategyWithOptions(
		context.Background(), nil, cache, "sha256:old", "sha256:new",
		workspaceSyncMergeLine, false, baseSnap, current, remote, &plan,
	); err != nil {
		t.Fatalf("applyWorkspaceSyncMergeStrategyWithOptions: %v", err)
	}

	if len(plan.MergedFiles) != 2 {
		t.Fatalf("expected 2 structured auto-merged files, got %d: %+v", len(plan.MergedFiles), plan.MergedPaths)
	}
	mergedByPath := map[string]string{}
	for _, mf := range plan.MergedFiles {
		mergedByPath[mf.Path] = string(mf.Data)
	}
	if !strings.Contains(mergedByPath[goPath], "func Local(") || !strings.Contains(mergedByPath[goPath], "func Remote(") {
		t.Fatalf("merged handler.go missing functions:\n%s", mergedByPath[goPath])
	}
	if !strings.Contains(mergedByPath[jsonPath], `"lint"`) || !strings.Contains(mergedByPath[jsonPath], `"test"`) {
		t.Fatalf("merged package.json missing keys:\n%s", mergedByPath[jsonPath])
	}

	if len(plan.Conflicts) != 1 || plan.Conflicts[0].Path != conflictGoPath {
		t.Fatalf("expected 1 remaining conflict at %s, got %+v", conflictGoPath, plan.Conflicts)
	}
	c := plan.Conflicts[0]
	if len(c.Hunks) != 1 {
		t.Fatalf("expected 1 structured hunk on %s, got %+v", conflictGoPath, c.Hunks)
	}
	if c.Hunks[0].Symbol != "Compute" {
		t.Fatalf("hunk.Symbol = %q, want Compute", c.Hunks[0].Symbol)
	}
	if !strings.Contains(c.Hunks[0].Ours, "x + 10") || !strings.Contains(c.Hunks[0].Theirs, "x + 20") {
		t.Fatalf("hunk sides mismatch: %+v", c.Hunks[0])
	}

	// Verify proto round-trip preserves Hunks.
	protoConflicts := workspaceConflictsToProto(plan.Conflicts)
	roundTripped := workspaceConflictsFromProto(protoConflicts)
	if len(roundTripped) != 1 || len(roundTripped[0].Hunks) != 1 || roundTripped[0].Hunks[0].Symbol != "Compute" {
		t.Fatalf("proto round-trip lost Hunks: %+v", roundTripped)
	}

	// Verify gs sync --json emits structured conflicts with hunks.
	var outBuf bytes.Buffer
	r := Runner{Stdout: &outBuf}
	syncOut := workspaceSyncOutput{
		Workspace:            "acme:app",
		PreviousBaseCommitID: "sha256:old",
		NewBaseCommitID:      "sha256:new",
		Status:               "conflicts",
		ConflictCount:        len(plan.Conflicts),
		ConflictPaths:        workspaceConflictPaths(plan.Conflicts),
		Conflicts:            plan.Conflicts,
		MergeStrategy:        workspaceSyncMergeLine,
	}
	syncErr := r.writeWorkspaceSyncOutput(commandOptions{Format: "json"}, "sha256:old", "sha256:new", syncOut)
	if syncErr == nil {
		t.Fatal("expected syncConflictsError when conflicts remain")
	}
	var decoded struct {
		Status        string               `json:"status"`
		ConflictCount int                  `json:"conflict_count"`
		Conflicts     []workspace.Conflict `json:"conflicts"`
	}
	if err := json.Unmarshal(outBuf.Bytes(), &decoded); err != nil {
		t.Fatalf("unmarshal sync JSON: %v\nraw: %s", err, outBuf.String())
	}
	if decoded.Status != "conflicts" || decoded.ConflictCount != 1 || len(decoded.Conflicts) != 1 {
		t.Fatalf("unexpected sync JSON: %+v", decoded)
	}
	if len(decoded.Conflicts[0].Hunks) != 1 || decoded.Conflicts[0].Hunks[0].Symbol != "Compute" {
		t.Fatalf("sync JSON missing structured hunk: %+v", decoded.Conflicts[0])
	}
}

func TestWorkspaceSyncMergeRulesRespectRegenerateAndNewestOverStructuredMerge(t *testing.T) {
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatalf("clientcache.Open: %v", err)
	}
	workDir := t.TempDir()
	mergeYAMLPath := "/acme/app/.gitslice/merge.yaml"
	mergeYAML := `version: 1
rules:
  - paths: ["package-lock.json"]
    merge: regenerate
    command: "echo regen"
  - paths: ["generated.json"]
    merge: newest
`
	lockPath := "/acme/app/package-lock.json"
	genPath := "/acme/app/generated.json"
	baseJSON := "{\n  \"a\": 1\n}\n"
	localJSON := "{\n  \"a\": 1,\n  \"b\": 2\n}\n"
	remoteJSON := "{\n  \"a\": 1,\n  \"c\": 3\n}\n"

	writeLocal := func(p, name, content string) workingFile {
		abs := filepath.Join(workDir, name)
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return workingFile{
			BaseSnapshotFile: BaseSnapshotFile{
				Path:        p,
				RelPath:     name,
				ContentHash: putCachedSyncBytes(t, cache, content),
				Mode:        0o100644,
			},
			AbsPath: abs,
		}
	}

	baseSnap := BaseSnapshot{
		CommitID: "sha256:old",
		Files: map[string]BaseSnapshotFile{
			lockPath: {Path: lockPath, ContentHash: putCachedSyncBytes(t, cache, baseJSON), Mode: 0o100644},
			genPath:  {Path: genPath, ContentHash: putCachedSyncBytes(t, cache, baseJSON), Mode: 0o100644},
		},
	}
	current := map[string]workingFile{
		lockPath: writeLocal(lockPath, "package-lock.json", localJSON),
		genPath:  writeLocal(genPath, "generated.json", localJSON),
	}
	remote := map[string]remoteWorkspaceFile{
		mergeYAMLPath: {BaseSnapshotFile: BaseSnapshotFile{Path: mergeYAMLPath, ContentHash: putCachedSyncBytes(t, cache, mergeYAML), Mode: 0o100644}},
		lockPath:      {BaseSnapshotFile: BaseSnapshotFile{Path: lockPath, ContentHash: putCachedSyncBytes(t, cache, remoteJSON), Mode: 0o100644}},
		genPath:       {BaseSnapshotFile: BaseSnapshotFile{Path: genPath, ContentHash: putCachedSyncBytes(t, cache, remoteJSON), Mode: 0o100644}},
	}

	plan := buildWorkspaceSyncPlan("sha256:old", "sha256:new", baseSnap, current, remote)
	if err := (Runner{}).applyWorkspaceSyncMergeStrategyWithOptions(
		context.Background(), nil, cache, "sha256:old", "sha256:new",
		workspaceSyncMergeLine, true /* noRegenerate */, baseSnap, current, remote, &plan,
	); err != nil {
		t.Fatalf("applyWorkspaceSyncMergeStrategyWithOptions: %v", err)
	}

	// package-lock.json MUST remain a sync_regenerate conflict (never JSON-merged).
	if len(plan.Conflicts) != 1 || plan.Conflicts[0].Path != lockPath || plan.Conflicts[0].ConflictClass != "sync_regenerate" {
		t.Fatalf("expected sync_regenerate conflict for %s, got %+v", lockPath, plan.Conflicts)
	}
	// generated.json MUST honor merge: newest (remote upsert, not merged file).
	if len(plan.MergedFiles) != 0 {
		t.Fatalf("expected 0 MergedFiles when newest/regenerate rules apply, got %+v", plan.MergedFiles)
	}
	foundGenUpsert := false
	for _, up := range plan.RemoteUpserts {
		if up.Path == genPath {
			foundGenUpsert = true
		}
	}
	if !foundGenUpsert {
		t.Fatalf("expected %s resolved via merge: newest remote upsert, got upserts=%+v", genPath, plan.RemoteUpserts)
	}
	_ = corev1.ConflictHunk{}
}

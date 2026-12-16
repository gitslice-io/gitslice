package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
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
	mergeYAMLPath := "/acme/app/.gitslice/config.yaml"
	mergeYAML := `version: 1
merge:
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

func TestWorkspaceSyncMergePolicyLineASTAndSubfolderOverride(t *testing.T) {
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatalf("clientcache.Open: %v", err)
	}
	workDir := t.TempDir()

	parentMergeYAML := `version: 1
merge:
  rules:
    - paths: ["**"]
      merge: line
`
	subMergeYAML := `version: 1
merge:
  rules:
    - paths: ["**"]
      merge: ast
      recheck: ["smart-verify"]
`

	baseTS := "import { base } from './base';\n\nexport function greet(name: string): string {\n  return base(name);\n}\n"
	localTS := "import { base, format } from './base';\n\nexport function greet(name: string): string {\n  return base(name);\n}\n\nexport function localFn(x: string): string {\n  return format(x);\n}\n"
	remoteTS := "import { base, validate } from './base';\n\nexport function greet(name: string): string {\n  return base(name);\n}\n\nexport function remoteFn(x: string): boolean {\n  return validate(x);\n}\n"

	writeLocal := func(p, rel, content string) workingFile {
		t.Helper()
		abs := filepath.Join(workDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return workingFile{
			BaseSnapshotFile: BaseSnapshotFile{
				Path:        p,
				RelPath:     rel,
				ContentHash: putCachedSyncBytes(t, cache, content),
				Mode:        0o100644,
				Size:        int64(len(content)),
			},
			AbsPath: abs,
		}
	}

	parentTSPath := "/acme/app/service.ts"
	subTSPath := "/acme/app/smart/service.ts"

	baseSnap := BaseSnapshot{
		CommitID: "sha256:old",
		Files: map[string]BaseSnapshotFile{
			parentTSPath: {Path: parentTSPath, ContentHash: putCachedSyncBytes(t, cache, baseTS), Mode: 0o100644},
			subTSPath:    {Path: subTSPath, ContentHash: putCachedSyncBytes(t, cache, baseTS), Mode: 0o100644},
		},
	}
	current := map[string]workingFile{
		parentTSPath: writeLocal(parentTSPath, "service.ts", localTS),
		subTSPath:    writeLocal(subTSPath, "smart/service.ts", localTS),
	}
	remote := map[string]remoteWorkspaceFile{
		"/acme/app/.gitslice/config.yaml":       {BaseSnapshotFile: BaseSnapshotFile{Path: "/acme/app/.gitslice/config.yaml", ContentHash: putCachedSyncBytes(t, cache, parentMergeYAML), Mode: 0o100644}},
		"/acme/app/smart/.gitslice/config.yaml": {BaseSnapshotFile: BaseSnapshotFile{Path: "/acme/app/smart/.gitslice/config.yaml", ContentHash: putCachedSyncBytes(t, cache, subMergeYAML), Mode: 0o100644}},
		parentTSPath:                            {BaseSnapshotFile: BaseSnapshotFile{Path: parentTSPath, ContentHash: putCachedSyncBytes(t, cache, remoteTS), Mode: 0o100644}},
		subTSPath:                               {BaseSnapshotFile: BaseSnapshotFile{Path: subTSPath, ContentHash: putCachedSyncBytes(t, cache, remoteTS), Mode: 0o100644}},
	}

	plan := buildWorkspaceSyncPlan("sha256:old", "sha256:new", baseSnap, current, remote)
	if err := (Runner{}).applyWorkspaceSyncMergeStrategyWithOptions(
		context.Background(), nil, cache, "sha256:old", "sha256:new",
		workspaceSyncMergeLine, false, baseSnap, current, remote, &plan,
	); err != nil {
		t.Fatalf("applyWorkspaceSyncMergeStrategyWithOptions: %v", err)
	}

	// Parent folder uses merge: line -> AST merge is disabled -> service.ts MUST conflict.
	if len(plan.Conflicts) != 1 || plan.Conflicts[0].Path != parentTSPath {
		t.Fatalf("expected 1 conflict at %s under merge: line, got %+v", parentTSPath, plan.Conflicts)
	}
	// Subfolder overrides back to merge: ast with recheck -> smart/service.ts MUST AST-merge AND record recheck!
	if len(plan.MergedFiles) != 1 || plan.MergedFiles[0].Path != subTSPath {
		t.Fatalf("expected 1 AST-merged file at %s, got %+v", subTSPath, plan.MergedFiles)
	}
	mergedData := string(plan.MergedFiles[0].Data)
	for _, want := range []string{"import { base, format, validate } from './base';", "export function localFn(", "export function remoteFn("} {
		if !strings.Contains(mergedData, want) {
			t.Fatalf("AST-merged smart/service.ts missing %q:\n%s", want, mergedData)
		}
	}
	if len(plan.RecheckPaths) != 1 || plan.RecheckPaths[0] != subTSPath {
		t.Fatalf("RecheckPaths = %v, want [%s]", plan.RecheckPaths, subTSPath)
	}
	if len(plan.RecheckChecks) != 1 || plan.RecheckChecks[0] != "smart-verify" {
		t.Fatalf("RecheckChecks = %v, want [smart-verify]", plan.RecheckChecks)
	}
}

func TestWorkspaceSyncMergePolicyFailOnDisjointAndOverlappingEdits(t *testing.T) {
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatalf("clientcache.Open: %v", err)
	}
	workDir := t.TempDir()

	mergeYAML := `version: 1
merge:
  rules:
    - paths: ["**"]
      merge: fail
`
	writeLocal := func(p, rel, content string) workingFile {
		t.Helper()
		abs := filepath.Join(workDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return workingFile{
			BaseSnapshotFile: BaseSnapshotFile{
				Path:        p,
				RelPath:     rel,
				ContentHash: putCachedSyncBytes(t, cache, content),
				Mode:        0o100644,
				Size:        int64(len(content)),
			},
			AbsPath: abs,
		}
	}

	disjointPath := "/acme/ledger/disjoint.txt"
	overlapPath := "/acme/ledger/calc.go"
	samePath := "/acme/ledger/same.txt"

	baseDisjoint := "line1\nctx1\nctx2\nctx3\nctx4\nline6\n"
	localDisjoint := "line1\nctx1\nctx2\nctx3\nctx4\nline6-local\n"
	remoteDisjoint := "line1-remote\nctx1\nctx2\nctx3\nctx4\nline6\n"

	baseCalc := "package ledger\n\nfunc Compute(x int) int {\n\treturn x + 1\n}\n"
	localCalc := "package ledger\n\nfunc Compute(x int) int {\n\treturn x + 10\n}\n"
	remoteCalc := "package ledger\n\nfunc Compute(x int) int {\n\treturn x + 20\n}\n"

	baseSnap := BaseSnapshot{
		CommitID: "sha256:old",
		Files: map[string]BaseSnapshotFile{
			disjointPath: {Path: disjointPath, ContentHash: putCachedSyncBytes(t, cache, baseDisjoint), Mode: 0o100644},
			overlapPath:  {Path: overlapPath, ContentHash: putCachedSyncBytes(t, cache, baseCalc), Mode: 0o100644},
			samePath:     {Path: samePath, ContentHash: putCachedSyncBytes(t, cache, "v1\n"), Mode: 0o100644},
		},
	}
	current := map[string]workingFile{
		disjointPath: writeLocal(disjointPath, "disjoint.txt", localDisjoint),
		overlapPath:  writeLocal(overlapPath, "calc.go", localCalc),
		samePath:     writeLocal(samePath, "same.txt", "v2\n"),
	}
	remote := map[string]remoteWorkspaceFile{
		"/acme/ledger/.gitslice/config.yaml": {BaseSnapshotFile: BaseSnapshotFile{Path: "/acme/ledger/.gitslice/config.yaml", ContentHash: putCachedSyncBytes(t, cache, mergeYAML), Mode: 0o100644}},
		disjointPath:                         {BaseSnapshotFile: BaseSnapshotFile{Path: disjointPath, ContentHash: putCachedSyncBytes(t, cache, remoteDisjoint), Mode: 0o100644}},
		overlapPath:                          {BaseSnapshotFile: BaseSnapshotFile{Path: overlapPath, ContentHash: putCachedSyncBytes(t, cache, remoteCalc), Mode: 0o100644}},
		samePath:                             {BaseSnapshotFile: BaseSnapshotFile{Path: samePath, ContentHash: putCachedSyncBytes(t, cache, "v2\n"), Mode: 0o100644}},
	}

	plan := buildWorkspaceSyncPlan("sha256:old", "sha256:new", baseSnap, current, remote)
	if err := (Runner{}).applyWorkspaceSyncMergeStrategyWithOptions(
		context.Background(), nil, cache, "sha256:old", "sha256:new",
		workspaceSyncMergeLine, false, baseSnap, current, remote, &plan,
	); err != nil {
		t.Fatalf("applyWorkspaceSyncMergeStrategyWithOptions: %v", err)
	}

	// Identical change (same.txt) must NOT conflict; disjoint.txt and calc.go MUST both be sync_manual conflicts.
	if len(plan.MergedFiles) != 0 {
		t.Fatalf("merge: fail must not auto-merge any file, got MergedFiles=%+v", plan.MergedFiles)
	}
	if len(plan.Conflicts) != 2 {
		t.Fatalf("expected 2 sync_manual conflicts, got %+v", plan.Conflicts)
	}
	byPath := map[string]WorkspaceConflict{}
	for _, c := range plan.Conflicts {
		byPath[c.Path] = c
	}
	if c := byPath[disjointPath]; c.ConflictClass != "sync_manual" || len(c.Hunks) != 0 {
		t.Fatalf("disjoint conflict = %+v, want sync_manual with 0 overlapping hunks", c)
	}
	if c := byPath[overlapPath]; c.ConflictClass != "sync_manual" || len(c.Hunks) != 1 || c.Hunks[0].Symbol != "Compute" {
		t.Fatalf("overlap conflict = %+v, want sync_manual with structured hunk for Compute", c)
	}

	// Verify human-readable sync output clearly reports merge: fail.
	var outBuf bytes.Buffer
	r := Runner{Stdout: &outBuf}
	syncOut := workspaceSyncOutput{
		Workspace:            "acme:ledger",
		PreviousBaseCommitID: "sha256:old",
		NewBaseCommitID:      "sha256:new",
		Status:               "conflicts",
		ConflictCount:        len(plan.Conflicts),
		ConflictPaths:        workspaceConflictPaths(plan.Conflicts),
		Conflicts:            plan.Conflicts,
		MergeStrategy:        workspaceSyncMergeLine,
	}
	_ = r.writeWorkspaceSyncOutput(commandOptions{}, "sha256:old", "sha256:new", syncOut)
	if !strings.Contains(outBuf.String(), "/acme/ledger/disjoint.txt (merge: fail — manual resolution required)") {
		t.Fatalf("sync output missing merge: fail annotation:\n%s", outBuf.String())
	}
}

func TestWorkspaceSyncRejectsNonAdjacentSemanticHazardsAfterCleanLineMerge(t *testing.T) {
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatalf("clientcache.Open: %v", err)
	}
	workDir := t.TempDir()

	writeLocal := func(p, name, content string) workingFile {
		t.Helper()
		abs := filepath.Join(workDir, name)
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return workingFile{
			BaseSnapshotFile: BaseSnapshotFile{
				Path:        p,
				RelPath:     name,
				ContentHash: putCachedSyncBytes(t, cache, content),
				Mode:        0o100644,
				Size:        int64(len(content)),
			},
			AbsPath: abs,
		}
	}

	mergeYAMLPath := "/acme/app/.gitslice/config.yaml"
	mergeYAML := `version: 1
merge:
  rules:
    - paths: ["lineonly/**"]
      merge: line
    - paths: ["**"]
      merge: ast
`

	protoPath := "/acme/app/profile.proto"
	lineOnlyProtoPath := "/acme/app/lineonly/profile.proto"
	baseProto := `syntax = "proto3";

package acme.v1;

message Profile {
  string id = 1;
  string email = 2;
  string name = 3;
  string org = 4;
  string role = 5;
  string timezone = 6;
  string locale = 7;
  string bio = 8;
}
`
	localProto := strings.Replace(baseProto, "  string id = 1;", "  string id = 1;\n  string nickname = 15;", 1)
	remoteProto := strings.Replace(baseProto, "  string bio = 8;", "  string bio = 8;\n  string handle = 15;", 1)

	goPath := "/acme/app/helpers.go"
	baseGo := `package util

func One() int { return 1 }

func Two() int { return 2 }

func Three() int { return 3 }

func Four() int { return 4 }
`
	localGo := "package util\n\nfunc Helper() int { return 10 }\n\nfunc One() int { return 1 }\n\nfunc Two() int { return 2 }\n\nfunc Three() int { return 3 }\n\nfunc Four() int { return 4 }\n"
	remoteGo := baseGo + "\nfunc Helper() int { return 20 }\n"

	// Also verify a TS class with sibling methods auto-merges cleanly during sync!
	tsPath := "/acme/app/api.ts"
	baseTS := "export class ApiClient {\n  healthUrl(): string {\n    return \"/health\";\n  }\n}\n"
	localTS := "export class ApiClient {\n  healthUrl(): string {\n    return \"/health\";\n  }\n\n  usersUrl(): string {\n    return \"/users\";\n  }\n}\n"
	remoteTS := "export class ApiClient {\n  healthUrl(): string {\n    return \"/health\";\n  }\n\n  metricsUrl(): string {\n    return \"/metrics\";\n  }\n}\n"

	baseSnap := BaseSnapshot{
		CommitID: "sha256:old",
		Files: map[string]BaseSnapshotFile{
			protoPath:         {Path: protoPath, ContentHash: putCachedSyncBytes(t, cache, baseProto), Mode: 0o100644},
			lineOnlyProtoPath: {Path: lineOnlyProtoPath, ContentHash: putCachedSyncBytes(t, cache, baseProto), Mode: 0o100644},
			goPath:            {Path: goPath, ContentHash: putCachedSyncBytes(t, cache, baseGo), Mode: 0o100644},
			tsPath:            {Path: tsPath, ContentHash: putCachedSyncBytes(t, cache, baseTS), Mode: 0o100644},
		},
	}
	current := map[string]workingFile{
		protoPath:         writeLocal(protoPath, "profile.proto", localProto),
		lineOnlyProtoPath: writeLocal(lineOnlyProtoPath, filepath.Join("lineonly", "profile.proto"), localProto),
		goPath:            writeLocal(goPath, "helpers.go", localGo),
		tsPath:            writeLocal(tsPath, "api.ts", localTS),
	}
	remote := map[string]remoteWorkspaceFile{
		mergeYAMLPath:     {BaseSnapshotFile: BaseSnapshotFile{Path: mergeYAMLPath, ContentHash: putCachedSyncBytes(t, cache, mergeYAML), Mode: 0o100644}},
		protoPath:         {BaseSnapshotFile: BaseSnapshotFile{Path: protoPath, ContentHash: putCachedSyncBytes(t, cache, remoteProto), Mode: 0o100644}},
		lineOnlyProtoPath: {BaseSnapshotFile: BaseSnapshotFile{Path: lineOnlyProtoPath, ContentHash: putCachedSyncBytes(t, cache, remoteProto), Mode: 0o100644}},
		goPath:            {BaseSnapshotFile: BaseSnapshotFile{Path: goPath, ContentHash: putCachedSyncBytes(t, cache, remoteGo), Mode: 0o100644}},
		tsPath:            {BaseSnapshotFile: BaseSnapshotFile{Path: tsPath, ContentHash: putCachedSyncBytes(t, cache, remoteTS), Mode: 0o100644}},
	}

	plan := buildWorkspaceSyncPlan("sha256:old", "sha256:new", baseSnap, current, remote)
	if err := (Runner{}).applyWorkspaceSyncMergeStrategyWithOptions(
		context.Background(), nil, cache, "sha256:old", "sha256:new",
		workspaceSyncMergeLine, false, baseSnap, current, remote, &plan,
	); err != nil {
		t.Fatalf("applyWorkspaceSyncMergeStrategyWithOptions: %v", err)
	}

	// api.ts (AST class merge) and lineonly/profile.proto (merge: line) merge; profile.proto & helpers.go conflict!
	if len(plan.MergedFiles) != 2 {
		t.Fatalf("expected 2 merged files (api.ts + lineonly/profile.proto), got %+v", plan.MergedPaths)
	}
	mergedByPath := map[string]string{}
	for _, mf := range plan.MergedFiles {
		mergedByPath[mf.Path] = string(mf.Data)
	}
	if !strings.Contains(mergedByPath[tsPath], "usersUrl()") || !strings.Contains(mergedByPath[tsPath], "metricsUrl()") {
		t.Fatalf("merged api.ts missing sibling methods:\n%s", mergedByPath[tsPath])
	}
	if _, ok := mergedByPath[lineOnlyProtoPath]; !ok {
		t.Fatalf("expected lineonly/profile.proto to bypass ValidateMerged under merge: line")
	}

	if len(plan.Conflicts) != 2 {
		t.Fatalf("expected 2 semantic conflicts (proto + go), got %+v", plan.Conflicts)
	}
	byPath := map[string]WorkspaceConflict{}
	for _, c := range plan.Conflicts {
		byPath[c.Path] = c
	}

	pc := byPath[protoPath]
	if len(pc.Hunks) != 1 || !strings.Contains(pc.Hunks[0].Symbol, "semantic:") || !strings.Contains(pc.Hunks[0].Symbol, "15") {
		t.Fatalf("proto conflict missing semantic tag 15 reason: %+v", pc.Hunks)
	}
	gc := byPath[goPath]
	if len(gc.Hunks) != 1 || !strings.Contains(gc.Hunks[0].Symbol, "semantic:") || !strings.Contains(gc.Hunks[0].Symbol, "Helper") {
		t.Fatalf("go conflict missing semantic Helper reason: %+v", gc.Hunks)
	}

	// Verify materialized workspace conflict markers include the semantic reason and trigger marker detection.
	marked, _, ok, err := (Runner{}).workspaceConflictContent(context.Background(), nil, cache, "sha256:old", "sha256:new", baseSnap, current, remote, pc)
	if err != nil || !ok {
		t.Fatalf("workspaceConflictContent: ok=%v err=%v", ok, err)
	}
	if !hasWorkspaceConflictMarkers(marked) || !strings.Contains(string(marked), "semantic conflict:") || !strings.Contains(string(marked), "15") {
		t.Fatalf("expected semantic conflict markers for proto:\n%s", string(marked))
	}
}

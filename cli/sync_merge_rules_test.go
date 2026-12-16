package cli

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/core/objectid"
)

func putCachedSyncFile(t *testing.T, cache *clientcache.ObjectCache, path, rel string, content []byte) remoteWorkspaceFile {
	t.Helper()
	obj, err := cache.PutBytes(content)
	if err != nil {
		t.Fatal(err)
	}
	return remoteWorkspaceFile{
		BaseSnapshotFile: BaseSnapshotFile{
			Path:        path,
			RelPath:     rel,
			ContentHash: obj.ContentHash,
			Mode:        0o100644,
			Size:        int64(len(content)),
		},
	}
}

func TestSyncMergeRuleRecheckFlagsCleanTextMerge(t *testing.T) {
	root := t.TempDir()
	cache, err := clientcache.New(filepath.Join(t.TempDir(), "cache"))
	if err != nil {
		t.Fatal(err)
	}
	r := Runner{}

	baseContent := []byte("a: 1\nc1\nc2\nc3\nb: 1\n")
	localContent := []byte("a: 1\nc1\nc2\nc3\nb: 2\n")
	remoteContent := []byte("a: 2\nc1\nc2\nc3\nb: 1\n")
	mergeYAML := []byte("version: 1\nmerge:\n  rules:\n    - paths: [\"pnpm-lock.yaml\"]\n      merge: recheck\n      recheck: [\"lockfile-check\"]\n")

	localAbs := filepath.Join(root, "app", "pnpm-lock.yaml")
	if err := os.MkdirAll(filepath.Dir(localAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localAbs, localContent, 0o644); err != nil {
		t.Fatal(err)
	}

	baseFile := putCachedSyncFile(t, cache, "/acme/app/pnpm-lock.yaml", "app/pnpm-lock.yaml", baseContent)
	remoteFile := putCachedSyncFile(t, cache, "/acme/app/pnpm-lock.yaml", "app/pnpm-lock.yaml", remoteContent)
	cfgFile := putCachedSyncFile(t, cache, "/acme/app/.gitslice/config.yaml", "app/.gitslice/config.yaml", mergeYAML)

	base := BaseSnapshot{Files: map[string]BaseSnapshotFile{
		"/acme/app/pnpm-lock.yaml": baseFile.BaseSnapshotFile,
	}}
	current := map[string]workingFile{
		"/acme/app/pnpm-lock.yaml": {
			BaseSnapshotFile: BaseSnapshotFile{
				Path:        "/acme/app/pnpm-lock.yaml",
				RelPath:     "app/pnpm-lock.yaml",
				ContentHash: objectid.RawContentHash(localContent),
				Mode:        0o100644,
				Size:        int64(len(localContent)),
			},
			AbsPath: localAbs,
		},
	}
	remote := map[string]remoteWorkspaceFile{
		"/acme/app/pnpm-lock.yaml":        remoteFile,
		"/acme/app/.gitslice/config.yaml": cfgFile,
	}
	plan := workspaceSyncPlan{
		LocalPaths: []string{"/acme/app/pnpm-lock.yaml"},
		Conflicts: []WorkspaceConflict{{
			Path:            "/acme/app/pnpm-lock.yaml",
			OldBaseCommitID: "c1",
			NewBaseCommitID: "c2",
		}},
	}

	if err := r.applyWorkspaceSyncMergeStrategyWithOptions(context.Background(), nil, cache, "c1", "c2", workspaceSyncMergeLine, false, base, current, remote, &plan); err != nil {
		t.Fatalf("applyWorkspaceSyncMergeStrategyWithOptions: %v", err)
	}
	if len(plan.Conflicts) != 0 {
		t.Fatalf("expected clean text merge with recheck warning, got conflicts: %+v", plan.Conflicts)
	}
	if !reflect.DeepEqual(plan.RecheckPaths, []string{"/acme/app/pnpm-lock.yaml"}) {
		t.Fatalf("RecheckPaths = %v", plan.RecheckPaths)
	}
	if !reflect.DeepEqual(plan.RecheckChecks, []string{"lockfile-check"}) {
		t.Fatalf("RecheckChecks = %v", plan.RecheckChecks)
	}
}

func TestSyncMergeRuleRegenerateRunsLocalCommandAndRespectsNoRegenerate(t *testing.T) {
	root := t.TempDir()
	cache, err := clientcache.New(filepath.Join(t.TempDir(), "cache"))
	if err != nil {
		t.Fatal(err)
	}
	r := Runner{}

	baseContent := []byte("a: 1\nc1\nc2\nc3\nb: 1\n")
	localContent := []byte("a: 1\nc1\nc2\nc3\nb: 2\n")
	remoteContent := []byte("a: 2\nc1\nc2\nc3\nb: 1\n")
	mergeYAML := []byte("version: 1\nmerge:\n  rules:\n    - paths: [\"package-lock.json\"]\n      merge: regenerate\n      command: \"printf 'regenerated-locally\\n' > package-lock.json\"\n")

	localAbs := filepath.Join(root, "acme", "app", "package-lock.json")
	if err := os.MkdirAll(filepath.Dir(localAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localAbs, localContent, 0o644); err != nil {
		t.Fatal(err)
	}

	baseFile := putCachedSyncFile(t, cache, "/acme/app/package-lock.json", "acme/app/package-lock.json", baseContent)
	remoteFile := putCachedSyncFile(t, cache, "/acme/app/package-lock.json", "acme/app/package-lock.json", remoteContent)
	cfgFile := putCachedSyncFile(t, cache, "/acme/app/.gitslice/config.yaml", "acme/app/.gitslice/config.yaml", mergeYAML)

	base := BaseSnapshot{Files: map[string]BaseSnapshotFile{
		"/acme/app/package-lock.json": baseFile.BaseSnapshotFile,
	}}
	current := map[string]workingFile{
		"/acme/app/package-lock.json": {
			BaseSnapshotFile: BaseSnapshotFile{
				Path:        "/acme/app/package-lock.json",
				RelPath:     "acme/app/package-lock.json",
				ContentHash: objectid.RawContentHash(localContent),
				Mode:        0o100644,
				Size:        int64(len(localContent)),
			},
			AbsPath: localAbs,
		},
	}
	remote := map[string]remoteWorkspaceFile{
		"/acme/app/package-lock.json":     remoteFile,
		"/acme/app/.gitslice/config.yaml": cfgFile,
	}

	// 1. With noRegenerate=true, clean text merge is NOT trusted and stays a sync_regenerate conflict.
	planNoRegen := workspaceSyncPlan{
		LocalPaths: []string{"/acme/app/package-lock.json"},
		Conflicts:  []WorkspaceConflict{{Path: "/acme/app/package-lock.json"}},
	}
	if err := r.applyWorkspaceSyncMergeStrategyWithOptions(context.Background(), nil, cache, "c1", "c2", workspaceSyncMergeLine, true, base, current, remote, &planNoRegen); err != nil {
		t.Fatal(err)
	}
	if len(planNoRegen.Conflicts) != 1 || planNoRegen.Conflicts[0].ConflictClass != "sync_regenerate" {
		t.Fatalf("noRegenerate conflicts = %+v, want sync_regenerate", planNoRegen.Conflicts)
	}

	// 2. With noRegenerate=false, schedules regeneration and runSyncRegenerators executes command in rule dir.
	plan := workspaceSyncPlan{
		LocalPaths: []string{"/acme/app/package-lock.json"},
		Conflicts:  []WorkspaceConflict{{Path: "/acme/app/package-lock.json"}},
	}
	if err := r.applyWorkspaceSyncMergeStrategyWithOptions(context.Background(), nil, cache, "c1", "c2", workspaceSyncMergeLine, false, base, current, remote, &plan); err != nil {
		t.Fatal(err)
	}
	if len(plan.Conflicts) != 0 || len(plan.RegenerateTargets) != 1 {
		t.Fatalf("plan conflicts=%v targets=%+v", plan.Conflicts, plan.RegenerateTargets)
	}

	ws := WorkspaceConfig{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}}
	regenPaths, err := r.runSyncRegenerators(context.Background(), ws, root, plan.RegenerateTargets, &plan)
	if err != nil {
		t.Fatalf("runSyncRegenerators: %v", err)
	}
	if !reflect.DeepEqual(regenPaths, []string{"/acme/app/package-lock.json"}) {
		t.Fatalf("regenPaths = %v", regenPaths)
	}
	if len(plan.MergedFiles) != 1 || string(plan.MergedFiles[0].Data) != "regenerated-locally\n" {
		t.Fatalf("plan.MergedFiles = %+v, want regenerated-locally", plan.MergedFiles)
	}
}

func TestSyncMergeRuleLWWResolvesBinaryAndTextConflicts(t *testing.T) {
	root := t.TempDir()
	cache, err := clientcache.New(filepath.Join(t.TempDir(), "cache"))
	if err != nil {
		t.Fatal(err)
	}
	r := Runner{}

	mergeYAML := []byte("version: 1\nmerge:\n  rules:\n    - paths: [\".agent/**\"]\n      merge: lww\n")
	cfgFile := putCachedSyncFile(t, cache, "/acme/app/.gitslice/config.yaml", "acme/app/.gitslice/config.yaml", mergeYAML)

	// Binary/opaque state file edited on both sides: merge: lww keeps local without conflict.
	baseBytes := []byte{0x00, 0x01, 0x02}
	remoteBytes := []byte{0x00, 0x09, 0x09}
	localBytes := []byte{0x00, 0x07, 0x07}
	baseFile := putCachedSyncFile(t, cache, "/acme/app/.agent/state.bin", "acme/app/.agent/state.bin", baseBytes)
	remoteFile := putCachedSyncFile(t, cache, "/acme/app/.agent/state.bin", "acme/app/.agent/state.bin", remoteBytes)
	localAbs := filepath.Join(root, "acme", "app", ".agent", "state.bin")
	if err := os.MkdirAll(filepath.Dir(localAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localAbs, localBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	base := BaseSnapshot{Files: map[string]BaseSnapshotFile{"/acme/app/.agent/state.bin": baseFile.BaseSnapshotFile}}
	current := map[string]workingFile{
		"/acme/app/.agent/state.bin": {
			BaseSnapshotFile: BaseSnapshotFile{
				Path:        "/acme/app/.agent/state.bin",
				RelPath:     "acme/app/.agent/state.bin",
				ContentHash: objectid.RawContentHash(localBytes),
				Mode:        0o100644,
				Size:        int64(len(localBytes)),
			},
			AbsPath: localAbs,
		},
	}
	remote := map[string]remoteWorkspaceFile{
		"/acme/app/.agent/state.bin":      remoteFile,
		"/acme/app/.gitslice/config.yaml": cfgFile,
	}

	plan := workspaceSyncPlan{
		LocalPaths: []string{"/acme/app/.agent/state.bin"},
		Conflicts:  []WorkspaceConflict{{Path: "/acme/app/.agent/state.bin"}},
	}
	if err := r.applyWorkspaceSyncMergeStrategyWithOptions(context.Background(), nil, cache, "c1", "c2", workspaceSyncMergeLine, false, base, current, remote, &plan); err != nil {
		t.Fatal(err)
	}
	if len(plan.Conflicts) != 0 {
		t.Fatalf("expected merge: lww to resolve binary conflict cleanly, got %+v", plan.Conflicts)
	}
	if len(plan.RemoteUpserts) != 0 || len(plan.MergedFiles) != 0 {
		t.Fatalf("expected merge: lww to keep local file intact, got upserts=%v merged=%v", plan.RemoteUpserts, plan.MergedFiles)
	}
}

package buildadapter

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gitslice.io/gitslice/build/graph"
	buildws "gitslice.io/gitslice/build/workspace"
	"gitslice.io/gitslice/cli/internal/workspace"
)

func TestGitsliceProviderPreservesModeAndEnforcesRacyStatGuard(t *testing.T) {
	ws := t.TempDir()
	scriptRel := "p/testdata/run.sh"
	scriptAbs := filepath.Join(ws, filepath.FromSlash(scriptRel))
	if err := os.MkdirAll(filepath.Dir(scriptAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	content1 := []byte("#!/bin/sh\nexit 0\n")
	if err := os.WriteFile(scriptAbs, content1, 0o755); err != nil {
		t.Fatal(err)
	}
	sum1 := sha256.Sum256(content1)
	hash1 := hex.EncodeToString(sum1[:])

	// Write .gs/base_snapshot.bin recording Mode=0o100755.
	if err := workspace.WriteBaseSnapshot(ws, workspace.BaseSnapshot{
		CommitID: "commit-abc",
		Files: map[string]workspace.BaseSnapshotFile{
			"/" + scriptRel: {
				Path:        "/" + scriptRel,
				RelPath:     scriptRel,
				ContentHash: hash1,
				Mode:        0o100755,
				Size:        int64(len(content1)),
			},
		},
	}); err != nil {
		t.Fatalf("WriteBaseSnapshot: %v", err)
	}

	// Write .gs/stat_cache.bin with a racy entry whose mtime == stat_cache mtime
	// (same-second same-size edit must NOT reuse stale cached hash).
	info, err := os.Stat(scriptAbs)
	if err != nil {
		t.Fatal(err)
	}
	workspace.WriteStatCache(ws, map[string]workspace.StatCacheEntry{
		scriptRel: {
			Size:        info.Size(),
			ModTimeNs:   info.ModTime().UnixNano(),
			Mode:        uint32(info.Mode().Perm()),
			ContentHash: hash1,
		},
	})
	scInfo, err := os.Stat(workspace.StatCachePath(ws))
	if err != nil {
		t.Fatal(err)
	}
	// Force same-size mutated file to have the EXACT mtime of stat_cache.bin (racy stat!).
	content2 := []byte("#!/bin/sh\nexit 1\n")
	if len(content2) != len(content1) {
		t.Fatalf("test setup: expected same size")
	}
	if err := os.WriteFile(scriptAbs, content2, 0o755); err != nil {
		t.Fatal(err)
	}
	// Set stat_cache entry's ModTimeNs to match scInfo.ModTime() (not strictly before writtenAt).
	workspace.WriteStatCache(ws, map[string]workspace.StatCacheEntry{
		scriptRel: {
			Size:        int64(len(content1)),
			ModTimeNs:   scInfo.ModTime().Add(5 * time.Second).UnixNano(),
			Mode:        0o755,
			ContentHash: hash1,
		},
	})
	futureMtime := scInfo.ModTime().Add(5 * time.Second)
	if err := os.Chtimes(scriptAbs, futureMtime, futureMtime); err != nil {
		t.Fatal(err)
	}

	prov := &GitsliceProvider{}
	meta, err := prov.LoadMetadata(ws)
	if err != nil {
		t.Fatalf("LoadMetadata: %v", err)
	}
	if !meta.DiffVerified || meta.BaseCommit != "commit-abc" {
		t.Fatalf("expected DiffVerified=true and BaseCommit=commit-abc, got %+v", meta)
	}
	if meta.BaseFiles[scriptRel].Mode != 0o100755 {
		t.Fatalf("expected BaseFile.Mode=0o100755 preserved, got %o", meta.BaseFiles[scriptRel].Mode)
	}
	if _, leakedRacy := meta.StatCache[scriptRel]; leakedRacy {
		t.Fatalf("racy stat_cache entry with mtime >= writtenAt must not be trusted")
	}

	// Verify mode-only chmod -x edit is detected as changed by CaptureSnapshot!
	if err := os.WriteFile(scriptAbs, content1, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scriptAbs, 0o644); err != nil {
		t.Fatal(err)
	}
	g := graph.NewGraph("demo")
	_ = g.AddTarget(&graph.Target{
		Address: "//demo/p:test",
		Kind:    graph.KindTest,
		Dir:     "p",
		Inputs:  []string{scriptRel},
	})
	snap, err := buildws.CaptureSnapshot(ws, g, nil, prov)
	if err != nil {
		t.Fatalf("CaptureSnapshot: %v", err)
	}
	foundChanged := false
	for _, p := range snap.ChangedPaths {
		if p == scriptRel {
			foundChanged = true
		}
	}
	if !foundChanged {
		t.Fatalf("chmod -x mode-only change must appear in ChangedPaths, got %+v", snap.ChangedPaths)
	}
}

func TestGitsliceProviderNativeSliceMetadataAndPinnedBuildEnv(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(ws, ".gs", "slice.json"), workspace.Config{
		Account:        "acme",
		Slice:          "acme/app",
		SliceID:        "slice_123",
		DefinitionHash: "defhash_abc",
		BaseCommitID:   "commit_999",
	}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteBaseSnapshot(ws, workspace.BaseSnapshot{
		CommitID: "commit_999",
		Files: map[string]workspace.BaseSnapshotFile{
			"/main.go": {Path: "/main.go", RelPath: "main.go", ContentHash: "deadbeef", Mode: 0o100644, Size: 10},
		},
	}); err != nil {
		t.Fatal(err)
	}

	meta, err := NewProvider(nil).LoadMetadata(ws)
	if err != nil {
		t.Fatalf("LoadMetadata: %v", err)
	}
	if !meta.NativeSlice || meta.SliceID != "slice_123" || meta.SliceDefinitionHash != "defhash_abc" || meta.BaseCommit != "commit_999" {
		t.Fatalf("unexpected native slice metadata: %+v", meta)
	}
	if meta.BaseTreeDigest == "" {
		t.Fatalf("expected non-empty deterministic BaseTreeDigest")
	}

	// Verify LoadPinnedBuildEnv reads tracked build env vars from .gitslice/config.yaml defaults.env
	// and filters out untracked/secret env vars.
	if err := os.MkdirAll(filepath.Join(ws, ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := `version: 2
defaults:
  env:
    GOFLAGS: "-mod=readonly -buildvcs=false -trimpath"
    CGO_ENABLED: "0"
    SECRET_API_KEY: "should-not-pass"
`
	if err := os.WriteFile(filepath.Join(ws, ".gitslice", "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	pinned := LoadPinnedBuildEnv(ws)
	if pinned["GOFLAGS"] != "-mod=readonly -buildvcs=false -trimpath" || pinned["CGO_ENABLED"] != "0" {
		t.Fatalf("expected pinned tracked build env vars, got %+v", pinned)
	}
	if _, leaked := pinned["SECRET_API_KEY"]; leaked {
		t.Fatalf("expected untracked SECRET_API_KEY to be filtered out, got %+v", pinned)
	}
}

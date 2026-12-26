package worktree

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/contracts/mergerules"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func TestUserErrorAndTranslation(t *testing.T) {
	err := UserError("outside_slice", "bad path", "use slice path")
	if !IsUserErrorCode(err, "outside_slice") {
		t.Fatalf("expected IsUserErrorCode(outside_slice)=true, got false")
	}
	if IsUserErrorCode(err, "other") {
		t.Fatalf("expected IsUserErrorCode(other)=false, got true")
	}
	type userCoded interface {
		UserError() (string, string, string)
	}
	coded, ok := err.(userCoded)
	if !ok {
		t.Fatalf("Error does not implement UserError() (string, string, string)")
	}
	code, msg, hint := coded.UserError()
	if code != "outside_slice" || msg != "bad path" || hint != "use slice path" {
		t.Fatalf("UserError() = (%q, %q, %q)", code, msg, hint)
	}

	if err := TranslateWorkspaceError(workspace.ErrNotInWorkspace); !IsUserErrorCode(err, "not_in_workspace") {
		t.Fatalf("TranslateWorkspaceError(ErrNotInWorkspace) = %v", err)
	}
	if err := EnsureNotReservedGsPath(".gs/slice.json"); !IsUserErrorCode(err, "reserved_path") {
		t.Fatalf("EnsureNotReservedGsPath(.gs/slice.json) = %v", err)
	}
}

func TestWorkspacePathsAndConfinement(t *testing.T) {
	ws := workspace.Config{
		Account:       "acme",
		Slice:         "app",
		IncludedPaths: []string{"/acme/app"},
	}
	if ref := WorkspaceRef(ws); ref.Id != "acme/app" {
		t.Fatalf("WorkspaceRef = %q, want acme/app", ref.Id)
	}
	got, err := InputToGlobalPath(ws, "src/main.go")
	if err != nil || got != "/acme/app/src/main.go" {
		t.Fatalf("InputToGlobalPath(src/main.go) = (%q, %v)", got, err)
	}
	rel, err := RelPath(ws, "/acme/app/src/main.go")
	if err != nil || rel != "acme/app/src/main.go" {
		t.Fatalf("RelPath = (%q, %v)", rel, err)
	}
	if _, err := InputToGlobalPath(ws, "/other/file.go"); !IsUserErrorCode(err, "outside_slice") {
		t.Fatalf("expected outside_slice error, got %v", err)
	}
	for _, bad := range []string{".gs", ".gs/slice.json", "sub/.gs/state.json"} {
		if _, err := RelativePathToGlobalPath(ws, bad); !IsUserErrorCode(err, "reserved_path") {
			t.Fatalf("RelativePathToGlobalPath(%q) = %v, want reserved_path", bad, err)
		}
	}

	root := t.TempDir()
	h := &Hydrator{Root: root, WS: workspace.Config{Account: "acme", Slice: "app", IncludedPaths: []string{"/"}}}
	if _, _, _, err := h.FileTarget(&corev1.TreeEntry{Path: "/.gs/slice.json", Mode: 0o100644}); !IsUserErrorCode(err, "reserved_path") {
		t.Fatalf("Hydrator.FileTarget(/.gs/slice.json) = %v, want reserved_path", err)
	}
}

func TestScanWalkAndOverlayParity(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	homeDir := t.TempDir()
	ws := workspace.Config{
		Account:       "acme",
		Slice:         "app",
		IncludedPaths: []string{"/acme/app"},
	}
	if err := os.MkdirAll(filepath.Join(wsDir, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(wsDir, ".gs", "slice.json"), ws, 0o644); err != nil {
		t.Fatal(err)
	}

	cache, err := clientcache.New(filepath.Join(homeDir, ".gitslice", "cache"))
	if err != nil {
		t.Fatal(err)
	}

	baseContent := []byte("package main\n")
	baseObj, err := cache.PutBytes(baseContent)
	if err != nil {
		t.Fatal(err)
	}
	delContent := []byte("remove me\n")
	delObj, err := cache.PutBytes(delContent)
	if err != nil {
		t.Fatal(err)
	}

	base := workspace.BaseSnapshot{
		CommitID: "c1",
		Files: map[string]workspace.BaseSnapshotFile{
			"/acme/app/main.go": {Path: "/acme/app/main.go", RelPath: "acme/app/main.go", ContentHash: baseObj.ContentHash, Mode: 0o100644, Size: int64(len(baseContent))},
			"/acme/app/old.txt": {Path: "/acme/app/old.txt", RelPath: "acme/app/old.txt", ContentHash: delObj.ContentHash, Mode: 0o100644, Size: int64(len(delContent))},
		},
	}
	if err := workspace.WriteBaseSnapshot(wsDir, base); err != nil {
		t.Fatal(err)
	}

	// Write modified main.go, new file, ignored .git/config, and leave old.txt deleted.
	writeDisk := func(rel, body string) {
		t.Helper()
		full := filepath.Join(wsDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeDisk("acme/app/main.go", "package main // updated\n")
	writeDisk("acme/app/new.txt", "hello\n")
	writeDisk(".git/config", "[core]\n")

	var stderr bytes.Buffer
	h := Host{Dir: wsDir, Home: homeDir, Stderr: &stderr}
	walkRes, err := WalkEditSource{Host: h, WS: ws}.Edits(ctx, base, 2)
	if err != nil {
		t.Fatalf("WalkEditSource.Edits: %v", err)
	}

	manifest, err := lazyfs.NewManifest("c1", []lazyfs.BaseEntry{
		{Path: "/acme/app/main.go", Kind: lazyfs.KindFile, Mode: 0o100644, Size: int64(len(baseContent)), ContentHash: baseObj.ContentHash},
		{Path: "/acme/app/old.txt", Kind: lazyfs.KindFile, Mode: 0o100644, Size: int64(len(delContent)), ContentHash: delObj.ContentHash},
	})
	if err != nil {
		t.Fatal(err)
	}
	layer, err := lazyfs.Open(t.TempDir(), manifest, CacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer layer.Close()
	if err := layer.WriteFile("/acme/app/main.go", []byte("package main // updated\n"), 0); err != nil {
		t.Fatal(err)
	}
	if err := layer.WriteFile("/acme/app/new.txt", []byte("hello\n"), 0); err != nil {
		t.Fatal(err)
	}
	if err := layer.Remove("/acme/app/old.txt"); err != nil {
		t.Fatal(err)
	}

	overlayRes, err := OverlayEditSource{FS: layer, WS: ws}.Edits(ctx, base, 0)
	if err != nil {
		t.Fatalf("OverlayEditSource.Edits: %v", err)
	}

	if len(walkRes.Edits) != 3 || len(overlayRes.Edits) != 3 {
		t.Fatalf("walk=%d overlay=%d edits, want 3 each", len(walkRes.Edits), len(overlayRes.Edits))
	}
	for i := range walkRes.Edits {
		w, o := walkRes.Edits[i], overlayRes.Edits[i]
		if w.Op != o.Op || w.Path != o.Path || w.ContentHash != o.ContentHash || w.Mode != o.Mode {
			t.Fatalf("edit[%d] mismatch: walk=%+v overlay=%+v", i, w, o)
		}
	}

	// Verify ReadWorkingFile reads regular files with confinement.
	gotBytes, err := ReadWorkingFile(walkRes.Files["/acme/app/main.go"], cache)
	if err != nil || string(gotBytes) != "package main // updated\n" {
		t.Fatalf("ReadWorkingFile = (%q, %v)", string(gotBytes), err)
	}
}

func TestApplyFileEditsToSnapshot(t *testing.T) {
	ws := workspace.Config{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}}
	base := workspace.BaseSnapshot{
		CommitID: "c1",
		Files: map[string]workspace.BaseSnapshotFile{
			"/acme/app/a.txt": {Path: "/acme/app/a.txt", RelPath: "acme/app/a.txt", ContentHash: "sha256:aaa", Mode: 0o100644},
		},
	}
	edits := []*corev1.FileEdit{
		{Op: "copy", OldPath: "/acme/app/a.txt", Path: "/acme/app/b.txt"},
		{Op: "rename", OldPath: "/acme/app/a.txt", Path: "/acme/app/c.txt"},
		{Op: "upsert", Path: "/acme/app/d.txt", ContentHash: "sha256:ddd", Mode: 0o100755},
		{Op: "delete", Path: "/acme/app/b.txt"},
	}
	if err := ApplyFileEditsToSnapshot(ws, &base, edits); err != nil {
		t.Fatalf("ApplyFileEditsToSnapshot: %v", err)
	}
	if _, ok := base.Files["/acme/app/a.txt"]; ok {
		t.Fatal("a.txt should be renamed away")
	}
	if _, ok := base.Files["/acme/app/b.txt"]; ok {
		t.Fatal("b.txt should be deleted")
	}
	if base.Files["/acme/app/c.txt"].ContentHash != "sha256:aaa" {
		t.Fatalf("c.txt = %+v", base.Files["/acme/app/c.txt"])
	}
	if base.Files["/acme/app/d.txt"].Mode != 0o100755 {
		t.Fatalf("d.txt = %+v", base.Files["/acme/app/d.txt"])
	}
}

func TestConflictsAndMergeRules(t *testing.T) {
	root := t.TempDir()
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := workspace.Config{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}}

	baseBytes := []byte("line1\n")
	localBytes := []byte("line1\nlocal\n")
	remoteBytes := []byte("line1\nremote\n")
	baseObj, _ := cache.PutBytes(baseBytes)
	remoteObj, _ := cache.PutBytes(remoteBytes)

	localAbs := filepath.Join(root, "acme", "app", "notes.txt")
	if err := os.MkdirAll(filepath.Dir(localAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localAbs, localBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	baseSnap := workspace.BaseSnapshot{
		CommitID: "c1",
		Files: map[string]workspace.BaseSnapshotFile{
			"/acme/app/notes.txt": {Path: "/acme/app/notes.txt", RelPath: "acme/app/notes.txt", ContentHash: baseObj.ContentHash, Mode: 0o100644},
		},
	}
	current := map[string]WorkingFile{
		"/acme/app/notes.txt": {
			BaseSnapshotFile: workspace.BaseSnapshotFile{Path: "/acme/app/notes.txt", RelPath: "acme/app/notes.txt", ContentHash: objectid.RawContentHash(localBytes), Mode: 0o100644},
			AbsPath:          localAbs,
		},
	}
	remote := map[string]RemoteFile{
		"/acme/app/notes.txt": {
			BaseSnapshotFile: workspace.BaseSnapshotFile{Path: "/acme/app/notes.txt", RelPath: "acme/app/notes.txt", ContentHash: remoteObj.ContentHash, Mode: 0o100644},
		},
	}

	conflict := NewConflict("c1", "c2", "/acme/app/notes.txt", baseSnap.Files["/acme/app/notes.txt"], true, current["/acme/app/notes.txt"].BaseSnapshotFile, true, remote["/acme/app/notes.txt"].BaseSnapshotFile, true)
	if conflict.ConflictClass != "content" {
		t.Fatalf("ConflictClass = %q, want content", conflict.ConflictClass)
	}
	roundTrip := ConflictsFromProto(ConflictsToProto([]workspace.Conflict{conflict}))
	if !reflect.DeepEqual(roundTrip, []workspace.Conflict{conflict}) {
		t.Fatalf("proto round-trip mismatch: %+v != %+v", roundTrip, conflict)
	}

	// Union merge rule resolves cleanly.
	plan := SyncPlan{LocalPaths: []string{"/acme/app/notes.txt"}}
	resolved, err := ApplyMatchedSyncMergeRule(
		context.Background(),
		nil,
		cache,
		"c1",
		"c2",
		baseSnap,
		current,
		remote,
		conflict,
		mergerules.MatchedRule{Rule: mergerules.Rule{Strategy: mergerules.Union, Recheck: []string{"lint"}}},
		&plan,
	)
	if err != nil || !resolved {
		t.Fatalf("ApplyMatchedSyncMergeRule(union) = (%v, %v)", resolved, err)
	}
	if len(plan.MergedFiles) != 1 || !reflect.DeepEqual(plan.RecheckChecks, []string{"lint"}) {
		t.Fatalf("unexpected union plan: %+v", plan)
	}

	// Materialize conflict markers and detect unresolved conflict.
	if err := MaterializeConflict(context.Background(), nil, cache, root, ws, "c1", "c2", baseSnap, current, remote, conflict); err != nil {
		t.Fatalf("MaterializeConflict: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(root, ".gs", "slice.json"), ws, 0o644); err != nil {
		t.Fatal(err)
	}
	unresolved, err := UnresolvedConflictPaths(Host{Dir: root}, ws, workspace.ConflictState{Conflicts: []workspace.Conflict{conflict}})
	if err != nil || !reflect.DeepEqual(unresolved, []string{"/acme/app/notes.txt"}) {
		t.Fatalf("UnresolvedConflictPaths = (%v, %v)", unresolved, err)
	}
}

func TestAncestorGuidesAndAgentSetup(t *testing.T) {
	dirs := AncestorGuideDirs([]string{"/acme/payments/checkout"})
	wantDirs := []string{"/", "/acme", "/acme/payments"}
	if !reflect.DeepEqual(dirs, wantDirs) {
		t.Fatalf("AncestorGuideDirs = %v, want %v", dirs, wantDirs)
	}
	if got := AncestorGuideDirs([]string{"/gitslice"}); got != nil {
		t.Fatalf("single-segment slice ancestors = %v, want nil", got)
	}

	wsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wsDir, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(wsDir, ".gs", "slice.json"), workspace.Config{
		Account:       "acme",
		Slice:         "payments",
		IncludedPaths: []string{"/acme/payments"},
	}, 0o644); err != nil {
		t.Fatal(err)
	}
	ancFile := filepath.Join(wsDir, ".gs", AncestorGuidesDirName, "acme", "AGENTS.md")
	if err := WriteReadOnlyGuideFile(ancFile, []byte("# Guide\n")); err != nil {
		t.Fatal(err)
	}

	cfgDir := filepath.Join(wsDir, "acme", "payments", ".gitslice")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte("version: 1\nagent:\n  ignore:\n    - \"dist/**\"\n  mcp: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := RunAgentSetup(Host{Dir: wsDir}, AgentSetupParams{DryRun: true})
	if err != nil {
		t.Fatalf("RunAgentSetup(dry-run): %v", err)
	}
	if !out.DryRun || out.SettingsAction != "would_create" {
		t.Fatalf("unexpected dry-run output: %+v", out)
	}
	if !reflect.DeepEqual(out.AncestorGuides, []string{".gs/ancestor-guides/acme/AGENTS.md"}) {
		t.Fatalf("AncestorGuides = %v", out.AncestorGuides)
	}
	var txt bytes.Buffer
	FormatAgentSetupText(&txt, out)
	if !strings.Contains(txt.String(), "[dry-run] agent harness setup") {
		t.Fatalf("unexpected formatted text: %s", txt.String())
	}

	out, err = RunAgentSetup(Host{Dir: wsDir}, AgentSetupParams{})
	if err != nil {
		t.Fatalf("RunAgentSetup: %v", err)
	}
	if out.SettingsAction != "created" {
		t.Fatalf("SettingsAction = %q, want created", out.SettingsAction)
	}
	raw, err := os.ReadFile(filepath.Join(wsDir, "acme", "payments", ".claude", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["enableAllProjectMcpServers"] != true {
		t.Fatalf("expected enableAllProjectMcpServers=true, got %#v", decoded)
	}
}

type fakePaginatedRepo struct {
	corev1.RepositoryServiceClient
	pages map[string]*corev1.ListDirectoryResponse
}

func (f *fakePaginatedRepo) ListDirectory(_ context.Context, req *corev1.ListDirectoryRequest, _ ...grpc.CallOption) (*corev1.ListDirectoryResponse, error) {
	return f.pages[req.Cursor], nil
}

func (f *fakePaginatedRepo) Checkout(_ context.Context, _ *corev1.CheckoutRequest, _ ...grpc.CallOption) (corev1.RepositoryService_CheckoutClient, error) {
	return nil, grpcstatus.Error(codes.Unimplemented, "unimplemented in fakePaginatedRepo")
}

func TestListDirectoryPages(t *testing.T) {
	repo := &fakePaginatedRepo{
		pages: map[string]*corev1.ListDirectoryResponse{
			"": {
				Entries:    []*corev1.TreeEntry{{Path: "/acme/app/a.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, ContentHash: "sha256:a"}},
				NextCursor: "p2",
				Recursive:  true,
			},
			"p2": {
				Entries:   []*corev1.TreeEntry{{Path: "/acme/app/b.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, ContentHash: "sha256:b"}},
				Recursive: true,
			},
		},
	}
	ws := workspace.Config{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}}
	files, err := RemoteWorkspaceFiles(context.Background(), repo, ws, "c1")
	if err != nil {
		t.Fatalf("RemoteWorkspaceFiles: %v", err)
	}
	if len(files) != 2 || files["/acme/app/b.go"].RelPath != "acme/app/b.go" {
		t.Fatalf("unexpected RemoteWorkspaceFiles: %+v", files)
	}
}

func TestResolveStackPathPatchsetsFollowsLandedAncestorChain(t *testing.T) {
	c1Edit := &corev1.FileEdit{Op: "upsert", Path: "/acme/app/step1.go", ContentHash: "sha256:111", Mode: 0o100644}
	c2Edit := &corev1.FileEdit{Op: "upsert", Path: "/acme/app/step2.go", ContentHash: "sha256:222", Mode: 0o100644}
	ps1 := &corev1.Patchset{Id: "ps_c1_1", BaseKind: "commit", BaseCommitId: "sha256:m0", FileEdits: []*corev1.FileEdit{c1Edit}}
	ps2 := &corev1.Patchset{Id: "ps_c2_1", BaseKind: "patchset", BaseCommitId: "sha256:m0", BasePatchsetId: "ps_c1_1", FileEdits: []*corev1.FileEdit{c2Edit}}

	c1 := &corev1.Changeset{Id: "c1", Status: "submitted", CurrentPatchsetId: "ps_c1_1", Patchsets: []*corev1.Patchset{ps1}}
	c2 := &corev1.Changeset{Id: "c2", Status: "draft", ParentChangesetId: "", CurrentPatchsetId: "ps_c2_1", Patchsets: []*corev1.Patchset{ps2}}
	stack := &corev1.ChangesetStack{
		Id:           "stk_1",
		BaseCommitId: "sha256:m1", // advanced ahead of workspace base m0 after c1 landed
		Entries: []*corev1.ChangesetStackEntry{
			{ChangesetId: "c1", Changeset: c1},
			{ChangesetId: "c2", ParentChangesetId: "", Changeset: c2},
		},
	}

	// Child c3 builds on c2: resolving path through c2 from workspace base m0
	// must follow ps_c2_1 -> ps_c1_1 -> m0 and return both patchsets in order.
	got, err := ResolveStackPathPatchsets(context.Background(), Host{}, nil, workspace.UserConfig{}, "sha256:m0", stack, "c2")
	if err != nil {
		t.Fatalf("ResolveStackPathPatchsets(m0 -> c2): %v", err)
	}
	if len(got) != 2 || got[0].Id != "ps_c1_1" || got[1].Id != "ps_c2_1" {
		t.Fatalf("got patchsets = %+v, want [ps_c1_1 ps_c2_1]", got)
	}

	// Promoted root c2: ResolveLandedParentEdits must return c1's edits.
	landedEdits, hasLanded, err := ResolveLandedParentEdits(context.Background(), Host{}, nil, workspace.UserConfig{}, "sha256:m0", stack, c2)
	if err != nil || !hasLanded {
		t.Fatalf("ResolveLandedParentEdits = (%v, %v, %v), want hasLanded=true", landedEdits, hasLanded, err)
	}
	if len(landedEdits) != 1 || landedEdits[0].Path != "/acme/app/step1.go" {
		t.Fatalf("landedEdits = %+v, want [/acme/app/step1.go]", landedEdits)
	}

	// Genuine unrelated mismatch: once c2 is already restacked onto m2, m0 must
	// still fail with workspace_base_mismatch instead of guessing.
	ps2Restacked := &corev1.Patchset{Id: "ps_c2_2", BaseKind: "commit", BaseCommitId: "sha256:m2", FileEdits: []*corev1.FileEdit{c2Edit}}
	c2Restacked := &corev1.Changeset{Id: "c2", Status: "draft", ParentChangesetId: "", CurrentPatchsetId: "ps_c2_2", Patchsets: []*corev1.Patchset{ps2, ps2Restacked}}
	restackedStack := &corev1.ChangesetStack{
		Id:           "stk_1",
		BaseCommitId: "sha256:m2",
		Entries: []*corev1.ChangesetStackEntry{
			{ChangesetId: "c1", Changeset: c1},
			{ChangesetId: "c2", ParentChangesetId: "", Changeset: c2Restacked},
		},
	}
	if _, err := ResolveStackPathPatchsets(context.Background(), Host{}, nil, workspace.UserConfig{}, "sha256:m0", restackedStack, "c2"); !IsUserErrorCode(err, "workspace_base_mismatch") {
		t.Fatalf("expected workspace_base_mismatch for already-restacked base, got %v", err)
	}
	if _, hasLanded, err := ResolveLandedParentEdits(context.Background(), Host{}, nil, workspace.UserConfig{}, "sha256:m0", restackedStack, c2Restacked); err != nil || hasLanded {
		t.Fatalf("expected hasLanded=false for already-restacked root, got (%v, %v)", hasLanded, err)
	}
}

func TestEffectiveWorkspaceEditsAndComposeLazy(t *testing.T) {
	ws := workspace.Config{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}}
	localBase := workspace.BaseSnapshot{
		CommitID: "sha256:base0",
		Files: map[string]workspace.BaseSnapshotFile{
			"/acme/app/a.go":   {Path: "/acme/app/a.go", RelPath: "acme/app/a.go", ContentHash: "sha256:a0", Mode: 0o100644},
			"/acme/app/old.go": {Path: "/acme/app/old.go", RelPath: "acme/app/old.go", ContentHash: "sha256:old0", Mode: 0o100644},
		},
	}
	parentEffective := workspace.BaseSnapshot{
		CommitID: "sha256:base0",
		Files: map[string]workspace.BaseSnapshotFile{
			"/acme/app/a.go":   {Path: "/acme/app/a.go", RelPath: "acme/app/a.go", ContentHash: "sha256:a1", Mode: 0o100644},
			"/acme/app/old.go": {Path: "/acme/app/old.go", RelPath: "acme/app/old.go", ContentHash: "sha256:old0", Mode: 0o100644},
			"/acme/app/p.go":   {Path: "/acme/app/p.go", RelPath: "acme/app/p.go", ContentHash: "sha256:p1", Mode: 0o100644},
		},
	}
	delta := []*corev1.FileEdit{
		// Revert a.go back to base0 — should disappear from cumulative edits!
		{Op: "upsert", Path: "/acme/app/a.go", ContentHash: "sha256:a0", Mode: 0o100644},
		// Delete old.go
		{Op: "delete", Path: "/acme/app/old.go"},
		// Add child file c.go
		{Op: "upsert", Path: "/acme/app/c.go", ContentHash: "sha256:c1", Mode: 0o100644},
	}

	got, err := EffectiveWorkspaceEdits(ws, localBase, parentEffective, delta)
	if err != nil {
		t.Fatalf("EffectiveWorkspaceEdits: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("EffectiveWorkspaceEdits len = %d, want 3: %+v", len(got), got)
	}
	if got[0].Path != "/acme/app/c.go" || got[0].Op != "upsert" || got[0].ContentHash != "sha256:c1" {
		t.Fatalf("got[0] = %+v", got[0])
	}
	if got[1].Path != "/acme/app/old.go" || got[1].Op != "delete" {
		t.Fatalf("got[1] = %+v", got[1])
	}
	if got[2].Path != "/acme/app/p.go" || got[2].Op != "upsert" || got[2].ContentHash != "sha256:p1" {
		t.Fatalf("got[2] = %+v", got[2])
	}

	// Verify ComposeLazyEffectiveEdits produces the exact same cumulative edits.
	manifest, err := lazyfs.NewManifest("sha256:base0", []lazyfs.BaseEntry{
		{Path: "/acme/app/a.go", Kind: lazyfs.KindFile, Mode: 0o100644, ContentHash: "sha256:a0"},
		{Path: "/acme/app/old.go", Kind: lazyfs.KindFile, Mode: 0o100644, ContentHash: "sha256:old0"},
	})
	if err != nil {
		t.Fatalf("lazyfs.NewManifest: %v", err)
	}
	ancestorEdits := []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/app/a.go", ContentHash: "sha256:a1", Mode: 0o100644},
		{Op: "upsert", Path: "/acme/app/p.go", ContentHash: "sha256:p1", Mode: 0o100644},
	}
	gotLazy, err := ComposeLazyEffectiveEdits(ws, manifest, ancestorEdits, delta)
	if err != nil {
		t.Fatalf("ComposeLazyEffectiveEdits: %v", err)
	}
	if len(gotLazy) != len(got) {
		t.Fatalf("ComposeLazyEffectiveEdits len = %d, want %d: %+v", len(gotLazy), len(got), gotLazy)
	}
	for i := range got {
		if gotLazy[i].Op != got[i].Op || gotLazy[i].Path != got[i].Path || gotLazy[i].ContentHash != got[i].ContentHash {
			t.Fatalf("lazy edit[%d] = %+v, want %+v", i, gotLazy[i], got[i])
		}
	}
}

func TestFlatWorkspacePathsAndScanGotchas(t *testing.T) {
	ws := workspace.Config{
		Account:       "acme",
		Slice:         "app",
		IncludedPaths: []string{"/acme/app"},
		Layout:        workspace.LayoutFlat,
		RootPrefix:    "/acme/app",
	}

	// Gotcha #1: a subdir named after the account ("acme/") inside a flat slice
	// must unconditionally prepend RootPrefix instead of matching account prefix.
	got, err := RelativePathToGlobalPath(ws, "acme/sub.go")
	if err != nil || got != "/acme/app/acme/sub.go" {
		t.Fatalf("RelativePathToGlobalPath(acme/sub.go) = (%q, %v), want (/acme/app/acme/sub.go, nil)", got, err)
	}
	got, err = InputToGlobalPath(ws, "src/main.go")
	if err != nil || got != "/acme/app/src/main.go" {
		t.Fatalf("InputToGlobalPath(src/main.go) = (%q, %v), want (/acme/app/src/main.go, nil)", got, err)
	}
	got, err = InputToGlobalPath(ws, "/acme/app/src/main.go")
	if err != nil || got != "/acme/app/src/main.go" {
		t.Fatalf("InputToGlobalPath(/acme/app/src/main.go) = (%q, %v), want (/acme/app/src/main.go, nil)", got, err)
	}
	if _, err := RelativePathToGlobalPath(ws, "../escape.go"); !IsUserErrorCode(err, "outside_slice") {
		t.Fatalf("RelativePathToGlobalPath(../escape.go) = %v, want outside_slice", err)
	}

	// Gotcha #2: top-level .gitslice/config.yaml must NOT be skipped in flat workspaces.
	if ShouldSkip(".gitslice", nil) || ShouldSkip(".gitslice/config.yaml", nil) {
		t.Fatal("ShouldSkip must not skip .gitslice in flat workspaces")
	}
	if !ShouldSkip(".gs", nil) || !ShouldSkip(".git", nil) {
		t.Fatal("ShouldSkip must still skip .gs and .git")
	}

	wsDir := t.TempDir()
	homeDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wsDir, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(wsDir, ".gs", "slice.json"), ws, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsDir, ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".gitslice", "config.yaml"), []byte("version: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsDir, "acme"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "acme", "sub.go"), []byte("package acme\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	h := Host{Dir: wsDir, Home: homeDir}
	files, err := ScanFiles(h, ws)
	if err != nil {
		t.Fatalf("ScanFiles flat: %v", err)
	}
	if f, ok := files["/acme/app/.gitslice/config.yaml"]; !ok || f.RelPath != ".gitslice/config.yaml" {
		t.Fatalf("expected .gitslice/config.yaml scanned at /acme/app/.gitslice/config.yaml, got %+v", files)
	}
	if f, ok := files["/acme/app/acme/sub.go"]; !ok || f.RelPath != "acme/sub.go" {
		t.Fatalf("expected acme/sub.go scanned at /acme/app/acme/sub.go, got %+v", files)
	}

	// MakeDirectory on the flat root must be a no-op.
	writer, err := workspace.NewConfinedWriter(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	hyd := &Hydrator{Root: wsDir, WS: ws, writer: writer}
	if err := hyd.MakeDirectory("/acme/app"); err != nil {
		t.Fatalf("MakeDirectory(/acme/app) on flat workspace failed: %v", err)
	}
}

func TestAgentSetupUnifiedConfigAndFlatWorkspace(t *testing.T) {
	wsDir := t.TempDir()
	ws := workspace.Config{
		Account:       "acme",
		Slice:         "app",
		IncludedPaths: []string{"/acme/app"},
		Layout:        workspace.LayoutFlat,
		RootPrefix:    "/acme/app",
	}
	if err := os.MkdirAll(filepath.Join(wsDir, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(wsDir, ".gs", "slice.json"), ws, 0o644); err != nil {
		t.Fatal(err)
	}
	cfgDir := filepath.Join(wsDir, ".gitslice")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Legacy agent.yaml exists, plus unified config.yaml with agent section -> unified wins.
	if err := os.WriteFile(filepath.Join(cfgDir, "agent.yaml"), []byte("version: 1\nguides:\n  - legacy.md\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte("version: 1\nagent:\n  guides:\n    - unified.md\n  ignore:\n    - \"dist/**\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	h := Host{Dir: wsDir}
	out, err := RunAgentSetup(h, AgentSetupParams{DryRun: true})
	if err != nil {
		t.Fatalf("RunAgentSetup unified: %v", err)
	}
	if out.ConfigPath != ".gitslice/config.yaml" {
		t.Fatalf("ConfigPath = %q, want .gitslice/config.yaml", out.ConfigPath)
	}
	if !reflect.DeepEqual(out.Guides, []string{"unified.md"}) {
		t.Fatalf("Guides = %v, want [unified.md]", out.Guides)
	}

	// If config.yaml has no agent section, legacy agent.yaml is ignored.
	if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte("version: 1\nmerge:\n  rules: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := RunAgentSetup(h, AgentSetupParams{DryRun: true}); err == nil {
		t.Fatalf("expected legacy agent.yaml to be ignored when config.yaml has no agent section")
	}
}

func TestLookupSyncMergeRuleUnifiedConfig(t *testing.T) {
	cache, err := clientcache.New(filepath.Join(t.TempDir(), "cache"))
	if err != nil {
		t.Fatal(err)
	}
	unifiedYAML := []byte("version: 1\nmerge:\n  rules:\n    - paths: [\"go.sum\"]\n      merge: union\n")
	obj, err := cache.PutBytes(unifiedYAML)
	if err != nil {
		t.Fatal(err)
	}
	remote := map[string]RemoteFile{
		"/acme/app/.gitslice/config.yaml": {
			BaseSnapshotFile: workspace.BaseSnapshotFile{
				Path:        "/acme/app/.gitslice/config.yaml",
				RelPath:     ".gitslice/config.yaml",
				ContentHash: obj.ContentHash,
				Mode:        0o100644,
				Size:        int64(len(unifiedYAML)),
			},
		},
	}
	matched, ok, err := LookupSyncMergeRule(context.Background(), nil, cache, "commit-1", remote, "/acme/app/go.sum")
	if err != nil || !ok {
		t.Fatalf("LookupSyncMergeRule = (%+v, %v, %v), want matched", matched, ok, err)
	}
	if matched.Rule.Strategy != mergerules.Union {
		t.Fatalf("strategy = %q, want union", matched.Rule.Strategy)
	}
}

func TestFindConflictMarkerLines(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		want []int
	}{
		{
			name: "standard 2-way git conflict block",
			data: []byte("package main\n\n<<<<<<< HEAD\nvar x = 1\n=======\nvar x = 2\n>>>>>>> feature\n"),
			want: []int{3},
		},
		{
			name: "3-way diff3 gitslice conflict block",
			data: []byte("line 1\n<<<<<<< gitslice local\nlocal\n||||||| gitslice base\nbase\n=======\nremote\n>>>>>>> gitslice remote\n"),
			want: []int{2},
		},
		{
			name: "bare markers with CRLF line endings",
			data: []byte("a\r\n<<<<<<<\r\nours\r\n=======\r\ntheirs\r\n>>>>>>>\r\n"),
			want: []int{2},
		},
		{
			name: "multiple blocks in one file",
			data: []byte("<<<<<<< a\n1\n=======\n2\n>>>>>>> b\nmiddle\n<<<<<<< c\n3\n=======\n4\n>>>>>>> d\n"),
			want: []int{1, 7},
		},
		{
			name: "markdown setext heading underline not rejected",
			data: []byte("Heading\n=======\n\nParagraph\n=======\n"),
			want: nil,
		},
		{
			name: "single opening marker string literal in go file not rejected",
			data: []byte("package test\n\nvar s = \"<<<<<<< HEAD\"\nvar sep = \"=======\"\nvar end = \">>>>>>> main\"\n"),
			want: nil,
		},
		{
			name: "single opening marker at column 0 in markdown doc not rejected",
			data: []byte("# Docs\n\n<<<<<<< HEAD\nThis doc explains only the start marker.\n"),
			want: nil,
		},
		{
			name: "incomplete opening and separator without closing marker not rejected",
			data: []byte("<<<<<<< HEAD\nours\n=======\nno closing marker\n"),
			want: nil,
		},
		{
			name: "binary file with NUL bytes not rejected",
			data: []byte("\x00\x01<<<<<<< HEAD\nours\n=======\ntheirs\n>>>>>>> main\n"),
			want: nil,
		},
		{
			name: "clean text file accepted",
			data: []byte("package main\n\nfunc main() {}\n"),
			want: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FindConflictMarkerLines(tc.data)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("FindConflictMarkerLines = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCheckEditsConflictMarkersAndSnapshotGuard(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	homeDir := t.TempDir()
	ws := workspace.Config{
		Account:       "acme",
		Slice:         "app",
		IncludedPaths: []string{"/acme/app"},
	}
	if err := os.MkdirAll(filepath.Join(wsDir, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(wsDir, ".gs", "slice.json"), ws, 0o644); err != nil {
		t.Fatal(err)
	}
	base := workspace.BaseSnapshot{CommitID: "c1", Files: map[string]workspace.BaseSnapshotFile{}}
	if err := workspace.WriteBaseSnapshot(wsDir, base); err != nil {
		t.Fatal(err)
	}

	writeFile := func(rel string, body []byte) {
		t.Helper()
		full := filepath.Join(wsDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, body, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Clean files, markdown heading underlines, single literals, and binary files must pass.
	writeFile("acme/app/README.md", []byte("Title\n=======\n\n<<<<<<< example only\n"))
	writeFile("acme/app/literal.go", []byte("package app\nconst m = \"<<<<<<<\"\n"))
	writeFile("acme/app/data.bin", []byte("bin\x00\n<<<<<<< HEAD\na\n=======\nb\n>>>>>>> main\n"))
	writeFile("acme/app/clean.go", []byte("package app\n"))

	h := Host{Dir: wsDir, Home: homeDir}
	found, err := WalkEditSource{Host: h, WS: ws}.Edits(ctx, base, 2)
	if err != nil {
		t.Fatalf("WalkEditSource.Edits: %v", err)
	}
	if err := CheckEditsConflictMarkers(h, ws, found); err != nil {
		t.Fatalf("expected clean/safe edits to pass, got %v", err)
	}

	// Add a file with a real conflict block on line 3.
	writeFile("acme/app/broken.go", []byte("package app\n\n<<<<<<< HEAD\nvar a = 1\n=======\nvar a = 2\n>>>>>>> main\n"))

	// SnapshotEditsFromSourceWithStats with upload=true must fail with conflict_markers
	// BEFORE checking conn == nil or uploading any blobs.
	_, _, err = SnapshotEditsFromSourceWithStats(ctx, h, nil, workspace.UserConfig{}, ws, WalkEditSource{Host: h, WS: ws}, base, true, 2, 2, nil)
	if !IsUserErrorCode(err, "conflict_markers") {
		t.Fatalf("expected conflict_markers error before upload, got %v", err)
	}
	if !strings.Contains(err.Error(), "acme/app/broken.go") || !strings.Contains(err.Error(), "line 3") {
		t.Fatalf("expected file path and line number in error, got %q", err.Error())
	}

	// With upload=false (e.g. gs status / gs diff), scanning must NOT fail.
	if _, _, err := SnapshotEditsFromSourceWithStats(ctx, h, nil, workspace.UserConfig{}, ws, WalkEditSource{Host: h, WS: ws}, base, false, 2, 2, nil); err != nil {
		t.Fatalf("expected upload=false to skip conflict marker guard, got %v", err)
	}

	// With AllowConflictMarkers=true, the conflict guard is bypassed (so it proceeds to conn check).
	hAllow := h
	hAllow.AllowConflictMarkers = true
	_, _, err = SnapshotEditsFromSourceWithStats(ctx, hAllow, nil, workspace.UserConfig{}, ws, WalkEditSource{Host: hAllow, WS: ws}, base, true, 2, 2, nil)
	if IsUserErrorCode(err, "conflict_markers") {
		t.Fatalf("expected AllowConflictMarkers=true to bypass conflict guard, got %v", err)
	}
}

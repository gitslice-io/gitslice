package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	wsmeta "gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/cli/mountd"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type stubApp struct {
	stdout bytes.Buffer
	stderr bytes.Buffer
	cwd    string
	home   string
	ws     wsmeta.Config
	wsErr  error
}

func (a *stubApp) Stdin() io.Reader                           { return strings.NewReader("") }
func (a *stubApp) Stdout() io.Writer                          { return &a.stdout }
func (a *stubApp) Stderr() io.Writer                          { return &a.stderr }
func (a *stubApp) Cwd() string                                { return a.cwd }
func (a *stubApp) HomeDir() string                            { return a.home }
func (a *stubApp) UserConfigPath() string                     { return filepath.Join(a.home, ".gitslice", "config.json") }
func (a *stubApp) Version() string                            { return "test" }
func (a *stubApp) Getenv(string) string                       { return "" }
func (a *stubApp) ColorEnabled(clibase.Options) bool          { return false }
func (a *stubApp) ReadUserConfig() (wsmeta.UserConfig, error) { return wsmeta.UserConfig{}, nil }
func (a *stubApp) ReadPartialUserConfig() (wsmeta.UserConfig, error) {
	return wsmeta.UserConfig{}, nil
}
func (a *stubApp) WriteUserConfig(wsmeta.UserConfig) error     { return nil }
func (a *stubApp) ReadWorkspaceConfig() (wsmeta.Config, error) { return a.ws, a.wsErr }
func (a *stubApp) ResolveCommitLogPath(raw string) (string, error) {
	return raw, nil
}
func (a *stubApp) WithSession(context.Context, func(clibase.Session) error) error { return nil }
func (a *stubApp) DialServer(context.Context, string) (*grpc.ClientConn, error)   { return nil, nil }
func (a *stubApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return clibase.WriteJSONOutput(&a.stdout, opts, v)
}

func TestParseInitPositionalArgs(t *testing.T) {
	cases := []struct {
		name      string
		args      []string
		changeset string
		wantSlice string
		wantDir   string
		wantErr   bool
	}{
		{name: "no args no changeset", args: nil, wantErr: true},
		{name: "no args with changeset", args: nil, changeset: "cs_123", wantSlice: "", wantDir: ""},
		{name: "slice only", args: []string{"acme:app"}, wantSlice: "acme:app", wantDir: ""},
		{name: "slice and dir", args: []string{"acme:app", "./work"}, wantSlice: "acme:app", wantDir: "./work"},
		{name: "changeset and explicit dot dir", args: []string{"."}, changeset: "cs_123", wantSlice: "", wantDir: "."},
		{name: "changeset and relative dot dir", args: []string{"./sub"}, changeset: "cs_123", wantSlice: "", wantDir: "./sub"},
		{name: "changeset and slice", args: []string{"acme:app"}, changeset: "cs_123", wantSlice: "acme:app", wantDir: ""},
		{name: "too many args", args: []string{"a", "b", "c"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sliceArg, dirArg, err := ParseInitPositionalArgs(tc.args, tc.changeset)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got slice=%q dir=%q", sliceArg, dirArg)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if sliceArg != tc.wantSlice || dirArg != tc.wantDir {
				t.Fatalf("got (%q, %q), want (%q, %q)", sliceArg, dirArg, tc.wantSlice, tc.wantDir)
			}
		})
	}
}

func TestPrepareInitDirAndFilesLocation(t *testing.T) {
	base := t.TempDir()
	created, err := PrepareInitDir(base, "fresh")
	if err != nil {
		t.Fatalf("PrepareInitDir(fresh): %v", err)
	}
	if created != filepath.Join(base, "fresh") {
		t.Fatalf("got %q, want %q", created, filepath.Join(base, "fresh"))
	}
	if err := os.WriteFile(filepath.Join(created, "file.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareInitDir(base, "fresh"); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("expected invalid_args on non-empty dir, got %v", err)
	}

	if got := FilesLocation([]string{"/acme/app"}); got != "./acme/app" {
		t.Fatalf("FilesLocation single: got %q, want ./acme/app", got)
	}
	if got := FilesLocation([]string{"/"}); got != "" {
		t.Fatalf("FilesLocation root: got %q, want empty", got)
	}
	if got := FilesLocation([]string{"/a", "/b"}); got != "" {
		t.Fatalf("FilesLocation multi: got %q, want empty", got)
	}
}

func TestRequireEmptyInitDir(t *testing.T) {
	emptyDir := t.TempDir()
	app := &stubApp{cwd: emptyDir}
	if err := RequireEmptyInitDir(app); err != nil {
		t.Fatalf("expected empty dir to pass, got %v", err)
	}

	nonEmpty := t.TempDir()
	if err := os.WriteFile(filepath.Join(nonEmpty, "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RequireEmptyInitDir(&stubApp{cwd: nonEmpty}); !clibase.IsUserErrorCode(err, "workspace_not_empty") {
		t.Fatalf("expected workspace_not_empty, got %v", err)
	}

	wsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wsDir, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := wsmeta.WriteJSONFile(filepath.Join(wsDir, ".gs", "slice.json"), wsmeta.Config{Account: "a", Slice: "s"}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RequireEmptyInitDir(&stubApp{cwd: wsDir}); !clibase.IsUserErrorCode(err, "already_in_workspace") {
		t.Fatalf("expected already_in_workspace, got %v", err)
	}
}

func TestNormalizeSyncMergeStrategyAndConflictsError(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
		ok   bool
	}{
		{"", DefaultSyncMergeStrategy, true},
		{"  LINE ", SyncMergeLine, true},
		{"manual", SyncMergeManual, true},
		{"ours", SyncMergeOurs, true},
		{"theirs", SyncMergeTheirs, true},
		{"bogus", "", false},
	} {
		got, err := NormalizeSyncMergeStrategy(tc.in)
		if tc.ok && (err != nil || got != tc.want) {
			t.Fatalf("NormalizeSyncMergeStrategy(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
		if !tc.ok && !clibase.IsUserErrorCode(err, "invalid_args") {
			t.Fatalf("NormalizeSyncMergeStrategy(%q) err = %v, want invalid_args", tc.in, err)
		}
	}

	if err := SyncConflictsError(0); err != nil {
		t.Fatalf("SyncConflictsError(0) = %v, want nil", err)
	}
	err := SyncConflictsError(2)
	if !clibase.IsUserErrorCode(err, "sync_conflicts") || clibase.ExitCodeForError(err) != 3 {
		t.Fatalf("SyncConflictsError(2) = %v (exit %d), want sync_conflicts exit 3", err, clibase.ExitCodeForError(err))
	}
}

func TestBuildSyncPlanAndMergeStrategies(t *testing.T) {
	base := wsmeta.BaseSnapshot{
		CommitID: "old",
		Files: map[string]wsmeta.BaseSnapshotFile{
			"/a/remote_only.txt": {Path: "/a/remote_only.txt", ContentHash: "h1", Mode: 0o100644},
			"/a/local_only.txt":  {Path: "/a/local_only.txt", ContentHash: "h1", Mode: 0o100644},
			"/a/conflict.txt":    {Path: "/a/conflict.txt", ContentHash: "h1", Mode: 0o100644},
			"/a/same_both.txt":   {Path: "/a/same_both.txt", ContentHash: "h1", Mode: 0o100644},
			"/a/deleted.txt":     {Path: "/a/deleted.txt", ContentHash: "h1", Mode: 0o100644},
		},
	}
	current := map[string]worktree.WorkingFile{
		"/a/remote_only.txt": {BaseSnapshotFile: wsmeta.BaseSnapshotFile{Path: "/a/remote_only.txt", ContentHash: "h1", Mode: 0o100644}},
		"/a/local_only.txt":  {BaseSnapshotFile: wsmeta.BaseSnapshotFile{Path: "/a/local_only.txt", ContentHash: "h_local", Mode: 0o100644}},
		"/a/conflict.txt":    {BaseSnapshotFile: wsmeta.BaseSnapshotFile{Path: "/a/conflict.txt", ContentHash: "h_local", Mode: 0o100644}},
		"/a/same_both.txt":   {BaseSnapshotFile: wsmeta.BaseSnapshotFile{Path: "/a/same_both.txt", ContentHash: "h2", Mode: 0o100644}},
		"/a/deleted.txt":     {BaseSnapshotFile: wsmeta.BaseSnapshotFile{Path: "/a/deleted.txt", ContentHash: "h1", Mode: 0o100644}},
	}
	remote := map[string]worktree.RemoteFile{
		"/a/remote_only.txt": {BaseSnapshotFile: wsmeta.BaseSnapshotFile{Path: "/a/remote_only.txt", ContentHash: "h2", Mode: 0o100644}},
		"/a/local_only.txt":  {BaseSnapshotFile: wsmeta.BaseSnapshotFile{Path: "/a/local_only.txt", ContentHash: "h1", Mode: 0o100644}},
		"/a/conflict.txt":    {BaseSnapshotFile: wsmeta.BaseSnapshotFile{Path: "/a/conflict.txt", ContentHash: "h_remote", Mode: 0o100644}},
		"/a/same_both.txt":   {BaseSnapshotFile: wsmeta.BaseSnapshotFile{Path: "/a/same_both.txt", ContentHash: "h2", Mode: 0o100644}},
	}

	plan := BuildSyncPlan("old", "new", base, current, remote)
	if len(plan.RemoteDeletes) != 1 || plan.RemoteDeletes[0] != "/a/deleted.txt" {
		t.Fatalf("RemoteDeletes = %v, want [/a/deleted.txt]", plan.RemoteDeletes)
	}
	if len(plan.RemoteUpserts) != 1 || plan.RemoteUpserts[0].Path != "/a/remote_only.txt" {
		t.Fatalf("RemoteUpserts = %+v", plan.RemoteUpserts)
	}
	if len(plan.Conflicts) != 1 || plan.Conflicts[0].Path != "/a/conflict.txt" {
		t.Fatalf("Conflicts = %+v", plan.Conflicts)
	}

	// manual keeps conflict
	manualPlan := plan
	if err := ApplySyncMergeStrategy(context.Background(), nil, nil, "old", "new", SyncMergeManual, base, current, remote, &manualPlan); err != nil {
		t.Fatalf("manual: %v", err)
	}
	if len(manualPlan.Conflicts) != 1 {
		t.Fatalf("manual conflicts = %d, want 1", len(manualPlan.Conflicts))
	}

	// ours drops conflict and keeps local path
	oursPlan := plan
	if err := ApplySyncMergeStrategy(context.Background(), nil, nil, "old", "new", SyncMergeOurs, base, current, remote, &oursPlan); err != nil {
		t.Fatalf("ours: %v", err)
	}
	if len(oursPlan.Conflicts) != 0 {
		t.Fatalf("ours conflicts = %d, want 0", len(oursPlan.Conflicts))
	}

	// theirs drops conflict and adds remote upsert
	theirsPlan := plan
	if err := ApplySyncMergeStrategy(context.Background(), nil, nil, "old", "new", SyncMergeTheirs, base, current, remote, &theirsPlan); err != nil {
		t.Fatalf("theirs: %v", err)
	}
	if len(theirsPlan.Conflicts) != 0 || len(theirsPlan.RemoteUpserts) != 2 {
		t.Fatalf("theirs plan = %+v", theirsPlan)
	}
}

func TestBuildLazySyncPlan(t *testing.T) {
	ws := wsmeta.Config{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}}
	oldM, err := lazyfs.NewManifest("old", []lazyfs.BaseEntry{
		{Path: "/acme/app/unchanged.txt", Kind: lazyfs.KindFile, ContentHash: "h1", Mode: 0o100644},
		{Path: "/acme/app/both.txt", Kind: lazyfs.KindFile, ContentHash: "h1", Mode: 0o100644},
		{Path: "/acme/app/remote_del.txt", Kind: lazyfs.KindFile, ContentHash: "h1", Mode: 0o100644},
	})
	if err != nil {
		t.Fatal(err)
	}
	newM, err := lazyfs.NewManifest("new", []lazyfs.BaseEntry{
		{Path: "/acme/app/unchanged.txt", Kind: lazyfs.KindFile, ContentHash: "h1", Mode: 0o100644},
		{Path: "/acme/app/both.txt", Kind: lazyfs.KindFile, ContentHash: "h_remote", Mode: 0o100644},
		{Path: "/acme/app/remote_add.txt", Kind: lazyfs.KindFile, ContentHash: "h_new", Mode: 0o100644},
	})
	if err != nil {
		t.Fatal(err)
	}
	reported := worktree.Edits{
		Edits: []*corev1.FileEdit{
			{Op: "upsert", Path: "/acme/app/both.txt", ContentHash: "h_local", Mode: 0o100644},
			{Op: "upsert", Path: "/acme/app/local_add.txt", ContentHash: "h_la", Mode: 0o100644},
		},
		Files: map[string]worktree.WorkingFile{
			"/acme/app/both.txt":      {BaseSnapshotFile: wsmeta.BaseSnapshotFile{Path: "/acme/app/both.txt", ContentHash: "h_local", Mode: 0o100644}},
			"/acme/app/local_add.txt": {BaseSnapshotFile: wsmeta.BaseSnapshotFile{Path: "/acme/app/local_add.txt", ContentHash: "h_la", Mode: 0o100644}},
		},
	}

	plan, _, _, _, err := BuildLazySyncPlan(ws, "old", "new", oldM, newM, reported)
	if err != nil {
		t.Fatalf("BuildLazySyncPlan: %v", err)
	}
	if len(plan.Conflicts) != 1 || plan.Conflicts[0].Path != "/acme/app/both.txt" {
		t.Fatalf("Conflicts = %+v", plan.Conflicts)
	}
	if len(plan.RemoteDeletes) != 1 || plan.RemoteDeletes[0] != "/acme/app/remote_del.txt" {
		t.Fatalf("RemoteDeletes = %v", plan.RemoteDeletes)
	}
	if len(plan.RemoteUpserts) != 1 || plan.RemoteUpserts[0].Path != "/acme/app/remote_add.txt" {
		t.Fatalf("RemoteUpserts = %+v", plan.RemoteUpserts)
	}
}

func TestStackSyncHelpers(t *testing.T) {
	cs := &corev1.Changeset{
		Id:                "cs_1",
		CurrentPatchsetId: "ps_2",
		Patchsets: []*corev1.Patchset{
			{Id: "ps_1", BaseCommitId: "sha256:old"},
			{Id: "ps_2", BaseCommitId: "sha256:new"},
		},
	}
	if got := SelectSyncPreSnapshotPatchset(cs, "", "sha256:old"); got == nil || got.Id != "ps_1" {
		t.Fatalf("expected ps_1 for old base, got %+v", got)
	}
	if got := SelectSyncPreSnapshotPatchset(cs, "ps_1", "sha256:other"); got == nil || got.Id != "ps_1" {
		t.Fatalf("expected ps_1 for explicit wantPatchsetID, got %+v", got)
	}
	if got := SelectSyncPreSnapshotPatchset(cs, "", "sha256:unknown"); got == nil || got.Id != "ps_2" {
		t.Fatalf("expected current ps_2 fallback, got %+v", got)
	}

	stack := &corev1.ChangesetStack{
		Id:     "stk_1",
		Status: "open",
		Entries: []*corev1.ChangesetStackEntry{
			{ChangesetId: "cs_parent", Changeset: &corev1.Changeset{Id: "cs_parent", Status: "submitted"}},
			{ChangesetId: "cs_child", ParentChangesetId: "cs_parent", Changeset: &corev1.Changeset{Id: "cs_child", Status: "draft"}},
		},
	}
	nextID, advance := NextOpenStackChangesetForSync(stack, "cs_parent")
	if nextID != "cs_child" || !advance {
		t.Fatalf("NextOpenStackChangesetForSync = (%q, %v), want (cs_child, true)", nextID, advance)
	}
}

func TestStatusSummaryAndFormatting(t *testing.T) {
	cacheDir := t.TempDir()
	cache, err := clientcache.New(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	oldObj, err := cache.PutBytes([]byte("line1\nline2\n"))
	if err != nil {
		t.Fatal(err)
	}
	newObj, err := cache.PutBytes([]byte("line1\nline2-mod\nline3\n"))
	if err != nil {
		t.Fatal(err)
	}
	base := wsmeta.BaseSnapshot{
		Files: map[string]wsmeta.BaseSnapshotFile{
			"/a/mod.txt": {Path: "/a/mod.txt", ContentHash: oldObj.ContentHash, Mode: 0o100644},
		},
	}
	current := map[string]worktree.WorkingFile{
		"/a/mod.txt": {BaseSnapshotFile: wsmeta.BaseSnapshotFile{Path: "/a/mod.txt", ContentHash: newObj.ContentHash, Mode: 0o100644}},
	}
	edits := []*corev1.FileEdit{
		{Op: "upsert", Path: "/a/mod.txt", ContentHash: newObj.ContentHash, Mode: 0o100644},
	}
	changes := SummarizeChanges(edits, base, current, cache)
	if len(changes) != 1 || changes[0].Kind != "modified" || !changes[0].Counted {
		t.Fatalf("unexpected changes: %+v", changes)
	}
	if head := ChangeHeadline(changes); head != "1 changed path(s), +2 -1" {
		t.Fatalf("ChangeHeadline = %q, want %q", head, "1 changed path(s), +2 -1")
	}
	var buf bytes.Buffer
	PrintChangeSummary(&buf, changes, "  ", false)
	if !strings.Contains(buf.String(), "modified  /a/mod.txt  +2 -1") {
		t.Fatalf("unexpected PrintChangeSummary output: %q", buf.String())
	}
}

func TestWorkspaceInfoAndAgentDiscovery(t *testing.T) {
	root := t.TempDir()
	gsDir := filepath.Join(root, ".gs")
	if err := os.MkdirAll(filepath.Join(gsDir, worktree.AncestorGuidesDirName, "acme"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "acme", "app", ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := wsmeta.WriteJSONFile(filepath.Join(gsDir, "slice.json"), wsmeta.Config{
		Account:       "acme",
		Slice:         "app",
		SliceID:       "sl_1",
		IncludedPaths: []string{"/acme/app"},
		BaseCommitID:  "sha256:abc",
	}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := wsmeta.WriteJSONFile(filepath.Join(gsDir, "state.json"), wsmeta.State{
		BaseCommitID:       "sha256:abc",
		CurrentChangesetID: "cs_42",
	}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "acme", "app", "AGENTS.md"), []byte("guide"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "acme", "app", ".gitslice", "config.yaml"), []byte("version: 1\nagent:\n  mcp: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gsDir, worktree.AncestorGuidesDirName, "acme", "AGENTS.md"), []byte("parent"), 0o444); err != nil {
		t.Fatal(err)
	}

	app := &stubApp{cwd: root}
	if err := RunInfo(app, Deps{}, clibase.Options{Format: "json"}, ""); err != nil {
		t.Fatalf("RunInfo json: %v", err)
	}
	var out InfoOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal InfoOutput: %v", err)
	}
	if out.Kind != "checkout" || out.Workspace != "acme/app" || out.FilesUnder != "./acme/app" || out.ChangesetID != "cs_42" {
		t.Fatalf("unexpected InfoOutput: %+v", out)
	}
	if len(out.AgentGuides) != 1 || out.AgentGuides[0] != "acme/app/AGENTS.md" {
		t.Fatalf("AgentGuides = %v", out.AgentGuides)
	}
	if len(out.AgentConfigs) != 1 || out.AgentConfigs[0] != "acme/app/.gitslice/config.yaml" {
		t.Fatalf("AgentConfigs = %v", out.AgentConfigs)
	}
	if len(out.AncestorAgentGuides) != 1 || out.AncestorAgentGuides[0].SourcePath != "/acme/AGENTS.md" {
		t.Fatalf("AncestorAgentGuides = %+v", out.AncestorAgentGuides)
	}
}

func TestDeleteFilters(t *testing.T) {
	rec := mountd.Record{
		Redirects: []mountd.Redirect{{Path: "acme/app/target"}},
	}
	edits := []lazyfs.Edit{
		{Op: "upsert", Path: "/acme/app/target/out.o"},
		{Op: "upsert", Path: "/acme/app/main.go"},
		{Op: "upsert", Path: "/acme/app/ignored.log"},
	}
	filtered := FilterRedirectedLazyEdits(rec, edits)
	if len(filtered) != 2 {
		t.Fatalf("FilterRedirectedLazyEdits = %+v, want 2", filtered)
	}
	ws := wsmeta.Config{IncludedPaths: []string{"/acme/app"}}
	kept := DropIgnoredLazyEditsWithTracked(ws, filtered, nil, func(rel string) []byte {
		if rel == ".gitignore" || rel == "acme/app/.gitignore" {
			return []byte("*.log\n")
		}
		return nil
	})
	if len(kept) != 1 || kept[0].Path != "/acme/app/main.go" {
		t.Fatalf("DropIgnoredLazyEditsWithTracked = %+v, want only main.go", kept)
	}
}

func TestNewCommandsAndStatusCommandMetadata(t *testing.T) {
	app := &stubApp{cwd: t.TempDir()}
	opts := &clibase.Options{Format: "text"}
	cmds := NewCommands(app, opts, Deps{})
	if len(cmds) != 3 {
		t.Fatalf("NewCommands returned %d commands, want 3", len(cmds))
	}
	if cmds[0].Name() != "init" || cmds[1].Name() != "workspace" || cmds[2].Name() != "sync" {
		t.Fatalf("unexpected command names: %s, %s, %s", cmds[0].Name(), cmds[1].Name(), cmds[2].Name())
	}
	if cmds[0].Flags().Lookup("trust-hooks") == nil {
		t.Fatalf("init command missing --trust-hooks flag")
	}
	wsCmd := cmds[1]
	if len(wsCmd.Aliases) != 1 || wsCmd.Aliases[0] != "ws" {
		t.Fatalf("workspace aliases = %v, want [ws]", wsCmd.Aliases)
	}
	wantSubs := []string{"init", "info", "hydrate", "sync", "delete", "agent-setup"}
	subNames := make(map[string]bool)
	for _, sub := range wsCmd.Commands() {
		subNames[sub.Name()] = true
	}
	for _, want := range wantSubs {
		if !subNames[want] {
			t.Fatalf("workspace command missing subcommand %q", want)
		}
	}
	if wsCmd.Annotations[clibase.SchemaOutputSetAnnotation] != "" {
		t.Fatalf("workspace group should not have output annotation")
	}

	statusCmd := NewStatusCommand(app, opts, Deps{})
	if statusCmd.Name() != "status" || len(statusCmd.Aliases) != 1 || statusCmd.Aliases[0] != "st" {
		t.Fatalf("unexpected status command: name=%q aliases=%v", statusCmd.Name(), statusCmd.Aliases)
	}
	if statusCmd.Flags().Lookup("local") == nil || statusCmd.Flags().Lookup("relative") == nil {
		t.Fatalf("status command missing --local or --relative flags")
	}
}

func TestDiscoverBaseHookConfigPaths(t *testing.T) {
	root := t.TempDir()
	ws := wsmeta.Config{
		Account:       "acme",
		Slice:         "app",
		IncludedPaths: []string{"/acme/app"},
		Layout:        wsmeta.LayoutFlat,
		RootPrefix:    "/acme/app",
	}
	if err := os.MkdirAll(filepath.Join(root, ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gitslice", "config.yaml"), []byte("version: 1\nhooks:\n  - name: fmt\n    on: [pre-create]\n    run: gofmt -w .\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	entries := []*corev1.TreeEntry{
		{Path: "/acme/app/.gitslice/config.yaml", Kind: corev1.EntryKind_ENTRY_KIND_FILE},
		{Path: "/acme/app/.gitslice/hooks.yaml", Kind: corev1.EntryKind_ENTRY_KIND_FILE},
		{Path: "/acme/app/.gitslice/automations.yaml", Kind: corev1.EntryKind_ENTRY_KIND_FILE},
		{Path: "/acme/.gitslice/hooks.yaml", Kind: corev1.EntryKind_ENTRY_KIND_FILE},
		{Path: "/acme/app/hooks.yaml", Kind: corev1.EntryKind_ENTRY_KIND_FILE},
		{Path: "/acme/sub/.gitslice/hooks.yaml", Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY},
	}
	got := discoverBaseHookConfigPaths(root, ws, entries)
	want := []string{"/acme/app/.gitslice/config.yaml"}
	if len(got) != len(want) || got[0] != want[0] {
		t.Fatalf("discoverBaseHookConfigPaths = %v, want %v", got, want)
	}
}

func TestShouldAutoSelectLazyForSlice(t *testing.T) {
	i64 := func(v int64) *int64 { return &v }
	if ShouldAutoSelectLazyForSlice(nil) {
		t.Fatal("nil slice should not auto-select lazy")
	}
	if ShouldAutoSelectLazyForSlice(&corev1.Slice{EstimatedFileCount: i64(1000), EstimatedTotalBytes: i64(10 << 20)}) {
		t.Fatal("small slice should stay eager")
	}
	if !ShouldAutoSelectLazyForSlice(&corev1.Slice{EstimatedFileCount: i64(AutoLazyFileCountThreshold)}) {
		t.Fatal("50k files slice should auto-select lazy")
	}
	if !ShouldAutoSelectLazyForSlice(&corev1.Slice{EstimatedTotalBytes: i64(AutoLazyTotalBytesThreshold)}) {
		t.Fatal("1 GiB slice should auto-select lazy")
	}
}

func TestWriteSyncOutputCompactAndVerboseOverlapWarnings(t *testing.T) {
	warnings := []OverlapWarningOutput{
		{
			Kind:         "changeset",
			ID:           "cs_peer_11111111",
			Owner:        "bob",
			MatchedPaths: []string{"/acme/app/shared.go"},
			Summary:      `warning: 1 path (/acme/app/shared.go) overlap open changeset peer_11111 by bob: "First"`,
		},
		{
			Kind:         "changeset",
			ID:           "cs_peer_22222222",
			Owner:        "carol",
			MatchedPaths: []string{"/acme/app/shared.go"},
			Summary:      `warning: 1 path (/acme/app/shared.go) overlap open changeset peer_22222 by carol: "Second"`,
		},
	}
	syncOut := SyncOutput{
		Workspace:       "acme/app",
		Status:          "synced",
		OverlapWarnings: warnings,
	}

	// Default (non-verbose): single compact summary line.
	appDefault := &stubApp{}
	if err := WriteSyncOutput(appDefault, clibase.Options{}, "sha256:old1", "sha256:new2", syncOut); err != nil {
		t.Fatalf("WriteSyncOutput default: %v", err)
	}
	var defaultWarnLines []string
	for _, line := range strings.Split(strings.TrimSpace(appDefault.stdout.String()), "\n") {
		if strings.HasPrefix(line, "warning:") {
			defaultWarnLines = append(defaultWarnLines, line)
		}
	}
	if len(defaultWarnLines) != 1 || !strings.Contains(defaultWarnLines[0], "overlap 2 open changesets") || !strings.Contains(defaultWarnLines[0], "--verbose") {
		t.Fatalf("default warning lines = %v", defaultWarnLines)
	}

	// With --verbose: full per-changeset warning lines.
	appVerbose := &stubApp{}
	if err := WriteSyncOutput(appVerbose, clibase.Options{Verbose: true}, "sha256:old1", "sha256:new2", syncOut); err != nil {
		t.Fatalf("WriteSyncOutput verbose: %v", err)
	}
	var verboseWarnLines []string
	for _, line := range strings.Split(strings.TrimSpace(appVerbose.stdout.String()), "\n") {
		if strings.HasPrefix(line, "warning:") {
			verboseWarnLines = append(verboseWarnLines, line)
		}
	}
	if len(verboseWarnLines) != 2 {
		t.Fatalf("verbose warning lines = %v, want 2", verboseWarnLines)
	}
}

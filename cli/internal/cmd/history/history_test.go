package history

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/core/diffutil"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type fakeApp struct {
	stdout bytes.Buffer
	stderr bytes.Buffer
	cwd    string
	wsCfg  workspace.Config
	wsErr  error
	cfg    workspace.UserConfig
	sess   clibase.Session
}

func (a *fakeApp) Stdin() io.Reader                              { return strings.NewReader("") }
func (a *fakeApp) Stdout() io.Writer                             { return &a.stdout }
func (a *fakeApp) Stderr() io.Writer                             { return &a.stderr }
func (a *fakeApp) Cwd() string                                   { return a.cwd }
func (a *fakeApp) HomeDir() string                               { return a.cwd }
func (a *fakeApp) UserConfigPath() string                        { return "" }
func (a *fakeApp) Version() string                               { return "test" }
func (a *fakeApp) Getenv(string) string                          { return "" }
func (a *fakeApp) ColorEnabled(clibase.Options) bool             { return false }
func (a *fakeApp) ReadUserConfig() (workspace.UserConfig, error) { return a.cfg, nil }
func (a *fakeApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return a.cfg, nil
}
func (a *fakeApp) WriteUserConfig(workspace.UserConfig) error { return nil }
func (a *fakeApp) ReadWorkspaceConfig() (workspace.Config, error) {
	if a.wsErr != nil {
		return workspace.Config{}, a.wsErr
	}
	return a.wsCfg, nil
}
func (a *fakeApp) ResolveCommitLogPath(raw string) (string, error) { return raw, nil }
func (a *fakeApp) WithSession(_ context.Context, fn func(s clibase.Session) error) error {
	return fn(a.sess)
}
func (a *fakeApp) DialServer(context.Context, string) (*grpc.ClientConn, error) { return nil, nil }
func (a *fakeApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return clibase.WriteJSONOutput(&a.stdout, opts, v)
}

type fakeSession struct {
	clibase.Session
	cfg  workspace.UserConfig
	repo corev1.RepositoryServiceClient
	cs   corev1.ChangesetServiceClient
	blob corev1.BlobServiceClient
}

func (s fakeSession) Config() workspace.UserConfig               { return s.cfg }
func (s fakeSession) Conn() *grpc.ClientConn                     { return nil }
func (s fakeSession) Ctx() context.Context                       { return context.Background() }
func (s fakeSession) Repository() corev1.RepositoryServiceClient { return s.repo }
func (s fakeSession) Changeset() corev1.ChangesetServiceClient   { return s.cs }
func (s fakeSession) Blob() corev1.BlobServiceClient             { return s.blob }
func (s fakeSession) ResolveSliceRef(value string, _ bool) (*corev1.SliceRef, error) {
	return clibase.ParseSliceRef(value)
}

type fakeRepoClient struct {
	corev1.RepositoryServiceClient
	listRes    *corev1.ListCommitsResponse
	lastList   *corev1.ListCommitsRequest
	resolveRes *corev1.Commit
	resolveErr error
	getErr     error
	files      map[string][]byte
}

func (r *fakeRepoClient) ListCommits(_ context.Context, req *corev1.ListCommitsRequest, _ ...grpc.CallOption) (*corev1.ListCommitsResponse, error) {
	r.lastList = req
	if r.listRes != nil {
		return r.listRes, nil
	}
	return &corev1.ListCommitsResponse{}, nil
}

func (r *fakeRepoClient) ResolveCommit(_ context.Context, _ *corev1.ResolveCommitRequest, _ ...grpc.CallOption) (*corev1.ResolveCommitResponse, error) {
	if r.resolveErr != nil {
		return nil, r.resolveErr
	}
	return &corev1.ResolveCommitResponse{Commit: r.resolveRes}, nil
}

func (r *fakeRepoClient) GetCommit(_ context.Context, in *corev1.GetCommitRequest, _ ...grpc.CallOption) (*corev1.Commit, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	return &corev1.Commit{Id: in.GetCommitId(), Message: "visible"}, nil
}

func (r *fakeRepoClient) ReadFile(_ context.Context, in *corev1.ReadFileRequest, _ ...grpc.CallOption) (*corev1.ReadFileResponse, error) {
	data, ok := r.files[in.GetCommitId()+":"+in.GetPath()]
	if !ok {
		return nil, grpcstatus.Error(codes.NotFound, "not found")
	}
	return &corev1.ReadFileResponse{Data: data}, nil
}

type fakeChangesetClient struct {
	corev1.ChangesetServiceClient
	byID map[string]*corev1.Changeset
}

func (c *fakeChangesetClient) GetChangeset(_ context.Context, in *corev1.GetChangesetRequest, _ ...grpc.CallOption) (*corev1.Changeset, error) {
	cs, ok := c.byID[in.GetChangesetId()]
	if !ok {
		return nil, grpcstatus.Error(codes.NotFound, "not found")
	}
	return cs, nil
}

func TestNewCommandsStructureAndFlags(t *testing.T) {
	app := &fakeApp{}
	opts := &clibase.Options{}
	cmds := NewCommands(app, opts, Deps{})
	if len(cmds) != 3 {
		t.Fatalf("NewCommands returned %d commands, want 3", len(cmds))
	}
	byName := map[string]*cobra.Command{}
	for _, c := range cmds {
		byName[c.Name()] = c
	}
	for _, want := range []string{"log", "show", "diff"} {
		if byName[want] == nil {
			t.Fatalf("missing command %q", want)
		}
	}
	if got := byName["log"].Flags().Lookup("limit"); got == nil || got.Shorthand != "n" || got.DefValue != "20" {
		t.Fatalf("unexpected log --limit flag: %+v", got)
	}
	if got := byName["log"].Flags().Lookup("patch"); got == nil || got.Shorthand != "p" {
		t.Fatalf("unexpected log --patch flag: %+v", got)
	}
	if got := byName["show"].Flags().Lookup("unified"); got == nil || got.Shorthand != "U" {
		t.Fatalf("unexpected show --unified flag: %+v", got)
	}
	if got := byName["diff"].Flags().Lookup("against"); got == nil {
		t.Fatal("missing diff --against flag")
	}
}

func TestLooksLikeChangesetIDAndCommitNotFound(t *testing.T) {
	if !LooksLikeChangesetID("cs_abc123") {
		t.Fatal("expected cs_abc123 to look like changeset id")
	}
	if !LooksLikeChangesetID("https://gitslice.io/cs/abc123") {
		t.Fatal("expected /cs/ URL to look like changeset id")
	}
	if LooksLikeChangesetID("501f862e7efe") {
		t.Fatal("commit hex prefix should not look like changeset id")
	}
	if !CommitNotFound(clibase.UserError("invalid_commit_id", "bad", "")) {
		t.Fatal("expected invalid_commit_id to count as CommitNotFound")
	}
	if !CommitNotFound(grpcstatus.Error(codes.NotFound, "missing")) {
		t.Fatal("expected gRPC NotFound to count as CommitNotFound")
	}
	if CommitNotFound(grpcstatus.Error(codes.Unavailable, "down")) {
		t.Fatal("Unavailable must not count as CommitNotFound")
	}
}

func TestSplitDiffArgsAndFilterUnifiedDiffByPaths(t *testing.T) {
	refs, paths, err := SplitDiffArgs([]string{"cba32f0206", ".gitslice/automations.yaml"}, -1)
	if err != nil {
		t.Fatalf("SplitDiffArgs: %v", err)
	}
	if !reflect.DeepEqual(refs, []string{"cba32f0206"}) || !reflect.DeepEqual(paths, []string{".gitslice/automations.yaml"}) {
		t.Fatalf("got refs=%v paths=%v", refs, paths)
	}
	if _, _, err := SplitDiffArgs([]string{"a", "b", "c", "file.go"}, 3); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("expected invalid_args, got %v", err)
	}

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
	out := FilterUnifiedDiffByPaths(raw, map[string]bool{"/gitslice/gitslice/b.go": true})
	if strings.Contains(out, "a.go") || !strings.Contains(out, "+bar") {
		t.Fatalf("filtered diff =\n%s", out)
	}
}

func TestParentCommitForDiffToleratesHiddenParent(t *testing.T) {
	for _, code := range []codes.Code{codes.NotFound, codes.PermissionDenied} {
		got, err := ParentCommitForDiff(context.Background(), &fakeRepoClient{getErr: grpcstatus.Error(code, "hidden")}, "sha256:parent")
		if err != nil || got.GetId() != "sha256:parent" {
			t.Fatalf("%v: got %v, %v", code, got, err)
		}
	}
	got, err := ParentCommitForDiff(context.Background(), &fakeRepoClient{}, "sha256:parent")
	if err != nil || got.GetMessage() != "visible" {
		t.Fatalf("visible parent: got %v, %v", got, err)
	}
	if _, err := ParentCommitForDiff(context.Background(), &fakeRepoClient{getErr: grpcstatus.Error(codes.Unavailable, "down")}, "sha256:parent"); grpcstatus.Code(err) != codes.Unavailable {
		t.Fatalf("unavailable: got %v", err)
	}
}

func TestSummarizeChangesAndPrintUnifiedDiffStatColor(t *testing.T) {
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	put := func(data string) string {
		obj, err := cache.PutBytes([]byte(data))
		if err != nil {
			t.Fatal(err)
		}
		return obj.ContentHash
	}
	dir := t.TempDir()
	write := func(name, data string) WorkingFile {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		return WorkingFile{BaseSnapshotFile: workspace.BaseSnapshotFile{Path: "/a/" + name}, AbsPath: p}
	}
	base := workspace.BaseSnapshot{Files: map[string]workspace.BaseSnapshotFile{
		"/a/old.go":      {Path: "/a/old.go", ContentHash: put("x\ny\n")},
		"/a/edit.go":     {Path: "/a/edit.go", ContentHash: put("one\ntwo\n")},
		"/a/gone.txt":    {Path: "/a/gone.txt", ContentHash: put("1\n2\n3\n")},
		"/a/unfetched.c": {Path: "/a/unfetched.c", ContentHash: "sha256:not-on-this-machine"},
		"/a/img.png":     {Path: "/a/img.png", ContentHash: put("\x89PNG\x00a")},
	}}
	current := map[string]WorkingFile{
		"/a/new.go":      write("new.go", "n\n"),
		"/a/edit.go":     write("edit.go", "one\nTWO\nthree\n"),
		"/a/renamed.go":  write("renamed.go", "x\ny\nz\n"),
		"/a/unfetched.c": write("unfetched.c", "int x;\n"),
		"/a/img.png":     write("img.png", "\x89PNG\x00b"),
	}
	edits := []*corev1.FileEdit{
		{Op: "upsert", Path: "/a/new.go"},
		{Op: "upsert", Path: "/a/edit.go"},
		{Op: "delete", Path: "/a/gone.txt"},
		{Op: "rename", OldPath: "/a/old.go", Path: "/a/renamed.go"},
		{Op: "upsert", Path: "/a/unfetched.c"},
		{Op: "upsert", Path: "/a/img.png"},
		{Op: "mkdir", Path: "/a/empty"},
	}
	changes := SummarizeChanges(edits, base, current, cache, nil)
	if head := ChangeHeadline(changes); head != "6 changed path(s), +4 -4" {
		t.Fatalf("headline = %q", head)
	}
	var out bytes.Buffer
	PrintChangeSummary(&out, changes, "  ", false)
	for _, want := range []string{
		"  modified  /a/edit.go                  +2 -1",
		"  renamed   /a/old.go -> /a/renamed.go  +1",
		"  modified  /a/img.png                  binary",
		"  modified  /a/unfetched.c\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("summary missing %q:\n%s", want, out.String())
		}
	}

	diffText := strings.Join([]string{
		"diff --git a/acme/app/new.go b/acme/app/new.go",
		"new file mode 100644",
		"--- /dev/null",
		"+++ b/acme/app/new.go",
		"@@ -0,0 +1,2 @@",
		"+package app",
		"+func Hi() {}",
	}, "\n") + "\n"
	out.Reset()
	PrintUnifiedDiffStatColor(&out, []string{"/acme/app/new.go"}, diffText, false)
	if !strings.Contains(out.String(), "1 changed path(s), +2 -0") && !strings.Contains(out.String(), "added  /acme/app/new.go  +2") {
		t.Fatalf("unexpected diffstat:\n%s", out.String())
	}
}

func TestCompactUnifiedDiffGoldenAndRoundTrip(t *testing.T) {
	fileDiff := func(path, oldData, newData string, oldExists, newExists bool) string {
		return diffutil.UnifiedFileDiff(
			diffutil.File{Path: path, Exists: oldExists, Data: []byte(oldData)},
			diffutil.File{Path: path, Exists: newExists, Data: []byte(newData)},
		)
	}
	whole := fileDiff("/f.txt", "a\nb\nc\nd\ne\nf\ng\n", "a\nb\nc\nD\ne\nf\ng\n", true, true)
	got := CompactUnifiedDiff(whole, 1)
	want := "diff --git a/f.txt b/f.txt\n--- a/f.txt\n+++ b/f.txt\n@@ -3,3 +3,3 @@\n c\n-d\n+D\n e\n"
	if got != want {
		t.Fatalf("CompactUnifiedDiff =\n%s\nwant:\n%s", got, want)
	}
	if CompactUnifiedDiff(whole, -1) != whole {
		t.Fatal("negative context must return whole diff")
	}

	// Quick randomized idempotence check.
	rng := rand.New(rand.NewSource(7))
	alphabet := []string{"alpha", "beta", "gamma", "delta"}
	for trial := 0; trial < 50; trial++ {
		oldLines := make([]string, rng.Intn(25)+1)
		for i := range oldLines {
			oldLines[i] = alphabet[rng.Intn(len(alphabet))]
		}
		newLines := append([]string(nil), oldLines...)
		newLines[rng.Intn(len(newLines))] = fmt.Sprintf("changed-%d", trial)
		d := fileDiff("/f.txt", strings.Join(oldLines, "\n")+"\n", strings.Join(newLines, "\n")+"\n", true, true)
		c := CompactUnifiedDiff(d, 2)
		if CompactUnifiedDiff(c, 2) != c {
			t.Fatalf("trial %d: CompactUnifiedDiff is not idempotent", trial)
		}
	}
}

func TestRunCommitLogJSONAndValidation(t *testing.T) {
	repo := &fakeRepoClient{
		listRes: &corev1.ListCommitsResponse{
			Commits: []*corev1.Commit{
				{
					Id:           "sha256:0123456789abcdef0123456789abcdef",
					Message:      "initial import",
					ChangesetId:  "cs_1122334455",
					ChangedPaths: []string{"/acme/app/main.go"},
				},
			},
			NextPageToken: "tok_2",
		},
	}
	app := &fakeApp{
		wsCfg: workspace.Config{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}},
		sess:  fakeSession{repo: repo},
	}
	opts := &clibase.Options{Format: "json"}
	cmds := NewCommands(app, opts, Deps{})
	logCmd := cmds[0]
	logCmd.SetArgs([]string{"-n", "5", "--all"})
	if err := logCmd.Execute(); err != nil {
		t.Fatalf("log --all --json failed: %v", err)
	}
	var out CommitLogOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal log json: %v\n%s", err, app.stdout.String())
	}
	if len(out.Commits) != 1 || out.Commits[0].ShortID != "0123456789ab" || out.Commits[0].Changeset != "1122334455" {
		t.Fatalf("unexpected commits output: %+v", out)
	}
	if out.Scope == nil || !out.Scope.All || out.NextPageToken != "tok_2" {
		t.Fatalf("unexpected scope/token: %+v", out)
	}

	// Unsupported --stat on log returns structured error.
	if err := RunCommitLog(app, Deps{}, context.Background(), clibase.Options{}, CommitLogOptions{Stat: true}); !clibase.IsUserErrorCode(err, "unsupported_option") {
		t.Fatalf("expected unsupported_option, got %v", err)
	}
	// --all + --slice returns invalid_args.
	if err := RunCommitLog(app, Deps{}, context.Background(), clibase.Options{}, CommitLogOptions{All: true, Slice: "acme:app"}); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("expected invalid_args, got %v", err)
	}
}

func TestShowAndDiffFallbackToChangeset(t *testing.T) {
	repo := &fakeRepoClient{resolveErr: grpcstatus.Error(codes.NotFound, "commit not found")}
	app := &fakeApp{sess: fakeSession{repo: repo}}
	opts := &clibase.Options{}

	var shownID string
	var shownOpts CommitShowOptions
	var diffedID string
	var diffedStat bool

	cmds := NewCommands(app, opts, Deps{
		ShowChangeset: func(_ context.Context, _ clibase.Options, requestedID string, showOpts CommitShowOptions) error {
			shownID = requestedID
			shownOpts = showOpts
			return nil
		},
		DiffChangeset: func(_ context.Context, _ clibase.Options, requestedID, _, _, _ string, _ []string, _, stat bool, _ clibase.DiffContext) error {
			diffedID = requestedID
			diffedStat = stat
			return nil
		},
	})

	showCmd := cmds[1]
	showCmd.SetArgs([]string{"--stat", "51bb0c192c"})
	if err := showCmd.Execute(); err != nil {
		t.Fatalf("show fallback failed: %v", err)
	}
	if shownID != "51bb0c192c" || !shownOpts.Stat {
		t.Fatalf("unexpected show fallback: id=%q opts=%+v", shownID, shownOpts)
	}

	diffCmd := cmds[2]
	diffCmd.SetArgs([]string{"51bb0c192c", "--stat"})
	if err := diffCmd.Execute(); err != nil {
		t.Fatalf("diff fallback failed: %v", err)
	}
	if diffedID != "51bb0c192c" || !diffedStat {
		t.Fatalf("unexpected diff fallback: id=%q stat=%v", diffedID, diffedStat)
	}
}

func TestRunDiffAgainstTwoChangesets(t *testing.T) {
	repo := &fakeRepoClient{
		files: map[string][]byte{
			"base1:/acme/app/shared.go": []byte("package app\nvar v = 1\n"),
			"base2:/acme/app/shared.go": []byte("package app\nvar v = 2\n"),
		},
	}
	csClient := &fakeChangesetClient{
		byID: map[string]*corev1.Changeset{
			"cs_ours": {
				Id:                "cs_ours",
				Title:             "ours",
				CurrentPatchsetId: "ps_1",
				Patchsets: []*corev1.Patchset{
					{Id: "ps_1", BaseCommitId: "base2", ChangedPaths: []string{"/acme/app/shared.go", "/acme/app/ours.go"}},
				},
			},
			"cs_theirs": {
				Id:                "cs_theirs",
				Title:             "theirs",
				CurrentPatchsetId: "ps_1",
				Patchsets: []*corev1.Patchset{
					{Id: "ps_1", BaseCommitId: "base1", ChangedPaths: []string{"/acme/app/shared.go", "/acme/app/theirs.go"}},
				},
			},
		},
	}
	app := &fakeApp{sess: fakeSession{repo: repo, cs: csClient}}
	err := RunDiffAgainst(app, Deps{}, context.Background(), clibase.Options{Format: "json"}, "cs_ours", "cs_theirs", false, false, clibase.DiffContext{})
	if err != nil {
		t.Fatalf("RunDiffAgainst failed: %v", err)
	}
	var out DiffAgainstOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal diff --against json: %v\n%s", err, app.stdout.String())
	}
	if out.OverlappingPathCount != 1 || !reflect.DeepEqual(out.OverlappingPaths, []string{"/acme/app/shared.go"}) {
		t.Fatalf("unexpected overlap: %+v", out)
	}
	if !reflect.DeepEqual(out.OurOnlyPaths, []string{"/acme/app/ours.go"}) || !reflect.DeepEqual(out.AgainstOnlyPaths, []string{"/acme/app/theirs.go"}) {
		t.Fatalf("unexpected exclusive paths: %+v", out)
	}
	if !strings.Contains(out.Diff, "-var v = 1") || !strings.Contains(out.Diff, "+var v = 2") {
		t.Fatalf("unexpected diff text:\n%s", out.Diff)
	}
}

func TestRunWorkspaceDiffOverlapWarnings(t *testing.T) {
	ws := workspace.Config{Account: "acme", Slice: "app", BaseCommitID: "base-1", IncludedPaths: []string{"/acme/app"}}
	state := workspace.State{BaseCommitID: "base-1", CurrentChangesetID: "cs_self123456"}
	var gotPaths []string
	var gotExclude []string
	var gotSlice *corev1.SliceRef

	deps := Deps{
		DialServerLazy: func(context.Context, string) (*grpc.ClientConn, error) { return nil, nil },
		LoadLocalState: func() (workspace.UserConfig, workspace.Config, workspace.State, error) {
			return workspace.UserConfig{}, ws, state, nil
		},
		LoadWorkspaceEdits: func(context.Context, *grpc.ClientConn, workspace.UserConfig, workspace.Config, workspace.State) (LocalEdits, error) {
			return LocalEdits{
				Base: workspace.BaseSnapshot{CommitID: "base-1"},
				Edits: []*corev1.FileEdit{
					{Op: "upsert", Path: "/acme/app/shared.go"},
				},
				Current: map[string]WorkingFile{
					"/acme/app/shared.go": {BaseSnapshotFile: workspace.BaseSnapshotFile{Path: "/acme/app/shared.go"}},
				},
			}, nil
		},
		CollectPathOverlapWarnings: func(_ context.Context, _ *grpc.ClientConn, _ workspace.UserConfig, sliceRef *corev1.SliceRef, targetPaths, excludeIDs []string) []OverlapWarningOutput {
			gotSlice = sliceRef
			gotPaths = append([]string(nil), targetPaths...)
			gotExclude = append([]string(nil), excludeIDs...)
			return []OverlapWarningOutput{{
				Kind:         "changeset",
				ID:           "cs_peer999999",
				Owner:        "bob",
				Message:      "Refactor shared",
				MatchedPaths: []string{"/acme/app/shared.go"},
				Summary:      `warning: 1 path (/acme/app/shared.go) overlap open changeset peer999999 by bob: "Refactor shared"`,
			}}
		},
	}

	// 1. --name-only prints paths to stdout and advisory overlap warning to stderr.
	app := &fakeApp{}
	if err := RunWorkspaceDiff(app, deps, context.Background(), clibase.Options{Format: "text"}, nil, true, false, clibase.DiffContext{}); err != nil {
		t.Fatalf("RunWorkspaceDiff --name-only failed: %v", err)
	}
	if strings.TrimSpace(app.stdout.String()) != "/acme/app/shared.go" {
		t.Fatalf("stdout = %q, want only changed path", app.stdout.String())
	}
	if !strings.Contains(app.stderr.String(), "warning: 1 path (/acme/app/shared.go) overlap open changeset peer999999") {
		t.Fatalf("stderr missing overlap warning: %q", app.stderr.String())
	}
	if gotSlice == nil || gotSlice.GetAccount() != "acme" || gotSlice.GetSlice() != "app" {
		t.Fatalf("gotSlice = %+v", gotSlice)
	}
	if !reflect.DeepEqual(gotPaths, []string{"/acme/app/shared.go"}) {
		t.Fatalf("gotPaths = %v", gotPaths)
	}
	if !reflect.DeepEqual(gotExclude, []string{"cs_self123456"}) {
		t.Fatalf("gotExclude = %v, want [cs_self123456]", gotExclude)
	}

	// 2. --quiet suppresses warnings.
	appQuiet := &fakeApp{}
	if err := RunWorkspaceDiff(appQuiet, deps, context.Background(), clibase.Options{Format: "text", Quiet: true}, nil, true, false, clibase.DiffContext{}); err != nil {
		t.Fatalf("RunWorkspaceDiff --quiet failed: %v", err)
	}
	if appQuiet.stdout.Len() != 0 || appQuiet.stderr.Len() != 0 {
		t.Fatalf("expected silent output with --quiet, got stdout=%q stderr=%q", appQuiet.stdout.String(), appQuiet.stderr.String())
	}
}

package mount

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/mountd"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type fakeApp struct {
	stdout  *bytes.Buffer
	stderr  *bytes.Buffer
	cwd     string
	home    string
	env     map[string]string
	userCfg workspace.UserConfig
	cfgErr  error
	reads   *atomic.Int32
}

func newFakeApp(t *testing.T, home, cwd string, env map[string]string) fakeApp {
	t.Helper()
	return fakeApp{
		stdout: &bytes.Buffer{},
		stderr: &bytes.Buffer{},
		cwd:    cwd,
		home:   home,
		env:    env,
		reads:  &atomic.Int32{},
	}
}

func (a fakeApp) Stdin() io.Reader                       { return strings.NewReader("") }
func (a fakeApp) Stdout() io.Writer                      { return a.stdout }
func (a fakeApp) Stderr() io.Writer                      { return a.stderr }
func (a fakeApp) Cwd() string                            { return a.cwd }
func (a fakeApp) HomeDir() string                        { return a.home }
func (a fakeApp) UserConfigPath() string                 { return filepath.Join(a.home, ".gitslice", "config.json") }
func (a fakeApp) Version() string                        { return "test" }
func (a fakeApp) ColorEnabled(opts clibase.Options) bool { return false }
func (a fakeApp) Getenv(key string) string {
	if a.env != nil {
		return a.env[key]
	}
	return os.Getenv(key)
}
func (a fakeApp) ReadUserConfig() (workspace.UserConfig, error) {
	if a.reads != nil {
		a.reads.Add(1)
	}
	if a.cfgErr != nil {
		return workspace.UserConfig{}, a.cfgErr
	}
	var cfg workspace.UserConfig
	if err := workspace.ReadJSONFile(a.UserConfigPath(), &cfg); err == nil {
		return cfg, nil
	}
	return a.userCfg, nil
}
func (a fakeApp) ReadPartialUserConfig() (workspace.UserConfig, error) { return a.ReadUserConfig() }
func (a fakeApp) WriteUserConfig(cfg workspace.UserConfig) error       { return nil }
func (a fakeApp) ReadWorkspaceConfig() (workspace.Config, error) {
	root, err := workspaceRootFrom(a.cwd)
	if err != nil {
		return workspace.Config{}, err
	}
	var ws workspace.Config
	err = workspace.ReadJSONFile(filepath.Join(root, ".gs", "slice.json"), &ws)
	return ws, err
}
func (a fakeApp) ResolveCommitLogPath(raw string) (string, error) { return raw, nil }
func (a fakeApp) WithSession(ctx context.Context, fn func(s clibase.Session) error) error {
	return errors.New("not implemented")
}
func (a fakeApp) DialServer(ctx context.Context, addr string) (*grpc.ClientConn, error) {
	return nil, errors.New("not implemented")
}
func (a fakeApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return clibase.WriteJSONOutput(a.stdout, opts, v)
}

func runTestCommand(t *testing.T, app fakeApp, deps Deps, ctx context.Context, args []string) error {
	t.Helper()
	opts := &clibase.Options{Format: "text"}
	jsonFlag := ""
	root := &cobra.Command{
		Use:           "gs",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Root().PersistentFlags().Changed("json") {
				opts.Format = "json"
				fields, err := clibase.ParseJSONFields(jsonFlag)
				if err != nil {
					return err
				}
				opts.JSONFields = fields
			}
			return nil
		},
	}
	root.PersistentFlags().StringVar(&opts.Format, "format", "text", "")
	root.PersistentFlags().StringVar(&jsonFlag, "json", "", "")
	root.PersistentFlags().Lookup("json").NoOptDefVal = "*"
	root.PersistentFlags().BoolVar(&opts.Quiet, "quiet", false, "")
	root.AddCommand(NewCommands(app, opts, deps)...)
	root.SetArgs(args)
	root.SetOut(app.Stdout())
	root.SetErr(app.Stderr())
	return root.ExecuteContext(ctx)
}

func TestNewCommandsTreeAndAnnotations(t *testing.T) {
	app := newFakeApp(t, t.TempDir(), t.TempDir(), nil)
	opts := &clibase.Options{Format: "text"}
	cmds := NewCommands(app, opts, Deps{Home: app.home})

	root := &cobra.Command{Use: "gs"}
	root.AddCommand(cmds...)

	wantNames := []string{"mount", "unmount", "fetch", "restore", "mountd"}
	if len(cmds) != len(wantNames) {
		t.Fatalf("len(NewCommands) = %d, want %d", len(cmds), len(wantNames))
	}
	for i, name := range wantNames {
		if cmds[i].Name() != name {
			t.Fatalf("cmds[%d].Name() = %q, want %q", i, cmds[i].Name(), name)
		}
	}

	mountdCmd, _, err := root.Find([]string{"mountd"})
	if err != nil || !mountdCmd.Hidden {
		t.Fatalf("mountd command = (%v, %v), want hidden command", mountdCmd, err)
	}
	if mountdCmd.Flags().Lookup("takeover") == nil {
		t.Fatal("mountd missing --takeover flag")
	}

	mountCmd, _, err := root.Find([]string{"mount"})
	if err != nil {
		t.Fatal(err)
	}
	for _, flagName := range []string{"foreground", "workspace", "read-only", "prefetch", "redirect", "backend", "ensure", "debug-fuse", "agent-conversation"} {
		if mountCmd.Flags().Lookup(flagName) == nil {
			t.Fatalf("mount missing --%s flag", flagName)
		}
	}
	if mountCmd.Flags().Lookup("lazy-tree") != nil {
		t.Fatal("mount must not expose removed --lazy-tree flag")
	}
	for _, hiddenFlag := range []string{"debug-fuse", "agent-conversation"} {
		if !mountCmd.Flags().Lookup(hiddenFlag).Hidden {
			t.Fatalf("mount flag --%s should be hidden", hiddenFlag)
		}
	}

	for _, path := range [][]string{
		{"mount", "top"},
		{"mount", "changes"},
		{"mount", "restart"},
		{"mount", "redirect", "add"},
		{"mount", "redirect", "list"},
		{"mount", "redirect", "remove"},
		{"mount", "redirect", "fixup"},
	} {
		sub, _, err := root.Find(path)
		if err != nil {
			t.Fatalf("find %v: %v", path, err)
		}
		if _, ok := clibase.SchemaOutputTypeForCommand(sub); !ok {
			t.Fatalf("command %v missing schema output type annotation", path)
		}
	}
	redirCmd, _, err := root.Find([]string{"mount", "redirect"})
	if err != nil || !clibase.IsSchemaGroupCommand(redirCmd) {
		t.Fatalf("mount redirect should be marked as schema group")
	}
}

func TestCheckMountDir(t *testing.T) {
	root := t.TempDir()
	mk := func(rel string, files ...string) string {
		dir := filepath.Join(root, rel)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	wsDir := mk("checkout", ".gs/slice.json")
	damaged := mk("damaged", ".gs/state.json")

	for _, tc := range []struct {
		name string
		dir  string
		code string
	}{
		{"missing directory", filepath.Join(root, "new"), ""},
		{"empty directory", mk("empty"), ""},
		{"not empty", mk("full", "keep.txt"), "mount_dir_not_empty"},
		{"inside a checkout", filepath.Join(wsDir, "sub", "mnt"), "already_in_workspace"},
		{"directly inside a checkout", filepath.Join(wsDir, "mnt"), "already_in_workspace"},
		{"inside a workspace that lost its binding", filepath.Join(damaged, "mnt"), "workspace_damaged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckMountDir(tc.dir)
			if tc.code == "" {
				if err != nil {
					t.Fatalf("CheckMountDir = %v, want nil", err)
				}
				return
			}
			if !clibase.IsUserErrorCode(err, tc.code) {
				t.Fatalf("CheckMountDir = %v, want code %s", err, tc.code)
			}
		})
	}
}

func TestRetryUnavailable(t *testing.T) {
	pauses := []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	unavailable := grpcstatus.Error(codes.Unavailable, "error reading from server: EOF")
	run := func(ctx context.Context, results ...error) (int, error) {
		calls := 0
		err := mountd.RetryUnavailable(ctx, pauses, func() error {
			calls++
			if calls > len(results) {
				t.Fatalf("called %d times", calls)
			}
			return results[calls-1]
		})
		return calls, err
	}
	if calls, err := run(context.Background(), unavailable, unavailable, nil); calls != 3 || err != nil {
		t.Fatalf("recovers on the third try: calls = %d, err = %v", calls, err)
	}
	if calls, err := run(context.Background(), unavailable, unavailable, unavailable, unavailable); calls != 4 || grpcstatus.Code(err) != codes.Unavailable {
		t.Fatalf("gives up after the pauses: calls = %d, err = %v", calls, err)
	}
	notFound := grpcstatus.Error(codes.NotFound, "no such content")
	if calls, err := run(context.Background(), notFound); calls != 1 || !errors.Is(err, notFound) {
		t.Fatalf("other errors are not retried: calls = %d, err = %v", calls, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if calls, _ := run(ctx, unavailable); calls != 1 {
		t.Fatalf("a cancelled context stops the retries: calls = %d", calls)
	}
}

func TestMountIDValidationAndPathTraversal(t *testing.T) {
	runDir := t.TempDir()
	home := t.TempDir()
	hostApp := newFakeApp(t, home, home, map[string]string{"XDG_RUNTIME_DIR": runDir})
	isolatedDeps := Deps{Home: home}
	hostDeps := Deps{Env: map[string]string{"XDG_RUNTIME_DIR": runDir}}

	validID, err := mountd.NewID()
	if err != nil {
		t.Fatal(err)
	}
	if !mountd.IsValidID(validID) || mountd.ValidateID(validID) != nil {
		t.Fatalf("expected generated mount id %q to be valid", validID)
	}

	mountsRoot := MountsRoot(hostApp, isolatedDeps)
	for _, bad := range []string{
		"",
		"short",
		"0123456789abcde",
		"0123456789abcdef0",
		"0123456789ABCDEF",
		"0123456789abcdeg",
		"../../etc/passwd",
		"../outside",
		"01234567/89abcdef",
	} {
		if mountd.IsValidID(bad) {
			t.Fatalf("IsValidID(%q) = true, want false", bad)
		}
		if err := mountd.ValidateID(bad); !errors.Is(err, mountd.ErrInvalidID) {
			t.Fatalf("ValidateID(%q) = %v, want ErrInvalidID", bad, err)
		}
		stateDir := StateDir(hostApp, isolatedDeps, bad)
		rel, relErr := filepath.Rel(mountsRoot, stateDir)
		if relErr != nil || strings.HasPrefix(rel, "..") {
			t.Fatalf("StateDir(%q) = %q escaped mountsRoot %q", bad, stateDir, mountsRoot)
		}
		sock := ControlPath(hostApp, hostDeps, bad)
		if filepath.Dir(sock) != filepath.Clean(runDir) {
			t.Fatalf("ControlPath(%q) = %q escaped runtime dir %q", bad, sock, runDir)
		}
		if _, err := ReadRecord(hostApp, isolatedDeps, bad); !errors.Is(err, mountd.ErrInvalidID) {
			t.Fatalf("ReadRecord(%q) = %v, want ErrInvalidID", bad, err)
		}
		if err := WriteRecord(hostApp, isolatedDeps, mountd.Record{ID: bad}); !errors.Is(err, mountd.ErrInvalidID) {
			t.Fatalf("WriteRecord(%q) = %v, want ErrInvalidID", bad, err)
		}
	}

	otherID := "0123456789abcdef"
	if otherID == validID {
		otherID = "fedcba9876543210"
	}
	if err := os.MkdirAll(StateDir(hostApp, isolatedDeps, validID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(StateDir(hostApp, isolatedDeps, validID), "mount.json"), mountd.Record{ID: otherID}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadRecord(hostApp, isolatedDeps, validID); !errors.Is(err, mountd.ErrInvalidID) {
		t.Fatalf("mismatched record id: got %v, want ErrInvalidID", err)
	}

	wsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wsDir, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".gs", "lazy.json"), []byte(`{"id":"../../etc/passwd"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := mountd.LazyWorkspaceID(wsDir); got != "" {
		t.Fatalf("LazyWorkspaceID with traversal id = %q, want empty", got)
	}
}

func TestCreateMountRecordBuildsManifestInMemoryAndWritesCompactSnapshot(t *testing.T) {
	home := t.TempDir()
	mountDir := filepath.Join(t.TempDir(), "mnt")
	app := newFakeApp(t, home, home, nil)
	deps := Deps{Home: home}

	var writeCalled atomic.Int32
	prevWriteManifest := WriteManifest
	WriteManifest = func(path string, entries []lazyfs.BaseEntry) error {
		writeCalled.Add(1)
		return os.WriteFile(path, []byte("SENTINEL_NOT_JSONL_MUST_NOT_BE_RELOADED\n"), 0o600)
	}
	t.Cleanup(func() { WriteManifest = prevWriteManifest })

	checkout := &CheckoutListing{
		Slice: &corev1.Slice{
			Id:             "slice-lazy-1",
			Ref:            &corev1.SliceRef{Account: "acme", Slice: "app"},
			DefinitionHash: "def-1",
			Definition:     &corev1.SliceDefinition{IncludedPaths: []string{"/acme/app"}},
		},
		CommitID: "sha256:abcdef0123456789",
		Entries: []*corev1.TreeEntry{
			{Path: "/acme/app", Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY, Mode: 0o040000},
			{Path: "/acme/app/main.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100644, Size: 42, ContentHash: "sha256:111"},
			{Path: "/acme/app/run.sh", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100755, Size: 12, ContentHash: "sha256:222"},
		},
	}

	rec, created, err := CreateMountRecord(app, deps, "127.0.0.1:9999", mountDir, "conv-1", checkout)
	if err != nil {
		t.Fatalf("CreateMountRecord failed: %v", err)
	}
	if !created {
		t.Fatal("expected created=true")
	}
	if writeCalled.Load() != 1 {
		t.Fatalf("WriteManifest called %d times, want 1", writeCalled.Load())
	}
	if rec.Files != 2 {
		t.Fatalf("rec.Files = %d, want 2", rec.Files)
	}

	gsDir := GsDir(app, deps, rec.ID)
	rawSnap, err := os.ReadFile(filepath.Join(gsDir, "base_snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(strings.TrimSpace(string(rawSnap)), "\n") != 0 {
		t.Fatalf("expected compact single-line base_snapshot.json, got:\n%s", string(rawSnap))
	}
	for _, prettyFile := range []string{"slice.json", "state.json", "lazy.json"} {
		raw, err := os.ReadFile(filepath.Join(gsDir, prettyFile))
		if err != nil {
			t.Fatalf("read %s: %v", prettyFile, err)
		}
		if strings.Count(strings.TrimSpace(string(raw)), "\n") == 0 {
			t.Fatalf("expected pretty-printed %s, got:\n%s", prettyFile, string(raw))
		}
	}

	var snap workspace.BaseSnapshot
	if err := json.Unmarshal(rawSnap, &snap); err != nil {
		t.Fatalf("unmarshal base_snapshot.json: %v", err)
	}
	if snap.CommitID != checkout.CommitID || len(snap.Files) != 2 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	if rec.Layout != mountd.LayoutFlat || rec.RootPrefix != "/acme/app" {
		t.Fatalf("single-path CreateMountRecord Layout=%q RootPrefix=%q, want (flat, /acme/app)", rec.Layout, rec.RootPrefix)
	}
	if gotRel := snap.Files["/acme/app/main.go"].RelPath; gotRel != "main.go" {
		t.Fatalf("flat base_snapshot.json RelPath = %q, want main.go", gotRel)
	}
	var persistedWS workspace.Config
	if err := workspace.ReadJSONFile(filepath.Join(gsDir, "slice.json"), &persistedWS); err != nil {
		t.Fatalf("read slice.json: %v", err)
	}
	if persistedWS.Layout != workspace.LayoutFlat || persistedWS.RootPrefix != "/acme/app" {
		t.Fatalf("slice.json Layout=%q RootPrefix=%q, want (flat, /acme/app)", persistedWS.Layout, persistedWS.RootPrefix)
	}
}

func TestRunMountDoesNotCallIsMountedTwiceForSameDir(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(t.TempDir(), "mnt")
	app := newFakeApp(t, home, home, nil)
	deps := Deps{Home: home}

	id, err := mountd.NewID()
	if err != nil {
		t.Fatal(err)
	}
	rec := mountd.Record{
		ID:         id,
		Account:    "acme",
		Slice:      "app",
		MountPath:  dir,
		BaseCommit: "sha256:1234",
	}
	if err := WriteRecord(app, deps, rec); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	prevIsMounted := IsMounted
	IsMounted = func(p string) bool {
		if p == dir {
			calls.Add(1)
		}
		return true
	}
	t.Cleanup(func() { IsMounted = prevIsMounted })

	err = RunMount(app, deps, context.Background(), clibase.Options{}, "acme:app", dir, "", true, false, nil, nil, "")
	if !clibase.IsUserErrorCode(err, "already_mounted") {
		t.Fatalf("RunMount err = %v, want already_mounted", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("IsMounted(%q) called %d times, want 1", dir, got)
	}
}

func TestParseAndMergeRedirects(t *testing.T) {
	id, err := mountd.NewID()
	if err != nil {
		t.Fatal(err)
	}
	rec := mountd.Record{
		ID:        id,
		Account:   "acme",
		Slice:     "app",
		MountPath: filepath.Join(t.TempDir(), "mnt"),
	}
	parsed, err := ParseFlagRedirects([]string{"acme/app/target", "acme/app/node_modules", "acme/app/target"})
	if err != nil {
		t.Fatalf("ParseFlagRedirects: %v", err)
	}
	if len(parsed) != 2 || parsed[0].Path != "acme/app/node_modules" || parsed[1].Path != "acme/app/target" {
		t.Fatalf("parsed = %+v, want sorted deduplicated 2 entries", parsed)
	}
	merged, added, changed, err := MergeRedirects(rec, parsed)
	if err != nil || !changed || len(merged) != 2 || len(added) != 2 {
		t.Fatalf("MergeRedirects = (%+v, %+v, %v, %v)", merged, added, changed, err)
	}
	rec.Redirects = merged
	if _, _, _, overlapErr := MergeRedirects(rec, []mountd.Redirect{{Path: "acme/app/node_modules/sub", Type: mountd.RedirectTypeAuto}}); !clibase.IsUserErrorCode(overlapErr, "invalid_redirect_path") {
		t.Fatalf("overlap err = %v, want invalid_redirect_path", overlapErr)
	}
}

func TestMountRedirectOfflineSecurityAndLifecycle(t *testing.T) {
	home := t.TempDir()
	mountDir := filepath.Join(t.TempDir(), "mnt")
	if err := os.MkdirAll(mountDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cache, err := clientcache.New(filepath.Join(t.TempDir(), "cache"))
	if err != nil {
		t.Fatal(err)
	}
	app := newFakeApp(t, home, mountDir, nil)
	deps := Deps{
		Home:        home,
		ObjectCache: func() (*clientcache.ObjectCache, error) { return cache, nil },
	}
	id, err := mountd.NewID()
	if err != nil {
		t.Fatal(err)
	}
	rec := mountd.Record{
		ID:            id,
		Account:       "acme",
		Slice:         "app",
		MountPath:     mountDir,
		BaseCommit:    "commit-1",
		Files:         2,
		IncludedPaths: []string{"/acme/app"},
	}
	if err := WriteRecord(app, deps, rec); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{"..", "../escape", "/", ".gs", ".gs/state.json", "acme/.gs/x", "."} {
		err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "redirect", "add", bad})
		if !clibase.IsUserErrorCode(err, "invalid_redirect_path") {
			t.Fatalf("mount redirect add %q err = %v, want invalid_redirect_path", bad, err)
		}
	}

	app.stdout.Reset()
	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "redirect", "add", "acme/app/build", "--type", "symlink", "--json"}); err != nil {
		t.Fatalf("offline redirect add failed: %v", err)
	}
	var added RedirectChangeOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &added); err != nil {
		t.Fatalf("invalid add JSON: %v\n%s", err, app.stdout.String())
	}
	if added.Path != "acme/app/build" || added.Action != "added" || added.Mounted || len(added.Redirects) != 1 {
		t.Fatalf("unexpected offline add output: %+v", added)
	}

	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "redirect", "add", "acme/app/build/sub"}); !clibase.IsUserErrorCode(err, "invalid_redirect_path") {
		t.Fatalf("overlapping redirect err = %v, want invalid_redirect_path", err)
	}

	app.stdout.Reset()
	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "redirect", "list", rec.MountPath, "--json"}); err != nil {
		t.Fatalf("offline redirect list failed: %v", err)
	}
	var listed RedirectListOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &listed); err != nil {
		t.Fatalf("invalid list JSON: %v", err)
	}
	if len(listed.Redirects) != 1 || listed.Redirects[0].State != mountd.RedirectStateNotMounted {
		t.Fatalf("unexpected offline list: %+v", listed)
	}

	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "redirect", "fixup", rec.MountPath}); !clibase.IsUserErrorCode(err, "not_mounted") {
		t.Fatalf("offline fixup err = %v, want not_mounted", err)
	}

	app.stdout.Reset()
	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "redirect", "remove", "acme/app/build", "--json"}); err != nil {
		t.Fatalf("offline redirect remove failed: %v", err)
	}
	var removed RedirectChangeOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &removed); err != nil {
		t.Fatalf("invalid remove JSON: %v", err)
	}
	if removed.Action != "removed" || len(removed.Redirects) != 0 {
		t.Fatalf("unexpected remove output: %+v", removed)
	}
}

func TestMountListStatusAndDiscard(t *testing.T) {
	home := t.TempDir()
	mountDir := filepath.Join(t.TempDir(), "mnt")
	app := newFakeApp(t, home, home, nil)
	deps := Deps{Home: home}

	prevIsMounted := IsMounted
	IsMounted = func(string) bool { return false }
	t.Cleanup(func() { IsMounted = prevIsMounted })

	id, err := mountd.NewID()
	if err != nil {
		t.Fatal(err)
	}
	rec := mountd.Record{
		ID:            id,
		Account:       "acme",
		Slice:         "app",
		MountPath:     mountDir,
		BaseCommit:    "sha256:0123456789abcdef",
		Files:         3,
		IncludedPaths: []string{"/acme/app"},
	}
	if err := WriteRecord(app, deps, rec); err != nil {
		t.Fatal(err)
	}

	app.stdout.Reset()
	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "list", "--json"}); err != nil {
		t.Fatalf("mount list --json failed: %v", err)
	}
	var listResp struct {
		Workspaces []ListEntry `json:"workspaces"`
	}
	if err := json.Unmarshal(app.stdout.Bytes(), &listResp); err != nil {
		t.Fatalf("invalid list JSON: %v", err)
	}
	if len(listResp.Workspaces) != 1 || listResp.Workspaces[0].ID != id || listResp.Workspaces[0].FilesUnder != "./acme/app" {
		t.Fatalf("unexpected list response: %+v", listResp)
	}

	app.stdout.Reset()
	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "status", id, "--json"}); err != nil {
		t.Fatalf("mount status --json failed: %v", err)
	}
	var statusResp map[string]any
	if err := json.Unmarshal(app.stdout.Bytes(), &statusResp); err != nil {
		t.Fatalf("invalid status JSON: %v", err)
	}
	if statusResp["id"] != id || statusResp["mounted"] != false {
		t.Fatalf("unexpected status response: %+v", statusResp)
	}

	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "discard", id}); !clibase.IsUserErrorCode(err, "confirmation_required") {
		t.Fatalf("mount discard without --yes err = %v, want confirmation_required", err)
	}
	app.stdout.Reset()
	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "discard", id, "--yes", "--json"}); err != nil {
		t.Fatalf("mount discard --yes --json failed: %v", err)
	}
	if _, err := ReadRecord(app, deps, id); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected discarded record to be removed, got err = %v", err)
	}
}

func TestUserConfigCacheReloadsOnChange(t *testing.T) {
	home := t.TempDir()
	app := newFakeApp(t, home, home, nil)
	cfgPath := app.UserConfigPath()
	if err := workspace.WriteJSONFile(cfgPath, workspace.UserConfig{ServerAddr: "a:443", Token: "tok-1"}, 0o600); err != nil {
		t.Fatal(err)
	}
	cache := NewUserConfigCache(app)
	got, err := cache.Get()
	if err != nil || got.Token != "tok-1" {
		t.Fatalf("first Get = (%+v, %v), want tok-1", got, err)
	}
	got2, err := cache.Get()
	if err != nil || got2.Token != "tok-1" {
		t.Fatalf("second Get = (%+v, %v), want tok-1", got2, err)
	}
	if app.reads.Load() != 1 {
		t.Fatalf("ReadUserConfig called %d times, want 1 (cached)", app.reads.Load())
	}
	if err := workspace.WriteJSONFile(cfgPath, workspace.UserConfig{ServerAddr: "b:443", Token: "tok-2-longer"}, 0o600); err != nil {
		t.Fatal(err)
	}
	got3, err := cache.Get()
	if err != nil || got3.Token != "tok-2-longer" {
		t.Fatalf("reloaded Get = (%+v, %v), want tok-2-longer", got3, err)
	}
	if app.reads.Load() != 2 {
		t.Fatalf("ReadUserConfig called %d times, want 2", app.reads.Load())
	}
}

func TestApplyAncestorEditsDeltaAndSnapshotDigest(t *testing.T) {
	manifest, err := lazyfs.NewManifest("commit-1", []lazyfs.BaseEntry{
		{Path: "/acme/app/a.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 5, ContentHash: "sha256:aaa"},
		{Path: "/acme/app/dir/b.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 5, ContentHash: "sha256:bbb"},
	})
	if err != nil {
		t.Fatal(err)
	}
	snap := ManifestSnapshot(manifest)
	if got := SnapshotDigest(snap); got != mountd.ManifestDigest(manifest) {
		t.Fatalf("SnapshotDigest = %q, want %q", got, mountd.ManifestDigest(manifest))
	}

	ws := workspace.Config{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}}
	delta, err := ApplyAncestorEditsDelta(ws, []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/app/c.txt", ContentHash: "sha256:ccc", Mode: 0o100644},
		{Op: "rename", OldPath: "/acme/app/a.txt", Path: "/acme/app/a2.txt"},
		{Op: "delete", Path: "/acme/app/dir"},
	}, func() (*lazyfs.Manifest, error) { return manifest, nil }, nil, false)
	if err != nil {
		t.Fatalf("ApplyAncestorEditsDelta: %v", err)
	}
	if delta["/acme/app/a.txt"] != nil {
		t.Fatalf("expected /acme/app/a.txt deleted, got %+v", delta["/acme/app/a.txt"])
	}
	if delta["/acme/app/a2.txt"] == nil || delta["/acme/app/a2.txt"].ContentHash != "sha256:aaa" {
		t.Fatalf("expected /acme/app/a2.txt moved, got %+v", delta["/acme/app/a2.txt"])
	}
	if delta["/acme/app/dir/b.txt"] != nil {
		t.Fatalf("expected /acme/app/dir/b.txt deleted with dir, got %+v", delta["/acme/app/dir/b.txt"])
	}
	if delta["/acme/app/c.txt"] == nil || delta["/acme/app/c.txt"].ContentHash != "sha256:ccc" {
		t.Fatalf("expected /acme/app/c.txt upserted, got %+v", delta["/acme/app/c.txt"])
	}
}

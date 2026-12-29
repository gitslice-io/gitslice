package changeset

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type stubApp struct {
	stdin  io.Reader
	stdout *bytes.Buffer
	stderr *bytes.Buffer
	cwd    string
	home   string
	env    map[string]string
}

func newStubApp() *stubApp {
	return &stubApp{
		stdin:  strings.NewReader(""),
		stdout: &bytes.Buffer{},
		stderr: &bytes.Buffer{},
		cwd:    ".",
		home:   ".",
	}
}

func (a *stubApp) Stdin() io.Reader                       { return a.stdin }
func (a *stubApp) Stdout() io.Writer                      { return a.stdout }
func (a *stubApp) Stderr() io.Writer                      { return a.stderr }
func (a *stubApp) Cwd() string                            { return a.cwd }
func (a *stubApp) HomeDir() string                        { return a.home }
func (a *stubApp) UserConfigPath() string                 { return filepath.Join(a.home, "config.json") }
func (a *stubApp) Version() string                        { return "test" }
func (a *stubApp) Getenv(key string) string               { return a.env[key] }
func (a *stubApp) ColorEnabled(opts clibase.Options) bool { return false }
func (a *stubApp) ReadUserConfig() (workspace.UserConfig, error) {
	return workspace.UserConfig{}, nil
}
func (a *stubApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return workspace.UserConfig{}, nil
}
func (a *stubApp) WriteUserConfig(workspace.UserConfig) error { return nil }
func (a *stubApp) ReadWorkspaceConfig() (workspace.Config, error) {
	return workspace.Config{}, clibase.UserError("not_in_workspace", "not in workspace", "")
}
func (a *stubApp) ResolveCommitLogPath(raw string) (string, error) { return raw, nil }
func (a *stubApp) WithSession(context.Context, func(clibase.Session) error) error {
	return nil
}
func (a *stubApp) DialServer(context.Context, string) (*grpc.ClientConn, error) {
	return nil, nil
}
func (a *stubApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return clibase.WriteJSONOutput(a.stdout, opts, v)
}

func TestCommandTreeFlagsAndSchemaAnnotations(t *testing.T) {
	app := newStubApp()
	opts := &clibase.Options{Format: "text"}
	csCmd := NewCSCommand(app, opts, Deps{})
	if csCmd.Name() != "cs" {
		t.Fatalf("csCmd.Name() = %q, want cs", csCmd.Name())
	}
	if !reflect.DeepEqual(csCmd.Aliases, []string{"changeset"}) {
		t.Fatalf("csCmd.Aliases = %v, want [changeset]", csCmd.Aliases)
	}
	if csCmd.Annotations[clibase.SchemaGroupAnnotation] != "true" {
		t.Fatal("expected csCmd to be marked as schema group")
	}

	wantSubs := []string{
		"create", "capture", "update", "submit", "status", "show", "link",
		"explain", "versions", "diff", "approve", "check", "checks", "allow-secrets", "approve-ci",
		"abandon", "list", "edit", "collaborators", "handoff",
	}
	for _, name := range wantSubs {
		sub, _, err := csCmd.Find([]string{name})
		if err != nil || sub == nil || sub.Name() != name {
			t.Fatalf("expected subcommand %q under cs, got sub=%v err=%v", name, sub, err)
		}
	}
	for _, excluded := range []string{"create", "update", "submit", "diff"} {
		sub, _, _ := csCmd.Find([]string{excluded})
		if sub.Annotations[clibase.SchemaExcludedAnnotation] != "true" {
			t.Fatalf("expected cs %s to be marked schema-excluded", excluded)
		}
	}

	top := NewTopLevelCommands(app, opts, Deps{})
	if len(top) != 5 {
		t.Fatalf("len(NewTopLevelCommands) = %d, want 5", len(top))
	}
	wantTop := []struct {
		name   string
		hidden bool
	}{
		{"push", false},
		{"land", false},
		{"create", true},
		{"modify", true},
		{"submit", true},
	}
	for i, w := range wantTop {
		if top[i].Name() != w.name || top[i].Hidden != w.hidden {
			t.Fatalf("top[%d] = (%q, hidden=%v), want (%q, hidden=%v)", i, top[i].Name(), top[i].Hidden, w.name, w.hidden)
		}
	}
	pushCmd := top[0]
	for _, flagName := range []string{"new", "message", "description", "land", "submit", "all", "if-changed", "yes", "wait", "auto-merge"} {
		if pushCmd.Flags().Lookup(flagName) == nil {
			t.Fatalf("push missing flag --%s", flagName)
		}
	}
	if f := pushCmd.Flags().ShorthandLookup("m"); f == nil || f.Name != "message" {
		t.Fatalf("push -m shorthand = %v, want message", f)
	}
	if f := pushCmd.Flags().ShorthandLookup("d"); f == nil || f.Name != "description" {
		t.Fatalf("push -d shorthand = %v, want description", f)
	}
	landCmd := top[1]
	for _, flagName := range []string{"no-push", "wait", "status", "list", "cancel", "auto-merge", "override-check", "override-reason"} {
		if landCmd.Flags().Lookup(flagName) == nil {
			t.Fatalf("land missing flag --%s", flagName)
		}
	}
	if f := top[2].Flags().ShorthandLookup("d"); f == nil || f.Name != "description" {
		t.Fatalf("create -d shorthand = %v, want description", f)
	}
	csCreate, _, _ := csCmd.Find([]string{"create"})
	if f := csCreate.Flags().ShorthandLookup("d"); f == nil || f.Name != "description" {
		t.Fatalf("cs create -d shorthand = %v, want description", f)
	}
}

func TestChangesetDescriptionFlag(t *testing.T) {
	got, err := ChangesetDescriptionFlag(nil, "inline body", "")
	if err != nil || got != "inline body" {
		t.Fatalf("inline = (%q, %v)", got, err)
	}
	if _, err := ChangesetDescriptionFlag(nil, "inline", "file.md"); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("both flags err = %v, want invalid_args", err)
	}
	if _, err := ChangesetDescriptionFlag(nil, "", "-"); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("nil stdin err = %v, want invalid_args", err)
	}
	got, err = ChangesetDescriptionFlag(strings.NewReader("from stdin\n"), "", "-")
	if err != nil || got != "from stdin\n" {
		t.Fatalf("stdin = (%q, %v)", got, err)
	}
	p := filepath.Join(t.TempDir(), "desc.md")
	if err := os.WriteFile(p, []byte("from file"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = ChangesetDescriptionFlag(nil, "", p)
	if err != nil || got != "from file" {
		t.Fatalf("file = (%q, %v)", got, err)
	}
	if _, err := ChangesetDescriptionFlag(nil, "", filepath.Join(t.TempDir(), "missing.md")); !clibase.IsUserErrorCode(err, "description_unreadable") {
		t.Fatalf("missing file err = %v, want description_unreadable", err)
	}
}

func TestEmptyChangesetOptionsAndNothingToChange(t *testing.T) {
	if err := (EmptyChangesetOptions{IfChanged: true, AllowEmpty: true}).Validate(); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("Validate(both) = %v, want invalid_args", err)
	}
	app := newStubApp()
	if err := NothingToChange(app, clibase.Options{Format: "text"}, false); !clibase.IsUserErrorCode(err, "nothing_to_change") {
		t.Fatalf("NothingToChange(false) = %v, want nothing_to_change", err)
	}
	if err := NothingToChange(app, clibase.Options{Format: "text"}, true); err != nil {
		t.Fatalf("NothingToChange(true, text) = %v", err)
	}
	if !strings.Contains(app.stdout.String(), "nothing changed; no changeset created") {
		t.Fatalf("stdout = %q", app.stdout.String())
	}
	app.stdout.Reset()
	if err := NothingToChange(app, clibase.Options{Format: "json"}, true); err != nil {
		t.Fatalf("NothingToChange(true, json) = %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(app.stdout.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal json: %v", err)
	}
	if payload["created"] != false || payload["reason"] != "nothing_to_change" {
		t.Fatalf("payload = %#v", payload)
	}
}

func TestRequiredCommandMessage(t *testing.T) {
	app := newStubApp()
	app.stdin = strings.NewReader("ignored\n")
	if _, err := RequiredCommandMessage(app, clibase.Options{NonInteractive: true}, "", "Title: ", "create requires --message", "Run gs create --message <title>."); !clibase.IsUserErrorCode(err, "message_required") {
		t.Fatalf("err = %v, want message_required", err)
	}
	val, err := RequiredCommandMessage(app, clibase.Options{NonInteractive: true}, "  hello  ", "Title: ", "create requires --message", "")
	if err != nil || val != "hello" {
		t.Fatalf("val=%q err=%v, want hello", val, err)
	}
}

func TestEditReviewHelpers(t *testing.T) {
	base := workspace.BaseSnapshot{
		Files: map[string]workspace.BaseSnapshotFile{
			"/acme/app/main.go":  {Path: "/acme/app/main.go"},
			"/acme/app/lib/a.go": {Path: "/acme/app/lib/a.go"},
		},
	}
	edits := []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/app/lib/b.go"},
		{Op: "upsert", Path: "/acme/app/main.go"},
		{Op: "upsert", Path: "/acme/app/docs/a.md"},
		{Op: "upsert", Path: "/acme/app/docs/deep/b.md"},
		{Op: "upsert", Path: "/acme/app/tools/run.sh"},
		{Op: "delete", Path: "/acme/app/lib/a.go"},
	}
	got := NewDirAdditions(edits, base, []string{"/acme/app"})
	if len(got) != 2 || got[0].Path != "/acme/app/docs" || got[0].Files != 2 || got[1].Path != "/acme/app/tools" || got[1].Files != 1 {
		t.Fatalf("NewDirAdditions = %+v", got)
	}
	if !RepeatsSlicePath("/acme/app/acme/app/src/a.go", []string{"/acme/app"}) {
		t.Fatal("expected repeated slice path detection")
	}
	if RepeatsSlicePath("/acme/app/src/acme.go", []string{"/acme/app"}) {
		t.Fatal("unexpected repeated slice path")
	}

	app := newStubApp()
	ws := workspace.Config{IncludedPaths: []string{"/acme/app"}}
	repEdits := []*corev1.FileEdit{{Op: "upsert", Path: "/acme/app/acme/app/a.go"}}
	err := ReviewEdits(app, clibase.Options{}, ws, base, ReviewOptions{})(repEdits)
	if !clibase.IsUserErrorCode(err, "repeated_slice_path") {
		t.Fatalf("ReviewEdits repeated err = %v, want repeated_slice_path", err)
	}
	if err := ReviewEdits(app, clibase.Options{}, ws, base, ReviewOptions{Yes: true})(repEdits); err != nil {
		t.Fatalf("ReviewEdits --yes err = %v", err)
	}

	app.stdin = strings.NewReader("y\n")
	if err := AskToAddFiles(app); err != nil {
		t.Fatalf("AskToAddFiles(y) = %v", err)
	}
	app.stdin = strings.NewReader("n\n")
	if err := AskToAddFiles(app); !clibase.IsUserErrorCode(err, "cancelled") {
		t.Fatalf("AskToAddFiles(n) = %v, want cancelled", err)
	}
}

func TestCaptureSummaryAndDiagnostics(t *testing.T) {
	got := CaptureResult{Outcome: CaptureCaptured, ChangesetID: "cs_abcdef1234567890", PatchsetNumber: 3}.Summary()
	want := "captured changeset abcdef1234 v3"
	if got != want {
		t.Fatalf("Summary() = %q, want %q", got, want)
	}

	app := newStubApp()
	WriteCaptureDiagnostics(app, CaptureDiagnostics{
		Result:       "captured",
		ChangedPaths: 4,
		Snapshot: worktree.SnapshotEditsStats{
			Scan:  worktree.ScanStats{FileCount: 10, ByteCount: 512, HashWorkers: 2, WalkDuration: 2 * time.Millisecond, HashDuration: 3 * time.Millisecond},
			Blobs: transfer.AttachStats{RequiredBlobs: 3, AvailableBlobs: 1, UploadedBlobs: 2, UploadedBytes: 256, UploadWorkers: 2, StatusDuration: time.Millisecond, UploadDuration: 4 * time.Millisecond},
		},
		ChecksDuration: 5 * time.Millisecond,
		UpdateDuration: 6 * time.Millisecond,
		TotalDuration:  20 * time.Millisecond,
	})
	if !strings.Contains(app.stderr.String(), "result=captured files=10 hashed_bytes=512 changed_paths=4") {
		t.Fatalf("diagnostics = %q", app.stderr.String())
	}
}

func TestPrintAndSelectorHelpers(t *testing.T) {
	cs := &corev1.Changeset{
		Id:                    "cs_1234567890abcdef",
		Status:                "draft",
		Title:                 "Add feature",
		Description:           "line 1\n\nline 2",
		Author:                "alice",
		AuthoringSlice:        &corev1.SliceRef{Account: "acme", Slice: "app"},
		CurrentPatchsetId:     "ps_2",
		CurrentPatchsetNumber: 2,
		AffectedPaths:         []string{"/acme/app/a.go"},
		Patchsets: []*corev1.Patchset{
			{Id: "ps_1", Number: 1, ChangedPaths: []string{"/acme/app/a.go"}},
			{Id: "ps_2", Number: 2, ChangedPaths: []string{"/acme/app/a.go", "/acme/app/b.go"}, SubmitRequirements: &corev1.SubmitRequirements{RequiredApprovals: 1, RequiredChecks: []string{"ci/test"}}},
		},
	}
	var out bytes.Buffer
	PrintChangesetDetails(&out, cs, true)
	text := out.String()
	for _, want := range []string{
		"changeset: 1234567890",
		"title: Add feature",
		"  line 1\n\n  line 2",
		"authoring_slice: acme/app",
		"revision: v2",
		"revisions:\n",
		"  v1 changed=1",
		"  v2 current changed=2",
		"required_approvals: 1",
		"required_checks: ci/test",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("PrintChangesetDetails missing %q:\n%s", want, text)
		}
	}
	out.Reset()
	PrintChangesetOneLine(&out, cs)
	if !strings.Contains(out.String(), "1234567890 draft v2 Add feature") {
		t.Fatalf("PrintChangesetOneLine = %q", out.String())
	}

	if got := CurrentPatchset(cs); got == nil || got.Id != "ps_2" {
		t.Fatalf("CurrentPatchset = %v, want ps_2", got)
	}
	if suggested, hint := ReflectionHintForChangeset(cs); !suggested || !strings.Contains(hint, "2 patchsets") {
		t.Fatalf("ReflectionHintForChangeset = (%v, %q)", suggested, hint)
	}
	if got := ChangedPathsFromEdits([]*corev1.FileEdit{
		{Op: "rename", OldPath: "/b", Path: "/c"},
		{Op: "upsert", Path: "/a"},
	}); !reflect.DeepEqual(got, []string{"/a", "/b", "/c"}) {
		t.Fatalf("ChangedPathsFromEdits = %v", got)
	}
	if !SameChangesetSelector("1234567890", "cs_1234567890abcdef") {
		t.Fatal("expected SameChangesetSelector prefix match")
	}
	if DisplaySubmitBlockedReason("NeedsRestack") != "needs base update" {
		t.Fatalf("DisplaySubmitBlockedReason(NeedsRestack) = %q", DisplaySubmitBlockedReason("NeedsRestack"))
	}
	if DisplaySubmitBlockedReason("BlockedOnStackParent") != "base changeset has not landed" {
		t.Fatalf("DisplaySubmitBlockedReason(BlockedOnStackParent) = %q", DisplaySubmitBlockedReason("BlockedOnStackParent"))
	}
}

func TestSubmitAndWaitHelpers(t *testing.T) {
	merged := &corev1.Changeset{
		CurrentPatchsetId: "ps_2",
		Patchsets: []*corev1.Patchset{
			{Id: "ps_1", Kind: "author"},
			{Id: "ps_2", Kind: model.SubmitMergeKind},
		},
	}
	if !LandedByServerMerge(merged, "ps_1") {
		t.Fatal("expected LandedByServerMerge true for submit merge")
	}
	if LandedByServerMerge(merged, "ps_2") {
		t.Fatal("expected LandedByServerMerge false when submitted == current")
	}
	for _, tc := range []struct {
		reason string
		want   string
	}{
		{`required check "gitslice/test" has no result`, "gitslice/test"},
		{`conflict: required check "payment/unit" has not completed yet`, "payment/unit"},
		{`conflict: required check "payment/unit" status is pending`, "payment/unit"},
		{`conflict: required check "payment/unit" status is queued`, "payment/unit"},
		{`conflict: required check "payment/unit" status is running`, "payment/unit"},
		{`conflict: required check "payment/unit" status is failed`, ""},
	} {
		if got := PendingRequiredCheckName(tc.reason); got != tc.want {
			t.Fatalf("PendingRequiredCheckName(%q) = %q, want %q", tc.reason, got, tc.want)
		}
	}
	if got := FormatCheckRunDuration(500); got != "500ms" {
		t.Fatalf("FormatCheckRunDuration(500) = %q", got)
	}
	if got := FormatCheckRunDuration(2500); got != "2.5s" {
		t.Fatalf("FormatCheckRunDuration(2500) = %q", got)
	}
	if !IsFailedCheckStatus("FAILED") || !IsFailedCheckStatus("errored") || !IsFailedCheckStatus("timed_out") || IsFailedCheckStatus("passed") {
		t.Fatal("unexpected IsFailedCheckStatus result")
	}

	cfg := resolveWaitConfig(&WaitConfig{PublishSteps: []time.Duration{10 * time.Millisecond}, DraftPublishCap: 50 * time.Millisecond})
	if got := cfg.PublishPollDelay(0, "pending_publish"); got != 10*time.Millisecond {
		t.Fatalf("step 0 delay = %v", got)
	}
	if got := cfg.PublishPollDelay(1, "draft"); got != 50*time.Millisecond {
		t.Fatalf("draft cap delay = %v", got)
	}

	var stderr bytes.Buffer
	watch := NewCheckProgressWatch(&stderr)
	watch.WaitAll = true
	required := map[string]bool{"test": true, "build": true}
	if err := watch.Observe("cs_abc12345670000", "test", required, []*corev1.CheckVerdict{
		{CheckKey: "test", Status: "failed", Required: true, ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_1"}},
		{CheckKey: "build", Status: "running", Required: true, ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_2"}},
	}); err != nil {
		t.Fatalf("WaitAll returned early: %v", err)
	}
	err := watch.Observe("cs_abc12345670000", "test", required, []*corev1.CheckVerdict{
		{CheckKey: "test", Status: "failed", Required: true, ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_1"}},
		{CheckKey: "build", Status: "failed", Required: true, ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_2"}},
	})
	if !clibase.IsUserErrorCode(err, "required_check_failed") || len(watch.FailedVerdicts) != 2 {
		t.Fatalf("Observe err=%v failedVerdicts=%d", err, len(watch.FailedVerdicts))
	}

	id, user := SplitOptionalChangesetAndUserArgs([]string{"alice"})
	if id != "" || user != "alice" {
		t.Fatalf("SplitOptionalChangesetAndUserArgs(1) = (%q, %q)", id, user)
	}
	id, user = SplitOptionalChangesetAndUserArgs([]string{"cs_1", "alice"})
	if id != "cs_1" || user != "alice" {
		t.Fatalf("SplitOptionalChangesetAndUserArgs(2) = (%q, %q)", id, user)
	}
	if got := NonNilCollaborators(nil); got == nil || len(got) != 0 {
		t.Fatalf("NonNilCollaborators(nil) = %#v", got)
	}
}

package fs

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestMatchesUploadExclude(t *testing.T) {
	patterns := []string{
		".DS_Store",
		"node_modules",
		"dist/",
		"native-host/run-native-host.sh",
		"*.log",
		"test/**/*.tmp",
	}

	cases := []struct {
		rel   string
		isDir bool
		want  bool
	}{
		{".DS_Store", false, true},
		{"sub/.DS_Store", false, true},
		{"node_modules", true, true},
		{"web/node_modules/pkg/index.js", false, true},
		{"dist", true, true},
		{"dist/app.js", false, true},
		{"native-host/run-native-host.sh", false, true},
		{"native-host/host.mjs", false, false},
		{"debug.log", false, true},
		{"logs/error.log", false, true},
		{"test/unit/a.tmp", false, true},
		{"test/a.tmp", false, true},
		{"test/unit/a.mjs", false, false},
		{"README.md", false, false},
	}

	for _, tc := range cases {
		got := MatchesUploadExclude(tc.rel, tc.isDir, patterns)
		if got != tc.want {
			t.Errorf("MatchesUploadExclude(%q, isDir=%v) = %v, want %v", tc.rel, tc.isDir, got, tc.want)
		}
	}
}

func TestBuildLocalUploadPlanExcludesDirectoriesAndSymlinksInsideThem(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "keep.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, ".DS_Store"), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	nmDir := filepath.Join(src, "node_modules", ".bin")
	if err := os.MkdirAll(nmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Symlink inside excluded dir must not cause BuildLocalUploadPlan to error.
	if err := os.Symlink("/nonexistent/target", filepath.Join(nmDir, "tool")); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(src, "native-host")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "host.mjs"), []byte("host"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "run-native-host.sh"), []byte("#!/bin/sh"), 0o755); err != nil {
		t.Fatal(err)
	}

	slice := &corev1.Slice{
		Ref:        &corev1.SliceRef{Account: "nic", Slice: "home"},
		Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/nic"}},
	}
	plan, err := BuildLocalUploadPlan(slice, src, "/nic/app", true, []string{
		".DS_Store",
		"node_modules",
		"native-host/run-native-host.sh",
	})
	if err != nil {
		t.Fatalf("BuildLocalUploadPlan failed: %v", err)
	}
	var got []string
	for _, f := range plan.Files {
		got = append(got, f.RemotePath)
	}
	want := []string{"/nic/app/keep.txt", "/nic/app/native-host/host.mjs"}
	if !slices.Equal(got, want) {
		t.Fatalf("plan files = %v, want %v", got, want)
	}
}

func TestComputeUploadDiff(t *testing.T) {
	plan := LocalUploadPlan{
		RemoteRoot: "/nic/app",
		IsDir:      true,
		Files: []LocalUploadFile{
			{RemotePath: "/nic/app/same.txt", ContentHash: "sha256:aaa", Mode: 0o100644},
			{RemotePath: "/nic/app/mod.txt", ContentHash: "sha256:bbb2", Mode: 0o100644},
			{RemotePath: "/nic/app/exec.sh", ContentHash: "sha256:ccc", Mode: 0o100755},
			{RemotePath: "/nic/app/new.txt", ContentHash: "sha256:ddd", Mode: 0o100644},
		},
	}
	remote := map[string]*corev1.TreeEntry{
		"/nic/app":            {Path: "/nic/app", Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY},
		"/nic/app/same.txt":   {Path: "/nic/app/same.txt", Kind: corev1.EntryKind_ENTRY_KIND_FILE, ContentHash: "sha256:aaa", Mode: 0o100644},
		"/nic/app/mod.txt":    {Path: "/nic/app/mod.txt", Kind: corev1.EntryKind_ENTRY_KIND_FILE, ContentHash: "sha256:bbb1", Mode: 0o100644},
		"/nic/app/exec.sh":    {Path: "/nic/app/exec.sh", Kind: corev1.EntryKind_ENTRY_KIND_FILE, ContentHash: "sha256:ccc", Mode: 0o100644},
		"/nic/app/orphan.txt": {Path: "/nic/app/orphan.txt", Kind: corev1.EntryKind_ENTRY_KIND_FILE, ContentHash: "sha256:eee", Mode: 0o100644},
	}

	diff := ComputeUploadDiff(plan, remote, false, true)
	if diff.UnchangedCount != 1 {
		t.Fatalf("UnchangedCount = %d, want 1", diff.UnchangedCount)
	}
	if !slices.Equal(diff.AddedPaths, []string{"/nic/app/new.txt"}) {
		t.Fatalf("AddedPaths = %v", diff.AddedPaths)
	}
	if !slices.Equal(diff.ModifiedPaths, []string{"/nic/app/exec.sh", "/nic/app/mod.txt"}) {
		t.Fatalf("ModifiedPaths = %v", diff.ModifiedPaths)
	}
	if !slices.Equal(diff.DeletedPaths, []string{"/nic/app/orphan.txt"}) {
		t.Fatalf("DeletedPaths = %v", diff.DeletedPaths)
	}

	forced := ComputeUploadDiff(plan, remote, true, false)
	if forced.UnchangedCount != 0 || len(forced.ToUpload) != 4 || len(forced.DeletedPaths) != 0 {
		t.Fatalf("unexpected forced diff: %+v", forced)
	}
}

func TestNormalizeHomePath(t *testing.T) {
	slice := &corev1.Slice{
		Ref:        &corev1.SliceRef{Account: "nic", Slice: "home"},
		Definition: &corev1.SliceDefinition{IncludedPaths: []string{"/nic"}},
	}
	if got, err := NormalizeHomePath(slice, "/nic", true); err != nil || got != "/nic" {
		t.Fatalf("NormalizeHomePath(/nic, allowRoot=true) = (%q, %v)", got, err)
	}
	if _, err := NormalizeMutationPath(slice, "/nic"); !clibase.IsUserErrorCode(err, "invalid_path") {
		t.Fatalf("NormalizeMutationPath(/nic) err = %v, want invalid_path", err)
	}
	if _, err := NormalizeHomePath(slice, "relative/path", true); !clibase.IsUserErrorCode(err, "invalid_path") {
		t.Fatalf("NormalizeHomePath(relative) err = %v, want invalid_path", err)
	}
	if _, err := NormalizeHomePath(slice, "/other/file.txt", true); !clibase.IsUserErrorCode(err, "outside_home") {
		t.Fatalf("NormalizeHomePath(/other/file.txt) err = %v, want outside_home", err)
	}
	if got, err := NormalizeMutationPath(slice, "/nic/notes/a.md"); err != nil || got != "/nic/notes/a.md" {
		t.Fatalf("NormalizeMutationPath(/nic/notes/a.md) = (%q, %v)", got, err)
	}
}

func TestNewCommandStructureAndSchema(t *testing.T) {
	opts := &clibase.Options{}
	cmd := NewCommand(nil, opts, Deps{})
	if cmd.Use != "fs" {
		t.Fatalf("Use = %q, want fs", cmd.Use)
	}
	if !slices.Equal(cmd.Aliases, []string{"file"}) {
		t.Fatalf("Aliases = %v, want [file]", cmd.Aliases)
	}
	if !clibase.IsSchemaGroupCommand(cmd) {
		t.Fatalf("fs command should be marked as schema group")
	}
	if cmd.PersistentFlags().Lookup("no-submit") == nil {
		t.Fatalf("missing persistent --no-submit flag")
	}

	wantSubs := []string{"cat", "diff", "ls", "mkdir", "mv", "rm", "touch", "upload", "write"}
	var gotSubs []string
	for _, sub := range cmd.Commands() {
		gotSubs = append(gotSubs, sub.Name())
	}
	slices.Sort(gotSubs)
	if !slices.Equal(gotSubs, wantSubs) {
		t.Fatalf("subcommands = %v, want %v", gotSubs, wantSubs)
	}

	diffCmd, _, err := cmd.Find([]string{"diff"})
	if err != nil {
		t.Fatalf("find diff: %v", err)
	}
	if typ, ok := clibase.SchemaOutputTypeForCommand(diffCmd); !ok || typ.Name() != "DiffOutput" {
		t.Fatalf("diff schema output type = (%v, %v), want DiffOutput", typ, ok)
	}
}

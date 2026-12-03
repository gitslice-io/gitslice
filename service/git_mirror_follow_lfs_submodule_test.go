package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gitslice.io/gitslice/internal/gitmirror"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func writeLocalLFSObject(t *testing.T, bareRepoDir string, data []byte) []byte {
	t.Helper()
	sum := sha256.Sum256(data)
	oid := hex.EncodeToString(sum[:])
	objPath := filepath.Join(bareRepoDir, "lfs", "objects", oid[:2], oid[2:4], oid)
	if err := os.MkdirAll(filepath.Dir(objPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(objPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return []byte(fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oid, len(data)))
}

func TestGitMirrorFollowerLFSAndSubmodulesEndToEnd(t *testing.T) {
	ctx := context.Background()
	mem, h := newSliceMemberHandlers(t)
	now := time.Date(2026, 12, 3, 14, 0, 0, 0, time.UTC)
	mem.GitMirrors.Now = func() time.Time { return now }
	alice := subjectCtx("user_alice")

	tmp := t.TempDir()
	// Place both bare repos as siblings so relative URL "../lib.git" resolves cleanly!
	subRemote := filepath.Join(tmp, "lib.git")
	subWork := filepath.Join(tmp, "lib-work")
	appRemote := filepath.Join(tmp, "app.git")
	appWork := filepath.Join(tmp, "app-work")

	// 1. Seed submodule repo with lib.go + an LFS binary inside the submodule.
	subLFSBytes := []byte("submodule-lfs-binary-\x00\x01\x02\x03")
	runGitForFollowTest(t, tmp, "init", "--bare", "-b", "main", subRemote)
	subLFSPtr := writeLocalLFSObject(t, subRemote, subLFSBytes)

	runGitForFollowTest(t, tmp, "clone", subRemote, subWork)
	runGitForFollowTest(t, subWork, "checkout", "-B", "main")
	if err := os.WriteFile(filepath.Join(subWork, "util.go"), []byte("package lib // v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subWork, "weights.bin"), subLFSPtr, 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForFollowTest(t, subWork, "add", ".")
	runGitForFollowTest(t, subWork, "commit", "-m", "lib v1")
	subC1 := runGitForFollowTest(t, subWork, "rev-parse", "HEAD")
	runGitForFollowTest(t, subWork, "push", "-u", "origin", "main")

	// 2. Seed parent repo with main.go + LFS model.bin + submodule vendor/lib -> subC1.
	appLFSBytes := []byte("top-level-lfs-model-payload-\x00\xff\xfe")
	runGitForFollowTest(t, tmp, "init", "--bare", "-b", "main", appRemote)
	appLFSPtr := writeLocalLFSObject(t, appRemote, appLFSBytes)

	runGitForFollowTest(t, tmp, "clone", appRemote, appWork)
	runGitForFollowTest(t, appWork, "checkout", "-B", "main")
	if err := os.WriteFile(filepath.Join(appWork, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(appWork, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appWork, "assets", "model.bin"), appLFSPtr, 0o644); err != nil {
		t.Fatal(err)
	}
	// Add submodule using a relative URL ("../lib.git") and pin to subC1.
	gitmodules := "[submodule \"vendor/lib\"]\n\tpath = vendor/lib\n\turl = ../lib.git\n"
	if err := os.WriteFile(filepath.Join(appWork, ".gitmodules"), []byte(gitmodules), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForFollowTest(t, appWork, "update-index", "--add", "--cacheinfo", "160000,"+subC1+",vendor/lib")
	runGitForFollowTest(t, appWork, "add", "main.go", "assets/model.bin", ".gitmodules")
	runGitForFollowTest(t, appWork, "commit", "-m", "initial commit with LFS and submodule")
	runGitForFollowTest(t, appWork, "push", "-u", "origin", "main")

	// Wire follower runner + puller.
	runner := &gitmirror.Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		Changesets:          mem.Changesets,
		Auth:                mem.Auth,
		AllowPrivateTargets: true,
		Now:                 func() time.Time { return now },
	}
	puller := &GitMirrorPuller{
		Slices:              mem.Slices,
		Repository:          mem.Repository,
		Blobs:               mem.Blobs,
		Changesets:          mem.Changesets,
		ObjectStore:         h.Repository.ObjectStore,
		CacheRoot:           filepath.Join(tmp, "cache"),
		AllowPrivateTargets: true,
	}
	runner.SetPuller(puller.Pull)
	h.Slice.gitMirrorRunner = runner

	if _, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{
		Slice:  paymentRef,
		Url:    appRemote,
		Branch: "main",
		Mode:   storage.GitMirrorModeFollow,
	}); err != nil {
		t.Fatalf("SetSliceGitMirror: %v", err)
	}

	// Initial follow sync hydrates LFS + materializes submodule + submodule's LFS!
	runner.Drain(ctx)
	st1, err := h.Slice.GetSliceGitMirror(alice, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef})
	if err != nil || st1.GetLastError() != "" {
		t.Fatalf("after initial follow sync: st=%+v err=%v", st1, err)
	}
	cNative1 := st1.GetLastPushedNativeCommit()

	// Top-level LFS file holds real binary bytes (NOT pointer text).
	gotModel, err := h.Repository.ReadFile(alice, &corev1.ReadFileRequest{CommitId: cNative1, Path: "/acme/payment/assets/model.bin"})
	if err != nil || !bytes.Equal(gotModel.GetData(), appLFSBytes) {
		t.Fatalf("hydrated model.bin = (%q, %v), want %q", gotModel.GetData(), err, appLFSBytes)
	}
	// Materialized submodule files + nested LFS file exist and match!
	gotUtil, err := h.Repository.ReadFile(alice, &corev1.ReadFileRequest{CommitId: cNative1, Path: "/acme/payment/vendor/lib/util.go"})
	if err != nil || string(gotUtil.GetData()) != "package lib // v1\n" {
		t.Fatalf("submodule util.go = (%q, %v)", gotUtil.GetData(), err)
	}
	gotSubLFS, err := h.Repository.ReadFile(alice, &corev1.ReadFileRequest{CommitId: cNative1, Path: "/acme/payment/vendor/lib/weights.bin"})
	if err != nil || !bytes.Equal(gotSubLFS.GetData(), subLFSBytes) {
		t.Fatalf("submodule LFS weights.bin = (%q, %v)", gotSubLFS.GetData(), err)
	}

	// 3. Advance submodule to subC2 (modify util.go, add extra.go) and bump pointer in parent repo!
	if err := os.WriteFile(filepath.Join(subWork, "util.go"), []byte("package lib // v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subWork, "extra.go"), []byte("package lib // extra\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForFollowTest(t, subWork, "add", ".")
	runGitForFollowTest(t, subWork, "commit", "-m", "lib v2")
	subC2 := runGitForFollowTest(t, subWork, "rev-parse", "HEAD")
	runGitForFollowTest(t, subWork, "push", "origin", "main")

	runGitForFollowTest(t, appWork, "update-index", "--cacheinfo", "160000,"+subC2+",vendor/lib")
	runGitForFollowTest(t, appWork, "commit", "-m", "bump vendor/lib to v2")
	runGitForFollowTest(t, appWork, "push", "origin", "main")

	if _, err := h.Slice.PushSliceGitMirror(alice, &corev1.PushSliceGitMirrorRequest{Slice: paymentRef}); err != nil {
		t.Fatal(err)
	}
	runner.Drain(ctx)
	st2, err := h.Slice.GetSliceGitMirror(alice, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef})
	if err != nil || st2.GetLastError() != "" {
		t.Fatalf("after submodule update sync: st=%+v err=%v", st2, err)
	}
	cNative2 := st2.GetLastPushedNativeCommit()

	gotUtil2, err := h.Repository.ReadFile(alice, &corev1.ReadFileRequest{CommitId: cNative2, Path: "/acme/payment/vendor/lib/util.go"})
	if err != nil || string(gotUtil2.GetData()) != "package lib // v2\n" {
		t.Fatalf("updated submodule util.go = (%q, %v)", gotUtil2.GetData(), err)
	}
	gotExtra, err := h.Repository.ReadFile(alice, &corev1.ReadFileRequest{CommitId: cNative2, Path: "/acme/payment/vendor/lib/extra.go"})
	if err != nil || string(gotExtra.GetData()) != "package lib // extra\n" {
		t.Fatalf("added submodule extra.go = (%q, %v)", gotExtra.GetData(), err)
	}

	// 4. Remove submodule in parent commit 3 -> materialized submodule files deleted cleanly!
	runGitForFollowTest(t, appWork, "rm", "--cached", "vendor/lib")
	runGitForFollowTest(t, appWork, "commit", "-m", "remove vendor/lib submodule")
	runGitForFollowTest(t, appWork, "push", "origin", "main")

	if _, err := h.Slice.PushSliceGitMirror(alice, &corev1.PushSliceGitMirrorRequest{Slice: paymentRef}); err != nil {
		t.Fatal(err)
	}
	runner.Drain(ctx)
	st3, err := h.Slice.GetSliceGitMirror(alice, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef})
	if err != nil || st3.GetLastError() != "" {
		t.Fatalf("after submodule removal sync: st=%+v err=%v", st3, err)
	}
	cNative3 := st3.GetLastPushedNativeCommit()
	if _, err := h.Repository.ReadFile(alice, &corev1.ReadFileRequest{CommitId: cNative3, Path: "/acme/payment/vendor/lib/util.go"}); err == nil {
		t.Fatal("expected vendor/lib/util.go deleted after submodule removal")
	}
	if _, err := h.Repository.ReadFile(alice, &corev1.ReadFileRequest{CommitId: cNative3, Path: "/acme/payment/vendor/lib/extra.go"}); err == nil {
		t.Fatal("expected vendor/lib/extra.go deleted after submodule removal")
	}
}

package gitcompat

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/objectstore/filesystem"
	"gitslice.io/gitslice/internal/storage"
	"gitslice.io/gitslice/internal/storage/memory"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func putTestBlob(t *testing.T, ctx context.Context, mem *memory.Stores, store *filesystem.Store, data []byte) (blobID, contentHash string) {
	t.Helper()
	hash := objectid.RawContentHash(data)
	blobID = objectid.BlobID(data)
	key := objectstore.BlobKey(hash)
	if err := store.Put(ctx, key, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if err := mem.Blobs.Upsert(ctx, blobID, hash, int64(len(data)), key); err != nil {
		t.Fatal(err)
	}
	if err := mem.Blobs.SetGitBlobIDs(ctx, map[string]string{hash: objectid.GitBlobID(data)}); err != nil {
		t.Fatal(err)
	}
	return blobID, hash
}

func TestPushChangesetMirrorParentingModesUpdateAndDelete(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "payment"}, []string{"/acme/payment"}, "private")

	objStore, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewProjector(ProjectorStores{
		Auth:       mem.Auth,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Blobs:      mem.Blobs,
	}, objStore, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Land an initial commit on main with two files in /acme/payment.
	_, keepHash := putTestBlob(t, ctx, mem, objStore, []byte("keep me\n"))
	_, dropHash := putTestBlob(t, ctx, mem, objStore, []byte("delete me\n"))
	mem.PutCommitWithFiles("sha256:base1", []storage.FileEntry{
		{Path: "/acme/payment/keep.txt", ContentHash: keepHash, Mode: 0o100644, Size: int64(len("keep me\n"))},
		{Path: "/acme/payment/drop.txt", ContentHash: dropHash, Mode: 0o100644, Size: int64(len("delete me\n"))},
		{Path: "/acme/other/outside.txt", ContentHash: keepHash, Mode: 0o100644, Size: int64(len("keep me\n"))},
	}, []string{"/acme/payment/keep.txt", "/acme/payment/drop.txt", "/acme/other/outside.txt"})

	remote := filepath.Join(t.TempDir(), "remote.git")
	gitIn(t, "", nil, "init", "-q", "--bare", "-b", "main", remote)
	target := MirrorTarget{URL: remote, Branch: "main", AllowLocal: true}

	// Mirror main first so remote has real history with Gitslice-Commit trailer.
	mainRes, err := p.PushMirror(ctx, "acme", "payment", target)
	if err != nil {
		t.Fatalf("PushMirror: %v", err)
	}
	if mainRes.Head == "" || mainRes.NativeCommitID != "sha256:base1" {
		t.Fatalf("PushMirror = %+v", mainRes)
	}

	// Create a draft changeset with patchset 1 modifying keep.txt, deleting
	// drop.txt, adding an executable script and a symlink.
	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
		BaseCommitId:   "sha256:base1",
		Title:          "Add runner script and symlink",
	})
	if err != nil {
		t.Fatalf("Create changeset: %v", err)
	}
	keepV2ID, keepV2Hash := putTestBlob(t, ctx, mem, objStore, []byte("updated keep\n"))
	scriptID, scriptHash := putTestBlob(t, ctx, mem, objStore, []byte("#!/bin/sh\necho hi\n"))
	linkTarget := "keep.txt"
	linkID, linkHash := putTestBlob(t, ctx, mem, objStore, []byte(linkTarget))

	ps1, err := mem.Changesets.AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
		BaseCommitId: "sha256:base1",
		Author:       "user_alice",
		ChangedPaths: []string{
			"/acme/payment/keep.txt",
			"/acme/payment/drop.txt",
			"/acme/payment/bin/run.sh",
			"/acme/payment/latest.txt",
		},
		FileEdits: []*corev1.FileEdit{
			{Op: "update", Path: "/acme/payment/keep.txt", BlobId: keepV2ID, ContentHash: keepV2Hash, Mode: 0o100644},
			{Op: "delete", Path: "/acme/payment/drop.txt"},
			{Op: "add", Path: "/acme/payment/bin/run.sh", BlobId: scriptID, ContentHash: scriptHash, Mode: 0o100755},
			{Op: "add", Path: "/acme/payment/latest.txt", BlobId: linkID, ContentHash: linkHash, Mode: 0o120000},
		},
	})
	if err != nil {
		t.Fatalf("AddPatchset 1: %v", err)
	}

	ref := "refs/heads/gitslice/cs-" + storage.ShortChangesetID(cs.Id)
	res1, err := p.PushChangesetMirror(ctx, "acme", "payment", target, ChangesetMirrorSpec{
		ChangesetID:    cs.Id,
		PatchsetID:     ps1.Id,
		PatchsetNumber: ps1.Number,
		Title:          cs.Title,
		BaseCommitID:   ps1.BaseCommitId,
		ResultTreeID:   ps1.ResultTreeId,
		Ref:            ref,
		AuthorName:     "alice",
		AuthorEmail:    "alice@example.com",
	})
	if err != nil {
		t.Fatalf("PushChangesetMirror ps1: %v", err)
	}
	if res1.GitSHA == "" || res1.Ref != ref || res1.Subdir != "acme/payment" {
		t.Fatalf("res1 = %+v", res1)
	}

	// Verify real Git ancestry: parent of pushed ref is the mirrored main head.
	gotParent := strings.TrimSpace(gitIn(t, remote, nil, "rev-parse", ref+"^"))
	if gotParent != mainRes.Head {
		t.Fatalf("parent of %s = %s, want mirrored main %s", ref, gotParent, mainRes.Head)
	}
	if gotHead := strings.TrimSpace(gitIn(t, remote, nil, "rev-parse", ref)); gotHead != res1.GitSHA {
		t.Fatalf("remote %s = %s, want %s", ref, gotHead, res1.GitSHA)
	}

	// Verify file modes, contents, symlink, and deletion.
	lsTree := gitIn(t, remote, nil, "ls-tree", "-r", ref)
	modes := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(lsTree), "\n") {
		if line == "" {
			continue
		}
		meta, filePath, ok := strings.Cut(line, "\t")
		if !ok {
			t.Fatalf("unexpected ls-tree line: %q", line)
		}
		fields := strings.Fields(meta)
		if len(fields) < 1 {
			t.Fatalf("unexpected ls-tree meta: %q", line)
		}
		modes[filePath] = fields[0]
	}
	if len(modes) != 3 || modes["keep.txt"] != "100644" || modes["bin/run.sh"] != "100755" || modes["latest.txt"] != "120000" {
		t.Fatalf("unexpected ls-tree modes = %+v\nraw:\n%s", modes, lsTree)
	}
	if got := gitIn(t, remote, nil, "show", ref+":keep.txt"); got != "updated keep" {
		t.Fatalf("keep.txt = %q", got)
	}
	if got := gitIn(t, remote, nil, "show", ref+":bin/run.sh"); got != "#!/bin/sh\necho hi" {
		t.Fatalf("bin/run.sh = %q", got)
	}
	if got := gitIn(t, remote, nil, "show", ref+":latest.txt"); got != "keep.txt" {
		t.Fatalf("latest.txt symlink target = %q", got)
	}

	// Verify commit message & trailers.
	msg := gitIn(t, remote, nil, "log", "-1", "--format=%B", ref)
	for _, want := range []string{
		"Add runner script and symlink",
		"Gitslice-Changeset: " + cs.Id,
		"Gitslice-Patchset: 1",
		"Gitslice-Patchset-Id: " + ps1.Id,
		"Gitslice-Base-Commit: sha256:base1",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("commit message missing %q:\n%s", want, msg)
		}
	}

	// Verify git diff main...ref works cleanly for CI paths filtering.
	diffNames := strings.TrimSpace(gitIn(t, remote, nil, "diff", "--name-only", "main..."+ref))
	for _, want := range []string{"bin/run.sh", "drop.txt", "keep.txt", "latest.txt"} {
		if !strings.Contains(diffNames, want) {
			t.Fatalf("git diff main...%s missing %q:\n%s", ref, want, diffNames)
		}
	}

	// Advance main to base2 and mirror it; ps2 is still based on base1 and
	// must stay parented on base1's mirrored commit (not base2).
	_, extraHash := putTestBlob(t, ctx, mem, objStore, []byte("extra on main\n"))
	mem.PutCommitWithFiles("sha256:base2", []storage.FileEntry{
		{Path: "/acme/payment/keep.txt", ContentHash: keepHash, Mode: 0o100644, Size: int64(len("keep me\n"))},
		{Path: "/acme/payment/drop.txt", ContentHash: dropHash, Mode: 0o100644, Size: int64(len("delete me\n"))},
		{Path: "/acme/payment/extra.txt", ContentHash: extraHash, Mode: 0o100644, Size: int64(len("extra on main\n"))},
	}, []string{"/acme/payment/extra.txt"})
	mainRes2, err := p.PushMirror(ctx, "acme", "payment", target)
	if err != nil {
		t.Fatalf("PushMirror base2: %v", err)
	}
	if mainRes2.Head == "" || mainRes2.Head == mainRes.Head {
		t.Fatalf("PushMirror base2 = %+v, want new head distinct from %s", mainRes2, mainRes.Head)
	}

	// Update to patchset 2: force-updates the same ref cleanly.
	keepV3ID, keepV3Hash := putTestBlob(t, ctx, mem, objStore, []byte("patchset 2 content\n"))
	ps2, err := mem.Changesets.AddPatchset(ctx, cs.Id, ps1.Id, &corev1.Patchset{
		BaseCommitId: "sha256:base1",
		Author:       "user_alice",
		ChangedPaths: []string{"/acme/payment/keep.txt"},
		FileEdits: []*corev1.FileEdit{
			{Op: "update", Path: "/acme/payment/keep.txt", BlobId: keepV3ID, ContentHash: keepV3Hash, Mode: 0o100644},
		},
	})
	if err != nil {
		t.Fatalf("AddPatchset 2: %v", err)
	}
	res2, err := p.PushChangesetMirror(ctx, "acme", "payment", target, ChangesetMirrorSpec{
		ChangesetID:    cs.Id,
		PatchsetID:     ps2.Id,
		PatchsetNumber: ps2.Number,
		Title:          cs.Title,
		BaseCommitID:   ps2.BaseCommitId,
		ResultTreeID:   ps2.ResultTreeId,
		Ref:            ref,
		AuthorName:     "alice",
		AuthorEmail:    "alice@example.com",
	})
	if err != nil {
		t.Fatalf("PushChangesetMirror ps2: %v", err)
	}
	if res2.GitSHA == "" || res2.GitSHA == res1.GitSHA {
		t.Fatalf("ps2 GitSHA = %q, want new commit distinct from %q", res2.GitSHA, res1.GitSHA)
	}
	if gotParent2 := strings.TrimSpace(gitIn(t, remote, nil, "rev-parse", ref+"^")); gotParent2 != mainRes.Head {
		t.Fatalf("ps2 parent = %s, want base1 mirrored head %s (not base2 %s)", gotParent2, mainRes.Head, mainRes2.Head)
	}
	if got := gitIn(t, remote, nil, "show", ref+":keep.txt"); got != "patchset 2 content" {
		t.Fatalf("ps2 keep.txt = %q", got)
	}
	msg2 := gitIn(t, remote, nil, "log", "-1", "--format=%B", ref)
	if !strings.Contains(msg2, "Gitslice-Patchset: 2") || !strings.Contains(msg2, "Gitslice-Patchset-Id: "+ps2.Id) {
		t.Fatalf("ps2 commit message = %s", msg2)
	}

	// Delete the ref cleanly, and verify idempotency on second delete.
	if err := p.DeleteChangesetMirrorRef(ctx, "acme", "payment", target, ref); err != nil {
		t.Fatalf("DeleteChangesetMirrorRef: %v", err)
	}
	if refs := strings.TrimSpace(gitIn(t, remote, nil, "for-each-ref", ref)); refs != "" {
		t.Fatalf("ref still exists after delete: %s", refs)
	}
	if err := p.DeleteChangesetMirrorRef(ctx, "acme", "payment", target, ref); err != nil {
		t.Fatalf("second DeleteChangesetMirrorRef should be idempotent, got: %v", err)
	}
}

func TestPushChangesetMirrorEmptyRemoteAndEmptyTree(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "empty"}, []string{"/acme/empty"}, "private")

	objStore, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewProjector(ProjectorStores{
		Auth:       mem.Auth,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Blobs:      mem.Blobs,
	}, objStore, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	_, fHash := putTestBlob(t, ctx, mem, objStore, []byte("only file\n"))
	mem.PutCommitWithFiles("sha256:base_empty", []storage.FileEntry{
		{Path: "/acme/empty/only.txt", ContentHash: fHash, Mode: 0o100644, Size: int64(len("only file\n"))},
	}, []string{"/acme/empty/only.txt"})

	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "empty"},
		BaseCommitId:   "sha256:base_empty",
		Title:          "Delete only file",
	})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := mem.Changesets.AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
		BaseCommitId: "sha256:base_empty",
		Author:       "user_alice",
		ChangedPaths: []string{"/acme/empty/only.txt"},
		FileEdits:    []*corev1.FileEdit{{Op: "delete", Path: "/acme/empty/only.txt"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Brand-new empty bare remote with no main commits yet.
	remote := filepath.Join(t.TempDir(), "empty_remote.git")
	gitIn(t, "", nil, "init", "-q", "--bare", "-b", "main", remote)
	target := MirrorTarget{URL: remote, Branch: "main", AllowLocal: true}
	ref := "refs/heads/gitslice/cs-" + storage.ShortChangesetID(cs.Id)

	res, err := p.PushChangesetMirror(ctx, "acme", "empty", target, ChangesetMirrorSpec{
		ChangesetID:    cs.Id,
		PatchsetID:     ps.Id,
		PatchsetNumber: ps.Number,
		Title:          cs.Title,
		BaseCommitID:   ps.BaseCommitId,
		ResultTreeID:   ps.ResultTreeId,
		Ref:            ref,
	})
	if err != nil {
		t.Fatalf("PushChangesetMirror on empty remote/tree: %v", err)
	}
	// Root commit (no parents) and empty tree.
	parents := strings.TrimSpace(gitIn(t, remote, nil, "log", "-1", "--format=%P", res.GitSHA))
	if parents != "" {
		t.Fatalf("expected root commit on empty remote, got parents %q", parents)
	}
	tree := strings.TrimSpace(gitIn(t, remote, nil, "rev-parse", res.GitSHA+"^{tree}"))
	if tree != emptyGitTree {
		t.Fatalf("tree = %s, want empty tree %s", tree, emptyGitTree)
	}
}

func TestPushChangesetMirrorPreservesParentLFSAndSubmodules(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "private")

	objStore, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewProjector(ProjectorStores{
		Auth:       mem.Auth,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Blobs:      mem.Blobs,
	}, objStore, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Build a remote bare repository whose main commit contains:
	// - main.go (normal file)
	// - assets/model.bin (LFS pointer, untouched by changeset)
	// - assets/edited.bin (LFS pointer, replaced by changeset)
	// - vendor/lib (160000 submodule gitlink)
	remote := filepath.Join(t.TempDir(), "remote.git")
	gitIn(t, "", nil, "init", "-q", "--bare", "-b", "main", remote)

	work := filepath.Join(t.TempDir(), "work")
	gitIn(t, "", nil, "init", "-q", "-b", "main", work)
	gitIn(t, work, nil, "config", "user.name", "Alice")
	gitIn(t, work, nil, "config", "user.email", "alice@example.com")

	realModel := []byte("real-lfs-model-binary-\x00\x01\x02\x03")
	modelSum := sha256.Sum256(realModel)
	modelPointer := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n",
		hex.EncodeToString(modelSum[:]), len(realModel))

	realEdited := []byte("old-lfs-binary-content")
	editedSum := sha256.Sum256(realEdited)
	editedPointer := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n",
		hex.EncodeToString(editedSum[:]), len(realEdited))

	if err := os.MkdirAll(filepath.Join(work, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "assets", "model.bin"), []byte(modelPointer), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "assets", "edited.bin"), []byte(editedPointer), 0o644); err != nil {
		t.Fatal(err)
	}
	subSHA := "0123456789abcdef0123456789abcdef01234567"
	gitIn(t, work, nil, "add", "main.go", "assets/model.bin", "assets/edited.bin")
	gitIn(t, work, nil, "update-index", "--add", "--cacheinfo", "160000,"+subSHA+",vendor/lib")
	gitIn(t, work, nil, "commit", "-q", "-m", "initial with lfs and submodule")
	gitIn(t, work, nil, "remote", "add", "origin", remote)
	gitIn(t, work, nil, "push", "-q", "origin", "main")
	parentMainSHA := strings.TrimSpace(gitIn(t, remote, nil, "rev-parse", "refs/heads/main"))
	parentModelBlobSHA := strings.TrimSpace(gitIn(t, remote, nil, "rev-parse", "refs/heads/main:assets/model.bin"))

	// Seed the Gitslice native base commit as follower mode would have ingested it:
	// LFS pointers hydrated to real binary bytes, and submodule files materialized
	// under /acme/app/vendor/lib/.
	_, mainHash := putTestBlob(t, ctx, mem, objStore, []byte("package main\n"))
	_, modelHash := putTestBlob(t, ctx, mem, objStore, realModel)
	_, editedHash := putTestBlob(t, ctx, mem, objStore, realEdited)
	_, subUtilHash := putTestBlob(t, ctx, mem, objStore, []byte("package lib\n"))
	mem.PutCommitWithFiles("sha256:follower_base", []storage.FileEntry{
		{Path: "/acme/app/main.go", ContentHash: mainHash, Mode: 0o100644, Size: int64(len("package main\n"))},
		{Path: "/acme/app/assets/model.bin", ContentHash: modelHash, Mode: 0o100644, Size: int64(len(realModel))},
		{Path: "/acme/app/assets/edited.bin", ContentHash: editedHash, Mode: 0o100644, Size: int64(len(realEdited))},
		{Path: "/acme/app/vendor/lib/util.go", ContentHash: subUtilHash, Mode: 0o100644, Size: int64(len("package lib\n"))},
	}, []string{"/acme/app/main.go", "/acme/app/assets/model.bin", "/acme/app/assets/edited.bin", "/acme/app/vendor/lib/util.go"})

	// Create a draft changeset editing main.go and replacing assets/edited.bin,
	// leaving assets/model.bin and vendor/lib untouched.
	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "app"},
		BaseCommitId:   "sha256:follower_base",
		Title:          "Edit main.go without dirtying LFS or submodules",
	})
	if err != nil {
		t.Fatalf("Create changeset: %v", err)
	}
	mainV2ID, mainV2Hash := putTestBlob(t, ctx, mem, objStore, []byte("package main // edited\n"))
	editedV2 := []byte("brand-new-content\n")
	editedV2ID, editedV2Hash := putTestBlob(t, ctx, mem, objStore, editedV2)
	ps, err := mem.Changesets.AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
		BaseCommitId: "sha256:follower_base",
		Author:       "user_alice",
		ChangedPaths: []string{"/acme/app/main.go", "/acme/app/assets/edited.bin"},
		FileEdits: []*corev1.FileEdit{
			{Op: "update", Path: "/acme/app/main.go", BlobId: mainV2ID, ContentHash: mainV2Hash, Mode: 0o100644},
			{Op: "update", Path: "/acme/app/assets/edited.bin", BlobId: editedV2ID, ContentHash: editedV2Hash, Mode: 0o100644},
		},
	})
	if err != nil {
		t.Fatalf("AddPatchset: %v", err)
	}

	target := MirrorTarget{URL: remote, Branch: "main", AllowLocal: true}
	ref := "refs/heads/gitslice/cs-" + storage.ShortChangesetID(cs.Id)
	res, err := p.PushChangesetMirror(ctx, "acme", "app", target, ChangesetMirrorSpec{
		ChangesetID:    cs.Id,
		PatchsetID:     ps.Id,
		PatchsetNumber: ps.Number,
		Title:          cs.Title,
		BaseCommitID:   ps.BaseCommitId,
		ResultTreeID:   ps.ResultTreeId,
		Ref:            ref,
		AuthorName:     "alice",
		AuthorEmail:    "alice@example.com",
	})
	if err != nil {
		t.Fatalf("PushChangesetMirror: %v", err)
	}
	if res.GitSHA == "" {
		t.Fatalf("expected non-empty GitSHA, got %+v", res)
	}
	if gotParent := strings.TrimSpace(gitIn(t, remote, nil, "rev-parse", ref+"^")); gotParent != parentMainSHA {
		t.Fatalf("parent = %s, want %s", gotParent, parentMainSHA)
	}

	// Inspect the pushed Git tree:
	// - vendor/lib must remain a 160000 commit gitlink with subSHA (no vendor/lib/util.go)
	// - assets/model.bin must keep the exact parent LFS pointer blob SHA
	// - assets/edited.bin must contain the new content
	// - main.go must contain the edited content
	lsTree := gitIn(t, remote, nil, "ls-tree", "-r", ref)
	entries := map[string][3]string{}
	for _, line := range strings.Split(strings.TrimSpace(lsTree), "\n") {
		if line == "" {
			continue
		}
		meta, filePath, ok := strings.Cut(line, "\t")
		if !ok {
			t.Fatalf("unexpected ls-tree line: %q", line)
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			t.Fatalf("unexpected ls-tree meta: %q", line)
		}
		entries[filePath] = [3]string{fields[0], fields[1], fields[2]}
	}
	if _, leaked := entries["vendor/lib/util.go"]; leaked {
		t.Fatalf("materialized submodule file leaked into Git tree:\n%s", lsTree)
	}
	gotSub, ok := entries["vendor/lib"]
	if !ok || gotSub[0] != "160000" || gotSub[1] != "commit" || gotSub[2] != subSHA {
		t.Fatalf("vendor/lib entry = %+v (ok=%v), want 160000 commit %s\nfull tree:\n%s", gotSub, ok, subSHA, lsTree)
	}
	gotModel, ok := entries["assets/model.bin"]
	if !ok || gotModel[0] != "100644" || gotModel[2] != parentModelBlobSHA {
		t.Fatalf("assets/model.bin = %+v, want preserved parent LFS pointer blob %s\nfull tree:\n%s", gotModel, parentModelBlobSHA, lsTree)
	}
	if gotPointer := gitIn(t, remote, nil, "cat-file", "blob", ref+":assets/model.bin"); gotPointer+"\n" != modelPointer {
		t.Fatalf("assets/model.bin content = %q, want LFS pointer %q", gotPointer, modelPointer)
	}
	if gotMain := gitIn(t, remote, nil, "show", ref+":main.go"); gotMain != "package main // edited" {
		t.Fatalf("main.go = %q", gotMain)
	}
	if gotEdited := gitIn(t, remote, nil, "show", ref+":assets/edited.bin"); gotEdited != "brand-new-content" {
		t.Fatalf("assets/edited.bin = %q", gotEdited)
	}

	// Confirm git diff main...ref ONLY shows main.go and assets/edited.bin
	// (NOT assets/model.bin and NOT vendor/lib).
	diffNames := strings.TrimSpace(gitIn(t, remote, nil, "diff", "--name-only", "main..."+ref))
	if diffNames != "assets/edited.bin\nmain.go" {
		t.Fatalf("git diff --name-only main...%s = %q, want only assets/edited.bin and main.go", ref, diffNames)
	}
}

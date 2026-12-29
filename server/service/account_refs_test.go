package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func landFileOnSlice(t *testing.T, ctx context.Context, mem interface {
	PublishPending(context.Context, int) (int, error)
}, handlers *Handlers, sliceRef *corev1.SliceRef, requestedRef, baseCommitID, filePath, content, title string) (cs *corev1.Changeset, commitID string) {
	t.Helper()
	upload, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
		Data:  []byte(content),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatalf("UploadBlob(%s): %v", filePath, err)
	}
	cs, err = handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      requestedRef,
		BaseCommitId:   baseCommitID,
		Title:          title,
	})
	if err != nil {
		t.Fatalf("CreateChangeset(%s, ref=%q): %v", filePath, requestedRef, err)
	}
	ps, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: baseCommitID,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        filePath,
			BlobId:      upload.BlobId,
			ContentHash: upload.ContentHash,
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset(%s): %v", filePath, err)
	}
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps.Id,
	}); err != nil {
		t.Fatalf("SubmitChangeset(%s): %v", filePath, err)
	}
	if n, err := mem.PublishPending(ctx, 16); err != nil || n == 0 {
		t.Fatalf("PublishPending(%s) = (%d, %v), want >=1", filePath, n, err)
	}
	submitted, err := handlers.Changeset.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: cs.Id})
	if err != nil {
		t.Fatalf("GetChangeset(%s): %v", cs.Id, err)
	}
	if submitted.CommitId == "" {
		t.Fatalf("changeset %s has empty CommitId after publish", cs.Id)
	}
	return submitted, submitted.CommitId
}

func TestPerAccountRefsIsolationLegacyCompatAndGetRefAuth(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	mem.SetPerAccountRefs(true)

	ctx := context.Background()
	aliceID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_alice_iso", "alice@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject(alice): %v", err)
	}
	bobbyID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_bobby_iso", "bobby@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject(bobby): %v", err)
	}
	aliceCtx := authctx.WithSubjectID(ctx, aliceID)
	bobbyCtx := authctx.WithSubjectID(ctx, bobbyID)

	if _, err := mem.Auth.ChooseUsername(ctx, aliceID, "alice"); err != nil {
		t.Fatalf("ChooseUsername(alice): %v", err)
	}
	if _, err := mem.Auth.ChooseUsername(ctx, bobbyID, "bobby"); err != nil {
		t.Fatalf("ChooseUsername(bobby): %v", err)
	}

	aliceRefName := storage.AccountMainRef("alice")
	bobbyRefName := storage.AccountMainRef("bobby")

	// Verify both accounts got isolated per-account default_target_ref.
	if got, err := mem.Auth.AccountDefaultTargetRef(ctx, "alice"); err != nil || got != aliceRefName {
		t.Fatalf("alice default_target_ref = (%q, %v), want %q", got, err, aliceRefName)
	}
	if got, err := mem.Auth.AccountDefaultTargetRef(ctx, "bobby"); err != nil || got != bobbyRefName {
		t.Fatalf("bobby default_target_ref = (%q, %v), want %q", got, err, bobbyRefName)
	}

	// GetRef authorization: Alice reads her own ref; Bob and anonymous get PermissionDenied.
	aliceRef, err := handlers.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{RefName: aliceRefName})
	if err != nil {
		t.Fatalf("Alice GetRef(%s): %v", aliceRefName, err)
	}
	if _, err := handlers.Repository.GetRef(bobbyCtx, &corev1.GetRefRequest{RefName: aliceRefName}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Bob GetRef(%s) code = %v, want PermissionDenied", aliceRefName, status.Code(err))
	}
	if _, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{RefName: aliceRefName}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("Anon GetRef(%s) code = %v, want Unauthenticated", aliceRefName, status.Code(err))
	}
	if _, err := handlers.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{RefName: "refs/heads/invalid"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("Invalid GetRef code = %v, want InvalidArgument", status.Code(err))
	}

	bobbyRefBefore, err := handlers.Repository.GetRef(bobbyCtx, &corev1.GetRefRequest{RefName: bobbyRefName})
	if err != nil {
		t.Fatalf("Bob GetRef(%s): %v", bobbyRefName, err)
	}
	bobbySlice := &corev1.SliceRef{Account: "bobby", Slice: "home"}
	aliceSlice := &corev1.SliceRef{Account: "alice", Slice: "home"}

	// Bob lands one initial file on his own ref.
	_, bobbyCommit1 := landFileOnSlice(t, bobbyCtx, mem.Changesets, handlers, bobbySlice, "", bobbyRefBefore.CommitId, "/bobby/note.txt", "bobby-v1\n", "bobby initial")
	bobbyHeadAfterInit, err := handlers.Repository.GetRef(bobbyCtx, &corev1.GetRefRequest{RefName: bobbyRefName})
	if err != nil || bobbyHeadAfterInit.CommitId != bobbyCommit1 {
		t.Fatalf("Bob head after init = (%v, %v), want %s", bobbyHeadAfterInit, err, bobbyCommit1)
	}

	// Reject cross-account / invalid target_ref explicitly on CreateChangeset.
	if _, err := handlers.Changeset.CreateChangeset(aliceCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: aliceSlice,
		TargetRef:      bobbyRefName,
		BaseCommitId:   aliceRef.CommitId,
		Title:          "wrong ref",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("CreateChangeset with bobby ref code = %v, want InvalidArgument", status.Code(err))
	}

	// Alice lands 20 commits mixing "", legacy "refs/global/main" (gs v0.4.38 compat!),
	// and explicit "refs/accounts/alice/main".
	aliceHead := aliceRef.CommitId
	for i := 0; i < 20; i++ {
		requestedRef := ""
		switch i % 3 {
		case 0:
			requestedRef = storage.DefaultTargetRef // legacy gs v0.4.38 client!
		case 1:
			requestedRef = aliceRefName // explicit per-account ref
		default:
			requestedRef = "" // omitted
		}
		cs, nextCommit := landFileOnSlice(
			t, aliceCtx, mem.Changesets, handlers, aliceSlice,
			requestedRef, aliceHead,
			fmt.Sprintf("/alice/file_%02d.txt", i),
			fmt.Sprintf("alice content %d\n", i),
			fmt.Sprintf("alice commit %d", i),
		)
		if cs.TargetRef != aliceRefName {
			t.Fatalf("commit %d resolved target_ref = %q, want %q", i, cs.TargetRef, aliceRefName)
		}
		aliceHead = nextCommit
	}

	// Bob's ref HEAD must be 100% untouched after Alice's 20 commits!
	bobbyHeadAfterAlice, err := handlers.Repository.GetRef(bobbyCtx, &corev1.GetRefRequest{RefName: bobbyRefName})
	if err != nil {
		t.Fatalf("Bob GetRef after Alice commits: %v", err)
	}
	if bobbyHeadAfterAlice.CommitId != bobbyCommit1 {
		t.Fatalf("Bob head moved from %s to %s after Alice commits!", bobbyCommit1, bobbyHeadAfterAlice.CommitId)
	}

	// Bobby's Checkout(since_commit_id = bobbyCommit1) must return delta=true with zero changed entries!
	bobbyResolved, err := handlers.Slice.ResolveSlice(bobbyCtx, &corev1.ResolveSliceRequest{Ref: bobbySlice})
	if err != nil {
		t.Fatalf("ResolveSlice(bobby/home): %v", err)
	}
	stream := &checkoutStream{ctx: bobbyCtx}
	if err := handlers.Repository.Checkout(&corev1.CheckoutRequest{
		Slice:               bobbySlice,
		SinceCommitId:       bobbyCommit1,
		SinceDefinitionHash: bobbyResolved.DefinitionHash,
	}, stream); err != nil {
		t.Fatalf("Bob Checkout delta: %v", err)
	}
	if len(stream.msgs) == 0 || stream.msgs[0].GetHeader().GetCommitId() != bobbyCommit1 || !stream.msgs[0].GetHeader().GetDelta() {
		t.Fatalf("Bob Checkout header = %+v, want commit=%q delta=true", stream.msgs[0].GetHeader(), bobbyCommit1)
	}
	for _, msg := range stream.msgs[1:] {
		if entries := msg.GetEntries().GetEntries(); len(entries) > 0 {
			t.Fatalf("Bob delta checkout unexpectedly returned %d entries after Alice commits", len(entries))
		}
	}

	// Bob's ListCommits must contain zero Alice commits.
	bobbyLog, err := handlers.Repository.ListCommits(bobbyCtx, &corev1.ListCommitsRequest{Slice: bobbySlice, Limit: 50})
	if err != nil {
		t.Fatalf("Bob ListCommits: %v", err)
	}
	for _, c := range bobbyLog.Commits {
		for _, p := range c.ChangedPaths {
			if len(p) >= 6 && p[:6] == "/alice" {
				t.Fatalf("Bob ListCommits leaked Alice commit %s (%v)", c.Id, c.ChangedPaths)
			}
		}
	}

	// Once Alice creates a public slice, anonymous readers may read refs/accounts/alice/main
	// directly, via GetRef(slice/account), or via ResolveSlice's target_ref + head_commit_id.
	pubSliceRef := &corev1.SliceRef{Account: "alice", Slice: "public-lib"}
	if _, err := handlers.Slice.CreateSlice(aliceCtx, &corev1.CreateSliceRequest{
		Ref:           pubSliceRef,
		IncludedPaths: []string{"/alice/public-lib"},
		Visibility:    "public",
	}); err != nil {
		t.Fatalf("CreateSlice(alice/public-lib): %v", err)
	}
	pubResolved, err := handlers.Slice.ResolveSlice(ctx, &corev1.ResolveSliceRequest{Ref: pubSliceRef})
	if err != nil {
		t.Fatalf("Anon ResolveSlice(alice/public-lib): %v", err)
	}
	if pubResolved.GetTargetRef() != aliceRefName || pubResolved.GetHeadCommitId() == "" {
		t.Fatalf("ResolveSlice returned target_ref=%q head_commit_id=%q, want %q and non-empty commit", pubResolved.GetTargetRef(), pubResolved.GetHeadCommitId(), aliceRefName)
	}
	if gotRef, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{RefName: aliceRefName}); err != nil || gotRef.GetCommitId() != pubResolved.GetHeadCommitId() {
		t.Fatalf("Anon GetRef(%s) = (%+v, %v), want commit %q", aliceRefName, gotRef, err, pubResolved.GetHeadCommitId())
	}
	if gotRef, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{Slice: pubSliceRef}); err != nil || gotRef.GetName() != aliceRefName || gotRef.GetCommitId() != pubResolved.GetHeadCommitId() {
		t.Fatalf("Anon GetRef(slice=alice/public-lib) = (%+v, %v), want %q@%q", gotRef, err, aliceRefName, pubResolved.GetHeadCommitId())
	}
	if gotRef, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{Account: "alice"}); err != nil || gotRef.GetName() != aliceRefName || gotRef.GetCommitId() != pubResolved.GetHeadCommitId() {
		t.Fatalf("Anon GetRef(account=alice) = (%+v, %v), want %q@%q", gotRef, err, aliceRefName, pubResolved.GetHeadCommitId())
	}
	// Private account Bobby has no public slices -> anonymous GetRef(account=bobby) returns Unauthenticated,
	// and another user (Alice) receives PermissionDenied.
	if _, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{Account: "bobby"}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("Anon GetRef(account=bobby) err = %v, want Unauthenticated", err)
	}
	if _, err := handlers.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{Account: "bobby"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Alice GetRef(account=bobby) err = %v, want PermissionDenied", err)
	}
}

func TestEnsureAccountRefLazyForkPreservesFilesAndReads(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	mem.SetPerAccountRefs(false)

	ctx := context.Background()
	aliceID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_alice_fork", "alice@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject(alice): %v", err)
	}
	bobbyID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_bobby_fork", "bobby@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject(bobby): %v", err)
	}
	aliceCtx := authctx.WithSubjectID(ctx, aliceID)
	bobbyCtx := authctx.WithSubjectID(ctx, bobbyID)

	if _, err := mem.Auth.ChooseUsername(ctx, aliceID, "alice"); err != nil {
		t.Fatalf("ChooseUsername(alice): %v", err)
	}
	if _, err := mem.Auth.ChooseUsername(ctx, bobbyID, "bobby"); err != nil {
		t.Fatalf("ChooseUsername(bobby): %v", err)
	}

	globalRef, err := handlers.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
	if err != nil {
		t.Fatalf("GetRef(global): %v", err)
	}
	aliceSlice := &corev1.SliceRef{Account: "alice", Slice: "home"}
	bobbySlice := &corev1.SliceRef{Account: "bobby", Slice: "home"}

	_, globalCommit1 := landFileOnSlice(t, aliceCtx, mem.Changesets, handlers, aliceSlice, storage.DefaultTargetRef, globalRef.CommitId, "/alice/app/main.go", "package main // v1\n", "alice on global")
	_, _ = landFileOnSlice(t, bobbyCtx, mem.Changesets, handlers, bobbySlice, storage.DefaultTargetRef, globalCommit1, "/bobby/secret.txt", "top-secret\n", "bobby on global")

	// Lazily fork Alice onto refs/accounts/alice/main.
	targetRef, headCommit, err := mem.Repository.EnsureAccountRef(ctx, "alice")
	if err != nil {
		t.Fatalf("EnsureAccountRef(alice): %v", err)
	}
	if targetRef != storage.AccountMainRef("alice") || headCommit == "" {
		t.Fatalf("EnsureAccountRef(alice) = (%q, %q)", targetRef, headCommit)
	}
	// Idempotent second call returns the same ref and commit.
	targetRef2, headCommit2, err := mem.Repository.EnsureAccountRef(ctx, "alice")
	if err != nil || targetRef2 != targetRef || headCommit2 != headCommit {
		t.Fatalf("second EnsureAccountRef(alice) = (%q, %q, %v), want (%q, %q, nil)", targetRef2, headCommit2, err, targetRef, headCommit)
	}

	// Forked tree must preserve /alice/app/main.go and exclude /bobby/secret.txt.
	if _, err := mem.Repository.GetEntry(ctx, headCommit, "/bobby/secret.txt"); err == nil {
		t.Fatalf("forked alice ref unexpectedly contains /bobby/secret.txt")
	}
	readResp, err := handlers.Repository.ReadFile(aliceCtx, &corev1.ReadFileRequest{
		Slice: aliceSlice,
		Path:  "/alice/app/main.go",
	})
	if err != nil {
		t.Fatalf("ReadFile after EnsureAccountRef: %v", err)
	}
	if string(readResp.Data) != "package main // v1\n" {
		t.Fatalf("ReadFile data = %q, want v1", string(readResp.Data))
	}

	// Subsequent legacy client write (passing refs/global/main) routes transparently to refs/accounts/alice/main!
	cs, newAliceCommit := landFileOnSlice(t, aliceCtx, mem.Changesets, handlers, aliceSlice, storage.DefaultTargetRef, headCommit, "/alice/app/main.go", "package main // v2\n", "alice post-fork")
	if cs.TargetRef != storage.AccountMainRef("alice") {
		t.Fatalf("post-fork changeset TargetRef = %q, want %q", cs.TargetRef, storage.AccountMainRef("alice"))
	}
	readV2, err := handlers.Repository.ReadFile(aliceCtx, &corev1.ReadFileRequest{
		Slice: aliceSlice,
		Path:  "/alice/app/main.go",
	})
	if err != nil || string(readV2.Data) != "package main // v2\n" {
		t.Fatalf("ReadFile post-fork = (%q, %v), want v2", string(readV2.GetData()), err)
	}
	// Commit on Alice's ref is reachable on refs/accounts/alice/main.
	gotRef, err := handlers.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{RefName: storage.AccountMainRef("alice")})
	if err != nil || gotRef.CommitId != newAliceCommit {
		t.Fatalf("alice ref head = (%v, %v), want %s", gotRef, err, newAliceCommit)
	}
}

func TestCrossAccountCopyPathAcrossPerAccountRefs(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	mem.SetPerAccountRefs(true)

	ctx := context.Background()
	aliceID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_alice_cp", "alice@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject(alice): %v", err)
	}
	bobbyID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_bobby_cp", "bobby@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject(bobby): %v", err)
	}
	aliceCtx := authctx.WithSubjectID(ctx, aliceID)
	bobbyCtx := authctx.WithSubjectID(ctx, bobbyID)

	if _, err := mem.Auth.ChooseUsername(ctx, aliceID, "alice"); err != nil {
		t.Fatalf("ChooseUsername(alice): %v", err)
	}
	if _, err := mem.Auth.ChooseUsername(ctx, bobbyID, "bobby"); err != nil {
		t.Fatalf("ChooseUsername(bobby): %v", err)
	}

	alicePub := &corev1.SliceRef{Account: "alice", Slice: "pub"}
	if _, err := handlers.Slice.CreateSlice(aliceCtx, &corev1.CreateSliceRequest{
		Ref:           alicePub,
		IncludedPaths: []string{"/alice/pub"},
		Visibility:    "public",
	}); err != nil {
		t.Fatalf("CreateSlice(alice/pub): %v", err)
	}

	aliceHead, err := handlers.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{RefName: storage.AccountMainRef("alice")})
	if err != nil {
		t.Fatalf("GetRef(alice): %v", err)
	}
	_, aliceC1 := landFileOnSlice(t, aliceCtx, mem.Changesets, handlers, alicePub, "", aliceHead.CommitId, "/alice/pub/hello.txt", "hello from alice\n", "add hello")
	_, aliceC2 := landFileOnSlice(t, aliceCtx, mem.Changesets, handlers, alicePub, "", aliceC1, "/alice/pub/pkg/sub/mod.go", "package sub\n", "add folder file")

	bobbySlice := &corev1.SliceRef{Account: "bobby", Slice: "home"}

	// Background publisher helper so CopyPath's waitForPathOperationPublished resolves immediately.
	publishDone := make(chan struct{})
	go func() {
		defer close(publishDone)
		for i := 0; i < 40; i++ {
			_, _ = mem.Changesets.PublishPending(ctx, 16)
			if i == 39 {
				return
			}
			// brief yield
			select {
			case <-ctx.Done():
				return
			default:
			}
		}
	}()
	// Run a small publisher goroutine for the duration of both CopyPath calls.
	pubCtx, cancelPub := context.WithCancel(ctx)
	defer cancelPub()
	go func() {
		for pubCtx.Err() == nil {
			_, _ = mem.Changesets.PublishPending(pubCtx, 16)
		}
	}()

	// 1. Copy a single file across refs: refs/accounts/alice/main -> refs/accounts/bobby/main.
	copyFileRes, err := handlers.Changeset.CopyPath(bobbyCtx, &corev1.CopyPathRequest{
		Slice:           bobbySlice,
		SourceSlice:     alicePub,
		SourcePath:      "/alice/pub/hello.txt",
		DestinationPath: "/bobby/copied/hello.txt",
	})
	if err != nil {
		t.Fatalf("CopyPath(file across refs): %v", err)
	}
	if copyFileRes.CommitId == "" {
		t.Fatal("CopyPath(file) returned empty CommitId")
	}

	// 2. Copy a whole folder across refs: refs/accounts/alice/main -> refs/accounts/bobby/main.
	copyDirRes, err := handlers.Changeset.CopyPath(bobbyCtx, &corev1.CopyPathRequest{
		Slice:           bobbySlice,
		SourceSlice:     alicePub,
		SourcePath:      "/alice/pub/pkg",
		DestinationPath: "/bobby/copied/pkg",
	})
	if err != nil {
		t.Fatalf("CopyPath(dir across refs): %v", err)
	}
	cancelPub()
	<-publishDone

	// Verify both copied file and nested directory file exist on Bob's ref!
	gotFile, err := handlers.Repository.ReadFile(bobbyCtx, &corev1.ReadFileRequest{
		Slice: bobbySlice,
		Path:  "/bobby/copied/hello.txt",
	})
	if err != nil || string(gotFile.Data) != "hello from alice\n" {
		t.Fatalf("ReadFile(/bobby/copied/hello.txt) = (%q, %v)", string(gotFile.GetData()), err)
	}
	gotNested, err := handlers.Repository.ReadFile(bobbyCtx, &corev1.ReadFileRequest{
		Slice: bobbySlice,
		Path:  "/bobby/copied/pkg/sub/mod.go",
	})
	if err != nil || string(gotNested.Data) != "package sub\n" {
		t.Fatalf("ReadFile(/bobby/copied/pkg/sub/mod.go) = (%q, %v)", string(gotNested.GetData()), err)
	}

	// Verify Bobby's ref advanced to copyDirRes.CommitId while Alice's ref stayed at aliceC2!
	bobbyHead, err := handlers.Repository.GetRef(bobbyCtx, &corev1.GetRefRequest{RefName: storage.AccountMainRef("bobby")})
	if err != nil || bobbyHead.CommitId != copyDirRes.CommitId {
		t.Fatalf("bobby head = (%v, %v), want %s", bobbyHead, err, copyDirRes.CommitId)
	}
	aliceHeadAfter, err := handlers.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{RefName: storage.AccountMainRef("alice")})
	if err != nil || aliceHeadAfter.CommitId != aliceC2 {
		t.Fatalf("alice head moved to %v, want %s", aliceHeadAfter, aliceC2)
	}
}

func TestAnonymousPublicSliceReadSequenceOnPerAccountRef(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	mem.SetPerAccountRefs(true)

	ctx := context.Background()
	ownerID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_arvoredo", "arvoredo@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject: %v", err)
	}
	ownerCtx := authctx.WithSubjectID(ctx, ownerID)
	if _, err := mem.Auth.ChooseUsername(ctx, ownerID, "arvoredo"); err != nil {
		t.Fatalf("ChooseUsername: %v", err)
	}

	pubSlice := &corev1.SliceRef{Account: "arvoredo", Slice: "showcase"}
	if _, err := handlers.Slice.CreateSlice(ownerCtx, &corev1.CreateSliceRequest{
		Ref:           pubSlice,
		IncludedPaths: []string{"/arvoredo/showcase"},
		Visibility:    "public",
	}); err != nil {
		t.Fatalf("CreateSlice(arvoredo/showcase): %v", err)
	}

	acctRefName := storage.AccountMainRef("arvoredo")
	refBefore, err := handlers.Repository.GetRef(ownerCtx, &corev1.GetRefRequest{RefName: acctRefName})
	if err != nil {
		t.Fatalf("GetRef(%s): %v", acctRefName, err)
	}

	c1 := refBefore.CommitId
	for _, f := range []struct {
		path    string
		content string
	}{
		{"/arvoredo/showcase/Encaixe-A4.html", "<html><body>Encaixe</body></html>\n"},
		{"/arvoredo/showcase/README.md", "# Arvoredo Showcase\n\nPublic files rendered from account ref.\n"},
		{"/arvoredo/showcase/Leia-me.txt", "Instrucoes\n"},
	} {
		_, next := landFileOnSlice(t, ownerCtx, mem.Changesets, handlers, pubSlice, acctRefName, c1, f.path, f.content, "add "+f.path)
		c1 = next
	}

	// Exact anonymous browser read sequence: ResolveSlice + GetRef({ Slice }) -> ListDirectory -> RenderFile.
	resolved, err := handlers.Slice.ResolveSlice(ctx, &corev1.ResolveSliceRequest{Ref: pubSlice})
	if err != nil {
		t.Fatalf("Anon ResolveSlice: %v", err)
	}
	if resolved.GetTargetRef() != acctRefName || resolved.GetHeadCommitId() != c1 {
		t.Fatalf("ResolveSlice target_ref=%q head=%q, want %q@%q", resolved.GetTargetRef(), resolved.GetHeadCommitId(), acctRefName, c1)
	}
	gotRef, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{Slice: pubSlice})
	if err != nil {
		t.Fatalf("Anon GetRef({Slice}): %v", err)
	}
	if gotRef.GetName() != acctRefName || gotRef.GetCommitId() != c1 {
		t.Fatalf("Anon GetRef({Slice}) = %q@%q, want %q@%q", gotRef.GetName(), gotRef.GetCommitId(), acctRefName, c1)
	}

	dir, err := handlers.Repository.ListDirectory(ctx, &corev1.ListDirectoryRequest{
		Slice:    pubSlice,
		CommitId: gotRef.GetCommitId(),
		Path:     "/arvoredo/showcase",
	})
	if err != nil {
		t.Fatalf("Anon ListDirectory at account head: %v", err)
	}
	gotNames := make(map[string]bool, len(dir.GetEntries()))
	for _, e := range dir.GetEntries() {
		gotNames[e.GetName()] = true
	}
	for _, want := range []string{"Encaixe-A4.html", "README.md", "Leia-me.txt"} {
		if !gotNames[want] {
			t.Fatalf("Anon ListDirectory missing %q; got %+v", want, gotNames)
		}
	}

	rendered, err := handlers.Repository.RenderFile(ctx, &corev1.RenderFileRequest{
		Slice:    pubSlice,
		CommitId: gotRef.GetCommitId(),
		Path:     "/arvoredo/showcase/README.md",
	})
	if err != nil {
		t.Fatalf("Anon RenderFile(README.md): %v", err)
	}
	if !strings.Contains(rendered.GetHtml(), "Arvoredo Showcase") {
		t.Fatalf("RenderFile HTML missing expected title: %q", rendered.GetHtml())
	}

	// Contrast: reading at refs/global/main would NOT contain /arvoredo/showcase.
	globalRef, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
	if err != nil {
		t.Fatalf("GetRef(global): %v", err)
	}
	if globalRef.GetCommitId() == c1 {
		t.Fatalf("expected global ref %q to differ from account ref head %q", globalRef.GetCommitId(), c1)
	}
	if _, err := handlers.Repository.ListDirectory(ctx, &corev1.ListDirectoryRequest{
		Slice:    pubSlice,
		CommitId: globalRef.GetCommitId(),
		Path:     "/arvoredo/showcase",
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("ListDirectory at refs/global/main err = %v, want NotFound", err)
	}
}

func TestPerAccountRefsLandQueueTemplatesAndRequiredChecks(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	defer func() { _ = handlers.LandQueue.Close(context.Background()) }()
	mem.SetPerAccountRefs(true)

	ctx := context.Background()
	aliceID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_alice_p1", "alice-p1@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject: %v", err)
	}
	aliceCtx := authctx.WithSubjectID(ctx, aliceID)
	if _, err := mem.Auth.ChooseUsername(ctx, aliceID, "alice"); err != nil {
		t.Fatalf("ChooseUsername: %v", err)
	}

	acctRef := storage.AccountMainRef("alice")
	aliceSlice := &corev1.SliceRef{Account: "alice", Slice: "home"}
	headBefore, err := handlers.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{Slice: aliceSlice})
	if err != nil {
		t.Fatalf("GetRef(alice/home): %v", err)
	}
	if headBefore.GetName() != acctRef {
		t.Fatalf("GetRef name = %q, want %q", headBefore.GetName(), acctRef)
	}

	// Land a v2 template and a v2 folder config with a required check on refs/accounts/alice/main.
	tplYAML := "version: 2\nkind: template\nbash:\n  run: \"echo ok\"\n"
	_, headTpl := landFileOnSlice(t, aliceCtx, mem.Changesets, handlers, aliceSlice, "", headBefore.GetCommitId(), "/alice/app/ci.yaml", tplYAML, "add alice template")
	configYAML := "version: 2\nchecks:\n  build:\n    required: true\n    container:\n      image: alpine\n    run: \"echo build\"\n"
	_, headAfter := landFileOnSlice(t, aliceCtx, mem.Changesets, handlers, aliceSlice, "", headTpl, "/alice/app/.gitslice/config.yaml", configYAML, "add alice folder config")

	// 1. sliceTemplateLoader with empty CallerRootTreeID must resolve refs/accounts/alice/main, not refs/global/main.
	loader := &sliceTemplateLoader{
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Auth:       mem.Auth,
		Tree:       TreeFiles{Repository: mem.Repository, Objects: mem.Objects},
	}
	resolvedTpl, err := loader.LoadAndAuthorize(ctx, "alice", "", workflowspec.UsesRef{
		Raw:     "/alice/app/ci",
		Account: "alice",
		Folder:  "/alice/app",
		Name:    "ci",
	})
	if err != nil {
		t.Fatalf("LoadAndAuthorize: %v", err)
	}
	if resolvedTpl.CommitID != headAfter || resolvedTpl.FilePath != "/alice/app/ci.yaml" {
		t.Fatalf("LoadAndAuthorize = (%q @ %q), want (/alice/app/ci.yaml @ %q)", resolvedTpl.FilePath, resolvedTpl.CommitID, headAfter)
	}

	// 2. folderRequiredChecksForPaths must resolve refs/accounts/alice/main for account "alice".
	required, err := handlers.Changeset.folderRequiredChecksForPaths(ctx, "alice", headAfter, []string{"/alice/app/main.go"})
	if err != nil {
		t.Fatalf("folderRequiredChecksForPaths: %v", err)
	}
	if len(required) != 1 || required[0] != "app/build" {
		t.Fatalf("folderRequiredChecksForPaths = %v, want [app/build]", required)
	}

	// 3. ListLandQueue with empty TargetRef must resolve refs/accounts/alice/main.
	listed, err := handlers.Changeset.ListLandQueue(aliceCtx, &corev1.ListLandQueueRequest{
		Slice: aliceSlice,
	})
	if err != nil {
		t.Fatalf("ListLandQueue: %v", err)
	}
	if listed.GetTargetRef() != acctRef {
		t.Fatalf("ListLandQueue TargetRef = %q, want %q", listed.GetTargetRef(), acctRef)
	}
}

type failingTargetRefAuthStore struct {
	storage.AuthStore
	failAccount string
}

func (f *failingTargetRefAuthStore) AccountDefaultTargetRef(ctx context.Context, accountSlug string) (string, error) {
	if accountSlug == f.failAccount {
		return "", fmt.Errorf("simulated db lookup timeout")
	}
	return f.AuthStore.AccountDefaultTargetRef(ctx, accountSlug)
}

type frozenAwareMemoryLandQueueStore struct {
	*memory.LandQueueStore
	frozen bool
}

func (s *frozenAwareMemoryLandQueueStore) GlobalRefFrozen() bool { return s.frozen }

func (s *frozenAwareMemoryLandQueueStore) UpsertLandQueueEntry(ctx context.Context, entry storage.LandQueueEntry) error {
	if s.frozen && !storage.IsTerminalLandQueueState(entry.State) && (strings.TrimSpace(entry.TargetRef) == "" || strings.TrimSpace(entry.TargetRef) == storage.DefaultTargetRef) {
		return fmt.Errorf("%w: upsert_land_queue_entry cannot mutate %s", storage.ErrGlobalRefFrozen, storage.DefaultTargetRef)
	}
	return s.LandQueueStore.UpsertLandQueueEntry(ctx, entry)
}

func TestPhase3BServiceFreezeAliasLandQueueRecoveryAndManifestGuards(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	defer func() { _ = handlers.LandQueue.Close(context.Background()) }()
	mem.SetPerAccountRefs(true)
	mem.SetFreezeGlobalRef(true)

	ctx := context.Background()
	aliceID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_frz_svc_alice", "frz-svc@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject: %v", err)
	}
	aliceCtx := authctx.WithSubjectID(ctx, aliceID)
	if _, err := mem.Auth.ChooseUsername(ctx, aliceID, "frzsvc"); err != nil {
		t.Fatalf("ChooseUsername: %v", err)
	}
	aliceSlice := &corev1.SliceRef{Account: "frzsvc", Slice: "home"}
	acctRef := storage.AccountMainRef("frzsvc")

	// 1. B3: Account-scoped RPC supplying legacy alias "refs/global/main" must
	// resolve to refs/accounts/frzsvc/main and succeed even while global is frozen!
	head0, err := handlers.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{Slice: aliceSlice, RefName: storage.DefaultTargetRef})
	if err != nil {
		t.Fatalf("GetRef(legacy alias): %v", err)
	}
	if head0.GetName() != acctRef {
		t.Fatalf("GetRef(legacy alias) name = %q, want %q", head0.GetName(), acctRef)
	}
	_, head1 := landFileOnSlice(t, aliceCtx, mem.Changesets, handlers, aliceSlice, storage.DefaultTargetRef, head0.GetCommitId(), "/frzsvc/hello.txt", "hello frozen global\n", "land via legacy alias")
	if head1 == "" || head1 == head0.GetCommitId() {
		t.Fatalf("expected account head to advance via legacy alias while global frozen")
	}

	// 2. P1-4: svckit.GRPCError maps ErrGlobalRefFrozen to FailedPrecondition and
	// does NOT wrap ErrConflict.
	if errors.Is(storage.ErrGlobalRefFrozen, storage.ErrConflict) {
		t.Fatal("ErrGlobalRefFrozen must not wrap ErrConflict")
	}
	if got := status.Code(grpcError(storage.ErrGlobalRefFrozen)); got != codes.FailedPrecondition {
		t.Fatalf("grpcError(ErrGlobalRefFrozen) code = %v, want FailedPrecondition", got)
	}

	// 3. P1-2 / B6: LandQueue.Recover quarantines stale global entries across
	// queued/validating/bisecting/landing while recovering healthy account entries.
	lqStore := &frozenAwareMemoryLandQueueStore{
		LandQueueStore: memory.NewLandQueueStore(),
		frozen:         false,
	}
	for i, st := range []string{"queued", "validating", "bisecting", "landing"} {
		if err := lqStore.UpsertLandQueueEntry(ctx, storage.LandQueueEntry{
			ID: fmt.Sprintf("lq_global_%d", i), Account: "legacy", SliceName: "home",
			TargetRef: storage.DefaultTargetRef, ChangesetID: fmt.Sprintf("cs_g_%d", i),
			ExpectedPatchsetID: "ps_1", SubmittedBy: aliceID, State: st,
		}); err != nil {
			t.Fatalf("seed global lq entry (%s): %v", st, err)
		}
	}
	if err := lqStore.UpsertLandQueueEntry(ctx, storage.LandQueueEntry{
		ID: "lq_healthy_1", Account: "frzsvc", SliceName: "home",
		TargetRef: acctRef, ChangesetID: "cs_healthy_1",
		ExpectedPatchsetID: "ps_h1", SubmittedBy: aliceID, State: "validating",
	}); err != nil {
		t.Fatalf("seed healthy lq entry: %v", err)
	}
	lqStore.frozen = true

	lq := NewLandQueue(
		BatchValidatorFunc(func(ctx context.Context, _ LandQueueKey, _ []LandEntry) (BatchValidationResult, error) {
			<-ctx.Done()
			return BatchValidationResult{}, ctx.Err()
		}),
		BatchLanderFunc(func(ctx context.Context, _ LandQueueKey, _ LandEntry) (string, error) {
			return "", nil
		}),
		LandQueueConfig{Store: lqStore},
	)
	defer func() { _ = lq.Close(context.Background()) }()
	recovered, err := lq.Recover(ctx)
	if err != nil {
		t.Fatalf("LandQueue.Recover while global frozen: %v", err)
	}
	if recovered != 1 {
		t.Fatalf("recovered = %d, want 1 (only healthy account entry)", recovered)
	}
	for i := 0; i < 4; i++ {
		got, err := lqStore.GetLandQueueEntry(ctx, fmt.Sprintf("lq_global_%d", i))
		if err != nil {
			t.Fatalf("GetLandQueueEntry(lq_global_%d): %v", i, err)
		}
		if got.State != "errored" || !strings.Contains(got.FailureReason, "frozen") {
			t.Fatalf("lq_global_%d = (%q, %q), want quarantined errored with frozen reason", i, got.State, got.FailureReason)
		}
	}
	healthy, err := lqStore.GetLandQueueEntry(ctx, "lq_healthy_1")
	if err != nil || healthy.State == "errored" {
		t.Fatalf("lq_healthy_1 after recovery = (%+v, %v), want active healthy entry", healthy, err)
	}

	// 4. P1-1: MigrateAllSliceManifests must NOT fall back to refs/global/main
	// when ResolveAccountTargetRef errors.
	summary, err := MigrateAllSliceManifests(ctx, SliceManifestMigrationDeps{
		Auth:       &failingTargetRefAuthStore{AuthStore: mem.Auth, failAccount: "frzsvc"},
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Blobs:      mem.Blobs,
		Objects:    mem.Objects,
		Mirrors:    mem.GitMirrors,
	})
	if err == nil || !strings.Contains(err.Error(), "resolve target ref for frzsvc") {
		t.Fatalf("MigrateAllSliceManifests on lookup error = (%+v, %v), want resolve target ref error", summary, err)
	}
}

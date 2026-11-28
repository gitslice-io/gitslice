package service

import (
	"context"
	"strings"
	"testing"

	"gitslice.io/gitslice/internal/authctx"
	"gitslice.io/gitslice/internal/objectid"
	"gitslice.io/gitslice/internal/objectstore"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSliceServiceUsesInMemoryRepositoryValidation(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	// Creating a slice with a new directory creates the directory directly.
	createdNew, err := handlers.Slice.CreateSlice(ctx, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "acme", Slice: "glassbox"},
		IncludedPaths: []string{"/acme/apps/glassbox"},
		Visibility:    "private",
	})
	if err != nil {
		t.Fatalf("CreateSlice with new dir failed: %v", err)
	}
	if createdNew.Ref.Account != "acme" || createdNew.Ref.Slice != "glassbox" {
		t.Fatalf("unexpected slice: %#v", createdNew)
	}
	ref, err := mem.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := mem.Repository.GetEntry(ctx, ref.CommitId, "/acme/apps/glassbox")
	if err != nil || entry.Kind != "directory" {
		t.Fatalf("expected /acme/apps/glassbox directory to be created, got entry=%#v err=%v", entry, err)
	}

	// Duplicate slice creation must fail without creating orphaned directories.
	_, err = handlers.Slice.CreateSlice(ctx, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "acme", Slice: "glassbox"},
		IncludedPaths: []string{"/acme/orphan-dir"},
		Visibility:    "private",
	})
	if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate CreateSlice code = %v, want AlreadyExists (err=%v)", status.Code(err), err)
	}
	refAfterDup, err := mem.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Repository.GetEntry(ctx, refAfterDup.CommitId, "/acme/orphan-dir"); err == nil {
		t.Fatalf("duplicate CreateSlice should not have created /acme/orphan-dir")
	}

	data := []byte("package payment\n")
	hash := objectid.RawContentHash(data)
	mem.PutObject(objectstore.BlobKey(hash), data)
	mem.PutCommitWithFiles("commit_payment", []storage.FileEntry{{
		Path:        "/acme/payment/main.go",
		BlobID:      objectid.BlobID(data),
		ContentHash: hash,
		Mode:        0o100644,
		Size:        int64(len(data)),
	}}, []string{"/acme/payment/main.go"})

	// Creating a slice whose new path descends through a file must be rejected.
	_, err = handlers.Slice.CreateSlice(ctx, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "acme", Slice: "under-file"},
		IncludedPaths: []string{"/acme/payment/main.go/sub"},
		Visibility:    "private",
	})
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "is not a directory") {
		t.Fatalf("CreateSlice under file error = %v, want InvalidArgument not-a-directory", err)
	}

	slice, err := handlers.Slice.CreateSlice(ctx, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "acme", Slice: "payment"},
		IncludedPaths: []string{"/acme/payment"},
		Visibility:    "private",
	})
	if err != nil {
		t.Fatal(err)
	}
	if slice.Ref.Account != "acme" || slice.Ref.Slice != "payment" {
		t.Fatalf("unexpected slice: %#v", slice)
	}

	// Updating a slice to a non-existent path is still rejected.
	_, err = handlers.Slice.UpdateSliceDefinition(ctx, &corev1.UpdateSliceDefinitionRequest{
		SliceId:                slice.Id,
		ExpectedDefinitionHash: slice.DefinitionHash,
		Definition: &corev1.SliceDefinition{
			IncludedPaths: []string{"/acme/missing-update"},
			Visibility:    "private",
		},
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "included path does not exist") {
		t.Fatalf("UpdateSliceDefinition missing path error = %v, want FailedPrecondition", err)
	}
}

// An account page lists a person's public slices for anyone; the account's own
// members also see the private ones.
func TestListSlicesShowsNonMembersOnlyPublicSlices(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	alice := authctx.WithSubjectID(context.Background(), "user_alice")

	data := []byte("package api\n")
	hash := objectid.RawContentHash(data)
	mem.PutObject(objectstore.BlobKey(hash), data)
	mem.PutCommitWithFiles("commit_api", []storage.FileEntry{{
		Path:        "/acme/payment/api/main.go",
		BlobID:      objectid.BlobID(data),
		ContentHash: hash,
		Mode:        0o100644,
		Size:        int64(len(data)),
	}}, []string{"/acme/payment/api/main.go"})
	for name, visibility := range map[string]string{"secret": "private", "open": "public"} {
		if _, err := handlers.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
			Ref:           &corev1.SliceRef{Account: "acme", Slice: name},
			IncludedPaths: []string{"/acme/payment"},
			Visibility:    visibility,
		}); err != nil {
			t.Fatal(err)
		}
	}

	for who, ctx := range map[string]context.Context{
		"a signed-in outsider": authctx.WithSubjectID(context.Background(), "user_bob"),
		"an anonymous visitor": context.Background(),
	} {
		listed, err := handlers.Slice.ListSlices(ctx, &corev1.ListSlicesRequest{Account: "acme"})
		if err != nil {
			t.Fatalf("%s: %v", who, err)
		}
		if !sliceListContains(listed.Slices, "open") || sliceListContains(listed.Slices, "secret") {
			t.Fatalf("%s should see only the public slice: %#v", who, listed.Slices)
		}
	}
	listed, err := handlers.Slice.ListSlices(alice, &corev1.ListSlicesRequest{Account: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	if !sliceListContains(listed.Slices, "open") || !sliceListContains(listed.Slices, "secret") {
		t.Fatalf("a member should see every slice: %#v", listed.Slices)
	}
}

func TestListSlicesPagesThroughAnAccountAndRejectsUnknownAccounts(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	alice := authctx.WithSubjectID(context.Background(), "user_alice")
	data := []byte("package api\n")
	hash := objectid.RawContentHash(data)
	mem.PutObject(objectstore.BlobKey(hash), data)
	mem.PutCommitWithFiles("commit_api", []storage.FileEntry{{
		Path:        "/acme/payment/api/main.go",
		BlobID:      objectid.BlobID(data),
		ContentHash: hash,
		Mode:        0o100644,
		Size:        int64(len(data)),
	}}, []string{"/acme/payment/api/main.go"})
	for _, name := range []string{"delta", "alpha", "charlie", "bravo", "echo"} {
		if _, err := handlers.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
			Ref:           &corev1.SliceRef{Account: "acme", Slice: name},
			IncludedPaths: []string{"/acme/payment"},
			Visibility:    "public",
		}); err != nil {
			t.Fatal(err)
		}
	}

	var names []string
	cursor := ""
	pages := 0
	for {
		page, err := handlers.Slice.ListSlices(context.Background(), &corev1.ListSlicesRequest{Account: "acme", Cursor: cursor, PageSize: 2})
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, slice := range page.Slices {
			names = append(names, slice.Ref.Slice)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	// Only public slices count, and "payment" and "home" fixtures are not public.
	want := []string{"alpha", "bravo", "charlie", "delta", "echo"}
	if len(names) != len(want) || pages != 3 {
		t.Fatalf("paged names = %v in %d pages, want %v in 3", names, pages, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("paged names = %v, want %v", names, want)
		}
	}

	first, err := handlers.Slice.ListSlices(context.Background(), &corev1.ListSlicesRequest{Account: "acme"})
	if err != nil || first.AccountKind == "" {
		t.Fatalf("ListSlices should say what the account is: %+v, %v", first, err)
	}

	_, err = handlers.Slice.ListSlices(context.Background(), &corev1.ListSlicesRequest{Account: "nobody-here"})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("an unknown account should be not found, got %v", err)
	}

	// Sort validation rejects unknown sort orders, while "newest" and "active" paginate cleanly.
	_, err = handlers.Slice.ListSlices(context.Background(), &corev1.ListSlicesRequest{Account: "acme", Sort: "bogus"})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid sort code = %v, want InvalidArgument", status.Code(err))
	}

	var newest []string
	cursor = ""
	for {
		page, err := handlers.Slice.ListSlices(alice, &corev1.ListSlicesRequest{Account: "acme", Cursor: cursor, PageSize: 2, Sort: "newest"})
		if err != nil {
			t.Fatalf("ListSlices sort=newest: %v", err)
		}
		for _, slice := range page.Slices {
			newest = append(newest, slice.Ref.Slice)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if len(newest) == 0 || newest[0] != "home" {
		t.Fatalf("newest slices = %v, want home first", newest)
	}
}

func TestSliceCRUDAndCommitHistoryUseInMemoryStorage(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	data := []byte("package api\n")
	hash := objectid.RawContentHash(data)
	mem.PutObject(objectstore.BlobKey(hash), data)
	mem.PutCommitWithFiles("commit_api", []storage.FileEntry{{
		Path:        "/acme/payment/api/main.go",
		BlobID:      objectid.BlobID(data),
		ContentHash: hash,
		Mode:        0o100644,
		Size:        int64(len(data)),
	}}, []string{"/acme/payment/api/main.go"})

	slice, err := handlers.Slice.CreateSlice(ctx, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "acme", Slice: "api"},
		IncludedPaths: []string{"/acme/payment"},
		Visibility:    "private",
	})
	if err != nil {
		t.Fatal(err)
	}
	listed, err := handlers.Slice.ListSlices(ctx, &corev1.ListSlicesRequest{Account: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	if !sliceListContains(listed.Slices, "api") {
		t.Fatalf("ListSlices did not include api: %#v", listed.Slices)
	}
	definition, err := handlers.Slice.UpdateSliceDefinition(ctx, &corev1.UpdateSliceDefinitionRequest{
		SliceId:                slice.Id,
		ExpectedDefinitionHash: slice.DefinitionHash,
		Definition: &corev1.SliceDefinition{
			IncludedPaths: []string{"/acme/payment/api"},
			Visibility:    "private",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(definition.IncludedPaths, ",") != "/acme/payment/api" {
		t.Fatalf("updated included paths = %#v", definition.IncludedPaths)
	}
	definitionHistory, err := handlers.Slice.ListSliceDefinitionVersions(ctx, &corev1.ListSliceDefinitionVersionsRequest{SliceId: slice.Id})
	if err != nil {
		t.Fatal(err)
	}
	if len(definitionHistory.Versions) != 2 || definitionHistory.Versions[0].Version != 2 || definitionHistory.Versions[1].Version != 1 {
		t.Fatalf("unexpected definition history: %#v", definitionHistory.Versions)
	}
	for _, version := range definitionHistory.Versions {
		if version.CreatedBy != "user_alice" || version.CreatedAt == "" {
			t.Fatalf("unexpected definition history metadata: %#v", version)
		}
	}
	history, err := handlers.Repository.ListCommits(ctx, &corev1.ListCommitsRequest{
		Path:  "/acme/payment/api",
		Slice: &corev1.SliceRef{Account: "acme", Slice: "api"},
		Limit: 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(history.Commits) != 1 || history.Commits[0].Id != "commit_api" {
		t.Fatalf("unexpected commit history: %#v", history.Commits)
	}
	if _, err := handlers.Slice.DeleteSlice(ctx, &corev1.DeleteSliceRequest{SliceId: slice.Id}); err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Slice.GetSlice(ctx, &corev1.GetSliceRequest{SliceId: slice.Id}); err == nil {
		t.Fatalf("GetSlice after delete succeeded")
	}
}

func TestUpdateSliceDefinitionRejectsHomeIncludedPathChange(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	subjectID, err := mem.Auth.EnsureExternalSubject(context.Background(), storage.ProviderClerk, "clerk_nico", "nico@example.com")
	if err != nil {
		t.Fatal(err)
	}
	ctx := authctx.WithSubjectID(context.Background(), subjectID)
	if _, err := handlers.Auth.ChooseUsername(ctx, &corev1.ChooseUsernameRequest{Username: "nico"}); err != nil {
		t.Fatal(err)
	}
	home, err := handlers.Slice.ResolveSlice(ctx, &corev1.ResolveSliceRequest{
		Ref: &corev1.SliceRef{Account: "nico", Slice: "home"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Changing the home slice's included paths must be rejected.
	_, err = handlers.Slice.UpdateSliceDefinition(ctx, &corev1.UpdateSliceDefinitionRequest{
		SliceId:                home.Id,
		ExpectedDefinitionHash: home.DefinitionHash,
		Definition: &corev1.SliceDefinition{
			IncludedPaths: []string{"/nico", "/nico/extra"},
			Visibility:    home.Definition.Visibility,
		},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("changing home included paths: got err=%v, want InvalidArgument", err)
	}

	// Other fields (visibility) may still change while paths are unchanged.
	updated, err := handlers.Slice.UpdateSliceDefinition(ctx, &corev1.UpdateSliceDefinitionRequest{
		SliceId:                home.Id,
		ExpectedDefinitionHash: home.DefinitionHash,
		Definition: &corev1.SliceDefinition{
			IncludedPaths: home.Definition.IncludedPaths,
			Visibility:    "private",
		},
	})
	if err != nil {
		t.Fatalf("changing home visibility (paths unchanged): %v", err)
	}
	if updated.Visibility != "private" {
		t.Fatalf("home visibility = %q, want private", updated.Visibility)
	}
}

func TestCreateAndUpdateSliceRequiredHumanApprovals(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	seedData := []byte("seed\n")
	seedHash := objectid.RawContentHash(seedData)
	mem.PutObject(objectstore.BlobKey(seedHash), seedData)
	mem.PutCommitWithFiles("commit_human_approvals_seed", []storage.FileEntry{{
		Path:        "/acme/human-approvals/seed.txt",
		BlobID:      objectid.BlobID(seedData),
		ContentHash: seedHash,
		Mode:        0o100644,
		Size:        int64(len(seedData)),
	}}, []string{"/acme/human-approvals/seed.txt"})
	ref := &corev1.SliceRef{Account: "acme", Slice: "human-approvals"}

	if _, err := handlers.Slice.CreateSlice(ctx, &corev1.CreateSliceRequest{
		Ref:                    ref,
		IncludedPaths:          []string{"/acme/human-approvals"},
		Visibility:             "private",
		RequiredHumanApprovals: -1,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("CreateSlice negative required_human_approvals code = %v, want InvalidArgument (err=%v)", status.Code(err), err)
	}

	created, err := handlers.Slice.CreateSlice(ctx, &corev1.CreateSliceRequest{
		Ref:                    ref,
		IncludedPaths:          []string{"/acme/human-approvals"},
		Visibility:             "private",
		RequiredApprovals:      2,
		RequiredHumanApprovals: 1,
	})
	if err != nil {
		t.Fatalf("CreateSlice failed: %v", err)
	}
	if created.GetDefinition().GetRequiredHumanApprovals() != 1 {
		t.Fatalf("created RequiredHumanApprovals = %d, want 1", created.GetDefinition().GetRequiredHumanApprovals())
	}

	resolved, err := handlers.Slice.ResolveSlice(ctx, &corev1.ResolveSliceRequest{Ref: ref})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.GetDefinition().GetRequiredHumanApprovals() != 1 {
		t.Fatalf("ResolveSlice RequiredHumanApprovals = %d, want 1", resolved.GetDefinition().GetRequiredHumanApprovals())
	}

	if _, err := handlers.Slice.UpdateSliceDefinition(ctx, &corev1.UpdateSliceDefinitionRequest{
		SliceId:                created.GetId(),
		ExpectedDefinitionHash: created.GetDefinitionHash(),
		Definition: &corev1.SliceDefinition{
			IncludedPaths:          []string{"/acme/human-approvals"},
			Visibility:             "private",
			RequiredApprovals:      2,
			RequiredHumanApprovals: -1,
		},
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("UpdateSliceDefinition negative required_human_approvals code = %v, want InvalidArgument (err=%v)", status.Code(err), err)
	}

	updated, err := handlers.Slice.UpdateSliceDefinition(ctx, &corev1.UpdateSliceDefinitionRequest{
		SliceId:                created.GetId(),
		ExpectedDefinitionHash: created.GetDefinitionHash(),
		Definition: &corev1.SliceDefinition{
			IncludedPaths:          []string{"/acme/human-approvals"},
			Visibility:             "private",
			RequiredApprovals:      2,
			RequiredHumanApprovals: 2,
		},
	})
	if err != nil {
		t.Fatalf("UpdateSliceDefinition to 2 failed: %v", err)
	}
	if updated.GetRequiredHumanApprovals() != 2 {
		t.Fatalf("updated RequiredHumanApprovals = %d, want 2", updated.GetRequiredHumanApprovals())
	}

	// Lowering back to 0 must restore the exact legacy hash when required_human_approvals == 0.
	gotAfterUpdate, err := handlers.Slice.ResolveSlice(ctx, &corev1.ResolveSliceRequest{Ref: ref})
	if err != nil {
		t.Fatal(err)
	}
	zeroDef, err := handlers.Slice.UpdateSliceDefinition(ctx, &corev1.UpdateSliceDefinitionRequest{
		SliceId:                created.GetId(),
		ExpectedDefinitionHash: gotAfterUpdate.GetDefinitionHash(),
		Definition: &corev1.SliceDefinition{
			IncludedPaths:          []string{"/acme/human-approvals"},
			Visibility:             "private",
			RequiredApprovals:      2,
			RequiredHumanApprovals: 0,
		},
	})
	if err != nil {
		t.Fatalf("UpdateSliceDefinition back to 0 failed: %v", err)
	}
	if zeroDef.GetRequiredHumanApprovals() != 0 {
		t.Fatalf("zeroDef RequiredHumanApprovals = %d, want 0", zeroDef.GetRequiredHumanApprovals())
	}

	versionsResp, err := handlers.Slice.ListSliceDefinitionVersions(ctx, &corev1.ListSliceDefinitionVersionsRequest{SliceId: created.GetId(), PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(versionsResp.GetVersions()) != 3 {
		t.Fatalf("versions count = %d, want 3", len(versionsResp.GetVersions()))
	}
	if got := []int32{versionsResp.GetVersions()[0].GetRequiredHumanApprovals(), versionsResp.GetVersions()[1].GetRequiredHumanApprovals(), versionsResp.GetVersions()[2].GetRequiredHumanApprovals()}; got[0] != 0 || got[1] != 2 || got[2] != 1 {
		t.Fatalf("version required_human_approvals = %v, want [0 2 1]", got)
	}
	if versionsResp.GetVersions()[0].GetDefinitionHash() == versionsResp.GetVersions()[1].GetDefinitionHash() ||
		versionsResp.GetVersions()[1].GetDefinitionHash() == versionsResp.GetVersions()[2].GetDefinitionHash() {
		t.Fatalf("expected distinct definition hashes when required_human_approvals changes: %+v", versionsResp.GetVersions())
	}
	gotZero, err := handlers.Slice.GetSlice(ctx, &corev1.GetSliceRequest{SliceId: created.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	if gotZero.GetDefinition().GetRequiredHumanApprovals() != 0 {
		t.Fatalf("GetSlice RequiredHumanApprovals = %d, want 0", gotZero.GetDefinition().GetRequiredHumanApprovals())
	}
}

package svckit

import (
	"context"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeVisibilityAuth struct {
	accountKinds map[string]string
	accountRoles map[string]map[string]string // account -> subject -> role
	sliceRoles   map[string]map[string]string // sliceID -> subject -> role
}

func (f *fakeVisibilityAuth) AccountKind(_ context.Context, accountSlug string) (string, error) {
	kind, ok := f.accountKinds[accountSlug]
	if !ok {
		return "", storage.ErrNotFound
	}
	return kind, nil
}

func (f *fakeVisibilityAuth) AccountRole(_ context.Context, subjectID, accountSlug string) (string, error) {
	return f.accountRoles[accountSlug][subjectID], nil
}

func (f *fakeVisibilityAuth) SliceRole(_ context.Context, subjectID, sliceID string) (string, error) {
	return f.sliceRoles[sliceID][subjectID], nil
}

func (f *fakeVisibilityAuth) SliceGroupRole(_ context.Context, _, _ string) (string, error) {
	return "", nil
}

type fakeSliceListStore struct {
	storage.SliceStore
	pages map[string]struct {
		slices []*corev1.Slice
		next   string
	}
	calls int
}

func (f *fakeSliceListStore) ListSorted(
	_ context.Context,
	_, _, _, afterCursor string,
	_ int,
	_ bool,
	_ storage.SliceSort,
) ([]*corev1.Slice, string, error) {
	f.calls++
	page := f.pages[afterCursor]
	return page.slices, page.next, nil
}

func TestSliceScopedPrincipal(t *testing.T) {
	if _, ok := SliceScopedPrincipal(context.Background(), "user_1"); ok {
		t.Fatal("expected false without principal")
	}

	unscopedCtx := authctx.WithPrincipal(context.Background(), authctx.Principal{
		SubjectID: "user_1",
		KeyID:     "key_1",
	})
	if _, ok := SliceScopedPrincipal(unscopedCtx, "user_1"); ok {
		t.Fatal("expected false for unrestricted API key")
	}

	scopedCtx := authctx.WithPrincipal(context.Background(), authctx.Principal{
		SubjectID:     "user_1",
		KeyID:         "key_2",
		HasSliceScope: true,
		SliceIDs:      []string{"sl_a"},
	})
	if _, ok := SliceScopedPrincipal(scopedCtx, "user_other"); ok {
		t.Fatal("expected false when subjectID does not match principal")
	}
	p, ok := SliceScopedPrincipal(scopedCtx, "user_1")
	if !ok || p.KeyID != "key_2" || !p.AllowsSlice("sl_a") {
		t.Fatalf("unexpected principal: ok=%v p=%+v", ok, p)
	}
}

func TestResolveAccountSliceVisibility(t *testing.T) {
	auth := &fakeVisibilityAuth{
		accountKinds: map[string]string{"acme": "organization"},
		accountRoles: map[string]map[string]string{
			"acme": {"user_member": "reader"},
		},
	}

	// Missing account -> NotFound.
	if _, err := ResolveAccountSliceVisibility(context.Background(), auth, "user_member", "missing"); status.Code(err) != codes.NotFound {
		t.Fatalf("missing account code = %v, want NotFound", status.Code(err))
	}

	// Anonymous -> public.
	vis, err := ResolveAccountSliceVisibility(context.Background(), auth, "", "ACME")
	if err != nil {
		t.Fatalf("anonymous ResolveAccountSliceVisibility: %v", err)
	}
	if vis.Account != "acme" || vis.AccountKind != "organization" || vis.VisibilityMode != "public" || vis.Scoped {
		t.Fatalf("anonymous vis = %+v", vis)
	}

	// Signed-in outsider -> visible.
	vis, err = ResolveAccountSliceVisibility(context.Background(), auth, "user_outsider", "acme")
	if err != nil {
		t.Fatalf("outsider ResolveAccountSliceVisibility: %v", err)
	}
	if vis.VisibilityMode != "visible" || vis.Scoped {
		t.Fatalf("outsider vis = %+v", vis)
	}

	// Member -> all.
	vis, err = ResolveAccountSliceVisibility(context.Background(), auth, "user_member", "acme")
	if err != nil {
		t.Fatalf("member ResolveAccountSliceVisibility: %v", err)
	}
	if vis.VisibilityMode != "all" || vis.Scoped {
		t.Fatalf("member vis = %+v", vis)
	}

	// Slice-scoped member -> all (via stripped memberCtx) with Scoped=true.
	scopedCtx := authctx.WithPrincipal(context.Background(), authctx.Principal{
		SubjectID:     "user_member",
		KeyID:         "key_scoped",
		HasSliceScope: true,
		SliceIDs:      []string{"sl_private"},
	})
	vis, err = ResolveAccountSliceVisibility(scopedCtx, auth, "user_member", "acme")
	if err != nil {
		t.Fatalf("scoped member ResolveAccountSliceVisibility: %v", err)
	}
	if vis.VisibilityMode != "all" || !vis.Scoped || !vis.Principal.AllowsSlice("sl_private") {
		t.Fatalf("scoped member vis = %+v", vis)
	}
}

func TestListReadableAccountSlices(t *testing.T) {
	auth := &fakeVisibilityAuth{
		accountKinds: map[string]string{"acme": "organization"},
		accountRoles: map[string]map[string]string{
			"acme": {"user_member": "reader"},
		},
	}

	// Empty slice scope short-circuits without hitting SliceStore.
	emptyStore := &fakeSliceListStore{}
	emptyPrincipal := authctx.Principal{
		SubjectID:     "user_member",
		KeyID:         "key_empty",
		HasSliceScope: true,
	}
	got, err := ListReadableAccountSlices(context.Background(), auth, emptyStore, "user_member", "acme", "all", true, emptyPrincipal, 50)
	if err != nil || len(got) != 0 || emptyStore.calls != 0 {
		t.Fatalf("empty scope got=%v err=%v calls=%d", got, err, emptyStore.calls)
	}

	// Multi-page pagination with scoped filtering and non-advancing cursor guard.
	slA := &corev1.Slice{Id: "sl_a", Ref: &corev1.SliceRef{Account: "acme", Slice: "a"}, Definition: &corev1.SliceDefinition{Visibility: "private"}}
	slB := &corev1.Slice{Id: "sl_b", Ref: &corev1.SliceRef{Account: "acme", Slice: "b"}, Definition: &corev1.SliceDefinition{Visibility: "private"}}
	slC := &corev1.Slice{Id: "sl_c", Ref: &corev1.SliceRef{Account: "acme", Slice: "c"}, Definition: &corev1.SliceDefinition{Visibility: "public"}}
	store := &fakeSliceListStore{
		pages: map[string]struct {
			slices []*corev1.Slice
			next   string
		}{
			"":  {slices: []*corev1.Slice{slA, nil, slB}, next: "b"},
			"b": {slices: []*corev1.Slice{slC}, next: "b"}, // non-advancing cursor must terminate
		},
	}
	p := authctx.Principal{
		SubjectID:     "user_member",
		KeyID:         "key_scoped",
		HasSliceScope: true,
		SliceIDs:      []string{"sl_a", "sl_c"},
	}
	scopedCtx := authctx.WithPrincipal(context.Background(), p)
	got, err = ListReadableAccountSlices(scopedCtx, auth, store, "user_member", "acme", "all", true, p, 2)
	if err != nil {
		t.Fatalf("ListReadableAccountSlices: %v", err)
	}
	if len(got) != 2 || got[0].GetId() != "sl_a" || got[1].GetId() != "sl_c" {
		t.Fatalf("unexpected scoped slices: %+v", got)
	}
	if store.calls != 2 {
		t.Fatalf("expected 2 ListSorted calls, got %d", store.calls)
	}
}

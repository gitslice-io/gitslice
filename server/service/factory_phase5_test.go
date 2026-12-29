package service

import (
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage/memory"
)

func newPhase5Handlers(t *testing.T) (*memory.Stores, *Handlers) {
	t.Helper()
	mem := memory.New()
	h := New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Runners:       mem.Runners,
		Workflows:     mem.Workflows,
		Issues:        mem.Issues,
		Notifications: mem.Notifications,
	}, mem.Objects, nil)
	return mem, h
}

func TestFrontmatterSearchQueries(t *testing.T) {
	_, h := newPhase5Handlers(t)
	alice := asUser(t, h, "ext_alice_fm", "alice_fm")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "bizorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	sliceRef := &corev1.SliceRef{Account: "bizorg", Slice: "crm"}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           sliceRef,
		IncludedPaths: []string{"/bizorg/crm"},
		Visibility:    "private",
	}); err != nil {
		t.Fatalf("CreateSlice: %v", err)
	}

	commitFile := func(path, content string) {
		t.Helper()
		if _, err := h.Repository.CompareAndSwapFile(alice, &corev1.CompareAndSwapFileRequest{
			Slice:   sliceRef,
			Path:    path,
			Content: []byte(content),
			Message: "seed " + path,
		}); err != nil {
			t.Fatalf("CompareAndSwapFile(%s): %v", path, err)
		}
	}

	commitFile("/bizorg/crm/acme.md", "---\nstatus: blocked\nowner: growth-agent\ntags:\n  - enterprise\n  - billing\n---\n# Acme Corp\nWaiting on enterprise security questionnaire.\n")
	commitFile("/bizorg/crm/beta.md", "---\nstatus: active\nowner: growth-agent\ntags:\n  - smb\n---\n# Beta LLC\nActive onboarding.\n")
	commitFile("/bizorg/crm/notes.txt", "status: blocked\nowner: growth-agent\n")

	// 1. Metadata-only frontmatter query.
	res, err := h.Repository.SearchCode(alice, &corev1.SearchCodeRequest{
		Slice: sliceRef,
		Query: "fm:status=blocked fm:owner=growth-agent",
	})
	if err != nil {
		t.Fatalf("SearchCode(metadata-only): %v", err)
	}
	if res.GetIndexSource() != "frontmatter" {
		t.Fatalf("index_source = %q, want frontmatter", res.GetIndexSource())
	}
	if len(res.GetMatches()) != 1 || res.GetMatches()[0].GetPath() != "/bizorg/crm/acme.md" {
		t.Fatalf("metadata-only matches = %+v, want only /bizorg/crm/acme.md", res.GetMatches())
	}

	// 2. Combined frontmatter + text query.
	res2, err := h.Repository.SearchCode(alice, &corev1.SearchCodeRequest{
		Slice: sliceRef,
		Query: "fm:owner=growth-agent questionnaire",
	})
	if err != nil {
		t.Fatalf("SearchCode(combined): %v", err)
	}
	if len(res2.GetMatches()) != 1 || res2.GetMatches()[0].GetPath() != "/bizorg/crm/acme.md" || !strings.Contains(res2.GetMatches()[0].GetText(), "questionnaire") {
		t.Fatalf("combined matches = %+v, want questionnaire line in acme.md", res2.GetMatches())
	}

	// 3. Array/tag predicate match.
	res3, err := h.Repository.SearchCode(alice, &corev1.SearchCodeRequest{
		Slice: sliceRef,
		Query: "fm:tags=billing",
	})
	if err != nil {
		t.Fatalf("SearchCode(tags): %v", err)
	}
	if len(res3.GetMatches()) != 1 || res3.GetMatches()[0].GetPath() != "/bizorg/crm/acme.md" {
		t.Fatalf("tags matches = %+v, want only /bizorg/crm/acme.md", res3.GetMatches())
	}
}

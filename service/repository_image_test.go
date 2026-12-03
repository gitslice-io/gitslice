package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/internal/authctx"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func putRepoTestFile(mem interface {
	PutObject(string, []byte)
}, filePath string, data []byte) storage.FileEntry {
	hash := objectid.RawContentHash(data)
	mem.PutObject(objectstore.BlobKey(hash), data)
	return storage.FileEntry{
		Path:        filePath,
		BlobID:      objectid.BlobID(data),
		ContentHash: hash,
		Mode:        0o100644,
		Size:        int64(len(data)),
	}
}

func TestRenderFileUsesDirectRepoImageURLsForPublicSlicesOnly(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	mem.AddAccount("user_alice", "acme")
	alice := authctx.WithSubjectID(context.Background(), "user_alice")

	readme := strings.Join([]string{
		`![logo](img/logo.png)`,
		`![hero](</img/hero, dark.svg>)`,
		`<picture><source media="(prefers-color-scheme: dark)" srcset="img/dark.webp"><img src="img/light.webp" alt="Banner"></picture>`,
		`![doc](notes.txt)`,
		`![outside](../other/leak.png)`,
	}, "\n\n")
	commitID := "sha256:0123456789abcdef"

	entries := []storage.FileEntry{
		putRepoTestFile(mem, "/acme/pub/README.md", []byte(readme)),
		putRepoTestFile(mem, "/acme/pub/img/logo.png", []byte("png")),
		putRepoTestFile(mem, "/acme/pub/img/hero, dark.svg", []byte("<svg/>")),
		putRepoTestFile(mem, "/acme/priv/README.md", []byte(readme)),
		putRepoTestFile(mem, "/acme/priv/img/logo.png", []byte("secret-png")),
		putRepoTestFile(mem, "/acme/other/leak.png", []byte("outside-png")),
	}
	changed := make([]string, len(entries))
	for i, e := range entries {
		changed[i] = e.Path
	}
	mem.PutCommitWithFiles(commitID, entries, changed)

	pubRef := &corev1.SliceRef{Account: "acme", Slice: "pub"}
	privRef := &corev1.SliceRef{Account: "acme", Slice: "priv"}
	mem.PutSlice(pubRef, []string{"/acme/pub"}, "public")
	mem.PutSlice(privRef, []string{"/acme/priv"}, "private")

	pubRendered, err := handlers.Repository.RenderFile(context.Background(), &corev1.RenderFileRequest{
		CommitId: commitID,
		Path:     "/acme/pub/README.md",
		Slice:    pubRef,
	})
	if err != nil {
		t.Fatalf("RenderFile(public) error = %v", err)
	}
	pubHTML := pubRendered.GetHtml()
	for _, want := range []string{
		`src="/repo-images/acme/pub/sha256:0123456789abcdef/acme/pub/img/logo.png"`,
		`src="/repo-images/acme/pub/sha256:0123456789abcdef/acme/pub/img/hero%2C%20dark.svg"`,
		`srcset="/repo-images/acme/pub/sha256:0123456789abcdef/acme/pub/img/dark.webp"`,
		`src="/repo-images/acme/pub/sha256:0123456789abcdef/acme/pub/img/light.webp"`,
		// Non-image files and files outside the slice fall back to data-repo-image.
		`data-repo-image="/acme/pub/notes.txt"`,
		`data-repo-image="/acme/other/leak.png"`,
	} {
		if !strings.Contains(pubHTML, want) {
			t.Errorf("public RenderFile HTML lacks %q:\n%s", want, pubHTML)
		}
	}
	if strings.Contains(pubHTML, `data-repo-image="/acme/pub/img/logo.png"`) {
		t.Errorf("public image unexpectedly kept data-repo-image:\n%s", pubHTML)
	}

	privRendered, err := handlers.Repository.RenderFile(alice, &corev1.RenderFileRequest{
		CommitId: commitID,
		Path:     "/acme/priv/README.md",
		Slice:    privRef,
	})
	if err != nil {
		t.Fatalf("RenderFile(private) error = %v", err)
	}
	privHTML := privRendered.GetHtml()
	if strings.Contains(privHTML, "/repo-images/") {
		t.Errorf("private RenderFile emitted /repo-images/ URL:\n%s", privHTML)
	}
	for _, want := range []string{
		`data-repo-image="/acme/priv/img/logo.png"`,
		`data-repo-srcset="/acme/priv/img/dark.webp"`,
	} {
		if !strings.Contains(privHTML, want) {
			t.Errorf("private RenderFile HTML lacks %q:\n%s", want, privHTML)
		}
	}
}

func TestServePublicImageHTTP(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	mem.AddAccount("user_alice", "acme")
	commitID := "sha256:abcdef0123456789"

	svgBytes := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><rect width="10" height="10"/></svg>`)
	pngBytes := []byte("fake-png-bytes")
	entries := []storage.FileEntry{
		putRepoTestFile(mem, "/acme/pub/img/hero, dark.svg", svgBytes),
		putRepoTestFile(mem, "/acme/pub/img/logo.png", pngBytes),
		putRepoTestFile(mem, "/acme/pub/README.md", []byte("# hello")),
		putRepoTestFile(mem, "/acme/priv/secret.png", []byte("top-secret")),
		putRepoTestFile(mem, "/acme/other/outside.png", []byte("outside")),
	}
	changed := make([]string, len(entries))
	for i, e := range entries {
		changed[i] = e.Path
	}
	mem.PutCommitWithFiles(commitID, entries, changed)

	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "pub"}, []string{"/acme/pub"}, "public")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "priv"}, []string{"/acme/priv"}, "private")

	// 1. Serves an SVG with URL-encoded space/comma, immutable cache, and sandbox CSP.
	svgURL := buildPublicRepoImageURL("acme", "pub", commitID, "/acme/pub/img/hero, dark.svg")
	rec := httptest.NewRecorder()
	handlers.Repository.ServePublicImageHTTP(rec, httptest.NewRequest(http.MethodGet, svgURL, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200 (body=%q)", svgURL, rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "image/svg+xml" {
		t.Errorf("Content-Type = %q, want image/svg+xml", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != repoImageCacheControl {
		t.Errorf("Cache-Control = %q, want %q", got, repoImageCacheControl)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Header().Get("Content-Security-Policy"); got != "default-src 'none'; sandbox" {
		t.Errorf("Content-Security-Policy = %q, want sandboxed default-src none", got)
	}
	if rec.Body.String() != string(svgBytes) {
		t.Errorf("body = %q, want %q", rec.Body.String(), string(svgBytes))
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatalf("expected non-empty ETag")
	}

	// 2. Conditional GET with matching ETag returns 304 without body.
	condReq := httptest.NewRequest(http.MethodGet, svgURL, nil)
	condReq.Header.Set("If-None-Match", etag)
	condRec := httptest.NewRecorder()
	handlers.Repository.ServePublicImageHTTP(condRec, condReq)
	if condRec.Code != http.StatusNotModified || condRec.Body.Len() != 0 {
		t.Fatalf("conditional GET = (%d, %d bytes), want (304, 0)", condRec.Code, condRec.Body.Len())
	}

	// 3. HEAD returns headers and empty body.
	pngURL := buildPublicRepoImageURL("acme", "pub", commitID, "/acme/pub/img/logo.png")
	headRec := httptest.NewRecorder()
	handlers.Repository.ServePublicImageHTTP(headRec, httptest.NewRequest(http.MethodHead, pngURL, nil))
	if headRec.Code != http.StatusOK || headRec.Header().Get("Content-Type") != "image/png" || headRec.Body.Len() != 0 {
		t.Fatalf("HEAD %s = (%d, %q, %d bytes)", pngURL, headRec.Code, headRec.Header().Get("Content-Type"), headRec.Body.Len())
	}

	// 4. Denies private slice, path outside slice, non-images, traversal, and missing files.
	denied := []string{
		buildPublicRepoImageURL("acme", "priv", commitID, "/acme/priv/secret.png"),
		buildPublicRepoImageURL("acme", "pub", commitID, "/acme/other/outside.png"),
		buildPublicRepoImageURL("acme", "pub", commitID, "/acme/pub/README.md"),
		buildPublicRepoImageURL("acme", "pub", commitID, "/acme/pub/img/missing.png"),
		"/repo-images/acme/pub/" + commitID + "/acme/pub/../other/outside.png",
		"/repo-images/acme/pub/" + commitID + "/acme/pub/%2e%2e/other/outside.png",
		"/repo-images/acme/pub",
	}
	for _, u := range denied {
		r := httptest.NewRequest(http.MethodGet, u, nil)
		r = r.WithContext(authctx.WithSubjectID(r.Context(), "user_alice"))
		w := httptest.NewRecorder()
		handlers.Repository.ServePublicImageHTTP(w, r)
		if w.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", u, w.Code)
		}
	}

	// 5. Rejects non-GET/HEAD methods.
	postRec := httptest.NewRecorder()
	handlers.Repository.ServePublicImageHTTP(postRec, httptest.NewRequest(http.MethodPost, pngURL, nil))
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST %s = %d, want 405", pngURL, postRec.Code)
	}
}

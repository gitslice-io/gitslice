package markdown

import (
	"strings"
	"testing"
)

func render(t *testing.T, source string, opts Options) string {
	t.Helper()
	out, err := Render([]byte(source), opts)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Nothing that runs script, loads a frame or posts a form survives, in raw
// HTML or in Markdown.
func TestRenderRemovesWhatCouldRunScript(t *testing.T) {
	attacks := []string{
		`<script>alert(1)</script>`,
		`<img src=x onerror="alert(2)">`,
		`[x](javascript:alert(3))`,
		`<a href="javascript:alert(4)">a</a>`,
		`<a href="https://e.com" onclick="evil()">ok</a>`,
		`<iframe src="https://evil"></iframe>`,
		`<svg><script>alert(5)</script></svg>`,
		`<svg onload="alert(6)"></svg>`,
		`<math><mi xlink:href="javascript:alert(7)">m</mi></math>`,
		`<form action="https://evil"><input name="a" type="text"></form>`,
		`<object data="x.swf"></object><embed src="x.swf">`,
		`<style>body{display:none}</style>`,
		`<p style="background:url(javascript:alert(8))">styled</p>`,
		`<base href="https://evil/">`,
		`<meta http-equiv="refresh" content="0;url=https://evil">`,
		`<img src="data:text/html;base64,PHNjcmlwdD5hbGVydCg5KTwvc2NyaXB0Pg==">`,
		`<img src="data:image/svg+xml;base64,PHN2ZyBvbmxvYWQ9YWxlcnQoMSk+PC9zdmc+">`,
		`<img src="data:image/svg+xml,<svg onload=alert(1)>">`,
		`<a href="data:text/html,<script>alert(10)</script>">d</a>`,
		`<noscript><p title="</noscript><img src=x onerror=alert(11)>"></noscript>`,
		"<details open ontoggle=\"alert(12)\"><summary>s</summary>b</details>",
		`<img src="logo.png" data-repo-image="javascript:alert(13)">`,
		`<a href="https://e.com" target="_top" rel="opener">t</a>`,
		`<source srcset="x.png" onerror="alert(14)">`,
		`<source srcset="https://e.com/ok.png 1x, javascript:alert(18) 2x">`,
		`<img src="https://e.com/ok.png" srcset="https://e.com/ok.png 1x, javascript:alert(19) 2x">`,
		`<img srcset="data:image/svg+xml;base64,PHN2Zy8+ 1x">`,
		`<input type="text" autofocus onfocus="alert(15)">`,
		`[link](  JaVaScRiPt:alert(16))`,
		`<a href="vbscript:msgbox(17)">v</a>`,
	}
	for _, attack := range attacks {
		out := strings.ToLower(render(t, attack, Options{Directory: "/acme/app", Root: "/acme/app"}))
		for _, bad := range []string{"<script", "onerror", "onclick", "onload", "onfocus", "ontoggle", "javascript:", "vbscript:", "<iframe", "<form", "<object", "<embed", "<style", "style=", "<base", "<meta", "data:text/html", "image/svg+xml", "target=\"_top\"", "opener\""} {
			if strings.Contains(out, bad) {
				t.Errorf("%q rendered as %q, which contains %q", attack, out, bad)
			}
		}
		if strings.Contains(out, `<input`) && !strings.Contains(out, `type="checkbox"`) {
			t.Errorf("%q kept an input that is not a task-list checkbox: %q", attack, out)
		}
	}
}

func TestRenderSanitizesSrcsetAndRasterDataURIs(t *testing.T) {
	opts := Options{Directory: "/acme/app", Root: "/acme/app"}
	tinyPNG := "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="

	// Valid raster data URI in img[src] and multi-candidate srcset survives.
	out := render(t, `<img src="`+tinyPNG+`" srcset="`+tinyPNG+` 1x, https://cdn.example.com/2x.webp 2x">`, opts)
	if !strings.Contains(out, `src="`+tinyPNG+`"`) {
		t.Fatalf("expected raster data URI in src, got: %s", out)
	}
	wantSrcset := `srcset="` + tinyPNG + ` 1x, https://cdn.example.com/2x.webp 2x"`
	if !strings.Contains(out, wantSrcset) {
		t.Fatalf("expected sanitized srcset %q, got: %s", wantSrcset, out)
	}

	// Malicious second candidate and bogus descriptors are stripped from srcset.
	mixed := render(t, `<picture><source srcset="https://cdn.example.com/a.png 800w, javascript:alert(1) 1600w, https://cdn.example.com/bad.png bogus"><img src="https://cdn.example.com/a.png"></picture>`, opts)
	if !strings.Contains(mixed, `srcset="https://cdn.example.com/a.png 800w"`) {
		t.Fatalf("expected only valid candidate in srcset, got: %s", mixed)
	}
	if strings.Contains(mixed, "javascript:") || strings.Contains(mixed, "bad.png") {
		t.Fatalf("unexpected unsafe candidate survived: %s", mixed)
	}

	// Img without src whose srcset points into the repo gets data-repo-image.
	repoImg := render(t, `<img srcset="hero.png 1x, hero@2x.png 2x" alt="Hero">`, opts)
	if !strings.Contains(repoImg, `data-repo-image="/acme/app/hero.png"`) || strings.Contains(repoImg, "srcset=") {
		t.Fatalf("expected repo srcset rewritten to data-repo-image, got: %s", repoImg)
	}
}

// What READMEs use survives: GitHub-flavored Markdown and the raw HTML they
// put at the top.
func TestRenderKeepsWhatReadmesUse(t *testing.T) {
	source := strings.Join([]string{
		`<h1 align="center">Gitslice</h1>`,
		``,
		`<p align="center"><strong>Many agents.</strong></p>`,
		``,
		`| a | b |`,
		`|---|---|`,
		`| 1 | 2 |`,
		``,
		`- [x] done`,
		`- [ ] todo`,
		``,
		"```go",
		`func main() {}`,
		"```",
		``,
		`~~gone~~ and https://example.com/auto`,
		``,
		`<details><summary>More</summary>Hidden</details>`,
		``,
		`[site](https://gitslice.io) and [guide](docs/guide.md)`,
	}, "\n")
	out := render(t, source, Options{Directory: "/acme/app"})
	for _, want := range []string{
		`<h1 align="center">Gitslice</h1>`,
		`<p align="center"><strong>Many agents.</strong></p>`,
		`<table>`, `<td>1</td>`,
		`type="checkbox"`, `checked=""`,
		`<code class="language-go">`,
		`<del>gone</del>`,
		`<a href="https://example.com/auto"`,
		`<details><summary>More</summary>Hidden</details>`,
		`<a href="https://gitslice.io" target="_blank" rel="noopener noreferrer">site</a>`,
		// A relative link stays relative: the viewer opens it in the slice.
		`<a href="docs/guide.md" target="_blank" rel="noopener noreferrer">guide</a>`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered README lacks %q:\n%s", want, out)
		}
	}
}

// An image in the repository is not requested from the page's address: its
// path goes to data-repo-image for the viewer to load. Other images keep
// their src.
func TestRenderMarksRepositoryImages(t *testing.T) {
	opts := Options{Directory: "/acme/app/docs", Root: "/acme/app"}
	cases := map[string]string{
		`![logo](logo.png)`:           `data-repo-image="/acme/app/docs/logo.png"`,
		`![up](../img/up.png)`:        `data-repo-image="/acme/app/img/up.png"`,
		`![root](/img/root.png)`:      `data-repo-image="/acme/app/img/root.png"`,
		`<img src="./shot.webp">`:     `data-repo-image="/acme/app/docs/shot.webp"`,
		`![web](https://e.com/x.png)`: `src="https://e.com/x.png"`,
	}
	for source, want := range cases {
		out := render(t, source, opts)
		if !strings.Contains(out, want) {
			t.Errorf("%q rendered as %q, want %q", source, out, want)
		}
		if strings.Contains(want, "data-repo-image") && strings.Contains(out, " src=") {
			t.Errorf("%q kept a src the page would request: %q", source, out)
		}
	}
	// Climbing out of the repository, or a root-absolute path with no
	// project root, is left as written (and so not loaded from the API).
	if out := render(t, `![x](../../../../../x.png)`, opts); strings.Contains(out, "data-repo-image") {
		t.Errorf("an image above the repository root was marked: %q", out)
	}
	if out := render(t, `![x](/img/x.png)`, Options{Directory: "/acme/app"}); strings.Contains(out, "data-repo-image") {
		t.Errorf("a root-absolute image with no project root was marked: %q", out)
	}
}

// A <picture> keeps its sources for the viewer to pick by the site's theme;
// a source in the repository carries its path in data-repo-srcset.
func TestRenderKeepsPictureSourcesForTheTheme(t *testing.T) {
	source := `<picture><source media="(prefers-color-scheme: dark)" srcset="logo-dark.png"><img src="logo.png" alt="Logo"></picture>`
	out := render(t, source, Options{Directory: "/acme/app"})
	for _, want := range []string{`<picture>`, `media="(prefers-color-scheme: dark)"`, `data-repo-srcset="/acme/app/logo-dark.png"`, `data-repo-image="/acme/app/logo.png"`, `alt="Logo"`} {
		if !strings.Contains(out, want) {
			t.Errorf("picture rendered as %q, want %q", out, want)
		}
	}
	if strings.Contains(out, `srcset="logo-dark.png"`) {
		t.Errorf("a repository srcset was left for the page to request: %q", out)
	}
}

func TestRenderEmitsDirectRepoImageURLsWhenProvided(t *testing.T) {
	opts := Options{
		Directory: "/acme/app/docs",
		Root:      "/acme/app",
		ImageURL: func(repoPath string) string {
			if strings.HasSuffix(repoPath, ".txt") {
				return ""
			}
			return "/repo-images/acme/app/sha256:abc" + repoPath
		},
	}

	out := render(t, `![logo](logo.png) ![up](../img/up.svg) ![root](/img/root.png) ![doc](notes.txt)`, opts)
	for _, want := range []string{
		`src="/repo-images/acme/app/sha256:abc/acme/app/docs/logo.png"`,
		`src="/repo-images/acme/app/sha256:abc/acme/app/img/up.svg"`,
		`src="/repo-images/acme/app/sha256:abc/acme/app/img/root.png"`,
		`data-repo-image="/acme/app/docs/notes.txt"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, `data-repo-image="/acme/app/docs/logo.png"`) {
		t.Errorf("direct image unexpectedly kept data-repo-image: %s", out)
	}

	// <picture> sources also receive direct URLs so the browser can preload them
	// and the client theme resolver still switches between them without API calls.
	picture := `<picture><source media="(prefers-color-scheme: dark)" srcset="logo-dark.png"><img src="logo.png" alt="Logo"></picture>`
	picOut := render(t, picture, opts)
	for _, want := range []string{
		`<picture>`,
		`srcset="/repo-images/acme/app/sha256:abc/acme/app/docs/logo-dark.png"`,
		`src="/repo-images/acme/app/sha256:abc/acme/app/docs/logo.png"`,
	} {
		if !strings.Contains(picOut, want) {
			t.Errorf("picture output lacks %q:\n%s", want, picOut)
		}
	}
	if strings.Contains(picOut, "data-repo-srcset") || strings.Contains(picOut, "data-repo-image") {
		t.Errorf("direct picture unexpectedly kept data-repo-* attributes: %s", picOut)
	}

	// Img without src whose srcset points into the repo gets direct src.
	srcsetOnly := render(t, `<img srcset="hero.png 1x, hero@2x.png 2x" alt="Hero">`, opts)
	if !strings.Contains(srcsetOnly, `src="/repo-images/acme/app/sha256:abc/acme/app/docs/hero.png"`) || strings.Contains(srcsetOnly, "srcset=") {
		t.Errorf("expected repo srcset rewritten to direct src, got: %s", srcsetOnly)
	}

	// Unsafe URLs from a misbehaving callback fall back to data-repo-image.
	unsafeOpts := Options{
		Directory: "/acme/app",
		ImageURL:  func(string) string { return "javascript:alert(1)" },
	}
	unsafeOut := render(t, `![logo](logo.png)`, unsafeOpts)
	if strings.Contains(unsafeOut, "javascript:") || !strings.Contains(unsafeOut, `data-repo-image="/acme/app/logo.png"`) {
		t.Errorf("unsafe ImageURL callback did not fall back safely: %s", unsafeOut)
	}

	// Author-supplied /repo-images/... in srcset without ImageURL is not treated
	// as an external URL.
	forged := render(t, `<picture><source srcset="/repo-images/victim/slice/c1/secret.png"><img src="logo.png"></picture>`, Options{Directory: "/acme/app"})
	if strings.Contains(forged, "/repo-images/victim/") {
		t.Errorf("forged /repo-images/ srcset survived: %s", forged)
	}
}

func TestRenderStripsForgedDataRepoImageAttributes(t *testing.T) {
	opts := Options{Directory: "/acme/app/docs", Root: "/acme/app"}
	cases := []struct {
		name   string
		source string
		forbid string
	}{
		{
			name:   "bare img with forged data-repo-image",
			source: `<img data-repo-image="/victim/private/secret.png" alt="x">`,
			forbid: "data-repo-image",
		},
		{
			name:   "external img with forged data-repo-image",
			source: `<img src="https://cdn.example.com/a.png" data-repo-image="/victim/private/secret.png">`,
			forbid: "data-repo-image",
		},
		{
			name:   "escaped relative img with forged data-repo-image",
			source: `<img src="../../../../../etc/passwd" data-repo-image="/victim/private/secret.png">`,
			forbid: "data-repo-image",
		},
		{
			name:   "source without srcset carrying forged data-repo-srcset",
			source: `<picture><source media="(prefers-color-scheme: dark)" data-repo-srcset="/victim/private/dark.png"><img src="https://cdn.example.com/a.png"></picture>`,
			forbid: "data-repo-srcset",
		},
		{
			name:   "source with external srcset carrying forged data-repo-srcset",
			source: `<picture><source media="(prefers-color-scheme: dark)" srcset="https://cdn.example.com/dark.png" data-repo-srcset="/victim/private/dark.png"><img src="https://cdn.example.com/a.png"></picture>`,
			forbid: "data-repo-srcset",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := render(t, tc.source, opts)
			if strings.Contains(out, tc.forbid) || strings.Contains(out, "/victim/") {
				t.Fatalf("%q survived sanitization as %q", tc.source, out)
			}
		})
	}
}

func TestRenderAutoHeadingIDsAndFragmentLinks(t *testing.T) {
	source := strings.Join([]string{
		`<a href="#self-hosting">Self-Hosting</a> · <a href="#benchmarks">Benchmarks</a> · <a href="https://gitslice.io">Site</a>`,
		``,
		`## Self-Hosting`,
		``,
		`## Benchmarks`,
		``,
		`## Install`,
	}, "\n")
	out := render(t, source, Options{Directory: "/gitslice/src"})
	for _, want := range []string{
		`<h2 id="self-hosting">Self-Hosting</h2>`,
		`<h2 id="benchmarks">Benchmarks</h2>`,
		`<h2 id="install">Install</h2>`,
		`<a href="#self-hosting">Self-Hosting</a>`,
		`<a href="#benchmarks">Benchmarks</a>`,
		`href="https://gitslice.io"`,
		`target="_blank"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, `href="#self-hosting" target="_blank"`) || strings.Contains(out, `target="_blank" href="#self-hosting"`) {
		t.Errorf("fragment link unexpectedly opened in new tab:\n%s", out)
	}
}

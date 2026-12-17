// Package markdown renders a repository's Markdown (a folder's README) to HTML
// that is safe to put in a page as it is, on the server, so a slice's page can
// be served with its README already in it.
//
// The pipeline mirrors what the web viewer does in the browser (marked, then
// DOMPurify, then marking repository images): GitHub-flavored Markdown with
// raw HTML allowed, two rewrites on the parsed tree, then a sanitizer that
// keeps only an allowlist of elements, attributes and URL schemes. The
// sanitizer runs last, so nothing after it can reintroduce markup. An
// image whose src is a path in the repository loses its src and gets the path
// in data-repo-image, for the viewer to load through the API (the page's own
// address does not serve it); a <picture> source with such a srcset gets it in
// data-repo-srcset, for the viewer to resolve with the site's theme. Every link
// opens in a new tab with no referrer, as the viewer's sanitizer hook does.
package markdown

import (
	"bytes"
	"net/url"
	"regexp"
	"strings"

	"github.com/microcosm-cc/bluemonday"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer/html"
	xhtml "golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// Options says where the document is, to resolve the images it refers to.
type Options struct {
	// Directory is the repository directory holding the document.
	Directory string
	// Root is the project root that root-absolute image paths ("/docs/x.png")
	// are relative to (the slice's included path holding the document); empty
	// leaves such paths alone.
	Root string
	// ImageURL, when set, turns a resolved repository image path
	// ("/acme/app/logo.png") into a direct same-origin URL under
	// "/repo-images/..." so the browser can start fetching it immediately
	// during HTML parsing without waiting for client JS. Returning "" falls
	// back to data-repo-image / data-repo-srcset (used for private slices and
	// non-image files).
	ImageURL func(repoPath string) string
}

var converter = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
	goldmark.WithParserOptions(parser.WithAutoHeadingID()),
	// READMEs use raw HTML (a centered title, a <picture> logo, <details>);
	// it is allowed here and made safe by the sanitizer.
	goldmark.WithRendererOptions(html.WithUnsafe()),
)

const (
	safeRasterDataExpr   = `data:image/(?:png|jpeg|gif|webp);base64,[A-Za-z0-9+/]+={0,2}`
	safeRepoImageURLExpr = `/repo-images/[^\s,"'<>]+`
	safeSrcsetItemExpr   = `(?:https?://[^\s,"'<>]+|` + safeRasterDataExpr + `|` + safeRepoImageURLExpr + `)(?: \d+(?:\.\d+)?[wx])?`
)

var (
	safeRasterDataURI       = regexp.MustCompile(`^` + safeRasterDataExpr + `$`)
	safeRepoImageURLPattern = regexp.MustCompile(`^` + safeRepoImageURLExpr + `$`)
	safeSrcsetPattern       = regexp.MustCompile(`^` + safeSrcsetItemExpr + `(?:, ` + safeSrcsetItemExpr + `)*$`)
	srcsetDescriptorPattern = regexp.MustCompile(`^\d+(?:\.\d+)?[wx]$`)
	schemePattern           = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*:`)
)

var policy = newPolicy()

func newPolicy() *bluemonday.Policy {
	p := bluemonday.UGCPolicy()
	p.RequireNoFollowOnLinks(false)
	p.AllowDataURIImages()
	p.AllowElements("picture", "details", "summary", "source")
	p.AllowAttrs("media", "type").OnElements("source")
	p.AllowAttrs("srcset").Matching(safeSrcsetPattern).OnElements("source", "img")
	p.AllowAttrs("align").OnElements("p", "div", "h1", "h2", "h3", "h4", "h5", "h6", "img", "table", "td", "th", "tr")
	// Auto-generated heading IDs so in-page #anchor links work in rendered READMEs.
	p.AllowAttrs("id").Matching(regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)).OnElements("h1", "h2", "h3", "h4", "h5", "h6")
	p.AllowAttrs("open").OnElements("details")
	// Task lists.
	p.AllowAttrs("type").Matching(regexp.MustCompile(`^checkbox$`)).OnElements("input")
	p.AllowAttrs("checked", "disabled").OnElements("input")
	p.AllowElements("input")
	// Code blocks keep their language, for highlighting and diagrams.
	p.AllowAttrs("class").Matching(regexp.MustCompile(`^language-[\w+#.-]+$`)).OnElements("code")
	// What the rewrites add, and only in the form they add it.
	repoPath := regexp.MustCompile(`^/[^"'<>\s]*$`)
	p.AllowAttrs("data-repo-image").Matching(repoPath).OnElements("img")
	p.AllowAttrs("data-repo-srcset").Matching(repoPath).OnElements("source")
	p.AllowAttrs("target").Matching(regexp.MustCompile(`^_blank$`)).OnElements("a")
	p.AllowAttrs("rel").Matching(regexp.MustCompile(`^noopener noreferrer$`)).OnElements("a")
	return p
}

// Render turns Markdown into safe HTML.
func Render(source []byte, opts Options) (string, error) {
	var out bytes.Buffer
	if err := converter.Convert(source, &out); err != nil {
		return "", err
	}
	rewritten, err := rewrite(out.Bytes(), opts)
	if err != nil {
		return "", err
	}
	return policy.Sanitize(rewritten), nil
}

// rewrite applies the image and link rewrites to rendered HTML, before it is
// sanitized.
func rewrite(rendered []byte, opts Options) (string, error) {
	body := &xhtml.Node{Type: xhtml.ElementNode, Data: "body", DataAtom: atom.Body}
	nodes, err := xhtml.ParseFragment(bytes.NewReader(rendered), body)
	if err != nil {
		return "", err
	}
	var walk func(n *xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n.Type == xhtml.ElementNode {
			switch n.DataAtom {
			case atom.A:
				if hasAttr(n, "href") {
					if strings.HasPrefix(strings.TrimSpace(attr(n, "href")), "#") {
						removeAttr(n, "target")
						removeAttr(n, "rel")
					} else {
						setAttr(n, "target", "_blank")
						setAttr(n, "rel", "noopener noreferrer")
					}
				}
			case atom.Img:
				rewriteImg(n, opts)
			case atom.Source:
				rewriteSource(n, opts)
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	var out strings.Builder
	for _, n := range nodes {
		walk(n)
		if err := xhtml.Render(&out, n); err != nil {
			return "", err
		}
	}
	return out.String(), nil
}

func rewriteImg(n *xhtml.Node, opts Options) {
	// Always clear attacker-supplied marker attributes from raw HTML; only this
	// rewriter may emit data-repo-image for validated repository image paths.
	removeAttr(n, "data-repo-image")
	if hasAttr(n, "src") {
		src := strings.TrimSpace(attr(n, "src"))
		if hasExplicitScheme(src) {
			if isSafeExternalImageURL(src) {
				setAttr(n, "src", src)
			} else {
				removeAttr(n, "src")
			}
		} else if path, ok := RepoImage(opts.Directory, opts.Root, src); ok {
			removeAttr(n, "srcset")
			if direct := directRepoImageURL(opts, path); direct != "" {
				removeAttr(n, "data-repo-image")
				setAttr(n, "src", direct)
			} else {
				removeAttr(n, "src")
				setAttr(n, "data-repo-image", path)
			}
			return
		}
	}

	if !hasAttr(n, "srcset") {
		return
	}
	repoPath, external := sanitizeSrcset(attr(n, "srcset"), opts)
	if !hasAttr(n, "src") && repoPath != "" {
		removeAttr(n, "srcset")
		if direct := directRepoImageURL(opts, repoPath); direct != "" {
			removeAttr(n, "data-repo-image")
			setAttr(n, "src", direct)
		} else {
			setAttr(n, "data-repo-image", repoPath)
		}
		return
	}
	if len(external) == 0 {
		removeAttr(n, "srcset")
		return
	}
	setAttr(n, "srcset", strings.Join(external, ", "))
}

func rewriteSource(n *xhtml.Node, opts Options) {
	// Always clear attacker-supplied marker attributes from raw HTML; only this
	// rewriter may emit data-repo-srcset for validated repository image paths.
	removeAttr(n, "data-repo-srcset")
	if !hasAttr(n, "srcset") {
		return
	}
	repoPath, external := sanitizeSrcset(attr(n, "srcset"), opts)
	if repoPath != "" {
		if direct := directRepoImageURL(opts, repoPath); direct != "" {
			removeAttr(n, "data-repo-srcset")
			setAttr(n, "srcset", direct)
		} else {
			removeAttr(n, "srcset")
			setAttr(n, "data-repo-srcset", repoPath)
		}
		return
	}
	if len(external) == 0 {
		removeAttr(n, "srcset")
		return
	}
	setAttr(n, "srcset", strings.Join(external, ", "))
}

func directRepoImageURL(opts Options, repoPath string) string {
	if opts.ImageURL == nil {
		return ""
	}
	u := strings.TrimSpace(opts.ImageURL(repoPath))
	if !safeRepoImageURLPattern.MatchString(u) {
		return ""
	}
	for i := 0; i < len(u); i++ {
		if u[i] < 0x20 || u[i] == 0x7f {
			return ""
		}
	}
	return u
}

type srcsetCandidate struct {
	url  string
	desc string
}

// parseSrcset parses an HTML srcset attribute into URL + width/density
// descriptor pairs, preserving commas inside base64 data: URIs.
func parseSrcset(raw string) []srcsetCandidate {
	var out []srcsetCandidate
	i := 0
	n := len(raw)
	for i < n {
		for i < n && isASCIIWhitespace(raw[i]) {
			i++
		}
		if i >= n {
			break
		}
		if raw[i] == ',' {
			// Empty candidate slot; skip comma and continue.
			i++
			continue
		}
		start := i
		for i < n && !isASCIIWhitespace(raw[i]) {
			i++
		}
		token := raw[start:i]
		if strings.HasSuffix(token, ",") {
			u := strings.TrimSuffix(token, ",")
			out = append(out, srcsetCandidate{url: u})
			continue
		}
		for i < n && isASCIIWhitespace(raw[i]) {
			i++
		}
		descStart := i
		for i < n && raw[i] != ',' {
			i++
		}
		desc := strings.TrimSpace(raw[descStart:i])
		if i < n && raw[i] == ',' {
			i++
		}
		out = append(out, srcsetCandidate{url: token, desc: desc})
	}
	return out
}

func sanitizeSrcset(raw string, opts Options) (firstRepoPath string, safeExternal []string) {
	candidates := parseSrcset(raw)
	for _, c := range candidates {
		if c.desc != "" && !srcsetDescriptorPattern.MatchString(c.desc) {
			continue
		}
		if isSafeExternalImageURL(c.url) {
			if c.desc != "" {
				safeExternal = append(safeExternal, c.url+" "+c.desc)
			} else {
				safeExternal = append(safeExternal, c.url)
			}
			continue
		}
		if !hasExplicitScheme(c.url) {
			if path, ok := RepoImage(opts.Directory, opts.Root, c.url); ok && firstRepoPath == "" {
				firstRepoPath = path
			}
		}
	}
	return firstRepoPath, safeExternal
}

func hasExplicitScheme(raw string) bool {
	cleaned := stripControlAndSpace(raw)
	return schemePattern.MatchString(cleaned)
}

func stripControlAndSpace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] == 0x7f {
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isSafeExternalImageURL(raw string) bool {
	u := strings.TrimSpace(raw)
	if u == "" {
		return false
	}
	if safeRasterDataURI.MatchString(u) {
		return true
	}
	if strings.ContainsAny(u, ",\"'<> \t\r\n") {
		return false
	}
	for i := 0; i < len(u); i++ {
		if u[i] < 0x20 || u[i] == 0x7f {
			return false
		}
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return false
	}
	if parsed.Scheme != "https" && parsed.Scheme != "http" {
		return false
	}
	return parsed.Host != "" && parsed.User == nil
}

func isASCIIWhitespace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\f':
		return true
	default:
		return false
	}
}

// RepoLink is the absolute repository path a relative link in a document in
// directory points at (docs/guide.md, ../LICENSE), as the web viewer's
// resolveRepoLink does: not a link with a scheme or host, a page-local
// #anchor, a path starting with "/", or one that climbs out of the root.
func RepoLink(directory, href string) (string, bool) {
	link := strings.TrimSpace(href)
	if link == "" || strings.HasPrefix(link, "#") || strings.HasPrefix(link, "/") || schemePattern.MatchString(link) {
		return "", false
	}
	relative := link
	if i := strings.IndexAny(relative, "?#"); i >= 0 {
		relative = relative[:i]
	}
	if decoded, err := url.PathUnescape(relative); err == nil {
		relative = decoded
	}
	if relative == "" {
		return "", false
	}
	var parts []string
	for _, part := range strings.Split(directory, "/") {
		if part != "" {
			parts = append(parts, part)
		}
	}
	for _, part := range strings.Split(strings.ReplaceAll(relative, `\`, "/"), "/") {
		switch part {
		case "", ".":
			continue
		case "..":
			if len(parts) == 0 {
				return "", false
			}
			parts = append(parts, parts[:0]...)
			parts = parts[:len(parts)-1]
		default:
			parts = append(parts, part)
		}
	}
	return "/" + strings.Join(parts, "/"), true
}

// RepoImage is RepoLink for an image, which also resolves a root-absolute
// path ("/img/logo.png") against the project root when there is one, as the
// web viewer's resolveRepoImage does.
func RepoImage(directory, root, src string) (string, bool) {
	link := strings.TrimSpace(src)
	if strings.HasPrefix(link, "/") && !strings.HasPrefix(link, "//") {
		if root == "" {
			return "", false
		}
		resolved, ok := RepoLink(root, strings.TrimLeft(link, "/"))
		if !ok {
			return "", false
		}
		prefix := root + "/"
		if root == "/" {
			prefix = "/"
		}
		if resolved != root && !strings.HasPrefix(resolved, prefix) {
			return "", false
		}
		return resolved, true
	}
	return RepoLink(directory, link)
}

func attr(n *xhtml.Node, key string) string {
	for _, a := range n.Attr {
		if a.Namespace == "" && a.Key == key {
			return a.Val
		}
	}
	return ""
}

func hasAttr(n *xhtml.Node, key string) bool {
	for _, a := range n.Attr {
		if a.Namespace == "" && a.Key == key {
			return true
		}
	}
	return false
}

func setAttr(n *xhtml.Node, key, value string) {
	for i, a := range n.Attr {
		if a.Namespace == "" && a.Key == key {
			n.Attr[i].Val = value
			return
		}
	}
	n.Attr = append(n.Attr, xhtml.Attribute{Key: key, Val: value})
}

func removeAttr(n *xhtml.Node, key string) {
	kept := n.Attr[:0]
	for _, a := range n.Attr {
		if a.Namespace != "" || a.Key != key {
			kept = append(kept, a)
		}
	}
	n.Attr = kept
}

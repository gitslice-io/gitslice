package service

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
)

const (
	publicRepoImagePrefix = "/repo-images/"
	maxRepoImageBytes     = 16 << 20
	// Commit-addressed files never change, so browsers do not need to revalidate.
	// Capping TTL at 24h (matching /og/) limits exposure if a public slice is
	// later made private or archived.
	repoImageCacheControl = "public, max-age=86400, immutable"
)

var repoImageMIMETypes = map[string]string{
	".avif": "image/avif",
	".bmp":  "image/bmp",
	".gif":  "image/gif",
	".ico":  "image/x-icon",
	".jpeg": "image/jpeg",
	".jpg":  "image/jpeg",
	".png":  "image/png",
	".svg":  "image/svg+xml",
	".webp": "image/webp",
}

func repoImageMIMEType(p string) string {
	ext := strings.ToLower(path.Ext(p))
	return repoImageMIMETypes[ext]
}

func isPublicActiveSlice(slice *corev1.Slice) bool {
	return slice != nil &&
		!slice.GetArchived() &&
		strings.EqualFold(strings.TrimSpace(slice.GetDefinition().GetVisibility()), "public")
}

// buildPublicRepoImageURL returns the same-origin path served by
// ServePublicImageHTTP and cached at the edge by the web Worker:
//
//	/repo-images/{account}/{slice}/{commitId}/{repoPath...}
//
// Commas are percent-encoded so the URL is safe inside HTML srcset attributes
// without conflicting with the srcset candidate delimiter.
func buildPublicRepoImageURL(account, slice, commitID, repoPath string) string {
	trimmed := strings.TrimPrefix(repoPath, "/")
	if account == "" || slice == "" || commitID == "" || trimmed == "" {
		return ""
	}
	parts := strings.Split(trimmed, "/")
	escaped := make([]string, 0, 3+len(parts))
	escaped = append(escaped,
		escapeRepoImageSegment(account),
		escapeRepoImageSegment(slice),
		escapeRepoImageSegment(commitID),
	)
	for _, seg := range parts {
		if seg == "" {
			return ""
		}
		escaped = append(escaped, escapeRepoImageSegment(seg))
	}
	return publicRepoImagePrefix + strings.Join(escaped, "/")
}

func escapeRepoImageSegment(seg string) string {
	return strings.ReplaceAll(url.PathEscape(seg), ",", "%2C")
}

func parsePublicRepoImagePath(escapedPath string) (account, slice, commitID, repoPath string, ok bool) {
	rest, found := strings.CutPrefix(escapedPath, publicRepoImagePrefix)
	if !found || rest == "" {
		return "", "", "", "", false
	}
	rawParts := strings.Split(rest, "/")
	if len(rawParts) < 4 {
		return "", "", "", "", false
	}
	idParts := make([]string, 3)
	for i := 0; i < 3; i++ {
		if rawParts[i] == "" || hasEncodedSlash(rawParts[i]) {
			return "", "", "", "", false
		}
		unescaped, err := url.PathUnescape(rawParts[i])
		if err != nil || unescaped == "" || strings.ContainsAny(unescaped, "/\\") {
			return "", "", "", "", false
		}
		idParts[i] = unescaped
	}
	pathParts := make([]string, 0, len(rawParts)-3)
	for _, rawSeg := range rawParts[3:] {
		if rawSeg == "" || hasEncodedSlash(rawSeg) {
			return "", "", "", "", false
		}
		unescaped, err := url.PathUnescape(rawSeg)
		if err != nil || unescaped == "" || strings.ContainsAny(unescaped, "/\\") {
			return "", "", "", "", false
		}
		pathParts = append(pathParts, unescaped)
	}
	canonical, err := paths.Canonical("/" + strings.Join(pathParts, "/"))
	if err != nil {
		return "", "", "", "", false
	}
	return idParts[0], idParts[1], idParts[2], canonical, true
}

func hasEncodedSlash(s string) bool {
	lower := strings.ToLower(s)
	return strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c")
}

// ServePublicImageHTTP serves an image file from an active public slice at an
// immutable commit:
//
//	GET /repo-images/{account}/{slice}/{commitId}/{repoPath...}
//
// Mounted without auth middleware so it always authorizes as an anonymous
// reader and can never leak a private slice into a shared edge cache.
func (s *RepositoryService) ServePublicImageHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rawPath := r.URL.EscapedPath()
	if rawPath == "" {
		rawPath = r.URL.Path
	}
	account, sliceName, commitID, repoPath, ok := parsePublicRepoImagePath(rawPath)
	if !ok {
		http.NotFound(w, r)
		return
	}
	mimeType := repoImageMIMEType(repoPath)
	if mimeType == "" {
		http.NotFound(w, r)
		return
	}
	sliceObj, err := resolveAuthorizedSlice(
		r.Context(),
		s.Auth,
		s.Slices,
		"",
		&corev1.SliceRef{Account: account, Slice: sliceName},
		authz.ActionRead,
	)
	if err != nil || !isPublicActiveSlice(sliceObj) {
		http.NotFound(w, r)
		return
	}
	if err := ensureRepositoryPathInSlice(sliceObj, repoPath); err != nil {
		http.NotFound(w, r)
		return
	}
	entry, err := s.Repository.GetFile(r.Context(), commitID, repoPath)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) || errors.Is(err, storage.ErrInvalid) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "could not read image", http.StatusInternalServerError)
		return
	}
	if entry.Size < 0 || entry.Size > maxRepoImageBytes {
		http.Error(w, "image too large", http.StatusRequestEntityTooLarge)
		return
	}

	etag := ""
	if entry.ContentHash != "" {
		etag = `"` + entry.ContentHash + `"`
	}
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("Cache-Control", repoImageCacheControl)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Sandbox prevents scripts in SVG files from running if opened directly.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	if etag != "" {
		w.Header().Set("ETag", etag)
		if etagMatches(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.FormatInt(entry.Size, 10))
		w.WriteHeader(http.StatusOK)
		return
	}

	rc, err := s.ObjectStore.Get(r.Context(), objectstore.BlobKey(entry.ContentHash), 0, 0)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "could not load image", http.StatusInternalServerError)
		return
	}
	defer rc.Close()

	data, err := io.ReadAll(io.LimitReader(rc, maxRepoImageBytes+1))
	if err != nil {
		http.Error(w, "could not read image", http.StatusInternalServerError)
		return
	}
	if int64(len(data)) > maxRepoImageBytes {
		http.Error(w, "image too large", http.StatusRequestEntityTooLarge)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func etagMatches(header, etag string) bool {
	if header == "" || etag == "" {
		return false
	}
	for _, candidate := range strings.Split(header, ",") {
		c := strings.TrimSpace(candidate)
		if c == "*" || c == etag || c == "W/"+etag {
			return true
		}
	}
	return false
}

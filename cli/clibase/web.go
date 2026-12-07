package clibase

import (
	"net/url"
	"os"
	"path"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// DefaultWebURL returns the configured Gitslice web base URL.
func DefaultWebURL() string {
	if value := os.Getenv("GS_WEB_URL"); value != "" {
		return value
	}
	if value := os.Getenv("GITSLICE_WEB_URL"); value != "" {
		return value
	}
	return "https://gitslice.io"
}

// WebResourceURL builds a best-effort link into the web app for a route.
func WebResourceURL(route string) string {
	link, err := WebRouteURL(DefaultWebURL(), route)
	if err != nil {
		return ""
	}
	return link
}

// WebSliceResourceURL builds a web link for a slice reference.
func WebSliceResourceURL(ref *corev1.SliceRef) string {
	if ref == nil || strings.TrimSpace(ref.Account) == "" || strings.TrimSpace(ref.Slice) == "" {
		return ""
	}
	return WebResourceURL("/slices/" + url.PathEscape(ref.Account) + "/" + url.PathEscape(ref.Slice))
}

// WebRouteURL resolves route against webURL (defaulting to DefaultWebURL).
func WebRouteURL(webURL, route string) (string, error) {
	webURL = strings.TrimSpace(webURL)
	if webURL == "" {
		webURL = DefaultWebURL()
	}
	if !strings.Contains(webURL, "://") {
		webURL = "http://" + webURL
	}
	parsed, err := url.Parse(webURL)
	if err != nil {
		return "", err
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", UserError("invalid_web_url", "web-url must use http or https", "Pass --web-url http://127.0.0.1:8082.")
	}
	if strings.TrimSpace(parsed.Host) == "" || strings.HasPrefix(parsed.Host, "-") {
		return "", UserError("invalid_web_url", "web-url must include a valid host", "Pass --web-url http://127.0.0.1:8082.")
	}
	route = strings.TrimSpace(route)
	if route == "" {
		if parsed.Path == "" {
			parsed.Path = "/"
		}
		return parsed.String(), nil
	}
	routePath, routeQuery, hasQuery := strings.Cut(route, "?")
	routePath = strings.TrimSpace(routePath)
	basePath := strings.TrimRight(parsed.Path, "/")
	if routePath == "" || routePath == "/" {
		if basePath == "" {
			parsed.Path = "/"
		} else {
			parsed.Path = basePath + "/"
		}
	} else {
		if !strings.HasPrefix(routePath, "/") {
			routePath = "/" + routePath
		}
		cleaned := path.Clean(routePath)
		if strings.HasSuffix(routePath, "/") && cleaned != "/" {
			cleaned += "/"
		}
		parsed.Path = path.Join(basePath, cleaned)
	}
	if hasQuery {
		parsed.RawQuery = routeQuery
	}
	return parsed.String(), nil
}

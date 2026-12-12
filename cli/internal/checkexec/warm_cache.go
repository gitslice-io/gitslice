package checkexec

import (
	"context"
	"path"
	"strings"
)

type warmCachePathsKey struct{}

// WithWarmCachePaths annotates ctx with workspace-relative warm build-cache
// mount paths (from .gitslice/cache.yaml) that were hydrated inside the check
// workspace root. When present, containerized execution bind-mounts the
// workspace directly at /workspace (skipping read-only tmpfs staging) so
// Docker, Podman, and Apple `container` all see hydrated cache mounts without
// extra copies and persist build outputs for post-pass green writeback.
func WithWarmCachePaths(ctx context.Context, relPaths []string) context.Context {
	if ctx == nil || len(relPaths) == 0 {
		return ctx
	}
	cleaned := make([]string, 0, len(relPaths))
	seen := make(map[string]struct{}, len(relPaths))
	for _, raw := range relPaths {
		p := strings.Trim(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"), "/")
		if p == "" || p == "." {
			continue
		}
		p = path.Clean(p)
		if p == "." || p == ".." || strings.HasPrefix(p, "../") {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		cleaned = append(cleaned, p)
	}
	if len(cleaned) == 0 {
		return ctx
	}
	return context.WithValue(ctx, warmCachePathsKey{}, cleaned)
}

// WarmCachePaths returns the workspace-relative warm build-cache mount paths
// attached to ctx via WithWarmCachePaths.
func WarmCachePaths(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	paths, _ := ctx.Value(warmCachePathsKey{}).([]string)
	if len(paths) == 0 {
		return nil
	}
	return append([]string(nil), paths...)
}

func hasWarmCachePaths(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	paths, _ := ctx.Value(warmCachePathsKey{}).([]string)
	return len(paths) > 0
}

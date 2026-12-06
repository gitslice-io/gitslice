package storage

import (
	"path"
	"sort"
	"strings"
)

// DirectoryHierarchy expands canonical directory paths into every ancestor
// directory (from /<account> down to each path), deduplicated and ordered
// shallow-to-deep then lexicographically.
func DirectoryHierarchy(dirPaths []string) []string {
	seen := map[string]struct{}{}
	for _, raw := range dirPaths {
		cleaned := path.Clean("/" + strings.TrimPrefix(strings.TrimSpace(raw), "/"))
		if cleaned == "/" || cleaned == "." {
			continue
		}
		for cur := cleaned; cur != "/" && cur != "." && cur != ""; cur = path.Dir(cur) {
			seen[cur] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		di := strings.Count(out[i], "/")
		dj := strings.Count(out[j], "/")
		if di != dj {
			return di < dj
		}
		return out[i] < out[j]
	})
	return out
}

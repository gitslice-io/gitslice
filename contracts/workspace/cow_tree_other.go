//go:build !darwin

package workspace

// TryCloneCachedTree is a macOS APFS directory-clone optimization; other
// platforms fall through to per-file CoW hydration.
func TryCloneCachedTree(_, _, _ string) (TreeTemplateMeta, bool, error) {
	return TreeTemplateMeta{}, false, nil
}

// SaveCachedTree is a no-op outside macOS APFS.
func SaveCachedTree(_, _, _ string, _ TreeTemplateMeta) {}

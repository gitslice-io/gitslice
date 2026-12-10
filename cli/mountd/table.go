package mountd

import "gitslice.io/gitslice/client/mountfs"

// IsMounted reports whether a filesystem is mounted at dir by inspecting the
// kernel mount table without statting dir itself.
func IsMounted(dir string) bool {
	return mountfs.IsMounted(dir)
}

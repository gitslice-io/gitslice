//go:build !linux && !darwin

package mountd

func resolveProcessName(pid uint32) string {
	return ""
}

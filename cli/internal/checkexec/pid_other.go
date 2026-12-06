//go:build !unix

package checkexec

func isHostPIDAlive(pid int) bool {
	// Conservative fallback on non-Unix hosts: treat positive PIDs as alive so
	// we never remove containers owned by another running daemon process.
	return pid > 0
}

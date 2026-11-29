//go:build !darwin && !linux

package lazyfs

import "os"

func cloneLocalFile(_ *os.File, _ *os.Root, _, _ string, _ bool) (bool, error) {
	return false, nil
}

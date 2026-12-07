//go:build !linux && !darwin

package workspace

import (
	"io/fs"
	"os"
)

func cloneFileIntoRoot(_ *os.Root, _, _, _ string, _ bool, _ fs.FileMode, _ string, _ os.FileInfo) (bool, bool, os.FileInfo, error) {
	return false, true, nil, nil
}

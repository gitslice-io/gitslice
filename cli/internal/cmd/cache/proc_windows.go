//go:build windows

package cache

import "os/exec"

func detachAutoPruneCmd(_ *exec.Cmd) {}

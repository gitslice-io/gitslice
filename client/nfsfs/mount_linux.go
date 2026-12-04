//go:build linux

package nfsfs

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

func linuxMountOptions(port int, opts Options) string {
	actimeo := opts.AttrCacheTimeout
	if actimeo == 0 {
		actimeo = DefaultAttrCacheTimeout
	}

	flags := []string{
		"vers=3",
		"proto=tcp",
		"mountproto=tcp",
		"port=" + strconv.Itoa(port),
		"mountport=" + strconv.Itoa(port),
		"nolock",
		"rsize=" + strconv.Itoa(nfs3PrefReadSize),
		"wsize=" + strconv.Itoa(nfs3PrefWriteSize),
		"timeo=100",
	}
	if actimeo < 0 {
		flags = append(flags, "noac")
	} else {
		secs := int(math.Ceil(actimeo.Seconds()))
		if secs < 1 {
			secs = 1
		}
		flags = append(flags, "actimeo="+strconv.Itoa(secs))
	}
	if opts.ReadOnly {
		flags = append(flags, "ro")
	}
	return strings.Join(flags, ",")
}

func suppressAppleDouble() bool { return false }

func osMount(ctx context.Context, dir string, port int, exportPath string, opts Options) error {
	mountBin, err := exec.LookPath("mount")
	if err != nil {
		return fmt.Errorf("nfsfs: mount binary not found: %w", err)
	}
	optStr := linuxMountOptions(port, opts)
	source := fmt.Sprintf("127.0.0.1:%s", exportPath)
	cmd := exec.CommandContext(ctx, mountBin, "-t", "nfs", "-o", optStr, source, dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("mount -t nfs %s %s: %w: %s", source, dir, err, msg)
		}
		return fmt.Errorf("mount -t nfs %s %s: %w", source, dir, err)
	}
	return nil
}

func osUnmount(ctx context.Context, dir string) error {
	umountBin, err := exec.LookPath("umount")
	if err != nil {
		return fmt.Errorf("nfsfs: umount binary not found: %w", err)
	}
	cmd := exec.CommandContext(ctx, umountBin, dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(strings.ToLower(msg), "not mounted") || !osIsMounted(dir) {
			return nil
		}
		if msg != "" {
			return fmt.Errorf("umount %s: %w: %s", dir, err, msg)
		}
		return fmt.Errorf("umount %s: %w", dir, err)
	}
	return nil
}

func osIsMounted(dir string) bool {
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return false
	}
	cleanDir := filepath.Clean(dir)
	resolved := cleanDir
	if realParent, err := filepath.EvalSymlinks(filepath.Dir(cleanDir)); err == nil {
		resolved = filepath.Join(realParent, filepath.Base(cleanDir))
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && (fields[1] == cleanDir || fields[1] == resolved) {
			return true
		}
	}
	return false
}

//go:build darwin

package nfsfs

import (
	"context"
	"fmt"
	"math"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// darwinMountOptions builds optimal non-root macOS mount_nfs -o options for a
// local TCP NFSv3 loopback mount without portmap/rpcbind or NLM lockd.
func darwinMountOptions(port int, opts Options) string {
	actimeo := opts.AttrCacheTimeout
	if actimeo == 0 {
		actimeo = DefaultAttrCacheTimeout
	}

	flags := []string{
		"locallocks",
		"noquota",
		"noresvport",
		"vers=3",
		"tcp",
		"port=" + strconv.Itoa(port),
		"mountport=" + strconv.Itoa(port),
		"rsize=" + strconv.Itoa(nfs3PrefReadSize),
		"wsize=" + strconv.Itoa(nfs3PrefWriteSize),
		"dsize=" + strconv.Itoa(nfs3PrefDirSize),
		"rdirplus",
		"intr",
		"deadtimeout=60",
		"retrycnt=0",
		"noowners",
		"nobrowse",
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

func suppressAppleDouble() bool { return true }

func osMount(ctx context.Context, dir string, port int, exportPath string, opts Options) error {
	mountBin := "/sbin/mount_nfs"
	if p, err := exec.LookPath("mount_nfs"); err == nil {
		mountBin = p
	}
	optStr := darwinMountOptions(port, opts)
	source := fmt.Sprintf("127.0.0.1:%s", exportPath)
	cmd := exec.CommandContext(ctx, mountBin, "-o", optStr, source, dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("mount_nfs %s %s: %w: %s", source, dir, err, msg)
		}
		return fmt.Errorf("mount_nfs %s %s: %w", source, dir, err)
	}
	return nil
}

func osUnmount(ctx context.Context, dir string) error {
	umountBin := "/sbin/umount"
	if p, err := exec.LookPath("umount"); err == nil {
		umountBin = p
	}
	cmd := exec.CommandContext(ctx, umountBin, dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(strings.ToLower(msg), "not currently mounted") || !osIsMounted(dir) {
			return nil
		}
		if msg != "" {
			return fmt.Errorf("umount %s: %w: %s", dir, err, msg)
		}
		return fmt.Errorf("umount %s: %w", dir, err)
	}
	return nil
}

// osIsMounted inspects the macOS kernel mount table via Getfsstat without
// statting dir itself (avoiding deadlock if the server is shutting down).
func osIsMounted(dir string) bool {
	const mntNowait = 2 // MNT_NOWAIT on Darwin
	n, err := syscall.Getfsstat(nil, mntNowait)
	if err != nil || n <= 0 {
		return false
	}
	stats := make([]syscall.Statfs_t, n+8)
	n, err = syscall.Getfsstat(stats, mntNowait)
	if err != nil {
		return false
	}
	cleanDir := filepath.Clean(dir)
	resolved := cleanDir
	if realParent, err := filepath.EvalSymlinks(filepath.Dir(cleanDir)); err == nil {
		resolved = filepath.Join(realParent, filepath.Base(cleanDir))
	}
	for _, st := range stats[:n] {
		on := int8SliceToString(st.Mntonname[:])
		if on == cleanDir || on == resolved {
			return true
		}
	}
	return false
}

func int8SliceToString(s []int8) string {
	b := make([]byte, 0, len(s))
	for _, v := range s {
		if v == 0 {
			break
		}
		b = append(b, byte(v))
	}
	return string(b)
}

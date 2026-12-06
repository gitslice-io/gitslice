//go:build darwin

package runnerd

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func detectPlatformHostInfo() platformHostInfo {
	var info platformHostInfo
	product := runShortHostCmd("sw_vers", "-productName")
	version := runShortHostCmd("sw_vers", "-productVersion")
	switch {
	case product != "" && version != "":
		info.OSVersion = product + " " + version
	case version != "":
		info.OSVersion = "macOS " + version
	case product != "":
		info.OSVersion = product
	}
	info.CPUModel = runShortHostCmd("sysctl", "-n", "machdep.cpu.brand_string")
	if raw := runShortHostCmd("sysctl", "-n", "hw.memsize"); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			info.MemoryBytes = n
		}
	}
	return info
}

func runShortHostCmd(name string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

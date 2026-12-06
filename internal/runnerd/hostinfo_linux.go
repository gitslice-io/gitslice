//go:build linux

package runnerd

import "os"

func detectPlatformHostInfo() platformHostInfo {
	var info platformHostInfo
	if raw, err := os.ReadFile("/etc/os-release"); err == nil {
		info.OSVersion = parseLinuxOSRelease(string(raw))
	}
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		info.MemoryBytes = parseLinuxMemTotalBytes(string(raw))
	}
	if raw, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		info.CPUModel = parseLinuxCPUModel(string(raw))
	}
	return info
}

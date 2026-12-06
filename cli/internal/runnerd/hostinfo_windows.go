//go:build windows

package runnerd

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

func detectPlatformHostInfo() platformHostInfo {
	var info platformHostInfo
	if v := windows.RtlGetVersion(); v != nil && v.MajorVersion > 0 {
		switch {
		case v.MajorVersion == 10 && v.BuildNumber >= 22000:
			info.OSVersion = fmt.Sprintf("Windows 11 (Build %d)", v.BuildNumber)
		case v.MajorVersion == 10:
			info.OSVersion = fmt.Sprintf("Windows 10 (Build %d)", v.BuildNumber)
		default:
			info.OSVersion = fmt.Sprintf("Windows %d.%d (Build %d)", v.MajorVersion, v.MinorVersion, v.BuildNumber)
		}
	}
	info.CPUModel = strings.TrimSpace(os.Getenv("PROCESSOR_IDENTIFIER"))

	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	proc := kernel32.NewProc("GlobalMemoryStatusEx")
	var status memoryStatusEx
	status.Length = uint32(unsafe.Sizeof(status))
	if r1, _, _ := proc.Call(uintptr(unsafe.Pointer(&status))); r1 != 0 && status.TotalPhys > 0 {
		info.MemoryBytes = int64(status.TotalPhys)
	}
	return info
}

//go:build !linux && !darwin && !windows

package runnerd

func detectPlatformHostInfo() platformHostInfo {
	return platformHostInfo{}
}

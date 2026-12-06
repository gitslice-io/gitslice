//go:build !linux && !darwin && !windows

package agentd

func detectPlatformHostInfo() platformHostInfo {
	return platformHostInfo{}
}

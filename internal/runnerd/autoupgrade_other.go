//go:build windows

package runnerd

// RestartUpgradedRunner returns nil on Windows so the runner exits cleanly for
// its service supervisor or user to start the upgraded binary.
func RestartUpgradedRunner(binaryPath string, args, env []string) error {
	return nil
}

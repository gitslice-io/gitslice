//go:build !linux

package exec

import (
	"context"
	"errors"
	"time"
)

// ErrSandboxUnavailable indicates mount-namespace sandboxing is unsupported on
// this platform.
var ErrSandboxUnavailable = errors.New("mount-namespace sandbox is only supported on Linux")

// SandboxExecutor is the non-Linux stub that fails closed and reports
// FilesystemIsolated() == false.
type SandboxExecutor struct {
	StripEnv           []string
	WaitDelay          time.Duration
	GoCacheDir         string
	ExtraReadOnlyPaths []string
	IsolateNetwork     bool
	StdlibCacheRoot    string
	MaxStdlibSeeds     int
}

var (
	_ Executor          = (*SandboxExecutor)(nil)
	_ IsolationReporter = (*SandboxExecutor)(nil)
)

// NewSandboxExecutor constructs a SandboxExecutor stub on non-Linux hosts.
func NewSandboxExecutor() *SandboxExecutor {
	return &SandboxExecutor{IsolateNetwork: true}
}

// ProbeSandbox returns ErrSandboxUnavailable on non-Linux hosts.
func ProbeSandbox() error {
	return ErrSandboxUnavailable
}

// FilesystemIsolated always returns false on non-Linux hosts.
func (s *SandboxExecutor) FilesystemIsolated() bool {
	return false
}

// IsolationPolicy returns "" on non-Linux hosts.
func (s *SandboxExecutor) IsolationPolicy() string {
	return ""
}

// RequiresMaterializedTree returns false on non-Linux hosts.
func (s *SandboxExecutor) RequiresMaterializedTree() bool {
	return false
}

// LastSeedStatus returns an empty status on non-Linux hosts.
func (s *SandboxExecutor) LastSeedStatus() SandboxSeedStatus {
	return SandboxSeedStatus{}
}

// CleanupStdlibCache is a no-op on non-Linux hosts.
func (s *SandboxExecutor) CleanupStdlibCache() error {
	return nil
}

// Run fails closed on non-Linux hosts.
func (s *SandboxExecutor) Run(_ context.Context, _ CommandRequest) CommandResult {
	return CommandResult{
		ExitCode:           1,
		Output:             ErrSandboxUnavailable.Error(),
		FilesystemIsolated: false,
		IsolationPolicy:    "",
	}
}

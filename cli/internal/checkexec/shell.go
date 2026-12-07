package checkexec

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// HostShellEnv optionally overrides the shell used for host-mode check and
// runs_on script execution ("sh", "bash", "pwsh", "powershell", or "cmd").
const HostShellEnv = "GITSLICE_HOST_SHELL"

// HostShell describes the shell binary and argument prefix used to execute a
// host-mode command or script file.
type HostShell struct {
	Kind string // "sh", "bash", "pwsh", "powershell", or "cmd"
	Path string
}

// ResolveHostShell chooses the host shell for goos using optional override
// (from GITSLICE_HOST_SHELL) and lookPath.
func ResolveHostShell(goos, override string, lookPath func(string) (string, error)) (HostShell, error) {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	pref := strings.ToLower(strings.TrimSpace(override))
	if pref != "" {
		return resolveExplicitHostShell(pref, lookPath)
	}
	if goos != "windows" {
		if path, err := lookPath("sh"); err == nil {
			return HostShell{Kind: "sh", Path: path}, nil
		}
		return HostShell{Kind: "sh", Path: "sh"}, nil
	}
	// On Windows, prefer POSIX sh when available (e.g. Git Bash / MSYS2) so
	// existing POSIX check scripts work seamlessly, and fall back to PowerShell
	// Core (pwsh), Windows PowerShell, and finally cmd.exe on stock Windows.
	for _, candidate := range []struct {
		kind string
		bin  string
	}{
		{"sh", "sh"},
		{"pwsh", "pwsh"},
		{"powershell", "powershell.exe"},
		{"powershell", "powershell"},
		{"cmd", "cmd.exe"},
		{"cmd", "cmd"},
	} {
		if path, err := lookPath(candidate.bin); err == nil {
			return HostShell{Kind: candidate.kind, Path: path}, nil
		}
	}
	return HostShell{Kind: "cmd", Path: "cmd.exe"}, nil
}

func resolveExplicitHostShell(pref string, lookPath func(string) (string, error)) (HostShell, error) {
	var candidates []string
	var kind string
	switch pref {
	case "sh":
		kind = "sh"
		candidates = []string{"sh"}
	case "bash":
		kind = "bash"
		candidates = []string{"bash"}
	case "pwsh":
		kind = "pwsh"
		candidates = []string{"pwsh", "pwsh.exe"}
	case "powershell":
		kind = "powershell"
		candidates = []string{"powershell.exe", "powershell"}
	case "cmd":
		kind = "cmd"
		candidates = []string{"cmd.exe", "cmd"}
	default:
		return HostShell{}, fmt.Errorf("invalid host shell %q (expected sh, bash, pwsh, powershell, or cmd)", pref)
	}
	for _, bin := range candidates {
		if path, err := lookPath(bin); err == nil {
			return HostShell{Kind: kind, Path: path}, nil
		}
	}
	return HostShell{}, fmt.Errorf("configured host shell %q not found on PATH (%s=%s)", pref, HostShellEnv, pref)
}

// Command builds an exec.Cmd that runs inline script code under this shell.
func (s HostShell) Command(ctx context.Context, script string) *exec.Cmd {
	switch s.Kind {
	case "bash":
		return exec.CommandContext(ctx, s.Path, "-euo", "pipefail", "-c", script)
	case "pwsh", "powershell":
		return exec.CommandContext(ctx, s.Path, "-NoProfile", "-NonInteractive", "-Command", script)
	case "cmd":
		return exec.CommandContext(ctx, s.Path, "/D", "/C", script)
	default:
		return exec.CommandContext(ctx, s.Path, "-c", script)
	}
}

// ScriptExtension returns the file extension expected by this shell when
// executing a script from disk.
func (s HostShell) ScriptExtension() string {
	switch s.Kind {
	case "pwsh", "powershell":
		return ".ps1"
	case "cmd":
		return ".cmd"
	default:
		return ".sh"
	}
}

// ScriptCommand writes script into dir with an appropriate extension and
// returns an exec.Cmd configured to run it under this shell.
func (s HostShell) ScriptCommand(ctx context.Context, dir, script string) (*exec.Cmd, string, error) {
	scriptPath := filepath.Join(dir, "script"+s.ScriptExtension())
	content := script
	if s.Kind == "cmd" && !strings.Contains(content, "\r\n") {
		content = strings.ReplaceAll(content, "\n", "\r\n")
	}
	if err := os.WriteFile(scriptPath, []byte(content), 0o700); err != nil {
		return nil, "", err
	}
	switch s.Kind {
	case "bash":
		return exec.CommandContext(ctx, s.Path, "-euo", "pipefail", scriptPath), scriptPath, nil
	case "pwsh", "powershell":
		return exec.CommandContext(ctx, s.Path, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", scriptPath), scriptPath, nil
	case "cmd":
		return exec.CommandContext(ctx, s.Path, "/D", "/C", scriptPath), scriptPath, nil
	default:
		return exec.CommandContext(ctx, s.Path, "-eu", scriptPath), scriptPath, nil
	}
}

// ResolveScriptShell chooses the shell for host-mode runs_on automation scripts.
// On Unix it prefers bash (falling back to sh); on Windows it respects
// GITSLICE_HOST_SHELL and otherwise tries bash, sh, pwsh, powershell, then cmd.
func ResolveScriptShell(goos, override string, lookPath func(string) (string, error)) (HostShell, error) {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if pref := strings.ToLower(strings.TrimSpace(override)); pref != "" {
		return resolveExplicitHostShell(pref, lookPath)
	}
	if goos != "windows" {
		if path, err := lookPath("bash"); err == nil {
			return HostShell{Kind: "bash", Path: path}, nil
		}
		if path, err := lookPath("sh"); err == nil {
			return HostShell{Kind: "sh", Path: path}, nil
		}
		return HostShell{Kind: "bash", Path: "bash"}, nil
	}
	for _, candidate := range []struct {
		kind string
		bin  string
	}{
		{"bash", "bash"},
		{"sh", "sh"},
		{"pwsh", "pwsh"},
		{"powershell", "powershell.exe"},
		{"powershell", "powershell"},
		{"cmd", "cmd.exe"},
		{"cmd", "cmd"},
	} {
		if path, err := lookPath(candidate.bin); err == nil {
			return HostShell{Kind: candidate.kind, Path: path}, nil
		}
	}
	return HostShell{Kind: "cmd", Path: "cmd.exe"}, nil
}

// HostShellCommand returns an exec.Cmd for an inline host-mode check command.
func HostShellCommand(ctx context.Context, script string) (*exec.Cmd, error) {
	sh, err := ResolveHostShell(runtime.GOOS, os.Getenv(HostShellEnv), exec.LookPath)
	if err != nil {
		return nil, err
	}
	return sh.Command(ctx, script), nil
}

// HostScriptCommand writes script to dir and returns an exec.Cmd for host-mode
// runs_on execution on the current OS.
func HostScriptCommand(ctx context.Context, dir, script string) (*exec.Cmd, string, error) {
	sh, err := ResolveScriptShell(runtime.GOOS, os.Getenv(HostShellEnv), exec.LookPath)
	if err != nil {
		return nil, "", err
	}
	return sh.ScriptCommand(ctx, dir, script)
}

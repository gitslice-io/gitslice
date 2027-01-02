package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
)

var (
	execHashMu    sync.RWMutex
	execHashCache = make(map[string]string)
)

// ResolveToolchainDigests resolves the active executable binary (from each
// target's working directory for relative commands or effective PATH for bare
// names) and active toolchain config files into deterministic content digests
// keyed by canonical target address. This ensures switching a toolchain binary
// in PATH, upgrading an installed tool in place, mutating a repo-local script
// such as ./gradlew or ./tool.sh, or editing active Go env config files
// invalidates cached ActionKeys cleanly.
func ResolveToolchainDigests(workspaceRoot string, g *graph.Graph, hostEnv, extraEnv map[string]string) map[string]string {
	if g == nil || len(g.Targets) == 0 {
		return nil
	}
	digests := make(map[string]string, len(g.Targets))
	for addr, t := range g.Targets {
		effEnv := graph.ResolveEffectiveEnv(hostEnv, t.Env, extraEnv)
		pathEnv := effEnv["PATH"]
		if pathEnv == "" {
			pathEnv = hostEnv["PATH"]
		}
		if pathEnv == "" {
			pathEnv = os.Getenv("PATH")
		}
		workDir := workspaceRoot
		if t.ModuleDir != "" && workspaceRoot != "" {
			workDir = filepath.Join(workspaceRoot, filepath.FromSlash(t.ModuleDir))
		}
		var parts []string
		if t.Toolchain != "" {
			parts = append(parts, t.Toolchain)
		}
		if len(t.Command) > 0 {
			binPath := resolveExecPath(workDir, t.Command[0], pathEnv)
			if binPath != "" {
				if bh := digestExecutableFile(binPath); bh != "" {
					parts = append(parts, "bin="+bh)
				}
			}
			// If a Go tool target has GOENV enabled (not "off"), also digest the
			// active go/env configuration file so in-place edits invalidate cache.
			if isGoCommand(t.Language, t.Command[0]) && !strings.EqualFold(effEnv["GOENV"], "off") {
				if envFile := resolveGoEnvConfigPath(effEnv); envFile != "" {
					if fh := digestSmallConfigFile(envFile); fh != "" {
						parts = append(parts, "goenv="+fh)
					}
				}
			}
		}
		if len(parts) > 0 {
			digests[addr] = strings.Join(parts, "|")
		}
	}
	return digests
}

func isGoCommand(language, argv0 string) bool {
	if strings.EqualFold(strings.TrimSpace(language), "go") {
		return true
	}
	base := filepath.Base(argv0)
	return base == "go" || base == "go.exe"
}

func resolveGoEnvConfigPath(effEnv map[string]string) string {
	if explicit := effEnv["GOENV"]; explicit != "" {
		return explicit
	}
	if xdg := effEnv["XDG_CONFIG_HOME"]; xdg != "" {
		return filepath.Join(xdg, "go", "env")
	}
	if home := effEnv["HOME"]; home != "" {
		return filepath.Join(home, ".config", "go", "env")
	}
	return ""
}

func resolveExecPath(workDir, bin, pathEnv string) string {
	bin = strings.TrimSpace(bin)
	if bin == "" {
		return ""
	}
	if strings.ContainsAny(bin, `/\`) {
		cand := filepath.FromSlash(bin)
		if !filepath.IsAbs(cand) && workDir != "" {
			cand = filepath.Join(workDir, cand)
		}
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
		return ""
	}
	return buildexec.LookPathInDir(workDir, bin, pathEnv)
}

func digestExecutableFile(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		resolved = path
	}
	info, err := os.Stat(resolved)
	if err != nil || info.IsDir() {
		return ""
	}
	cacheKey := fmt.Sprintf("%s|%d|%d", resolved, info.Size(), info.ModTime().UnixNano())
	execHashMu.RLock()
	if cached, ok := execHashCache[cacheKey]; ok {
		execHashMu.RUnlock()
		return cached
	}
	execHashMu.RUnlock()

	f, err := os.Open(resolved)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	digest := "sha256:" + hex.EncodeToString(h.Sum(nil))
	execHashMu.Lock()
	execHashCache[cacheKey] = digest
	execHashMu.Unlock()
	return digest
}

func digestSmallConfigFile(path string) string {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() > 1<<20 {
		return ""
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

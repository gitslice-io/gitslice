// Package langutil provides shared filesystem walking, lexical scanning, and
// polyglot symbol-extraction helpers reused across build/lang/* plugins.
package langutil

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// ShouldSkipWalkDir reports whether a directory name should always be skipped
// across all ecosystems (VCS metadata, hidden tooling directories, and vendored
// dependency caches). Language-specific build output directories (e.g. target,
// dist, build, bin, obj) must be filtered by each language plugin rather than
// globally so valid source packages/modules named "build" or "target" are never
// silently dropped.
func ShouldSkipWalkDir(name string) bool {
	if name == "" || name == "." {
		return false
	}
	if strings.HasPrefix(name, ".") {
		return true
	}
	switch name {
	case "vendor", "node_modules", "__pycache__", "venv":
		return true
	}
	return false
}

// CollectFilesByExt recursively collects workspace-relative slash paths under
// dirAbs whose extension matches exts, skipping universal hidden/vendor dirs.
func CollectFilesByExt(workspaceRoot, dirAbs string, exts []string) []string {
	return CollectFilesByExtWithSkip(workspaceRoot, dirAbs, exts, nil, nil)
}

// CollectFilesByExtExcludingSubmanifests collects files under dirAbs matching
// exts while skipping nested subdirectories that contain any manifest file in
// subManifests (so workspace roots do not swallow child package inputs).
func CollectFilesByExtExcludingSubmanifests(workspaceRoot, dirAbs string, exts []string, subManifests []string) []string {
	return CollectFilesByExtWithSkip(workspaceRoot, dirAbs, exts, subManifests, nil)
}

// CollectFilesByExtWithSkip collects files under dirAbs matching exts while
// skipping universal hidden/vendor dirs, language-specific extraSkipDirs, and
// nested subdirectories containing any file in subManifests.
func CollectFilesByExtWithSkip(workspaceRoot, dirAbs string, exts, subManifests, extraSkipDirs []string) []string {
	extSet := make(map[string]bool, len(exts))
	for _, e := range exts {
		extSet[strings.ToLower(e)] = true
	}
	skipSet := make(map[string]bool, len(extraSkipDirs))
	for _, s := range extraSkipDirs {
		skipSet[s] = true
	}
	var out []string
	_ = filepath.WalkDir(dirAbs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != dirAbs {
				if ShouldSkipWalkDir(d.Name()) || skipSet[d.Name()] {
					return filepath.SkipDir
				}
				for _, m := range subManifests {
					if _, statErr := os.Stat(filepath.Join(p, m)); statErr == nil {
						return filepath.SkipDir
					}
				}
			}
			return nil
		}
		if extSet[strings.ToLower(filepath.Ext(d.Name()))] {
			if rel, err := filepath.Rel(workspaceRoot, p); err == nil {
				out = append(out, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	sort.Strings(out)
	return out
}

// CleanRel normalizes a workspace-relative path to clean slash form ("" for root).
func CleanRel(rel string) string {
	s := filepath.ToSlash(strings.TrimSpace(rel))
	if s == "." || s == "/" {
		return ""
	}
	return strings.TrimPrefix(s, "./")
}

// JoinRel joins a workspace-relative dir and child path in slash form.
func JoinRel(dir, name string) string {
	if dir == "" {
		return name
	}
	return path.Join(dir, name)
}

type toolVersionCacheKey struct {
	pathEnv     string
	resolved    string
	size        int64
	modTimeNs   int64
	bin         string
	argsJoined  string
	toolEnvHint string
}

var (
	toolVersionMu    sync.RWMutex
	toolVersionCache = make(map[toolVersionCacheKey]string)
)

// DetectToolVersion runs `bin args...` using the current process PATH and
// returns a deterministic fingerprint incorporating the tool's version line,
// resolved executable path, and executable file SHA-256 digest (or fallback if
// the binary cannot be located). Results are cached by effective PATH and
// binary stat metadata so switching binaries in PATH invalidates immediately.
func DetectToolVersion(fallback, bin string, args ...string) string {
	return DetectToolVersionInEnv(nil, fallback, bin, args...)
}

// DetectToolVersionInEnv resolves `bin` against env["PATH"] (falling back to
// os.Getenv("PATH")), executes `bin args...`, and returns a cached fingerprint
// combining the version output, resolved executable path, and file SHA-256.
func DetectToolVersionInEnv(env map[string]string, fallback, bin string, args ...string) string {
	pathEnv := ""
	if env != nil {
		pathEnv = env["PATH"]
	}
	if pathEnv == "" {
		pathEnv = os.Getenv("PATH")
	}

	resolved := lookPathInEnv(bin, pathEnv)
	if resolved == "" {
		return fallback
	}
	info, err := os.Stat(resolved)
	if err != nil || info.IsDir() {
		return fallback
	}

	// Capture key toolchain-selecting env vars that can alter tool version output
	// even when the wrapper binary itself is unchanged (e.g. GOTOOLCHAIN, GOROOT).
	hintKeys := []string{"GOROOT", "GOTOOLCHAIN", "JAVA_HOME", "RUSTUP_HOME", "RUSTUP_TOOLCHAIN", "DOTNET_ROOT"}
	var hintBuf strings.Builder
	for _, k := range hintKeys {
		var v string
		if env != nil {
			if ev, ok := env[k]; ok {
				v = ev
			} else {
				v = os.Getenv(k)
			}
		} else {
			v = os.Getenv(k)
		}
		if v != "" {
			hintBuf.WriteString(k)
			hintBuf.WriteByte('=')
			hintBuf.WriteString(v)
			hintBuf.WriteByte('\x00')
		}
	}

	cacheKey := toolVersionCacheKey{
		pathEnv:     pathEnv,
		resolved:    resolved,
		size:        info.Size(),
		modTimeNs:   info.ModTime().UnixNano(),
		bin:         bin,
		argsJoined:  strings.Join(args, "\x00"),
		toolEnvHint: hintBuf.String(),
	}

	toolVersionMu.RLock()
	if cached, ok := toolVersionCache[cacheKey]; ok {
		toolVersionMu.RUnlock()
		return cached
	}
	toolVersionMu.RUnlock()

	cmd := exec.Command(resolved, args...)
	cmd.Env = buildToolDetectEnv(pathEnv, env)
	verLine := fallback
	if out, runErr := cmd.CombinedOutput(); runErr == nil {
		for _, rawLine := range strings.Split(string(out), "\n") {
			if line := strings.TrimSpace(rawLine); line != "" {
				verLine = line
				break
			}
		}
	}

	realPath := resolved
	if ep, epErr := filepath.EvalSymlinks(resolved); epErr == nil && ep != "" {
		realPath = ep
	}
	digest := hashFileSHA256(realPath)
	result := verLine + "@" + realPath
	if digest != "" {
		result += "#" + digest
	}

	toolVersionMu.Lock()
	toolVersionCache[cacheKey] = result
	toolVersionMu.Unlock()
	return result
}

func lookPathInEnv(bin, pathEnv string) string {
	if bin == "" {
		return ""
	}
	if strings.ContainsRune(bin, filepath.Separator) || strings.ContainsRune(bin, '/') {
		if info, err := os.Stat(bin); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			if abs, err := filepath.Abs(bin); err == nil {
				return abs
			}
			return filepath.Clean(bin)
		}
		return ""
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			dir = "."
		}
		cand := filepath.Join(dir, bin)
		info, err := os.Stat(cand)
		if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
			continue
		}
		if abs, err := filepath.Abs(cand); err == nil {
			return abs
		}
		return filepath.Clean(cand)
	}
	return ""
}

func buildToolDetectEnv(pathEnv string, override map[string]string) []string {
	merged := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			merged[k] = v
		}
	}
	if pathEnv != "" {
		merged["PATH"] = pathEnv
	}
	for k, v := range override {
		if k == "PATH" && v == "" {
			continue
		}
		merged[k] = v
	}
	out := make([]string, 0, len(merged))
	for k, v := range merged {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

func hashFileSHA256(absPath string) string {
	f, err := os.Open(absPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

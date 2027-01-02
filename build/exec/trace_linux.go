//go:build linux

package exec

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	osexec "os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const maxTracedPaths = 50000

var lookPathStrace = defaultLookPathStrace

func defaultLookPathStrace() string {
	if p, err := osexec.LookPath("strace"); err == nil && p != "" {
		return p
	}
	if _, serr := os.Stat("/usr/bin/strace"); serr == nil {
		return "/usr/bin/strace"
	}
	return ""
}

func runTracedCommand(ctx context.Context, req CommandRequest, resolvedBin string, envSlice []string, waitDelay time.Duration) CommandResult {
	straceBin := lookPathStrace()
	if straceBin == "" {
		res := runPlainCommand(ctx, req.WorkDir, resolvedBin, req.Argv[1:], envSlice, waitDelay)
		res.Trace = &TraceResult{
			Incomplete: true,
			Reason:     "strace binary not available on host; cannot verify live filesystem dependencies",
		}
		return res
	}

	tmpFile, err := os.CreateTemp("", "gs-build-trace-*.log")
	if err != nil {
		res := runPlainCommand(ctx, req.WorkDir, resolvedBin, req.Argv[1:], envSlice, waitDelay)
		res.Trace = &TraceResult{
			Incomplete: true,
			Reason:     "failed to create temporary strace log: " + err.Error(),
		}
		return res
	}
	tracePath := tmpFile.Name()
	_ = tmpFile.Close()
	defer os.Remove(tracePath)

	straceArgs := []string{
		"-f",
		"-y",
		"-s", "4096",
		"-qq",
		"-e", "trace=openat,openat2,newfstatat,stat,lstat,statx,access,faccessat,faccessat2,readlink,readlinkat,getdents,getdents64,mkdir,mkdirat,chdir,fchdir,execve,execveat,clone,clone3,fork,vfork",
		"-o", tracePath,
		"--",
		resolvedBin,
	}
	straceArgs = append(straceArgs, req.Argv[1:]...)

	res := runPlainCommand(ctx, req.WorkDir, straceBin, straceArgs, envSlice, waitDelay)
	wsRoot := req.WorkspaceRoot
	if wsRoot == "" {
		wsRoot = req.WorkDir
	}
	pol := collectExternalTracePolicy(resolvedBin, envSlice)
	trace, sawEvents := parseStraceLog(tracePath, wsRoot, req.WorkDir, pol)
	if !sawEvents && res.ExitCode != 0 {
		// strace itself failed to attach or run (e.g., ptrace EPERM in a restricted container).
		// Fall back to executing the underlying command uncached with an incomplete trace.
		fallback := runPlainCommand(ctx, req.WorkDir, resolvedBin, req.Argv[1:], envSlice, waitDelay)
		reason := "strace failed to capture syscall events (ptrace unavailable or denied); executed uncached"
		if msg := strings.TrimSpace(res.Output); msg != "" {
			if len(msg) > 200 {
				msg = msg[:200]
			}
			reason += ": " + msg
		}
		fallback.Trace = &TraceResult{
			Incomplete: true,
			Reason:     reason,
		}
		return fallback
	}
	res.Trace = trace
	return res
}

func runPlainCommand(ctx context.Context, workDir, bin string, args, envSlice []string, waitDelay time.Duration) CommandResult {
	cmd := osexec.CommandContext(ctx, bin, args...)
	cmd.Dir = workDir
	cmd.WaitDelay = waitDelay
	cmd.Env = envSlice
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if err == nil || errors.Is(err, osexec.ErrWaitDelay) {
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() != 0 {
			return CommandResult{ExitCode: cmd.ProcessState.ExitCode(), Output: out.String()}
		}
		return CommandResult{ExitCode: 0, Output: out.String()}
	}
	var exitErr *osexec.ExitError
	if errors.As(err, &exitErr) {
		return CommandResult{ExitCode: exitErr.ExitCode(), Output: out.String()}
	}
	return CommandResult{ExitCode: 1, Output: out.String() + "\n" + err.Error()}
}

type externalTracePolicy struct {
	toolchainRoots []string // GOROOT, GOMODCACHE, telemetry (immutable / toolchain-managed)
	goCacheRoots   []string // GOCACHE roots (only valid Go build cache internal entries allowed)
	exactFiles     []string // exact files covered by ActionKey ToolchainDigest (e.g. active GOENV file)
	exactDirs      []string // exact directory stats (e.g. $GOPATH, $GOPATH/src)
	pathDirs       []string // PATH directories (for exec.LookPath ENOENT probes like gcc/gccgo)
	goPathRoots    []string // GOPATH roots (for exact $GOPATH/go.mod ENOENT probe)
}

func collectExternalTracePolicy(resolvedBin string, envSlice []string) externalTracePolicy {
	envMap := make(map[string]string, len(envSlice))
	for _, kv := range envSlice {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	var pol externalTracePolicy
	addUnique := func(dst *[]string, p string) {
		p = strings.TrimSpace(p)
		if p == "" || p == "off" {
			return
		}
		clean := filepath.Clean(p)
		*dst = append(*dst, clean)
		if canon, err := filepath.EvalSymlinks(clean); err == nil && canon != clean {
			*dst = append(*dst, canon)
		}
	}

	// 1. Toolchain installation root (e.g. /usr/local/go from /usr/local/go/bin/go),
	// covered by ActionKeyInputs.ToolchainDigest.
	if resolvedBin != "" {
		addUnique(&pol.exactFiles, resolvedBin)
		binDir := filepath.Dir(filepath.Clean(resolvedBin))
		if filepath.Base(binDir) == "bin" {
			addUnique(&pol.toolchainRoots, filepath.Dir(binDir))
		} else {
			addUnique(&pol.toolchainRoots, binDir)
		}
	}
	if v := envMap["GOROOT"]; v != "" {
		addUnique(&pol.toolchainRoots, v)
	}
	addUnique(&pol.toolchainRoots, "/usr/local/go")

	// 2. Versioned Go module cache (GOMODCACHE / $GOPATH/pkg/mod) — NEVER arbitrary $GOPATH files.
	if v := envMap["GOMODCACHE"]; v != "" {
		addUnique(&pol.toolchainRoots, v)
	}
	home := envMap["HOME"]
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if gp := envMap["GOPATH"]; gp != "" {
		for _, part := range filepath.SplitList(gp) {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			addUnique(&pol.goPathRoots, part)
			addUnique(&pol.exactDirs, part)
			addUnique(&pol.exactDirs, filepath.Join(part, "src"))
			addUnique(&pol.toolchainRoots, filepath.Join(part, "pkg", "mod"))
		}
	}
	// Default GOPATH locations (/go in containers, $HOME/go): only allow exact dir stats
	// and pkg/mod, never arbitrary user files in $GOPATH.
	addUnique(&pol.goPathRoots, "/go")
	addUnique(&pol.exactDirs, "/go")
	addUnique(&pol.exactDirs, "/go/src")
	addUnique(&pol.toolchainRoots, "/go/pkg/mod")
	if home != "" {
		addUnique(&pol.goPathRoots, filepath.Join(home, "go"))
		addUnique(&pol.exactDirs, filepath.Join(home, "go"))
		addUnique(&pol.exactDirs, filepath.Join(home, "go", "src"))
		addUnique(&pol.toolchainRoots, filepath.Join(home, "go", "pkg", "mod"))
		// Go telemetry counters/config & default GOENV file (covered by ToolchainDigest).
		addUnique(&pol.toolchainRoots, filepath.Join(home, ".config", "go", "telemetry"))
		addUnique(&pol.exactFiles, filepath.Join(home, ".config", "go", "env"))
		addUnique(&pol.goCacheRoots, filepath.Join(home, ".cache", "go-build"))
	}
	if xdgCache := envMap["XDG_CACHE_HOME"]; xdgCache != "" {
		addUnique(&pol.goCacheRoots, filepath.Join(xdgCache, "go-build"))
	}
	if xdgConfig := envMap["XDG_CONFIG_HOME"]; xdgConfig != "" {
		addUnique(&pol.toolchainRoots, filepath.Join(xdgConfig, "go", "telemetry"))
		addUnique(&pol.exactFiles, filepath.Join(xdgConfig, "go", "env"))
	}
	if v := envMap["GOCACHE"]; v != "" && v != "off" {
		addUnique(&pol.goCacheRoots, v)
	}
	if v := envMap["GOENV"]; v != "" && v != "off" {
		addUnique(&pol.exactFiles, v)
	}
	if pathVal := envMap["PATH"]; pathVal != "" {
		for _, d := range filepath.SplitList(pathVal) {
			addUnique(&pol.pathDirs, d)
		}
	}
	return pol
}

func isValidGoCachePath(clean string, goCacheRoots []string) bool {
	for _, root := range goCacheRoots {
		if root == "" {
			continue
		}
		if clean == root {
			return true
		}
		if !strings.HasPrefix(clean, root+string(filepath.Separator)) {
			continue
		}
		rel := filepath.ToSlash(strings.TrimPrefix(clean, root+string(filepath.Separator)))
		switch rel {
		case "trim.txt", "README", "testexpire.txt", "fuzz":
			return true
		}
		if strings.HasPrefix(rel, "fuzz/") {
			return true
		}
		// Standard Go build cache shard: 2 lowercase hex chars, e.g. "8c" or "8c/<entry>".
		if len(rel) >= 2 && isLowerHexByte(rel[0]) && isLowerHexByte(rel[1]) && (len(rel) == 2 || rel[2] == '/') {
			return true
		}
	}
	return false
}

func isLowerHexByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')
}

var (
	straceLineRe       = regexp.MustCompile(`^(\d+)\s+([a-zA-Z0-9_]+)\((.*)\)\s*=\s*(-?\d+)(?:\s+(\S+))?`)
	straceUnfinishedRe = regexp.MustCompile(`^(\d+)\s+([a-zA-Z0-9_]+)\((.*)\s+<unfinished \.\.\.>$`)
	straceResumedRe    = regexp.MustCompile(`^(\d+)\s+<\.\.\.\s+([a-zA-Z0-9_]+)\s+resumed>(.*)\)\s*=\s*(-?\d+)(?:\s+(\S+))?`)
	straceFDPathRe     = regexp.MustCompile(`^(?:\d+|AT_FDCWD)<([^>]+)>`)
)

func parseStraceLog(tracePath, workspaceRoot, initialWorkDir string, pol externalTracePolicy) (*TraceResult, bool) {
	f, err := os.Open(tracePath)
	if err != nil {
		return &TraceResult{Incomplete: true, Reason: "failed to read strace log: " + err.Error()}, false
	}
	defer f.Close()

	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		absRoot = filepath.Clean(workspaceRoot)
	}
	canonRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		canonRoot = absRoot
	}
	absWorkDir, err := filepath.Abs(initialWorkDir)
	if err != nil {
		absWorkDir = absRoot
	}
	canonWorkDir, err := filepath.EvalSymlinks(absWorkDir)
	if err != nil {
		canonWorkDir = absWorkDir
	}

	// Ancestor directories of workspaceRoot and allowed roots are legitimately
	// statted during getwd / realpath / go.mod upward walks (exact directory match
	// only, never arbitrary sibling files inside them).
	allowedExactDirs := map[string]bool{
		"/":        true,
		"/tmp":     true,
		"/var":     true,
		"/var/tmp": true,
		"/etc":     true,
		"/home":    true,
		"/root":    true,
		"/run":     true,
	}
	if tmpDir := os.TempDir(); tmpDir != "" {
		allowedExactDirs[filepath.Clean(tmpDir)] = true
		if c, cerr := filepath.EvalSymlinks(tmpDir); cerr == nil {
			allowedExactDirs[filepath.Clean(c)] = true
		}
	}
	workspaceAncestors := make(map[string]bool)
	addAncestors := func(p string, recordWS bool) {
		cur := filepath.Clean(p)
		for cur != "" && cur != "." {
			allowedExactDirs[cur] = true
			if recordWS {
				workspaceAncestors[cur] = true
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	addAncestors(absRoot, true)
	addAncestors(canonRoot, true)
	addAncestors(absWorkDir, false)
	addAncestors(canonWorkDir, false)
	for _, r := range pol.toolchainRoots {
		addAncestors(r, false)
	}
	for _, r := range pol.goCacheRoots {
		addAncestors(r, false)
	}
	for _, d := range pol.exactDirs {
		allowedExactDirs[filepath.Clean(d)] = true
		addAncestors(d, false)
	}
	exactFiles := make(map[string]bool, len(pol.exactFiles))
	for _, ef := range pol.exactFiles {
		exactFiles[filepath.Clean(ef)] = true
		addAncestors(filepath.Dir(ef), false)
	}
	pathDirSet := make(map[string]bool, len(pol.pathDirs))
	for _, pd := range pol.pathDirs {
		pathDirSet[filepath.Clean(pd)] = true
	}
	goPathSet := make(map[string]bool, len(pol.goPathRoots))
	for _, gp := range pol.goPathRoots {
		goPathSet[filepath.Clean(gp)] = true
	}

	toWorkspaceRel := func(absPath string) (string, bool) {
		clean := filepath.Clean(absPath)
		if rel, err := filepath.Rel(absRoot, clean); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.ToSlash(rel), true
		}
		if canonRoot != absRoot {
			if rel, err := filepath.Rel(canonRoot, clean); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return filepath.ToSlash(rel), true
			}
		}
		return "", false
	}

	isWithinAnyRoot := func(clean string, roots []string) bool {
		for _, r := range roots {
			if r == "" {
				continue
			}
			if clean == r || strings.HasPrefix(clean, r+string(filepath.Separator)) {
				return true
			}
		}
		return false
	}

	createdExternalDirs := make(map[string]bool)
	writtenExternalFiles := make(map[string]bool)

	isSelfCreatedExternal := func(clean string) bool {
		if writtenExternalFiles[clean] {
			return true
		}
		for dir := range createdExternalDirs {
			if clean == dir || strings.HasPrefix(clean, dir+string(filepath.Separator)) {
				return true
			}
		}
		return false
	}

	isAllowedExternalRead := func(clean string, isReaddir bool) bool {
		if isSelfCreatedExternal(clean) {
			return true
		}
		if isWithinAnyRoot(clean, pol.toolchainRoots) {
			return true
		}
		if isValidGoCachePath(clean, pol.goCacheRoots) {
			return true
		}
		if !isReaddir && exactFiles[clean] {
			return true
		}
		if isStandardSystemReadPath(clean) {
			return true
		}
		if !isReaddir && allowedExactDirs[clean] {
			return true
		}
		return false
	}

	isAllowedExternalENOENT := func(clean, syscall string) bool {
		if isAllowedExternalRead(clean, false) {
			return true
		}
		// Toolchain upward walk probing go.work / go.mod in workspace ancestors or $GOPATH/go.mod.
		base := filepath.Base(clean)
		dir := filepath.Dir(clean)
		if (base == "go.work" || base == "go.mod") && (workspaceAncestors[dir] || goPathSet[dir]) {
			return true
		}
		// Narrow PATH lookup exemption to Go's own C/toolchain helper binaries only
		// (never arbitrary user tools probed by tests via exec.LookPath).
		if pathDirSet[dir] && isKnownToolchainHelperName(base) {
			switch syscall {
			case "stat", "lstat", "newfstatat", "statx", "access", "faccessat", "faccessat2":
				return true
			}
		}
		return false
	}

	rootCwd := canonWorkDir
	pidCwd := make(map[string]*string)
	getCwdPtr := func(pid string) *string {
		if p, ok := pidCwd[pid]; ok && p != nil {
			return p
		}
		d := rootCwd
		pidCwd[pid] = &d
		return &d
	}
	getCwd := func(pid string) string {
		if p, ok := pidCwd[pid]; ok && p != nil && *p != "" {
			return *p
		}
		return canonWorkDir
	}

	unfinished := make(map[string]string)
	readSet := make(map[string]bool)
	dirSet := make(map[string]bool)
	negSet := make(map[string]bool)
	writtenSet := make(map[string]bool)
	readWriteOverlap := make(map[string]bool)
	uncontrolledExternal := make(map[string]bool)
	unmodeledLookupErr := make(map[string]bool)

	recordChdirDep := func(resolved, syscall string, ret int, errName string, isENOENT bool) {
		if rel, inside := toWorkspaceRel(resolved); inside {
			if isENOENT {
				if rel != "" && rel != "." && !writtenSet[rel] {
					negSet[rel] = true
				}
			} else if ret < 0 && isUnmodeledLookupErrno(errName) {
				unmodeledLookupErr[rel+" ("+errName+")"] = true
			} else if ret == 0 {
				if rel != "" && rel != "." && !writtenSet[rel] {
					readSet[rel] = true
				}
			}
			return
		}
		if isENOENT {
			if !isAllowedExternalENOENT(resolved, syscall) {
				uncontrolledExternal[resolved] = true
			}
			return
		}
		if ret < 0 {
			if isUnmodeledLookupErrno(errName) && !isAllowedExternalRead(resolved, false) {
				uncontrolledExternal[resolved+" ("+errName+")"] = true
			}
			return
		}
		if ret == 0 && !isAllowedExternalRead(resolved, false) {
			uncontrolledExternal[resolved] = true
		}
	}

	processCall := func(pid, syscall, args, retStr, errName string) {
		ret, _ := strconv.Atoi(retStr)
		isENOENT := ret < 0 && errName == "ENOENT"

		switch syscall {
		case "clone", "clone3", "fork", "vfork":
			if ret > 0 {
				child := strconv.Itoa(ret)
				parentPtr := getCwdPtr(pid)
				if strings.Contains(args, "CLONE_FS") {
					// Threads created with CLONE_FS share one kernel fs_struct/cwd.
					pidCwd[child] = parentPtr
				} else {
					d := *parentPtr
					pidCwd[child] = &d
				}
			}
			return
		case "chdir":
			if p, ok := extractQuotedArg(args, 0); ok && p != "" {
				resolved := resolveTracedPath(getCwd(pid), "", p)
				recordChdirDep(resolved, syscall, ret, errName, isENOENT)
				if ret == 0 {
					*getCwdPtr(pid) = resolved
				}
			}
			return
		case "fchdir":
			if m := straceFDPathRe.FindStringSubmatch(strings.TrimSpace(args)); m != nil {
				resolved := filepath.Clean(m[1])
				recordChdirDep(resolved, syscall, ret, errName, isENOENT)
				if ret == 0 {
					*getCwdPtr(pid) = resolved
				}
			}
			return
		case "execve", "execveat":
			var dirFDPath, rawPath string
			var isATCWD, ok bool
			if syscall == "execve" {
				rawPath, ok = extractQuotedArg(args, 0)
			} else {
				dirFDPath, isATCWD, rawPath, _, ok = parseDirFDPathArgs(args)
				if ok && isATCWD && dirFDPath != "" {
					*getCwdPtr(pid) = dirFDPath
				}
			}
			if !ok || rawPath == "" {
				return
			}
			resolved := resolveTracedPath(getCwd(pid), dirFDPath, rawPath)
			if rel, inside := toWorkspaceRel(resolved); inside {
				if isENOENT {
					if rel != "" && rel != "." && !writtenSet[rel] {
						negSet[rel] = true
					}
				} else if ret < 0 && isUnmodeledLookupErrno(errName) {
					unmodeledLookupErr[rel+" ("+errName+")"] = true
				} else if ret == 0 && rel != "" && rel != "." && !writtenSet[rel] {
					readSet[rel] = true
				}
				return
			}
			if isENOENT {
				if !isAllowedExternalENOENT(resolved, syscall) {
					uncontrolledExternal[resolved] = true
				}
				return
			}
			if ret < 0 {
				if isUnmodeledLookupErrno(errName) && !isAllowedExternalRead(resolved, false) {
					uncontrolledExternal[resolved+" ("+errName+")"] = true
				}
				return
			}
			// Successful external execve: allow only self-created binaries (e.g. compiled
			// Go test binary under /tmp/go-build*), verified toolchain binaries (GOROOT),
			// or the exact resolvedBin covered by ToolchainDigest.
			if !isSelfCreatedExternal(resolved) && !isWithinAnyRoot(resolved, pol.toolchainRoots) && !exactFiles[resolved] {
				uncontrolledExternal[resolved] = true
			}
			return
		case "mkdir", "mkdirat":
			var dirFDPath, rawPath string
			var isATCWD, ok bool
			if syscall == "mkdir" {
				rawPath, ok = extractQuotedArg(args, 0)
			} else {
				dirFDPath, isATCWD, rawPath, _, ok = parseDirFDPathArgs(args)
				if ok && isATCWD && dirFDPath != "" {
					*getCwdPtr(pid) = dirFDPath
				}
			}
			if ok && rawPath != "" {
				resolved := resolveTracedPath(getCwd(pid), dirFDPath, rawPath)
				if rel, inside := toWorkspaceRel(resolved); inside {
					if ret == 0 && rel != "" && rel != "." {
						// Workspace mkdir succeeds only when the target did not already exist
						// (state-dependent write: immediate rerun fails with EEXIST).
						readWriteOverlap[rel] = true
						writtenSet[rel] = true
					} else if ret < 0 && isUnmodeledLookupErrno(errName) {
						unmodeledLookupErr[rel+" ("+errName+")"] = true
					}
				} else if ret == 0 {
					createdExternalDirs[resolved] = true
				} else if ret < 0 && isUnmodeledLookupErrno(errName) && !isAllowedExternalRead(resolved, false) {
					uncontrolledExternal[resolved+" ("+errName+")"] = true
				}
			}
			return
		case "getdents", "getdents64":
			if ret >= 0 {
				if m := straceFDPathRe.FindStringSubmatch(strings.TrimSpace(args)); m != nil {
					dirPath := filepath.Clean(m[1])
					if rel, ok := toWorkspaceRel(dirPath); ok {
						if rel == "." {
							rel = ""
						}
						dirSet[rel] = true
					} else if !isAllowedExternalRead(dirPath, true) {
						uncontrolledExternal[dirPath] = true
					}
				}
			}
			return
		}

		// Extract (dirfdPath, rawPath, flags) for file/stat syscalls.
		var (
			dirFDPath string
			isATCWD   bool
			rawPath   string
			flags     string
			ok        bool
		)
		switch syscall {
		case "openat", "openat2":
			dirFDPath, isATCWD, rawPath, flags, ok = parseDirFDPathArgs(args)
		case "newfstatat", "statx", "faccessat", "faccessat2", "readlinkat":
			dirFDPath, isATCWD, rawPath, _, ok = parseDirFDPathArgs(args)
		case "stat", "lstat", "access", "readlink":
			rawPath, ok = extractQuotedArg(args, 0)
		default:
			return
		}
		if !ok || rawPath == "" {
			return
		}
		if isATCWD && dirFDPath != "" {
			*getCwdPtr(pid) = dirFDPath
		}

		resolved := resolveTracedPath(getCwd(pid), dirFDPath, rawPath)
		rel, inside := toWorkspaceRel(resolved)
		if !inside {
			if isENOENT {
				if !isAllowedExternalENOENT(resolved, syscall) {
					uncontrolledExternal[resolved] = true
				}
				return
			}
			if ret < 0 {
				if isUnmodeledLookupErrno(errName) && !isAllowedExternalRead(resolved, false) {
					uncontrolledExternal[resolved+" ("+errName+")"] = true
				}
				return
			}
			if syscall == "openat" || syscall == "openat2" {
				isCreate := strings.Contains(flags, "O_CREAT")
				isWriteOnly := strings.Contains(flags, "O_WRONLY")
				isExcl := strings.Contains(flags, "O_EXCL")
				isTrunc := strings.Contains(flags, "O_TRUNC")
				isAppend := strings.Contains(flags, "O_APPEND")
				// Only brand-new exclusive creations (O_CREAT|O_EXCL) or truncating
				// writes inside an already self-created temp dir count as self-created.
				// Never treat O_APPEND on an arbitrary external file as self-created!
				if isCreate && isExcl {
					writtenExternalFiles[resolved] = true
					return
				}
				if isWriteOnly && isTrunc && !isAppend && (isSelfCreatedExternal(resolved) || isAllowedExternalRead(resolved, false)) {
					writtenExternalFiles[resolved] = true
					return
				}
			}
			if !isAllowedExternalRead(resolved, false) {
				uncontrolledExternal[resolved] = true
			}
			return
		}

		if isENOENT {
			if rel != "" && rel != "." && !writtenSet[rel] {
				negSet[rel] = true
			}
			return
		}
		if ret < 0 {
			if isUnmodeledLookupErrno(errName) {
				unmodeledLookupErr[rel+" ("+errName+")"] = true
			}
			return
		}

		if syscall == "openat" || syscall == "openat2" {
			isWrite := strings.Contains(flags, "O_WRONLY") || strings.Contains(flags, "O_RDWR") || strings.Contains(flags, "O_CREAT") || strings.Contains(flags, "O_TRUNC") || strings.Contains(flags, "O_APPEND")
			if isWrite {
				if rel != "" && rel != "." {
					isCreateExcl := strings.Contains(flags, "O_CREAT") && strings.Contains(flags, "O_EXCL")
					isTrunc := strings.Contains(flags, "O_TRUNC")
					if isCreateExcl {
						// O_CREAT|O_EXCL succeeds only when the file did not already exist
						// (state-dependent write: immediate rerun fails with EEXIST).
						readWriteOverlap[rel] = true
					} else if readSet[rel] || negSet[rel] {
						// Path was observed (read, statted, or probed ENOENT) before being written
						// in the same action: pre-existing state influenced execution and changed.
						readWriteOverlap[rel] = true
					} else if !writtenSet[rel] && ((strings.Contains(flags, "O_RDWR") && !isTrunc) || (strings.Contains(flags, "O_APPEND") && !isTrunc)) {
						// Opened read-write or append on a pre-existing file without truncating.
						readWriteOverlap[rel] = true
					}
					writtenSet[rel] = true
				}
				return
			}
		}
		if rel != "" && rel != "." && !writtenSet[rel] {
			readSet[rel] = true
		}
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	sawEvents := false
	for sc.Scan() {
		line := sc.Text()
		if m := straceUnfinishedRe.FindStringSubmatch(line); m != nil {
			unfinished[m[1]+":"+m[2]] = m[3]
			continue
		}
		if m := straceResumedRe.FindStringSubmatch(line); m != nil {
			sawEvents = true
			prefix := unfinished[m[1]+":"+m[2]]
			delete(unfinished, m[1]+":"+m[2])
			processCall(m[1], m[2], prefix+m[3], m[4], m[5])
			continue
		}
		if m := straceLineRe.FindStringSubmatch(line); m != nil {
			sawEvents = true
			processCall(m[1], m[2], m[3], m[4], m[5])
		}
	}
	if err := sc.Err(); err != nil {
		return &TraceResult{Incomplete: true, Reason: "strace log scan error: " + err.Error()}, sawEvents
	}
	if !sawEvents {
		return &TraceResult{Incomplete: true, Reason: "strace captured zero syscall events"}, false
	}

	// Exclude paths created/written by the action (without prior read/ENOENT or state-dependent overlap) from negative deps.
	for p := range writtenSet {
		if !readWriteOverlap[p] {
			delete(negSet, p)
		}
	}
	// If a path was read successfully at any point during the run (without overlap),
	// do not keep an earlier negative probe for it.
	for p := range readSet {
		if !readWriteOverlap[p] {
			delete(negSet, p)
		}
	}

	reads := sortedMapKeys(readSet)
	dirs := sortedMapKeys(dirSet)
	negs := sortedMapKeys(negSet)
	if len(reads)+len(dirs)+len(negs) > maxTracedPaths {
		return &TraceResult{
			Truncated:  true,
			Incomplete: true,
			Reason:     "traced path count exceeded safety limit",
		}, true
	}
	if len(uncontrolledExternal) > 0 {
		ext := sortedMapKeys(uncontrolledExternal)
		return &TraceResult{
			ReadPaths:       reads,
			ReadDirs:        dirs,
			NegativeLookups: negs,
			Incomplete:      true,
			Reason:          "uncontrolled external access outside workspace: " + ext[0],
		}, true
	}
	if len(unmodeledLookupErr) > 0 {
		ue := sortedMapKeys(unmodeledLookupErr)
		return &TraceResult{
			ReadPaths:       reads,
			ReadDirs:        dirs,
			NegativeLookups: negs,
			Incomplete:      true,
			Reason:          "unmodeled filesystem lookup error: " + ue[0],
		}, true
	}
	if len(readWriteOverlap) > 0 {
		ov := sortedMapKeys(readWriteOverlap)
		return &TraceResult{
			ReadPaths:       reads,
			ReadDirs:        dirs,
			NegativeLookups: negs,
			Incomplete:      true,
			Reason:          "read/write overlap on workspace path: " + ov[0],
		}, true
	}
	return &TraceResult{
		ReadPaths:       reads,
		ReadDirs:        dirs,
		NegativeLookups: negs,
	}, true
}

func isUnmodeledLookupErrno(errName string) bool {
	switch errName {
	case "ENOTDIR", "EACCES", "EPERM", "ELOOP", "EEXIST", "ENAMETOOLONG":
		return true
	}
	return false
}

func isKnownToolchainHelperName(base string) bool {
	switch base {
	case "gcc", "gccgo", "clang", "clang++", "cc", "c++", "g++",
		"ld", "as", "ar", "nm", "objcopy", "pkg-config", "swig", "git":
		return true
	}
	return false
}

func isStandardSystemReadPath(clean string) bool {
	for _, prefix := range []string{
		"/usr/",
		"/lib/",
		"/lib64/",
		"/bin/",
		"/sbin/",
		"/proc/",
		"/sys/",
		"/dev/",
		"/run/systemd/",
		"/etc/ssl/",
		"/etc/ca-certificates/",
		"/etc/pki/",
		"/etc/ld.so.",
	} {
		if strings.HasPrefix(clean, prefix) {
			return true
		}
	}
	switch clean {
	case "/usr", "/lib", "/lib64", "/bin", "/sbin", "/proc", "/sys", "/dev",
		"/etc/localtime", "/etc/timezone", "/etc/nsswitch.conf",
		"/etc/hosts", "/etc/resolv.conf", "/etc/passwd", "/etc/group",
		"/etc/services", "/etc/protocols", "/etc/gai.conf", "/etc/mime.types",
		"/etc/os-release", "/etc/host.conf", "/etc/hostname":
		return true
	}
	return false
}

func resolveTracedPath(cwd, dirFDPath, rawPath string) string {
	if filepath.IsAbs(rawPath) {
		return filepath.Clean(rawPath)
	}
	if dirFDPath != "" {
		return filepath.Clean(filepath.Join(dirFDPath, rawPath))
	}
	return filepath.Clean(filepath.Join(cwd, rawPath))
}

func parseDirFDPathArgs(args string) (dirFDPath string, isATCWD bool, rawPath, rest string, ok bool) {
	comma := strings.IndexByte(args, ',')
	if comma < 0 {
		return "", false, "", "", false
	}
	first := strings.TrimSpace(args[:comma])
	if first != "AT_FDCWD" {
		if m := straceFDPathRe.FindStringSubmatch(first); m != nil {
			dirFDPath = filepath.Clean(m[1])
			isATCWD = strings.HasPrefix(first, "AT_FDCWD<")
		}
	}
	afterFirst := strings.TrimSpace(args[comma+1:])
	p, tail, found := consumeQuotedString(afterFirst)
	if !found {
		return "", false, "", "", false
	}
	return dirFDPath, isATCWD, p, tail, true
}

func extractQuotedArg(args string, idx int) (string, bool) {
	s := strings.TrimSpace(args)
	for i := 0; i <= idx; i++ {
		if i > 0 {
			c := strings.IndexByte(s, ',')
			if c < 0 {
				return "", false
			}
			s = strings.TrimSpace(s[c+1:])
		}
		if i == idx {
			p, _, ok := consumeQuotedString(s)
			return p, ok
		}
	}
	return "", false
}

func consumeQuotedString(s string) (val, rest string, ok bool) {
	if len(s) == 0 || s[0] != '"' {
		return "", "", false
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case '"', '\\':
				b.WriteByte(s[i])
			default:
				b.WriteByte(s[i])
			}
			continue
		}
		if c == '"' {
			return b.String(), s[i+1:], true
		}
		b.WriteByte(c)
	}
	return "", "", false
}

func sortedMapKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

package graph

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// actionKeyVersion is bumped whenever the canonical ActionKey wire encoding
// changes (Blood cache-key invariant: never silently change key framing).
const actionKeyVersion = "gs-action-v2"

const (
	tagAbsent  byte = 0x00
	tagPresent byte = 0x01
)

// TrackedBuildEnvVars is the closed drift-checked registry of ambient
// environment variables permitted to influence build/test ActionKeys across
// major language ecosystems (inspired by Blood's verdicts.blood env drift table).
// Any other host env variable is excluded from ActionKeys so ambient terminal
// state never poisons or fragments caches.
var TrackedBuildEnvVars = []string{
	"BLOOD_CPU",
	"CARGO_BUILD_TARGET",
	"CARGO_HOME",
	"CARGO_PROFILE",
	"CC",
	"CFLAGS",
	"CGO_CFLAGS",
	"CGO_CPPFLAGS",
	"CGO_CXXFLAGS",
	"CGO_ENABLED",
	"CGO_LDFLAGS",
	"CPATH",
	"CXX",
	"CXXFLAGS",
	"DEVELOPER_DIR",
	"DOTNET_CONFIGURATION",
	"DOTNET_ROOT",
	"GO386",
	"GOAMD64",
	"GOARCH",
	"GOARM",
	"GOARM64",
	"GODEBUG",
	"GOENV",
	"GOEXPERIMENT",
	"GOFLAGS",
	"GOLOONG64",
	"GOMIPS",
	"GOMIPS64",
	"GOMODCACHE",
	"GOOS",
	"GOPATH",
	"GOPPC64",
	"GORISCV64",
	"GOROOT",
	"GOTOOLCHAIN",
	"GOWASM",
	"GOWORK",
	"GRADLE_USER_HOME",
	"HOME",
	"JAVA_HOME",
	"LANG",
	"LC_ALL",
	"LC_CTYPE",
	"LDFLAGS",
	"LIBRARY_PATH",
	"LOGNAME",
	"MAVEN_OPTS",
	"NODE_ENV",
	"PATH",
	"PKG_CONFIG_PATH",
	"PYTHONHASHSEED",
	"RUSTFLAGS",
	"RUSTUP_HOME",
	"SDKROOT",
	"SHELL",
	"SSL_CERT_DIR",
	"SSL_CERT_FILE",
	"SWIFT_BUILD_CONFIGURATION",
	"TEMP",
	"TMP",
	"TMPDIR",
	"TZ",
	"USER",
	"VIRTUAL_ENV",
	"XDG_CONFIG_HOME",
	"XDG_DATA_HOME",
	"ZIG_OPTIMIZE",
}

var trackedBuildEnvSet = func() map[string]bool {
	m := make(map[string]bool, len(TrackedBuildEnvVars))
	for _, k := range TrackedBuildEnvVars {
		m[k] = true
	}
	return m
}()

// RuntimeHostEnvVars is the closed allowlist of pure cache-directory and OS
// runtime locator variables forwarded to isolated local actions without leaking
// arbitrary untracked ambient variables into cached builds/tests. Any variable
// that can alter build/test semantics (locale, include/library paths, SDK/TLS/
// JVM/cgo flags, HOME/PATH/SHELL/TMPDIR/USER/XDG config dirs, toolchain/module
// roots) belongs in TrackedBuildEnvVars above so it is always keyed in ActionKey.
var RuntimeHostEnvVars = []string{
	"APPDATA",
	"COMSPEC",
	"DOTNET_CLI_HOME",
	"GOCACHE",
	"LOCALAPPDATA",
	"NPM_CONFIG_CACHE",
	"NUGET_PACKAGES",
	"PIP_CACHE_DIR",
	"PNPM_HOME",
	"PROGRAMFILES",
	"PROGRAMFILES(X86)",
	"SYSTEMROOT",
	"UV_CACHE_DIR",
	"WINDIR",
	"XDG_CACHE_HOME",
	"YARN_CACHE_FOLDER",
}

var runtimeHostEnvSet = func() map[string]bool {
	m := make(map[string]bool, len(RuntimeHostEnvVars))
	for _, k := range RuntimeHostEnvVars {
		m[k] = true
	}
	return m
}()

// IsTrackedBuildEnvVar reports whether key is in TrackedBuildEnvVars.
func IsTrackedBuildEnvVar(key string) bool {
	return trackedBuildEnvSet[key]
}

// IsRuntimeHostEnvVar reports whether key is an allowlisted OS/toolchain locator variable.
func IsRuntimeHostEnvVar(key string) bool {
	return runtimeHostEnvSet[key]
}

// ParseEnviron parses a KEY=VALUE slice (such as os.Environ()) into a map.
func ParseEnviron(environ []string) map[string]string {
	out := make(map[string]string, len(environ))
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = v
		}
	}
	return out
}

// FilterTrackedBuildEnv returns a deterministic map containing only the
// allowlisted build-affecting environment variables from hostEnv (plus any
// explicit target-declared overrides).
func FilterTrackedBuildEnv(hostEnv map[string]string, targetEnv map[string]string) map[string]string {
	out := make(map[string]string, len(targetEnv)+4)
	for _, k := range TrackedBuildEnvVars {
		if v, ok := hostEnv[k]; ok && v != "" {
			out[k] = v
		}
	}
	for k, v := range targetEnv {
		if v == "" {
			delete(out, k)
		} else {
			out[k] = v
		}
	}
	return out
}

// FileDigest captures the canonical content digest and mode of one input or
// output file inside the workspace.
type FileDigest struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Mode   uint32 `json:"mode,omitempty"`
}

// DirDigest captures a sorted directory listing digest recorded by VFS tracing
// so adding or removing files in a watched directory invalidates cached actions.
type DirDigest struct {
	Dir         string `json:"dir"`
	EntriesHash string `json:"entries_hash"`
}

// ActionKeyInputs enumerates every deterministic input contributing to an
// ActionKey. Storing this alongside ActionResult enables exact `explain` diffs.
type ActionKeyInputs struct {
	Account                 string            `json:"account"`
	Target                  string            `json:"target"`
	Kind                    TargetKind        `json:"kind"`
	Platform                string            `json:"platform"`
	ToolchainDigest         string            `json:"toolchain_digest"`
	Command                 []string          `json:"command"`
	Env                     map[string]string `json:"env,omitempty"`
	ServiceDigests          map[string]string `json:"service_digests,omitempty"`
	InputFiles              []FileDigest      `json:"input_files,omitempty"`
	DepDigests              map[string]string `json:"dep_digests,omitempty"`
	ObservedReads           []FileDigest      `json:"observed_reads,omitempty"`
	ObservedReaddirs        []DirDigest       `json:"observed_readdirs,omitempty"`
	ObservedNegativeLookups []string          `json:"observed_negative_lookups,omitempty"`
	WorkspaceSnapshotDigest string            `json:"workspace_snapshot_digest,omitempty"`
	// PinnedDepsDigest binds the content digest of any resolved external
	// dependency tree (e.g. materialized resolved Go modules) mounted into an
	// isolated sandbox so mutating external module caches invalidates strictly.
	PinnedDepsDigest string `json:"pinned_deps_digest,omitempty"`
	// IsolationPolicy identifies the executing backend's isolation policy (e.g.
	// "linux-mount-sandbox-v4" vs "external-caller-declared") so distinct
	// isolation backends never cross-contaminate cached runtime actions.
	IsolationPolicy string `json:"isolation_policy,omitempty"`
	// EffectProfile optionally binds static capability/hermeticity posture.
	EffectProfile string `json:"effect_profile,omitempty"`
}

// ValidateActionKeyInputs checks Blood-inspired cache-key soundness invariants:
// full non-empty target/kind/command identity and no zero-digest sentinels.
func ValidateActionKeyInputs(in ActionKeyInputs) error {
	if strings.TrimSpace(in.Target) == "" {
		return fmt.Errorf("action key missing target address")
	}
	if strings.TrimSpace(string(in.Kind)) == "" {
		return fmt.Errorf("action key missing target kind")
	}
	for _, f := range in.InputFiles {
		if f.SHA256 == "" || isZeroDigestSentinel(f.SHA256) {
			return fmt.Errorf("action key contains zero/empty digest sentinel for %s", f.Path)
		}
	}
	for _, f := range in.ObservedReads {
		if f.SHA256 == "" || isZeroDigestSentinel(f.SHA256) {
			return fmt.Errorf("action key contains zero/empty observed read digest for %s", f.Path)
		}
	}
	return nil
}

func isZeroDigestSentinel(digest string) bool {
	trimmed := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(digest)), "sha256:")
	if len(trimmed) < 16 {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != '0' {
			return false
		}
	}
	return true
}

// ComputeActionKey computes the canonical full 256-bit SHA-256 ActionKey
// ("sha256:<hex>") using strict binary length-prefixed framing and explicit
// presence/variant tags (following Blood's cache-key soundness invariants:
// no raw concatenation, no ambiguous optional fields, order-honest commands,
// canonically sorted unordered sets/maps).
func ComputeActionKey(in ActionKeyInputs) string {
	h := sha256.New()
	var u64Buf [8]byte
	var u32Buf [4]byte

	writeU64 := func(v uint64) {
		binary.BigEndian.PutUint64(u64Buf[:], v)
		_, _ = h.Write(u64Buf[:])
	}
	writeU32 := func(v uint32) {
		binary.BigEndian.PutUint32(u32Buf[:], v)
		_, _ = h.Write(u32Buf[:])
	}
	writeBytes := func(b []byte) {
		writeU64(uint64(len(b)))
		_, _ = h.Write(b)
	}
	writeStr := func(tag, val string) {
		writeBytes([]byte(tag))
		if val == "" {
			_, _ = h.Write([]byte{tagAbsent})
			return
		}
		_, _ = h.Write([]byte{tagPresent})
		writeBytes([]byte(val))
	}
	writeMap := func(tag string, m map[string]string) {
		writeBytes([]byte(tag))
		if len(m) == 0 {
			_, _ = h.Write([]byte{tagAbsent})
			return
		}
		_, _ = h.Write([]byte{tagPresent})
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		writeU64(uint64(len(keys)))
		for _, k := range keys {
			writeBytes([]byte(k))
			writeBytes([]byte(m[k]))
		}
	}
	writeFiles := func(tag string, files []FileDigest) {
		writeBytes([]byte(tag))
		if len(files) == 0 {
			_, _ = h.Write([]byte{tagAbsent})
			return
		}
		_, _ = h.Write([]byte{tagPresent})
		sorted := make([]FileDigest, len(files))
		copy(sorted, files)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
		writeU64(uint64(len(sorted)))
		for _, f := range sorted {
			writeBytes([]byte(f.Path))
			writeBytes([]byte(f.SHA256))
			writeU32(f.Mode)
		}
	}

	writeStr("ver", actionKeyVersion)
	writeStr("acct", in.Account)
	writeStr("target", in.Target)
	writeStr("kind", string(in.Kind))
	writeStr("platform", in.Platform)
	writeStr("toolchain", in.ToolchainDigest)
	writeStr("effect", in.EffectProfile)

	// Command preserves exact argument order.
	writeBytes([]byte("cmd"))
	writeU64(uint64(len(in.Command)))
	for _, arg := range in.Command {
		writeBytes([]byte(arg))
	}

	writeMap("env", in.Env)
	writeMap("svc", in.ServiceDigests)
	writeFiles("in", in.InputFiles)
	writeMap("dep", in.DepDigests)
	writeFiles("obs_read", in.ObservedReads)

	writeBytes([]byte("obs_dir"))
	if len(in.ObservedReaddirs) == 0 {
		_, _ = h.Write([]byte{tagAbsent})
	} else {
		_, _ = h.Write([]byte{tagPresent})
		dirs := make([]DirDigest, len(in.ObservedReaddirs))
		copy(dirs, in.ObservedReaddirs)
		sort.Slice(dirs, func(i, j int) bool { return dirs[i].Dir < dirs[j].Dir })
		writeU64(uint64(len(dirs)))
		for _, d := range dirs {
			writeBytes([]byte(d.Dir))
			writeBytes([]byte(d.EntriesHash))
		}
	}

	writeBytes([]byte("obs_neg"))
	if len(in.ObservedNegativeLookups) == 0 {
		_, _ = h.Write([]byte{tagAbsent})
	} else {
		_, _ = h.Write([]byte{tagPresent})
		negs := append([]string(nil), in.ObservedNegativeLookups...)
		sort.Strings(negs)
		writeU64(uint64(len(negs)))
		for _, n := range negs {
			writeBytes([]byte(n))
		}
	}
	if in.WorkspaceSnapshotDigest != "" {
		writeStr("workspace_snapshot", in.WorkspaceSnapshotDigest)
	}
	if in.PinnedDepsDigest != "" {
		writeStr("pinned_deps", in.PinnedDepsDigest)
	}
	if in.IsolationPolicy != "" {
		writeStr("isolation_policy", in.IsolationPolicy)
	}

	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// ComputeTestCaseActionKey derives a strictly framed per-test-case cache key
// (Blood-style definition-level test caching) binding the target address,
// platform, toolchain, tracked env, upstream dependency digests, and the
// test's transitive reached-definition digest (from build/symgraph).
func ComputeTestCaseActionKey(target, platform, toolchainDigest, testName, reachDigest, effectHint string, env, depDigests map[string]string) string {
	return ComputeTestCaseActionKeyFromInputs(ActionKeyInputs{
		Target:          target,
		Platform:        platform,
		ToolchainDigest: toolchainDigest,
		Env:             env,
		DepDigests:      depDigests,
	}, nil, testName, reachDigest, effectHint)
}

// ComputeTestCaseActionKeyFromInputs derives a strictly framed per-test-case
// cache key that preserves the target's full execution context (command argv,
// non-code input files such as testdata/embeds/manifests, tracked env, service
// digests, upstream dep digests, and VFS observations) alongside the test's
// transitive reached-definition digest.
func ComputeTestCaseActionKeyFromInputs(base ActionKeyInputs, nonCodeInputs []FileDigest, testName, reachDigest, effectHint string) string {
	acct := "testcase"
	if base.Account != "" {
		acct = "testcase:" + base.Account
	}
	cmd := make([]string, 0, 3+len(base.Command))
	cmd = append(cmd, "testcase", testName, reachDigest)
	cmd = append(cmd, base.Command...)
	return ComputeActionKey(ActionKeyInputs{
		Account:                 acct,
		Target:                  base.Target + "#" + testName,
		Kind:                    KindTest,
		Platform:                base.Platform,
		ToolchainDigest:         base.ToolchainDigest,
		EffectProfile:           effectHint,
		Command:                 cmd,
		Env:                     base.Env,
		ServiceDigests:          base.ServiceDigests,
		InputFiles:              nonCodeInputs,
		DepDigests:              base.DepDigests,
		ObservedReads:           base.ObservedReads,
		ObservedReaddirs:        base.ObservedReaddirs,
		ObservedNegativeLookups: base.ObservedNegativeLookups,
		PinnedDepsDigest:        base.PinnedDepsDigest,
		IsolationPolicy:         base.IsolationPolicy,
	})
}

// workspacePathEnvVars lists tracked build environment variables that hold a
// single file path which may point inside the workspace checkout and must be
// translated to the canonical sandbox mount root (e.g. /workspace/go.work)
// identically for both action-key planning and sandboxed command execution.
var workspacePathEnvVars = []string{"GOWORK", "GOENV"}

// TranslateWorkspaceEnvPath rewrites val to its mountRoot-relative canonical
// slash path when val resolves inside workspaceRoot (matching both lexical and
// symlink-resolved roots, as well as workspace-relative paths). Special Go
// sentinels ("", "off", "auto") and paths outside workspaceRoot are returned
// unchanged.
func TranslateWorkspaceEnvPath(val, workspaceRoot, mountRoot string) string {
	if val == "" || strings.EqualFold(val, "off") || strings.EqualFold(val, "auto") {
		return val
	}
	if workspaceRoot == "" || mountRoot == "" {
		return val
	}
	mnt := "/" + strings.Trim(path.Clean(strings.ReplaceAll(mountRoot, "\\", "/")), "/")

	absWS, err := filepath.Abs(workspaceRoot)
	if err != nil {
		absWS = filepath.Clean(workspaceRoot)
	}
	realWS := absWS
	if r, rerr := filepath.EvalSymlinks(absWS); rerr == nil {
		realWS = filepath.Clean(r)
	}

	candidates := make([]string, 0, 3)
	if filepath.IsAbs(val) {
		cleanVal := filepath.Clean(val)
		candidates = append(candidates, cleanVal)
		if r, rerr := filepath.EvalSymlinks(cleanVal); rerr == nil {
			candidates = append(candidates, filepath.Clean(r))
		} else if rd, derr := filepath.EvalSymlinks(filepath.Dir(cleanVal)); derr == nil {
			candidates = append(candidates, filepath.Join(filepath.Clean(rd), filepath.Base(cleanVal)))
		}
	} else {
		cleanRel := filepath.Clean(filepath.Join(absWS, val))
		candidates = append(candidates, cleanRel)
	}

	roots := []string{absWS}
	if realWS != absWS {
		roots = append(roots, realWS)
	}
	for _, root := range roots {
		for _, cand := range candidates {
			rel, rerr := filepath.Rel(root, cand)
			if rerr != nil || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
			relSlash := filepath.ToSlash(rel)
			if relSlash == "." || relSlash == "" {
				return mnt
			}
			return path.Join(mnt, relSlash)
		}
	}
	return val
}

// TranslateAbsWorkspacePath rewrites val to its mountRoot-relative canonical
// slash path ONLY when val is an absolute path resolving inside workspaceRoot.
// Relative paths, empty strings, special sentinels ("off", "auto"), and paths
// outside workspaceRoot are returned unchanged so cwd-relative flag values and
// overlay Replace entries preserve their exact host-relative semantics inside
// /workspace/<relWorkDir>. Exact path bytes (including leading or trailing
// spaces) are preserved verbatim.
func TranslateAbsWorkspacePath(val, workspaceRoot, mountRoot string) string {
	if val == "" || !filepath.IsAbs(val) {
		return val
	}
	return TranslateWorkspaceEnvPath(val, workspaceRoot, mountRoot)
}

func isGoSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// SplitGoFlags splits a GOFLAGS string into fields using Go's exact
// cmd/internal/quoted.Split rules: quotes (' or ") are recognized ONLY at the
// start of a field, and there is no backslash unescaping inside quoted or
// unquoted fields (so apostrophes and backslashes inside filenames such as
// `-overlay=/ws/owner's.json` or `"-overlay=/ws/a\b's.json"` are preserved
// verbatim).
func SplitGoFlags(s string) ([]string, error) {
	var f []string
	for len(s) > 0 {
		for len(s) > 0 && isGoSpaceByte(s[0]) {
			s = s[1:]
		}
		if len(s) == 0 {
			break
		}
		if s[0] == '"' || s[0] == '\'' {
			quote := s[0]
			s = s[1:]
			i := 0
			for i < len(s) && s[i] != quote {
				i++
			}
			if i >= len(s) {
				return nil, fmt.Errorf("unterminated %c string in GOFLAGS", quote)
			}
			f = append(f, s[:i])
			s = s[i+1:]
			continue
		}
		i := 0
		for i < len(s) && !isGoSpaceByte(s[i]) {
			i++
		}
		f = append(f, s[:i])
		s = s[i:]
	}
	return f, nil
}

// JoinGoFlags serializes a slice of Go flag tokens into a GOFLAGS string using
// Go's exact cmd/internal/quoted.Join rules (no backslash escaping; non-empty
// tokens with no ASCII whitespace that do not start with a quote are emitted
// verbatim, preserving mid-token apostrophes/quotes/backslashes identically).
func JoinGoFlags(args []string) (string, error) {
	var buf []byte
	for i, arg := range args {
		if i > 0 {
			buf = append(buf, ' ')
		}
		var sawSpace, sawSingleQuote, sawDoubleQuote bool
		for j := 0; j < len(arg); j++ {
			switch {
			case isGoSpaceByte(arg[j]):
				sawSpace = true
			case arg[j] == '\'':
				sawSingleQuote = true
			case arg[j] == '"':
				sawDoubleQuote = true
			}
		}
		switch {
		case len(arg) > 0 && !sawSpace && arg[0] != '\'' && arg[0] != '"':
			buf = append(buf, arg...)
		case !sawSingleQuote:
			buf = append(buf, '\'')
			buf = append(buf, arg...)
			buf = append(buf, '\'')
		case !sawDoubleQuote:
			buf = append(buf, '"')
			buf = append(buf, arg...)
			buf = append(buf, '"')
		default:
			return "", fmt.Errorf("argument %q contains both single and double quotes and cannot be quoted for GOFLAGS", arg)
		}
	}
	return string(buf), nil
}

func isPathBearingGoFlag(name string) bool {
	switch name {
	case "modfile", "overlay", "pkgdir", "pgo":
		return true
	default:
		return false
	}
}

// TranslateGoFlagsForMount rewrites absolute workspace-local paths in
// path-bearing GOFLAGS entries (-modfile, -overlay, -pkgdir, -pgo) from host
// checkout paths under workspaceRoot to their canonical mountRoot equivalents
// (e.g. /workspace/alt.mod, /workspace/owner's.json). If goflags has invalid
// quoting or cannot be re-serialized cleanly, goflags is returned unchanged so
// native `go` reports the exact parse error.
func TranslateGoFlagsForMount(goflags, workspaceRoot, mountRoot string) string {
	if strings.TrimSpace(goflags) == "" || workspaceRoot == "" || mountRoot == "" {
		return goflags
	}
	tokens, err := SplitGoFlags(goflags)
	if err != nil || len(tokens) == 0 {
		return goflags
	}
	changed := false
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if !strings.HasPrefix(tok, "-") {
			continue
		}
		dashes := "-"
		rest := tok[1:]
		if strings.HasPrefix(rest, "-") {
			dashes = "--"
			rest = rest[1:]
		}
		name, val, hasEq := strings.Cut(rest, "=")
		if !isPathBearingGoFlag(name) {
			continue
		}
		if hasEq {
			if name == "pgo" && (strings.EqualFold(val, "auto") || strings.EqualFold(val, "off")) {
				continue
			}
			newVal := TranslateAbsWorkspacePath(val, workspaceRoot, mountRoot)
			if newVal != val {
				tokens[i] = dashes + name + "=" + newVal
				changed = true
			}
		} else if i+1 < len(tokens) {
			nextVal := tokens[i+1]
			if name == "pgo" && (strings.EqualFold(nextVal, "auto") || strings.EqualFold(nextVal, "off")) {
				i++
				continue
			}
			newVal := TranslateAbsWorkspacePath(nextVal, workspaceRoot, mountRoot)
			if newVal != nextVal {
				tokens[i+1] = newVal
				changed = true
			}
			i++
		}
	}
	if !changed {
		return goflags
	}
	joined, jerr := JoinGoFlags(tokens)
	if jerr != nil {
		return goflags
	}
	return joined
}

// ExtractGoFlagValue returns the last value supplied for flagName (e.g.
// "overlay" or "modfile") inside a GOFLAGS string parsed with SplitGoFlags.
func ExtractGoFlagValue(goflags, flagName string) (string, bool) {
	tokens, err := SplitGoFlags(goflags)
	if err != nil {
		return "", false
	}
	found := false
	val := ""
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if !strings.HasPrefix(tok, "-") {
			continue
		}
		rest := strings.TrimLeft(tok, "-")
		name, eqVal, hasEq := strings.Cut(rest, "=")
		if name != flagName {
			continue
		}
		if hasEq {
			val = eqVal
			found = true
		} else if i+1 < len(tokens) {
			val = tokens[i+1]
			found = true
			i++
		}
	}
	return val, found
}

// ReplaceGoFlagValue replaces every occurrence of flagName in goflags with
// newVal using Go's exact quoted tokenization and serialization.
func ReplaceGoFlagValue(goflags, flagName, newVal string) string {
	tokens, err := SplitGoFlags(goflags)
	if err != nil || len(tokens) == 0 {
		return goflags
	}
	changed := false
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if !strings.HasPrefix(tok, "-") {
			continue
		}
		dashes := "-"
		rest := tok[1:]
		if strings.HasPrefix(rest, "-") {
			dashes = "--"
			rest = rest[1:]
		}
		name, _, hasEq := strings.Cut(rest, "=")
		if name != flagName {
			continue
		}
		if hasEq {
			tokens[i] = dashes + name + "=" + newVal
			changed = true
		} else if i+1 < len(tokens) {
			tokens[i+1] = newVal
			changed = true
			i++
		}
	}
	if !changed {
		return goflags
	}
	joined, jerr := JoinGoFlags(tokens)
	if jerr != nil {
		return goflags
	}
	return joined
}

func isGoBoolFlagFalse(val string) bool {
	switch val {
	case "0", "f", "F", "false", "FALSE", "False":
		return true
	default:
		return false
	}
}

// StripGoTestFilterFlags removes Go test-subset selection flags (-run, -skip,
// -short, -fuzz, -list, and their -test.* / --* variants) from a GOFLAGS string
// using Go's exact cmd/internal/quoted tokenization/serialization so quotes,
// apostrophes, backslashes, and trailing spaces in remaining flags are
// preserved verbatim.
func StripGoTestFilterFlags(goflags string) (cleaned string, stripped []string) {
	tokens, err := SplitGoFlags(goflags)
	if err != nil {
		// Preserve malformed GOFLAGS verbatim so native `go` reports the error.
		return goflags, nil
	}
	if len(tokens) == 0 {
		return "", nil
	}
	isValueFilterName := func(name string) bool {
		switch name {
		case "run", "skip", "fuzz", "list", "test.run", "test.skip", "test.fuzz", "test.list":
			return true
		}
		return false
	}
	isBoolFilterName := func(name string) bool {
		switch name {
		case "short", "test.short":
			return true
		}
		return false
	}
	var kept []string
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if !strings.HasPrefix(tok, "-") {
			kept = append(kept, tok)
			continue
		}
		trimmed := strings.TrimLeft(tok, "-")
		if name, _, hasEq := strings.Cut(trimmed, "="); hasEq {
			if isValueFilterName(name) || isBoolFilterName(name) {
				stripped = append(stripped, tok)
				continue
			}
			kept = append(kept, tok)
			continue
		}
		if isBoolFilterName(trimmed) {
			stripped = append(stripped, tok)
			continue
		}
		if isValueFilterName(trimmed) {
			stripped = append(stripped, tok)
			if i+1 < len(tokens) {
				i++
				stripped = append(stripped, tokens[i])
			}
			continue
		}
		kept = append(kept, tok)
	}
	if len(stripped) == 0 {
		return goflags, nil
	}
	joined, jerr := JoinGoFlags(kept)
	if jerr != nil {
		return goflags, stripped
	}
	return joined, stripped
}

// FindExecutionSuppressingGoFlags returns any Go flags in goflags that suppress
// compilation/execution or interpose an arbitrary command runner (-n, -c,
// -exec, -toolexec) so strict verification can reject them fail-closed.
func FindExecutionSuppressingGoFlags(goflags string) []string {
	tokens, err := SplitGoFlags(goflags)
	if err != nil || len(tokens) == 0 {
		return nil
	}
	var found []string
	seen := make(map[string]bool)
	record := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			found = append(found, s)
		}
	}
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if !strings.HasPrefix(tok, "-") {
			continue
		}
		trimmed := strings.TrimLeft(tok, "-")
		name, val, hasEq := strings.Cut(trimmed, "=")
		switch name {
		case "n", "c":
			if !hasEq || !isGoBoolFlagFalse(val) {
				record(tok)
			}
		case "exec", "toolexec":
			if hasEq {
				if val != "" {
					record(tok)
				}
			} else if i+1 < len(tokens) {
				if tokens[i+1] != "" {
					record(tok + "=" + tokens[i+1])
				}
				i++
			} else {
				record(tok)
			}
		}
	}
	sort.Strings(found)
	return found
}

// HasGoTrimpathFlag reports whether goflags enables -trimpath.
func HasGoTrimpathFlag(goflags string) bool {
	tokens, err := SplitGoFlags(goflags)
	if err != nil || len(tokens) == 0 {
		return false
	}
	enabled := false
	for _, tok := range tokens {
		if !strings.HasPrefix(tok, "-") {
			continue
		}
		trimmed := strings.TrimLeft(tok, "-")
		name, val, hasEq := strings.Cut(trimmed, "=")
		if name != "trimpath" {
			continue
		}
		if !hasEq {
			enabled = true
		} else {
			enabled = !isGoBoolFlagFalse(val)
		}
	}
	return enabled
}

// CanonicalizeEnvForMount returns a copy of env with workspace-local path
// variables (GOWORK, GOENV) and path-bearing GOFLAGS (-modfile, -overlay,
// -pkgdir, -pgo) rewritten from host checkout paths under workspaceRoot to
// their canonical mountRoot paths (e.g. /workspace/go.work).
func CanonicalizeEnvForMount(env map[string]string, workspaceRoot, mountRoot string) map[string]string {
	if len(env) == 0 || workspaceRoot == "" || mountRoot == "" {
		return env
	}
	out := make(map[string]string, len(env))
	for k, v := range env {
		out[k] = v
	}
	for _, k := range workspacePathEnvVars {
		if v, ok := out[k]; ok {
			out[k] = TranslateWorkspaceEnvPath(v, workspaceRoot, mountRoot)
		}
	}
	if v, ok := out["GOFLAGS"]; ok {
		out["GOFLAGS"] = TranslateGoFlagsForMount(v, workspaceRoot, mountRoot)
	}
	return out
}

// CombineTransitiveExportHash folds a target's own export surface hash with
// the effective export surface hashes of its direct compile dependencies so
// transitive type changes in A -> B -> C invalidate A even when B's own syntax
// is unchanged. Leaf targets (empty depExports) return ownExport unchanged.
func CombineTransitiveExportHash(ownExport string, depExports map[string]string) string {
	if ownExport == "" {
		return ""
	}
	if len(depExports) == 0 {
		return ownExport
	}
	keys := make([]string, 0, len(depExports))
	for k := range depExports {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	h := sha256.New()
	var u64Buf [8]byte
	writeBytes := func(b []byte) {
		binary.BigEndian.PutUint64(u64Buf[:], uint64(len(b)))
		_, _ = h.Write(u64Buf[:])
		_, _ = h.Write(b)
	}
	writeBytes([]byte("gs-transitive-export-v1"))
	writeBytes([]byte(ownExport))
	binary.BigEndian.PutUint64(u64Buf[:], uint64(len(keys)))
	_, _ = h.Write(u64Buf[:])
	for _, k := range keys {
		writeBytes([]byte(k))
		writeBytes([]byte(depExports[k]))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// ComputeDirEntriesHash deterministically hashes a directory's child names and
// file types (e.g. "f:foo.go", "d:sub") for VFS readdir soundness.
func ComputeDirEntriesHash(entries []string) string {
	sorted := append([]string(nil), entries...)
	sort.Strings(sorted)
	h := sha256.New()
	var u64Buf [8]byte
	_, _ = h.Write([]byte("gs-dir-v2"))
	binary.BigEndian.PutUint64(u64Buf[:], uint64(len(sorted)))
	_, _ = h.Write(u64Buf[:])
	for _, e := range sorted {
		binary.BigEndian.PutUint64(u64Buf[:], uint64(len(e)))
		_, _ = h.Write(u64Buf[:])
		_, _ = h.Write([]byte(e))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// InputDiff describes a single difference between two ActionKeyInputs that
// caused a cache miss (surfaced by `gs build explain --diff-inputs`).
type InputDiff struct {
	Category string `json:"category"` // toolchain | command | env | input_file | dep | observed_read | observed_readdir | negative_lookup | service | platform | effect
	Key      string `json:"key"`
	OldValue string `json:"old_value,omitempty"`
	NewValue string `json:"new_value,omitempty"`
}

// DiffActionKeyInputs compares previous and current ActionKeyInputs and returns
// a deterministic list of differences explaining why an ActionKey changed.
func DiffActionKeyInputs(prev, curr ActionKeyInputs) []InputDiff {
	var diffs []InputDiff
	if prev.Platform != curr.Platform {
		diffs = append(diffs, InputDiff{Category: "platform", Key: "platform", OldValue: prev.Platform, NewValue: curr.Platform})
	}
	if prev.ToolchainDigest != curr.ToolchainDigest {
		diffs = append(diffs, InputDiff{Category: "toolchain", Key: "toolchain_digest", OldValue: prev.ToolchainDigest, NewValue: curr.ToolchainDigest})
	}
	if prev.EffectProfile != curr.EffectProfile {
		diffs = append(diffs, InputDiff{Category: "effect", Key: "effect_profile", OldValue: prev.EffectProfile, NewValue: curr.EffectProfile})
	}
	if prev.WorkspaceSnapshotDigest != curr.WorkspaceSnapshotDigest {
		diffs = append(diffs, InputDiff{Category: "workspace_snapshot", Key: "workspace_snapshot_digest", OldValue: prev.WorkspaceSnapshotDigest, NewValue: curr.WorkspaceSnapshotDigest})
	}
	if fmt.Sprintf("%q", prev.Command) != fmt.Sprintf("%q", curr.Command) {
		diffs = append(diffs, InputDiff{Category: "command", Key: "argv", OldValue: fmt.Sprintf("%q", prev.Command), NewValue: fmt.Sprintf("%q", curr.Command)})
	}
	diffMap := func(cat string, a, b map[string]string) {
		keys := map[string]struct{}{}
		for k := range a {
			keys[k] = struct{}{}
		}
		for k := range b {
			keys[k] = struct{}{}
		}
		sorted := make([]string, 0, len(keys))
		for k := range keys {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		for _, k := range sorted {
			if a[k] != b[k] {
				diffs = append(diffs, InputDiff{Category: cat, Key: k, OldValue: a[k], NewValue: b[k]})
			}
		}
	}
	diffFiles := func(cat string, a, b []FileDigest) {
		am := make(map[string]string, len(a))
		bm := make(map[string]string, len(b))
		for _, f := range a {
			am[f.Path] = fmt.Sprintf("%s#%o", f.SHA256, f.Mode)
		}
		for _, f := range b {
			bm[f.Path] = fmt.Sprintf("%s#%o", f.SHA256, f.Mode)
		}
		diffMap(cat, am, bm)
	}
	diffMap("env", prev.Env, curr.Env)
	diffMap("service", prev.ServiceDigests, curr.ServiceDigests)
	diffFiles("input_file", prev.InputFiles, curr.InputFiles)
	diffMap("dep", prev.DepDigests, curr.DepDigests)
	diffFiles("observed_read", prev.ObservedReads, curr.ObservedReads)

	prevDirs := make(map[string]string, len(prev.ObservedReaddirs))
	currDirs := make(map[string]string, len(curr.ObservedReaddirs))
	for _, d := range prev.ObservedReaddirs {
		prevDirs[d.Dir] = d.EntriesHash
	}
	for _, d := range curr.ObservedReaddirs {
		currDirs[d.Dir] = d.EntriesHash
	}
	diffMap("observed_readdir", prevDirs, currDirs)

	prevNeg := make(map[string]string, len(prev.ObservedNegativeLookups))
	currNeg := make(map[string]string, len(curr.ObservedNegativeLookups))
	for _, n := range prev.ObservedNegativeLookups {
		prevNeg[n] = "absent"
	}
	for _, n := range curr.ObservedNegativeLookups {
		currNeg[n] = "absent"
	}
	diffMap("negative_lookup", prevNeg, currNeg)
	return diffs
}

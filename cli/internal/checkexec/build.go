package checkexec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
)

const (
	builtImageRepoPrefix = "gitslice-ci/build-"
	builtImageFamilyKey  = "io.gitslice.ci.family"
	// keptBuiltImages is how many images of one Dockerfile a daemon keeps.
	// The newest serves current changesets; the one before it serves
	// changesets that have not picked up a dependency change yet.
	keptBuiltImages = 2
	// keptTotalBuiltImages caps built CI images across all families on a
	// runner so retired families (e.g. after moving a Dockerfile or context
	// directory) do not accumulate indefinitely.
	keptTotalBuiltImages = 6
	// BuilderCacheMaxEnv overrides the Docker BuildKit cache byte cap
	// (e.g. "4g", "2048m", or "off"/"0" to disable).
	BuilderCacheMaxEnv = "GITSLICE_CHECK_BUILDER_CACHE_MAX"
	// defaultBuilderCacheMaxBytes caps Docker's BuildKit build cache so
	// repeated dependency/Dockerfile rebuilds do not consume tens of GB.
	defaultBuilderCacheMaxBytes int64 = 4 << 30
)

// builtImage is the image a check's build resolves to.
type builtImage struct {
	Tag            string
	Family         string
	DockerfileHash string   // "sha256:<hex>" of the Dockerfile contents
	files          []string // context-relative files the build reads, sorted
	dockerfile     string   // context-relative
	root           string   // canonical build context on disk
}

// resolveBuiltImage hashes the Dockerfile and inputs of a build in the
// materialized tree while confining every read and symlink inside the context
// directory via os.OpenRoot.
func resolveBuiltImage(workspaceRoot, scope string, b *workflowspec.ImageBuild) (builtImage, error) {
	if b == nil {
		return builtImage{}, fmt.Errorf("image build spec is nil")
	}
	contextRoot, err := workspaceDir(workspaceRoot, b.ContextDir)
	if err != nil {
		return builtImage{}, err
	}
	dockerfileRel, err := cleanContextRel(b.Dockerfile, false)
	if err != nil {
		return builtImage{}, err
	}

	srcRoot, err := os.OpenRoot(contextRoot)
	if err != nil {
		return builtImage{}, fmt.Errorf("open build context: %w", err)
	}
	defer srcRoot.Close()

	// Verify the Dockerfile itself exists inside contextRoot and resolves to a regular file.
	if err := ensureRealDirParents(srcRoot, dockerfileRel); err != nil {
		return builtImage{}, err
	}
	dfStat, err := srcRoot.Stat(filepath.FromSlash(dockerfileRel))
	if errors.Is(err, fs.ErrNotExist) {
		return builtImage{}, fmt.Errorf("build input %s is not in the tree", path.Join(logicalPathRel(b.ContextDir), dockerfileRel))
	}
	if err != nil {
		return builtImage{}, fmt.Errorf("dockerfile %s escapes build context: %w", dockerfileRel, err)
	}
	if !dfStat.Mode().IsRegular() {
		return builtImage{}, fmt.Errorf("dockerfile %s must be a regular file", dockerfileRel)
	}

	seen := map[string]struct{}{}
	var files []string
	addFile := func(rel string) {
		if _, ok := seen[rel]; !ok {
			seen[rel] = struct{}{}
			files = append(files, rel)
		}
	}

	inputs := make([]string, 0, 1+len(b.Inputs))
	inputs = append(inputs, dockerfileRel)
	for _, rawInput := range b.Inputs {
		cleaned, err := cleanContextRel(rawInput, true)
		if err != nil {
			return builtImage{}, err
		}
		inputs = append(inputs, cleaned)
	}

	for _, rel := range inputs {
		if rel != "." {
			if err := ensureRealDirParents(srcRoot, rel); err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return builtImage{}, fmt.Errorf("build input %s is not in the tree", path.Join(logicalPathRel(b.ContextDir), rel))
				}
				return builtImage{}, err
			}
		}
		info, err := srcRoot.Lstat(filepath.FromSlash(rel))
		if errors.Is(err, fs.ErrNotExist) {
			return builtImage{}, fmt.Errorf("build input %s is not in the tree", path.Join(logicalPathRel(b.ContextDir), rel))
		}
		if err != nil {
			return builtImage{}, err
		}

		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			if _, err := validateConfinedSymlink(srcRoot, contextRoot, rel); err != nil {
				return builtImage{}, err
			}
			addFile(rel)
		case info.IsDir():
			err = fs.WalkDir(srcRoot.FS(), rel, func(walkPath string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if d.IsDir() {
					return nil
				}
				if d.Type()&fs.ModeSymlink != 0 {
					if _, err := validateConfinedSymlink(srcRoot, contextRoot, walkPath); err != nil {
						return err
					}
					addFile(walkPath)
					return nil
				}
				if !d.Type().IsRegular() {
					return fmt.Errorf("build input %s has unsupported file mode", walkPath)
				}
				addFile(walkPath)
				return nil
			})
			if err != nil {
				return builtImage{}, err
			}
		case info.Mode().IsRegular():
			addFile(rel)
		default:
			return builtImage{}, fmt.Errorf("build input %s has unsupported file mode", rel)
		}
	}
	sort.Strings(files)

	h := sha256.New()
	fmt.Fprintf(h, "gitslice-ci build v1\ndockerfile %s\n", dockerfileRel)
	dockerfileHash := ""
	for _, rel := range files {
		sum, mode, err := hashContextEntry(srcRoot, contextRoot, rel)
		if err != nil {
			return builtImage{}, err
		}
		if rel == dockerfileRel {
			dockerfileHash = "sha256:" + sum
		}
		fmt.Fprintf(h, "%s %s %s\n", mode, sum, rel)
	}
	key := hex.EncodeToString(h.Sum(nil))[:24]
	family := builtImageFamily(scope, b.ContextDir, dockerfileRel)
	return builtImage{
		Tag:            builtImageRepoPrefix + family + ":" + key,
		Family:         family,
		DockerfileHash: dockerfileHash,
		files:          files,
		dockerfile:     dockerfileRel,
		root:           contextRoot,
	}, nil
}

func cleanContextRel(raw string, allowDot bool) (string, error) {
	if strings.ContainsAny(raw, "\r\n\x00") {
		return "", fmt.Errorf("build path %q contains control characters", raw)
	}
	normalized := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	if normalized == "" {
		return "", fmt.Errorf("build path is empty")
	}
	if strings.HasPrefix(normalized, "/") {
		return "", fmt.Errorf("build path %q must be relative to build context", raw)
	}
	for _, seg := range strings.Split(normalized, "/") {
		if seg == ".." {
			return "", fmt.Errorf("build path %q escapes build context", raw)
		}
	}
	cleaned := path.Clean(normalized)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("build path %q escapes build context", raw)
	}
	if cleaned == "." && !allowDot {
		return "", fmt.Errorf("build path %q must name a file", raw)
	}
	return cleaned, nil
}

// ensureRealDirParents guarantees no ancestor directory of rel inside root is a
// symlink, preventing both symlink-traversal reads and symlink-directory overwrites.
func ensureRealDirParents(root *os.Root, rel string) error {
	dir := path.Dir(rel)
	if dir == "." || dir == "/" || dir == "" {
		return nil
	}
	parts := strings.Split(dir, "/")
	var cur string
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur = cur + "/" + part
		}
		info, err := root.Lstat(filepath.FromSlash(cur))
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("build input %s traverses symlink directory %s", rel, cur)
		}
		if !info.IsDir() {
			return fmt.Errorf("build input %s parent %s is not a directory", rel, cur)
		}
	}
	return nil
}

// validateConfinedSymlink ensures a symlink at rel (whose parent directories
// inside canonicalRoot are already verified real directories) uses a relative
// target that remains strictly within root.
func validateConfinedSymlink(root *os.Root, canonicalRoot, rel string) (string, error) {
	if err := ensureRealDirParents(root, rel); err != nil {
		return "", err
	}
	linkTarget, err := os.Readlink(filepath.Join(canonicalRoot, filepath.FromSlash(rel)))
	if err != nil {
		return "", err
	}
	if linkTarget == "" || strings.ContainsAny(linkTarget, "\r\n\x00") {
		return "", fmt.Errorf("symlink %s has invalid target", rel)
	}
	slashTarget := strings.ReplaceAll(linkTarget, "\\", "/")
	if filepath.IsAbs(linkTarget) || strings.HasPrefix(slashTarget, "/") {
		return "", fmt.Errorf("symlink %s has absolute target %q outside build context", rel, linkTarget)
	}
	resolved := path.Clean(path.Join(path.Dir(rel), slashTarget))
	if resolved == ".." || strings.HasPrefix(resolved, "../") {
		return "", fmt.Errorf("symlink %s target %q escapes build context", rel, linkTarget)
	}
	// Ask os.Root.Stat to resolve any multi-hop symlink chain within root.
	if _, statErr := root.Stat(filepath.FromSlash(rel)); statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return "", fmt.Errorf("symlink %s escapes build context: %w", rel, statErr)
	}
	return linkTarget, nil
}

// builtImageFamily groups the images built from one Dockerfile of one
// slice; a daemon keeps only the newest few of each.
func builtImageFamily(scope, contextDir, dockerfile string) string {
	sum := sha256.Sum256([]byte(scope + "\x00" + logicalPathRel(contextDir) + "\x00" + path.Clean(dockerfile)))
	return hex.EncodeToString(sum[:])[:16]
}

func hashContextEntry(srcRoot *os.Root, canonicalRoot, rel string) (string, string, error) {
	osRel := filepath.FromSlash(rel)
	info, err := srcRoot.Lstat(osRel)
	if err != nil {
		return "", "", err
	}
	h := sha256.New()
	mode := "file"
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := validateConfinedSymlink(srcRoot, canonicalRoot, rel)
		if err != nil {
			return "", "", err
		}
		mode = "link"
		_, _ = io.WriteString(h, target)
	case info.Mode().IsRegular():
		if info.Mode()&0o111 != 0 {
			mode = "exec"
		}
		f, err := srcRoot.Open(osRel)
		if err != nil {
			return "", "", err
		}
		defer f.Close()
		if _, err := io.Copy(h, f); err != nil {
			return "", "", err
		}
	default:
		return "", "", fmt.Errorf("build input %s has unsupported file mode", rel)
	}
	return hex.EncodeToString(h.Sum(nil)), mode, nil
}

func copyContext(srcDir, dstDir string, files []string) error {
	realSrc, err := filepath.EvalSymlinks(srcDir)
	if err != nil {
		return fmt.Errorf("resolve build source root: %w", err)
	}
	realDst, err := filepath.EvalSymlinks(dstDir)
	if err != nil {
		return fmt.Errorf("resolve build destination root: %w", err)
	}
	srcRoot, err := os.OpenRoot(realSrc)
	if err != nil {
		return fmt.Errorf("open build source root: %w", err)
	}
	defer srcRoot.Close()
	dstRoot, err := os.OpenRoot(realDst)
	if err != nil {
		return fmt.Errorf("open build destination root: %w", err)
	}
	defer dstRoot.Close()

	for _, rel := range files {
		if err := copyContextEntry(srcRoot, realSrc, dstRoot, realDst, rel); err != nil {
			return fmt.Errorf("copy build input %s: %w", rel, err)
		}
	}
	return nil
}

func copyContextEntry(srcRoot *os.Root, realSrc string, dstRoot *os.Root, realDst, rel string) error {
	cleaned, err := cleanContextRel(rel, false)
	if err != nil {
		return err
	}
	if err := ensureRealDirParents(srcRoot, cleaned); err != nil {
		return err
	}
	if err := mkdirAllRealInRoot(dstRoot, path.Dir(cleaned)); err != nil {
		return err
	}

	osRel := filepath.FromSlash(cleaned)
	info, err := srcRoot.Lstat(osRel)
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		target, err := validateConfinedSymlink(srcRoot, realSrc, cleaned)
		if err != nil {
			return err
		}
		if _, err := dstRoot.Lstat(osRel); err == nil {
			return fmt.Errorf("destination %s already exists", cleaned)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return os.Symlink(target, filepath.Join(realDst, osRel))
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("unsupported file mode for %s", cleaned)
	}

	in, err := srcRoot.Open(osRel)
	if err != nil {
		return err
	}
	defer in.Close()
	inInfo, err := in.Stat()
	if err != nil {
		return err
	}
	if !inInfo.Mode().IsRegular() {
		return fmt.Errorf("source %s is not a regular file", cleaned)
	}

	out, err := dstRoot.OpenFile(osRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func mkdirAllRealInRoot(root *os.Root, relDir string) error {
	if relDir == "." || relDir == "/" || relDir == "" {
		return nil
	}
	parts := strings.Split(relDir, "/")
	var cur string
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur = cur + "/" + part
		}
		osRel := filepath.FromSlash(cur)
		info, err := root.Lstat(osRel)
		if errors.Is(err, fs.ErrNotExist) {
			if mkErr := root.Mkdir(osRel, 0o755); mkErr != nil {
				return mkErr
			}
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("build destination path %s is not a real directory", cur)
		}
	}
	return nil
}

// pruneBuiltImages removes all but the newest images built from one
// Dockerfile, enforces the global built-image cap across retired families,
// and bounds Docker's BuildKit cache so a daemon's disk does not fill across
// dependency changes. An image a running check still uses stays, and
// protectedRef (the image just built) is never removed even if BuildKit
// preserved an older layer creation timestamp.
func pruneBuiltImages(rt RuntimeInfo, family, protectedRef string) {
	if rt.IsAppleContainer() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	lsCmd := exec.CommandContext(ctx, rt.Path, "image", "ls",
		"--filter", "label="+builtImageFamilyKey+"="+family,
		"--format", "{{.CreatedAt}}\t{{.Repository}}:{{.Tag}}")
	lsCmd.Env = containerClientEnv()
	if out, err := outputRuntimeCmd(lsCmd); err == nil {
		pruneImageListingProtecting(ctx, rt.Path, string(out), keptBuiltImages, protectedRef)
	}
	pruneAllBuiltImagesProtecting(ctx, rt, keptTotalBuiltImages, protectedRef)
	PruneBuilderCache(ctx, rt)
}

// pruneAllBuiltImages enforces a global cap across every built CI image
// family on this runtime so images from retired context paths or scopes are
// eventually reclaimed.
func pruneAllBuiltImages(ctx context.Context, rt RuntimeInfo, keep int) int {
	return pruneAllBuiltImagesProtecting(ctx, rt, keep, "")
}

func pruneAllBuiltImagesProtecting(ctx context.Context, rt RuntimeInfo, keep int, protectedRef string) int {
	if strings.TrimSpace(rt.Path) == "" || keep < 0 || rt.IsAppleContainer() {
		return 0
	}
	lsCmd := exec.CommandContext(ctx, rt.Path, "image", "ls",
		"--filter", "label="+builtImageFamilyKey,
		"--format", "{{.CreatedAt}}\t{{.Repository}}:{{.Tag}}")
	lsCmd.Env = containerClientEnv()
	out, err := outputRuntimeCmd(lsCmd)
	if err != nil {
		return 0
	}
	return pruneImageListingProtecting(ctx, rt.Path, string(out), keep, protectedRef)
}

const (
	// AgentSandboxImageLabelKey tags cached agent sandbox images built for a harness.
	AgentSandboxImageLabelKey        = "io.gitslice.agent.sandbox"
	agentSandboxImageRepoPrefix      = "gitslice-agent-sandbox/"
	keptAgentSandboxImagesPerHarness = 2
	keptTotalAgentSandboxImages      = 6
)

// PruneAgentSandboxImages bounds cached gitslice-agent-sandbox/<harness>:<hash>
// images per harness and globally across all harnesses while protecting
// protectedRef (the image just built).
func PruneAgentSandboxImages(ctx context.Context, rt RuntimeInfo, harness, protectedRef string) int {
	if strings.TrimSpace(rt.Path) == "" || rt.IsAppleContainer() {
		return 0
	}
	removed := 0
	if h := strings.TrimSpace(harness); h != "" {
		lsCmd := exec.CommandContext(ctx, rt.Path, "image", "ls",
			"--filter", "label="+AgentSandboxImageLabelKey+"="+h,
			"--format", "{{.CreatedAt}}\t{{.Repository}}:{{.Tag}}")
		lsCmd.Env = containerClientEnv()
		if out, err := outputRuntimeCmd(lsCmd); err == nil {
			filtered := filterImageListingByRepoPrefix(string(out), agentSandboxImageRepoPrefix)
			removed += pruneImageListingProtecting(ctx, rt.Path, filtered, keptAgentSandboxImagesPerHarness, protectedRef)
		}
	}
	lsAll := exec.CommandContext(ctx, rt.Path, "image", "ls",
		"--filter", "label="+AgentSandboxImageLabelKey,
		"--format", "{{.CreatedAt}}\t{{.Repository}}:{{.Tag}}")
	lsAll.Env = containerClientEnv()
	if out, err := outputRuntimeCmd(lsAll); err == nil {
		filtered := filterImageListingByRepoPrefix(string(out), agentSandboxImageRepoPrefix)
		removed += pruneImageListingProtecting(ctx, rt.Path, filtered, keptTotalAgentSandboxImages, protectedRef)
	}
	return removed
}

func filterImageListingByRepoPrefix(raw, repoPrefix string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var kept []string
	for _, line := range strings.Split(trimmed, "\n") {
		_, ref, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(ref), repoPrefix) {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

// BuilderCacheMaxBytes returns the configured Docker BuildKit cache limit
// (defaultBuilderCacheMaxBytes when unset, 0 when disabled via "0" or "off").
func BuilderCacheMaxBytes() (int64, error) {
	raw := strings.TrimSpace(os.Getenv(BuilderCacheMaxEnv))
	if raw == "" {
		return defaultBuilderCacheMaxBytes, nil
	}
	if strings.EqualFold(raw, "off") || raw == "0" {
		return 0, nil
	}
	return workflowspec.ParseMemoryBytes(raw)
}

// BuilderCacheUsedBytes queries the container runtime for its current build
// cache size in bytes. Returns (0, false) on unsupported runtimes, timeouts,
// or when the runtime does not report a Build Cache row.
func BuilderCacheUsedBytes(ctx context.Context, rt RuntimeInfo) (int64, bool) {
	if strings.TrimSpace(rt.Path) == "" {
		return 0, false
	}
	switch rt.Name {
	case "docker", "podman":
	default:
		return 0, false
	}
	cmd := exec.CommandContext(ctx, rt.Path, "system", "df", "--format", "{{.Type}}\t{{.Size}}")
	if rt.Name == "docker" {
		cmd.Env = containerClientEnv()
	} else {
		cmd.Env = containerEnvForRuntime(rt)
	}
	out, err := outputRuntimeCmd(cmd)
	if err != nil {
		return 0, false
	}
	return parseBuilderCacheDFOutput(string(out))
}

func parseBuilderCacheDFOutput(raw string) (int64, bool) {
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		kind, sizeStr, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(kind), "build cache") {
			continue
		}
		return parseHumanByteSize(sizeStr)
	}
	return 0, false
}

func parseHumanByteSize(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	// Strip optional parenthetical percentage suffix (e.g. "1.2GB (50%)").
	if idx := strings.IndexByte(s, '('); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	// Split numeric prefix from unit suffix.
	cut := 0
	for cut < len(s) && ((s[cut] >= '0' && s[cut] <= '9') || s[cut] == '.') {
		cut++
	}
	if cut == 0 {
		return 0, false
	}
	val, err := strconv.ParseFloat(s[:cut], 64)
	if err != nil || val < 0 {
		return 0, false
	}
	unit := strings.ToLower(strings.TrimSpace(s[cut:]))
	var mult float64
	switch unit {
	case "", "b":
		mult = 1
	case "kb":
		mult = 1000
	case "kib":
		mult = 1024
	case "mb":
		mult = 1000 * 1000
	case "mib":
		mult = 1024 * 1024
	case "gb":
		mult = 1000 * 1000 * 1000
	case "gib":
		mult = 1024 * 1024 * 1024
	case "tb":
		mult = 1000 * 1000 * 1000 * 1000
	case "tib":
		mult = 1024 * 1024 * 1024 * 1024
	default:
		return 0, false
	}
	return int64(val*mult + 0.5), true
}

// PruneBuilderCache bounds Docker's BuildKit cache to BuilderCacheMaxBytes and
// prunes dangling build cache layers on Podman. No-op when disabled or on
// unsupported runtimes.
func PruneBuilderCache(ctx context.Context, rt RuntimeInfo) {
	if strings.TrimSpace(rt.Path) == "" {
		return
	}
	limitBytes, err := BuilderCacheMaxBytes()
	if err != nil || limitBytes <= 0 {
		return
	}
	switch rt.Name {
	case "docker":
		limitArg := strconv.FormatInt(limitBytes, 10)
		cmd := exec.CommandContext(ctx, rt.Path, "builder", "prune", "-f", "--max-used-space", limitArg)
		cmd.Env = containerClientEnv()
		out, err := combinedOutputRuntimeCmd(cmd)
		if err == nil {
			return
		}
		// Older Docker CLIs expose --keep-storage instead of --max-used-space.
		if strings.Contains(strings.ToLower(string(out)), "unknown flag") {
			fallback := exec.CommandContext(ctx, rt.Path, "builder", "prune", "-f", "--keep-storage", limitArg)
			fallback.Env = containerClientEnv()
			_ = runRuntimeCmd(fallback)
		}
	case "podman":
		cmd := exec.CommandContext(ctx, rt.Path, "builder", "prune", "-f")
		cmd.Env = containerEnvForRuntime(rt)
		if runRuntimeCmd(cmd) == nil {
			return
		}
		// Older Podman versions lack `builder prune`; prune only dangling
		// intermediate build layers without touching tagged images.
		fallback := exec.CommandContext(ctx, rt.Path, "image", "prune", "-f")
		fallback.Env = containerEnvForRuntime(rt)
		_ = runRuntimeCmd(fallback)
	}
}

func pruneImageListing(ctx context.Context, runtimePath, raw string, keep int) int {
	return pruneImageListingProtecting(ctx, runtimePath, raw, keep, "")
}

func pruneImageListingProtecting(ctx context.Context, runtimePath, raw string, keep int, protectedRef string) int {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	protectedRef = strings.TrimSpace(protectedRef)
	lines := strings.Split(trimmed, "\n")
	sort.Sort(sort.Reverse(sort.StringSlice(lines)))
	kept := 0
	removed := 0
	for _, line := range lines {
		_, ref, ok := strings.Cut(line, "\t")
		ref = strings.TrimSpace(ref)
		if !ok || ref == "" || strings.HasSuffix(ref, ":<none>") || strings.HasPrefix(ref, "<none>:") {
			continue
		}
		if protectedRef != "" && ref == protectedRef {
			kept++
			continue
		}
		if kept < keep {
			kept++
			continue
		}
		if err := workflowspec.ValidateImageRef(ref); err != nil {
			continue
		}
		rmCmd := exec.CommandContext(ctx, runtimePath, "image", "rm", "--", ref)
		rmCmd.Env = containerClientEnv()
		if runRuntimeCmd(rmCmd) == nil {
			removed++
		}
	}
	return removed
}

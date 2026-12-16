// Package warmcache implements client-side warm build-cache discovery,
// deterministic key expansion, safe tree hydration, and deduplicated snapshot
// uploads shared by `gs cache`, `gs init --warm-cache`, and `gs runner` (RFC 45).
package warmcache

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/contracts/gitslicecfg"
)

const (
	// ScopeMain is the shared warm build-cache namespace for landed commits on main.
	ScopeMain = "main"
	// ScopeDraftPrefix prefixes per-changeset isolated warm build-cache namespaces.
	ScopeDraftPrefix = "draft:"
)

var validDraftIDRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

// ConfigLocation describes one parsed warm build-cache config file
// (.gitslice/config.yaml with a cache section, or legacy .gitslice/cache.yaml)
// within a workspace.
type ConfigLocation struct {
	// ConfigPath is the absolute path to the config file on disk.
	ConfigPath string
	// BaseDir is the absolute folder containing .gitslice/;
	// mount_path and {{hash('...')}} paths are resolved relative to BaseDir.
	BaseDir string
	// RelDir is BaseDir relative to the workspace root using forward slashes ("." at root).
	RelDir string
	// File is the parsed and validated cachecfg.File.
	File *cachecfg.File
}

// ResolveScope validates and normalizes a warm build-cache isolation scope.
// When explicitScope is empty, a non-empty changesetID selects "draft:<id>"
// to prevent draft builds from writing to or reading other drafts; otherwise
// it defaults to "main".
func ResolveScope(explicitScope, changesetID string) (string, error) {
	scope := strings.TrimSpace(explicitScope)
	csID := strings.TrimSpace(changesetID)
	if scope == "" {
		if csID != "" {
			scope = ScopeDraftPrefix + csID
		} else {
			return ScopeMain, nil
		}
	}
	if scope == ScopeMain {
		return ScopeMain, nil
	}
	if strings.HasPrefix(scope, ScopeDraftPrefix) {
		id := strings.TrimPrefix(scope, ScopeDraftPrefix)
		if !validDraftIDRE.MatchString(id) {
			return "", fmt.Errorf("invalid draft scope %q (expected draft:<id>)", scope)
		}
		return scope, nil
	}
	return "", fmt.Errorf("invalid cache scope %q (must be %q or %q<id>)", scope, ScopeMain, ScopeDraftPrefix)
}

// DiscoverConfigs finds and parses warm cache configs strictly within
// workspaceRoot across searchRoots (paths relative to workspaceRoot, such as
// slice included_paths or the check working directory). For each searchRoot,
// ancestor directories up to workspaceRoot are also checked (nearest first).
// In each directory, unified .gitslice/config.yaml (when it defines a cache
// section) takes precedence over legacy .gitslice/cache.yaml.
func DiscoverConfigs(workspaceRoot string, searchRoots []string) ([]ConfigLocation, error) {
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, err
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		realRoot = absRoot
	}

	candidateDirs := make([]string, 0, len(searchRoots)*2+1)
	seenDirs := map[string]struct{}{}
	addDirAndAncestors := func(rel string) {
		cleanRel := strings.Trim(strings.ReplaceAll(strings.TrimSpace(rel), "\\", "/"), "/")
		if cleanRel == "." {
			cleanRel = ""
		}
		for {
			if _, ok := seenDirs[cleanRel]; !ok {
				seenDirs[cleanRel] = struct{}{}
				candidateDirs = append(candidateDirs, cleanRel)
			}
			if cleanRel == "" {
				break
			}
			idx := strings.LastIndexByte(cleanRel, '/')
			if idx < 0 {
				cleanRel = ""
			} else {
				cleanRel = cleanRel[:idx]
			}
		}
	}

	for _, raw := range searchRoots {
		addDirAndAncestors(raw)
	}
	addDirAndAncestors("")

	rootFS, err := os.OpenRoot(realRoot)
	if err != nil {
		return nil, fmt.Errorf("open workspace root %s: %w", realRoot, err)
	}
	defer rootFS.Close()

	readCandidate := func(relDir, relCfgName string) ([]byte, bool, error) {
		relCfg := relCfgName
		if relDir != "" {
			relCfg = relDir + "/" + relCfgName
		}
		osRelCfg := filepath.FromSlash(relCfg)
		info, statErr := rootFS.Lstat(osRelCfg)
		if statErr != nil {
			return nil, false, nil
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, false, fmt.Errorf("%s must be a regular file inside the workspace", relCfg)
		}
		f, openErr := rootFS.Open(osRelCfg)
		if openErr != nil {
			return nil, false, fmt.Errorf("open %s: %w", relCfg, openErr)
		}
		data, readErr := io.ReadAll(io.LimitReader(f, 1<<20))
		_ = f.Close()
		if readErr != nil {
			return nil, false, fmt.Errorf("read %s: %w", relCfg, readErr)
		}
		return data, true, nil
	}

	var locs []ConfigLocation
	seenConfigs := map[string]struct{}{}
	for _, relDir := range candidateDirs {
		if relDir != "" && workspace.HasReservedGsSegment(relDir) {
			continue
		}
		parseDir := "/" + relDir
		if relDir == "" {
			parseDir = "/"
		}
		var (
			parsed     *cachecfg.File
			relCfgName string
		)
		if data, found, readErr := readCandidate(relDir, gitslicecfg.UnifiedConfigPath); readErr != nil {
			return nil, readErr
		} else if found {
			f, present, parseErr := cachecfg.ParseConfig(parseDir, data)
			if parseErr != nil {
				return nil, parseErr
			}
			if present {
				parsed = f
				relCfgName = gitslicecfg.UnifiedConfigPath
			}
		}
		if parsed == nil {
			data, found, readErr := readCandidate(relDir, cachecfg.ConfigName)
			if readErr != nil {
				return nil, readErr
			}
			if !found {
				continue
			}
			f, parseErr := cachecfg.Parse(parseDir, data)
			if parseErr != nil {
				return nil, parseErr
			}
			parsed = f
			relCfgName = cachecfg.ConfigName
		}
		baseDir := realRoot
		if relDir != "" {
			baseDir = filepath.Join(realRoot, filepath.FromSlash(relDir))
		}
		cfgPath := filepath.Join(baseDir, filepath.FromSlash(relCfgName))
		if _, dup := seenConfigs[cfgPath]; dup {
			continue
		}
		seenConfigs[cfgPath] = struct{}{}
		displayRelDir := relDir
		if displayRelDir == "" {
			displayRelDir = "."
		}
		locs = append(locs, ConfigLocation{
			ConfigPath: cfgPath,
			BaseDir:    baseDir,
			RelDir:     displayRelDir,
			File:       parsed,
		})
	}
	return locs, nil
}

// MountSelection represents one concrete mount paired with its owning config file.
type MountSelection struct {
	Location ConfigLocation
	Mount    cachecfg.Mount
}

// SelectMounts resolves all mounts across locs, optionally filtering to a single
// mount name. Duplicate mount names across configs are deduplicated in
// discovery order (nearest/first wins) so runner checks inherit cleanly.
func SelectMounts(locs []ConfigLocation, mountName string) ([]MountSelection, error) {
	want := strings.TrimSpace(mountName)
	var out []MountSelection
	seenNames := map[string]struct{}{}
	for _, loc := range locs {
		if loc.File == nil {
			continue
		}
		for _, m := range loc.File.Mounts {
			if want != "" && m.Name != want {
				continue
			}
			key := strings.ToLower(m.Name)
			if _, dup := seenNames[key]; dup {
				continue
			}
			seenNames[key] = struct{}{}
			out = append(out, MountSelection{Location: loc, Mount: m})
		}
	}
	if want != "" && len(out) == 0 {
		var available []string
		for _, loc := range locs {
			if loc.File == nil {
				continue
			}
			for _, m := range loc.File.Mounts {
				available = append(available, m.Name)
			}
		}
		sort.Strings(available)
		if len(available) == 0 {
			return nil, fmt.Errorf("cache mount %q not found (no mounts declared in .gitslice/config.yaml or .gitslice/cache.yaml)", want)
		}
		return nil, fmt.Errorf("cache mount %q not found (available: %s)", want, strings.Join(available, ", "))
	}
	return out, nil
}

// RelMountPath returns mount.MountPath relative to the workspace root using forward slashes.
func RelMountPath(loc ConfigLocation, mount cachecfg.Mount) string {
	if loc.RelDir == "" || loc.RelDir == "." {
		return mount.MountPath
	}
	return loc.RelDir + "/" + mount.MountPath
}

// ConfinedMountDir validates mount.MountPath and verifies that the resolved
// host directory stays strictly within both loc.BaseDir and workspaceRoot with
// no symlink components along its path.
func ConfinedMountDir(workspaceRoot string, loc ConfigLocation, mount cachecfg.Mount) (string, error) {
	cleanMount, err := cachecfg.ValidateMountPath(mount.MountPath)
	if err != nil {
		return "", err
	}
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return "", err
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		realRoot = absRoot
	}
	absBase, err := filepath.Abs(loc.BaseDir)
	if err != nil {
		return "", err
	}
	realBase, err := filepath.EvalSymlinks(absBase)
	if err != nil {
		realBase = absBase
	}
	relBase, err := filepath.Rel(realRoot, realBase)
	if err != nil || relBase == ".." || strings.HasPrefix(relBase, ".."+string(filepath.Separator)) || filepath.IsAbs(relBase) {
		return "", fmt.Errorf("cache config dir %q escapes workspace root", loc.BaseDir)
	}
	mountDir := filepath.Join(realBase, filepath.FromSlash(cleanMount))
	relToRoot, err := filepath.Rel(realRoot, mountDir)
	if err != nil || relToRoot == "." || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) || filepath.IsAbs(relToRoot) {
		return "", fmt.Errorf("mount_path %q escapes workspace root", mount.MountPath)
	}
	if workspace.HasReservedGsSegment(filepath.ToSlash(relToRoot)) {
		return "", fmt.Errorf("mount_path %q targets reserved .gs directory", mount.MountPath)
	}
	// Verify no existing ancestor component (including mountDir itself) is a symlink.
	cur := realRoot
	for _, seg := range strings.Split(filepath.ToSlash(relToRoot), "/") {
		cur = filepath.Join(cur, seg)
		info, lerr := os.Lstat(cur)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				break
			}
			return "", fmt.Errorf("stat mount path component %q: %w", seg, lerr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("mount_path %q traverses symlink %q", mount.MountPath, seg)
		}
	}
	return mountDir, nil
}

package warmcache

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"gitslice.io/gitslice/contracts/cachecfg"
)

// ExpandMountKeys deterministically expands a mount's primary key and fallback
// keys using OS, Arch (defaulting to runtime.GOOS / runtime.GOARCH), and
// SHA-256 hex digests of lockfiles referenced via {{hash('...')}} confined
// strictly inside baseDir (and workspaceRoot). Never reads env vars or secrets.
func ExpandMountKeys(workspaceRoot, baseDir string, mount cachecfg.Mount, osName, archName string) (string, []string, error) {
	if strings.TrimSpace(osName) == "" {
		osName = runtime.GOOS
	}
	if strings.TrimSpace(archName) == "" {
		archName = runtime.GOARCH
	}

	refPaths := mount.ReferencedHashPaths()
	hashes := make(map[string]string, len(refPaths))
	if len(refPaths) > 0 {
		absRoot, err := filepath.Abs(workspaceRoot)
		if err != nil {
			return "", nil, err
		}
		realRoot, err := filepath.EvalSymlinks(absRoot)
		if err != nil {
			realRoot = absRoot
		}
		absBase, err := filepath.Abs(baseDir)
		if err != nil {
			return "", nil, err
		}
		realBase, err := filepath.EvalSymlinks(absBase)
		if err != nil {
			realBase = absBase
		}
		relBase, err := filepath.Rel(realRoot, realBase)
		if err != nil || relBase == ".." || strings.HasPrefix(relBase, ".."+string(filepath.Separator)) || filepath.IsAbs(relBase) {
			return "", nil, fmt.Errorf("cache config dir %q escapes workspace root", baseDir)
		}

		rootFS, err := os.OpenRoot(realBase)
		if err != nil {
			return "", nil, fmt.Errorf("open cache base dir: %w", err)
		}
		defer rootFS.Close()

		for _, relPath := range refPaths {
			digest, err := hashConfinedFile(rootFS, relPath)
			if err != nil {
				return "", nil, fmt.Errorf("mount %q hash(%q): %w", mount.Name, relPath, err)
			}
			hashes[relPath] = digest
		}
	}

	return cachecfg.ExpandMountKeys(mount, cachecfg.KeyContext{
		OS:         osName,
		Arch:       archName,
		FileHashes: hashes,
	})
}

func hashConfinedFile(rootFS *os.Root, relPath string) (string, error) {
	osRel := filepath.FromSlash(relPath)
	info, err := rootFS.Lstat(osRel)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("symlink not allowed for hash input %q", relPath)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("hash input %q is not a regular file", relPath)
	}
	f, err := rootFS.Open(osRel)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

package derived

import (
	"fmt"
	"path"
	"strings"

	"gitslice.io/gitslice/internal/storage"
)

const (
	sha256Prefix    = "sha256:"
	sha256HexLength = 64
	maxNameLength   = 64
)

// ValidateName checks that a deriver name is safe to embed in an ObjectStore key.
// Names must be 1..64 ASCII characters matching ^[a-z0-9][a-z0-9_-]*$.
func ValidateName(name string) error {
	if len(name) == 0 || len(name) > maxNameLength {
		return fmt.Errorf("%w: %w: %q", storage.ErrInvalid, ErrInvalidName, name)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		isSep := c == '_' || c == '-'
		if i == 0 && !(isLower || isDigit) {
			return fmt.Errorf("%w: %w: %q", storage.ErrInvalid, ErrInvalidName, name)
		}
		if !(isLower || isDigit || isSep) {
			return fmt.Errorf("%w: %w: %q", storage.ErrInvalid, ErrInvalidName, name)
		}
	}
	return nil
}

// ValidateVersion checks that a deriver version is strictly positive.
func ValidateVersion(version int) error {
	if version < 1 {
		return fmt.Errorf("%w: %w: %d", storage.ErrInvalid, ErrInvalidVersion, version)
	}
	return nil
}

// ParseSHA256ID validates id as a canonical "sha256:<64-lowercase-hex>"
// identifier and returns its 64-character lowercase hex digest.
// Strict validation guarantees zero path traversal or platform-invalid
// filename characters when constructing ObjectStore keys.
func ParseSHA256ID(id string) (string, error) {
	if !strings.HasPrefix(id, sha256Prefix) {
		return "", fmt.Errorf("%w: %w: %q", storage.ErrInvalid, ErrInvalidID, id)
	}
	hexPart := id[len(sha256Prefix):]
	if len(hexPart) != sha256HexLength {
		return "", fmt.Errorf("%w: %w: %q", storage.ErrInvalid, ErrInvalidID, id)
	}
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return "", fmt.Errorf("%w: %w: %q", storage.ErrInvalid, ErrInvalidID, id)
		}
	}
	return hexPart, nil
}

// CommitArtifactKey returns the immutable ObjectStore key for a commit-level
// derived artifact:
//
//	derived/<name>/v<version>/<hash[0:2]>/<hash[2:4]>/<hash>.json.zst
//
// where hash is commitID[7:] (stripping the "sha256:" prefix so the key is
// cross-platform safe on Linux, macOS, Windows NTFS, and S3/R2).
func CommitArtifactKey(name string, version int, commitID string) (string, error) {
	if err := ValidateName(name); err != nil {
		return "", err
	}
	if err := ValidateVersion(version); err != nil {
		return "", err
	}
	hash, err := ParseSHA256ID(commitID)
	if err != nil {
		return "", err
	}
	return path.Join("derived", name, fmt.Sprintf("v%d", version), hash[:2], hash[2:4], hash+".json.zst"), nil
}

// TreeArtifactKey returns the immutable ObjectStore key for a per-tree_id
// derived artifact:
//
//	derived/<name>/v<version>/trees/<hash[0:2]>/<hash[2:4]>/<hash>.json.zst
func TreeArtifactKey(name string, version int, treeID string) (string, error) {
	if err := ValidateName(name); err != nil {
		return "", err
	}
	if err := ValidateVersion(version); err != nil {
		return "", err
	}
	hash, err := ParseSHA256ID(treeID)
	if err != nil {
		return "", err
	}
	return path.Join("derived", name, fmt.Sprintf("v%d", version), "trees", hash[:2], hash[2:4], hash+".json.zst"), nil
}

// SkeletonNodeKey returns the immutable ObjectStore key for a pure
// SkeletonID-addressed skeleton node:
//
//	derived/skeleton_manifests/v<version>/nodes/<hash[0:2]>/<hash[2:4]>/<hash>.json.zst
func SkeletonNodeKey(version int, skeletonID string) (string, error) {
	if err := ValidateVersion(version); err != nil {
		return "", err
	}
	hash, err := ParseSHA256ID(skeletonID)
	if err != nil {
		return "", err
	}
	return path.Join("derived", SkeletonManifestsName, fmt.Sprintf("v%d", version), "nodes", hash[:2], hash[2:4], hash+".json.zst"), nil
}

// normalizeDirPath normalizes a repository directory path ("", "/", "/a/b") and
// rejects relative paths or ".." traversal escapes.
func normalizeDirPath(p string) (string, error) {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if p == "" || p == "/" {
		return "/", nil
	}
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%w: path must be absolute: %q", storage.ErrInvalid, p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: path escapes root: %q", storage.ErrInvalid, p)
		}
	}
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == "" {
		return "/", nil
	}
	return cleaned, nil
}

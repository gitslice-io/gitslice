// Early-cutoff public API fingerprinting: public API types, file diff
// classification, and per-language surface extractor dispatch.
package codeintel

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"path"
	"sort"
	"strings"
)

const (
	// maxExportFingerprintBytes caps source files inspected by early-cutoff
	// public API fingerprinting so huge generated files fail closed quickly.
	maxExportFingerprintBytes = 2 << 20 // 2 MiB
	exportFingerprintVersion  = "v1"
)

// DiffClassification partitions changed files into those whose public/exported
// API surface changed (requiring downstream dependent invalidation) and those
// whose edits were purely internal (comments, formatting, private helpers, or
// implementation bodies) enabling Bazel/Salsa-style early cutoff.
type DiffClassification struct {
	APIChangedPaths   []string `json:"api_changed_paths"`
	APIUnchangedPaths []string `json:"api_unchanged_paths"`
}

// ClassifyChangedFiles compares old and new revisions of changedPaths and
// classifies each path as API-changed or API-unchanged. Missing blobs, newly
// added/deleted files, unsupported config/build files, and parse errors fail
// closed into APIChangedPaths.
func ClassifyChangedFiles(
	changedPaths []string,
	readOld func(path string) ([]byte, bool),
	readNew func(path string) ([]byte, bool),
) DiffClassification {
	res := DiffClassification{
		APIChangedPaths:   []string{},
		APIUnchangedPaths: []string{},
	}
	if len(changedPaths) == 0 {
		return res
	}
	seen := make(map[string]struct{}, len(changedPaths))
	for _, p := range changedPaths {
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		if readOld == nil || readNew == nil {
			res.APIChangedPaths = append(res.APIChangedPaths, p)
			continue
		}
		oldBytes, okOld := readOld(p)
		newBytes, okNew := readNew(p)
		if !okOld || !okNew {
			res.APIChangedPaths = append(res.APIChangedPaths, p)
			continue
		}
		if bytes.Equal(oldBytes, newBytes) {
			res.APIUnchangedPaths = append(res.APIUnchangedPaths, p)
			continue
		}
		oldHash, supOld := ComputeFileExportHash(p, oldBytes)
		newHash, supNew := ComputeFileExportHash(p, newBytes)
		if supOld && supNew && oldHash == newHash {
			res.APIUnchangedPaths = append(res.APIUnchangedPaths, p)
		} else {
			res.APIChangedPaths = append(res.APIChangedPaths, p)
		}
	}
	sort.Strings(res.APIChangedPaths)
	sort.Strings(res.APIUnchangedPaths)
	return res
}

// ComputeFileExportHash computes a deterministic SHA-256 fingerprint of a
// source file's public/exported API surface, ignoring comments, formatting,
// private helpers, and function/method implementation bodies.
//
// Soundness note: In package-scoped languages like Go, unexported package-level
// declarations are visible to sibling files in the same package, while only
// exported declarations are visible to downstream packages. Callers must ALWAYS
// re-index the changed file's own package/target; ComputeFileExportHash gates
// invalidation of downstream dependent packages/modules.
//
// Returns ("", false) for build/config/manifest files, unsupported extensions,
// oversized files (>2 MiB), or unparseable syntax so callers fail closed.
func ComputeFileExportHash(canonicalPath string, src []byte) (exportHash string, supported bool) {
	if len(src) > maxExportFingerprintBytes {
		return "", false
	}
	lang := detectExportLanguage(canonicalPath)
	if lang == "" {
		return "", false
	}
	var (
		surface string
		ok      bool
	)
	switch lang {
	case "go":
		surface, ok = extractGoExportSurface(canonicalPath, src)
	case "ts":
		surface, ok = extractTSExportSurface(src)
	case "kotlin":
		surface, ok = extractKotlinExportSurface(src)
	case "java":
		surface, ok = extractJavaExportSurface(src)
	case "rust":
		surface, ok = extractRustExportSurface(src)
	case "python":
		surface, ok = extractPythonExportSurface(src)
	case "swift":
		surface, ok = extractSwiftExportSurface(src)
	default:
		return "", false
	}
	if !ok {
		return "", false
	}
	h := sha256.New()
	_, _ = h.Write([]byte(exportFingerprintVersion))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(lang))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(surface))
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), true
}

func detectExportLanguage(canonicalPath string) string {
	norm := strings.ReplaceAll(strings.TrimSpace(canonicalPath), "\\", "/")
	base := strings.ToLower(path.Base(norm))
	if base == "" || base == "." || base == "/" {
		return ""
	}
	// Build, manifest, and configuration files always fail closed.
	if strings.Contains(base, ".gradle") ||
		base == "package.swift" ||
		base == "build.rs" ||
		base == "setup.py" {
		return ""
	}
	switch strings.ToLower(path.Ext(base)) {
	case ".go":
		return "go"
	case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
		return "ts"
	case ".kt", ".kts":
		return "kotlin"
	case ".java":
		return "java"
	case ".rs":
		return "rust"
	case ".py", ".pyi":
		return "python"
	case ".swift":
		return "swift"
	default:
		return ""
	}
}

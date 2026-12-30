// Multi-language declaration extraction and semantic delta primitives.
package codeintel

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"path"
	"strings"
	"unicode/utf8"

	"gitslice.io/gitslice/contracts/codesearch"
)

const (
	VisibilityPublic     = "public"
	VisibilityRestricted = "restricted"
	VisibilityPrivate    = "private"
	VisibilityUnknown    = "unknown"

	ChangeAdded                 = "added"
	ChangeDeleted               = "deleted"
	ChangeSignatureChanged      = "signature_changed"
	ChangeImplementationChanged = "implementation_changed"

	FileImpactPublicAPIChanged   = "public_api_changed"
	FileImpactImplementationOnly = "implementation_only"
	FileImpactNoSemanticChange   = "no_semantic_change"
	FileImpactConfigOrBuild      = "config_or_build"
	FileImpactNonCode            = "non_code"
	FileImpactUnknown            = "unknown"
	FileImpactSkipped            = "skipped"

	maxDisplaySignatureRunes = 220
	maxDocSummaryRunes       = 160
)

// FileReadState distinguishes absent files from oversized, binary, or unreadable
// snapshots so impact analysis never fabricates added/deleted symbols on I/O or
// size limits.
type FileReadState int

const (
	FileStateUnknown FileReadState = iota
	FileStatePresent
	FileStateAbsent
	FileStateOversized
	FileStateBinary
	FileStateUnavailable
)

// SourceRange identifies a 1-based line and 1-based UTF-8 rune column span
// (EndCol exclusive), matching FileOccurrence coordinates.
type SourceRange struct {
	StartLine int32
	StartCol  int32
	EndLine   int32
	EndCol    int32
}

// FileDeclaration represents one extracted declaration inside a source file.
type FileDeclaration struct {
	Name             string
	Kind             string
	Receiver         string
	Visibility       string
	NameRange        SourceRange
	DeclRange        SourceRange
	DisplaySignature string
	SignatureHash    string
	BodyHash         string
	DocSummary       string
}

// IsPublicOrRestricted reports whether a declaration is visible outside its
// immediate file/type scope.
func IsPublicOrRestricted(vis string) bool {
	return vis == VisibilityPublic || vis == VisibilityRestricted
}

// IsLocalSCIPSymbol reports whether sym is a document-local SCIP symbol (raw or
// compiler-namespaced).
func IsLocalSCIPSymbol(sym string) bool {
	s := strings.TrimSpace(sym)
	return strings.HasPrefix(s, "local:") || strings.HasPrefix(s, "local ")
}

// ExtractFileDeclarations extracts declarations with identifier spans,
// visibility, complete signature/body hashes, and optional doc summaries.
// Returns (decls, language, parsedOK).
func ExtractFileDeclarations(canonicalPath string, src []byte) ([]FileDeclaration, string, bool) {
	lang := detectDeclLanguage(canonicalPath)
	if lang == "" {
		return nil, codesearch.DetectLanguage(canonicalPath), false
	}
	if len(src) > maxExportFingerprintBytes {
		return nil, lang, false
	}
	if lang == "Go" {
		decls, ok := extractGoDeclarations(canonicalPath, src)
		return decls, lang, ok
	}
	decls, ok := extractGenericDeclarations(canonicalPath, lang, src)
	return decls, lang, ok
}

func detectDeclLanguage(canonicalPath string) string {
	ext := strings.ToLower(path.Ext(path.Base(canonicalPath)))
	switch ext {
	case ".go":
		return "Go"
	case ".ts", ".tsx", ".mts", ".cts":
		return "TypeScript"
	case ".js", ".jsx", ".mjs", ".cjs":
		return "JavaScript"
	case ".py", ".pyi":
		return "Python"
	case ".rs":
		return "Rust"
	case ".java":
		return "Java"
	case ".cs":
		return "C#"
	case ".kt", ".kts":
		return "Kotlin"
	case ".swift":
		return "Swift"
	case ".c", ".h":
		return "C"
	case ".cc", ".cpp", ".cxx", ".hpp", ".hh", ".hxx":
		return "C++"
	case ".proto":
		return "Protobuf"
	default:
		return ""
	}
}

// IsConfigOrBuildPath reports whether canonicalPath is a build, manifest,
// workflow, or configuration file rather than application source code.
func IsConfigOrBuildPath(canonicalPath string) bool {
	norm := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(canonicalPath), "\\", "/"))
	base := path.Base(norm)
	if strings.Contains(norm, "/.gitslice/") || strings.HasPrefix(norm, ".gitslice/") {
		return true
	}
	switch base {
	case "go.mod", "go.sum", "go.work",
		"package.json", "package-lock.json", "pnpm-lock.yaml", "pnpm-workspace.yaml", "yarn.lock", "tsconfig.json",
		"cargo.toml", "cargo.lock", "build.rs",
		"pyproject.toml", "requirements.txt", "poetry.lock", "setup.py", "setup.cfg", "pipfile",
		"package.swift", "pom.xml", "build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts",
		"makefile", "cmakelists.txt", "dockerfile", "build", "build.bazel", "workspace", "module.bazel",
		"buf.yaml", "buf.gen.yaml", "buf.lock":
		return true
	}
	if strings.HasPrefix(base, "dockerfile.") || strings.Contains(base, ".gradle") || strings.HasPrefix(base, "tsconfig.") || strings.HasPrefix(base, "buf.gen.") {
		return true
	}
	switch strings.ToLower(path.Ext(base)) {
	case ".yaml", ".yml", ".toml", ".json", ".jsonc", ".ini", ".cfg", ".tf", ".tfvars", ".hcl", ".mk", ".cmake", ".bzl", ".nix":
		return true
	}
	return false
}

// IsNonCodePath reports whether canonicalPath is documentation, prose, or
// static non-code asset content.
func IsNonCodePath(canonicalPath string) bool {
	base := strings.ToLower(path.Base(strings.ReplaceAll(strings.TrimSpace(canonicalPath), "\\", "/")))
	if base == "license" || base == "readme" || base == "changelog" || base == "notice" || base == "authors" {
		return true
	}
	ext := strings.ToLower(path.Ext(base))
	switch ext {
	case ".md", ".mdx", ".txt", ".rst", ".adoc", ".svg", ".png", ".jpg", ".jpeg", ".gif", ".webp",
		".ico", ".pdf", ".woff", ".woff2", ".ttf", ".eot", ".otf", ".csv", ".tsv", ".lock", ".sum":
		return true
	}
	return codesearch.IsLikelyBinaryPath(canonicalPath)
}

// IsBinaryContent detects NUL bytes in the leading chunk of src.
func IsBinaryContent(src []byte) bool {
	n := len(src)
	if n > 8192 {
		n = 8192
	}
	return bytes.IndexByte(src[:n], 0) >= 0
}

func hashSemanticString(kind, raw string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(kind))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(raw))
	return hex.EncodeToString(h.Sum(nil))
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	var b strings.Builder
	b.Grow(maxRunes)
	count := 0
	for _, r := range s {
		if count >= maxRunes-1 {
			break
		}
		b.WriteRune(r)
		count++
	}
	b.WriteRune('…')
	return b.String()
}

func firstDocLine(raw string) string {
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		trimmed = strings.TrimLeft(trimmed, "/*#")
		trimmed = strings.TrimRight(trimmed, "*/")
		trimmed = strings.TrimSpace(trimmed)
		if trimmed == "" {
			continue
		}
		// Skip directive/lint comments.
		if strings.HasPrefix(trimmed, "go:") || strings.HasPrefix(trimmed, "nolint") || strings.HasPrefix(trimmed, "@ts-") {
			continue
		}
		return truncateRunes(trimmed, maxDocSummaryRunes)
	}
	return ""
}

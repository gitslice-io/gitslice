// Package codesearch provides pure-Go language detection, default ignore
// filters, and commit-exact symbol extraction for Gitslice's MCP code
// intelligence tools.
package codesearch

import (
	"path"
	"strings"
)

var extLanguages = map[string]string{
	".go":      "Go",
	".ts":      "TypeScript",
	".tsx":     "TypeScript",
	".mts":     "TypeScript",
	".cts":     "TypeScript",
	".js":      "JavaScript",
	".jsx":     "JavaScript",
	".mjs":     "JavaScript",
	".cjs":     "JavaScript",
	".py":      "Python",
	".pyi":     "Python",
	".rs":      "Rust",
	".java":    "Java",
	".cs":      "C#",
	".c":       "C",
	".h":       "C",
	".cc":      "C++",
	".cpp":     "C++",
	".cxx":     "C++",
	".hpp":     "C++",
	".hh":      "C++",
	".hxx":     "C++",
	".proto":   "Protobuf",
	".md":      "Markdown",
	".mdx":     "Markdown",
	".yaml":    "YAML",
	".yml":     "YAML",
	".json":    "JSON",
	".jsonc":   "JSON",
	".sql":     "SQL",
	".sh":      "Shell",
	".bash":    "Shell",
	".zsh":     "Shell",
	".css":     "CSS",
	".scss":    "CSS",
	".less":    "CSS",
	".html":    "HTML",
	".htm":     "HTML",
	".toml":    "TOML",
	".xml":     "XML",
	".rb":      "Ruby",
	".php":     "PHP",
	".kt":      "Kotlin",
	".kts":     "Kotlin",
	".swift":   "Swift",
	".tf":      "Terraform",
	".tfvars":  "Terraform",
	".graphql": "GraphQL",
	".gql":     "GraphQL",
}

var defaultIgnoredDirs = map[string]bool{
	"node_modules": true,
	".git":         true,
	"dist":         true,
	"build":        true,
	"target":       true,
	"__pycache__":  true,
	".next":        true,
	".nuxt":        true,
	".output":      true,
	".svelte-kit":  true,
	".turbo":       true,
	".venv":        true,
	"venv":         true,
	"coverage":     true,
	".cache":       true,
	"vendor":       true,
}

var defaultIgnoredFiles = map[string]bool{
	"package-lock.json": true,
	"pnpm-lock.yaml":    true,
	"yarn.lock":         true,
	"bun.lockb":         true,
	"Cargo.lock":        true,
	"poetry.lock":       true,
	"composer.lock":     true,
}

var binaryExts = map[string]bool{
	".png":     true,
	".jpg":     true,
	".jpeg":    true,
	".gif":     true,
	".webp":    true,
	".bmp":     true,
	".ico":     true,
	".tiff":    true,
	".pdf":     true,
	".zip":     true,
	".tar":     true,
	".gz":      true,
	".tgz":     true,
	".bz2":     true,
	".xz":      true,
	".7z":      true,
	".rar":     true,
	".wasm":    true,
	".exe":     true,
	".dll":     true,
	".so":      true,
	".dylib":   true,
	".a":       true,
	".o":       true,
	".obj":     true,
	".pyc":     true,
	".pyo":     true,
	".class":   true,
	".jar":     true,
	".war":     true,
	".woff":    true,
	".woff2":   true,
	".ttf":     true,
	".eot":     true,
	".otf":     true,
	".mp3":     true,
	".wav":     true,
	".flac":    true,
	".ogg":     true,
	".mp4":     true,
	".mov":     true,
	".avi":     true,
	".mkv":     true,
	".webm":    true,
	".sqlite":  true,
	".sqlite3": true,
	".db":      true,
	".bin":     true,
	".dat":     true,
	".lockb":   true,
	".parquet": true,
	".avro":    true,
}

// DetectLanguage returns a human-readable programming or markup language name
// for filePath, or "Other" when unrecognized.
func DetectLanguage(filePath string) string {
	base := path.Base(filePath)
	switch base {
	case "Dockerfile", "Containerfile":
		return "Dockerfile"
	case "Makefile", "GNUmakefile", "Justfile":
		return "Makefile"
	case "BUILD", "BUILD.bazel", "WORKSPACE", "WORKSPACE.bazel":
		return "Starlark"
	case "go.mod", "go.sum":
		return "Go"
	case "Caddyfile":
		return "Caddyfile"
	}
	if strings.HasPrefix(base, "Dockerfile.") {
		return "Dockerfile"
	}
	ext := strings.ToLower(path.Ext(base))
	if lang, ok := extLanguages[ext]; ok {
		return lang
	}
	return "Other"
}

// IsGuideFile reports whether filePath is an agent/human guide or Gitslice
// config file worth surfacing in codebase maps (AGENTS.md, CLAUDE.md,
// README.md, or any file inside a .gitslice/ folder).
func IsGuideFile(filePath string) bool {
	clean := path.Clean(filePath)
	base := path.Base(clean)
	if strings.EqualFold(base, "AGENTS.md") ||
		strings.EqualFold(base, "CLAUDE.md") ||
		strings.EqualFold(base, "README.md") ||
		strings.EqualFold(base, "README.mdx") ||
		strings.EqualFold(base, "README") {
		return true
	}
	for _, seg := range strings.Split(path.Dir(clean), "/") {
		if seg == ".gitslice" {
			return true
		}
	}
	return false
}

// IsDefaultIgnoredDir reports whether a single directory name belongs to the
// default noisy/generated/vendored skip list.
func IsDefaultIgnoredDir(name string) bool {
	return defaultIgnoredDirs[name]
}

// IsDefaultIgnoredFile reports whether a file path matches noisy generated or
// lockfile defaults.
func IsDefaultIgnoredFile(filePath string) bool {
	base := path.Base(filePath)
	if defaultIgnoredFiles[base] {
		return true
	}
	lower := strings.ToLower(base)
	return strings.HasSuffix(lower, ".min.js") ||
		strings.HasSuffix(lower, ".min.css") ||
		strings.HasSuffix(lower, ".js.map") ||
		strings.HasSuffix(lower, ".css.map")
}

// IsDefaultIgnoredPath reports whether relPath contains an ignored directory
// segment or is an ignored file. Pass a path relative to the search root so an
// explicit search rooted inside an ignored folder (e.g. path_prefix="vendor")
// still works.
func IsDefaultIgnoredPath(relPath string) bool {
	relPath = strings.Trim(relPath, "/")
	if relPath == "" {
		return false
	}
	parts := strings.Split(relPath, "/")
	for _, dir := range parts[:len(parts)-1] {
		if IsDefaultIgnoredDir(dir) {
			return true
		}
	}
	return IsDefaultIgnoredDir(parts[len(parts)-1]) || IsDefaultIgnoredFile(parts[len(parts)-1])
}

// IsLikelyBinaryPath performs a fast extension check so search tools can skip
// known binary assets before fetching file bytes.
func IsLikelyBinaryPath(filePath string) bool {
	ext := strings.ToLower(path.Ext(path.Base(filePath)))
	return binaryExts[ext]
}

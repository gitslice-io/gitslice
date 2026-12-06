// Package merge provides deterministic, fail-safe language- and format-aware
// three-way auto-merge fallbacks (Go AST, TypeScript/JavaScript/TSX/JSX,
// Python, Rust, Java, C#, C/C++, Kotlin, Swift, Dart, Scala, PHP, Solidity,
// Gleam, QML, SystemVerilog, Devicetree Source, Ruby, Elixir, Lua, Bash/Shell,
// R, MATLAB, Fortran, Haskell, OCaml, Erlang, Scheme, Nix, JSON, JSONC, YAML,
// TOML, Protobuf, go.mod, go.sum, HCL/Terraform, Starlark/Bazel/Buck, GNU Make,
// CMake, pip requirements, INI, Java .properties, XML/XHTML, HTML, Markdown)
// and structured conflict hunk enrichment with enclosing symbol lookup.
package merge

import (
	"path"
	"strings"
)

// TryAutoMerge attempts a deterministic, format-aware three-way merge when a
// line-level merge reported a conflict. It returns (merged, true) only when the
// result is provably conflict-free and re-validates cleanly; otherwise it
// returns (nil, false) so callers fall back safely to standard conflict markers.
func TryAutoMerge(filePath string, base, ours, theirs []byte) ([]byte, bool) {
	merged, ok := tryAutoMergeRaw(filePath, base, ours, theirs)
	if !ok {
		return nil, false
	}
	if _, valid := ValidateMerged(filePath, base, ours, theirs, merged); !valid {
		return nil, false
	}
	return merged, true
}

func tryAutoMergeRaw(filePath string, base, ours, theirs []byte) ([]byte, bool) {
	normPath := strings.ReplaceAll(filePath, "\\", "/")
	origBase := path.Base(normPath)
	baseName := strings.ToLower(origBase)
	ext := strings.ToLower(path.Ext(baseName))
	if baseName == "go.mod" {
		return mergeGoMod(base, ours, theirs)
	}
	if isGoSumPath(baseName) {
		return mergeGoSum(base, ours, theirs)
	}
	if isStarlarkPath(origBase, baseName, ext) {
		return mergeStarlark(base, ours, theirs)
	}
	if isMakePath(baseName, ext) {
		return mergeMake(base, ours, theirs)
	}
	if isCMakePath(baseName, ext) {
		return mergeCMake(base, ours, theirs)
	}
	if isPipRequirementsPath(baseName) {
		return mergePipRequirements(base, ours, theirs)
	}
	if baseName == "pkgbuild" {
		return mergeBashAST(base, ours, theirs)
	}
	if baseName == ".rprofile" {
		return mergeRLangAST(base, ours, theirs)
	}
	if isJSONCPath(normPath, baseName) {
		return mergeJSONC(base, ours, theirs)
	}
	switch ext {
	case ".go":
		return mergeGoAST(filePath, base, ours, theirs)
	case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
		return mergeTSJS(filePath, base, ours, theirs)
	case ".py", ".pyi":
		return mergePython(filePath, base, ours, theirs)
	case ".rs":
		return mergeRustAST(base, ours, theirs)
	case ".java":
		return mergeJavaAST(base, ours, theirs)
	case ".cs":
		return mergeCSharpAST(base, ours, theirs)
	case ".c", ".h", ".cc", ".cpp", ".cxx", ".hpp", ".hh", ".hxx":
		return mergeCppAST(base, ours, theirs)
	case ".kt", ".kts", ".swift", ".dart", ".scala", ".sbt",
		".php", ".phtml", ".php3", ".php4", ".php5", ".phps", ".phpt",
		".sol", ".gleam", ".qml", ".sv", ".svh", ".dts":
		return mergeBraceLang(ext, base, ours, theirs)
	case ".rb":
		return mergeRubyAST(base, ours, theirs)
	case ".ex", ".exs":
		return mergeElixirAST(base, ours, theirs)
	case ".lua":
		return mergeLuaAST(base, ours, theirs)
	case ".sh", ".bash":
		return mergeBashAST(base, ours, theirs)
	case ".r":
		return mergeRLangAST(base, ours, theirs)
	case ".m":
		return mergeMatlabAST(base, ours, theirs)
	case ".f", ".for", ".f90":
		return mergeFortranAST(filePath, base, ours, theirs)
	case ".hs":
		return mergeHaskellAST(base, ours, theirs)
	case ".ml", ".mli":
		return mergeOCamlAST(base, ours, theirs)
	case ".erl", ".hrl", ".escript":
		return mergeErlangAST(base, ours, theirs)
	case ".scm":
		return mergeSchemeAST(base, ours, theirs)
	case ".nix":
		return mergeNixAST(base, ours, theirs)
	case ".json":
		return mergeJSON(base, ours, theirs)
	case ".yaml", ".yml":
		return mergeYAML(base, ours, theirs)
	case ".proto":
		return mergeProto(base, ours, theirs)
	case ".toml":
		return mergeTOML(base, ours, theirs)
	case ".tf", ".hcl", ".tfvars":
		return mergeHCL(base, ours, theirs)
	case ".ini", ".cfg":
		return mergeINI(base, ours, theirs)
	case ".properties":
		return mergeProperties(base, ours, theirs)
	case ".xml", ".xhtml":
		return mergeXML(base, ours, theirs)
	case ".html", ".htm":
		return mergeHTML(base, ours, theirs)
	case ".md":
		return mergeMarkdown(base, ours, theirs)
	default:
		return nil, false
	}
}

func isGoSumPath(lowerBase string) bool {
	return lowerBase == "go.sum" || lowerBase == "go.work.sum"
}

func isStarlarkPath(origBase, lowerBase, ext string) bool {
	switch origBase {
	case "BUILD", "WORKSPACE", "BUCK", "PACKAGE":
		return true
	}
	if lowerBase == "build.bazel" || lowerBase == "workspace.bazel" {
		return true
	}
	switch ext {
	case ".bzl", ".bxl", ".bazel", ".star", ".sky":
		return true
	}
	return false
}

func isMakePath(lowerBase, ext string) bool {
	return lowerBase == "makefile" || lowerBase == "gnumakefile" || ext == ".mk"
}

func isCMakePath(lowerBase, ext string) bool {
	return lowerBase == "cmakelists.txt" || ext == ".cmake"
}

func isPipRequirementsPath(lowerBase string) bool {
	if lowerBase == "requirements.txt" {
		return true
	}
	return (strings.HasPrefix(lowerBase, "requirements-") || strings.HasPrefix(lowerBase, "requirements_")) &&
		strings.HasSuffix(lowerBase, ".txt")
}

func isJSONCPath(normPath, lowerBase string) bool {
	if strings.HasSuffix(lowerBase, ".jsonc") {
		return true
	}
	if lowerBase == "tsconfig.json" || lowerBase == "jsconfig.json" {
		return true
	}
	if strings.HasPrefix(lowerBase, "tsconfig.") && strings.HasSuffix(lowerBase, ".json") {
		return true
	}
	if strings.HasSuffix(lowerBase, ".json") {
		dir := strings.ToLower(path.Dir(normPath))
		if path.Base(dir) == ".vscode" {
			return true
		}
	}
	return false
}

package merge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"path"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// ValidateMerged checks whether a merged file (for example, the output of a
// textually clean 3-way line merge or structured auto-merge) introduces a
// syntax error or semantic hazard that was NOT already present in base.
//
// It returns ("", true) when safe (or when the file format is unsupported, when
// base itself was already invalid/unparseable, or when only one side changed).
// Otherwise it returns a concise human- and agent-readable reason and false.
func ValidateMerged(filePath string, base, ours, theirs, merged []byte) (reason string, ok bool) {
	if len(merged) == 0 {
		return "", true
	}
	// If only one side changed (or both sides made identical edits), there is no
	// concurrent two-sided merge hazard to reject.
	if bytes.Equal(base, ours) || bytes.Equal(base, theirs) || bytes.Equal(ours, theirs) {
		return "", true
	}

	normPath := strings.ReplaceAll(filePath, "\\", "/")
	origBase := path.Base(normPath)
	baseName := strings.ToLower(origBase)
	ext := strings.ToLower(path.Ext(baseName))
	if baseName == "go.mod" {
		return validateGoModMerged(base, merged)
	}
	if isGoSumPath(baseName) {
		return validateGoSumMerged(base, merged)
	}
	if isStarlarkPath(origBase, baseName, ext) {
		return validateStarlarkMerged(base, ours, theirs, merged)
	}
	if isMakePath(baseName, ext) {
		return validateMakeMerged(base, ours, theirs, merged)
	}
	if isCMakePath(baseName, ext) {
		return validateCMakeMerged(base, ours, theirs, merged)
	}
	if isPipRequirementsPath(baseName) {
		return validatePipMerged(base, ours, theirs, merged)
	}
	if baseName == "pkgbuild" {
		return validateBashMerged(base, ours, theirs, merged)
	}
	if baseName == ".rprofile" {
		return validateRLangMerged(base, ours, theirs, merged)
	}
	if isJSONCPath(normPath, baseName) {
		return validateJSONCMerged(base, merged)
	}
	switch ext {
	case ".proto":
		return validateProtoMerged(base, merged)
	case ".go":
		return validateGoMerged(filePath, base, merged)
	case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
		return validateTSJSMerged(filePath, base, ours, theirs, merged)
	case ".py", ".pyi":
		return validatePythonMerged(filePath, base, ours, theirs, merged)
	case ".rs":
		return validateRustMerged(base, ours, theirs, merged)
	case ".java":
		return validateJavaMerged(base, ours, theirs, merged)
	case ".cs":
		return validateCSharpMerged(base, ours, theirs, merged)
	case ".c", ".h", ".cc", ".cpp", ".cxx", ".hpp", ".hh", ".hxx":
		return validateCppMerged(base, ours, theirs, merged)
	case ".kt", ".kts", ".swift", ".dart", ".scala", ".sbt",
		".php", ".phtml", ".php3", ".php4", ".php5", ".phps", ".phpt",
		".sol", ".gleam", ".qml", ".sv", ".svh", ".dts":
		return validateBraceLangMerged(ext, base, ours, theirs, merged)
	case ".rb":
		return validateRubyMerged(base, ours, theirs, merged)
	case ".ex", ".exs":
		return validateElixirMerged(base, ours, theirs, merged)
	case ".lua":
		return validateLuaMerged(base, ours, theirs, merged)
	case ".sh", ".bash":
		return validateBashMerged(base, ours, theirs, merged)
	case ".r":
		return validateRLangMerged(base, ours, theirs, merged)
	case ".m":
		return validateMatlabMerged(base, ours, theirs, merged)
	case ".f", ".for", ".f90":
		return validateFortranMerged(filePath, base, ours, theirs, merged)
	case ".hs":
		return validateHaskellMerged(base, ours, theirs, merged)
	case ".ml", ".mli":
		return validateOCamlMerged(base, ours, theirs, merged)
	case ".erl", ".hrl", ".escript":
		return validateErlangMerged(base, ours, theirs, merged)
	case ".scm":
		return validateSchemeMerged(base, ours, theirs, merged)
	case ".nix":
		return validateNixMerged(base, ours, theirs, merged)
	case ".json":
		return validateJSONMerged(base, merged)
	case ".yaml", ".yml":
		return validateYAMLMerged(base, merged)
	case ".toml":
		return validateTOMLMerged(base, merged)
	case ".tf", ".hcl", ".tfvars":
		return validateHCLMerged(base, ours, theirs, merged)
	case ".ini", ".cfg":
		return validateINIMerged(base, ours, theirs, merged)
	case ".properties":
		return validatePropertiesMerged(base, ours, theirs, merged)
	case ".xml", ".xhtml":
		return validateXMLMerged(base, merged)
	case ".html", ".htm":
		return validateHTMLMerged(base, ours, theirs, merged)
	case ".md":
		return validateMarkdownMerged(base, merged)
	default:
		return "", true
	}
}

func findNewDuplicate(baseCounts, mergedCounts map[string]int) (string, bool) {
	// Deterministic selection: pick lexicographically smallest newly duplicated symbol.
	dup := ""
	for sym, cnt := range mergedCounts {
		if cnt > 1 && cnt > baseCounts[sym] {
			if dup == "" || sym < dup {
				dup = sym
			}
		}
	}
	if dup != "" {
		return dup, true
	}
	return "", false
}

// ---------------------------------------------------------------------------
// Protobuf (.proto)
// ---------------------------------------------------------------------------

func validateProtoMerged(base, merged []byte) (string, bool) {
	bFile, bOK := parseProtoRaw(base)
	if !bOK || !validateProtoFile(bFile) {
		return "", true
	}
	mFile, mOK := parseProtoRaw(merged)
	if !mOK {
		return "protobuf: merged output has syntax error", false
	}
	if reason, ok := validateProtoFileReason(mFile); !ok {
		return reason, false
	}
	if !validateProtoFile(mFile) {
		return "protobuf: merged output violates protobuf semantic invariants", false
	}
	return "", true
}

func validateProtoFileReason(f *protoFile) (string, bool) {
	seenImports := map[string]struct{}{}
	for _, imp := range f.imports {
		if _, dup := seenImports[imp.path]; dup {
			return fmt.Sprintf("protobuf: duplicate import %q", imp.path), false
		}
		seenImports[imp.path] = struct{}{}
	}

	seenTopKeys := map[string]struct{}{}
	seenTopSymbols := map[string]struct{}{}
	for _, d := range f.decls {
		if _, dup := seenTopKeys[d.key]; dup {
			return fmt.Sprintf("protobuf: duplicate top-level declaration %q", d.key), false
		}
		seenTopKeys[d.key] = struct{}{}
		switch d.kind {
		case pitemMessage:
			if _, dup := seenTopSymbols[d.name]; dup {
				return fmt.Sprintf("protobuf: duplicate top-level symbol %q", d.name), false
			}
			seenTopSymbols[d.name] = struct{}{}
			if reason, ok := validateProtoMessageReason(d, d.name); !ok {
				return reason, false
			}
		case pitemEnum:
			if _, dup := seenTopSymbols[d.name]; dup {
				return fmt.Sprintf("protobuf: duplicate top-level symbol %q", d.name), false
			}
			seenTopSymbols[d.name] = struct{}{}
			if reason, ok := validateProtoEnumReason(d, d.name); !ok {
				return reason, false
			}
		case pitemService:
			if _, dup := seenTopSymbols[d.name]; dup {
				return fmt.Sprintf("protobuf: duplicate top-level symbol %q", d.name), false
			}
			seenTopSymbols[d.name] = struct{}{}
			if reason, ok := validateProtoServiceReason(d); !ok {
				return reason, false
			}
		}
	}
	return "", true
}

func validateProtoServiceReason(svc *protoItem) (string, bool) {
	seenKeys := map[string]struct{}{}
	seenRPC := map[string]struct{}{}
	for _, c := range svc.children {
		if _, dup := seenKeys[c.key]; dup {
			return fmt.Sprintf("protobuf: duplicate item %q in service %s", c.key, svc.name), false
		}
		seenKeys[c.key] = struct{}{}
		if c.kind == pitemRPC {
			if _, dup := seenRPC[c.name]; dup {
				return fmt.Sprintf("protobuf: duplicate rpc %q in service %s", c.name, svc.name), false
			}
			seenRPC[c.name] = struct{}{}
		}
	}
	return "", true
}

func validateProtoEnumReason(en *protoItem, scope string) (string, bool) {
	seenKeys := map[string]struct{}{}
	seenValNames := map[string]struct{}{}
	seenTags := map[int64]string{}
	var resRanges []protoTagRange
	resNames := map[string]struct{}{}
	allowAlias := false

	for _, c := range en.children {
		if _, dup := seenKeys[c.key]; dup {
			return fmt.Sprintf("protobuf: duplicate item %q in enum %s", c.key, scope), false
		}
		seenKeys[c.key] = struct{}{}
		if c.kind == pitemOption && c.isAllowAliasTrue {
			allowAlias = true
		}
		if c.kind == pitemReserved {
			resRanges = append(resRanges, c.reservedRanges...)
			for _, rn := range c.reservedNames {
				if _, dup := resNames[rn]; dup {
					return fmt.Sprintf("protobuf: duplicate reserved name %q in enum %s", rn, scope), false
				}
				resNames[rn] = struct{}{}
			}
		}
	}
	if rangesOverlap(resRanges) {
		return fmt.Sprintf("protobuf: overlapping reserved tag ranges in enum %s", scope), false
	}

	for _, c := range en.children {
		if c.kind != pitemEnumValue {
			continue
		}
		if _, dup := seenValNames[c.name]; dup {
			return fmt.Sprintf("protobuf: duplicate enum value %q in enum %s", c.name, scope), false
		}
		seenValNames[c.name] = struct{}{}
		if _, reserved := resNames[c.name]; reserved {
			return fmt.Sprintf("protobuf: enum value %q reuses reserved name in enum %s", c.name, scope), false
		}
		if tagInRanges(c.tag, resRanges) {
			return fmt.Sprintf("protobuf: enum value %q reuses reserved tag %d in enum %s", c.name, c.tag, scope), false
		}
		if !allowAlias {
			if prev, dup := seenTags[c.tag]; dup {
				return fmt.Sprintf("protobuf: duplicate enum tag %d in enum %s (%q and %q)", c.tag, scope, prev, c.name), false
			}
		}
		seenTags[c.tag] = c.name
	}
	return "", true
}

func validateProtoMessageReason(msg *protoItem, scope string) (string, bool) {
	seenKeys := map[string]struct{}{}
	seenFieldNames := map[string]struct{}{}
	seenTags := map[int64]string{}
	seenNestedTypes := map[string]struct{}{}
	var resRanges []protoTagRange
	var extRanges []protoTagRange
	resNames := map[string]struct{}{}

	for _, c := range msg.children {
		if _, dup := seenKeys[c.key]; dup {
			return fmt.Sprintf("protobuf: duplicate item %q in message %s", c.key, scope), false
		}
		seenKeys[c.key] = struct{}{}
		switch c.kind {
		case pitemReserved:
			resRanges = append(resRanges, c.reservedRanges...)
			for _, rn := range c.reservedNames {
				if _, dup := resNames[rn]; dup {
					return fmt.Sprintf("protobuf: duplicate reserved name %q in message %s", rn, scope), false
				}
				resNames[rn] = struct{}{}
			}
		case pitemExtensions:
			extRanges = append(extRanges, c.reservedRanges...)
		}
	}
	if rangesOverlap(resRanges) {
		return fmt.Sprintf("protobuf: overlapping reserved ranges in message %s", scope), false
	}
	if rangesOverlap(extRanges) {
		return fmt.Sprintf("protobuf: overlapping extensions ranges in message %s", scope), false
	}

	checkField := func(name string, tag int64) (string, bool) {
		if tag >= protoResLow && tag <= protoResHigh {
			return fmt.Sprintf("protobuf: field %q in message %s uses reserved range tag %d (19000..19999)", name, scope, tag), false
		}
		if tag < 1 || tag > protoMaxFieldTag {
			return fmt.Sprintf("protobuf: field %q in message %s has out-of-range tag %d", name, scope, tag), false
		}
		if _, dup := seenFieldNames[name]; dup {
			return fmt.Sprintf("protobuf: duplicate field name %q in message %s", name, scope), false
		}
		seenFieldNames[name] = struct{}{}
		if prev, dup := seenTags[tag]; dup {
			return fmt.Sprintf("protobuf: duplicate field tag %d in message %s (fields %q and %q)", tag, scope, prev, name), false
		}
		seenTags[tag] = name
		if _, reserved := resNames[name]; reserved {
			return fmt.Sprintf("protobuf: field %q reuses reserved name in message %s", name, scope), false
		}
		if tagInRanges(tag, resRanges) {
			return fmt.Sprintf("protobuf: field %q reuses reserved tag %d in message %s", name, tag, scope), false
		}
		if tagInRanges(tag, extRanges) {
			return fmt.Sprintf("protobuf: field %q uses extension tag %d in message %s", name, tag, scope), false
		}
		return "", true
	}

	for _, c := range msg.children {
		switch c.kind {
		case pitemField, pitemMapField:
			if reason, ok := checkField(c.name, c.tag); !ok {
				return reason, false
			}
		case pitemOneof:
			if _, dup := seenFieldNames[c.name]; dup {
				return fmt.Sprintf("protobuf: duplicate field/oneof name %q in message %s", c.name, scope), false
			}
			if _, reserved := resNames[c.name]; reserved {
				return fmt.Sprintf("protobuf: oneof %q reuses reserved name in message %s", c.name, scope), false
			}
			seenFieldNames[c.name] = struct{}{}
			seenOneofKeys := map[string]struct{}{}
			for _, oc := range c.children {
				if _, dup := seenOneofKeys[oc.key]; dup {
					return fmt.Sprintf("protobuf: duplicate item %q in oneof %s.%s", oc.key, scope, c.name), false
				}
				seenOneofKeys[oc.key] = struct{}{}
				if oc.kind == pitemField {
					if reason, ok := checkField(oc.name, oc.tag); !ok {
						return reason, false
					}
				}
			}
		case pitemMessage:
			if _, dup := seenNestedTypes[c.name]; dup {
				return fmt.Sprintf("protobuf: duplicate nested type %q in message %s", c.name, scope), false
			}
			seenNestedTypes[c.name] = struct{}{}
			if reason, ok := validateProtoMessageReason(c, scope+"."+c.name); !ok {
				return reason, false
			}
		case pitemEnum:
			if _, dup := seenNestedTypes[c.name]; dup {
				return fmt.Sprintf("protobuf: duplicate nested enum %q in message %s", c.name, scope), false
			}
			seenNestedTypes[c.name] = struct{}{}
			if reason, ok := validateProtoEnumReason(c, scope+"."+c.name); !ok {
				return reason, false
			}
		}
	}
	return "", true
}

// ---------------------------------------------------------------------------
// Go (.go)
// ---------------------------------------------------------------------------

func validateGoMerged(filePath string, base, merged []byte) (string, bool) {
	fsetB := token.NewFileSet()
	bFile, err := parser.ParseFile(fsetB, filePath, base, 0)
	if err != nil || bFile == nil {
		return "", true
	}
	fsetM := token.NewFileSet()
	mFile, err := parser.ParseFile(fsetM, filePath, merged, 0)
	if err != nil || mFile == nil {
		return fmt.Sprintf("go: merged output has syntax error: %v", err), false
	}

	bCounts := collectGoDeclCounts(fsetB, bFile)
	mCounts := collectGoDeclCounts(fsetM, mFile)
	if dup, found := findNewDuplicate(bCounts, mCounts); found {
		return fmt.Sprintf("go: duplicate top-level declaration %q", dup), false
	}
	return "", true
}

func collectGoDeclCounts(fset *token.FileSet, file *ast.File) map[string]int {
	counts := map[string]int{}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name == nil {
				continue
			}
			name := d.Name.Name
			if name == "_" {
				continue
			}
			if d.Recv != nil && len(d.Recv.List) > 0 {
				recv := canonicalReceiverBaseType(fset, d.Recv.List[0].Type)
				if recv != "" {
					counts["method:"+recv+"."+name]++
				}
				continue
			}
			if name == "init" {
				continue
			}
			counts["pkg:"+name]++

		case *ast.GenDecl:
			if d.Tok == token.IMPORT {
				continue
			}
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					if s.Name != nil && s.Name.Name != "_" {
						counts["pkg:"+s.Name.Name]++
					}
				case *ast.ValueSpec:
					for _, ident := range s.Names {
						if ident != nil && ident.Name != "_" {
							counts["pkg:"+ident.Name]++
						}
					}
				}
			}
		}
	}
	return counts
}

// ---------------------------------------------------------------------------
// TypeScript / JavaScript (.ts, .tsx, .js, .jsx, .mts, .cts, .mjs, .cjs)
// ---------------------------------------------------------------------------

func validateTSJSMerged(filePath string, base, ours, theirs, merged []byte) (string, bool) {
	if !tsPyIsValidTextSource(base) {
		return "", true
	}
	if !tsPyIsValidTextSource(merged) {
		return "ts/js: merged output is not valid UTF-8 text", false
	}
	bNorm, ok := tsPyNormalizeLineEndings(base)
	if !ok {
		return "", true
	}
	mNorm, ok := tsPyNormalizeLineEndings(merged)
	if !ok {
		return "ts/js: merged output has invalid line endings", false
	}
	isJSX := isTSJSXExt(filePath)
	if _, _, ok := lexTSJS(string(bNorm), isJSX); !ok {
		return "", true
	}
	if _, _, ok := lexTSJS(string(mNorm), isJSX); !ok {
		return "ts/js: merged output has syntax or unbalanced delimiter error", false
	}

	bParsed, bOK := parseTSFileForMerge(filePath, bNorm)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseTSFileForMerge(filePath, mNorm)
	if !mOK {
		oNorm, oOK := tsPyNormalizeLineEndings(ours)
		tNorm, tOK := tsPyNormalizeLineEndings(theirs)
		if oOK && tOK {
			_, oParsedOK := parseTSFileForMerge(filePath, oNorm)
			_, tParsedOK := parseTSFileForMerge(filePath, tNorm)
			if oParsedOK && tParsedOK {
				return "ts/js: merged output failed structural parse", false
			}
		}
		return "", true
	}

	bCounts := collectTSDeclCounts(bParsed)
	mCounts := collectTSDeclCounts(mParsed)
	if dup, found := findNewDuplicate(bCounts, mCounts); found {
		return fmt.Sprintf("ts/js: duplicate declaration %q", dup), false
	}
	return "", true
}

func collectTSDeclCounts(f *parsedTSFile) map[string]int {
	counts := map[string]int{}
	for _, d := range f.decls {
		switch d.declKeyword {
		case "interface":
			// TypeScript supports declaration merging for interfaces; do not flag duplicate interfaces.
			continue
		case "function":
			// TypeScript overload signatures (no body) and ambient `declare function` are valid multiples.
			if d.isOverload {
				continue
			}
			for _, sym := range d.symbols {
				counts[sym]++
			}
		case "class":
			for _, sym := range d.symbols {
				if strings.HasPrefix(sym, "value:") || sym == "export:default" {
					counts[sym]++
				}
			}
			// Also inspect class members for duplicate methods/fields (excluding overload signatures).
			if d.kind == tsDeclClass && d.closeBraceOffset > d.openBraceOffset {
				if body, ok := parseTSContainerBody(d.srcBytes[d.openBraceOffset+1:d.closeBraceOffset], d.isJSX, false); ok {
					for _, m := range body.members {
						meta, _ := m.meta.(tsMemberMeta)
						if meta.isOverload || (meta.isMethod && !meta.hasBody) {
							continue
						}
						if m.key == "static_block" {
							continue
						}
						counts[d.key+"::"+m.key]++
					}
				}
			}
		case "enum":
			for _, sym := range d.symbols {
				if strings.HasPrefix(sym, "value:") {
					counts[sym]++
				}
			}
		case "type":
			// Unlike interfaces, duplicate `type Foo = ...` aliases are TS2300 errors.
			for _, sym := range d.symbols {
				counts["typealias:"+strings.TrimPrefix(sym, "type:")]++
			}
		case "const", "let":
			for _, sym := range d.symbols {
				counts[sym]++
			}
		case "default":
			counts["export:default"]++
		}
	}
	return counts
}

// ---------------------------------------------------------------------------
// Python (.py, .pyi)
// ---------------------------------------------------------------------------

func validatePythonMerged(filePath string, base, ours, theirs, merged []byte) (string, bool) {
	if !tsPyIsValidTextSource(base) {
		return "", true
	}
	if !tsPyIsValidTextSource(merged) {
		return "python: merged output is not valid UTF-8 text", false
	}
	bNorm, ok := tsPyNormalizeLineEndings(base)
	if !ok {
		return "", true
	}
	mNorm, ok := tsPyNormalizeLineEndings(merged)
	if !ok {
		return "python: merged output has invalid line endings", false
	}
	if _, ok := lexPythonLogicalLines(string(bNorm)); !ok {
		return "", true
	}
	if _, ok := lexPythonLogicalLines(string(mNorm)); !ok {
		return "python: merged output has syntax or indentation error", false
	}

	bParsed, bOK := parsePyFileForMerge(filePath, bNorm)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parsePyFileForMerge(filePath, mNorm)
	if !mOK {
		oNorm, oOK := tsPyNormalizeLineEndings(ours)
		tNorm, tOK := tsPyNormalizeLineEndings(theirs)
		if oOK && tOK {
			_, oParsedOK := parsePyFileForMerge(filePath, oNorm)
			_, tParsedOK := parsePyFileForMerge(filePath, tNorm)
			if oParsedOK && tParsedOK {
				return "python: merged output has syntax or block-structure error", false
			}
		}
		return "", true
	}

	bCounts := collectPyDeclCounts(bParsed)
	mCounts := collectPyDeclCounts(mParsed)
	if dup, found := findNewDuplicate(bCounts, mCounts); found {
		return fmt.Sprintf("python: duplicate definition %q", dup), false
	}
	return "", true
}

func collectPyDeclCounts(f *parsedPyFile) map[string]int {
	counts := map[string]int{}
	for _, d := range f.decls {
		if d.isOverload || d.key == "sym:_" || d.key == "main_guard" {
			continue
		}
		if d.kind == pyDeclBlock || d.kind == pyDeclAssign {
			counts[d.key]++
		}
		if d.isClass {
			if cls, ok := parsePyClassBody(d.src); ok {
				for _, m := range cls.members {
					meta, _ := m.meta.(pyClassMemberMeta)
					if meta.isOverload || meta.isControlFlow {
						continue
					}
					if m.key == "assign:_" || strings.HasPrefix(m.key, "placeholder:") {
						continue
					}
					counts[d.key+"::"+m.key]++
				}
			}
		}
	}
	return counts
}

// ---------------------------------------------------------------------------
// Rust (.rs)
// ---------------------------------------------------------------------------

func validateRustMerged(base, ours, theirs, merged []byte) (string, bool) {
	if _, ok := lexRust(base); !ok {
		return "", true
	}
	if _, ok := lexRust(merged); !ok {
		return "rust: merged output has syntax or unbalanced delimiter error", false
	}
	bParsed, bOK := parseRustFileForMerge(base)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseRustFileForMerge(merged)
	if !mOK {
		_, oParsedOK := parseRustFileForMerge(ours)
		_, tParsedOK := parseRustFileForMerge(theirs)
		if oParsedOK && tParsedOK {
			return "rust: merged output failed structural parse", false
		}
		return "", true
	}

	bCounts := collectRustDeclCounts(bParsed)
	mCounts := collectRustDeclCounts(mParsed)
	if dup, found := findNewDuplicate(bCounts, mCounts); found {
		return fmt.Sprintf("rust: duplicate item %q", dup), false
	}
	return "", true
}

func collectRustDeclCounts(f *parsedRustFile) map[string]int {
	counts := map[string]int{}
	for _, d := range f.decls {
		if meta, ok := d.meta.(rustItemMeta); ok && meta.hasCfg {
			continue
		}
		if bm, ok := d.meta.(rustBlockMeta); ok {
			if bm.hasCfg {
				continue
			}
			// Multiple inherent `impl Foo` blocks are legal in Rust, so only count
			// `trait:` at top level and validate associated items per impl/trait scope.
			if bm.kind == "trait" {
				counts[d.key]++
			}
			if bm.closeBraceOffset > bm.openBraceOffset {
				if body, ok := parseRustBlockBody(bm.src[bm.openBraceOffset+1 : bm.closeBraceOffset]); ok {
					for _, item := range body.items {
						im, _ := item.meta.(rustItemMeta)
						if im.hasCfg || im.isMacro {
							continue
						}
						if item.key == "const:_" {
							continue
						}
						counts[d.key+"::"+item.key]++
					}
				}
			}
			continue
		}
		// Macro invocations and extern blocks can legally repeat at top level.
		if strings.HasPrefix(d.key, "macro:") || strings.HasPrefix(d.key, "extern:") || d.key == "const:_" {
			continue
		}
		counts[d.key]++
	}
	return counts
}

// ---------------------------------------------------------------------------
// Java (.java)
// ---------------------------------------------------------------------------

func validateJavaMerged(base, ours, theirs, merged []byte) (string, bool) {
	if _, ok := lexJavaCSharp(base, false); !ok {
		return "", true
	}
	if _, ok := lexJavaCSharp(merged, false); !ok {
		return "java: merged output has syntax or unbalanced delimiter error", false
	}
	bParsed, bOK := parseJavaFileForMerge(base)
	if !bOK {
		return "", true
	}
	mParsed, mOK := parseJavaFileForMerge(merged)
	if !mOK {
		_, oParsedOK := parseJavaFileForMerge(ours)
		_, tParsedOK := parseJavaFileForMerge(theirs)
		if oParsedOK && tParsedOK {
			return "java: merged output failed structural parse", false
		}
		return "", true
	}

	bCounts := collectJavaDeclCounts(bParsed.decls, "")
	mCounts := collectJavaDeclCounts(mParsed.decls, "")
	if dup, found := findNewDuplicate(bCounts, mCounts); found {
		return fmt.Sprintf("java: duplicate declaration %q", dup), false
	}
	return "", true
}

func collectJavaDeclCounts(decls []systemsDecl, prefix string) map[string]int {
	counts := map[string]int{}
	var walk func(items []systemsDecl, scope string)
	walk = func(items []systemsDecl, scope string) {
		for _, d := range items {
			k := d.key
			if scope != "" {
				k = scope + "::" + k
			}
			counts[k]++
			if tm, ok := d.meta.(javaTypeMeta); ok && tm.closeBraceOffset > tm.openBraceOffset {
				if body, ok := parseJavaTypeBody(tm); ok {
					walk(body.members, k)
				}
			}
		}
	}
	walk(decls, prefix)
	return counts
}

// ---------------------------------------------------------------------------
// C# (.cs)
// ---------------------------------------------------------------------------

func validateCSharpMerged(base, ours, theirs, merged []byte) (string, bool) {
	if _, ok := lexJavaCSharp(base, true); !ok {
		return "", true
	}
	if _, ok := lexJavaCSharp(merged, true); !ok {
		return "csharp: merged output has syntax or unbalanced delimiter error", false
	}
	bParsed, bOK := parseCSharpFileForMerge(base)
	if !bOK || bParsed.hasBodyPreproc {
		return "", true
	}
	mParsed, mOK := parseCSharpFileForMerge(merged)
	if !mOK {
		_, oParsedOK := parseCSharpFileForMerge(ours)
		_, tParsedOK := parseCSharpFileForMerge(theirs)
		if oParsedOK && tParsedOK {
			return "csharp: merged output failed structural parse", false
		}
		return "", true
	}
	if mParsed.hasBodyPreproc {
		return "", true
	}

	bCounts := collectCSharpDeclCounts(bParsed.decls)
	mCounts := collectCSharpDeclCounts(mParsed.decls)
	if dup, found := findNewDuplicate(bCounts, mCounts); found {
		return fmt.Sprintf("csharp: duplicate declaration %q", dup), false
	}
	return "", true
}

func collectCSharpDeclCounts(decls []systemsDecl) map[string]int {
	counts := map[string]int{}
	var walk func(items []systemsDecl, scope string)
	walk = func(items []systemsDecl, scope string) {
		for _, d := range items {
			cm, isContainer := d.meta.(csContainerMeta)
			k := d.key
			if scope != "" {
				k = scope + "::" + k
			}
			// Multiple `namespace Foo {}` blocks and `partial` types are valid in C#.
			isPartial := isContainer && strings.Contains(" "+cm.headerNorm+" ", " partial ")
			if !(isContainer && (cm.isNamespace || isPartial)) {
				counts[k]++
			}
			if isContainer && cm.closeBraceOffset > cm.openBraceOffset {
				if cm.isNamespace {
					inner := cm.src[cm.openBraceOffset+1 : cm.closeBraceOffset]
					if toks, ok := lexJavaCSharp(inner, true); ok {
						if sub, _, _, _, ok := parseCSharpDecls(inner, toks, 0, 0, false); ok {
							walk(sub, k)
						}
					}
				} else {
					if members, _, ok := parseCSharpTypeMembersInternal(cm, true); ok {
						walk(members, k)
					}
				}
			}
		}
	}
	walk(decls, "")
	return counts
}

// ---------------------------------------------------------------------------
// C / C++ (.c, .h, .cc, .cpp, .cxx, .hpp, .hh, .hxx)
// ---------------------------------------------------------------------------

func validateCppMerged(base, ours, theirs, merged []byte) (string, bool) {
	if _, ok := lexCpp(base); !ok {
		return "", true
	}
	if _, ok := lexCpp(merged); !ok {
		return "c/c++: merged output has syntax or unbalanced delimiter error", false
	}
	bParsed, bOK := parseCppFileForMerge(base)
	if !bOK || bParsed.hasBodyPreproc {
		return "", true
	}
	mParsed, mOK := parseCppFileForMerge(merged)
	if !mOK {
		_, oParsedOK := parseCppFileForMerge(ours)
		_, tParsedOK := parseCppFileForMerge(theirs)
		if oParsedOK && tParsedOK {
			return "c/c++: merged output failed structural parse", false
		}
		return "", true
	}
	if mParsed.hasBodyPreproc {
		return "", true
	}

	bCounts := collectCppDeclCounts(bParsed.decls)
	mCounts := collectCppDeclCounts(mParsed.decls)
	if dup, found := findNewDuplicate(bCounts, mCounts); found {
		return fmt.Sprintf("c/c++: duplicate definition %q", dup), false
	}
	return "", true
}

func collectCppDeclCounts(decls []systemsDecl) map[string]int {
	counts := map[string]int{}
	var walk func(items []systemsDecl, scope string)
	walk = func(items []systemsDecl, scope string) {
		for _, d := range items {
			cm, isContainer := d.meta.(cppContainerMeta)
			k := d.key
			if scope != "" {
				k = scope + "::" + k
			}
			if isContainer && (cm.kind == "namespace" || cm.kind == "extern") {
				if cm.closeBraceOffset > cm.openBraceOffset {
					inner := cm.src[cm.openBraceOffset+1 : cm.closeBraceOffset]
					if toks, ok := lexCpp(inner); ok {
						if sub, _, _, _, ok := parseCppDecls(inner, toks, 0, 0); ok {
							walk(sub, k)
						}
					}
				}
				continue
			}
			// Forward declarations and using directives can legitimately repeat in C/C++.
			if strings.HasPrefix(d.key, "fn_decl:") || strings.HasPrefix(d.key, "using:") || strings.HasPrefix(d.key, "fwd:") {
				continue
			}
			counts[k]++
		}
	}
	walk(decls, "")
	return counts
}

// ---------------------------------------------------------------------------
// JSON / JSONC / YAML / TOML / go.mod / HCL
// ---------------------------------------------------------------------------

func validateJSONMerged(base, merged []byte) (string, bool) {
	if _, ok := validateJSONStrict(base); !ok {
		return "", true
	}
	return validateJSONStrict(merged)
}

func validateJSONStrict(data []byte) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if reason, ok := validateJSONValue(dec, "$"); !ok {
		return reason, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return "json: trailing tokens after root value", false
	}
	return "", true
}

func validateJSONValue(dec *json.Decoder, curPath string) (string, bool) {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Sprintf("json: syntax error at %s: %v", curPath, err), false
	}
	if delim, ok := tok.(json.Delim); ok {
		switch delim {
		case '{':
			seen := map[string]struct{}{}
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return fmt.Sprintf("json: syntax error at %s: %v", curPath, err), false
				}
				key, ok := keyTok.(string)
				if !ok {
					return fmt.Sprintf("json: non-string object key at %s", curPath), false
				}
				if _, dup := seen[key]; dup {
					return fmt.Sprintf("json: duplicate key %q at %s", key, curPath), false
				}
				seen[key] = struct{}{}
				if reason, ok := validateJSONValue(dec, curPath+"."+key); !ok {
					return reason, false
				}
			}
			endTok, err := dec.Token()
			if err != nil || endTok != json.Delim('}') {
				return fmt.Sprintf("json: unclosed object at %s", curPath), false
			}
		case '[':
			idx := 0
			for dec.More() {
				if reason, ok := validateJSONValue(dec, fmt.Sprintf("%s[%d]", curPath, idx)); !ok {
					return reason, false
				}
				idx++
			}
			endTok, err := dec.Token()
			if err != nil || endTok != json.Delim(']') {
				return fmt.Sprintf("json: unclosed array at %s", curPath), false
			}
		}
	}
	return "", true
}

func validateJSONCMerged(base, merged []byte) (string, bool) {
	if _, ok := parseJSONC(base); !ok {
		return "", true
	}
	if _, ok := parseJSONC(merged); !ok {
		return "jsonc: merged output has syntax error or duplicate key", false
	}
	return "", true
}

func validateYAMLMerged(base, merged []byte) (string, bool) {
	if _, ok := validateYAMLDocs(base); !ok {
		return "", true
	}
	return validateYAMLDocs(merged)
}

func validateYAMLDocs(data []byte) (string, bool) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	docIdx := 0
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Sprintf("yaml: syntax error: %v", err), false
		}
		prefix := "$"
		if docIdx > 0 {
			prefix = fmt.Sprintf("$[%d]", docIdx)
		}
		if reason, ok := checkYAMLDuplicateKeys(&doc, prefix); !ok {
			return reason, false
		}
		docIdx++
	}
	return "", true
}

func checkYAMLDuplicateKeys(n *yaml.Node, curPath string) (string, bool) {
	if n == nil {
		return "", true
	}
	switch n.Kind {
	case yaml.DocumentNode:
		for _, child := range n.Content {
			if reason, ok := checkYAMLDuplicateKeys(child, curPath); !ok {
				return reason, false
			}
		}
	case yaml.MappingNode:
		if len(n.Content)%2 != 0 {
			return fmt.Sprintf("yaml: malformed mapping at %s", curPath), false
		}
		seen := make(map[string]struct{}, len(n.Content)/2)
		for i := 0; i < len(n.Content); i += 2 {
			k := n.Content[i]
			v := n.Content[i+1]
			if k.Kind == yaml.ScalarNode && k.Tag != "!!merge" && k.Value != "<<" {
				keyID := k.Tag + "\x00" + k.Value
				if _, dup := seen[keyID]; dup {
					return fmt.Sprintf("yaml: duplicate key %q at %s", k.Value, curPath), false
				}
				seen[keyID] = struct{}{}
			}
			childPath := curPath
			if k.Kind == yaml.ScalarNode {
				childPath = curPath + "." + k.Value
			}
			if reason, ok := checkYAMLDuplicateKeys(v, childPath); !ok {
				return reason, false
			}
		}
	case yaml.SequenceNode:
		for i, child := range n.Content {
			if reason, ok := checkYAMLDuplicateKeys(child, fmt.Sprintf("%s[%d]", curPath, i)); !ok {
				return reason, false
			}
		}
	}
	return "", true
}

func validateTOMLMerged(base, merged []byte) (string, bool) {
	if _, ok := parseTOML(base); !ok {
		return "", true
	}
	if _, ok := parseTOML(merged); !ok {
		return "toml: merged output has syntax error or duplicate key/table", false
	}
	return "", true
}

func validateGoModMerged(base, merged []byte) (string, bool) {
	bMod, bOK := parseGoModInternal(base, true)
	if !bOK {
		return "", true
	}
	mMod, mOK := parseGoModInternal(merged, true)
	if !mOK {
		return "go.mod: merged output has syntax error or duplicate singleton directive", false
	}
	bCounts := collectGoModDirectiveCounts(bMod)
	mCounts := collectGoModDirectiveCounts(mMod)
	if dup, found := findNewDuplicate(bCounts, mCounts); found {
		return fmt.Sprintf("go.mod: duplicate directive %q", dup), false
	}
	return "", true
}

func collectGoModDirectiveCounts(m *parsedGoMod) map[string]int {
	counts := map[string]int{}
	for _, r := range m.requires {
		counts["require:"+r.path]++
	}
	for _, r := range m.replaces {
		k := "replace:" + r.oldPath
		if r.oldVersion != "" {
			k += "@" + r.oldVersion
		}
		counts[k]++
	}
	for _, e := range m.excludes {
		counts["exclude:"+e.path+"@"+e.version]++
	}
	for _, t := range m.tools {
		counts["tool:"+t.path]++
	}
	for _, g := range m.godebugs {
		counts["godebug:"+g.key]++
	}
	return counts
}

func lexHCLBalanced(data []byte) bool {
	if !utf8.Valid(data) {
		return false
	}
	src := strings.ReplaceAll(string(data), "\r\n", "\n")
	src = strings.TrimPrefix(src, "\xef\xbb\xbf")
	if strings.TrimSpace(src) == "" {
		return true
	}
	tokens, ok := lexHCL(src)
	if !ok {
		return false
	}
	var stack []byte
	for _, tok := range tokens {
		if tok.kind != htokSym {
			continue
		}
		switch tok.raw {
		case "{":
			stack = append(stack, '}')
		case "[":
			stack = append(stack, ']')
		case "(":
			stack = append(stack, ')')
		case "}", "]", ")":
			if len(stack) == 0 || stack[len(stack)-1] != tok.raw[0] {
				return false
			}
			stack = stack[:len(stack)-1]
		}
	}
	return len(stack) == 0
}

func validateHCLMerged(base, ours, theirs, merged []byte) (string, bool) {
	if !lexHCLBalanced(base) {
		return "", true
	}
	if !lexHCLBalanced(merged) {
		return "hcl: merged output has syntax or unbalanced delimiter error", false
	}
	if _, ok := parseHCL(base); !ok {
		return "", true
	}
	if _, ok := parseHCL(merged); !ok {
		_, oOK := parseHCL(ours)
		_, tOK := parseHCL(theirs)
		if oOK && tOK {
			return "hcl: merged output has syntax error or duplicate block/attribute", false
		}
		return "", true
	}
	return "", true
}

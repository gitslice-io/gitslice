package merge

// braceLang identifies one of the 10 brace-delimited / structured languages
// supported by the profile-driven structural auto-merger.
type braceLang int

const (
	braceLangUnknown braceLang = iota
	braceLangKotlin
	braceLangSwift
	braceLangDart
	braceLangScala
	braceLangPHP
	braceLangSolidity
	braceLangGleam
	braceLangQML
	braceLangSystemVerilog
	braceLangDTS
)

type braceLangProfile struct {
	lang braceLang
	name string

	// Lexer configuration flags.
	hasBlockComments    bool // /* ... */
	nestedBlockComments bool // /* ... /* ... */ ... */
	hasHashComments     bool // # ... (PHP, excluding #[...])
	hasSingleQuoteStr   bool // '...' as string (Dart, PHP, Solidity, QML)
	hasCharLiteral      bool // '...' as single-char literal (Kotlin, Scala, DTS)
	hasScalaSymbolLit   bool // 'symbol in Scala 2
	hasTripleQuoteStr   bool // """...""" (Kotlin, Swift, Dart, Scala)
	hasTripleSingleStr  bool // '''...''' (Dart)
	hasMultilineQuotes  bool // "..." / '...' may span newlines (PHP, Gleam)
	hasBacktickIdent    bool // `ident` (Kotlin, Swift, Scala)
	hasBacktickTemplate bool // `...${...}...` (QML)
	hasDollarInterp     bool // ${...} interpolation inside strings (Kotlin, Dart, Scala, QML)
	hasSwiftStrings     bool // #"..."# and \(...) interpolation (Swift)
	hasDartRawStrings   bool // r'...', r"...", r'''...''', r"""...""" (Dart)
	hasPHPEnvelope      bool // requires clean <?php start, forbids mixed HTML/PHP
	hasDollarIdent      bool // $ident (PHP, SV system tasks, Kotlin/Scala/QML)
	hasSwiftPreproc     bool // #if / #elseif / #else / #endif at line start
	hasDTSPreproc       bool // #include / #ifdef / #if / ... at line start (excluding #prop-name)
	hasSVBacktick       bool // `include / `ifdef / `timescale / `MACRO (SystemVerilog)
	hasSVSizedLiterals  bool // 8'hFF, '0, '{...} (SystemVerilog; ' is never char/string)
	hasBackslashIdent   bool // \escaped_ident in SV, or \ namespace separator in PHP
	allowUnicodeIdent   bool // allow UTF-8 letters in identifiers

	// Structural configuration flags.
	semicolonOptional   bool // statements/decls do not require trailing ';'
	containerEndsSemi   bool // container closing delimiter is "};" (DTS)
	keywordEndContainer bool // container ends with endmodule/endclass/... (SV)
}

func braceProfileForExt(ext string) (braceLangProfile, bool) {
	switch ext {
	case ".kt", ".kts":
		return braceLangProfile{
			lang:                braceLangKotlin,
			name:                "kotlin",
			hasBlockComments:    true,
			nestedBlockComments: true,
			hasCharLiteral:      true,
			hasTripleQuoteStr:   true,
			hasBacktickIdent:    true,
			hasDollarInterp:     true,
			allowUnicodeIdent:   true,
			semicolonOptional:   true,
		}, true
	case ".swift":
		return braceLangProfile{
			lang:                braceLangSwift,
			name:                "swift",
			hasBlockComments:    true,
			nestedBlockComments: true,
			hasTripleQuoteStr:   true,
			hasBacktickIdent:    true,
			hasSwiftStrings:     true,
			hasSwiftPreproc:     true,
			allowUnicodeIdent:   true,
			semicolonOptional:   true,
		}, true
	case ".dart":
		return braceLangProfile{
			lang:               braceLangDart,
			name:               "dart",
			hasBlockComments:   true,
			hasSingleQuoteStr:  true,
			hasTripleQuoteStr:  true,
			hasTripleSingleStr: true,
			hasDollarInterp:    true,
			hasDartRawStrings:  true,
			hasDollarIdent:     true,
			allowUnicodeIdent:  true,
		}, true
	case ".scala", ".sbt":
		return braceLangProfile{
			lang:                braceLangScala,
			name:                "scala",
			hasBlockComments:    true,
			nestedBlockComments: true,
			hasCharLiteral:      true,
			hasScalaSymbolLit:   true,
			hasTripleQuoteStr:   true,
			hasBacktickIdent:    true,
			hasDollarInterp:     true,
			hasDollarIdent:      true,
			allowUnicodeIdent:   true,
			semicolonOptional:   true,
		}, true
	case ".php", ".phtml", ".php3", ".php4", ".php5", ".phps", ".phpt":
		return braceLangProfile{
			lang:               braceLangPHP,
			name:               "php",
			hasBlockComments:   true,
			hasHashComments:    true,
			hasSingleQuoteStr:  true,
			hasMultilineQuotes: true,
			hasPHPEnvelope:     true,
			hasDollarIdent:     true,
			allowUnicodeIdent:  true,
		}, true
	case ".sol":
		return braceLangProfile{
			lang:              braceLangSolidity,
			name:              "solidity",
			hasBlockComments:  true,
			hasSingleQuoteStr: true,
			hasDollarIdent:    true,
		}, true
	case ".gleam":
		return braceLangProfile{
			lang:               braceLangGleam,
			name:               "gleam",
			hasMultilineQuotes: true,
			semicolonOptional:  true,
		}, true
	case ".qml":
		return braceLangProfile{
			lang:                braceLangQML,
			name:                "qml",
			hasBlockComments:    true,
			hasSingleQuoteStr:   true,
			hasBacktickTemplate: true,
			hasDollarInterp:     true,
			hasDollarIdent:      true,
			allowUnicodeIdent:   true,
			semicolonOptional:   true,
		}, true
	case ".sv", ".svh":
		return braceLangProfile{
			lang:                braceLangSystemVerilog,
			name:                "systemverilog",
			hasBlockComments:    true,
			hasDollarIdent:      true,
			hasSVBacktick:       true,
			hasSVSizedLiterals:  true,
			hasBackslashIdent:   true,
			keywordEndContainer: true,
		}, true
	case ".dts":
		return braceLangProfile{
			lang:              braceLangDTS,
			name:              "dts",
			hasBlockComments:  true,
			hasCharLiteral:    true,
			hasDTSPreproc:     true,
			containerEndsSemi: true,
		}, true
	default:
		return braceLangProfile{}, false
	}
}

// braceTokKind classifies tokens produced by the shared brace-family lexer.
type braceTokKind int

const (
	braceTokIdent braceTokKind = iota
	braceTokString
	braceTokChar
	braceTokNumber
	braceTokPunct
	braceTokComment
	braceTokPreproc
	braceTokPHPOpen
	braceTokPHPClose
)

type braceToken struct {
	kind      braceTokKind
	text      string
	directive string // lowercase directive name for braceTokPreproc
	start     int
	end       int
	line      int
}

// braceImportSpec represents a single import/use/export/part/include directive.
type braceImportSpec struct {
	group         int      // ordering bucket (e.g., Dart: 0=import, 1=export, 2=part)
	kind          string   // "import", "export", "part", "use", "include", ...
	key           string   // unique canonical key for 3-way merge
	modulePath    string   // base module/path for selective import merging
	selective     []string // optional sorted selective items (e.g., Gleam .{a, b}, Solidity {A, B}, Scala {C, D})
	alias         string   // optional module alias
	localNames    []string // imported local bindings for collision detection
	wildcardScope string   // non-empty for wildcard imports (e.g., "a.b" for a.b.*)
	raw           string   // canonical statement text (without trailing newline)
	doc           string   // attached leading comments
	comment       string   // trailing same-line comment
}

// braceContainerMeta stores structural metadata for a mergeable container
// (class, struct, interface, trait, object, contract, module, QML item, DTS node).
type braceContainerMeta struct {
	lang         braceLang
	kind         string // "class", "struct", "contract", "module", "node", "qml_root", ...
	name         string
	headerRaw    string // header before opening delimiter (or including ';' for SV)
	headerNorm   string
	openDelim    string // "{" for brace langs, "" for SV (headerRaw already ends with ';')
	closeDelim   string // "}", "};", "endmodule", "endclass", ...
	bodyStart    int    // byte offset into src right after opening delimiter
	bodyEnd      int    // byte offset into src right before closing delimiter
	src          []byte
	indent       string
	hasEnumConst bool // Kotlin/Dart enum with constants before ';'
}

// braceParsedFile holds the structural representation of a brace-family file.
type braceParsedFile struct {
	prof             braceLangProfile
	src              []byte
	header           []byte
	headerMeta       map[string]string // canonical singleton header keys (package, namespace, spdx, pragma:*, ...)
	headerPragmas    []string          // ordered canonical pragma directives (for strict conflict checks)
	importStart      int
	importEnd        int
	importRaw        []byte
	imports          []braceImportSpec
	hasImports       bool
	bodyOffset       int
	postImport       []byte
	decls            []systemsDecl
	trailingClose    string // optional PHP closing "?>" at EOF
	hasUnattached    bool
	hasDupKeys       bool
	hasPreprocHazard bool
}

// braceParsedBody holds the parsed members of a container.
type braceParsedBody struct {
	enumConsts    string
	members       []systemsDecl
	memberIndent  string
	hasUnattached bool
	hasDupKeys    bool
	hasHazard     bool
}

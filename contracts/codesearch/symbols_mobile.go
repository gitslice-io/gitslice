package codesearch

import (
	"regexp"
	"strings"
)

var (
	leadingAttrRe = regexp.MustCompile(`^@[A-Za-z_][A-Za-z0-9_.:]*(?:\([^()]*\))?\s+`)

	ktMods = `(?:(?:public|private|protected|internal|open|final|abstract|sealed|data|inner|annotation|value|inline|noinline|crossinline|suspend|tailrec|operator|infix|override|expect|actual|external|lateinit|const|companion|fun)\s+)*`

	ktEnumClassRe = regexp.MustCompile(`^(?:(?:public|private|protected|internal|expect|actual)\s+)*enum\s+class\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	ktInterfaceRe = regexp.MustCompile(`^` + ktMods + `interface\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	ktClassRe     = regexp.MustCompile(`^` + ktMods + `class\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	ktCompanionRe = regexp.MustCompile(`^(?:(?:public|private|protected|internal)\s+)*companion\s+object(?:\s+([A-Za-z_][A-Za-z0-9_]*))?\b`)
	ktObjectRe    = regexp.MustCompile(`^` + ktMods + `object\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	ktTypeAliasRe = regexp.MustCompile(`^(?:(?:public|private|protected|internal|actual)\s+)*typealias\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	ktConstValRe  = regexp.MustCompile(`^(?:(?:public|private|protected|internal|override)\s+)*const\s+val\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	ktFunRe       = regexp.MustCompile(`^` + ktMods + `fun\s+(?:<[^>]+>\s+)?(?:([A-Za-z_][A-Za-z0-9_<>?.,\s]*)\.)?([A-Za-z_][A-Za-z0-9_]*)\s*(?:<[^>]+>)?\s*\(`)
	swiftMods     = `(?:(?:public|private|fileprivate|internal|open|package|final|static|class|override|mutating|nonmutating|convenience|required|indirect|nonisolated|distributed|async|weak|unowned)\s+)*`
	swiftClassRe  = regexp.MustCompile(`^` + swiftMods + `(?:class|actor)\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	swiftStructRe = regexp.MustCompile(`^` + swiftMods + `struct\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	swiftProtoRe  = regexp.MustCompile(`^` + swiftMods + `protocol\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	swiftEnumRe   = regexp.MustCompile(`^` + swiftMods + `enum\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	swiftExtRe    = regexp.MustCompile(`^` + swiftMods + `extension\s+([A-Za-z_][A-Za-z0-9_.]*)\b`)
	swiftAliasRe  = regexp.MustCompile(`^` + swiftMods + `typealias\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	swiftFuncRe   = regexp.MustCompile(`^` + swiftMods + `func\s+([A-Za-z_][A-Za-z0-9_]*)\s*(?:<[^>]+>)?\s*\(`)
	swiftLetRe    = regexp.MustCompile(`^` + swiftMods + `let\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
)

func stripLeadingAttributes(s string) string {
	cur := strings.TrimSpace(s)
	for i := 0; i < 8; i++ {
		next := leadingAttrRe.ReplaceAllString(cur, "")
		if next == cur {
			break
		}
		cur = strings.TrimSpace(next)
	}
	return cur
}

func extractKotlinSymbols(filePath string, src []byte) []Symbol {
	lines := strings.Split(string(src), "\n")
	var out []Symbol
	inBlock := false
	braceDepth := 0
	type ktScope struct {
		name      string
		bodyDepth int
	}
	var scopes []ktScope
	pendingScope := ""

	currentReceiver := func() string {
		if len(scopes) > 0 && braceDepth == scopes[len(scopes)-1].bodyDepth {
			return scopes[len(scopes)-1].name
		}
		return ""
	}
	atDeclDepth := func() bool {
		return braceDepth == 0 || (len(scopes) > 0 && braceDepth == scopes[len(scopes)-1].bodyDepth)
	}

	for i, raw := range lines {
		code, nextBlock := stripCStyleComments(raw, inBlock)
		inBlock = nextBlock
		trimmed := strings.TrimSpace(code)
		opens, closes := countBraces(code)

		if trimmed != "" {
			decl := stripLeadingAttributes(trimmed)
			if decl != "" && !strings.HasPrefix(decl, "@") && atDeclDepth() {
				recv := currentReceiver()
				matchedDecl := false
				newScopeName := ""

				switch {
				case ktEnumClassRe.MatchString(decl):
					m := ktEnumClassRe.FindStringSubmatch(decl)
					out = append(out, Symbol{Name: m[1], Kind: KindType, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed), Receiver: recv})
					newScopeName = m[1]
					matchedDecl = true
				case ktInterfaceRe.MatchString(decl):
					m := ktInterfaceRe.FindStringSubmatch(decl)
					out = append(out, Symbol{Name: m[1], Kind: KindInterface, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed), Receiver: recv})
					newScopeName = m[1]
					matchedDecl = true
				case ktClassRe.MatchString(decl):
					m := ktClassRe.FindStringSubmatch(decl)
					out = append(out, Symbol{Name: m[1], Kind: KindClass, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed), Receiver: recv})
					newScopeName = m[1]
					matchedDecl = true
				case ktCompanionRe.MatchString(decl):
					m := ktCompanionRe.FindStringSubmatch(decl)
					scopeName := recv
					if len(m) > 1 && m[1] != "" {
						out = append(out, Symbol{Name: m[1], Kind: KindClass, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed), Receiver: recv})
						scopeName = m[1]
					}
					newScopeName = scopeName
					matchedDecl = true
				case ktObjectRe.MatchString(decl):
					m := ktObjectRe.FindStringSubmatch(decl)
					out = append(out, Symbol{Name: m[1], Kind: KindClass, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed), Receiver: recv})
					newScopeName = m[1]
					matchedDecl = true
				case ktTypeAliasRe.MatchString(decl):
					m := ktTypeAliasRe.FindStringSubmatch(decl)
					out = append(out, Symbol{Name: m[1], Kind: KindType, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed), Receiver: recv})
					matchedDecl = true
				case ktConstValRe.MatchString(decl):
					m := ktConstValRe.FindStringSubmatch(decl)
					out = append(out, Symbol{Name: m[1], Kind: KindConst, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed), Receiver: recv})
					matchedDecl = true
				case ktFunRe.MatchString(decl):
					m := ktFunRe.FindStringSubmatch(decl)
					extRecv := strings.TrimSpace(m[1])
					name := m[2]
					if !controlKeywords[name] {
						kind := KindFunction
						symRecv := recv
						if extRecv != "" {
							kind = KindMethod
							symRecv = extRecv
						} else if symRecv != "" {
							kind = KindMethod
						}
						out = append(out, Symbol{Name: name, Kind: kind, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed), Receiver: symRecv})
						matchedDecl = true
					}
				}

				if matchedDecl {
					if newScopeName != "" {
						if opens > closes {
							scopes = append(scopes, ktScope{name: newScopeName, bodyDepth: braceDepth + 1})
							pendingScope = ""
						} else if opens == 0 {
							pendingScope = newScopeName
						} else {
							pendingScope = ""
						}
					} else {
						pendingScope = ""
					}
				} else if pendingScope != "" && opens > closes {
					scopes = append(scopes, ktScope{name: pendingScope, bodyDepth: braceDepth + 1})
					pendingScope = ""
				}
			} else if pendingScope != "" && opens > closes {
				scopes = append(scopes, ktScope{name: pendingScope, bodyDepth: braceDepth + 1})
				pendingScope = ""
			}
		}

		braceDepth += opens - closes
		if braceDepth < 0 {
			braceDepth = 0
		}
		for len(scopes) > 0 && braceDepth < scopes[len(scopes)-1].bodyDepth {
			scopes = scopes[:len(scopes)-1]
		}
	}
	return out
}

func extractSwiftSymbols(filePath string, src []byte) []Symbol {
	lines := strings.Split(string(src), "\n")
	var out []Symbol
	inBlock := false
	braceDepth := 0
	type swScope struct {
		name      string
		bodyDepth int
	}
	var scopes []swScope
	pendingScope := ""

	currentReceiver := func() string {
		if len(scopes) > 0 && braceDepth == scopes[len(scopes)-1].bodyDepth {
			return scopes[len(scopes)-1].name
		}
		return ""
	}
	atDeclDepth := func() bool {
		return braceDepth == 0 || (len(scopes) > 0 && braceDepth == scopes[len(scopes)-1].bodyDepth)
	}

	for i, raw := range lines {
		code, nextBlock := stripCStyleComments(raw, inBlock)
		inBlock = nextBlock
		trimmed := strings.TrimSpace(code)
		opens, closes := countBraces(code)

		if trimmed != "" {
			decl := stripLeadingAttributes(trimmed)
			if decl != "" && !strings.HasPrefix(decl, "@") && atDeclDepth() {
				recv := currentReceiver()
				matchedDecl := false
				newScopeName := ""

				switch {
				case swiftClassRe.MatchString(decl):
					m := swiftClassRe.FindStringSubmatch(decl)
					out = append(out, Symbol{Name: m[1], Kind: KindClass, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed), Receiver: recv})
					newScopeName = m[1]
					matchedDecl = true
				case swiftStructRe.MatchString(decl):
					m := swiftStructRe.FindStringSubmatch(decl)
					out = append(out, Symbol{Name: m[1], Kind: KindStruct, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed), Receiver: recv})
					newScopeName = m[1]
					matchedDecl = true
				case swiftProtoRe.MatchString(decl):
					m := swiftProtoRe.FindStringSubmatch(decl)
					out = append(out, Symbol{Name: m[1], Kind: KindInterface, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed), Receiver: recv})
					newScopeName = m[1]
					matchedDecl = true
				case swiftEnumRe.MatchString(decl):
					m := swiftEnumRe.FindStringSubmatch(decl)
					out = append(out, Symbol{Name: m[1], Kind: KindType, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed), Receiver: recv})
					newScopeName = m[1]
					matchedDecl = true
				case swiftExtRe.MatchString(decl):
					m := swiftExtRe.FindStringSubmatch(decl)
					newScopeName = m[1]
					matchedDecl = true
				case swiftAliasRe.MatchString(decl):
					m := swiftAliasRe.FindStringSubmatch(decl)
					out = append(out, Symbol{Name: m[1], Kind: KindType, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed), Receiver: recv})
					matchedDecl = true
				case swiftFuncRe.MatchString(decl):
					m := swiftFuncRe.FindStringSubmatch(decl)
					if !controlKeywords[m[1]] {
						kind := KindFunction
						if recv != "" {
							kind = KindMethod
						}
						out = append(out, Symbol{Name: m[1], Kind: kind, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed), Receiver: recv})
						matchedDecl = true
					}
				case swiftLetRe.MatchString(decl):
					if braceDepth == 0 || strings.Contains(decl, "static ") {
						m := swiftLetRe.FindStringSubmatch(decl)
						out = append(out, Symbol{Name: m[1], Kind: KindConst, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed), Receiver: recv})
						matchedDecl = true
					}
				}

				if matchedDecl {
					if newScopeName != "" {
						if opens > closes {
							scopes = append(scopes, swScope{name: newScopeName, bodyDepth: braceDepth + 1})
							pendingScope = ""
						} else if opens == 0 {
							pendingScope = newScopeName
						} else {
							pendingScope = ""
						}
					} else {
						pendingScope = ""
					}
				} else if pendingScope != "" && opens > closes {
					scopes = append(scopes, swScope{name: pendingScope, bodyDepth: braceDepth + 1})
					pendingScope = ""
				}
			} else if pendingScope != "" && opens > closes {
				scopes = append(scopes, swScope{name: pendingScope, bodyDepth: braceDepth + 1})
				pendingScope = ""
			}
		}

		braceDepth += opens - closes
		if braceDepth < 0 {
			braceDepth = 0
		}
		for len(scopes) > 0 && braceDepth < scopes[len(scopes)-1].bodyDepth {
			scopes = scopes[:len(scopes)-1]
		}
	}
	return out
}

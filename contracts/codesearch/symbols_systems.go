package codesearch

import (
	"regexp"
	"strings"
)

var (
	rsVisPrefix = `(?:pub(?:\s*\([^)]*\))?\s+)?`
	rsFnRe      = regexp.MustCompile(`^` + rsVisPrefix + `(?:default\s+)?(?:const\s+)?(?:async\s+)?(?:unsafe\s+)?(?:extern\s+"[^"]*"\s+)?fn\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	rsStructRe  = regexp.MustCompile(`^` + rsVisPrefix + `struct\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	rsEnumRe    = regexp.MustCompile(`^` + rsVisPrefix + `enum\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	rsTraitRe   = regexp.MustCompile(`^` + rsVisPrefix + `(?:unsafe\s+)?trait\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	rsTypeRe    = regexp.MustCompile(`^` + rsVisPrefix + `type\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	rsConstRe   = regexp.MustCompile(`^` + rsVisPrefix + `(?:const|static(?:\s+mut)?)\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	rsImplRe    = regexp.MustCompile(`^(?:unsafe\s+)?impl(?:<[^>]*>)?\s+(?:.+\s+for\s+)?([A-Za-z_][A-Za-z0-9_:]*)`)
)

func extractRustSymbols(filePath string, src []byte) []Symbol {
	lines := strings.Split(string(src), "\n")
	var out []Symbol
	inBlock := false
	braceDepth := 0
	type blockScope struct {
		receiver  string
		bodyDepth int
	}
	var scopes []blockScope

	for i, raw := range lines {
		code, nextBlock := stripCStyleComments(raw, inBlock)
		inBlock = nextBlock
		trimmed := strings.TrimSpace(code)
		opens, closes := countBraces(code)

		if trimmed != "" {
			if m := rsImplRe.FindStringSubmatch(trimmed); len(m) > 1 && braceDepth == 0 {
				scopes = append(scopes, blockScope{receiver: m[1], bodyDepth: braceDepth + 1})
			} else if braceDepth == 0 {
				switch {
				case rsFnRe.MatchString(trimmed):
					m := rsFnRe.FindStringSubmatch(trimmed)
					out = append(out, Symbol{Name: m[1], Kind: KindFunction, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
				case rsStructRe.MatchString(trimmed):
					m := rsStructRe.FindStringSubmatch(trimmed)
					out = append(out, Symbol{Name: m[1], Kind: KindStruct, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
				case rsTraitRe.MatchString(trimmed):
					m := rsTraitRe.FindStringSubmatch(trimmed)
					out = append(out, Symbol{Name: m[1], Kind: KindInterface, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
					scopes = append(scopes, blockScope{receiver: m[1], bodyDepth: braceDepth + 1})
				case rsEnumRe.MatchString(trimmed):
					m := rsEnumRe.FindStringSubmatch(trimmed)
					out = append(out, Symbol{Name: m[1], Kind: KindType, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
				case rsTypeRe.MatchString(trimmed):
					m := rsTypeRe.FindStringSubmatch(trimmed)
					out = append(out, Symbol{Name: m[1], Kind: KindType, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
				case rsConstRe.MatchString(trimmed):
					m := rsConstRe.FindStringSubmatch(trimmed)
					out = append(out, Symbol{Name: m[1], Kind: KindConst, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
				}
			} else if len(scopes) > 0 && braceDepth == scopes[len(scopes)-1].bodyDepth {
				if m := rsFnRe.FindStringSubmatch(trimmed); len(m) > 1 {
					out = append(out, Symbol{
						Name:      m[1],
						Kind:      KindMethod,
						Path:      filePath,
						Line:      i + 1,
						Signature: trimBraceTail(trimmed),
						Receiver:  scopes[len(scopes)-1].receiver,
					})
				} else if m := rsConstRe.FindStringSubmatch(trimmed); len(m) > 1 {
					out = append(out, Symbol{
						Name:      m[1],
						Kind:      KindConst,
						Path:      filePath,
						Line:      i + 1,
						Signature: trimBraceTail(trimmed),
						Receiver:  scopes[len(scopes)-1].receiver,
					})
				}
			}
		}

		braceDepth += opens - closes
		if braceDepth < 0 {
			braceDepth = 0
		}
		for len(scopes) > 0 && braceDepth < scopes[len(scopes)-1].bodyDepth {
			if opens == 0 && closes == 0 {
				break
			}
			scopes = scopes[:len(scopes)-1]
		}
	}
	return out
}

var (
	jcsMods     = `(?:(?:public|private|protected|internal|static|final|abstract|sealed|partial|readonly|virtual|override|async|extern|unsafe|synchronized|native|strictfp|default|new)\s+)*`
	jcsClassRe  = regexp.MustCompile(`^` + jcsMods + `(?:class|record)\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	jcsIfaceRe  = regexp.MustCompile(`^` + jcsMods + `interface\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	jcsStructRe = regexp.MustCompile(`^` + jcsMods + `struct\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	jcsEnumRe   = regexp.MustCompile(`^` + jcsMods + `enum\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	jcsConstRe  = regexp.MustCompile(`^` + jcsMods + `(?:const|static\s+final|final\s+static)\s+[\w<>\[\].,?\s]+\s+([A-Za-z_][A-Za-z0-9_]*)\s*=`)
	jcsMethodRe = regexp.MustCompile(`^` + jcsMods + `(?:<[^>]+>\s+)?[\w<>\[\].,?]+\s+([A-Za-z_][A-Za-z0-9_]*)\s*(?:<[^>]+>)?\s*\(`)
)

func extractJavaCSharpSymbols(filePath string, src []byte) []Symbol {
	lines := strings.Split(string(src), "\n")
	var out []Symbol
	inBlock := false
	braceDepth := 0
	type typeScope struct {
		name      string
		bodyDepth int
	}
	var scopes []typeScope

	for i, raw := range lines {
		code, nextBlock := stripCStyleComments(raw, inBlock)
		inBlock = nextBlock
		trimmed := strings.TrimSpace(code)
		opens, closes := countBraces(code)

		if trimmed != "" && !strings.HasPrefix(trimmed, "@") && !strings.HasPrefix(trimmed, "[") {
			switch {
			case jcsClassRe.MatchString(trimmed):
				m := jcsClassRe.FindStringSubmatch(trimmed)
				out = append(out, Symbol{Name: m[1], Kind: KindClass, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
				scopes = append(scopes, typeScope{name: m[1], bodyDepth: braceDepth + 1})
			case jcsIfaceRe.MatchString(trimmed):
				m := jcsIfaceRe.FindStringSubmatch(trimmed)
				out = append(out, Symbol{Name: m[1], Kind: KindInterface, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
				scopes = append(scopes, typeScope{name: m[1], bodyDepth: braceDepth + 1})
			case jcsStructRe.MatchString(trimmed):
				m := jcsStructRe.FindStringSubmatch(trimmed)
				out = append(out, Symbol{Name: m[1], Kind: KindStruct, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
				scopes = append(scopes, typeScope{name: m[1], bodyDepth: braceDepth + 1})
			case jcsEnumRe.MatchString(trimmed):
				m := jcsEnumRe.FindStringSubmatch(trimmed)
				out = append(out, Symbol{Name: m[1], Kind: KindType, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
			default:
				if len(scopes) > 0 && braceDepth == scopes[len(scopes)-1].bodyDepth {
					if m := jcsConstRe.FindStringSubmatch(trimmed); len(m) > 1 {
						out = append(out, Symbol{
							Name:      m[1],
							Kind:      KindConst,
							Path:      filePath,
							Line:      i + 1,
							Signature: trimBraceTail(trimmed),
							Receiver:  scopes[len(scopes)-1].name,
						})
					} else if m := jcsMethodRe.FindStringSubmatch(trimmed); len(m) > 1 && !controlKeywords[m[1]] {
						if !strings.Contains(trimmed, "=") || strings.Contains(trimmed, "=>") {
							out = append(out, Symbol{
								Name:      m[1],
								Kind:      KindMethod,
								Path:      filePath,
								Line:      i + 1,
								Signature: trimBraceTail(trimmed),
								Receiver:  scopes[len(scopes)-1].name,
							})
						}
					}
				}
			}
		}

		braceDepth += opens - closes
		if braceDepth < 0 {
			braceDepth = 0
		}
		for len(scopes) > 0 && braceDepth < scopes[len(scopes)-1].bodyDepth {
			if opens == 0 && closes == 0 {
				break
			}
			scopes = scopes[:len(scopes)-1]
		}
	}
	return out
}

var (
	cppDefineRe  = regexp.MustCompile(`^#\s*define\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	cppClassRe   = regexp.MustCompile(`^(?:template\s*<[^>]*>\s*)?class\s+(?:[A-Z0-9_]+\s+)?([A-Za-z_][A-Za-z0-9_]*)\b`)
	cppStructRe  = regexp.MustCompile(`^(?:template\s*<[^>]*>\s*)?(?:typedef\s+)?struct\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	cppEnumRe    = regexp.MustCompile(`^(?:typedef\s+)?enum\s+(?:class\s+|struct\s+)?([A-Za-z_][A-Za-z0-9_]*)\b`)
	cppUsingRe   = regexp.MustCompile(`^using\s+([A-Za-z_][A-Za-z0-9_]*)\s*=`)
	cppTypedefRe = regexp.MustCompile(`^typedef\s+.+\s+([A-Za-z_][A-Za-z0-9_]*)\s*;`)
	cppConstRe   = regexp.MustCompile(`^(?:static\s+)?(?:constexpr|const)\s+[\w:<>*&\s]+\s+([A-Za-z_][A-Za-z0-9_]*)\s*=`)
	cppFuncRe    = regexp.MustCompile(`^(?:(?:static|inline|extern|virtual|explicit|constexpr|const|unsigned|signed|struct|class|typename)\s+)*[\w:<>~]+(?:\s*[*&]+\s*|\s+)([A-Za-z_~][A-Za-z0-9_:~]*)\s*\(`)
)

func extractCCppSymbols(filePath string, src []byte) []Symbol {
	lines := strings.Split(string(src), "\n")
	var out []Symbol
	inBlock := false
	braceDepth := 0
	type cppScope struct {
		name      string
		bodyDepth int
	}
	var scopes []cppScope

	for i, raw := range lines {
		code, nextBlock := stripCStyleComments(raw, inBlock)
		inBlock = nextBlock
		trimmed := strings.TrimSpace(code)
		opens, closes := countBraces(code)

		if trimmed != "" {
			switch {
			case cppDefineRe.MatchString(trimmed):
				m := cppDefineRe.FindStringSubmatch(trimmed)
				out = append(out, Symbol{Name: m[1], Kind: KindConst, Path: filePath, Line: i + 1, Signature: collapseSignature(trimmed)})
			case cppClassRe.MatchString(trimmed) && !strings.HasSuffix(trimmed, ";"):
				m := cppClassRe.FindStringSubmatch(trimmed)
				out = append(out, Symbol{Name: m[1], Kind: KindClass, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
				scopes = append(scopes, cppScope{name: m[1], bodyDepth: braceDepth + 1})
			case cppStructRe.MatchString(trimmed) && !strings.HasSuffix(trimmed, ";"):
				m := cppStructRe.FindStringSubmatch(trimmed)
				out = append(out, Symbol{Name: m[1], Kind: KindStruct, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
				scopes = append(scopes, cppScope{name: m[1], bodyDepth: braceDepth + 1})
			case cppEnumRe.MatchString(trimmed):
				m := cppEnumRe.FindStringSubmatch(trimmed)
				out = append(out, Symbol{Name: m[1], Kind: KindType, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
			case cppUsingRe.MatchString(trimmed):
				m := cppUsingRe.FindStringSubmatch(trimmed)
				out = append(out, Symbol{Name: m[1], Kind: KindType, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
			case cppTypedefRe.MatchString(trimmed):
				m := cppTypedefRe.FindStringSubmatch(trimmed)
				out = append(out, Symbol{Name: m[1], Kind: KindType, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
			case braceDepth == 0 && cppConstRe.MatchString(trimmed):
				m := cppConstRe.FindStringSubmatch(trimmed)
				out = append(out, Symbol{Name: m[1], Kind: KindConst, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
			default:
				inTopOrClass := braceDepth == 0 || (len(scopes) > 0 && braceDepth == scopes[len(scopes)-1].bodyDepth)
				if inTopOrClass && !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(trimmed, "return ") {
					if m := cppFuncRe.FindStringSubmatch(trimmed); len(m) > 1 {
						fullName := m[1]
						if !controlKeywords[fullName] {
							kind := KindFunction
							receiver := ""
							name := fullName
							if idx := strings.LastIndex(fullName, "::"); idx >= 0 {
								kind = KindMethod
								receiver = fullName[:idx]
								name = fullName[idx+2:]
							} else if len(scopes) > 0 && braceDepth == scopes[len(scopes)-1].bodyDepth {
								kind = KindMethod
								receiver = scopes[len(scopes)-1].name
							}
							if name != "" && !controlKeywords[name] && (strings.Contains(trimmed, "{") || strings.HasSuffix(trimmed, ";") || strings.HasSuffix(trimmed, ")")) {
								out = append(out, Symbol{
									Name:      name,
									Kind:      kind,
									Path:      filePath,
									Line:      i + 1,
									Signature: trimBraceTail(trimmed),
									Receiver:  receiver,
								})
							}
						}
					}
				}
			}
		}

		braceDepth += opens - closes
		if braceDepth < 0 {
			braceDepth = 0
		}
		for len(scopes) > 0 && braceDepth < scopes[len(scopes)-1].bodyDepth {
			if opens == 0 && closes == 0 {
				break
			}
			scopes = scopes[:len(scopes)-1]
		}
	}
	return out
}

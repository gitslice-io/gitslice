package codesearch

import (
	"regexp"
	"strings"
)

var (
	tsFuncRe      = regexp.MustCompile(`^(?:export\s+)?(?:default\s+)?(?:declare\s+)?(?:async\s+)?function\s*\*?\s*([A-Za-z_$][A-Za-z0-9_$]*)\b`)
	tsClassRe     = regexp.MustCompile(`^(?:export\s+)?(?:default\s+)?(?:declare\s+)?(?:abstract\s+)?class\s+([A-Za-z_$][A-Za-z0-9_$]*)\b`)
	tsInterfaceRe = regexp.MustCompile(`^(?:export\s+)?(?:declare\s+)?interface\s+([A-Za-z_$][A-Za-z0-9_$]*)\b`)
	tsTypeRe      = regexp.MustCompile(`^(?:export\s+)?(?:declare\s+)?type\s+([A-Za-z_$][A-Za-z0-9_$]*)\b`)
	tsEnumRe      = regexp.MustCompile(`^(?:export\s+)?(?:declare\s+)?(?:const\s+)?enum\s+([A-Za-z_$][A-Za-z0-9_$]*)\b`)
	tsConstRe     = regexp.MustCompile(`^(?:export\s+)?(?:declare\s+)?const\s+([A-Za-z_$][A-Za-z0-9_$]*)\b`)
	tsArrowFnRe   = regexp.MustCompile(`=\s*(?:async\s+)?(?:\([^)]*\)|[A-Za-z_$][A-Za-z0-9_$]*)\s*(?::[^=]+)?=>|=\s*(?:async\s+)?function\b`)
	tsMethodRe    = regexp.MustCompile(`^(?:(?:public|private|protected|static|readonly|override|abstract|async|get|set)\s+)*([A-Za-z_$][A-Za-z0-9_$]*)\s*(?:<[^>]*>)?\s*\(`)
)

func extractTSJSSymbols(filePath string, src []byte) []Symbol {
	lines := strings.Split(string(src), "\n")
	var out []Symbol
	inBlock := false
	braceDepth := 0
	type classScope struct {
		name      string
		bodyDepth int
	}
	var classes []classScope

	for i, raw := range lines {
		code, nextBlock := stripCStyleComments(raw, inBlock)
		inBlock = nextBlock
		trimmed := strings.TrimSpace(code)
		opens, closes := countBraces(code)

		if trimmed != "" {
			if braceDepth == 0 {
				switch {
				case tsFuncRe.MatchString(trimmed):
					m := tsFuncRe.FindStringSubmatch(trimmed)
					out = append(out, Symbol{Name: m[1], Kind: KindFunction, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
				case tsClassRe.MatchString(trimmed):
					m := tsClassRe.FindStringSubmatch(trimmed)
					out = append(out, Symbol{Name: m[1], Kind: KindClass, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
					classes = append(classes, classScope{name: m[1], bodyDepth: braceDepth + 1})
				case tsInterfaceRe.MatchString(trimmed):
					m := tsInterfaceRe.FindStringSubmatch(trimmed)
					out = append(out, Symbol{Name: m[1], Kind: KindInterface, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
				case tsEnumRe.MatchString(trimmed):
					m := tsEnumRe.FindStringSubmatch(trimmed)
					out = append(out, Symbol{Name: m[1], Kind: KindType, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
				case tsTypeRe.MatchString(trimmed):
					m := tsTypeRe.FindStringSubmatch(trimmed)
					out = append(out, Symbol{Name: m[1], Kind: KindType, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
				case tsConstRe.MatchString(trimmed):
					m := tsConstRe.FindStringSubmatch(trimmed)
					kind := KindConst
					if tsArrowFnRe.MatchString(trimmed) {
						kind = KindFunction
					}
					out = append(out, Symbol{Name: m[1], Kind: kind, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
				}
			} else if len(classes) > 0 && braceDepth == classes[len(classes)-1].bodyDepth {
				if m := tsMethodRe.FindStringSubmatch(trimmed); len(m) > 1 && !controlKeywords[m[1]] {
					// Avoid matching method calls like foo(); require a body brace or TS return/abstract signature.
					if strings.Contains(trimmed, "{") || strings.HasPrefix(trimmed, "abstract ") || strings.HasSuffix(trimmed, ";") {
						out = append(out, Symbol{
							Name:      m[1],
							Kind:      KindMethod,
							Path:      filePath,
							Line:      i + 1,
							Signature: trimBraceTail(trimmed),
							Receiver:  classes[len(classes)-1].name,
						})
					}
				}
			}
		}

		braceDepth += opens - closes
		if braceDepth < 0 {
			braceDepth = 0
		}
		for len(classes) > 0 && braceDepth < classes[len(classes)-1].bodyDepth {
			if opens == 0 && closes == 0 {
				// Class header opened its '{' on a subsequent line.
				break
			}
			classes = classes[:len(classes)-1]
		}
	}
	return out
}

var (
	pyClassRe = regexp.MustCompile(`^class\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	pyDefRe   = regexp.MustCompile(`^(?:async\s+)?def\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	pyConstRe = regexp.MustCompile(`^([A-Z][A-Z0-9_]*)\s*(?::[^=]+)?=`)
)

func extractPythonSymbols(filePath string, src []byte) []Symbol {
	lines := strings.Split(string(src), "\n")
	var out []Symbol
	type pyClass struct {
		name   string
		indent int
	}
	var stack []pyClass
	tripleQuote := ""

	for i, raw := range lines {
		line := strings.TrimRight(raw, "\r")
		trimmed := strings.TrimSpace(line)

		if tripleQuote != "" {
			if strings.Contains(trimmed, tripleQuote) {
				tripleQuote = ""
			}
			continue
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, `"""`) || strings.HasPrefix(trimmed, `'''`) {
			q := trimmed[:3]
			if strings.Count(trimmed, q)%2 == 1 {
				tripleQuote = q
			}
			continue
		}

		indent := leadingSpaces(line)
		for len(stack) > 0 && indent <= stack[len(stack)-1].indent {
			stack = stack[:len(stack)-1]
		}

		if m := pyClassRe.FindStringSubmatch(trimmed); len(m) > 1 {
			sig := strings.TrimSuffix(collapseSignature(stripPythonComment(trimmed)), ":")
			out = append(out, Symbol{Name: m[1], Kind: KindClass, Path: filePath, Line: i + 1, Signature: sig})
			stack = append(stack, pyClass{name: m[1], indent: indent})
			continue
		}
		if m := pyDefRe.FindStringSubmatch(trimmed); len(m) > 1 {
			sig := strings.TrimSuffix(collapseSignature(stripPythonComment(trimmed)), ":")
			if len(stack) > 0 && indent > stack[len(stack)-1].indent {
				out = append(out, Symbol{
					Name:      m[1],
					Kind:      KindMethod,
					Path:      filePath,
					Line:      i + 1,
					Signature: sig,
					Receiver:  stack[len(stack)-1].name,
				})
			} else if indent == 0 {
				out = append(out, Symbol{Name: m[1], Kind: KindFunction, Path: filePath, Line: i + 1, Signature: sig})
			}
			continue
		}
		if indent == 0 {
			if m := pyConstRe.FindStringSubmatch(trimmed); len(m) > 1 {
				out = append(out, Symbol{
					Name:      m[1],
					Kind:      KindConst,
					Path:      filePath,
					Line:      i + 1,
					Signature: collapseSignature(stripPythonComment(trimmed)),
				})
			}
		}
	}
	return out
}

func leadingSpaces(s string) int {
	n := 0
	for _, r := range s {
		if r == ' ' {
			n++
		} else if r == '\t' {
			n += 4
		} else {
			break
		}
	}
	return n
}

func stripPythonComment(line string) string {
	inSingle, inDouble := false, false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if inSingle {
			if ch == '\\' {
				i++
			} else if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if ch == '\\' {
				i++
			} else if ch == '"' {
				inDouble = false
			}
			continue
		}
		switch ch {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '#':
			return strings.TrimSpace(line[:i])
		}
	}
	return line
}

var (
	protoMsgRe  = regexp.MustCompile(`^message\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	protoSvcRe  = regexp.MustCompile(`^service\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	protoRpcRe  = regexp.MustCompile(`^rpc\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	protoEnumRe = regexp.MustCompile(`^enum\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
)

func extractProtoSymbols(filePath string, src []byte) []Symbol {
	lines := strings.Split(string(src), "\n")
	var out []Symbol
	inBlock := false
	braceDepth := 0
	serviceName := ""
	serviceDepth := 0

	for i, raw := range lines {
		code, nextBlock := stripCStyleComments(raw, inBlock)
		inBlock = nextBlock
		trimmed := strings.TrimSpace(code)
		opens, closes := countBraces(code)

		if trimmed != "" {
			switch {
			case protoSvcRe.MatchString(trimmed):
				m := protoSvcRe.FindStringSubmatch(trimmed)
				out = append(out, Symbol{Name: m[1], Kind: KindInterface, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
				serviceName = m[1]
				serviceDepth = braceDepth + 1
			case protoRpcRe.MatchString(trimmed):
				m := protoRpcRe.FindStringSubmatch(trimmed)
				out = append(out, Symbol{Name: m[1], Kind: KindMethod, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed), Receiver: serviceName})
			case protoMsgRe.MatchString(trimmed):
				m := protoMsgRe.FindStringSubmatch(trimmed)
				out = append(out, Symbol{Name: m[1], Kind: KindStruct, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
			case protoEnumRe.MatchString(trimmed):
				m := protoEnumRe.FindStringSubmatch(trimmed)
				out = append(out, Symbol{Name: m[1], Kind: KindType, Path: filePath, Line: i + 1, Signature: trimBraceTail(trimmed)})
			}
		}

		braceDepth += opens - closes
		if braceDepth < 0 {
			braceDepth = 0
		}
		if serviceName != "" && braceDepth < serviceDepth && (opens > 0 || closes > 0) {
			serviceName = ""
			serviceDepth = 0
		}
	}
	return out
}

package merge

import (
	"bytes"
	"strings"
)

// ---------------------------------------------------------------------------
// Scripting & end-block language families structural auto-merge:
//   - Ruby (.rb)
//   - Elixir (.ex, .exs)
//   - Lua (.lua)
//   - Bash / Shell (.sh, .bash, PKGBUILD)
//   - R (.R, .r, .Rprofile)
//   - MATLAB (.m)
//   - Fortran (.f, .for, .f90)
// ---------------------------------------------------------------------------

func scriptPrep3Way(base, ours, theirs []byte) (string, string, string, bool, bool) {
	if !tsPyIsValidTextSource(base) || !tsPyIsValidTextSource(ours) || !tsPyIsValidTextSource(theirs) {
		return "", "", "", false, false
	}
	useCRLF := bytes.Contains(base, []byte("\r\n"))
	bNorm, ok := tsPyNormalizeLineEndings(base)
	if !ok {
		return "", "", "", false, false
	}
	oNorm, ok := tsPyNormalizeLineEndings(ours)
	if !ok {
		return "", "", "", false, false
	}
	tNorm, ok := tsPyNormalizeLineEndings(theirs)
	if !ok {
		return "", "", "", false, false
	}
	return string(bNorm), string(oNorm), string(tNorm), useCRLF, true
}

func scriptNormSingle(data []byte) (string, bool) {
	if !tsPyIsValidTextSource(data) {
		return "", false
	}
	norm, ok := tsPyNormalizeLineEndings(data)
	if !ok {
		return "", false
	}
	return string(norm), true
}

type scriptLineSpan struct {
	start int // byte offset of line start
	end   int // byte offset right after '\n' (or len(src))
	text  string
}

func scriptSplitLines(src string) []scriptLineSpan {
	if len(src) == 0 {
		return nil
	}
	var lines []scriptLineSpan
	pos := 0
	for pos < len(src) {
		nl := strings.IndexByte(src[pos:], '\n')
		if nl < 0 {
			lines = append(lines, scriptLineSpan{start: pos, end: len(src), text: src[pos:]})
			break
		}
		end := pos + nl + 1
		lines = append(lines, scriptLineSpan{start: pos, end: end, text: src[pos : pos+nl]})
		pos = end
	}
	return lines
}

func scriptIsIdentStart(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
}

func scriptIsIdentPart(ch byte) bool {
	return scriptIsIdentStart(ch) || (ch >= '0' && ch <= '9')
}

func scriptNormSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// scriptMergeDirectiveItems merges a contiguous leading block of directives
// (require, alias/import/use, library, source, etc.) deterministically.
func scriptMergeDirectiveItems(
	bRaw, oRaw, tRaw string,
	bItems, oItems, tItems []systemsDecl,
	sep string,
) (string, bool) {
	if oRaw == bRaw {
		return tRaw, true
	}
	if tRaw == bRaw {
		return oRaw, true
	}
	if oRaw == tRaw {
		return oRaw, true
	}
	merged, ok := mergeSystemsDecls(bItems, oItems, tItems, nil)
	if !ok {
		return "", false
	}
	if len(merged) == 0 {
		return "", true
	}
	var buf strings.Builder
	for i, item := range merged {
		if i > 0 {
			buf.WriteString(sep)
		}
		buf.WriteString(strings.TrimRight(item.src, " \t\n"))
	}
	buf.WriteByte('\n')
	return buf.String(), true
}

func scriptJoinDecls(decls []systemsDecl, sep string) string {
	if len(decls) == 0 {
		return ""
	}
	var buf strings.Builder
	for i, d := range decls {
		if i > 0 {
			buf.WriteString(sep)
		}
		buf.WriteString(strings.TrimRight(d.src, " \t\n"))
	}
	buf.WriteByte('\n')
	return buf.String()
}

func scriptAssembleSections(sections ...string) []byte {
	var parts []string
	for _, s := range sections {
		trimmed := strings.Trim(s, "\n")
		if strings.TrimSpace(trimmed) == "" {
			continue
		}
		parts = append(parts, strings.TrimRight(trimmed, " \t\n"))
	}
	if len(parts) == 0 {
		return nil
	}
	return []byte(strings.Join(parts, "\n\n") + "\n")
}

// scriptAttachLeadingComments walks backward from declLineIdx across contiguous
// comment lines (stopping at minLineIdx or a blank line). It returns the first
// attached line index and whether any non-blank floating comment remains in
// [minLineIdx, attachedLineIdx).
func scriptAttachLeadingComments(lines []scriptLineSpan, declLineIdx, minLineIdx int, isComment func(string) bool) (attachedStart int, hasFloating bool) {
	attachedStart = declLineIdx
	for attachedStart > minLineIdx {
		prev := strings.TrimSpace(lines[attachedStart-1].text)
		if prev == "" {
			break
		}
		if isComment(lines[attachedStart-1].text) {
			attachedStart--
			continue
		}
		break
	}
	for i := minLineIdx; i < attachedStart; i++ {
		if strings.TrimSpace(lines[i].text) != "" {
			hasFloating = true
			break
		}
	}
	return attachedStart, hasFloating
}

func scriptDetectDeclSep(src string, decls []systemsDecl) string {
	if len(decls) < 2 {
		return "\n\n"
	}
	gap := src[decls[0].end:decls[1].start]
	if strings.Count(gap, "\n") <= 1 {
		return "\n"
	}
	return "\n\n"
}

func scriptMatchingCloseDelim(open byte) byte {
	switch open {
	case '(':
		return ')'
	case '[':
		return ']'
	case '{':
		return '}'
	case '<':
		return '>'
	default:
		return open
	}
}

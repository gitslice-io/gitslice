package merge

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"sort"
	"strings"
	"unicode/utf8"

	"gitslice.io/gitslice/contracts/codesearch"
	"gitslice.io/gitslice/contracts/workspace"
	"gitslice.io/gitslice/core/diffutil"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	// MaxConflictHunksPerFile bounds how many conflict hunks are attached to a
	// single PatchsetConflict or WorkspaceConflict so huge files cannot bloat
	// patchset metadata or RPC responses.
	MaxConflictHunksPerFile = 32
	// MaxConflictHunkSideBytes bounds each Base/Ours/Theirs string payload on
	// an individual ConflictHunk.
	MaxConflictHunkSideBytes = 4096
	// MaxConflictHunksTotalBytes bounds the cumulative Base+Ours+Theirs payload
	// bytes across all hunks recorded for one conflicted file.
	MaxConflictHunksTotalBytes = 32768

	hunkTruncatedSuffix = "\n...[truncated]"
)

// EnrichedConflictHunk pairs a diffutil.ConflictHunk with its enclosing symbol
// name and size-capped UTF-8 payloads.
type EnrichedConflictHunk struct {
	StartLine int
	EndLine   int
	Base      string
	Ours      string
	Theirs    string
	Symbol    string
}

// BuildEnrichedConflictHunks enriches diffutil conflict hunks with their
// enclosing symbol (using internal/codesearch.ExtractSymbols when supported)
// and caps hunk count and payload bytes safely.
func BuildEnrichedConflictHunks(filePath string, base, ours, theirs []byte, raw []diffutil.ConflictHunk) []EnrichedConflictHunk {
	if len(raw) == 0 {
		return nil
	}
	resolver := newEnclosingSymbolResolver(filePath, base, ours, theirs)

	limit := len(raw)
	if limit > MaxConflictHunksPerFile {
		limit = MaxConflictHunksPerFile
	}
	out := make([]EnrichedConflictHunk, 0, limit)
	remaining := MaxConflictHunksTotalBytes

	for i := 0; i < limit; i++ {
		h := raw[i]
		if remaining <= 0 {
			break
		}
		sideCap := MaxConflictHunkSideBytes
		baseText, usedB := capUTF8Payload(h.Base, min(sideCap, remaining))
		remaining -= usedB
		oursText, usedO := capUTF8Payload(h.Ours, min(sideCap, max(remaining, 0)))
		remaining -= usedO
		theirsText, usedT := capUTF8Payload(h.Theirs, min(sideCap, max(remaining, 0)))
		remaining -= usedT

		lookupStart := h.BaseStartLine
		lookupEnd := h.BaseEndLine
		if lookupStart <= 0 {
			lookupStart = h.StartLine
			lookupEnd = h.EndLine
		}
		if lookupEnd < lookupStart {
			lookupEnd = lookupStart
		}

		out = append(out, EnrichedConflictHunk{
			StartLine: h.StartLine,
			EndLine:   h.EndLine,
			Base:      baseText,
			Ours:      oursText,
			Theirs:    theirsText,
			Symbol:    resolver.symbolAt(lookupStart, lookupEnd),
		})
	}
	return out
}

// BuildProtoConflictHunks converts diffutil conflict hunks into symbol-enriched,
// size-capped protobuf ConflictHunk messages.
func BuildProtoConflictHunks(filePath string, base, ours, theirs []byte, raw []diffutil.ConflictHunk) []*corev1.ConflictHunk {
	enriched := BuildEnrichedConflictHunks(filePath, base, ours, theirs, raw)
	if len(enriched) == 0 {
		return nil
	}
	out := make([]*corev1.ConflictHunk, 0, len(enriched))
	for _, h := range enriched {
		out = append(out, &corev1.ConflictHunk{
			StartLine: int32(h.StartLine),
			EndLine:   int32(h.EndLine),
			Base:      h.Base,
			Ours:      h.Ours,
			Theirs:    h.Theirs,
			Symbol:    h.Symbol,
		})
	}
	return out
}

// BuildWorkspaceConflictHunks converts diffutil conflict hunks into
// symbol-enriched, size-capped workspace.ConflictHunk entries.
func BuildWorkspaceConflictHunks(filePath string, base, ours, theirs []byte, raw []diffutil.ConflictHunk) []workspace.ConflictHunk {
	enriched := BuildEnrichedConflictHunks(filePath, base, ours, theirs, raw)
	if len(enriched) == 0 {
		return nil
	}
	out := make([]workspace.ConflictHunk, 0, len(enriched))
	for _, h := range enriched {
		out = append(out, workspace.ConflictHunk{
			StartLine: h.StartLine,
			EndLine:   h.EndLine,
			Base:      h.Base,
			Ours:      h.Ours,
			Theirs:    h.Theirs,
			Symbol:    h.Symbol,
		})
	}
	return out
}

// BuildSemanticConflictContent constructs a diff3-style conflict-marked file
// preserving both sides and base when a textually clean line merge failed
// post-merge semantic validation (ValidateMerged).
func BuildSemanticConflictContent(base, ours, theirs []byte, oursLabel, theirsLabel, reason string) []byte {
	var b strings.Builder
	b.WriteString("<<<<<<< ")
	b.WriteString(oursLabel)
	if reason != "" {
		b.WriteString(" (semantic conflict: ")
		b.WriteString(reason)
		b.WriteByte(')')
	}
	b.WriteByte('\n')
	b.Write(ours)
	if len(ours) > 0 && ours[len(ours)-1] != '\n' {
		b.WriteByte('\n')
	}
	b.WriteString("||||||| base\n")
	b.Write(base)
	if len(base) > 0 && base[len(base)-1] != '\n' {
		b.WriteByte('\n')
	}
	b.WriteString("=======\n")
	b.Write(theirs)
	if len(theirs) > 0 && theirs[len(theirs)-1] != '\n' {
		b.WriteByte('\n')
	}
	b.WriteString(">>>>>>> ")
	b.WriteString(theirsLabel)
	b.WriteByte('\n')
	return []byte(b.String())
}

func buildSemanticEnrichedHunk(base, ours, theirs []byte, reason string) EnrichedConflictHunk {
	remaining := MaxConflictHunksTotalBytes
	baseText, usedB := capUTF8Payload(string(base), min(MaxConflictHunkSideBytes, remaining))
	remaining -= usedB
	oursText, usedO := capUTF8Payload(string(ours), min(MaxConflictHunkSideBytes, max(remaining, 0)))
	remaining -= usedO
	theirsText, _ := capUTF8Payload(string(theirs), min(MaxConflictHunkSideBytes, max(remaining, 0)))

	endLine := countTextLines(base)
	if n := countTextLines(ours); n > endLine {
		endLine = n
	}
	if n := countTextLines(theirs); n > endLine {
		endLine = n
	}
	if endLine < 1 {
		endLine = 1
	}

	sym := "semantic"
	if reason != "" {
		sym = "semantic: " + reason
	}
	return EnrichedConflictHunk{
		StartLine: 1,
		EndLine:   endLine,
		Base:      baseText,
		Ours:      oursText,
		Theirs:    theirsText,
		Symbol:    sym,
	}
}

func countTextLines(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	n := strings.Count(string(data), "\n")
	if data[len(data)-1] != '\n' {
		n++
	}
	return n
}

// BuildSemanticProtoConflictHunks returns a single size-capped protobuf
// ConflictHunk preserving base, ours, theirs, and the semantic hazard reason.
func BuildSemanticProtoConflictHunks(base, ours, theirs []byte, reason string) []*corev1.ConflictHunk {
	h := buildSemanticEnrichedHunk(base, ours, theirs, reason)
	return []*corev1.ConflictHunk{{
		StartLine: int32(h.StartLine),
		EndLine:   int32(h.EndLine),
		Base:      h.Base,
		Ours:      h.Ours,
		Theirs:    h.Theirs,
		Symbol:    h.Symbol,
	}}
}

// BuildSemanticWorkspaceConflictHunks returns a single size-capped workspace
// ConflictHunk preserving base, ours, theirs, and the semantic hazard reason.
func BuildSemanticWorkspaceConflictHunks(base, ours, theirs []byte, reason string) []workspace.ConflictHunk {
	h := buildSemanticEnrichedHunk(base, ours, theirs, reason)
	return []workspace.ConflictHunk{{
		StartLine: h.StartLine,
		EndLine:   h.EndLine,
		Base:      h.Base,
		Ours:      h.Ours,
		Theirs:    h.Theirs,
		Symbol:    h.Symbol,
	}}
}

func capUTF8Payload(s string, maxBytes int) (string, int) {
	if s == "" || maxBytes <= 0 {
		return "", 0
	}
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "\uFFFD")
	}
	if len(s) <= maxBytes {
		return s, len(s)
	}
	if maxBytes <= len(hunkTruncatedSuffix) {
		cut := trimToUTF8Boundary(s, maxBytes)
		return cut, len(cut)
	}
	prefix := trimToUTF8Boundary(s, maxBytes-len(hunkTruncatedSuffix))
	out := prefix + hunkTruncatedSuffix
	return out, len(out)
}

func trimToUTF8Boundary(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

type symbolSpan struct {
	name      string
	startLine int
	endLine   int // 0 means unknown end (use nearest preceding symbol)
}

type enclosingSymbolResolver struct {
	spans []symbolSpan
}

func newEnclosingSymbolResolver(filePath string, base, ours, theirs []byte) enclosingSymbolResolver {
	if !codesearch.SupportsSymbols(filePath) {
		return enclosingSymbolResolver{}
	}
	src := base
	if len(src) == 0 {
		src = ours
	}
	if len(src) == 0 {
		src = theirs
	}
	if len(src) == 0 {
		return enclosingSymbolResolver{}
	}

	syms := codesearch.ExtractSymbols(filePath, src)
	if len(syms) == 0 && len(base) > 0 {
		// Fall back to ours/theirs if base was empty or unparseable.
		if len(ours) > 0 {
			syms = codesearch.ExtractSymbols(filePath, ours)
			src = ours
		}
		if len(syms) == 0 && len(theirs) > 0 {
			syms = codesearch.ExtractSymbols(filePath, theirs)
			src = theirs
		}
	}
	if len(syms) == 0 {
		return enclosingSymbolResolver{}
	}

	// For Go files, pair extracted symbols with exact AST end lines so a
	// conflict after a declaration ends (e.g. at EOF) is not misattributed.
	var goEndByLine map[int]int
	if strings.EqualFold(path.Ext(path.Base(filePath)), ".go") {
		goEndByLine = goDeclEndLines(filePath, src)
	}

	spans := make([]symbolSpan, 0, len(syms))
	for _, sym := range syms {
		if sym.Line <= 0 || sym.Name == "" {
			continue
		}
		endLine := 0
		if goEndByLine != nil {
			endLine = goEndByLine[sym.Line]
		}
		spans = append(spans, symbolSpan{
			name:      formatSymbolName(sym),
			startLine: sym.Line,
			endLine:   endLine,
		})
	}
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].startLine != spans[j].startLine {
			return spans[i].startLine < spans[j].startLine
		}
		return spans[i].endLine > spans[j].endLine
	})
	return enclosingSymbolResolver{spans: spans}
}

func (r enclosingSymbolResolver) symbolAt(startLine, endLine int) string {
	if len(r.spans) == 0 || startLine <= 0 {
		return ""
	}
	var candidate *symbolSpan
	for i := range r.spans {
		sp := &r.spans[i]
		if sp.startLine <= startLine {
			candidate = sp
			continue
		}
		break
	}
	if candidate != nil {
		if candidate.endLine == 0 || startLine <= candidate.endLine {
			return candidate.name
		}
	}
	// If startLine fell just before a symbol (e.g. blank/comment line) or after
	// a previous Go declaration ended, check if a symbol starts within the hunk.
	for i := range r.spans {
		sp := &r.spans[i]
		if sp.startLine >= startLine && sp.startLine <= endLine {
			return sp.name
		}
	}
	return ""
}

func formatSymbolName(sym codesearch.Symbol) string {
	if sym.Receiver == "" {
		return sym.Name
	}
	if strings.HasPrefix(sym.Receiver, "*") {
		return "(" + sym.Receiver + ")." + sym.Name
	}
	return sym.Receiver + "." + sym.Name
}

func goDeclEndLines(filePath string, src []byte) map[int]int {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filePath, src, parser.SkipObjectResolution)
	if err != nil || file == nil {
		return nil
	}
	ends := map[int]int{}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			start := fset.Position(d.Pos()).Line
			end := fset.Position(d.End()).Line
			if end > ends[start] {
				ends[start] = end
			}
		case *ast.GenDecl:
			declEnd := fset.Position(d.End()).Line
			for _, spec := range d.Specs {
				specStart := fset.Position(spec.Pos()).Line
				specEnd := fset.Position(spec.End()).Line
				if specEnd < declEnd && !d.Lparen.IsValid() {
					specEnd = declEnd
				}
				if specEnd > ends[specStart] {
					ends[specStart] = specEnd
				}
				if vs, ok := spec.(*ast.ValueSpec); ok {
					for _, ident := range vs.Names {
						idStart := fset.Position(ident.Pos()).Line
						if specEnd > ends[idStart] {
							ends[idStart] = specEnd
						}
					}
				}
			}
		}
	}
	return ends
}

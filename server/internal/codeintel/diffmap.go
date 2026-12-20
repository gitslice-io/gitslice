package codeintel

import (
	"bytes"
	"sort"
)

// LineMap maps 1-based line numbers bidirectionally between an ancestor file
// revision and a current file revision. Unchanged lines map 1-to-1; inserted,
// deleted, or modified lines do not map.
type LineMap struct {
	currToAnc []int32 // 1-based index: currToAnc[currLine] = ancLine (0 = unmapped)
	ancToCurr []int32 // 1-based index: ancToCurr[ancLine] = currLine (0 = unmapped)
}

// ComputeLineMap computes a fast line-level alignment between ancestor and
// current file contents using common prefix/suffix trimming plus Patience-style
// unique-line anchoring (and bounded LCS for small ambiguous regions).
func ComputeLineMap(ancestor, current []byte) *LineMap {
	ancLines := splitLines(ancestor)
	currLines := splitLines(current)
	lm := &LineMap{
		currToAnc: make([]int32, len(currLines)+1),
		ancToCurr: make([]int32, len(ancLines)+1),
	}
	if len(ancLines) == 0 || len(currLines) == 0 {
		return lm
	}
	lm.alignRange(ancLines, currLines, 0, len(ancLines), 0, len(currLines))
	return lm
}

// MapCurrentToAncestor returns the 1-based ancestor line corresponding to a
// 1-based current line, or (0, false) if the line was added or modified.
func (m *LineMap) MapCurrentToAncestor(currLine int32) (int32, bool) {
	if m == nil || currLine < 1 || int(currLine) >= len(m.currToAnc) {
		return 0, false
	}
	anc := m.currToAnc[currLine]
	return anc, anc > 0
}

// MapAncestorToCurrent returns the 1-based current line corresponding to a
// 1-based ancestor line, or (0, false) if the line was deleted or modified.
func (m *LineMap) MapAncestorToCurrent(ancLine int32) (int32, bool) {
	if m == nil || ancLine < 1 || int(ancLine) >= len(m.ancToCurr) {
		return 0, false
	}
	curr := m.ancToCurr[ancLine]
	return curr, curr > 0
}

// MapOccurrencesForward projects ancestor file occurrences onto unchanged lines
// in the current file revision, shifting start_line and end_line accordingly.
func MapOccurrencesForward(occs []FileOccurrence, m *LineMap) []FileOccurrence {
	if len(occs) == 0 || m == nil {
		return nil
	}
	out := make([]FileOccurrence, 0, len(occs))
	for _, o := range occs {
		newStart, ok := m.MapAncestorToCurrent(o.StartLine)
		if !ok {
			continue
		}
		newEnd := newStart
		if o.EndLine != o.StartLine {
			mappedEnd, endOK := m.MapAncestorToCurrent(o.EndLine)
			if !endOK || mappedEnd < newStart {
				continue
			}
			newEnd = mappedEnd
		}
		mapped := o
		mapped.StartLine = newStart
		mapped.EndLine = newEnd
		out = append(out, mapped)
	}
	sortFileOccurrences(out)
	return out
}

func (m *LineMap) link(ancIdx, currIdx int) {
	m.ancToCurr[ancIdx+1] = int32(currIdx + 1)
	m.currToAnc[currIdx+1] = int32(ancIdx + 1)
}

func (m *LineMap) alignRange(anc, curr []string, a0, a1, c0, c1 int) {
	// 1. Strip matching prefix.
	for a0 < a1 && c0 < c1 && anc[a0] == curr[c0] {
		m.link(a0, c0)
		a0++
		c0++
	}
	// 2. Strip matching suffix.
	for a0 < a1 && c0 < c1 && anc[a1-1] == curr[c1-1] {
		a1--
		c1--
		m.link(a1, c1)
	}
	if a0 >= a1 || c0 >= c1 {
		return
	}

	// 3. Patience anchoring: find lines appearing exactly once in both slices
	// within [a0, a1) and [c0, c1), and take their Longest Increasing Subsequence.
	ancPos := make(map[string]int, a1-a0)
	for i := a0; i < a1; i++ {
		if _, exists := ancPos[anc[i]]; exists {
			ancPos[anc[i]] = -1
		} else {
			ancPos[anc[i]] = i
		}
	}
	currPos := make(map[string]int, c1-c0)
	for j := c0; j < c1; j++ {
		if _, exists := currPos[curr[j]]; exists {
			currPos[curr[j]] = -1
		} else {
			currPos[curr[j]] = j
		}
	}

	type anchor struct {
		a int
		c int
	}
	var pairs []anchor
	for j := c0; j < c1; j++ {
		if currPos[curr[j]] < 0 {
			continue
		}
		if ai, ok := ancPos[curr[j]]; ok && ai >= 0 {
			pairs = append(pairs, anchor{a: ai, c: j})
		}
	}

	if len(pairs) > 0 {
		// Compute LIS over pairs[k].a while pairs is already ordered by c.
		n := len(pairs)
		tails := make([]int, 0, n)
		prev := make([]int, n)
		for i := range prev {
			prev[i] = -1
		}
		for i, p := range pairs {
			idx := sort.Search(len(tails), func(k int) bool {
				return pairs[tails[k]].a >= p.a
			})
			if idx > 0 {
				prev[i] = tails[idx-1]
			}
			if idx == len(tails) {
				tails = append(tails, i)
			} else {
				tails[idx] = i
			}
		}
		var lis []anchor
		for cur := tails[len(tails)-1]; cur >= 0; cur = prev[cur] {
			lis = append(lis, pairs[cur])
		}
		for l, r := 0, len(lis)-1; l < r; l, r = l+1, r-1 {
			lis[l], lis[r] = lis[r], lis[l]
		}
		prevA, prevC := a0, c0
		for _, ancPair := range lis {
			m.alignRange(anc, curr, prevA, ancPair.a, prevC, ancPair.c)
			m.link(ancPair.a, ancPair.c)
			prevA = ancPair.a + 1
			prevC = ancPair.c + 1
		}
		m.alignRange(anc, curr, prevA, a1, prevC, c1)
		return
	}

	// 4. Fallback bounded LCS for small remaining regions with duplicate lines.
	lenA := a1 - a0
	lenC := c1 - c0
	if lenA*lenC > 160_000 {
		return
	}
	dp := make([]int32, (lenA+1)*(lenC+1))
	stride := lenC + 1
	for i := lenA - 1; i >= 0; i-- {
		for j := lenC - 1; j >= 0; j-- {
			if anc[a0+i] == curr[c0+j] {
				dp[i*stride+j] = dp[(i+1)*stride+(j+1)] + 1
			} else if dp[(i+1)*stride+j] >= dp[i*stride+(j+1)] {
				dp[i*stride+j] = dp[(i+1)*stride+j]
			} else {
				dp[i*stride+j] = dp[i*stride+(j+1)]
			}
		}
	}
	i, j := 0, 0
	for i < lenA && j < lenC {
		if anc[a0+i] == curr[c0+j] {
			m.link(a0+i, c0+j)
			i++
			j++
		} else if dp[(i+1)*stride+j] >= dp[i*stride+(j+1)] {
			i++
		} else {
			j++
		}
	}
}

func splitLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	raw := bytes.Split(data, []byte("\n"))
	out := make([]string, len(raw))
	for i, line := range raw {
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		out[i] = string(line)
	}
	return out
}

// --- Hybrid Tier-3 + Tier-1 Occurrence Merger ---

// MergeHybridOccurrences merges Tier-3 line-mapped ancestor SCIP occurrences
// (on unchanged lines) with Tier-1 heuristic occurrences ONLY on unmapped
// (newly added or modified) lines so edited lines stay navigable without
// duplicating or overriding precise symbols on untouched lines.
func MergeHybridOccurrences(mappedSCIP []FileOccurrence, heuristic []FileOccurrence, lm *LineMap) (merged []FileOccurrence, preciseCount int, heuristicCount int) {
	preciseCount = len(mappedSCIP)
	if len(mappedSCIP) == 0 && len(heuristic) == 0 {
		return nil, 0, 0
	}

	merged = make([]FileOccurrence, 0, len(mappedSCIP)+len(heuristic))
	merged = append(merged, mappedSCIP...)

	// Index precise SCIP spans by line for fast overlap rejection.
	scipByLine := make(map[int32][]FileOccurrence, len(mappedSCIP))
	for _, o := range mappedSCIP {
		startLine := o.StartLine
		endLine := o.EndLine
		if endLine < startLine {
			endLine = startLine
		}
		// Bound expansion of pathological multi-line spans to keep memory linear.
		if endLine-startLine > 128 {
			endLine = startLine + 128
		}
		for ln := startLine; ln <= endLine; ln++ {
			scipByLine[ln] = append(scipByLine[ln], o)
		}
	}

	for _, h := range heuristic {
		if lm != nil && hasMappedLine(lm, h.StartLine) {
			continue
		}
		if overlapsSCIPOnLine(h, scipByLine) {
			continue
		}
		merged = append(merged, h)
		heuristicCount++
	}

	sortFileOccurrences(merged)
	return merged, preciseCount, heuristicCount
}

func hasMappedLine(lm *LineMap, currLine int32) bool {
	if lm == nil {
		return false
	}
	_, ok := lm.MapCurrentToAncestor(currLine)
	return ok
}

func overlapsSCIPOnLine(cand FileOccurrence, scipByLine map[int32][]FileOccurrence) bool {
	if len(scipByLine) == 0 {
		return false
	}
	startLine := cand.StartLine
	endLine := cand.EndLine
	if endLine < startLine {
		endLine = startLine
	}
	if endLine-startLine > 128 {
		endLine = startLine + 128
	}
	for ln := startLine; ln <= endLine; ln++ {
		for _, existing := range scipByLine[ln] {
			if occurrencesOverlap(cand, existing) {
				return true
			}
		}
	}
	return false
}

func occurrencesOverlap(a, b FileOccurrence) bool {
	aEndLine, aEndCol := a.EndLine, a.EndCol
	if aEndLine < a.StartLine {
		aEndLine = a.StartLine
	}
	if aEndLine == a.StartLine && aEndCol <= a.StartCol {
		aEndCol = a.StartCol + 1
	}

	bEndLine, bEndCol := b.EndLine, b.EndCol
	if bEndLine < b.StartLine {
		bEndLine = b.StartLine
	}
	if bEndLine == b.StartLine && bEndCol <= b.StartCol {
		bEndCol = b.StartCol + 1
	}

	if aEndLine < b.StartLine || (aEndLine == b.StartLine && aEndCol <= b.StartCol) {
		return false
	}
	if bEndLine < a.StartLine || (bEndLine == a.StartLine && bEndCol <= a.StartCol) {
		return false
	}
	return true
}

// --- Cross-File Location Projection ---

// FileLineMapLoader returns line-mapping metadata for canonicalPath relative to
// the base index commit:
//   - deleted=true: the file no longer exists in the target revision.
//   - unchanged=true: the file bytes are identical to the base index revision.
//   - otherwise: lm maps 1-based ancestor line numbers to current line numbers.
type FileLineMapLoader func(canonicalPath string) (lm *LineMap, deleted bool, unchanged bool)

// ProjectLocationsAcrossFiles filters out locations inside deleted files and
// shifts locations inside modified files forward using their LineMap. Locations
// whose lines were deleted or modified in a changed file are dropped so callers
// never jump to stale lines.
func ProjectLocationsAcrossFiles(locs []SymbolLocation, load FileLineMapLoader) []SymbolLocation {
	if len(locs) == 0 {
		return nil
	}
	if load == nil {
		cp := make([]SymbolLocation, len(locs))
		copy(cp, locs)
		return cp
	}

	type fileState struct {
		lm        *LineMap
		deleted   bool
		unchanged bool
	}
	cache := make(map[string]fileState, 8)
	getState := func(p string) fileState {
		if st, ok := cache[p]; ok {
			return st
		}
		lm, del, unch := load(p)
		st := fileState{lm: lm, deleted: del, unchanged: unch}
		cache[p] = st
		return st
	}

	out := make([]SymbolLocation, 0, len(locs))
	for _, loc := range locs {
		st := getState(loc.Path)
		if st.deleted {
			continue
		}
		if st.unchanged || st.lm == nil {
			out = append(out, loc)
			continue
		}
		newStart, ok := st.lm.MapAncestorToCurrent(loc.StartLine)
		if !ok {
			// Ancestor line was deleted or edited; drop stale location.
			continue
		}
		newEnd := newStart
		if loc.EndLine != loc.StartLine {
			mappedEnd, endOK := st.lm.MapAncestorToCurrent(loc.EndLine)
			if !endOK || mappedEnd < newStart {
				continue
			}
			newEnd = mappedEnd
		}
		projected := loc
		projected.StartLine = newStart
		projected.EndLine = newEnd
		out = append(out, projected)
	}
	if len(out) == 0 {
		return nil
	}
	sortSymbolLocations(out)
	return out
}

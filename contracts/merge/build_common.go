package merge

import (
	"strings"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// Shared build-file text helpers
// ---------------------------------------------------------------------------

func buildNormalizeText(data []byte) (string, bool, bool) {
	if !utf8.Valid(data) {
		return "", false, false
	}
	s := strings.ReplaceAll(string(data), "\r\n", "\n")
	if strings.ContainsRune(s, '\r') || strings.ContainsRune(s, 0) {
		return "", false, false
	}
	s = strings.TrimPrefix(s, "\xef\xbb\xbf")
	trailingNL := strings.HasSuffix(s, "\n")
	return s, trailingNL, true
}

func buildSplitLines(s string, trailingNL bool) []string {
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	if trailingNL && len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// buildOrderedItem is a generic keyed block used by Make, CMake, and Starlark.
type buildOrderedItem struct {
	key      string
	kind     string
	raw      string
	comments []string
	hasBlank bool // blank line preceded this item in the original file
	opaque   bool // true when not safely keyable for concurrent edits
	payload  any
}

func buildMergeOrderedItems(
	base, ours, theirs []buildOrderedItem,
	mergeSame func(b, o, t buildOrderedItem) (buildOrderedItem, bool),
	equalItem func(a, b buildOrderedItem) bool,
) ([]buildOrderedItem, bool) {
	bMap := make(map[string]buildOrderedItem, len(base))
	for _, it := range base {
		if _, dup := bMap[it.key]; dup {
			return nil, false
		}
		bMap[it.key] = it
	}
	oMap := make(map[string]buildOrderedItem, len(ours))
	for _, it := range ours {
		if _, dup := oMap[it.key]; dup {
			return nil, false
		}
		oMap[it.key] = it
	}
	tMap := make(map[string]buildOrderedItem, len(theirs))
	for _, it := range theirs {
		if _, dup := tMap[it.key]; dup {
			return nil, false
		}
		tMap[it.key] = it
	}

	var merged []buildOrderedItem
	handled := make(map[string]struct{}, len(theirs)+len(ours))
	theirsAddedOpaque := false
	oursAddedOpaque := false

	// Emit items in theirs order (base + theirs additions, minus ours deletions).
	for _, ti := range theirs {
		k := ti.key
		handled[k] = struct{}{}
		bi, inB := bMap[k]
		oi, inO := oMap[k]
		switch {
		case inB && inO:
			mi, ok := mergeSame(bi, oi, ti)
			if !ok {
				return nil, false
			}
			merged = append(merged, mi)
		case inB && !inO:
			// Deleted by ours; fail safe if theirs modified it.
			if !equalItem(bi, ti) {
				return nil, false
			}
		case !inB && !inO:
			// Added by theirs only.
			if ti.opaque {
				theirsAddedOpaque = true
			}
			merged = append(merged, ti)
		case !inB && inO:
			// Added by both sides; safe only if identical.
			if !equalItem(oi, ti) {
				return nil, false
			}
			merged = append(merged, oi)
		}
	}

	// Process remaining items present in ours (ours additions or keys deleted by theirs).
	for _, oi := range ours {
		k := oi.key
		if _, done := handled[k]; done {
			continue
		}
		bi, inB := bMap[k]
		if inB {
			// Deleted by theirs; fail safe if ours modified it.
			if !equalItem(bi, oi) {
				return nil, false
			}
			continue
		}
		if oi.opaque {
			oursAddedOpaque = true
		}
		merged = append(merged, oi)
	}

	if oursAddedOpaque && theirsAddedOpaque {
		return nil, false
	}

	return merged, true
}

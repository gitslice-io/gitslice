package merge

import "strings"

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

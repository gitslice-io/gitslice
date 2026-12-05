package diffutil

import (
	"fmt"
	"strings"
	"testing"
)

func TestMerge3(t *testing.T) {
	lines := func(ls ...string) string {
		if len(ls) == 0 {
			return ""
		}
		return strings.Join(ls, "\n") + "\n"
	}
	base := lines("a", "b", "c", "d", "e", "f", "g")
	for _, tc := range []struct {
		name          string
		ours, theirs  string
		want          string
		wantClean     bool
		baseOverrides *string
	}{
		{name: "different lines", ours: lines("A", "b", "c", "d", "e", "f", "g"), theirs: lines("a", "b", "c", "d", "e", "f", "G"), want: lines("A", "b", "c", "d", "e", "f", "G"), wantClean: true},
		{name: "only ours", ours: lines("a", "b", "C", "d", "e", "f", "g"), theirs: base, want: lines("a", "b", "C", "d", "e", "f", "g"), wantClean: true},
		{name: "only theirs", ours: base, theirs: lines("a", "b", "c", "D", "e", "f", "g"), want: lines("a", "b", "c", "D", "e", "f", "g"), wantClean: true},
		{name: "same change", ours: lines("a", "b", "X", "d", "e", "f", "g"), theirs: lines("a", "b", "X", "d", "e", "f", "g", "h"), want: lines("a", "b", "X", "d", "e", "f", "g", "h"), wantClean: true},
		{name: "insert and delete apart", ours: lines("a", "new", "b", "c", "d", "e", "f", "g"), theirs: lines("a", "b", "c", "d", "e", "g"), want: lines("a", "new", "b", "c", "d", "e", "g"), wantClean: true},
		{name: "same line differently", ours: lines("a", "b", "c", "OURS", "e", "f", "g"), theirs: lines("a", "b", "c", "THEIRS", "e", "f", "g"),
			want: lines("a", "b", "c", "<<<<<<< ours", "OURS", "=======", "THEIRS", ">>>>>>> theirs", "e", "f", "g")},
		{name: "adjacent lines", ours: lines("a", "b", "C", "d", "e", "f", "g"), theirs: lines("a", "b", "c", "D", "e", "f", "g"),
			want: lines("a", "b", "<<<<<<< ours", "C", "d", "=======", "c", "D", ">>>>>>> theirs", "e", "f", "g")},
		{name: "insertions at the same point", ours: lines("a", "b", "c", "d", "x", "e", "f", "g"), theirs: lines("a", "b", "c", "d", "y", "e", "f", "g"),
			want: lines("a", "b", "c", "d", "<<<<<<< ours", "x", "=======", "y", ">>>>>>> theirs", "e", "f", "g")},
		{name: "delete what the other changed", ours: lines("a", "b", "c", "e", "f", "g"), theirs: lines("a", "b", "c", "D", "e", "f", "g"),
			want: lines("a", "b", "c", "<<<<<<< ours", "=======", "D", ">>>>>>> theirs", "e", "f", "g")},
		{name: "change beside a conflict joins it", ours: lines("A1", "b", "c", "d", "e", "f", "g"), theirs: lines("A2", "b", "X", "c", "d", "e", "f", "g"),
			want: lines("<<<<<<< ours", "A1", "b", "=======", "A2", "b", "X", ">>>>>>> theirs", "c", "d", "e", "f", "g")},
		{name: "change three lines from a conflict stays apart", ours: lines("a", "B1", "c", "d", "e", "f", "g"), theirs: lines("a", "B2", "c", "d", "e", "F", "g"),
			want: lines("a", "<<<<<<< ours", "B1", "=======", "B2", ">>>>>>> theirs", "c", "d", "e", "F", "g")},
		{name: "clean changes beside each other stay clean", ours: lines("A", "b", "c", "d", "e", "f", "g"), theirs: lines("a", "b", "C", "d", "e", "f", "g"),
			want: lines("A", "b", "C", "d", "e", "f", "g"), wantClean: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, clean := Merge3([]byte(base), []byte(tc.ours), []byte(tc.theirs), "ours", "theirs")
			if string(got) != tc.want || clean != tc.wantClean {
				t.Fatalf("Merge3 = %q (clean %v)\nwant    %q (clean %v)", got, clean, tc.want, tc.wantClean)
			}
		})
	}

	// No trailing newline on either side; markers still start their own line.
	got, clean := Merge3([]byte("a\nb"), []byte("a\nours"), []byte("a\ntheirs"), "ours", "theirs")
	if clean || string(got) != "a\n<<<<<<< ours\nours\n=======\ntheirs\n>>>>>>> theirs\n" {
		t.Fatalf("no trailing newline: %q", got)
	}
	// Both added a file that did not exist.
	if got, clean := Merge3(nil, []byte("x\n"), []byte("y\n"), "ours", "theirs"); clean || string(got) != "<<<<<<< ours\nx\n=======\ny\n>>>>>>> theirs\n" {
		t.Fatalf("empty base: %q", got)
	}

	// A large file with edits far apart merges cleanly and stays exact.
	var big []string
	for i := range 20000 {
		big = append(big, fmt.Sprintf("line %d", i))
	}
	edit := func(i int, s string) string {
		copyLines := append([]string(nil), big...)
		copyLines[i] = s
		return lines(copyLines...)
	}
	got, clean = Merge3([]byte(lines(big...)), []byte(edit(10, "ours")), []byte(edit(19000, "theirs")), "ours", "theirs")
	want := append([]string(nil), big...)
	want[10], want[19000] = "ours", "theirs"
	if !clean || string(got) != lines(want...) {
		t.Fatalf("large file merge was not clean or not exact (clean %v)", clean)
	}
}

// TestMerge3BlockRewrite covers both sides rewriting one test: each kept the
// render line, but put its own declaration on a different side of it. No
// part of either version may land outside the markers, or the merge holds
// both declarations.
func TestMerge3BlockRewrite(t *testing.T) {
	base := "it(\"adds\", () => {\n  render(<P />);\n  click();\n});\n"
	ours := "it(\"adds when signed in\", () => {\n  render(<P />);\n  const btn = a();\n  click();\n});\n"
	theirs := "it(\"adds for admins\", () => {\n  const btn = b();\n  render(<P />);\n  click();\n});\n"
	got, clean := Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs")
	want := "<<<<<<< ours\nit(\"adds when signed in\", () => {\n  render(<P />);\n  const btn = a();\n=======\nit(\"adds for admins\", () => {\n  const btn = b();\n  render(<P />);\n>>>>>>> theirs\n  click();\n});\n"
	if clean || string(got) != want {
		t.Fatalf("Merge3 = clean %v\n%s\nwant conflict\n%s", clean, got, want)
	}
}

func TestMerge3WithHunks(t *testing.T) {
	base := "l1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\nl9\nl10\n"

	// Clean merge yields no hunks.
	merged, hunks := Merge3WithHunks(
		[]byte(base),
		[]byte("L1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\nl9\nl10\n"),
		[]byte("l1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\nl9\nL10\n"),
		"ours", "theirs",
	)
	if len(hunks) != 0 {
		t.Fatalf("expected 0 hunks for clean merge, got %+v", hunks)
	}
	if string(merged) != "L1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\nl9\nL10\n" {
		t.Fatalf("unexpected merged content: %q", string(merged))
	}

	// Multiple disjoint conflicts: verify exact 1-based StartLine/EndLine and Base/Ours/Theirs payloads.
	ours := "l1\nOURS2a\nOURS2b\nl3\nl4\nl5\nl6\nl7\nl8\nOURS9\nl10\n"
	theirs := "l1\nTHEIRS2\nl3\nl4\nl5\nl6\nl7\nl8\nTHEIRS9\nl10\n"
	merged, hunks = Merge3WithHunks([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs")
	if len(hunks) != 2 {
		t.Fatalf("expected 2 hunks, got %d: %+v\nmerged:\n%s", len(hunks), hunks, string(merged))
	}

	mergedLines := strings.Split(strings.TrimSuffix(string(merged), "\n"), "\n")
	// First conflict starts at line 2 ("<<<<<<< ours") and ends at line 7 (">>>>>>> theirs"):
	// 1: l1
	// 2: <<<<<<< ours
	// 3: OURS2a
	// 4: OURS2b
	// 5: =======
	// 6: THEIRS2
	// 7: >>>>>>> theirs
	if hunks[0].StartLine != 2 || hunks[0].EndLine != 7 {
		t.Fatalf("hunk[0] lines = [%d, %d], want [2, 7]", hunks[0].StartLine, hunks[0].EndLine)
	}
	if hunks[0].BaseStartLine != 2 || hunks[0].BaseEndLine != 2 {
		t.Fatalf("hunk[0] base lines = [%d, %d], want [2, 2]", hunks[0].BaseStartLine, hunks[0].BaseEndLine)
	}
	if hunks[0].Base != "l2\n" || hunks[0].Ours != "OURS2a\nOURS2b\n" || hunks[0].Theirs != "THEIRS2\n" {
		t.Fatalf("hunk[0] content = %+v", hunks[0])
	}
	if mergedLines[hunks[0].StartLine-1] != "<<<<<<< ours" || mergedLines[hunks[0].EndLine-1] != ">>>>>>> theirs" {
		t.Fatalf("hunk[0] line markers mismatch: start=%q end=%q", mergedLines[hunks[0].StartLine-1], mergedLines[hunks[0].EndLine-1])
	}

	// Second conflict: 6 unchanged lines (l3..l8) at lines 8..13, then conflict at 14..18.
	if hunks[1].StartLine != 14 || hunks[1].EndLine != 18 {
		t.Fatalf("hunk[1] lines = [%d, %d], want [14, 18]", hunks[1].StartLine, hunks[1].EndLine)
	}
	if hunks[1].BaseStartLine != 9 || hunks[1].BaseEndLine != 9 {
		t.Fatalf("hunk[1] base lines = [%d, %d], want [9, 9]", hunks[1].BaseStartLine, hunks[1].BaseEndLine)
	}
	if hunks[1].Base != "l9\n" || hunks[1].Ours != "OURS9\n" || hunks[1].Theirs != "THEIRS9\n" {
		t.Fatalf("hunk[1] content = %+v", hunks[1])
	}
	if mergedLines[hunks[1].StartLine-1] != "<<<<<<< ours" || mergedLines[hunks[1].EndLine-1] != ">>>>>>> theirs" {
		t.Fatalf("hunk[1] line markers mismatch: start=%q end=%q", mergedLines[hunks[1].StartLine-1], mergedLines[hunks[1].EndLine-1])
	}
}

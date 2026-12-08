package codeintel

import "testing"

func TestParseTargetPos(t *testing.T) {
	p, line, col, err := parseTargetPos("/gitslice/src/server/main.go:42:10")
	if err != nil || p != "/gitslice/src/server/main.go" || line != 42 || col != 10 {
		t.Fatalf("got (%q, %d, %d, %v)", p, line, col, err)
	}
	p2, line2, col2, err := parseTargetPos("C:\\repo\\main.go:7:3")
	if err != nil || p2 != "C:\\repo\\main.go" || line2 != 7 || col2 != 3 {
		t.Fatalf("windows path got (%q, %d, %d, %v)", p2, line2, col2, err)
	}
	for _, bad := range []string{"main.go", "main.go:10", "main.go:0:1", "main.go:1:0", "main.go:a:b"} {
		if _, _, _, err := parseTargetPos(bad); err == nil {
			t.Fatalf("expected error for invalid position %q", bad)
		}
	}
}

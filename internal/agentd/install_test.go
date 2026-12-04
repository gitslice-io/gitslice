package agentd

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestServicePathWithStandardDirs(t *testing.T) {
	home := "/Users/dev"
	goBin := filepath.Join(home, "go", "bin")

	existing := map[string]bool{
		"/usr/local/go/bin": true,
		goBin:               true,
	}
	got := servicePathWithStandardDirs(home, "/opt/homebrew/bin:/usr/bin", func(dir string) bool {
		return existing[dir]
	})
	parts := filepath.SplitList(got)
	want := []string{"/opt/homebrew/bin", "/usr/bin", "/usr/local/go/bin", goBin}
	if strings.Join(parts, "|") != strings.Join(want, "|") {
		t.Fatalf("path = %v, want %v", parts, want)
	}

	// Deduplicates directories already present in PATH and preserves caller order.
	gotDedup := servicePathWithStandardDirs(home, "/usr/local/go/bin:/usr/bin", func(dir string) bool {
		return existing[dir]
	})
	partsDedup := filepath.SplitList(gotDedup)
	wantDedup := []string{"/usr/local/go/bin", "/usr/bin", goBin}
	if strings.Join(partsDedup, "|") != strings.Join(wantDedup, "|") {
		t.Fatalf("dedup path = %v, want %v", partsDedup, wantDedup)
	}

	// Skips standard directories that do not exist on disk.
	gotMissing := servicePathWithStandardDirs(home, "/tools", func(string) bool { return false })
	if gotMissing != "/tools" {
		t.Fatalf("missing-dirs path = %q, want %q", gotMissing, "/tools")
	}
}

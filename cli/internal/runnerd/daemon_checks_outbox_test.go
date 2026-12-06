package runnerd

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSplitCheckRunLogChunks(t *testing.T) {
	short := "hello\nworld\n"
	if got := splitCheckRunLogChunks(short, 100); len(got) != 1 || got[0] != short {
		t.Fatalf("short split = %#v, want [%q]", got, short)
	}

	var b strings.Builder
	for i := 0; i < 40; i++ {
		b.WriteString("2026/12/01 INFO line number here\n")
	}
	full := b.String()
	chunks := splitCheckRunLogChunks(full, 200)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if len(c) > 200 {
			t.Fatalf("chunk %d length = %d, want <= 200", i, len(c))
		}
		if i < len(chunks)-1 && !strings.HasSuffix(c, "\n") {
			t.Fatalf("chunk %d did not split on newline: %q", i, c)
		}
	}
	if strings.Join(chunks, "") != full {
		t.Fatal("rejoined chunks do not equal original log")
	}

	// Multibyte UTF-8 without newlines must not split mid-rune.
	utf8Log := strings.Repeat("é", 120) // 240 bytes
	utf8Chunks := splitCheckRunLogChunks(utf8Log, 75)
	for i, c := range utf8Chunks {
		if !utf8.ValidString(c) {
			t.Fatalf("utf8 chunk %d is not valid UTF-8: %q", i, c)
		}
	}
	if strings.Join(utf8Chunks, "") != utf8Log {
		t.Fatal("rejoined UTF-8 chunks do not equal original")
	}
}

package checkexec

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func TestCappedBufferKeepsHeadAndTail(t *testing.T) {
	var full bytes.Buffer
	var b cappedBuffer
	for i := 0; full.Len() < 3*MaxLogBytes; i++ {
		line := fmt.Sprintf("line %06d\n", i)
		full.WriteString(line)
		if _, err := b.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	got := b.String()
	all := full.String()
	tailSize := MaxLogBytes - logHeadBytes
	if !strings.HasPrefix(got, all[:logHeadBytes]) {
		t.Fatal("log should start with the first logHeadBytes of output")
	}
	if !strings.HasSuffix(got, all[len(all)-tailSize:]) {
		t.Fatal("log should end with the latest output")
	}
	marker := fmt.Sprintf("\n[check log truncated: %d bytes omitted]\n", len(all)-MaxLogBytes)
	if !strings.Contains(got, marker) {
		t.Fatalf("log should report the omitted bytes, want %q", marker)
	}
	if len(got) != MaxLogBytes+len(marker) {
		t.Fatalf("log length = %d, want %d", len(got), MaxLogBytes+len(marker))
	}
}

func TestCappedBufferShortAndSingleLargeWrites(t *testing.T) {
	var short cappedBuffer
	_, _ = short.Write([]byte("ok\n"))
	if got := short.String(); got != "ok\n" {
		t.Fatalf("short log = %q", got)
	}

	var exact cappedBuffer
	data := bytes.Repeat([]byte("x"), MaxLogBytes)
	_, _ = exact.Write(data)
	if got := exact.String(); got != string(data) {
		t.Fatal("a log of exactly MaxLogBytes should be kept whole")
	}

	var large cappedBuffer
	data = append(bytes.Repeat([]byte("a"), 2*MaxLogBytes), []byte("FAIL: the end\n")...)
	n, err := large.Write(data)
	if err != nil || n != len(data) {
		t.Fatalf("Write = %d, %v", n, err)
	}
	if got := large.String(); !strings.HasSuffix(got, "FAIL: the end\n") || !strings.Contains(got, "bytes omitted]") {
		t.Fatalf("a single large write should keep its end, got suffix %q", got[len(got)-40:])
	}
}

func TestCappedBufferPreservesOmittedFailureExcerpts(t *testing.T) {
	var b cappedBuffer
	// Fill head completely.
	_, _ = b.Write(bytes.Repeat([]byte("head line\n"), logHeadBytes/10+5))
	// Emit a Go test failure right in the middle that will be evicted from the ring.
	_, _ = b.Write([]byte("--- FAIL: TestMiddleFailure (1.23s)\n    foo_test.go:42: got 1, want 2\n"))
	// Overwrite the entire tail ring with noisy INFO logs.
	noise := []byte("2026/12/01 12:00:00 INFO grpc request completed duration_ms=1\n")
	for written := 0; written < MaxLogBytes+64*1024; written += len(noise) {
		_, _ = b.Write(noise)
	}
	_, _ = b.Write([]byte("FAIL\tpkg/foo\t91.0s\n"))

	got := b.String()
	for _, want := range []string{
		"[check log truncated:",
		"[captured failure lines from omitted log]",
		"--- FAIL: TestMiddleFailure (1.23s)",
		"foo_test.go:42: got 1, want 2",
		"[end captured failure lines]",
		"FAIL\tpkg/foo\t91.0s",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("truncated log missing %q", want)
		}
	}
}

func TestCappedBufferPreservesNonGoFailureExcerpts(t *testing.T) {
	cases := []struct {
		name string
		line string
	}{
		{"rust test", "test auth::verify_token ... FAILED\n"},
		{"rust compiler", "error[E0308]: mismatched types\n"},
		{"clang", "src/main.c:42:10: error: use of undeclared identifier 'x'\n"},
		{"typescript", "src/app.ts(10,5): error TS2322: Type 'string' is not assignable to type 'number'.\n"},
		{"jest", "FAIL src/components/Button.test.tsx\n"},
		{"node", "TypeError [ERR_INVALID_ARG_TYPE]: The \"path\" argument must be of type string\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var b cappedBuffer
			_, _ = b.Write(bytes.Repeat([]byte("head line\n"), logHeadBytes/10+5))
			_, _ = b.Write([]byte(tc.line))
			noise := []byte("2026/12/01 12:00:00 INFO building target\n")
			for written := 0; written < MaxLogBytes+64*1024; written += len(noise) {
				_, _ = b.Write(noise)
			}
			got := b.String()
			if !strings.Contains(got, strings.TrimSpace(tc.line)) {
				t.Fatalf("truncated log missing %s failure excerpt %q", tc.name, tc.line)
			}
		})
	}
}

package merge

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"gitslice.io/gitslice/core/diffutil"
)

func TestBuildEnrichedConflictHunksGoSymbols(t *testing.T) {
	base := `package calc

type Engine struct {
	Scale int
}

func (e *Engine) Compute(x int) int {
	v := x * e.Scale
	return v
}

func Helper(s string) string {
	return s
}
`
	ours := `package calc

type Engine struct {
	Scale int
}

func (e *Engine) Compute(x int) int {
	v := x * e.Scale * 2
	return v
}

func Helper(s string) string {
	return "ours:" + s
}
`
	theirs := `package calc

type Engine struct {
	Scale int
}

func (e *Engine) Compute(x int) int {
	v := x * e.Scale * 3
	return v
}

func Helper(s string) string {
	return "theirs:" + s
}
`
	_, rawHunks := diffutil.Merge3WithHunks([]byte(base), []byte(ours), []byte(theirs), "changeset", "upstream")
	if len(rawHunks) != 2 {
		t.Fatalf("expected 2 conflict hunks, got %d: %+v", len(rawHunks), rawHunks)
	}

	protoHunks := BuildProtoConflictHunks("/acme/calc/engine.go", []byte(base), []byte(ours), []byte(theirs), rawHunks)
	if len(protoHunks) != 2 {
		t.Fatalf("expected 2 proto hunks, got %d", len(protoHunks))
	}
	if protoHunks[0].GetSymbol() != "(*Engine).Compute" {
		t.Fatalf("hunk[0].Symbol = %q, want (*Engine).Compute", protoHunks[0].GetSymbol())
	}
	if protoHunks[1].GetSymbol() != "Helper" {
		t.Fatalf("hunk[1].Symbol = %q, want Helper", protoHunks[1].GetSymbol())
	}
	if !strings.Contains(protoHunks[0].GetOurs(), "* 2") || !strings.Contains(protoHunks[0].GetTheirs(), "* 3") {
		t.Fatalf("hunk[0] sides mismatch: %+v", protoHunks[0])
	}
	if protoHunks[0].GetStartLine() <= 0 || protoHunks[0].GetEndLine() < protoHunks[0].GetStartLine() {
		t.Fatalf("invalid line range: %+v", protoHunks[0])
	}
}

func TestBuildEnrichedConflictHunksTypeScriptSymbol(t *testing.T) {
	base := `export class UserService {
  load(id: string) {
    return fetch("/users/" + id);
  }
}
`
	ours := `export class UserService {
  load(id: string) {
    return fetch("/v2/users/" + id);
  }
}
`
	theirs := `export class UserService {
  load(id: string) {
    return fetch("/api/users/" + id);
  }
}
`
	_, rawHunks := diffutil.Merge3WithHunks([]byte(base), []byte(ours), []byte(theirs), "changeset", "upstream")
	if len(rawHunks) != 1 {
		t.Fatalf("expected 1 hunk, got %d", len(rawHunks))
	}
	wsHunks := BuildWorkspaceConflictHunks("/acme/web/user.ts", []byte(base), []byte(ours), []byte(theirs), rawHunks)
	if len(wsHunks) != 1 {
		t.Fatalf("expected 1 workspace hunk, got %d", len(wsHunks))
	}
	if wsHunks[0].Symbol != "UserService.load" {
		t.Fatalf("hunk[0].Symbol = %q, want UserService.load", wsHunks[0].Symbol)
	}
}

func TestBuildEnrichedConflictHunksPythonSymbol(t *testing.T) {
	base := `class BillingClient:
    def charge(self, amount: int) -> int:
        return amount * 100


def format_currency(cents: int) -> str:
    return f"${cents}"
`
	ours := `class BillingClient:
    def charge(self, amount: int) -> int:
        return amount * 100 + 5


def format_currency(cents: int) -> str:
    return f"USD {cents}"
`
	theirs := `class BillingClient:
    def charge(self, amount: int) -> int:
        return amount * 100 + 10


def format_currency(cents: int) -> str:
    return f"EUR {cents}"
`
	_, rawHunks := diffutil.Merge3WithHunks([]byte(base), []byte(ours), []byte(theirs), "changeset", "upstream")
	if len(rawHunks) != 2 {
		t.Fatalf("expected 2 hunks, got %d", len(rawHunks))
	}
	wsHunks := BuildWorkspaceConflictHunks("/acme/py/billing.py", []byte(base), []byte(ours), []byte(theirs), rawHunks)
	if len(wsHunks) != 2 {
		t.Fatalf("expected 2 workspace hunks, got %d", len(wsHunks))
	}
	if wsHunks[0].Symbol != "BillingClient.charge" {
		t.Fatalf("hunk[0].Symbol = %q, want BillingClient.charge", wsHunks[0].Symbol)
	}
	if wsHunks[1].Symbol != "format_currency" {
		t.Fatalf("hunk[1].Symbol = %q, want format_currency", wsHunks[1].Symbol)
	}
}

func TestBuildEnrichedConflictHunksCapsCountAndBytesSafely(t *testing.T) {
	// Generate 50 disjoint conflicts with large multi-byte UTF-8 payloads.
	var baseLines, oursLines, theirsLines []string
	bigUTF8 := strings.Repeat("日本語テスト", 400) // > 7200 bytes per side
	for i := 0; i < 50; i++ {
		baseLines = append(baseLines, fmt.Sprintf("ctx-%d-1\nctx-%d-2\nctx-%d-3\nctx-%d-4\nbase-%d-%s\n", i, i, i, i, i, bigUTF8))
		oursLines = append(oursLines, fmt.Sprintf("ctx-%d-1\nctx-%d-2\nctx-%d-3\nctx-%d-4\nours-%d-%s\n", i, i, i, i, i, bigUTF8))
		theirsLines = append(theirsLines, fmt.Sprintf("ctx-%d-1\nctx-%d-2\nctx-%d-3\nctx-%d-4\ntheirs-%d-%s\n", i, i, i, i, i, bigUTF8))
	}
	base := []byte(strings.Join(baseLines, ""))
	ours := []byte(strings.Join(oursLines, ""))
	theirs := []byte(strings.Join(theirsLines, ""))

	_, rawHunks := diffutil.Merge3WithHunks(base, ours, theirs, "changeset", "upstream")
	if len(rawHunks) < 40 {
		t.Fatalf("expected many raw hunks, got %d", len(rawHunks))
	}

	capped := BuildProtoConflictHunks("/acme/big.txt", base, ours, theirs, rawHunks)
	if len(capped) == 0 || len(capped) > MaxConflictHunksPerFile {
		t.Fatalf("capped hunk count = %d, want in [1, %d]", len(capped), MaxConflictHunksPerFile)
	}

	totalBytes := 0
	for i, h := range capped {
		for _, field := range []struct {
			name string
			val  string
		}{
			{"base", h.GetBase()},
			{"ours", h.GetOurs()},
			{"theirs", h.GetTheirs()},
		} {
			if len(field.val) > MaxConflictHunkSideBytes {
				t.Fatalf("hunk[%d].%s len = %d > %d", i, field.name, len(field.val), MaxConflictHunkSideBytes)
			}
			if !utf8.ValidString(field.val) {
				t.Fatalf("hunk[%d].%s is not valid UTF-8 after truncation", i, field.name)
			}
			totalBytes += len(field.val)
		}
	}
	if totalBytes > MaxConflictHunksTotalBytes {
		t.Fatalf("total capped hunk bytes = %d > %d", totalBytes, MaxConflictHunksTotalBytes)
	}
	if !strings.HasSuffix(capped[0].GetOurs(), hunkTruncatedSuffix) {
		t.Fatalf("expected truncated suffix on large hunk side, got tail %q", capped[0].GetOurs()[max(0, len(capped[0].GetOurs())-30):])
	}
}

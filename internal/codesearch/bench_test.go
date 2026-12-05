package codesearch

import (
	"fmt"
	"strings"
	"testing"
)

func syntheticGoSource(numFuncs int) []byte {
	var sb strings.Builder
	sb.WriteString("package benchpkg\n\nimport (\n\t\"context\"\n\t\"fmt\"\n)\n\n")
	sb.WriteString("type Service struct {\n\tPrefix string\n}\n\n")
	for i := 0; i < numFuncs; i++ {
		fmt.Fprintf(&sb, "func (s *Service) HandleOrder%03d(ctx context.Context, id string) error {\n", i)
		fmt.Fprintf(&sb, "\tif id == \"\" {\n\t\treturn fmt.Errorf(\"missing id %%s\", s.Prefix)\n\t}\n")
		fmt.Fprintf(&sb, "\treturn validatePayload%03d(ctx, id)\n}\n\n", i)
	}
	return []byte(sb.String())
}

func syntheticTSSource(numFuncs int) []byte {
	var sb strings.Builder
	sb.WriteString("import { verifyToken } from \"./auth\";\n\n")
	sb.WriteString("export interface OrderPayload { id: string; totalCents: number; }\n\n")
	for i := 0; i < numFuncs; i++ {
		fmt.Fprintf(&sb, "export function processOrder%03d(payload: OrderPayload): boolean {\n", i)
		fmt.Fprintf(&sb, "  return verifyToken(payload.id) && payload.totalCents > %d;\n}\n\n", i)
	}
	return []byte(sb.String())
}

func BenchmarkAnalyzeGoFile(b *testing.B) {
	src := syntheticGoSource(40) // ~7.5 KB typical Go source file
	b.SetBytes(int64(len(src)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := AnalyzeFile("/acme/orders/service.go", src)
		if len(res.Symbols) == 0 {
			b.Fatal("expected symbols")
		}
	}
}

func BenchmarkAnalyzeTSFile(b *testing.B) {
	src := syntheticTSSource(40) // ~5.5 KB typical TS source file
	b.SetBytes(int64(len(src)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := AnalyzeFile("/acme/web/orders.ts", src)
		if len(res.Symbols) == 0 {
			b.Fatal("expected symbols")
		}
	}
}

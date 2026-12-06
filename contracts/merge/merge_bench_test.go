package merge

import (
	"fmt"
	"strings"
	"testing"

	"gitslice.io/gitslice/core/diffutil"
)

func buildGoBenchInputs(funcs int) (base, ours, theirs []byte) {
	var body strings.Builder
	for i := 0; i < funcs; i++ {
		fmt.Fprintf(&body, "\nfunc Handler%03d(id string) string {\n\tif id == \"\" {\n\t\treturn \"empty\"\n\t}\n\treturn fmt.Sprintf(\"h%03d:%%s\", id)\n}\n", i, i)
	}
	b := "package bench\n\nimport (\n\t\"fmt\"\n)\n" + body.String()
	o := "package bench\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n" + body.String() +
		"\nfunc AddedByOurs(s string) string {\n\treturn strings.TrimSpace(s)\n}\n"
	t := "package bench\n\nimport (\n\t\"fmt\"\n\t\"strconv\"\n)\n" + body.String() +
		"\nfunc AddedByTheirs(n int) string {\n\treturn strconv.Itoa(n)\n}\n"
	return []byte(b), []byte(o), []byte(t)
}

func buildTSBenchInputs(funcs int) (base, ours, theirs []byte) {
	var body strings.Builder
	for i := 0; i < funcs; i++ {
		fmt.Fprintf(&body, "\nexport function handler%03d(id: string): string {\n  if (!id) {\n    return \"empty\";\n  }\n  return `${prefix}:%03d:${id}`;\n}\n", i, i)
	}
	b := "import { prefix } from \"./core\";\n" + body.String()
	o := "import { prefix } from \"./core\";\nimport { formatId } from \"./fmt\";\n" + body.String() +
		"\nexport function addedByOurs(id: string): string {\n  return formatId(id);\n}\n"
	t := "import { prefix } from \"./core\";\nimport { parseId } from \"./parse\";\n" + body.String() +
		"\nexport function addedByTheirs(raw: string): string {\n  return parseId(raw);\n}\n"
	return []byte(b), []byte(o), []byte(t)
}

func buildJSONBenchInputs(keys int) (base, ours, theirs []byte) {
	lines := make([]string, 0, keys+5)
	lines = append(lines, "{", `  "service": "bench",`, `  "entries": {`)
	for i := 0; i < keys; i++ {
		comma := ","
		if i == keys-1 {
			comma = ""
		}
		lines = append(lines, fmt.Sprintf(`    "key_%04d": "value_%04d"%s`, i, i, comma))
	}
	lines = append(lines, "  }", "}")
	b := strings.Join(lines, "\n") + "\n"

	oursLines := append([]string(nil), lines[:len(lines)-2]...)
	oursLines[len(oursLines)-1] += ","
	oursLines = append(oursLines, `    "agent_ours_key": "ours_value"`, "  }", "}")

	theirsLines := append([]string(nil), lines[:len(lines)-2]...)
	theirsLines[len(theirsLines)-1] += ","
	theirsLines = append(theirsLines, `    "agent_theirs_key": "theirs_value"`, "  }", "}")
	return []byte(b), []byte(strings.Join(oursLines, "\n") + "\n"), []byte(strings.Join(theirsLines, "\n") + "\n")
}

func BenchmarkTryAutoMerge(b *testing.B) {
	sizes := []struct {
		name  string
		funcs int
	}{
		{"Small_50L", 8},
		{"Medium_400L", 65},
		{"Large_2000L", 330},
	}

	for _, sz := range sizes {
		goBase, goOurs, goTheirs := buildGoBenchInputs(sz.funcs)
		b.Run("Go/"+sz.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(goBase)))
			for i := 0; i < b.N; i++ {
				if _, ok := TryAutoMerge("pkg/bench/handlers.go", goBase, goOurs, goTheirs); !ok {
					b.Fatal("expected clean Go AST merge")
				}
			}
		})

		tsBase, tsOurs, tsTheirs := buildTSBenchInputs(sz.funcs)
		b.Run("TypeScript/"+sz.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(tsBase)))
			for i := 0; i < b.N; i++ {
				if _, ok := TryAutoMerge("src/bench/handlers.ts", tsBase, tsOurs, tsTheirs); !ok {
					b.Fatal("expected clean TS AST merge")
				}
			}
		})

		jBase, jOurs, jTheirs := buildJSONBenchInputs(sz.funcs * 6)
		b.Run("JSON/"+sz.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(jBase)))
			for i := 0; i < b.N; i++ {
				if _, ok := TryAutoMerge("config/bench.json", jBase, jOurs, jTheirs); !ok {
					b.Fatal("expected clean JSON merge")
				}
			}
		})

		b.Run("Pipeline_Diff3Fallback_Go/"+sz.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(goBase)))
			for i := 0; i < b.N; i++ {
				merged, clean := diffutil.Merge3(goBase, goOurs, goTheirs, "ours", "theirs")
				if clean {
					if _, valid := ValidateMerged("pkg/bench/handlers.go", goBase, goOurs, goTheirs, merged); !valid {
						b.Fatal("expected valid Go line merge")
					}
				} else if _, ok := TryAutoMerge("pkg/bench/handlers.go", goBase, goOurs, goTheirs); !ok {
					b.Fatal("expected clean Go pipeline merge")
				}
			}
		})
	}
}

package main

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/merge"
	"gitslice.io/gitslice/core/diffutil"
)

type benchFixture struct {
	Language  string
	FilePath  string
	SizeLabel string
	Base      []byte
	Ours      []byte
	Theirs    []byte
	Lines     int
	Bytes     int
}

// RunLatencyBenchmarks measures per-file merge latency (median, p95, throughput)
// on small (~50 lines), medium (~400 lines), and large (~2,000 lines) files across
// Go, TypeScript, and JSON.
func RunLatencyBenchmarks(cfg ToolConfig) ([]LatencyRow, []StartupBaseline, error) {
	fixtures := buildLatencyFixtures()
	tmpRoot, err := os.MkdirTemp("", "merge-eval-bench-*")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(tmpRoot)

	var rows []LatencyRow

	for _, fx := range fixtures {
		// Pre-stage fixture files on disk for subprocess tools so fixture writes are not timed.
		fxDir := filepath.Join(tmpRoot, fmt.Sprintf("%s_%s", strings.ToLower(fx.Language), fx.SizeLabel))
		baseFile, oursFile, theirsFile, err := writeFixtureFiles(fxDir, filepath.Base(fx.FilePath), fx.Base, fx.Ours, fx.Theirs)
		if err != nil {
			return nil, nil, err
		}
		outFile := filepath.Join(fxDir, "out_"+filepath.Base(fx.FilePath))
		xdgDir := filepath.Join(fxDir, "xdg")
		_ = os.MkdirAll(xdgDir, 0o700)

		inProcIters := 200
		subProcIters := 30
		if fx.SizeLabel == "large" {
			inProcIters = 50
			subProcIters = 15
		}

		// 1. Gitslice TryAutoMerge (in-process direct)
		rows = append(rows, measureLoop("gitslice_ast_direct", "in-process", fx, 5, inProcIters, func() bool {
			_, ok := merge.TryAutoMerge(fx.FilePath, fx.Base, fx.Ours, fx.Theirs)
			return ok
		}))

		// 2. Gitslice full pipeline (diffutil.Merge3 -> ValidateMerged / TryAutoMerge, in-process)
		rows = append(rows, measureLoop("gitslice", "in-process", fx, 5, inProcIters, func() bool {
			merged, clean := diffutil.Merge3(fx.Base, fx.Ours, fx.Theirs, "ours", "theirs")
			if clean {
				_, clean = merge.ValidateMerged(fx.FilePath, fx.Base, fx.Ours, fx.Theirs, merged)
			} else {
				_, clean = merge.TryAutoMerge(fx.FilePath, fx.Base, fx.Ours, fx.Theirs)
			}
			return clean
		}))

		// 3. diffutil.Merge3 (in-process line baseline)
		rows = append(rows, measureLoop("diffutil_line", "in-process", fx, 5, inProcIters, func() bool {
			_, clean := diffutil.Merge3(fx.Base, fx.Ours, fx.Theirs, "ours", "theirs")
			return clean
		}))

		// 4. git merge-file (subprocess)
		rows = append(rows, measureLoop("git_merge_file", "subprocess", fx, 3, subProcIters, func() bool {
			cmd := exec.Command("git", "merge-file", "-p", "-q", oursFile, baseFile, theirsFile)
			var out bytes.Buffer
			cmd.Stdout = &out
			return cmd.Run() == nil
		}))

		// 5. mergiraf merge (subprocess)
		if cfg.MergirafBin != "" {
			env := append(os.Environ(), "XDG_DATA_HOME="+xdgDir)
			rows = append(rows, measureLoop("mergiraf", "subprocess", fx, 3, subProcIters, func() bool {
				cmd := exec.Command(cfg.MergirafBin, "merge", baseFile, oursFile, theirsFile, "-o", outFile, "-p", fx.FilePath)
				cmd.Env = env
				return cmd.Run() == nil
			}))
		}

		// 6. weave-driver (subprocess)
		if cfg.WeaveBin != "" {
			rows = append(rows, measureLoop("weave", "subprocess", fx, 3, subProcIters, func() bool {
				cmd := exec.Command(cfg.WeaveBin, baseFile, oursFile, theirsFile, "-o", outFile, "-p", fx.FilePath)
				return cmd.Run() == nil
			}))
		}
	}

	var startups []StartupBaseline
	startups = append(startups, measureStartup("git_merge_file", "git --version", "git", []string{"--version"}, 30))
	if cfg.MergirafBin != "" {
		startups = append(startups, measureStartup("mergiraf", "mergiraf --version", cfg.MergirafBin, []string{"--version"}, 30))
	}
	if cfg.WeaveBin != "" {
		startups = append(startups, measureStartup("weave", "weave-driver --version", cfg.WeaveBin, []string{"--version"}, 30))
	}

	return rows, startups, nil
}

func measureLoop(tool, mode string, fx benchFixture, warmup, iters int, fn func() bool) LatencyRow {
	var clean bool
	for i := 0; i < warmup; i++ {
		clean = fn()
	}
	samples := make([]float64, iters)
	var sum float64
	for i := 0; i < iters; i++ {
		start := time.Now()
		clean = fn()
		ms := float64(time.Since(start).Nanoseconds()) / 1e6
		samples[i] = ms
		sum += ms
	}
	sort.Float64s(samples)
	median := percentile(samples, 0.50)
	p95 := percentile(samples, 0.95)
	mean := sum / float64(iters)
	fps := 0.0
	if median > 0 {
		fps = 1000.0 / median
	}
	return LatencyRow{
		Tool:          tool,
		ExecutionMode: mode,
		Language:      fx.Language,
		SizeLabel:     fx.SizeLabel,
		Lines:         fx.Lines,
		Bytes:         fx.Bytes,
		Iterations:    iters,
		ResolvedClean: clean,
		MedianMs:      round3(median),
		P95Ms:         round3(p95),
		MeanMs:        round3(mean),
		MinMs:         round3(samples[0]),
		MaxMs:         round3(samples[len(samples)-1]),
		FilesPerSec:   round1(fps),
	}
}

func measureStartup(tool, label, bin string, args []string, iters int) StartupBaseline {
	for i := 0; i < 3; i++ {
		_ = exec.Command(bin, args...).Run()
	}
	samples := make([]float64, iters)
	for i := 0; i < iters; i++ {
		start := time.Now()
		_ = exec.Command(bin, args...).Run()
		samples[i] = float64(time.Since(start).Nanoseconds()) / 1e6
	}
	sort.Float64s(samples)
	return StartupBaseline{
		Tool:       tool,
		Command:    label,
		Iterations: iters,
		MedianMs:   round3(percentile(samples, 0.50)),
		P95Ms:      round3(percentile(samples, 0.95)),
	}
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }
func round1(v float64) float64 { return math.Round(v*10) / 10 }

func buildLatencyFixtures() []benchFixture {
	sizes := []struct {
		label string
		funcs int
	}{
		{"small", 8},   // ~50 lines
		{"medium", 65}, // ~400 lines
		{"large", 330}, // ~2,000 lines
	}
	var out []benchFixture
	for _, s := range sizes {
		out = append(out, makeGoFixture(s.label, s.funcs))
		out = append(out, makeTSFixture(s.label, s.funcs))
		out = append(out, makeJSONFixture(s.label, s.funcs*6))
	}
	return out
}

func makeGoFixture(label string, count int) benchFixture {
	var baseBody strings.Builder
	for i := 0; i < count; i++ {
		fmt.Fprintf(&baseBody, "\nfunc Handler%03d(id string) string {\n\tif id == \"\" {\n\t\treturn \"empty\"\n\t}\n\treturn fmt.Sprintf(\"h%03d:%%s\", id)\n}\n", i, i)
	}
	base := "package bench\n\nimport (\n\t\"fmt\"\n)\n" + baseBody.String()
	ours := "package bench\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n" + baseBody.String() +
		"\nfunc AddedByOurs(s string) string {\n\treturn strings.TrimSpace(s)\n}\n"
	theirs := "package bench\n\nimport (\n\t\"fmt\"\n\t\"strconv\"\n)\n" + baseBody.String() +
		"\nfunc AddedByTheirs(n int) string {\n\treturn strconv.Itoa(n)\n}\n"
	return benchFixture{
		Language:  "Go",
		FilePath:  "pkg/bench/handlers.go",
		SizeLabel: label,
		Base:      []byte(base),
		Ours:      []byte(ours),
		Theirs:    []byte(theirs),
		Lines:     strings.Count(base, "\n"),
		Bytes:     len(base),
	}
}

func makeTSFixture(label string, count int) benchFixture {
	var baseBody strings.Builder
	for i := 0; i < count; i++ {
		fmt.Fprintf(&baseBody, "\nexport function handler%03d(id: string): string {\n  if (!id) {\n    return \"empty\";\n  }\n  return `${prefix}:%03d:${id}`;\n}\n", i, i)
	}
	base := "import { prefix } from \"./core\";\n" + baseBody.String()
	ours := "import { prefix } from \"./core\";\nimport { formatId } from \"./fmt\";\n" + baseBody.String() +
		"\nexport function addedByOurs(id: string): string {\n  return formatId(id);\n}\n"
	theirs := "import { prefix } from \"./core\";\nimport { parseId } from \"./parse\";\n" + baseBody.String() +
		"\nexport function addedByTheirs(raw: string): string {\n  return parseId(raw);\n}\n"
	return benchFixture{
		Language:  "TypeScript",
		FilePath:  "src/bench/handlers.ts",
		SizeLabel: label,
		Base:      []byte(base),
		Ours:      []byte(ours),
		Theirs:    []byte(theirs),
		Lines:     strings.Count(base, "\n"),
		Bytes:     len(base),
	}
}

func makeJSONFixture(label string, keys int) benchFixture {
	var baseLines []string
	baseLines = append(baseLines, "{", `  "service": "bench",`, `  "entries": {`)
	for i := 0; i < keys; i++ {
		comma := ","
		if i == keys-1 {
			comma = ""
		}
		baseLines = append(baseLines, fmt.Sprintf(`    "key_%04d": "value_%04d"%s`, i, i, comma))
	}
	baseLines = append(baseLines, "  }", "}")
	base := strings.Join(baseLines, "\n") + "\n"

	oursLines := make([]string, 0, len(baseLines)+1)
	oursLines = append(oursLines, baseLines[:len(baseLines)-2]...)
	oursLines[len(oursLines)-1] += ","
	oursLines = append(oursLines, `    "agent_ours_key": "ours_value"`, "  }", "}")
	ours := strings.Join(oursLines, "\n") + "\n"

	theirsLines := make([]string, 0, len(baseLines)+1)
	theirsLines = append(theirsLines, baseLines[:len(baseLines)-2]...)
	theirsLines[len(theirsLines)-1] += ","
	theirsLines = append(theirsLines, `    "agent_theirs_key": "theirs_value"`, "  }", "}")
	theirs := strings.Join(theirsLines, "\n") + "\n"

	return benchFixture{
		Language:  "JSON",
		FilePath:  "config/bench.json",
		SizeLabel: label,
		Base:      []byte(base),
		Ours:      []byte(ours),
		Theirs:    []byte(theirs),
		Lines:     strings.Count(base, "\n"),
		Bytes:     len(base),
	}
}

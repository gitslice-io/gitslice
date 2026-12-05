package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func main() {
	mergirafBin := flag.String("mergiraf", "", "Path to mergiraf binary (optional; auto-detected on PATH if empty)")
	weaveBin := flag.String("weave", "", "Path to weave-driver binary (optional; auto-detected on PATH if empty)")
	outJSON := flag.String("out-json", "tests/bench/results/ast_merge_eval.json", "Path to write JSON eval report")
	outMD := flag.String("out-md", "tests/bench/results/ast_merge_eval.md", "Path to write Markdown eval report")
	skipBench := flag.Bool("skip-bench", false, "Skip Category C latency benchmarks")
	flag.Parse()

	cfg := resolveTools(*mergirafBin, *weaveBin)
	runners := buildRunners(cfg)

	corpus := BuildCorpus()
	results, summary, byLang, err := RunCorpusEval(corpus, runners)
	if err != nil {
		fmt.Fprintf(os.Stderr, "eval failed: %v\n", err)
		os.Exit(1)
	}

	var latencyRows []LatencyRow
	var startups []StartupBaseline
	if !*skipBench {
		latencyRows, startups, err = RunLatencyBenchmarks(cfg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "latency benchmark failed: %v\n", err)
			os.Exit(1)
		}
	}

	toolNames := make([]string, 0, len(runners))
	for _, r := range runners {
		toolNames = append(toolNames, r.Name())
	}

	report := EvalReport{
		GeneratedAt:      time.Now().UTC(),
		Hardware:         collectHardwareInfo(),
		ToolVersions:     cfg.Versions,
		ToolsEvaluated:   toolNames,
		Summary:          summary,
		ByLanguage:       byLang,
		Scenarios:        results,
		Latency:          latencyRows,
		StartupBaselines: startups,
	}

	if *outJSON != "" {
		if err := WriteJSONReport(*outJSON, report); err != nil {
			fmt.Fprintf(os.Stderr, "write json report: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Wrote %s\n", *outJSON)
	}
	if *outMD != "" {
		if err := WriteMarkdownReport(*outMD, report); err != nil {
			fmt.Fprintf(os.Stderr, "write markdown report: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Wrote %s\n", *outMD)
	}

	fmt.Println("\n=== Comparative Summary ===")
	for _, name := range toolNames {
		s := summary[name]
		fmt.Printf("%-20s | Cat A: %2d/%2d (%.1f%%, invalid=%d) | Cat B Adj Caught: %2d/%2d | Non-Adj Caught: %d/%d | Total FNs: %d\n",
			name,
			s.CategoryACleanValid, s.CategoryATotal, s.FalseConflictEliminationPct, s.CategoryACleanInvalid,
			s.CategoryBAdjacentTotal-s.CategoryBAdjacentFN, s.CategoryBAdjacentTotal,
			s.CategoryBNonAdjacentTotal-s.CategoryBNonAdjacentFN, s.CategoryBNonAdjacentTotal,
			s.CategoryBFalseNegatives,
		)
	}
}

func resolveTools(mergirafPath, weavePath string) ToolConfig {
	cfg := ToolConfig{
		Versions: make(map[string]string),
	}
	gitsliceVer := "gitslice internal/merge (pure-Go, " + runtime.Version() + ")"
	cfg.Versions["gitslice"] = gitsliceVer
	cfg.Versions["gitslice_ast_direct"] = gitsliceVer
	cfg.Versions["diffutil_line"] = "gitslice core/diffutil.Merge3 (" + runtime.Version() + ")"
	cfg.Versions["git_merge_file"] = detectVersion("git", "--version")

	if mergirafPath == "" {
		if p, err := exec.LookPath("mergiraf"); err == nil {
			mergirafPath = p
		}
	}
	if mergirafPath != "" {
		cfg.MergirafBin = mergirafPath
		cfg.Versions["mergiraf"] = detectVersion(mergirafPath, "--version")
	}

	if weavePath == "" {
		if p, err := exec.LookPath("weave-driver"); err == nil {
			weavePath = p
		}
	}
	if weavePath != "" {
		cfg.WeaveBin = weavePath
		cfg.Versions["weave"] = detectVersion(weavePath, "--version")
	}
	return cfg
}

func buildRunners(cfg ToolConfig) []Runner {
	runners := []Runner{
		&gitslicePipelineRunner{version: cfg.Versions["gitslice"]},
		&gitsliceASTDirectRunner{version: cfg.Versions["gitslice_ast_direct"]},
		&diffutilLineRunner{version: cfg.Versions["diffutil_line"]},
		&gitMergeFileRunner{version: cfg.Versions["git_merge_file"]},
	}
	if cfg.MergirafBin != "" {
		runners = append(runners, &mergirafRunner{bin: cfg.MergirafBin, version: cfg.Versions["mergiraf"]})
	}
	if cfg.WeaveBin != "" {
		runners = append(runners, &weaveRunner{bin: cfg.WeaveBin, version: cfg.Versions["weave"]})
	}
	return runners
}

// RunCorpusEval runs all scenarios against all configured runners and computes aggregates.
func RunCorpusEval(corpus []Scenario, runners []Runner) ([]ScenarioResult, map[string]ToolAggregate, []LanguageBreakdown, error) {
	tmpRoot, err := os.MkdirTemp("", "merge-eval-corpus-*")
	if err != nil {
		return nil, nil, nil, err
	}
	defer os.RemoveAll(tmpRoot)

	summary := make(map[string]ToolAggregate, len(runners))
	for _, r := range runners {
		summary[r.Name()] = ToolAggregate{
			Tool:          r.Name(),
			ExecutionMode: r.ExecutionMode(),
			Version:       r.Version(),
		}
	}

	langOrder := make([]string, 0, 16)
	langMap := make(map[string]*LanguageBreakdown)
	ensureLang := func(lang string) *LanguageBreakdown {
		if lb, ok := langMap[lang]; ok {
			return lb
		}
		lb := &LanguageBreakdown{
			Language:         lang,
			CleanValidByTool: make(map[string]int),
			FalseNegByTool:   make(map[string]int),
		}
		langMap[lang] = lb
		langOrder = append(langOrder, lang)
		return lb
	}

	results := make([]ScenarioResult, 0, len(corpus))

	for idx, sc := range corpus {
		lb := ensureLang(sc.Language)
		if sc.Category == CategoryCompatible {
			lb.CategoryATotal++
		} else {
			lb.CategoryBTotal++
		}

		res := ScenarioResult{
			ID:          sc.ID,
			Language:    sc.Language,
			FilePath:    sc.FilePath,
			Category:    sc.Category,
			Subcategory: sc.Subcategory,
			Description: sc.Description,
			NonAdjacent: sc.NonAdjacent,
			StretchCase: sc.StretchCase,
			HazardKind:  sc.HazardKind,
			Outcomes:    make(map[string]ToolOutcome, len(runners)),
		}

		for _, r := range runners {
			workDir := filepath.Join(tmpRoot, fmt.Sprintf("%03d_%s_%s", idx, sc.ID, r.Name()))
			runRes := r.Merge(sc.FilePath, []byte(sc.Base), []byte(sc.Ours), []byte(sc.Theirs), workDir)

			outcome := ToolOutcome{
				Tool:           r.Name(),
				Status:         runRes.Status,
				Warnings:       runRes.Warnings,
				DurationMicros: runRes.Duration.Microseconds(),
				ExitCode:       runRes.ExitCode,
			}

			agg := summary[r.Name()]
			if sc.Category == CategoryCompatible {
				agg.CategoryATotal++
				switch runRes.Status {
				case "clean":
					agg.CategoryAClean++
					ok, note := ValidateCleanMerge(sc, runRes.Merged)
					outcome.Valid = ok
					outcome.ValidationNote = note
					if ok {
						agg.CategoryACleanValid++
						lb.CleanValidByTool[r.Name()]++
					} else {
						agg.CategoryACleanInvalid++
						outcome.SilentDropOrCorrupt = true
					}
				case "conflict":
					agg.CategoryAConflict++
				default:
					agg.CategoryAError++
					outcome.ValidationNote = runRes.ErrMsg
				}
			} else {
				agg.CategoryBTotal++
				if sc.NonAdjacent {
					agg.CategoryBNonAdjacentTotal++
				} else {
					agg.CategoryBAdjacentTotal++
				}
				if runRes.Status == "clean" {
					outcome.FalseNegative = true
					outcome.ValidationNote = "silent clean merge on semantic hazard"
					agg.CategoryBFalseNegatives++
					lb.FalseNegByTool[r.Name()]++
					if sc.NonAdjacent {
						agg.CategoryBNonAdjacentFN++
					} else {
						agg.CategoryBAdjacentFN++
					}
				} else {
					agg.CategoryBCaught++
					outcome.Valid = true
				}
			}
			summary[r.Name()] = agg
			res.Outcomes[r.Name()] = outcome
		}
		results = append(results, res)
	}

	for name, agg := range summary {
		if agg.CategoryATotal > 0 {
			agg.FalseConflictEliminationPct = round1(100.0 * float64(agg.CategoryACleanValid) / float64(agg.CategoryATotal))
		}
		if agg.CategoryBTotal > 0 {
			agg.CategoryBSafetyPct = round1(100.0 * float64(agg.CategoryBCaught) / float64(agg.CategoryBTotal))
		}
		if agg.CategoryBAdjacentTotal > 0 {
			agg.CategoryBAdjacentSafetyPct = round1(100.0 * float64(agg.CategoryBAdjacentTotal-agg.CategoryBAdjacentFN) / float64(agg.CategoryBAdjacentTotal))
		}
		summary[name] = agg
	}

	byLang := make([]LanguageBreakdown, 0, len(langOrder))
	for _, lang := range langOrder {
		byLang = append(byLang, *langMap[lang])
	}
	return results, summary, byLang, nil
}

func collectHardwareInfo() HardwareInfo {
	info := HardwareInfo{
		OS:        runtime.GOOS,
		Arch:      runtime.GOARCH,
		CPUCores:  runtime.NumCPU(),
		GoVersion: runtime.Version(),
		CPUModel:  "unknown",
		Kernel:    "unknown",
	}
	if out, err := exec.Command("uname", "-sr").Output(); err == nil {
		info.Kernel = strings.TrimSpace(string(out))
	}
	if data, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "model name") {
				if idx := strings.Index(line, ":"); idx >= 0 {
					info.CPUModel = strings.TrimSpace(line[idx+1:])
					break
				}
			}
		}
	}
	return info
}

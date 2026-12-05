package main

import "time"

// Category distinguishes compatible concurrent edits from semantic hazards.
type Category string

const (
	CategoryCompatible Category = "A_compatible"
	CategoryHazard     Category = "B_hazard"
)

// Scenario defines one deterministic 3-way merge test case.
type Scenario struct {
	ID             string   `json:"id"`
	Language       string   `json:"language"`
	FilePath       string   `json:"file_path"`
	Category       Category `json:"category"`
	Subcategory    string   `json:"subcategory"`
	Description    string   `json:"description"`
	NonAdjacent    bool     `json:"non_adjacent,omitempty"`
	StretchCase    bool     `json:"stretch_case,omitempty"`
	Base           string   `json:"-"`
	Ours           string   `json:"-"`
	Theirs         string   `json:"-"`
	MustContain    []string `json:"-"` // Expected semantic tokens preserved in a valid Category A merge.
	MustNotContain []string `json:"-"` // Disallowed tokens in a valid merge.
	HazardKind     string   `json:"hazard_kind,omitempty"`
}

// ToolOutcome records one tool's outcome on one scenario.
type ToolOutcome struct {
	Tool                string   `json:"tool"`
	Status              string   `json:"status"` // "clean", "conflict", "error", "skipped"
	Valid               bool     `json:"valid"`  // For Category A clean merges: passed syntax + preservation checks.
	FalseNegative       bool     `json:"false_negative,omitempty"`
	SilentDropOrCorrupt bool     `json:"silent_drop_or_corrupt,omitempty"`
	ValidationNote      string   `json:"validation_note,omitempty"`
	Warnings            []string `json:"warnings,omitempty"`
	DurationMicros      int64    `json:"duration_us"`
	ExitCode            int      `json:"exit_code"`
}

// ScenarioResult bundles a scenario's metadata with all tool outcomes.
type ScenarioResult struct {
	ID          string                 `json:"id"`
	Language    string                 `json:"language"`
	FilePath    string                 `json:"file_path"`
	Category    Category               `json:"category"`
	Subcategory string                 `json:"subcategory"`
	Description string                 `json:"description"`
	NonAdjacent bool                   `json:"non_adjacent,omitempty"`
	StretchCase bool                   `json:"stretch_case,omitempty"`
	HazardKind  string                 `json:"hazard_kind,omitempty"`
	Outcomes    map[string]ToolOutcome `json:"outcomes"`
}

// ToolAggregate summarizes Category A & Category B performance for one tool.
type ToolAggregate struct {
	Tool                        string  `json:"tool"`
	ExecutionMode               string  `json:"execution_mode"` // "in-process" or "subprocess"
	Version                     string  `json:"version"`
	CategoryATotal              int     `json:"category_a_total"`
	CategoryAClean              int     `json:"category_a_clean"`
	CategoryACleanValid         int     `json:"category_a_clean_valid"`
	CategoryACleanInvalid       int     `json:"category_a_clean_invalid"`
	CategoryAConflict           int     `json:"category_a_conflict"`
	CategoryAError              int     `json:"category_a_error"`
	FalseConflictEliminationPct float64 `json:"false_conflict_elimination_pct"`
	CategoryBTotal              int     `json:"category_b_total"`
	CategoryBAdjacentTotal      int     `json:"category_b_adjacent_total"`
	CategoryBNonAdjacentTotal   int     `json:"category_b_non_adjacent_total"`
	CategoryBCaught             int     `json:"category_b_caught"`
	CategoryBFalseNegatives     int     `json:"category_b_false_negatives"`
	CategoryBAdjacentFN         int     `json:"category_b_adjacent_false_negatives"`
	CategoryBNonAdjacentFN      int     `json:"category_b_non_adjacent_false_negatives"`
	CategoryBSafetyPct          float64 `json:"category_b_safety_pct"`
	CategoryBAdjacentSafetyPct  float64 `json:"category_b_adjacent_safety_pct"`
}

// LanguageBreakdown summarizes per-language results across tools.
type LanguageBreakdown struct {
	Language         string         `json:"language"`
	CategoryATotal   int            `json:"category_a_total"`
	CategoryBTotal   int            `json:"category_b_total"`
	CleanValidByTool map[string]int `json:"clean_valid_by_tool"`
	FalseNegByTool   map[string]int `json:"false_negatives_by_tool"`
}

// LatencyRow captures Category C latency metrics for one (tool, language, size) point.
type LatencyRow struct {
	Tool          string  `json:"tool"`
	ExecutionMode string  `json:"execution_mode"`
	Language      string  `json:"language"`
	SizeLabel     string  `json:"size_label"` // "small", "medium", "large"
	Lines         int     `json:"lines"`
	Bytes         int     `json:"bytes"`
	Iterations    int     `json:"iterations"`
	ResolvedClean bool    `json:"resolved_clean"`
	MedianMs      float64 `json:"median_ms"`
	P95Ms         float64 `json:"p95_ms"`
	MeanMs        float64 `json:"mean_ms"`
	MinMs         float64 `json:"min_ms"`
	MaxMs         float64 `json:"max_ms"`
	FilesPerSec   float64 `json:"files_per_sec"`
}

// StartupBaseline measures process spawn overhead for subprocess tools.
type StartupBaseline struct {
	Tool       string  `json:"tool"`
	Command    string  `json:"command"`
	Iterations int     `json:"iterations"`
	MedianMs   float64 `json:"median_ms"`
	P95Ms      float64 `json:"p95_ms"`
}

// HardwareInfo records host environment metadata for reproducibility.
type HardwareInfo struct {
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	Kernel    string `json:"kernel"`
	CPUModel  string `json:"cpu_model"`
	CPUCores  int    `json:"cpu_cores"`
	GoVersion string `json:"go_version"`
}

// EvalReport is the top-level JSON artifact written to tests/bench/results/ast_merge_eval.json.
type EvalReport struct {
	GeneratedAt      time.Time                `json:"generated_at"`
	Hardware         HardwareInfo             `json:"hardware"`
	ToolVersions     map[string]string        `json:"tool_versions"`
	ToolsEvaluated   []string                 `json:"tools_evaluated"`
	Summary          map[string]ToolAggregate `json:"summary"`
	ByLanguage       []LanguageBreakdown      `json:"by_language"`
	Scenarios        []ScenarioResult         `json:"scenarios"`
	Latency          []LatencyRow             `json:"latency_benchmarks"`
	StartupBaselines []StartupBaseline        `json:"subprocess_startup_baselines"`
}

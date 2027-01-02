// Package blood implements the self-contained Blood language ecosystem plugin,
// including effect-aware early-cutoff (`needs { ... }` / `fails { ... }`) and
// `provide { MemFs, Clock.Fixed, ... }` hermetic test inference.
package blood

import (
	"bufio"
	"encoding/json"
	"strings"

	"gitslice.io/gitslice/build/diag"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
)

// Plugin implements lang.Plugin for Blood.
type Plugin struct {
	lang.BasePlugin
}

func New() Plugin { return Plugin{} }

func (Plugin) Name() string { return "blood" }
func (Plugin) Capabilities() lang.Capabilities {
	return lang.Capabilities{
		Discovery:   lang.PrecisionHeuristic,
		RuntimeDeps: lang.PrecisionHeuristic,
	}
}

func (Plugin) Discover(ctx lang.DiscoverContext, g *graph.Graph) error {
	return discoverBloodTargets(ctx.WorkspaceRoot, ctx.Account, ctx.Env, g)
}

func (Plugin) DiagnosticFormats() map[string]diag.ParserFunc {
	return map[string]diag.ParserFunc{
		"blood":      ParseBlood,
		"blood-json": ParseBlood,
	}
}

func (Plugin) SuppressionRules() map[string][]diag.SuppressionRule {
	return map[string][]diag.SuppressionRule{
		".blood": {
			{Token: "@skip(", Label: "Blood @skip(...)"},
		},
	}
}

type bloodJSONDiag struct {
	Severity  string `json:"severity"`
	Level     string `json:"level"`
	Code      string `json:"code"`
	Path      string `json:"path"`
	File      string `json:"file"`
	StartLine int    `json:"start_line"`
	Line      int    `json:"line"`
	EndLine   int    `json:"end_line"`
	StartCol  int    `json:"start_col"`
	Column    int    `json:"column"`
	EndCol    int    `json:"end_col"`
	Message   string `json:"message"`
	Category  string `json:"category"`
	TestName  string `json:"test_name"`
}

type bloodJSONTest struct {
	Name    string `json:"name"`
	Outcome string `json:"outcome"`
	Status  string `json:"status"`
	Output  string `json:"output"`
	Message string `json:"message"`
}

type bloodJSONEnvelope struct {
	Diagnostics []bloodJSONDiag `json:"diagnostics"`
	Tests       []bloodJSONTest `json:"tests"`
}

func bloodItemToDiag(target, targetDir string, item bloodJSONDiag) (diag.Diagnostic, bool) {
	if item.Message == "" && item.Code == "" {
		return diag.Diagnostic{}, false
	}
	sevRaw := strings.ToLower(strings.TrimSpace(item.Severity))
	if sevRaw == "" {
		sevRaw = strings.ToLower(strings.TrimSpace(item.Level))
	}
	sev := diag.SeverityError
	if sevRaw == "warning" || sevRaw == "warn" {
		sev = diag.SeverityWarning
	} else if sevRaw == "info" || sevRaw == "note" || sevRaw == "notice" {
		sev = diag.SeverityNotice
	}
	p := item.Path
	if p == "" {
		p = item.File
	}
	ln := item.StartLine
	if ln == 0 {
		ln = item.Line
	}
	col := item.StartCol
	if col == 0 {
		col = item.Column
	}
	cat := item.Category
	if cat == "" {
		if item.TestName != "" {
			cat = "test"
		} else {
			cat = "compile"
		}
	}
	return diag.Diagnostic{
		Target:    target,
		Severity:  sev,
		Category:  cat,
		Code:      item.Code,
		Path:      diag.JoinTargetPath(targetDir, p),
		StartLine: ln,
		EndLine:   item.EndLine,
		StartCol:  col,
		EndCol:    item.EndCol,
		TestName:  item.TestName,
		Message:   strings.TrimSpace(item.Message),
	}, true
}

// ParseBlood parses Blood `--format=json` output (JSON envelope, array, or NDJSON)
// and falls back to C-family text diagnostics (`file:line:col: error[E...]: msg`).
func ParseBlood(target, targetDir, raw string) ([]diag.Diagnostic, []diag.TestCaseResult) {
	var diags []diag.Diagnostic
	var tests []diag.TestCaseResult

	trimmed := strings.TrimSpace(raw)
	// Try whole-document JSON envelope first.
	if strings.HasPrefix(trimmed, "{") {
		var env bloodJSONEnvelope
		if json.Unmarshal([]byte(trimmed), &env) == nil && (len(env.Diagnostics) > 0 || len(env.Tests) > 0) {
			for _, item := range env.Diagnostics {
				if d, ok := bloodItemToDiag(target, targetDir, item); ok {
					diags = append(diags, d)
				}
			}
			for _, t := range env.Tests {
				if t.Name == "" {
					continue
				}
				outcome := strings.ToLower(strings.TrimSpace(t.Outcome))
				if outcome == "" {
					outcome = strings.ToLower(strings.TrimSpace(t.Status))
				}
				if outcome == "ok" || outcome == "passed" {
					outcome = "pass"
				} else if outcome == "failed" {
					outcome = "fail"
				} else if outcome == "skipped" || outcome == "ignored" {
					outcome = "skip"
				}
				outMsg := t.Output
				if outMsg == "" {
					outMsg = t.Message
				}
				tests = append(tests, diag.TestCaseResult{
					Target:  target,
					Name:    t.Name,
					Outcome: outcome,
					Output:  outMsg,
				})
			}
			return diags, tests
		}
	}

	// Try JSON array of diagnostics.
	if strings.HasPrefix(trimmed, "[") {
		var items []bloodJSONDiag
		if json.Unmarshal([]byte(trimmed), &items) == nil && len(items) > 0 {
			for _, item := range items {
				if d, ok := bloodItemToDiag(target, targetDir, item); ok {
					diags = append(diags, d)
				}
			}
			if len(diags) > 0 {
				return diags, nil
			}
		}
	}

	// Try NDJSON lines.
	sc := bufio.NewScanner(strings.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var item bloodJSONDiag
		if json.Unmarshal([]byte(line), &item) == nil {
			if d, ok := bloodItemToDiag(target, targetDir, item); ok {
				diags = append(diags, d)
			}
		}
	}

	if len(diags) == 0 && len(tests) == 0 {
		diags = diag.ParseCFamilyDiagnostics(target, targetDir, raw)
	}
	return diags, tests
}

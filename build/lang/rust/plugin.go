// Package rust implements the self-contained Rust/Cargo ecosystem plugin.
package rust

import (
	"bufio"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"gitslice.io/gitslice/build/diag"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
)

// Plugin implements lang.Plugin for Rust.
type Plugin struct {
	lang.BasePlugin
}

func New() Plugin { return Plugin{} }

func (Plugin) Name() string      { return "rust" }
func (Plugin) Aliases() []string { return []string{"rs", "cargo"} }
func (Plugin) Capabilities() lang.Capabilities {
	return lang.Capabilities{
		Discovery:   lang.PrecisionHeuristic,
		RuntimeDeps: lang.PrecisionHeuristic,
	}
}

func (Plugin) Discover(ctx lang.DiscoverContext, g *graph.Graph) error {
	return discoverRustTargets(ctx.WorkspaceRoot, ctx.Account, ctx.Env, g)
}

func (Plugin) DiagnosticFormats() map[string]diag.ParserFunc {
	return map[string]diag.ParserFunc{
		"cargo-json": ParseCargoJSON,
		"cargo-test": ParseCargoTest,
	}
}

func (Plugin) SuppressionRules() map[string][]diag.SuppressionRule {
	return map[string][]diag.SuppressionRule{
		".rs": {
			{Token: "#[allow(", Label: "#[allow(...)]"},
			{Token: "#[ignore", Label: "#[ignore]"},
		},
	}
}

type cargoMsg struct {
	Reason  string `json:"reason"`
	Message *struct {
		Message string `json:"message"`
		Level   string `json:"level"`
		Code    *struct {
			Code string `json:"code"`
		} `json:"code"`
		Spans []struct {
			FileName    string `json:"file_name"`
			LineStart   int    `json:"line_start"`
			LineEnd     int    `json:"line_end"`
			ColumnStart int    `json:"column_start"`
			ColumnEnd   int    `json:"column_end"`
			IsPrimary   bool   `json:"is_primary"`
		} `json:"spans"`
	} `json:"message"`
}

// ParseCargoJSON parses `cargo --message-format=json` compiler messages.
func ParseCargoJSON(target, targetDir, raw string) ([]diag.Diagnostic, []diag.TestCaseResult) {
	var out []diag.Diagnostic
	sc := bufio.NewScanner(strings.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var cm cargoMsg
		if err := json.Unmarshal([]byte(line), &cm); err != nil || cm.Reason != "compiler-message" || cm.Message == nil {
			continue
		}
		sev := diag.SeverityError
		if cm.Message.Level == "warning" {
			sev = diag.SeverityWarning
		} else if cm.Message.Level != "error" {
			continue
		}
		d := diag.Diagnostic{
			Target:   target,
			Severity: sev,
			Category: "compile",
			Message:  cm.Message.Message,
		}
		if cm.Message.Code != nil {
			d.Code = cm.Message.Code.Code
		}
		for _, sp := range cm.Message.Spans {
			if sp.IsPrimary || d.Path == "" {
				d.Path = diag.JoinTargetPath(targetDir, sp.FileName)
				d.StartLine = sp.LineStart
				d.EndLine = sp.LineEnd
				d.StartCol = sp.ColumnStart
				d.EndCol = sp.ColumnEnd
				if sp.IsPrimary {
					break
				}
			}
		}
		out = append(out, d)
	}
	return out, nil
}

var (
	cargoTestLineRe   = regexp.MustCompile(`^test\s+(.+?)\s+\.\.\.\s+(ok|FAILED|ignored)\b`)
	rustcHeaderRe     = regexp.MustCompile(`^(error|warning)(?:\[([A-Z]\d+)\])?:\s*(.+)$`)
	rustcSpanRe       = regexp.MustCompile(`^\s*-->\s+([^:\s]+):(\d+):(\d+)\s*$`)
	rustPanicRe       = regexp.MustCompile(`^thread '([^']+)' panicked at ([^:\s]+):(\d+):(\d+):$`)
	rustPanicLegacyRe = regexp.MustCompile(`^thread '([^']+)' panicked at '(.+)', ([^:\s]+):(\d+):(\d+)$`)
)

// ParseCargoTest parses human-readable `cargo test` output (compiler diagnostics,
// panic locations, and test results) as well as any embedded cargo JSON lines.
func ParseCargoTest(target, targetDir, raw string) ([]diag.Diagnostic, []diag.TestCaseResult) {
	diags, _ := ParseCargoJSON(target, targetDir, raw)
	var tests []diag.TestCaseResult

	type panicInfo struct {
		path string
		line int
		col  int
		msg  string
	}
	panics := make(map[string]panicInfo)

	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if m := rustPanicRe.FindStringSubmatch(trimmed); m != nil {
			ln, _ := strconv.Atoi(m[3])
			col, _ := strconv.Atoi(m[4])
			msg := ""
			if i+1 < len(lines) {
				msg = strings.TrimSpace(lines[i+1])
			}
			panics[m[1]] = panicInfo{
				path: diag.JoinTargetPath(targetDir, m[2]),
				line: ln,
				col:  col,
				msg:  msg,
			}
			continue
		}
		if m := rustPanicLegacyRe.FindStringSubmatch(trimmed); m != nil {
			ln, _ := strconv.Atoi(m[4])
			col, _ := strconv.Atoi(m[5])
			panics[m[1]] = panicInfo{
				path: diag.JoinTargetPath(targetDir, m[3]),
				line: ln,
				col:  col,
				msg:  m[2],
			}
			continue
		}
		if m := rustcHeaderRe.FindStringSubmatch(trimmed); m != nil {
			msg := strings.TrimSpace(m[3])
			if strings.HasPrefix(msg, "aborting due to") || strings.HasPrefix(msg, "could not compile") || strings.HasPrefix(msg, "test failed") {
				continue
			}
			sev := diag.SeverityError
			if m[1] == "warning" {
				sev = diag.SeverityWarning
			}
			d := diag.Diagnostic{
				Target:   target,
				Severity: sev,
				Category: "compile",
				Code:     m[2],
				Message:  msg,
			}
			for j := i + 1; j < len(lines) && j <= i+4; j++ {
				if sp := rustcSpanRe.FindStringSubmatch(lines[j]); sp != nil {
					d.Path = diag.JoinTargetPath(targetDir, sp[1])
					d.StartLine, _ = strconv.Atoi(sp[2])
					d.StartCol, _ = strconv.Atoi(sp[3])
					break
				}
			}
			if d.Path != "" || d.Code != "" {
				diags = append(diags, d)
			}
			continue
		}
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		m := cargoTestLineRe.FindStringSubmatch(trimmed)
		if m == nil {
			continue
		}
		name := strings.TrimSpace(m[1])
		status := m[2]
		outcome := "pass"
		switch status {
		case "FAILED":
			outcome = "fail"
			d := diag.Diagnostic{
				Target:   target,
				Severity: diag.SeverityError,
				Category: "test",
				TestName: name,
				Message:  "cargo test failed: " + name,
			}
			if pi, ok := panics[name]; ok {
				d.Path = pi.path
				d.StartLine = pi.line
				d.StartCol = pi.col
				if pi.msg != "" {
					d.Message = pi.msg
				}
			}
			diags = append(diags, d)
		case "ignored":
			outcome = "skip"
		}
		tc := diag.TestCaseResult{
			Target:  target,
			Name:    name,
			Outcome: outcome,
		}
		if outcome == "fail" {
			if pi, ok := panics[name]; ok && pi.msg != "" {
				tc.Output = pi.msg
			}
		}
		tests = append(tests, tc)
	}
	return diags, tests
}

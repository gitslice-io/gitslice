package diag

import (
	"encoding/json"
	"encoding/xml"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ParserFunc converts raw tool output for a single target into normalized
// Diagnostics and TestCaseResults.
type ParserFunc func(target, targetDir, raw string) ([]Diagnostic, []TestCaseResult)

// SuppressionRule detects added linter/type-checker suppressions or test skips.
type SuppressionRule struct {
	Token string
	Label string
}

// FileAuditor performs language-specific AST/structural spec-integrity checks
// on modified files (e.g. deleted Go test functions or added t.Skip calls).
type FileAuditor func(filePath string, baseBytes, currBytes []byte) []AttestationWarning

// Registry holds pluggable diagnostic format parsers, fallback parsers,
// per-extension suppression rules, and structural file auditors.
type Registry struct {
	parsers          map[string]ParserFunc
	fallbackParsers  []ParserFunc
	suppressionRules map[string][]SuppressionRule
	auditors         []FileAuditor
}

// NewRegistry creates a diagnostic Registry pre-seeded with universal
// cross-language standards (JUnit XML and OASIS SARIF 2.1.0).
func NewRegistry() *Registry {
	r := &Registry{
		parsers:          make(map[string]ParserFunc),
		suppressionRules: make(map[string][]SuppressionRule),
	}
	r.RegisterParser("junit", ParseJUnitXML)
	r.RegisterParser("junit-xml", ParseJUnitXML)
	r.RegisterParser("sarif", func(target, targetDir, raw string) ([]Diagnostic, []TestCaseResult) {
		return ParseSARIF(target, targetDir, raw), nil
	})
	return r
}

// RegisterParser binds a diagnosticsFormat key (case-insensitive) to a parser.
func (r *Registry) RegisterParser(format string, fn ParserFunc) {
	if r == nil || fn == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(format))
	if key != "" {
		r.parsers[key] = fn
	}
}

// RegisterFallbackParser registers a heuristic parser tried when a target has
// no explicit format or an unrecognized format.
func (r *Registry) RegisterFallbackParser(fn ParserFunc) {
	if r == nil || fn == nil {
		return
	}
	r.fallbackParsers = append(r.fallbackParsers, fn)
}

// RegisterSuppressionRules binds suppression/skip tokens to a file extension.
func (r *Registry) RegisterSuppressionRules(ext string, rules []SuppressionRule) {
	if r == nil || len(rules) == 0 {
		return
	}
	e := strings.ToLower(strings.TrimSpace(ext))
	if e != "" && !strings.HasPrefix(e, ".") {
		e = "." + e
	}
	r.suppressionRules[e] = append(r.suppressionRules[e], rules...)
}

// RegisterFileAuditor adds a structural spec-integrity auditor hook.
func (r *Registry) RegisterFileAuditor(fn FileAuditor) {
	if r == nil || fn == nil {
		return
	}
	r.auditors = append(r.auditors, fn)
}

// ParseOutput dispatches raw tool output into normalized Diagnostics and
// TestCaseResults via registered parsers, falling back cleanly when unknown.
func (r *Registry) ParseOutput(target, targetDir, diagnosticsFormat, raw string) ([]Diagnostic, []TestCaseResult) {
	if r != nil {
		key := strings.ToLower(strings.TrimSpace(diagnosticsFormat))
		if fn, ok := r.parsers[key]; ok {
			return fn(target, targetDir, raw)
		}
		for _, fb := range r.fallbackParsers {
			if diags, tests := fb(target, targetDir, raw); len(diags) > 0 || len(tests) > 0 {
				return diags, tests
			}
		}
	}
	if diags := ParseCFamilyDiagnostics(target, targetDir, raw); len(diags) > 0 {
		return diags, nil
	}
	return ParseGenericFailure(target, raw), nil
}

// AuditSpecIntegrity runs registered structural auditors and per-extension
// suppression/skip token checks on one modified file.
func (r *Registry) AuditSpecIntegrity(filePath string, baseBytes, currBytes []byte) []AttestationWarning {
	norm := strings.ReplaceAll(strings.TrimSpace(filePath), "\\", "/")
	var warnings []AttestationWarning
	if r != nil {
		for _, aud := range r.auditors {
			warnings = append(warnings, aud(norm, baseBytes, currBytes)...)
		}
		ext := strings.ToLower(path.Ext(norm))
		if rules := r.suppressionRules[ext]; len(rules) > 0 && len(currBytes) > 0 {
			warnings = append(warnings, auditAddedSuppressions(norm, baseBytes, currBytes, rules)...)
		}
	}
	sort.Slice(warnings, func(i, j int) bool {
		if warnings[i].Path != warnings[j].Path {
			return warnings[i].Path < warnings[j].Path
		}
		if warnings[i].Line != warnings[j].Line {
			return warnings[i].Line < warnings[j].Line
		}
		if warnings[i].Kind != warnings[j].Kind {
			return warnings[i].Kind < warnings[j].Kind
		}
		return warnings[i].Symbol < warnings[j].Symbol
	})
	return warnings
}

func auditAddedSuppressions(filePath string, baseBytes, currBytes []byte, rules []SuppressionRule) []AttestationWarning {
	baseText := string(baseBytes)
	currText := string(currBytes)
	var out []AttestationWarning
	for _, r := range rules {
		oldCount := strings.Count(baseText, r.Token)
		newCount := strings.Count(currText, r.Token)
		if newCount > oldCount {
			kind := "added_suppression"
			tokLower := strings.ToLower(r.Token)
			if strings.Contains(tokLower, "skip") ||
				strings.Contains(tokLower, "disabled") ||
				strings.Contains(r.Token, "#[ignore") ||
				r.Token == "@Ignore" {
				kind = "added_skip"
			}
			out = append(out, AttestationWarning{
				Kind:    kind,
				Path:    filePath,
				Line:    findAddedTokenLine(currText, r.Token),
				Symbol:  r.Label,
				Message: "added " + r.Label + " directive",
			})
		}
	}
	return out
}

func findAddedTokenLine(text, tok string) int {
	for idx, line := range strings.Split(text, "\n") {
		if strings.Contains(line, tok) {
			return idx + 1
		}
	}
	return 0
}

// --- Shared / Universal Cross-Language Parsers ---

var cFamilyDiagRe = regexp.MustCompile(`^\s*([^\s:]+):(\d+)(?::(\d+))?:\s*(fatal error|error|warning|note)(?:\[([^\]]+)\])?:\s*(.+)$`)

// ParseCFamilyDiagnostics parses standard GNU/LLVM/C-family
// `file:line[:col]: severity[code]: message` diagnostics (GCC, Clang, javac,
// Swift, Zig, Blood).
func ParseCFamilyDiagnostics(target, targetDir, raw string) []Diagnostic {
	var out []Diagnostic
	for _, line := range strings.Split(raw, "\n") {
		m := cFamilyDiagRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		sev := SeverityError
		switch m[4] {
		case "warning":
			sev = SeverityWarning
		case "note":
			continue
		}
		ln, _ := strconv.Atoi(m[2])
		col, _ := strconv.Atoi(m[3])
		out = append(out, Diagnostic{
			Target:    target,
			Severity:  sev,
			Category:  "compile",
			Code:      m[5],
			Path:      JoinTargetPath(targetDir, m[1]),
			StartLine: ln,
			StartCol:  col,
			Message:   strings.TrimSpace(m[6]),
		})
	}
	return out
}

type junitSuites struct {
	Suites []junitSuite `xml:"testsuite"`
}

type junitSuite struct {
	Name  string      `xml:"name,attr"`
	Cases []junitCase `xml:"testcase"`
}

type junitCase struct {
	ClassName string        `xml:"classname,attr"`
	Name      string        `xml:"name,attr"`
	Time      float64       `xml:"time,attr"`
	Failure   *junitFailure `xml:"failure"`
	Error     *junitFailure `xml:"error"`
	Skipped   *struct{}     `xml:"skipped"`
}

type junitFailure struct {
	Message string `xml:"message,attr"`
	Type    string `xml:"type,attr"`
	Body    string `xml:",chardata"`
}

// ParseJUnitXML parses standard JUnit XML (<testsuites> or <testsuite>).
func ParseJUnitXML(target, targetDir, raw string) ([]Diagnostic, []TestCaseResult) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "<") {
		return nil, nil
	}
	var suites []junitSuite
	var wrapper junitSuites
	if err := xml.Unmarshal([]byte(trimmed), &wrapper); err == nil && len(wrapper.Suites) > 0 {
		suites = wrapper.Suites
	} else {
		var single junitSuite
		if err := xml.Unmarshal([]byte(trimmed), &single); err == nil && len(single.Cases) > 0 {
			suites = []junitSuite{single}
		}
	}
	var (
		diags []Diagnostic
		tests []TestCaseResult
	)
	for _, s := range suites {
		for _, tc := range s.Cases {
			outcome := "pass"
			msg := ""
			if tc.Skipped != nil {
				outcome = "skip"
			} else if tc.Failure != nil {
				outcome = "fail"
				msg = strings.TrimSpace(tc.Failure.Message)
				if msg == "" {
					msg = strings.TrimSpace(tc.Failure.Body)
				}
			} else if tc.Error != nil {
				outcome = "fail"
				msg = strings.TrimSpace(tc.Error.Message)
				if msg == "" {
					msg = strings.TrimSpace(tc.Error.Body)
				}
			}
			fullName := tc.Name
			if tc.ClassName != "" {
				fullName = tc.ClassName + "." + tc.Name
			}
			tests = append(tests, TestCaseResult{
				Target:     target,
				Package:    s.Name,
				Name:       fullName,
				Outcome:    outcome,
				ElapsedSec: tc.Time,
				Output:     TruncateText(msg, 1024),
			})
			if outcome == "fail" {
				diags = append(diags, Diagnostic{
					Target:   target,
					Severity: SeverityError,
					Category: "test",
					TestName: fullName,
					Path:     targetDir,
					Message:  TruncateText(msg, 300),
				})
			}
		}
	}
	return diags, tests
}

type sarifLog struct {
	Runs []struct {
		Results []struct {
			RuleID  string `json:"ruleId"`
			Level   string `json:"level"`
			Message struct {
				Text string `json:"text"`
			} `json:"message"`
			Locations []struct {
				PhysicalLocation struct {
					ArtifactLocation struct {
						URI string `json:"uri"`
					} `json:"artifactLocation"`
					Region struct {
						StartLine   int `json:"startLine"`
						StartColumn int `json:"startColumn"`
						EndLine     int `json:"endLine"`
						EndColumn   int `json:"endColumn"`
					} `json:"region"`
				} `json:"physicalLocation"`
			} `json:"locations"`
		} `json:"results"`
	} `json:"runs"`
}

// ParseSARIF parses OASIS SARIF 2.1.0 JSON diagnostics.
func ParseSARIF(target, targetDir, raw string) []Diagnostic {
	var log sarifLog
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &log); err != nil {
		return nil
	}
	var out []Diagnostic
	for _, run := range log.Runs {
		for _, r := range run.Results {
			sev := SeverityError
			switch strings.ToLower(r.Level) {
			case "warning":
				sev = SeverityWarning
			case "note":
				sev = SeverityNotice
			}
			d := Diagnostic{
				Target:   target,
				Severity: sev,
				Category: "lint",
				Code:     r.RuleID,
				Message:  strings.TrimSpace(r.Message.Text),
			}
			if len(r.Locations) > 0 {
				pl := r.Locations[0].PhysicalLocation
				uri := strings.TrimPrefix(pl.ArtifactLocation.URI, "file://")
				if uri != "" {
					d.Path = JoinTargetPath(targetDir, uri)
				}
				d.StartLine = pl.Region.StartLine
				d.StartCol = pl.Region.StartColumn
				d.EndLine = pl.Region.EndLine
				d.EndCol = pl.Region.EndColumn
			}
			out = append(out, d)
		}
	}
	return out
}

// ParseGenericFailure builds a compact fallback diagnostic from raw output.
func ParseGenericFailure(target, raw string) []Diagnostic {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	msg := lines[0]
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t != "" && (strings.Contains(strings.ToLower(t), "error") || strings.Contains(strings.ToLower(t), "fail")) {
			msg = t
			break
		}
	}
	return []Diagnostic{{
		Target:   target,
		Severity: SeverityError,
		Category: "compile",
		Message:  TruncateText(msg, 300),
	}}
}

// JoinTargetPath normalizes a diagnostic path relative to targetDir.
func JoinTargetPath(targetDir, file string) string {
	f := strings.ReplaceAll(strings.TrimSpace(file), "\\", "/")
	f = strings.TrimPrefix(f, "./")
	if targetDir == "" || targetDir == "." || strings.HasPrefix(f, "/") || strings.HasPrefix(f, targetDir+"/") {
		return path.Clean(f)
	}
	return path.Clean(path.Join(targetDir, f))
}

// TruncateText caps s to maxLen bytes with an ellipsis.
func TruncateText(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

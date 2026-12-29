package workflow

import (
	"fmt"
	"regexp"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
)

// LogFilterOptions controls client-side filtering of workflow and check logs.
type LogFilterOptions struct {
	Tail        int
	Grep        string
	GrepContext int
	Failures    bool
}

// Active reports whether any client-side log filter is enabled.
func (o LogFilterOptions) Active() bool {
	return o.Tail > 0 || strings.TrimSpace(o.Grep) != "" || o.Failures
}

// Validate checks filter flag bounds and compiles the optional --grep regex.
func (o LogFilterOptions) Validate() (*regexp.Regexp, error) {
	if o.Tail < 0 {
		return nil, clibase.UserError("invalid_args", "--tail must be non-negative", "Pass --tail <n> with n >= 0.")
	}
	if o.GrepContext < 0 {
		return nil, clibase.UserError("invalid_args", "--context must be non-negative", "Pass --context <n> with n >= 0.")
	}
	if strings.TrimSpace(o.Grep) == "" {
		return nil, nil
	}
	re, err := regexp.Compile(o.Grep)
	if err != nil {
		return nil, clibase.UserError("invalid_args", fmt.Sprintf("invalid --grep regular expression %q: %v", o.Grep, err), "Pass a valid Go regular expression to --grep.")
	}
	return re, nil
}

// FilterLogText applies --failures, --grep/--context, and --tail in order.
func FilterLogText(text string, opts LogFilterOptions, re *regexp.Regexp) string {
	if opts.Failures {
		text = ExtractFailureLogs(text, opts.GrepContext)
	}
	if re != nil {
		text = GrepLines(text, re, opts.GrepContext)
	}
	if opts.Tail > 0 {
		text = tailLines(text, opts.Tail)
	}
	return text
}

func tailLines(text string, n int) string {
	text = strings.TrimRight(text, "\n")
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n") + "\n"
}

// GrepLines returns lines matching re along with contextLines of surrounding context.
func GrepLines(text string, re *regexp.Regexp, contextLines int) string {
	text = strings.TrimRight(text, "\n")
	if text == "" || re == nil {
		return ""
	}
	lines := strings.Split(text, "\n")
	keep := make([]bool, len(lines))
	matched := false
	for i, line := range lines {
		if !re.MatchString(line) {
			continue
		}
		matched = true
		lo := max(0, i-contextLines)
		hi := min(len(lines)-1, i+contextLines)
		for j := lo; j <= hi; j++ {
			keep[j] = true
		}
	}
	if !matched {
		return ""
	}
	var out []string
	prev := -1
	for i, ok := range keep {
		if !ok {
			continue
		}
		if prev >= 0 && i > prev+1 && contextLines > 0 {
			out = append(out, "--")
		}
		out = append(out, lines[i])
		prev = i
	}
	return strings.Join(out, "\n") + "\n"
}

var (
	goFileErrorLineRe = regexp.MustCompile(`^[^\s:]+\.go:\d+(?::\d+)?:\s+`)
	tsErrorLineRe     = regexp.MustCompile(`\berror\s+TS\d+:`)
	exitStatusFailRe  = regexp.MustCompile(`(?i)\b(?:exit status|exited with (?:exit\s+)?(?:code|status))\s+[1-9]\d*\b`)
	serviceFailRe     = regexp.MustCompile(`(?i)\bservice\s+\S+(?:\s+\([^)]+\))?\s+(?:was not ready after|exited before it was ready|did not start)\b`)
	probeFailRe       = regexp.MustCompile(`(?i)\blast readiness probe\b.*\bfailed:`)
	rustErrorRe       = regexp.MustCompile(`^error\[E\d+\]:`)
	rustPanicRe       = regexp.MustCompile(`^thread '.*' panicked at\b`)
	rustTestFailRe    = regexp.MustCompile(`^test\s+\S+\s+\.\.\.\s+FAILED$`)
)

func isLogNoiseLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	for _, prefix := range []string{
		"=== RUN",
		"=== PAUSE",
		"=== CONT",
		"--- PASS:",
		"--- SKIP:",
		"ok  \t",
		"ok\t",
		"?   \t",
		"[INFO]",
		"[DEBUG]",
		"[TRACE]",
		"INFO ",
		"INFO:",
		"DEBUG ",
		"DEBUG:",
		"TRACE ",
		"TRACE:",
	} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	for _, token := range []string{
		" INFO ",
		" DEBUG ",
		" TRACE ",
		"\tINFO\t",
		"\tDEBUG\t",
		"level=info",
		"level=debug",
		"level=trace",
		`"level":"info"`,
		`"level":"debug"`,
		`"level":"trace"`,
		`"level":"INFO"`,
		`"level":"DEBUG"`,
	} {
		if strings.Contains(line, token) {
			return true
		}
	}
	return false
}

func isStackTraceMarker(trimmed string) bool {
	return strings.HasPrefix(trimmed, "panic:") ||
		strings.HasPrefix(trimmed, "fatal error:") ||
		strings.Contains(trimmed, "WARNING: DATA RACE") ||
		strings.HasPrefix(trimmed, "Traceback (most recent call last):")
}

func isFailureExcerptMarker(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	if strings.Contains(trimmed, "--- FAIL:") ||
		isStackTraceMarker(trimmed) ||
		strings.HasPrefix(trimmed, "FAIL\t") {
		return true
	}
	if isLogNoiseLine(line) {
		return false
	}
	for _, prefix := range []string{
		"FAIL:",
		"FAIL ",
		"FAILED ",
		"ERROR:",
		"ERROR ",
		"[ERROR]",
		"FATAL:",
		"FATAL ",
		"[FATAL]",
		"Error:",
		"AssertionError",
		"TypeError:",
		"ReferenceError:",
		"SyntaxError:",
		"× ",
		"✕ ",
		"✖ ",
		"✗ ",
		"Command failed",
	} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	for _, token := range []string{
		" ERROR ",
		" FATAL ",
		"\tERROR\t",
		"\tFATAL\t",
		"level=error",
		"level=fatal",
		`"level":"error"`,
		`"level":"fatal"`,
		`"level":"ERROR"`,
		`"level":"FATAL"`,
		"AssertionError",
		"build failed",
		"Build failed",
	} {
		if strings.Contains(line, token) {
			return true
		}
	}
	if goFileErrorLineRe.MatchString(trimmed) ||
		tsErrorLineRe.MatchString(trimmed) ||
		exitStatusFailRe.MatchString(trimmed) ||
		serviceFailRe.MatchString(trimmed) ||
		probeFailRe.MatchString(trimmed) ||
		rustErrorRe.MatchString(trimmed) ||
		rustPanicRe.MatchString(trimmed) ||
		rustTestFailRe.MatchString(trimmed) {
		return true
	}
	return false
}

func isFallbackErrorLine(line string) bool {
	if isLogNoiseLine(line) {
		return false
	}
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	for _, needle := range []string{
		"error",
		"failed",
		"failure",
		"fatal",
		"panic",
		"exception",
		"permission denied",
		"timed out",
		"timeout",
		"mismatch",
		"undefined:",
		"cannot find",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// ExtractFailureLogs extracts failing test, compiler, panic, and error stanzas
// from a noisy CI or workflow log while filtering out INFO/DEBUG noise.
func ExtractFailureLogs(text string, contextLines int) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.TrimRight(text, "\n")
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	keep := make([]bool, len(lines))
	matched := false

	markStanza := func(idx, beforeMax, afterMax int) {
		matched = true
		keep[idx] = true
		for b := 1; b <= beforeMax && idx-b >= 0; b++ {
			if isLogNoiseLine(lines[idx-b]) && !isFailureExcerptMarker(lines[idx-b]) {
				break
			}
			keep[idx-b] = true
		}
		for a := 1; a <= afterMax && idx+a < len(lines); a++ {
			next := lines[idx+a]
			if isLogNoiseLine(next) && !isFailureExcerptMarker(next) {
				break
			}
			keep[idx+a] = true
		}
	}

	for i, line := range lines {
		if !isFailureExcerptMarker(line) {
			continue
		}
		after := max(12, contextLines)
		if isStackTraceMarker(strings.TrimSpace(line)) {
			after = max(24, contextLines)
		}
		markStanza(i, contextLines, after)
	}

	if !matched {
		after := max(4, contextLines)
		for i, line := range lines {
			if !isFallbackErrorLine(line) {
				continue
			}
			markStanza(i, contextLines, after)
		}
	}

	if !matched {
		return ""
	}

	var out []string
	prev := -1
	for i, ok := range keep {
		if !ok {
			continue
		}
		if prev >= 0 && i > prev+1 {
			out = append(out, "--")
		}
		out = append(out, lines[i])
		prev = i
	}
	return strings.Join(out, "\n") + "\n"
}

func isCheckFailureMarkerLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	for _, marker := range []string{
		"--- FAIL:",
		"FAIL:",
		"panic:",
		"fatal error:",
		"AssertionError",
	} {
		if strings.HasPrefix(trimmed, marker) || strings.Contains(trimmed, "--- FAIL:") {
			return true
		}
	}
	return false
}

// ExtractFailureExcerpts pulls failure blocks when they appeared earlier in a
// noisy log and are absent from the final tailLinesCount lines.
func ExtractFailureExcerpts(text string, tailLinesCount, maxExcerptLines int) string {
	text = strings.TrimRight(text, "\n")
	if text == "" || maxExcerptLines <= 0 {
		return ""
	}
	lines := strings.Split(text, "\n")
	tailStart := max(0, len(lines)-tailLinesCount)
	for i := tailStart; i < len(lines); i++ {
		if isCheckFailureMarkerLine(lines[i]) {
			return ""
		}
	}
	var out []string
	const afterContext = 8
	for i := 0; i < tailStart && len(out) < maxExcerptLines; i++ {
		if !isCheckFailureMarkerLine(lines[i]) {
			continue
		}
		if len(out) > 0 {
			out = append(out, "--")
		}
		end := min(tailStart, i+1+afterContext)
		for j := i; j < end && len(out) < maxExcerptLines; j++ {
			if j > i && strings.Contains(lines[j], " INFO ") && !isCheckFailureMarkerLine(lines[j]) {
				break
			}
			out = append(out, lines[j])
		}
		i = end - 1
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n") + "\n"
}

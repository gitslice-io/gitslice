// Package proto implements the self-contained Protobuf/Buf plugin.
package proto

import (
	"bufio"
	"encoding/json"
	"strings"

	"gitslice.io/gitslice/build/diag"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
)

// Plugin implements lang.Plugin for Protobuf/Buf workspaces.
type Plugin struct {
	lang.BasePlugin
}

func New() Plugin { return Plugin{} }

func (Plugin) Name() string      { return "proto" }
func (Plugin) Aliases() []string { return []string{"protobuf", "buf"} }
func (Plugin) Capabilities() lang.Capabilities {
	return lang.Capabilities{
		Discovery:   lang.PrecisionHeuristic,
		RuntimeDeps: lang.PrecisionHeuristic,
	}
}

func (Plugin) Discover(ctx lang.DiscoverContext, g *graph.Graph) error {
	return discoverProtoTargets(ctx.WorkspaceRoot, ctx.Account, ctx.Env, g)
}

func (Plugin) DiagnosticFormats() map[string]diag.ParserFunc {
	return map[string]diag.ParserFunc{
		"buf-json": ParseBufJSON,
		"buf":      ParseBufJSON,
	}
}

type bufJSONDiag struct {
	Path        string `json:"path"`
	StartLine   int    `json:"start_line"`
	StartColumn int    `json:"start_column"`
	EndLine     int    `json:"end_line"`
	EndColumn   int    `json:"end_column"`
	Type        string `json:"type"`
	Message     string `json:"message"`
}

// ParseBufJSON parses `buf lint --error-format=json` NDJSON diagnostics, falling
// back to generic C-family diagnostics if plain-text errors are emitted.
func ParseBufJSON(target, targetDir, raw string) ([]diag.Diagnostic, []diag.TestCaseResult) {
	var out []diag.Diagnostic
	sc := bufio.NewScanner(strings.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var item bufJSONDiag
		if err := json.Unmarshal([]byte(line), &item); err != nil {
			continue
		}
		if item.Message == "" && item.Type == "" {
			continue
		}
		out = append(out, diag.Diagnostic{
			Target:    target,
			Severity:  diag.SeverityError,
			Category:  "lint",
			Code:      item.Type,
			Path:      diag.JoinTargetPath(targetDir, item.Path),
			StartLine: item.StartLine,
			EndLine:   item.EndLine,
			StartCol:  item.StartColumn,
			EndCol:    item.EndColumn,
			Message:   item.Message,
		})
	}
	if len(out) == 0 {
		out = diag.ParseCFamilyDiagnostics(target, targetDir, raw)
	}
	return out, nil
}

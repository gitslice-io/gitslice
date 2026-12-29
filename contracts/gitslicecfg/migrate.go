package gitslicecfg

import (
	"bytes"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// MigrateBasicConfigV1ToV2 upgrades a basic version: 1 .gitslice/config.yaml
// document (containing only v1/v2-compatible sections: owners, merge, cache,
// hooks, agent, schemas) to version: 2 while preserving comments, formatting,
// and line endings.
//
// It returns (data, false, nil) when data is already version: 2.
// It returns a non-nil error when data cannot be safely auto-migrated (for
// example, when it declares legacy v1 checks or automations, or is invalid).
func MigrateBasicConfigV1ToV2(data []byte) ([]byte, bool, error) {
	env, err := ParseUnifiedEnvelope(data)
	if err != nil {
		return nil, false, err
	}
	if env.Version == 2 {
		return data, false, nil
	}
	if env.Version != 1 {
		return nil, false, fmt.Errorf("%s: unsupported version %d for migration", UnifiedConfigPath, env.Version)
	}

	// Refuse surgical auto-migration if an empty sequence `checks: []` is present,
	// since v2 expects checks to be a mapping (or absent).
	var rawCheck rawUnifiedEnvelope
	if err := yaml.Unmarshal(data, &rawCheck); err != nil {
		return nil, false, fmt.Errorf("%s: %w", UnifiedConfigPath, err)
	}
	if NodeIsPresent(&rawCheck.Checks) && rawCheck.Checks.Kind != yaml.MappingNode {
		return nil, false, fmt.Errorf("%s: empty checks sequence must be removed or converted to a v2 checks mapping before upgrading to version: 2", UnifiedConfigPath)
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, false, fmt.Errorf("%s: %w", UnifiedConfigPath, err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, false, fmt.Errorf("%s: expected top-level YAML mapping", UnifiedConfigPath)
	}
	root := doc.Content[0]
	var verVal *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Kind == yaml.ScalarNode && root.Content[i].Value == "version" {
			verVal = root.Content[i+1]
			break
		}
	}
	if verVal == nil || verVal.Kind != yaml.ScalarNode || verVal.Line <= 0 || verVal.Column <= 0 {
		return nil, false, fmt.Errorf("%s: could not locate version scalar for migration", UnifiedConfigPath)
	}

	upgraded, err := replaceScalarAtLineCol(data, verVal.Line, verVal.Column, verVal.Value, "2")
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", UnifiedConfigPath, err)
	}
	verified, err := ParseUnifiedEnvelope(upgraded)
	if err != nil || verified.Version != 2 {
		return nil, false, fmt.Errorf("%s: migrated output failed v2 validation: %v", UnifiedConfigPath, err)
	}
	return upgraded, true, nil
}

func replaceScalarAtLineCol(data []byte, lineNum, colNum int, oldVal, newVal string) ([]byte, error) {
	if lineNum < 1 || colNum < 1 {
		return nil, fmt.Errorf("invalid line/column %d:%d", lineNum, colNum)
	}
	// Walk lines preserving exact line endings (\n or \r\n).
	pos := 0
	curLine := 1
	for curLine < lineNum {
		idx := bytes.IndexByte(data[pos:], '\n')
		if idx < 0 {
			return nil, fmt.Errorf("line %d out of range", lineNum)
		}
		pos += idx + 1
		curLine++
	}
	lineEnd := len(data)
	if idx := bytes.IndexByte(data[pos:], '\n'); idx >= 0 {
		lineEnd = pos + idx
	}
	lineBytes := data[pos:lineEnd]
	// yaml.v3 columns are 1-based rune offsets within the line.
	runes := []rune(string(lineBytes))
	colIdx := colNum - 1
	if colIdx < 0 || colIdx >= len(runes) {
		return nil, fmt.Errorf("column %d out of range on line %d", colNum, lineNum)
	}
	rest := string(runes[colIdx:])
	var replaceLen int
	switch {
	case strings.HasPrefix(rest, oldVal):
		replaceLen = len(oldVal)
	case strings.HasPrefix(rest, `"`+oldVal+`"`):
		replaceLen = len(oldVal) + 2
	case strings.HasPrefix(rest, `'`+oldVal+`'`):
		replaceLen = len(oldVal) + 2
	default:
		return nil, fmt.Errorf("expected version scalar %q at line %d:%d", oldVal, lineNum, colNum)
	}
	prefixBytes := []byte(string(runes[:colIdx]))
	startOffset := pos + len(prefixBytes)
	endOffset := startOffset + replaceLen

	out := make([]byte, 0, len(data)-replaceLen+len(newVal))
	out = append(out, data[:startOffset]...)
	out = append(out, []byte(newVal)...)
	out = append(out, data[endOffset:]...)
	return out, nil
}

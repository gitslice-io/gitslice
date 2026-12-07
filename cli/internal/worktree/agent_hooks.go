package worktree

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gitslice.io/gitslice/contracts/agentconfig"
)

const agentHookMarker = "gs workspace agent-hook"

// ProjectConversationHooks merges lightweight, idempotent `gs workspace agent-hook`
// entries into local harness hook configs so changeset conversation slices are
// strictly scoped even within multi-feature agent sessions.
func ProjectConversationHooks(cwd, targetDir string, harnesses []string, dryRun bool) ([]HookProjectionOutput, error) {
	var out []HookProjectionOutput
	allSelected := len(harnesses) == len(agentconfig.AllHarnesses)

	if slices.Contains(harnesses, agentconfig.HarnessClaude) {
		p := filepath.Join(targetDir, ".claude", "settings.json")
		action, err := mergeNestedCommandHooks(p, map[string][]map[string]any{
			"SessionStart": {
				claudeHookGroup("", "gs workspace agent-hook claude session-start"),
			},
			"UserPromptSubmit": {
				claudeHookGroup("", "gs workspace agent-hook claude prompt"),
			},
			"PostToolUse": {
				claudeHookGroup("Edit|Write|MultiEdit|NotebookEdit", "gs workspace agent-hook claude edit"),
			},
			"Stop": {
				claudeHookGroup("", "gs workspace agent-hook claude stop"),
			},
		}, dryRun)
		if err != nil {
			return nil, err
		}
		out = append(out, HookProjectionOutput{
			Harness: agentconfig.HarnessClaude,
			Path:    DisplayRelPath(cwd, p),
			Action:  action,
		})
	}

	if slices.Contains(harnesses, agentconfig.HarnessCodex) {
		p := filepath.Join(targetDir, ".codex", "hooks.json")
		action, err := mergeNestedCommandHooks(p, map[string][]map[string]any{
			"SessionStart": {
				claudeHookGroup("", "gs workspace agent-hook codex session-start"),
			},
			"UserPromptSubmit": {
				claudeHookGroup("", "gs workspace agent-hook codex prompt"),
			},
			"Stop": {
				claudeHookGroup("", "gs workspace agent-hook codex stop"),
			},
		}, dryRun)
		if err != nil {
			return nil, err
		}
		out = append(out, HookProjectionOutput{
			Harness: agentconfig.HarnessCodex,
			Path:    DisplayRelPath(cwd, p),
			Action:  action,
		})
	}

	if allSelected || slices.Contains(harnesses, "cursor") {
		p := filepath.Join(targetDir, ".cursor", "hooks.json")
		action, err := mergeCursorHooks(p, dryRun)
		if err != nil {
			return nil, err
		}
		out = append(out, HookProjectionOutput{
			Harness: "cursor",
			Path:    DisplayRelPath(cwd, p),
			Action:  action,
		})
	}

	return out, nil
}

func claudeHookGroup(matcher, command string) map[string]any {
	group := map[string]any{
		"hooks": []any{
			map[string]any{
				"type":    "command",
				"command": command,
				"timeout": 5,
			},
		},
	}
	if matcher != "" {
		group["matcher"] = matcher
	}
	return group
}

// mergeNestedCommandHooks merges Claude/Codex-format `{ "hooks": { "<Event>": [ { "hooks": [...] } ] } }`
// without clobbering any existing user settings or user hooks.
func mergeNestedCommandHooks(filePath string, desired map[string][]map[string]any, dryRun bool) (string, error) {
	existed := false
	doc := map[string]any{}
	if raw, err := os.ReadFile(filePath); err == nil {
		existed = true
		if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 {
			if err := json.Unmarshal(trimmed, &doc); err != nil {
				return "", UserError("invalid_settings_json", fmt.Sprintf("existing %s is not valid JSON: %v", filePath, err), "Fix the JSON syntax before projecting conversation hooks.")
			}
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}

	var hooksObj map[string]any
	if existing, ok := doc["hooks"]; ok && existing != nil {
		casted, ok := existing.(map[string]any)
		if !ok {
			return "", UserError("invalid_settings_json", fmt.Sprintf("existing %s has non-object \"hooks\" field", filePath), "Fix \"hooks\" to be a JSON object.")
		}
		hooksObj = casted
	} else {
		hooksObj = map[string]any{}
	}

	changed := false
	for eventName, groups := range desired {
		var list []any
		if rawList, ok := hooksObj[eventName]; ok && rawList != nil {
			if casted, ok := rawList.([]any); ok {
				list = append(list, casted...)
			}
		}
		if jsonListContainsCommand(list, agentHookMarker) {
			continue
		}
		for _, g := range groups {
			list = append(list, g)
		}
		hooksObj[eventName] = list
		changed = true
	}

	if !changed {
		return "unchanged", nil
	}
	doc["hooks"] = hooksObj
	return writeProjectedJSON(filePath, doc, existed, dryRun)
}

// mergeCursorHooks merges Cursor's `{ "version": 1, "hooks": { "sessionStart": [{"command": ...}], ... } }`.
func mergeCursorHooks(filePath string, dryRun bool) (string, error) {
	existed := false
	doc := map[string]any{}
	if raw, err := os.ReadFile(filePath); err == nil {
		existed = true
		if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 {
			if err := json.Unmarshal(trimmed, &doc); err != nil {
				return "", UserError("invalid_settings_json", fmt.Sprintf("existing %s is not valid JSON: %v", filePath, err), "Fix the JSON syntax before projecting conversation hooks.")
			}
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}

	if _, hasVersion := doc["version"]; !hasVersion {
		doc["version"] = 1
	}
	var hooksObj map[string]any
	if existing, ok := doc["hooks"]; ok && existing != nil {
		casted, ok := existing.(map[string]any)
		if !ok {
			return "", UserError("invalid_settings_json", fmt.Sprintf("existing %s has non-object \"hooks\" field", filePath), "Fix \"hooks\" to be a JSON object.")
		}
		hooksObj = casted
	} else {
		hooksObj = map[string]any{}
	}

	desired := map[string]string{
		"sessionStart":       "gs workspace agent-hook cursor session-start",
		"beforeSubmitPrompt": "gs workspace agent-hook cursor prompt",
		"afterFileEdit":      "gs workspace agent-hook cursor edit",
		"stop":               "gs workspace agent-hook cursor stop",
	}
	changed := false
	for eventName, cmdStr := range desired {
		var list []any
		if rawList, ok := hooksObj[eventName]; ok && rawList != nil {
			if casted, ok := rawList.([]any); ok {
				list = append(list, casted...)
			}
		}
		if jsonListContainsCommand(list, agentHookMarker) {
			continue
		}
		list = append(list, map[string]any{"command": cmdStr})
		hooksObj[eventName] = list
		changed = true
	}

	if !changed {
		return "unchanged", nil
	}
	doc["hooks"] = hooksObj
	return writeProjectedJSON(filePath, doc, existed, dryRun)
}

func jsonListContainsCommand(list []any, marker string) bool {
	if len(list) == 0 {
		return false
	}
	encoded, err := json.Marshal(list)
	if err != nil {
		return false
	}
	return strings.Contains(string(encoded), marker)
}

func writeProjectedJSON(filePath string, doc map[string]any, existed, dryRun bool) (string, error) {
	if dryRun {
		if existed {
			return "would_update", nil
		}
		return "would_create", nil
	}
	encoded, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	encoded = append(encoded, '\n')
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(filePath, encoded, 0o644); err != nil {
		return "", err
	}
	if existed {
		return "updated", nil
	}
	return "created", nil
}

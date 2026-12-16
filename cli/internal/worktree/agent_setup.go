package worktree

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/agentconfig"
)

// AgentVerifyOutput describes a verification command configured in .gitslice/agent.yaml.
type AgentVerifyOutput struct {
	Name       string `json:"name,omitempty"`
	Run        string `json:"run"`
	WorkingDir string `json:"working_dir,omitempty"`
}

// AgentMCPOutput describes MCP configuration from .gitslice/agent.yaml.
type AgentMCPOutput struct {
	Enabled  bool   `json:"enabled"`
	Endpoint string `json:"endpoint,omitempty"`
	Slice    string `json:"slice,omitempty"`
}

// SkillProjectionOutput records how one configured skill was projected to a harness.
type SkillProjectionOutput struct {
	Harness string `json:"harness"`
	Skill   string `json:"skill"`
	Source  string `json:"source"`
	Target  string `json:"target"`
	Action  string `json:"action"`
}

// HookProjectionOutput records how conversation cursor hooks were projected to a harness.
type HookProjectionOutput struct {
	Harness string `json:"harness"`
	Path    string `json:"path"`
	Action  string `json:"action"`
}

// AgentSetupOutput is the structured result of running workspace agent setup.
type AgentSetupOutput struct {
	ConfigPath       string                  `json:"config_path"`
	TargetDir        string                  `json:"target_dir"`
	DryRun           bool                    `json:"dry_run"`
	Harnesses        []string                `json:"harnesses"`
	SettingsPath     string                  `json:"settings_path,omitempty"`
	SettingsAction   string                  `json:"settings_action,omitempty"`
	AddedDenyRules   []string                `json:"added_deny_rules,omitempty"`
	Guides           []string                `json:"guides,omitempty"`
	AncestorGuides   []string                `json:"ancestor_guides,omitempty"`
	VerifyCommands   []AgentVerifyOutput     `json:"verify_commands,omitempty"`
	MCP              *AgentMCPOutput         `json:"mcp,omitempty"`
	SkillProjections []SkillProjectionOutput `json:"skill_projections,omitempty"`
	HookProjections  []HookProjectionOutput  `json:"hook_projections,omitempty"`
}

// AgentSetupParams controls workspace agent harness setup.
type AgentSetupParams struct {
	ConfigPath        string
	Harnesses         []string
	DryRun            bool
	ConversationHooks bool
}

// RunAgentSetup resolves .gitslice/config.yaml (agent section) or legacy
// .gitslice/agent.yaml, projects harness settings and skill symlinks (or
// previews them when DryRun is true), and returns the output.
func RunAgentSetup(h Host, params AgentSetupParams) (AgentSetupOutput, error) {
	cfgAbsPath, targetDir, err := ResolveAgentConfigPath(h, params.ConfigPath)
	if err != nil {
		return AgentSetupOutput{}, err
	}
	raw, err := os.ReadFile(cfgAbsPath)
	if err != nil {
		return AgentSetupOutput{}, UserError("file_not_found", fmt.Sprintf("cannot read %s: %v", cfgAbsPath, err), "Create .gitslice/config.yaml (or .gitslice/agent.yaml) or pass --config <path>.")
	}
	parsed, ok, err := agentconfig.ParseFile(filepath.ToSlash(cfgAbsPath), raw)
	if err != nil {
		return AgentSetupOutput{}, UserError("invalid_config", err.Error(), "Run gs validate to inspect config errors.")
	}
	if !ok || parsed == nil {
		return AgentSetupOutput{}, UserError("no_agent_config", fmt.Sprintf("%s does not define an agent section", cfgAbsPath), "Add an agent section to .gitslice/config.yaml or create .gitslice/agent.yaml.")
	}

	rawHarnesses := FlattenHarnessFlags(params.Harnesses)
	var harnesses []string
	switch {
	case len(rawHarnesses) > 0:
		harnesses, err = agentconfig.NormalizeHarnesses(rawHarnesses)
		if err != nil {
			return AgentSetupOutput{}, UserError("invalid_argument", err.Error(), "Use --harness claude|codex|agy|opencode|pi|all.")
		}
	case len(parsed.Harnesses) > 0:
		harnesses = append([]string(nil), parsed.Harnesses...)
	default:
		harnesses = []string{agentconfig.HarnessClaude}
	}

	cwd := h.cwd()
	out := AgentSetupOutput{
		ConfigPath: DisplayRelPath(cwd, cfgAbsPath),
		TargetDir:  DisplayRelPath(cwd, targetDir),
		DryRun:     params.DryRun,
		Harnesses:  harnesses,
		Guides:     append([]string(nil), parsed.Guides...),
	}

	if wsRoot, wsErr := h.workspaceRoot(); wsErr == nil {
		out.AncestorGuides = DiscoverMaterializedAncestorGuides(wsRoot)
	}

	for _, v := range parsed.Verify {
		out.VerifyCommands = append(out.VerifyCommands, AgentVerifyOutput{
			Name:       v.Name,
			Run:        v.Run,
			WorkingDir: v.WorkingDir,
		})
	}
	if parsed.MCP != nil {
		out.MCP = &AgentMCPOutput{
			Enabled:  parsed.MCP.Enabled,
			Endpoint: parsed.MCP.Endpoint,
			Slice:    parsed.MCP.Slice,
		}
	}

	if slices.Contains(harnesses, agentconfig.HarnessClaude) {
		settingsAbs := filepath.Join(targetDir, ".claude", "settings.json")
		action, addedDeny, projErr := ProjectClaudeSettings(settingsAbs, parsed, params.DryRun)
		if projErr != nil {
			return AgentSetupOutput{}, projErr
		}
		out.SettingsPath = DisplayRelPath(cwd, settingsAbs)
		out.SettingsAction = action
		out.AddedDenyRules = addedDeny
	}

	if len(parsed.Skills) > 0 {
		projections, projErr := ProjectHarnessSkills(cwd, targetDir, parsed.Skills, harnesses, params.DryRun)
		if projErr != nil {
			return AgentSetupOutput{}, projErr
		}
		out.SkillProjections = projections
	}

	if params.ConversationHooks {
		hookProjections, hookErr := ProjectConversationHooks(cwd, targetDir, harnesses, params.DryRun)
		if hookErr != nil {
			return AgentSetupOutput{}, hookErr
		}
		out.HookProjections = hookProjections
	}

	return out, nil
}

// FormatAgentSetupText writes the human-readable summary of out to w.
func FormatAgentSetupText(w io.Writer, out AgentSetupOutput) {
	prefix := ""
	if out.DryRun {
		prefix = "[dry-run] "
	}
	fmt.Fprintf(w, "%sagent harness setup from %s (harnesses: %s)\n", prefix, out.ConfigPath, strings.Join(out.Harnesses, ", "))
	if out.SettingsPath != "" {
		fmt.Fprintf(w, "  %s: %s\n", out.SettingsPath, out.SettingsAction)
		if len(out.AddedDenyRules) > 0 {
			fmt.Fprintf(w, "    added permissions.deny: %s\n", strings.Join(out.AddedDenyRules, ", "))
		}
	}
	for _, proj := range out.SkillProjections {
		fmt.Fprintf(w, "  skill [%s] %s -> %s (%s)\n", proj.Harness, proj.Skill, proj.Target, proj.Action)
	}
	for _, proj := range out.HookProjections {
		fmt.Fprintf(w, "  hooks [%s] %s (%s)\n", proj.Harness, proj.Path, proj.Action)
	}
	if len(out.Guides) > 0 {
		fmt.Fprintf(w, "  guides: %s\n", strings.Join(out.Guides, ", "))
	}
	if len(out.AncestorGuides) > 0 {
		fmt.Fprintf(w, "  ancestor guides: %s\n", strings.Join(out.AncestorGuides, ", "))
	}
	if len(out.VerifyCommands) > 0 {
		fmt.Fprintf(w, "  verify commands:\n")
		for _, v := range out.VerifyCommands {
			if v.Name != "" {
				fmt.Fprintf(w, "    - %s: %s\n", v.Name, v.Run)
			} else {
				fmt.Fprintf(w, "    - %s\n", v.Run)
			}
		}
	}
	if out.MCP != nil {
		if out.MCP.Enabled {
			endpoint := out.MCP.Endpoint
			if endpoint == "" {
				endpoint = "https://gitslice.io/mcp (or gs mcp)"
			}
			fmt.Fprintf(w, "  mcp: enabled (%s)\n", endpoint)
		} else {
			fmt.Fprintf(w, "  mcp: disabled\n")
		}
	}
}

// FlattenHarnessFlags splits comma-delimited harness flag values and trims whitespace.
func FlattenHarnessFlags(flags []string) []string {
	var out []string
	for _, item := range flags {
		for _, part := range strings.Split(item, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
}

// findAgentConfigInDir checks dir/.gitslice/config.yaml first (selecting it
// when it defines an agent section or fails to parse so errors surface), then
// falls back to legacy dir/.gitslice/agent.yaml.
func findAgentConfigInDir(dir string) (string, bool) {
	unified := filepath.Join(dir, ".gitslice", "config.yaml")
	if info, statErr := os.Stat(unified); statErr == nil && !info.IsDir() {
		raw, readErr := os.ReadFile(unified)
		if readErr != nil {
			return unified, true
		}
		_, present, parseErr := agentconfig.ParseConfig("", raw)
		if present || parseErr != nil {
			return unified, true
		}
	}
	legacy := filepath.Join(dir, ".gitslice", "agent.yaml")
	if info, statErr := os.Stat(legacy); statErr == nil && !info.IsDir() {
		return legacy, true
	}
	return "", false
}

// ResolveAgentConfigPath locates .gitslice/config.yaml (with an agent section)
// or legacy .gitslice/agent.yaml from an explicit path, the current directory,
// or workspace slice roots.
func ResolveAgentConfigPath(h Host, explicit string) (cfgAbs string, targetDir string, err error) {
	cwd := h.cwd()
	if strings.TrimSpace(explicit) != "" {
		p := explicit
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		p = filepath.Clean(p)
		info, statErr := os.Stat(p)
		if statErr != nil {
			return "", "", UserError("file_not_found", fmt.Sprintf("cannot read %s: %v", explicit, statErr), "Pass a valid .gitslice/config.yaml or .gitslice/agent.yaml path.")
		}
		if info.IsDir() {
			found, ok := findAgentConfigInDir(p)
			if !ok {
				return "", "", UserError("file_not_found", fmt.Sprintf("no agent config (.gitslice/config.yaml or .gitslice/agent.yaml) under %s", explicit), "Add an agent section to .gitslice/config.yaml or create .gitslice/agent.yaml first.")
			}
			p = found
		}
		return p, configTargetDir(p), nil
	}

	// 1. Check current directory directly.
	if found, ok := findAgentConfigInDir(cwd); ok {
		return found, cwd, nil
	}

	// 2. Check workspace slice roots if inside a Gitslice workspace.
	if wsRoot, wsErr := h.workspaceRoot(); wsErr == nil {
		if ws, cfgErr := h.readWorkspaceConfig(); cfgErr == nil {
			for _, inc := range ws.IncludedPaths {
				rel, relErr := RelPath(ws, inc)
				if relErr != nil {
					rel = strings.TrimPrefix(strings.TrimSpace(inc), "/")
				}
				dir := wsRoot
				if rel != "" && rel != "." {
					dir = filepath.Join(wsRoot, filepath.FromSlash(rel))
				}
				if found, ok := findAgentConfigInDir(dir); ok {
					return found, configTargetDir(found), nil
				}
			}
		}
		if found, ok := findAgentConfigInDir(wsRoot); ok {
			return found, wsRoot, nil
		}
	}

	return "", "", UserError("no_agent_config", "no agent config (.gitslice/config.yaml or .gitslice/agent.yaml) found in the current directory or workspace", "Add an agent section to .gitslice/config.yaml or pass --config <path>.")
}

func configTargetDir(cfgAbs string) string {
	parent := filepath.Dir(cfgAbs)
	if filepath.Base(parent) == ".gitslice" {
		return filepath.Dir(parent)
	}
	return parent
}

// DisplayRelPath formats abs relative to base when inside base, else as a cleaned slash path.
func DisplayRelPath(base, abs string) string {
	cleaned := filepath.Clean(abs)
	if rel, err := filepath.Rel(base, cleaned); err == nil && rel != "" && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(cleaned)
}

// DiscoverMaterializedAncestorGuides lists materialized ancestor guides under wsRoot/.gs/ancestor-guides/.
func DiscoverMaterializedAncestorGuides(wsRoot string) []string {
	guidesRoot := filepath.Join(wsRoot, ".gs", AncestorGuidesDirName)
	var out []string
	_ = filepath.WalkDir(guidesRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if rel, relErr := filepath.Rel(wsRoot, p); relErr == nil {
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(out)
	return out
}

// ProjectClaudeSettings merges ignore and MCP settings from cfg into .claude/settings.json.
func ProjectClaudeSettings(settingsPath string, cfg *agentconfig.File, dryRun bool) (action string, addedDeny []string, err error) {
	existed := false
	settings := map[string]any{}
	if existingBytes, readErr := os.ReadFile(settingsPath); readErr == nil {
		existed = true
		trimmed := bytes.TrimSpace(existingBytes)
		if len(trimmed) > 0 {
			if unmarshalErr := json.Unmarshal(trimmed, &settings); unmarshalErr != nil {
				return "", nil, UserError(
					"invalid_settings_json",
					fmt.Sprintf("existing %s is not valid JSON: %v", settingsPath, unmarshalErr),
					"Fix the JSON syntax in .claude/settings.json before running gs workspace agent-setup.",
				)
			}
			if settings == nil {
				settings = map[string]any{}
			}
		}
	} else if !os.IsNotExist(readErr) {
		return "", nil, readErr
	}

	changed := false

	// Project ignore globs into permissions.deny as Read(<glob>), preserving all
	// existing user permissions.allow / permissions.ask / permissions.deny entries.
	if len(cfg.Ignore) > 0 {
		var perms map[string]any
		if rawPerms, ok := settings["permissions"]; ok && rawPerms != nil {
			casted, ok := rawPerms.(map[string]any)
			if !ok {
				return "", nil, UserError(
					"invalid_settings_json",
					fmt.Sprintf("existing %s has non-object \"permissions\" field", settingsPath),
					"Fix \"permissions\" in .claude/settings.json to be a JSON object.",
				)
			}
			perms = casted
		} else {
			perms = map[string]any{}
		}

		var denyList []any
		existingDeny := map[string]bool{}
		if rawDeny, ok := perms["deny"]; ok && rawDeny != nil {
			casted, ok := rawDeny.([]any)
			if !ok {
				return "", nil, UserError(
					"invalid_settings_json",
					fmt.Sprintf("existing %s has non-array \"permissions.deny\" field", settingsPath),
					"Fix \"permissions.deny\" in .claude/settings.json to be a JSON array.",
				)
			}
			denyList = append(denyList, casted...)
			for _, item := range casted {
				if s, ok := item.(string); ok {
					existingDeny[s] = true
				}
			}
		}

		for _, glob := range cfg.Ignore {
			rule := fmt.Sprintf("Read(%s)", glob)
			if existingDeny[rule] {
				continue
			}
			existingDeny[rule] = true
			denyList = append(denyList, rule)
			addedDeny = append(addedDeny, rule)
			changed = true
		}

		if len(addedDeny) > 0 {
			perms["deny"] = denyList
			settings["permissions"] = perms
		}
	}

	// Project MCP enablement hint without overriding an explicit existing user setting.
	if cfg.MCP != nil && cfg.MCP.Enabled {
		if _, hasExplicit := settings["enableAllProjectMcpServers"]; !hasExplicit {
			settings["enableAllProjectMcpServers"] = true
			changed = true
		}
	}

	if !existed && !changed {
		// Ensure an initial valid settings file is created when none existed.
		changed = true
	}

	if !changed {
		return "unchanged", nil, nil
	}

	if dryRun {
		if existed {
			return "would_update", addedDeny, nil
		}
		return "would_create", addedDeny, nil
	}

	encoded, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return "", nil, err
	}
	encoded = append(encoded, '\n')
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
		return "", nil, err
	}
	if err := os.WriteFile(settingsPath, encoded, 0o644); err != nil {
		return "", nil, err
	}
	if existed {
		return "updated", addedDeny, nil
	}
	return "created", addedDeny, nil
}

// ProjectHarnessSkills creates relative symlinks for each configured skill across harnesses.
func ProjectHarnessSkills(cwd, targetDir string, skills, harnesses []string, dryRun bool) ([]SkillProjectionOutput, error) {
	var out []SkillProjectionOutput
	for _, rawSkill := range skills {
		skillName, srcAbs, err := resolveSkillSource(targetDir, rawSkill)
		if err != nil {
			return nil, err
		}
		for _, harness := range harnesses {
			for _, skillDir := range agentconfig.HarnessSkillDirs(harness) {
				destAbs := filepath.Clean(filepath.Join(targetDir, filepath.FromSlash(skillDir), skillName, "SKILL.md"))
				entry := SkillProjectionOutput{
					Harness: harness,
					Skill:   skillName,
					Source:  DisplayRelPath(cwd, srcAbs),
					Target:  DisplayRelPath(cwd, destAbs),
				}
				if destAbs == srcAbs {
					entry.Action = "canonical"
					out = append(out, entry)
					continue
				}
				relLinkTarget, relErr := filepath.Rel(filepath.Dir(destAbs), srcAbs)
				if relErr != nil {
					return nil, relErr
				}
				action, linkErr := ensureSkillSymlink(destAbs, relLinkTarget, dryRun)
				if linkErr != nil {
					return nil, linkErr
				}
				entry.Action = action
				out = append(out, entry)
			}
		}
	}
	return out, nil
}

func resolveSkillSource(targetDir, relSkill string) (skillName string, srcAbs string, err error) {
	cleaned := path.Clean(strings.ReplaceAll(strings.TrimSpace(relSkill), "\\", "/"))
	candidate, ok := SafeJoinUnder(targetDir, cleaned)
	if !ok {
		return "", "", UserError("invalid_config", fmt.Sprintf("skill path %q escapes target directory", relSkill), "Use a relative skill path inside the folder.")
	}
	info, statErr := os.Stat(candidate)
	if statErr != nil {
		return "", "", UserError("skill_not_found", fmt.Sprintf("configured skill %q not found at %s", relSkill, candidate), "Check skills entries in .gitslice/agent.yaml.")
	}
	if info.IsDir() {
		skillFile := filepath.Join(candidate, "SKILL.md")
		if fInfo, fErr := os.Stat(skillFile); fErr != nil || fInfo.IsDir() {
			return "", "", UserError("skill_not_found", fmt.Sprintf("skill directory %q does not contain SKILL.md", relSkill), "Point skills entries to a SKILL.md file or a directory containing SKILL.md.")
		}
		skillName = filepath.Base(candidate)
		srcAbs = filepath.Clean(skillFile)
	} else {
		skillName = filepath.Base(filepath.Dir(candidate))
		if skillName == "." || skillName == "/" || skillName == "" || filepath.Clean(filepath.Dir(candidate)) == filepath.Clean(targetDir) {
			skillName = strings.TrimSuffix(filepath.Base(candidate), filepath.Ext(candidate))
		}
		srcAbs = filepath.Clean(candidate)
	}
	if skillName == "" || skillName == "." || skillName == ".." || strings.ContainsAny(skillName, `/\`) {
		return "", "", UserError("invalid_config", fmt.Sprintf("cannot derive valid skill name from %q", relSkill), "Place skills under <dir>/<skill-name>/SKILL.md.")
	}
	return skillName, srcAbs, nil
}

func ensureSkillSymlink(destAbs, relLinkTarget string, dryRun bool) (string, error) {
	info, err := os.Lstat(destAbs)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			existingTarget, readErr := os.Readlink(destAbs)
			if readErr == nil && existingTarget == relLinkTarget {
				return "unchanged", nil
			}
			if dryRun {
				return "would_relink", nil
			}
			if err := os.Remove(destAbs); err != nil {
				return "", err
			}
			if err := os.Symlink(relLinkTarget, destAbs); err != nil {
				return "", err
			}
			return "relinked", nil
		}
		// Never clobber an existing regular file or directory created by the user.
		return "skipped_existing", nil
	}
	if !os.IsNotExist(err) {
		return "", err
	}
	if dryRun {
		return "would_link", nil
	}
	if err := os.MkdirAll(filepath.Dir(destAbs), 0o755); err != nil {
		return "", err
	}
	if err := os.Symlink(relLinkTarget, destAbs); err != nil {
		return "", err
	}
	return "linked", nil
}

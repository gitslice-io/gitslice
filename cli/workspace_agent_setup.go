package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/agentconfig"
)

type agentVerifyOutput struct {
	Name       string `json:"name,omitempty"`
	Run        string `json:"run"`
	WorkingDir string `json:"working_dir,omitempty"`
}

type agentMCPOutput struct {
	Enabled  bool   `json:"enabled"`
	Endpoint string `json:"endpoint,omitempty"`
	Slice    string `json:"slice,omitempty"`
}

type skillProjectionOutput struct {
	Harness string `json:"harness"`
	Skill   string `json:"skill"`
	Source  string `json:"source"`
	Target  string `json:"target"`
	Action  string `json:"action"`
}

type workspaceAgentSetupOutput struct {
	ConfigPath       string                  `json:"config_path"`
	TargetDir        string                  `json:"target_dir"`
	DryRun           bool                    `json:"dry_run"`
	Harnesses        []string                `json:"harnesses"`
	SettingsPath     string                  `json:"settings_path,omitempty"`
	SettingsAction   string                  `json:"settings_action,omitempty"`
	AddedDenyRules   []string                `json:"added_deny_rules,omitempty"`
	Guides           []string                `json:"guides,omitempty"`
	AncestorGuides   []string                `json:"ancestor_guides,omitempty"`
	VerifyCommands   []agentVerifyOutput     `json:"verify_commands,omitempty"`
	MCP              *agentMCPOutput         `json:"mcp,omitempty"`
	SkillProjections []skillProjectionOutput `json:"skill_projections,omitempty"`
}

type workspaceAgentSetupParams struct {
	ConfigPath string
	Harnesses  []string
	DryRun     bool
}

func (r Runner) runWorkspaceAgentSetup(opts commandOptions, params workspaceAgentSetupParams) error {
	cfgAbsPath, targetDir, err := r.resolveAgentConfigPath(params.ConfigPath)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(cfgAbsPath)
	if err != nil {
		return userError("file_not_found", fmt.Sprintf("cannot read %s: %v", cfgAbsPath, err), "Create .gitslice/agent.yaml or pass --config <path>.")
	}
	parsed, err := agentconfig.Parse("", raw)
	if err != nil {
		return userError("invalid_config", err.Error(), "Run gs validate --kind agent to inspect config errors.")
	}

	rawHarnesses := flattenHarnessFlags(params.Harnesses)
	var harnesses []string
	switch {
	case len(rawHarnesses) > 0:
		harnesses, err = agentconfig.NormalizeHarnesses(rawHarnesses)
		if err != nil {
			return userError("invalid_argument", err.Error(), "Use --harness claude|codex|agy|opencode|pi|all.")
		}
	case len(parsed.Harnesses) > 0:
		harnesses = append([]string(nil), parsed.Harnesses...)
	default:
		harnesses = []string{agentconfig.HarnessClaude}
	}

	cwd := r.cwd()
	out := workspaceAgentSetupOutput{
		ConfigPath: displayRelPath(cwd, cfgAbsPath),
		TargetDir:  displayRelPath(cwd, targetDir),
		DryRun:     params.DryRun,
		Harnesses:  harnesses,
		Guides:     append([]string(nil), parsed.Guides...),
	}

	if wsRoot, wsErr := r.workspaceRoot(); wsErr == nil {
		out.AncestorGuides = discoverMaterializedAncestorGuides(wsRoot)
	}

	for _, v := range parsed.Verify {
		out.VerifyCommands = append(out.VerifyCommands, agentVerifyOutput{
			Name:       v.Name,
			Run:        v.Run,
			WorkingDir: v.WorkingDir,
		})
	}
	if parsed.MCP != nil {
		out.MCP = &agentMCPOutput{
			Enabled:  parsed.MCP.Enabled,
			Endpoint: parsed.MCP.Endpoint,
			Slice:    parsed.MCP.Slice,
		}
	}

	if slices.Contains(harnesses, agentconfig.HarnessClaude) {
		settingsAbs := filepath.Join(targetDir, ".claude", "settings.json")
		action, addedDeny, projErr := projectClaudeSettings(settingsAbs, parsed, params.DryRun)
		if projErr != nil {
			return projErr
		}
		out.SettingsPath = displayRelPath(cwd, settingsAbs)
		out.SettingsAction = action
		out.AddedDenyRules = addedDeny
	}

	if len(parsed.Skills) > 0 {
		projections, projErr := projectHarnessSkills(cwd, targetDir, parsed.Skills, harnesses, params.DryRun)
		if projErr != nil {
			return projErr
		}
		out.SkillProjections = projections
	}

	return writeSchemaOutput(r, opts, out, func() error {
		prefix := ""
		if out.DryRun {
			prefix = "[dry-run] "
		}
		fmt.Fprintf(r.Stdout, "%sagent harness setup from %s (harnesses: %s)\n", prefix, out.ConfigPath, strings.Join(out.Harnesses, ", "))
		if out.SettingsPath != "" {
			fmt.Fprintf(r.Stdout, "  %s: %s\n", out.SettingsPath, out.SettingsAction)
			if len(out.AddedDenyRules) > 0 {
				fmt.Fprintf(r.Stdout, "    added permissions.deny: %s\n", strings.Join(out.AddedDenyRules, ", "))
			}
		}
		for _, proj := range out.SkillProjections {
			fmt.Fprintf(r.Stdout, "  skill [%s] %s -> %s (%s)\n", proj.Harness, proj.Skill, proj.Target, proj.Action)
		}
		if len(out.Guides) > 0 {
			fmt.Fprintf(r.Stdout, "  guides: %s\n", strings.Join(out.Guides, ", "))
		}
		if len(out.AncestorGuides) > 0 {
			fmt.Fprintf(r.Stdout, "  ancestor guides: %s\n", strings.Join(out.AncestorGuides, ", "))
		}
		if len(out.VerifyCommands) > 0 {
			fmt.Fprintf(r.Stdout, "  verify commands:\n")
			for _, v := range out.VerifyCommands {
				if v.Name != "" {
					fmt.Fprintf(r.Stdout, "    - %s: %s\n", v.Name, v.Run)
				} else {
					fmt.Fprintf(r.Stdout, "    - %s\n", v.Run)
				}
			}
		}
		if out.MCP != nil {
			if out.MCP.Enabled {
				endpoint := out.MCP.Endpoint
				if endpoint == "" {
					endpoint = "https://gitslice.io/mcp (or gs mcp)"
				}
				fmt.Fprintf(r.Stdout, "  mcp: enabled (%s)\n", endpoint)
			} else {
				fmt.Fprintf(r.Stdout, "  mcp: disabled\n")
			}
		}
		return nil
	})
}

func flattenHarnessFlags(flags []string) []string {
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

func (r Runner) resolveAgentConfigPath(explicit string) (cfgAbs string, targetDir string, err error) {
	cwd := r.cwd()
	if strings.TrimSpace(explicit) != "" {
		p := explicit
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		p = filepath.Clean(p)
		info, statErr := os.Stat(p)
		if statErr != nil {
			return "", "", userError("file_not_found", fmt.Sprintf("cannot read %s: %v", explicit, statErr), "Pass a valid .gitslice/agent.yaml path.")
		}
		if info.IsDir() {
			p = filepath.Join(p, ".gitslice", "agent.yaml")
			if _, statErr := os.Stat(p); statErr != nil {
				return "", "", userError("file_not_found", fmt.Sprintf("no .gitslice/agent.yaml under %s", explicit), "Create .gitslice/agent.yaml first.")
			}
		}
		return p, configTargetDir(p), nil
	}

	// 1. Check current directory directly.
	direct := filepath.Join(cwd, ".gitslice", "agent.yaml")
	if info, statErr := os.Stat(direct); statErr == nil && !info.IsDir() {
		return direct, cwd, nil
	}

	// 2. Check workspace slice roots if inside a Gitslice workspace.
	if wsRoot, wsErr := r.workspaceRoot(); wsErr == nil {
		if ws, cfgErr := r.readWorkspaceConfig(); cfgErr == nil {
			for _, inc := range ws.IncludedPaths {
				rel := strings.TrimPrefix(strings.TrimSpace(inc), "/")
				candidate := filepath.Join(wsRoot, filepath.FromSlash(rel), ".gitslice", "agent.yaml")
				if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
					return candidate, configTargetDir(candidate), nil
				}
			}
		}
		rootCfg := filepath.Join(wsRoot, ".gitslice", "agent.yaml")
		if info, statErr := os.Stat(rootCfg); statErr == nil && !info.IsDir() {
			return rootCfg, wsRoot, nil
		}
	}

	return "", "", userError("no_agent_config", "no .gitslice/agent.yaml found in the current directory or workspace", "Create .gitslice/agent.yaml or pass --config <path>.")
}

func configTargetDir(cfgAbs string) string {
	parent := filepath.Dir(cfgAbs)
	if filepath.Base(parent) == ".gitslice" {
		return filepath.Dir(parent)
	}
	return parent
}

func displayRelPath(base, abs string) string {
	cleaned := filepath.Clean(abs)
	if rel, err := filepath.Rel(base, cleaned); err == nil && rel != "" && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(cleaned)
}

func discoverMaterializedAncestorGuides(wsRoot string) []string {
	guidesRoot := filepath.Join(wsRoot, ".gs", ancestorGuidesDirName)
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

func projectClaudeSettings(settingsPath string, cfg *agentconfig.File, dryRun bool) (action string, addedDeny []string, err error) {
	existed := false
	settings := map[string]any{}
	if existingBytes, readErr := os.ReadFile(settingsPath); readErr == nil {
		existed = true
		trimmed := bytes.TrimSpace(existingBytes)
		if len(trimmed) > 0 {
			if unmarshalErr := json.Unmarshal(trimmed, &settings); unmarshalErr != nil {
				return "", nil, userError(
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
				return "", nil, userError(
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
				return "", nil, userError(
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

func projectHarnessSkills(cwd, targetDir string, skills, harnesses []string, dryRun bool) ([]skillProjectionOutput, error) {
	var out []skillProjectionOutput
	for _, rawSkill := range skills {
		skillName, srcAbs, err := resolveSkillSource(targetDir, rawSkill)
		if err != nil {
			return nil, err
		}
		for _, harness := range harnesses {
			for _, skillDir := range agentconfig.HarnessSkillDirs(harness) {
				destAbs := filepath.Clean(filepath.Join(targetDir, filepath.FromSlash(skillDir), skillName, "SKILL.md"))
				entry := skillProjectionOutput{
					Harness: harness,
					Skill:   skillName,
					Source:  displayRelPath(cwd, srcAbs),
					Target:  displayRelPath(cwd, destAbs),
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
	candidate, ok := safeJoinUnder(targetDir, cleaned)
	if !ok {
		return "", "", userError("invalid_config", fmt.Sprintf("skill path %q escapes target directory", relSkill), "Use a relative skill path inside the folder.")
	}
	info, statErr := os.Stat(candidate)
	if statErr != nil {
		return "", "", userError("skill_not_found", fmt.Sprintf("configured skill %q not found at %s", relSkill, candidate), "Check skills entries in .gitslice/agent.yaml.")
	}
	if info.IsDir() {
		skillFile := filepath.Join(candidate, "SKILL.md")
		if fInfo, fErr := os.Stat(skillFile); fErr != nil || fInfo.IsDir() {
			return "", "", userError("skill_not_found", fmt.Sprintf("skill directory %q does not contain SKILL.md", relSkill), "Point skills entries to a SKILL.md file or a directory containing SKILL.md.")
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
		return "", "", userError("invalid_config", fmt.Sprintf("cannot derive valid skill name from %q", relSkill), "Place skills under <dir>/<skill-name>/SKILL.md.")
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

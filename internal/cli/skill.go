package cli

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const maxSkillBytes = 1 << 20

type skillInstallResult struct {
	Skill     string   `json:"skill"`
	SourceURL string   `json:"source_url"`
	Installed []string `json:"installed"`
}

func (r Runner) skillCommand(opts *commandOptions) *cobra.Command {
	skillCmd := &cobra.Command{
		Use:   "skill",
		Short: "Install or print the official Gitslice Agent Skill (SKILL.md)",
		RunE:  requireSubcommand("skill"),
	}
	markSchemaGroup(skillCmd)

	printWebURL := defaultWebURL()
	printCmd := &cobra.Command{
		Use:   "print",
		Short: "Print the canonical Gitslice SKILL.md to stdout",
		Args:  noArgs("gs skill print [--web-url URL]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			content, sourceURL, err := fetchSkillMarkdown(cmd.Context(), printWebURL)
			if err != nil {
				return err
			}
			if opts.JSONOutput() {
				return r.writeJSONOutput(*opts, map[string]any{
					"name":       "gitslice",
					"source_url": sourceURL,
					"content":    content,
				})
			}
			_, err = fmt.Fprint(r.Stdout, content)
			return err
		},
	}
	printCmd.Flags().StringVar(&printWebURL, "web-url", printWebURL, "web app base URL to download SKILL.md from")

	target := "auto"
	project := false
	installWebURL := defaultWebURL()
	installCmd := &cobra.Command{
		Use:   "install",
		Short: "Install the Gitslice Agent Skill into detected coding agent directories",
		Long: `Download and install the canonical Gitslice SKILL.md from gitslice.io/SKILL.md
so coding agents (Claude Code, Codex, Cursor, Gemini/Antigravity, or any Agent
Skills harness) know gs workflows immediately.

With --target auto (default), gs detects existing user-level skill roots
(~/.agents, ~/.claude, ~/.gemini, ~/.cursor, ~/.codex) and installs into each;
if none exist, it installs into ~/.agents/skills/gitslice/SKILL.md. Pass
--project to install into the current directory instead.`,
		Args: noArgs("gs skill install [--target auto|agents|claude|gemini|cursor|codex|DIR] [--project] [--web-url URL]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			res, err := r.installSkill(cmd.Context(), target, project, installWebURL)
			if err != nil {
				return err
			}
			if opts.JSONOutput() {
				return r.writeJSONOutput(*opts, res)
			}
			if opts.Quiet {
				return nil
			}
			for _, p := range res.Installed {
				fmt.Fprintf(r.Stdout, "installed gitslice skill to %s\n", p)
			}
			return nil
		},
	}
	installCmd.Flags().StringVar(&target, "target", target, "harness target: auto, agents, claude, gemini, cursor, codex, or a directory path")
	installCmd.Flags().BoolVar(&project, "project", project, "install into the current project directory instead of user home")
	installCmd.Flags().StringVar(&installWebURL, "web-url", installWebURL, "web app base URL to download SKILL.md from")
	withSchemaOutput[skillInstallResult](installCmd)

	skillCmd.AddCommand(printCmd, installCmd)
	return skillCmd
}

func fetchSkillMarkdown(ctx context.Context, webURL string) (string, string, error) {
	skillURL, err := webRouteURL(webURL, "SKILL.md")
	if err != nil {
		return "", "", userError("invalid_web_url", fmt.Sprintf("invalid web URL: %v", err), "Pass a valid --web-url or set GS_WEB_URL.")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, skillURL, nil)
	if err != nil {
		return "", skillURL, err
	}
	req.Header.Set("User-Agent", "gitslice-cli")

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", skillURL, userError(
			"skill_fetch_failed",
			fmt.Sprintf("download %s: %v", skillURL, err),
			"Check network connectivity or override the source with --web-url / GS_WEB_URL.",
		)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", skillURL, userError(
			"skill_fetch_failed",
			fmt.Sprintf("download %s: HTTP %d", skillURL, resp.StatusCode),
			"Check that the web server serves /SKILL.md or override with --web-url / GS_WEB_URL.",
		)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSkillBytes+1))
	if err != nil {
		return "", skillURL, fmt.Errorf("read %s: %w", skillURL, err)
	}
	if len(data) > maxSkillBytes {
		return "", skillURL, userError("skill_fetch_failed", fmt.Sprintf("%s exceeded %d bytes", skillURL, maxSkillBytes), "")
	}
	content := string(data)
	if !strings.HasPrefix(content, "---\n") || !strings.Contains(content, "name: gitslice") {
		return "", skillURL, userError(
			"skill_invalid",
			fmt.Sprintf("%s did not return a valid Gitslice SKILL.md document", skillURL),
			"Verify --web-url / GS_WEB_URL points at the Gitslice web app.",
		)
	}
	return content, skillURL, nil
}

func (r Runner) installSkill(ctx context.Context, target string, project bool, webURL string) (skillInstallResult, error) {
	content, sourceURL, err := fetchSkillMarkdown(ctx, webURL)
	if err != nil {
		return skillInstallResult{}, err
	}
	dirs, err := r.resolveSkillTargetDirs(strings.TrimSpace(target), project)
	if err != nil {
		return skillInstallResult{}, err
	}
	installed := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		destDir := filepath.Join(dir, "gitslice")
		if err := os.MkdirAll(destDir, 0o755); err != nil {
			return skillInstallResult{}, err
		}
		destFile := filepath.Join(destDir, "SKILL.md")
		if err := os.WriteFile(destFile, []byte(content), 0o644); err != nil {
			return skillInstallResult{}, err
		}
		installed = append(installed, destFile)
	}
	return skillInstallResult{Skill: "gitslice", SourceURL: sourceURL, Installed: installed}, nil
}

func (r Runner) resolveSkillTargetDirs(target string, project bool) ([]string, error) {
	base := r.homeDir()
	if project {
		base = r.cwd()
	}
	if base == "" {
		var err error
		if project {
			base, err = os.Getwd()
		} else {
			base, err = os.UserHomeDir()
		}
		if err != nil {
			return nil, err
		}
	}

	known := map[string]string{
		"agents": filepath.Join(base, ".agents", "skills"),
		"claude": filepath.Join(base, ".claude", "skills"),
		"gemini": filepath.Join(base, ".gemini", "skills"),
		"cursor": filepath.Join(base, ".cursor", "skills"),
		"codex":  filepath.Join(base, ".codex", "skills"),
	}

	lower := strings.ToLower(target)
	if lower == "" || lower == "auto" {
		if project {
			return []string{known["agents"]}, nil
		}
		var found []string
		for _, key := range []string{"agents", "claude", "gemini", "cursor", "codex"} {
			root := filepath.Dir(known[key])
			if info, err := os.Stat(root); err == nil && info.IsDir() {
				found = append(found, known[key])
			}
		}
		if len(found) == 0 {
			found = []string{known["agents"]}
		}
		return found, nil
	}

	if dir, ok := known[lower]; ok {
		return []string{dir}, nil
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(r.cwd(), target)
	}
	return []string{target}, nil
}

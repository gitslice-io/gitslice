package cli

import (
	"bytes"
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

var userSkillHarnessKeys = []string{"agents", "claude", "gemini", "cursor", "codex"}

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
		Use:     "install",
		Aliases: []string{"update", "upgrade"},
		Short:   "Install or update the Gitslice Agent Skill in detected coding agent directories",
		Long: `Download and install (or update) the canonical Gitslice SKILL.md from
gitslice.io/SKILL.md so coding agents (Claude Code, Codex, Cursor,
Gemini/Antigravity, or any Agent Skills harness) know gs workflows immediately.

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
	content, sourceURL, _, _, err := fetchSkillMarkdownConditional(ctx, webURL, "", 15*time.Second)
	return content, sourceURL, err
}

func fetchSkillMarkdownConditional(ctx context.Context, webURL, etag string, timeout time.Duration) (content, sourceURL, newETag string, notModified bool, err error) {
	skillURL, err := webRouteURL(webURL, "SKILL.md")
	if err != nil {
		return "", "", "", false, userError("invalid_web_url", fmt.Sprintf("invalid web URL: %v", err), "Pass a valid --web-url or set GS_WEB_URL.")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, skillURL, nil)
	if err != nil {
		return "", skillURL, "", false, err
	}
	req.Header.Set("User-Agent", "gitslice-cli")
	if strings.TrimSpace(etag) != "" {
		req.Header.Set("If-None-Match", strings.TrimSpace(etag))
	}

	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return "", skillURL, "", false, userError(
			"skill_fetch_failed",
			fmt.Sprintf("download %s: %v", skillURL, err),
			"Check network connectivity or override the source with --web-url / GS_WEB_URL.",
		)
	}
	defer resp.Body.Close()

	respETag := strings.TrimSpace(resp.Header.Get("ETag"))
	if resp.StatusCode == http.StatusNotModified {
		if respETag == "" {
			respETag = strings.TrimSpace(etag)
		}
		return "", skillURL, respETag, true, nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", skillURL, "", false, userError(
			"skill_fetch_failed",
			fmt.Sprintf("download %s: HTTP %d", skillURL, resp.StatusCode),
			"Check that the web server serves /SKILL.md or override with --web-url / GS_WEB_URL.",
		)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSkillBytes+1))
	if err != nil {
		return "", skillURL, "", false, fmt.Errorf("read %s: %w", skillURL, err)
	}
	if len(data) > maxSkillBytes {
		return "", skillURL, "", false, userError("skill_fetch_failed", fmt.Sprintf("%s exceeded %d bytes", skillURL, maxSkillBytes), "")
	}
	content = string(data)
	if !strings.HasPrefix(content, "---\n") || !strings.Contains(content, "name: gitslice") {
		return "", skillURL, "", false, userError(
			"skill_invalid",
			fmt.Sprintf("%s did not return a valid Gitslice SKILL.md document", skillURL),
			"Verify --web-url / GS_WEB_URL points at the Gitslice web app.",
		)
	}
	return content, skillURL, respETag, false, nil
}

func (r Runner) installSkill(ctx context.Context, target string, project bool, webURL string) (skillInstallResult, error) {
	content, sourceURL, etag, _, err := fetchSkillMarkdownConditional(ctx, webURL, "", 15*time.Second)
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
		if err := writeFileAtomically(destFile, []byte(content), 0o644); err != nil {
			return skillInstallResult{}, err
		}
		installed = append(installed, destFile)
	}
	if !project {
		r.recordSkillCheckState(etag)
	}
	return skillInstallResult{Skill: "gitslice", SourceURL: sourceURL, Installed: installed}, nil
}

// installedUserSkillFiles returns paths of user-level gitslice SKILL.md files
// that already exist on disk. Auto-refresh only updates already-installed files
// and never creates new harness directories.
func (r Runner) installedUserSkillFiles() []string {
	base := r.homeDir()
	if base == "" {
		var err error
		base, err = os.UserHomeDir()
		if err != nil || base == "" {
			return nil
		}
	}
	var existing []string
	for _, key := range userSkillHarnessKeys {
		p := filepath.Join(base, "."+key, "skills", "gitslice", "SKILL.md")
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			existing = append(existing, p)
		}
	}
	return existing
}

// refreshInstalledSkills checks <webURL>/SKILL.md (using etag when provided)
// and atomically updates any already-installed user-level SKILL.md whose
// contents differ. It returns the updated file paths and the new ETag.
func (r Runner) refreshInstalledSkills(ctx context.Context, webURL, etag string, timeout time.Duration) (updated []string, newETag string, ok bool) {
	files := r.installedUserSkillFiles()
	if len(files) == 0 {
		return nil, etag, false
	}
	content, _, respETag, notModified, err := fetchSkillMarkdownConditional(ctx, webURL, etag, timeout)
	if err != nil {
		return nil, etag, false
	}
	if notModified {
		return nil, respETag, true
	}
	want := []byte(content)
	for _, p := range files {
		cur, readErr := os.ReadFile(p)
		if readErr == nil && bytes.Equal(cur, want) {
			continue
		}
		if writeErr := writeFileAtomically(p, want, 0o644); writeErr == nil {
			updated = append(updated, p)
		}
	}
	return updated, respETag, true
}

func writeFileAtomically(dest string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dest)
	tmp, err := os.CreateTemp(dir, ".skill-*")
	if err != nil {
		return os.WriteFile(dest, data, perm)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, dest); err != nil {
		cleanup()
		return err
	}
	return nil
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

	known := make(map[string]string, len(userSkillHarnessKeys))
	for _, key := range userSkillHarnessKeys {
		known[key] = filepath.Join(base, "."+key, "skills")
	}

	lower := strings.ToLower(target)
	if lower == "" || lower == "auto" {
		if project {
			return []string{known["agents"]}, nil
		}
		var found []string
		for _, key := range userSkillHarnessKeys {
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

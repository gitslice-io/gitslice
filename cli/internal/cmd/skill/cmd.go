package skill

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
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
)

const maxSkillBytes = 1 << 20

var userSkillHarnessKeys = []string{"agents", "claude", "gemini", "cursor", "codex"}

// InstallResult is the structured JSON output of `gs skill install`.
type InstallResult struct {
	Skill     string   `json:"skill"`
	SourceURL string   `json:"source_url"`
	Installed []string `json:"installed"`
}

// NewCommand builds the `gs skill` command group.
func NewCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	skillCmd := &cobra.Command{
		Use:   "skill",
		Short: "Install or print the official Gitslice Agent Skill (SKILL.md)",
		RunE:  clibase.RequireSubcommand("skill"),
	}
	clibase.MarkSchemaGroup(skillCmd)

	printWebURL := clibase.DefaultWebURL()
	printCmd := &cobra.Command{
		Use:   "print",
		Short: "Print the canonical Gitslice SKILL.md to stdout",
		Args:  clibase.NoArgs("gs skill print [--web-url URL]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			content, sourceURL, err := FetchMarkdown(cmd.Context(), printWebURL)
			if err != nil {
				return err
			}
			if opts.JSONOutput() {
				return app.WriteJSONOutput(*opts, map[string]any{
					"name":       "gitslice",
					"source_url": sourceURL,
					"content":    content,
				})
			}
			_, err = fmt.Fprint(app.Stdout(), content)
			return err
		},
	}
	printCmd.Flags().StringVar(&printWebURL, "web-url", printWebURL, "web app base URL to download SKILL.md from")

	target := "auto"
	project := false
	installWebURL := clibase.DefaultWebURL()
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
		Args: clibase.NoArgs("gs skill install [--target auto|agents|claude|gemini|cursor|codex|DIR] [--project] [--web-url URL]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			res, err := Install(app, cmd.Context(), target, project, installWebURL)
			if err != nil {
				return err
			}
			return clibase.WriteSchemaOutput[InstallResult](app.Stdout(), *opts, res, func() error {
				for _, p := range res.Installed {
					fmt.Fprintf(app.Stdout(), "installed gitslice skill to %s\n", p)
				}
				return nil
			})
		},
	}
	installCmd.Flags().StringVar(&target, "target", target, "harness target: auto, agents, claude, gemini, cursor, codex, or a directory path")
	installCmd.Flags().BoolVar(&project, "project", project, "install into the current project directory instead of user home")
	installCmd.Flags().StringVar(&installWebURL, "web-url", installWebURL, "web app base URL to download SKILL.md from")
	clibase.WithSchemaOutput[InstallResult](installCmd)

	skillCmd.AddCommand(printCmd, installCmd)
	return skillCmd
}

// FetchMarkdown downloads and validates the canonical Gitslice SKILL.md from webURL.
func FetchMarkdown(ctx context.Context, webURL string) (string, string, error) {
	content, sourceURL, _, _, err := FetchMarkdownConditional(ctx, webURL, "", 15*time.Second)
	return content, sourceURL, err
}

// FetchMarkdownConditional fetches <webURL>/SKILL.md using an optional ETag for
// conditional requests (304 Not Modified).
func FetchMarkdownConditional(ctx context.Context, webURL, etag string, timeout time.Duration) (content, sourceURL, newETag string, notModified bool, err error) {
	skillURL, err := clibase.WebRouteURL(webURL, "SKILL.md")
	if err != nil {
		return "", "", "", false, clibase.UserError("invalid_web_url", fmt.Sprintf("invalid web URL: %v", err), "Pass a valid --web-url or set GS_WEB_URL.")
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
		return "", skillURL, "", false, clibase.UserError(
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
		return "", skillURL, "", false, clibase.UserError(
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
		return "", skillURL, "", false, clibase.UserError("skill_fetch_failed", fmt.Sprintf("%s exceeded %d bytes", skillURL, maxSkillBytes), "")
	}
	content = string(data)
	if !strings.HasPrefix(content, "---\n") || !strings.Contains(content, "name: gitslice") {
		return "", skillURL, "", false, clibase.UserError(
			"skill_invalid",
			fmt.Sprintf("%s did not return a valid Gitslice SKILL.md document", skillURL),
			"Verify --web-url / GS_WEB_URL points at the Gitslice web app.",
		)
	}
	return content, skillURL, respETag, false, nil
}

// Install downloads SKILL.md from webURL and installs it into the target agent
// skill directories (user home or project directory).
func Install(app clibase.App, ctx context.Context, target string, project bool, webURL string) (InstallResult, error) {
	content, sourceURL, etag, _, err := FetchMarkdownConditional(ctx, webURL, "", 15*time.Second)
	if err != nil {
		return InstallResult{}, err
	}
	dirs, err := ResolveTargetDirs(app.HomeDir(), app.Cwd(), strings.TrimSpace(target), project)
	if err != nil {
		return InstallResult{}, err
	}
	installed := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		destDir := filepath.Join(dir, "gitslice")
		if err := os.MkdirAll(destDir, 0o755); err != nil {
			return InstallResult{}, err
		}
		destFile := filepath.Join(destDir, "SKILL.md")
		if err := writeFileAtomically(destFile, []byte(content), 0o644); err != nil {
			return InstallResult{}, err
		}
		installed = append(installed, destFile)
	}
	if !project {
		RecordCheckState(app.HomeDir(), etag)
	}
	return InstallResult{Skill: "gitslice", SourceURL: sourceURL, Installed: installed}, nil
}

// InstalledUserFiles returns paths of user-level gitslice SKILL.md files that
// already exist on disk. Auto-refresh only updates already-installed files and
// never creates new harness directories.
func InstalledUserFiles(homeDir string) []string {
	base := resolveHomeDir(homeDir)
	if base == "" {
		return nil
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

// RefreshInstalled checks <webURL>/SKILL.md (using etag when provided) and
// atomically updates any already-installed user-level SKILL.md whose contents
// differ. It returns the updated file paths and the new ETag.
func RefreshInstalled(homeDir string, ctx context.Context, webURL, etag string, timeout time.Duration) (updated []string, newETag string, ok bool) {
	files := InstalledUserFiles(homeDir)
	if len(files) == 0 {
		return nil, etag, false
	}
	content, _, respETag, notModified, err := FetchMarkdownConditional(ctx, webURL, etag, timeout)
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

// RefreshAndRecord refreshes already-installed user-level SKILL.md files and
// records the resulting check timestamp and ETag in update-check.json.
func RefreshAndRecord(homeDir string, ctx context.Context, webURL string, timeout time.Duration) []string {
	updated, etag, ok := RefreshInstalled(homeDir, ctx, webURL, "", timeout)
	if ok {
		RecordCheckState(homeDir, etag)
	}
	return updated
}

type updateCheckState struct {
	CheckedAt      time.Time `json:"checked_at"`
	Latest         string    `json:"latest"`
	SkillCheckedAt time.Time `json:"skill_checked_at,omitempty"`
	SkillETag      string    `json:"skill_etag,omitempty"`
}

// RecordCheckState persists the latest skill refresh timestamp and ETag in
// ~/.gitslice/update-check.json without disturbing CLI release check fields.
func RecordCheckState(homeDir, etag string) {
	base := resolveHomeDir(homeDir)
	if base == "" {
		return
	}
	statePath := filepath.Join(base, ".gitslice", "update-check.json")
	var state updateCheckState
	_ = workspace.ReadJSONFile(statePath, &state)
	state.SkillCheckedAt = time.Now().UTC()
	if etag != "" {
		state.SkillETag = etag
	}
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		return
	}
	_ = workspace.WriteJSONFile(statePath, state, 0o600)
}

// ResolveTargetDirs resolves the destination skill directories for target.
func ResolveTargetDirs(homeDir, cwd, target string, project bool) ([]string, error) {
	base := homeDir
	if project {
		base = cwd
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
		target = filepath.Join(cwd, target)
	}
	return []string{target}, nil
}

func resolveHomeDir(homeDir string) string {
	if homeDir != "" {
		return homeDir
	}
	base, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return base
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

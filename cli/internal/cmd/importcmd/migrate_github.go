package importcmd

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

const (
	defaultGitHubActionsTemplateRef = "//gitslice/templates/github-actions-ci@v2"
	defaultChangesetRefPrefix       = "gitslice/cs-"
)

type migrateGitHubOptions struct {
	account            string
	slice              string
	mountPath          string
	branch             string
	visibility         string
	tokenSecret        string
	tokenEnv           string
	tokenFile          string
	mirrorChangesets   bool
	changesetRefPrefix string
	checkName          string
	ghChecks           string
	templateRef        string
	skipImport         bool
	shallow            bool
	dryRun             bool
}

// MigrateGitHubResult is the structured JSON output emitted by `gs migrate github`.
type MigrateGitHubResult struct {
	Repository          string   `json:"repository"`
	MirrorURL           string   `json:"mirror_url"`
	Slice               string   `json:"slice"`
	MountPath           string   `json:"mount_path"`
	Branch              string   `json:"branch"`
	TokenSecret         string   `json:"token_secret"`
	MirrorChangesets    bool     `json:"mirror_changesets"`
	ChangesetRefPrefix  string   `json:"changeset_ref_prefix"`
	CheckName           string   `json:"check_name"`
	DryRun              bool     `json:"dry_run"`
	Steps               []string `json:"steps"`
	WorkflowSnippet     string   `json:"workflow_snippet"`
	WorkflowFileSnippet string   `json:"workflow_file_snippet"`
}

// ParseGitHubRepoSpec parses "<owner>/<repo>" or a github.com HTTPS URL into
// owner, repo, and canonical HTTPS clone URL.
func ParseGitHubRepoSpec(raw string) (owner, repo, cloneURL string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", "", clibase.UserError("invalid_repo", "GitHub repository is required", "Pass <owner>/<repo> or https://github.com/<owner>/<repo>.")
	}
	if strings.HasPrefix(trimmed, "https://") || strings.HasPrefix(trimmed, "http://") {
		u, parseErr := url.Parse(trimmed)
		if parseErr != nil || !strings.EqualFold(u.Host, "github.com") {
			return "", "", "", clibase.UserError("invalid_repo", "expected a github.com repository URL or <owner>/<repo>", "Example: gs migrate github acme/app")
		}
		trimmed = strings.Trim(u.Path, "/")
	}
	trimmed = strings.TrimSuffix(trimmed, ".git")
	parts := strings.Split(strings.Trim(trimmed, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", "", clibase.UserError("invalid_repo", fmt.Sprintf("invalid GitHub repository %q", raw), "Pass <owner>/<repo> or https://github.com/<owner>/<repo>.")
	}
	owner, repo = parts[0], parts[1]
	return owner, repo, fmt.Sprintf("https://github.com/%s/%s.git", owner, repo), nil
}

// BuildMigrateWorkflowSnippet builds the GitHub Actions workflow trigger snippet
// for mirroring draft changesets.
func BuildMigrateWorkflowSnippet(branch, refPrefix string) string {
	if branch == "" {
		branch = "main"
	}
	if refPrefix == "" {
		refPrefix = defaultChangesetRefPrefix
	}
	return fmt.Sprintf("on:\n  pull_request:\n  push:\n    branches:\n      - %s\n      - \"%s*\"\n", branch, refPrefix)
}

// BuildMigrateWorkflowFileSnippet builds the v2 `.gitslice/workflows/<check>.yaml`
// snippet for gating `gs land` / `gs submit` on GitHub Actions CI.
func BuildMigrateWorkflowFileSnippet(checkName, tokenSecret, templateRef, ghChecks string) string {
	if checkName == "" {
		checkName = "github-ci"
	}
	if tokenSecret == "" {
		tokenSecret = "GITHUB_MIRROR_TOKEN"
	}
	if templateRef == "" {
		templateRef = defaultGitHubActionsTemplateRef
	}
	var b strings.Builder
	b.WriteString("version: 2\n")
	b.WriteString("description: Mirror GitHub Actions CI results back onto draft changesets\n")
	b.WriteString("on:\n")
	b.WriteString("  changeset.mirrored: {}\n")
	b.WriteString("checks:\n")
	fmt.Fprintf(&b, "  %s:\n", checkName)
	b.WriteString("    required: true\n")
	b.WriteString("secrets:\n")
	fmt.Fprintf(&b, "  GITHUB_TOKEN: %s\n", tokenSecret)
	b.WriteString("egress: http-gate\n")
	b.WriteString("network: [api.github.com]\n")
	fmt.Fprintf(&b, "uses: %s\n", templateRef)
	b.WriteString("with:\n")
	fmt.Fprintf(&b, "  check_name: %s\n", checkName)
	if strings.TrimSpace(ghChecks) != "" {
		fmt.Fprintf(&b, "  checks: %q\n", strings.TrimSpace(ghChecks))
	} else {
		b.WriteString("  # checks: \"test,lint\"  # optional; omit to require all GH check runs\n")
	}
	return b.String()
}

func readMigrateToken(app clibase.App, m migrateGitHubOptions) (string, error) {
	if m.tokenEnv != "" && m.tokenFile != "" {
		return "", clibase.UserError("invalid_args", "pass only one of --token-env or --token-file", "")
	}
	if m.tokenEnv != "" {
		var raw string
		if app != nil {
			raw = app.Getenv(m.tokenEnv)
		} else {
			raw = os.Getenv(m.tokenEnv)
		}
		val := strings.TrimSpace(raw)
		if val == "" {
			return "", clibase.UserError("missing_token", fmt.Sprintf("environment variable %s is empty", m.tokenEnv), "Export the GitHub token or pass --token-file.")
		}
		return val, nil
	}
	if m.tokenFile != "" {
		data, err := os.ReadFile(m.tokenFile)
		if err != nil {
			return "", clibase.UserError("missing_token", fmt.Sprintf("read --token-file %s: %v", m.tokenFile, err), "")
		}
		val := strings.TrimSpace(string(data))
		if val == "" {
			return "", clibase.UserError("missing_token", fmt.Sprintf("token file %s is empty", m.tokenFile), "")
		}
		return val, nil
	}
	return "", nil
}

func runMigrateGitHub(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, repoSpec string, m migrateGitHubOptions) error {
	owner, repo, cloneURL, err := ParseGitHubRepoSpec(repoSpec)
	if err != nil {
		return err
	}
	account := strings.TrimSpace(m.account)
	if account == "" {
		if cfg, cfgErr := app.ReadUserConfig(); cfgErr == nil {
			account = strings.TrimSpace(cfg.ActiveAccount)
		}
	}
	if account == "" && m.dryRun {
		account = owner
	}
	if account == "" {
		return clibase.UserError("missing_account", "could not determine target Gitslice account", "Sign in first (`gs auth login`) or pass --account <account>.")
	}
	sliceSlug := strings.TrimSpace(m.slice)
	if sliceSlug == "" {
		sliceSlug = strings.ToLower(repo)
	}
	mountPath := strings.TrimSpace(m.mountPath)
	if mountPath == "" {
		mountPath = "/" + account + "/" + sliceSlug
	}
	canonicalMount, err := paths.Canonical(mountPath)
	if err != nil {
		return clibase.UserError("invalid_mount", fmt.Sprintf("invalid --path %q: %v", mountPath, err), "Use //<account>/<folder>.")
	}
	branch := strings.TrimSpace(m.branch)
	if branch == "" {
		branch = "main"
	}
	refPrefix := strings.TrimSpace(m.changesetRefPrefix)
	if refPrefix == "" {
		refPrefix = defaultChangesetRefPrefix
	}
	checkName := strings.TrimSpace(m.checkName)
	if checkName == "" {
		checkName = "github-ci"
	}
	sliceFull := account + "/" + sliceSlug
	displayMount := clibase.FormatDepotPath(canonicalMount)
	res := MigrateGitHubResult{
		Repository:          owner + "/" + repo,
		MirrorURL:           cloneURL,
		Slice:               sliceFull,
		MountPath:           canonicalMount,
		Branch:              branch,
		TokenSecret:         strings.TrimSpace(m.tokenSecret),
		MirrorChangesets:    m.mirrorChangesets,
		ChangesetRefPrefix:  refPrefix,
		CheckName:           sliceSlug + "/" + checkName,
		DryRun:              m.dryRun,
		WorkflowSnippet:     BuildMigrateWorkflowSnippet(branch, refPrefix),
		WorkflowFileSnippet: BuildMigrateWorkflowFileSnippet(checkName, m.tokenSecret, m.templateRef, m.ghChecks),
	}

	if m.dryRun {
		if !m.skipImport {
			mode := "deep"
			if m.shallow {
				mode = "snapshot"
			}
			res.Steps = append(res.Steps, fmt.Sprintf("import %s into %s (mode=%s)", cloneURL, displayMount, mode))
		}
		res.Steps = append(res.Steps, fmt.Sprintf("ensure slice %s covering %s (%s)", sliceFull, displayMount, m.visibility))
		if m.tokenEnv != "" || m.tokenFile != "" {
			res.Steps = append(res.Steps, fmt.Sprintf("store secret %s scoped to %s", res.TokenSecret, displayMount))
		}
		res.Steps = append(res.Steps, fmt.Sprintf("enable Git mirror -> %s (branch=%s, mirror_changesets=%t, prefix=%s)", cloneURL, branch, m.mirrorChangesets, refPrefix))
		return writeMigrateGitHubOutput(app, opts, res)
	}

	tokenVal, err := readMigrateToken(app, m)
	if err != nil {
		return err
	}

	// Step 1: Import GitHub repository into canonicalMount.
	if !m.skipImport {
		mode := "deep"
		if m.shallow {
			mode = "snapshot"
		}
		importOpts := opts
		importOpts.Format = "text"
		importOpts.JSONFields = nil
		importOpts.JQ = ""
		importOpts.Template = ""
		importOpts.Quiet = opts.Quiet || opts.JSONOutput()
		if err := runImportGitRepository(app, deps, ctx, importOpts, importRunOptions{
			Source:    cloneURL,
			MountPath: canonicalMount,
			SliceRef:  account + "/home",
			Mode:      mode,
			Resume:    true,
			Retries:   3,
		}); err != nil {
			return err
		}
		res.Steps = append(res.Steps, fmt.Sprintf("imported %s into %s", cloneURL, displayMount))
	}

	// Steps 2-5 via authenticated session.
	if err := clibase.WithSliceSession(app, ctx, sliceFull, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		// Step 2: Create slice (idempotent if it already exists).
		_, createErr := s.Slice().CreateSlice(s.Ctx(), &corev1.CreateSliceRequest{
			Ref:           ref,
			IncludedPaths: []string{canonicalMount},
			Visibility:    strings.TrimSpace(m.visibility),
			Description:   fmt.Sprintf("Mirrored from github.com/%s/%s", owner, repo),
		})
		if createErr == nil {
			res.Steps = append(res.Steps, fmt.Sprintf("created slice %s", sliceFull))
		} else if grpcstatus.Code(createErr) == codes.AlreadyExists {
			if _, resErr := s.Slice().ResolveSlice(s.Ctx(), &corev1.ResolveSliceRequest{Ref: ref}); resErr != nil {
				return resErr
			}
			res.Steps = append(res.Steps, fmt.Sprintf("reused existing slice %s", sliceFull))
		} else {
			return createErr
		}

		// Step 3: Store GitHub token secret when provided.
		if tokenVal != "" && res.TokenSecret != "" {
			if _, secErr := s.Secret().CreateSecret(s.Ctx(), &corev1.CreateSecretRequest{
				Account: ref.Account,
				Name:    res.TokenSecret,
				Value:   tokenVal,
				Scope:   &corev1.SecretScope{Paths: []string{canonicalMount}},
			}); secErr != nil {
				return secErr
			}
			res.Steps = append(res.Steps, fmt.Sprintf("stored secret %s scoped to %s", res.TokenSecret, canonicalMount))
		}

		// Step 4: Configure Git mirror with draft changeset mirroring.
		if _, mirErr := s.Slice().SetSliceGitMirror(s.Ctx(), &corev1.SetSliceGitMirrorRequest{
			Slice:              ref,
			Url:                cloneURL,
			Branch:             branch,
			TokenSecret:        res.TokenSecret,
			MirrorChangesets:   m.mirrorChangesets,
			ChangesetRefPrefix: refPrefix,
		}); mirErr != nil {
			if grpcstatus.Code(mirErr) == codes.FailedPrecondition {
				return clibase.UserError("secret_not_found", grpcstatus.Convert(mirErr).Message(),
					fmt.Sprintf("Pass --token-env GITHUB_TOKEN (or --token-file token.txt), or run: gs slice secret set %s %s < token.txt", sliceFull, res.TokenSecret))
			}
			return mirErr
		}
		res.Steps = append(res.Steps, fmt.Sprintf("enabled Git mirror -> %s (mirror_changesets=%t)", cloneURL, m.mirrorChangesets))
		return nil
	}); err != nil {
		return err
	}

	return writeMigrateGitHubOutput(app, opts, res)
}

func writeMigrateGitHubOutput(app clibase.App, opts clibase.Options, res MigrateGitHubResult) error {
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, res)
	}
	if opts.Quiet {
		return nil
	}
	writeMigrateGitHubText(app.Stdout(), res)
	return nil
}

func writeMigrateGitHubText(w io.Writer, res MigrateGitHubResult) {
	if res.DryRun {
		fmt.Fprintf(w, "Dry run — planned GitHub migration for %s -> %s:\n", res.Repository, res.Slice)
	} else {
		fmt.Fprintf(w, "Migrated %s -> %s (%s)\n", res.Repository, res.Slice, clibase.FormatDepotPath(res.MountPath))
	}
	for i, step := range res.Steps {
		fmt.Fprintf(w, "  %d. %s\n", i+1, step)
	}
	fmt.Fprintln(w, "\nNext steps to keep your existing GitHub Actions gating gs land / gs submit:")
	fmt.Fprintln(w, "1. Add the mirrored draft branch pattern to your GitHub workflow (.github/workflows/ci.yml):")
	fmt.Fprintln(w)
	for _, line := range strings.Split(strings.TrimRight(res.WorkflowSnippet, "\n"), "\n") {
		fmt.Fprintf(w, "   %s\n", line)
	}
	fmt.Fprintf(w, "\n2. Add .gitslice/workflows/%s.yaml in the slice root (required: true gates gs land / gs submit directly from config):\n", strings.TrimPrefix(res.CheckName, strings.Split(res.CheckName, "/")[0]+"/"))
	fmt.Fprintln(w)
	for _, line := range strings.Split(strings.TrimRight(res.WorkflowFileSnippet, "\n"), "\n") {
		fmt.Fprintf(w, "   %s\n", line)
	}
	fmt.Fprintf(w, "\nZero lock-in: stop anytime with `gs slice mirror rm %s` — GitHub stays 100%% up to date.\n", res.Slice)
}

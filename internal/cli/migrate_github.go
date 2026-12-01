package cli

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	"gitslice.io/gitslice/internal/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const defaultGitHubActionsTemplateRef = "/gitslice/automations/github-actions-ci@v0.4.35"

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
	requireCheck       bool
	skipImport         bool
	shallow            bool
	dryRun             bool
}

type migrateGitHubResult struct {
	Repository         string   `json:"repository"`
	MirrorURL          string   `json:"mirror_url"`
	Slice              string   `json:"slice"`
	MountPath          string   `json:"mount_path"`
	Branch             string   `json:"branch"`
	TokenSecret        string   `json:"token_secret"`
	MirrorChangesets   bool     `json:"mirror_changesets"`
	ChangesetRefPrefix string   `json:"changeset_ref_prefix"`
	RequiredCheck      string   `json:"required_check"`
	DryRun             bool     `json:"dry_run"`
	Steps              []string `json:"steps"`
	WorkflowSnippet    string   `json:"workflow_snippet"`
	AutomationsSnippet string   `json:"automations_snippet"`
}

func (r Runner) migrateCommand(opts *commandOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Migrate an existing repository to Gitslice with zero lock-in",
		RunE:  requireSubcommand("migrate"),
	}
	var m migrateGitHubOptions
	ghCmd := &cobra.Command{
		Use:   "github <owner/repo|https-url>",
		Short: "Import a GitHub repo, enable draft mirroring, and generate GitHub Actions CI gating config",
		Long: "Zero-risk migration wizard for GitHub repositories:\n" +
			"  1. Imports the GitHub repository into a Gitslice folder (--deep by default).\n" +
			"  2. Creates a dedicated slice over that folder.\n" +
			"  3. Stores your GitHub PAT as a slice secret (when --token-env or --token-file is given).\n" +
			"  4. Configures continuous Git mirroring back to GitHub (with --mirror-changesets enabled).\n" +
			"  5. Prints the exact 2-line GitHub Actions branch rule and .gitslice/automations.yaml snippet\n" +
			"     to keep your existing GitHub Actions gating gs submit.\n\n" +
			"Everything is reversible with `gs slice mirror rm <account>/<slice>`.",
		Args: exactArgs(1, "gs migrate github <owner/repo|https://github.com/owner/repo>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runMigrateGitHub(cmd.Context(), *opts, args[0], m)
		},
	}
	ghCmd.Flags().StringVar(&m.account, "account", "", "target Gitslice account (defaults to your active account)")
	ghCmd.Flags().StringVar(&m.slice, "slice", "", "slice slug to create (defaults to the GitHub repository name)")
	ghCmd.Flags().StringVar(&m.mountPath, "path", "", "mount path in Gitslice (defaults to /<account>/<slice>)")
	ghCmd.Flags().StringVar(&m.branch, "branch", "main", "GitHub default branch to mirror")
	ghCmd.Flags().StringVar(&m.visibility, "visibility", "private", "slice visibility: private or public")
	ghCmd.Flags().StringVar(&m.tokenSecret, "token-secret", "GITHUB_MIRROR_TOKEN", "slice secret name for the GitHub fine-grained PAT")
	ghCmd.Flags().StringVar(&m.tokenEnv, "token-env", "", "read the GitHub PAT value from this environment variable and store it in --token-secret")
	ghCmd.Flags().StringVar(&m.tokenFile, "token-file", "", "read the GitHub PAT value from this file and store it in --token-secret")
	ghCmd.Flags().BoolVar(&m.mirrorChangesets, "mirror-changesets", true, "mirror open draft changesets to temporary branches for GitHub Actions CI")
	ghCmd.Flags().StringVar(&m.changesetRefPrefix, "changeset-ref-prefix", defaultChangesetRefPrefix, "branch prefix for mirrored draft changesets")
	ghCmd.Flags().StringVar(&m.checkName, "check-name", "github-ci", "Gitslice check name reported by the github-actions-ci automation")
	ghCmd.Flags().StringVar(&m.ghChecks, "gh-checks", "", "optional comma-separated GitHub Actions job/check names to require (empty requires all)")
	ghCmd.Flags().StringVar(&m.templateRef, "template-ref", defaultGitHubActionsTemplateRef, "reusable github-actions-ci template reference")
	ghCmd.Flags().BoolVar(&m.requireCheck, "require-check", false, "immediately add <slice>/<check-name> to the slice's required_checks")
	ghCmd.Flags().BoolVar(&m.skipImport, "skip-import", false, "skip gs import (use when the repository is already imported)")
	ghCmd.Flags().BoolVar(&m.shallow, "shallow", false, "import only the latest snapshot instead of full Git history")
	ghCmd.Flags().BoolVar(&m.dryRun, "dry-run", false, "print planned migration steps and config snippets without making changes")
	cmd.AddCommand(ghCmd)
	return cmd
}

func parseGitHubRepoSpec(raw string) (owner, repo, cloneURL string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", "", userError("invalid_repo", "GitHub repository is required", "Pass <owner>/<repo> or https://github.com/<owner>/<repo>.")
	}
	if strings.HasPrefix(trimmed, "https://") || strings.HasPrefix(trimmed, "http://") {
		u, parseErr := url.Parse(trimmed)
		if parseErr != nil || !strings.EqualFold(u.Host, "github.com") {
			return "", "", "", userError("invalid_repo", "expected a github.com repository URL or <owner>/<repo>", "Example: gs migrate github acme/app")
		}
		trimmed = strings.Trim(u.Path, "/")
	}
	trimmed = strings.TrimSuffix(trimmed, ".git")
	parts := strings.Split(strings.Trim(trimmed, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", "", userError("invalid_repo", fmt.Sprintf("invalid GitHub repository %q", raw), "Pass <owner>/<repo> or https://github.com/<owner>/<repo>.")
	}
	owner, repo = parts[0], parts[1]
	return owner, repo, fmt.Sprintf("https://github.com/%s/%s.git", owner, repo), nil
}

func buildMigrateWorkflowSnippet(branch, refPrefix string) string {
	if branch == "" {
		branch = "main"
	}
	if refPrefix == "" {
		refPrefix = defaultChangesetRefPrefix
	}
	return fmt.Sprintf("on:\n  pull_request:\n  push:\n    branches:\n      - %s\n      - \"%s*\"\n", branch, refPrefix)
}

func buildMigrateAutomationsSnippet(checkName, tokenSecret, templateRef, ghChecks string) string {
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
	b.WriteString("version: 1\n\nautomations:\n")
	fmt.Fprintf(&b, "  %s:\n", checkName)
	b.WriteString("    description: Mirror GitHub Actions CI results back onto draft changesets\n")
	b.WriteString("    on: [changeset.mirrored]\n")
	fmt.Fprintf(&b, "    checks: [%s]\n", checkName)
	b.WriteString("    secrets:\n")
	fmt.Fprintf(&b, "      GITHUB_TOKEN: %s\n", tokenSecret)
	b.WriteString("    network: [api.github.com]\n")
	b.WriteString("    action:\n")
	fmt.Fprintf(&b, "      uses: %s\n", templateRef)
	b.WriteString("      with:\n")
	fmt.Fprintf(&b, "        check_name: %s\n", checkName)
	if strings.TrimSpace(ghChecks) != "" {
		fmt.Fprintf(&b, "        checks: %q\n", strings.TrimSpace(ghChecks))
	} else {
		b.WriteString("        # checks: \"test,lint\"  # optional; omit to require all GH check runs\n")
	}
	return b.String()
}

func (r Runner) readMigrateToken(m migrateGitHubOptions) (string, error) {
	if m.tokenEnv != "" && m.tokenFile != "" {
		return "", userError("invalid_args", "pass only one of --token-env or --token-file", "")
	}
	if m.tokenEnv != "" {
		val := strings.TrimSpace(os.Getenv(m.tokenEnv))
		if val == "" {
			return "", userError("missing_token", fmt.Sprintf("environment variable %s is empty", m.tokenEnv), "Export the GitHub token or pass --token-file.")
		}
		return val, nil
	}
	if m.tokenFile != "" {
		data, err := os.ReadFile(m.tokenFile)
		if err != nil {
			return "", userError("missing_token", fmt.Sprintf("read --token-file %s: %v", m.tokenFile, err), "")
		}
		val := strings.TrimSpace(string(data))
		if val == "" {
			return "", userError("missing_token", fmt.Sprintf("token file %s is empty", m.tokenFile), "")
		}
		return val, nil
	}
	return "", nil
}

func (r Runner) runMigrateGitHub(ctx context.Context, opts commandOptions, repoSpec string, m migrateGitHubOptions) error {
	owner, repo, cloneURL, err := parseGitHubRepoSpec(repoSpec)
	if err != nil {
		return err
	}
	account := strings.TrimSpace(m.account)
	if account == "" {
		if cfg, cfgErr := r.readUserConfig(); cfgErr == nil {
			account = strings.TrimSpace(cfg.ActiveAccount)
		}
	}
	if account == "" && m.dryRun {
		account = owner
	}
	if account == "" {
		return userError("missing_account", "could not determine target Gitslice account", "Sign in first (`gs auth login`) or pass --account <account>.")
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
		return userError("invalid_mount", fmt.Sprintf("invalid --path %q: %v", mountPath, err), "Use /<account>/<folder>.")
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
	requiredCheck := sliceSlug + "/" + checkName

	res := migrateGitHubResult{
		Repository:         owner + "/" + repo,
		MirrorURL:          cloneURL,
		Slice:              sliceFull,
		MountPath:          canonicalMount,
		Branch:             branch,
		TokenSecret:        strings.TrimSpace(m.tokenSecret),
		MirrorChangesets:   m.mirrorChangesets,
		ChangesetRefPrefix: refPrefix,
		RequiredCheck:      requiredCheck,
		DryRun:             m.dryRun,
		WorkflowSnippet:    buildMigrateWorkflowSnippet(branch, refPrefix),
		AutomationsSnippet: buildMigrateAutomationsSnippet(checkName, m.tokenSecret, m.templateRef, m.ghChecks),
	}

	if m.dryRun {
		if !m.skipImport {
			mode := "deep"
			if m.shallow {
				mode = "snapshot"
			}
			res.Steps = append(res.Steps, fmt.Sprintf("import %s into %s (mode=%s)", cloneURL, canonicalMount, mode))
		}
		res.Steps = append(res.Steps, fmt.Sprintf("ensure slice %s covering %s (%s)", sliceFull, canonicalMount, m.visibility))
		if m.tokenEnv != "" || m.tokenFile != "" {
			res.Steps = append(res.Steps, fmt.Sprintf("store secret %s scoped to %s", res.TokenSecret, canonicalMount))
		}
		res.Steps = append(res.Steps, fmt.Sprintf("enable Git mirror -> %s (branch=%s, mirror_changesets=%t, prefix=%s)", cloneURL, branch, m.mirrorChangesets, refPrefix))
		if m.requireCheck {
			res.Steps = append(res.Steps, fmt.Sprintf("add required check %s on %s", requiredCheck, sliceFull))
		}
		return r.writeMigrateGitHubOutput(opts, res)
	}

	tokenVal, err := r.readMigrateToken(m)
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
		if err := r.runImportGitRepository(ctx, importOpts, cloneURL, canonicalMount, account+":home", mode, 0, true, 3); err != nil {
			return err
		}
		res.Steps = append(res.Steps, fmt.Sprintf("imported %s into %s", cloneURL, canonicalMount))
	}

	// Steps 2-5 via authenticated session.
	if err := r.withSliceSession(ctx, sliceFull, false, func(s *Session, ref *corev1.SliceRef) error {
		// Step 2: Create slice (idempotent if it already exists).
		var sliceObj *corev1.Slice
		created, createErr := s.Slice().CreateSlice(s.Ctx(), &corev1.CreateSliceRequest{
			Ref:           ref,
			IncludedPaths: []string{canonicalMount},
			Visibility:    strings.TrimSpace(m.visibility),
			Description:   fmt.Sprintf("Mirrored from github.com/%s/%s", owner, repo),
		})
		if createErr == nil {
			sliceObj = created
			res.Steps = append(res.Steps, fmt.Sprintf("created slice %s", sliceFull))
		} else if grpcstatus.Code(createErr) == codes.AlreadyExists {
			resolved, resErr := s.Slice().ResolveSlice(s.Ctx(), &corev1.ResolveSliceRequest{Ref: ref})
			if resErr != nil {
				return resErr
			}
			sliceObj = resolved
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
				return userError("secret_not_found", grpcstatus.Convert(mirErr).Message(),
					fmt.Sprintf("Pass --token-env GITHUB_TOKEN (or --token-file token.txt), or run: gs slice secret set %s %s < token.txt", sliceFull, res.TokenSecret))
			}
			return mirErr
		}
		res.Steps = append(res.Steps, fmt.Sprintf("enabled Git mirror -> %s (mirror_changesets=%t)", cloneURL, m.mirrorChangesets))

		// Step 5 (optional): Require the GitHub Actions check on submit.
		if m.requireCheck && sliceObj != nil {
			def := sliceObj.GetDefinition()
			reqChecks := append([]string(nil), def.GetRequiredChecks()...)
			has := false
			for _, existing := range reqChecks {
				if existing == requiredCheck {
					has = true
					break
				}
			}
			if !has {
				reqChecks = append(reqChecks, requiredCheck)
				if _, updErr := s.Slice().UpdateSliceDefinition(s.Ctx(), &corev1.UpdateSliceDefinitionRequest{
					SliceId:                sliceObj.GetId(),
					ExpectedDefinitionHash: sliceObj.GetDefinitionHash(),
					Definition: &corev1.SliceDefinition{
						IncludedPaths:          def.GetIncludedPaths(),
						Visibility:             def.GetVisibility(),
						RequiredApprovals:      def.GetRequiredApprovals(),
						RequiredHumanApprovals: def.GetRequiredHumanApprovals(),
						RequiredChecks:         reqChecks,
						Approvers:              def.GetApprovers(),
					},
				}); updErr != nil {
					return updErr
				}
				res.Steps = append(res.Steps, fmt.Sprintf("added required check %s on %s", requiredCheck, sliceFull))
			}
		}
		return nil
	}); err != nil {
		return err
	}

	return r.writeMigrateGitHubOutput(opts, res)
}

func (r Runner) writeMigrateGitHubOutput(opts commandOptions, res migrateGitHubResult) error {
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, res)
	}
	if opts.Quiet {
		return nil
	}
	writeMigrateGitHubText(r.Stdout, res)
	return nil
}

func writeMigrateGitHubText(w io.Writer, res migrateGitHubResult) {
	if res.DryRun {
		fmt.Fprintf(w, "Dry run — planned GitHub migration for %s -> %s:\n", res.Repository, res.Slice)
	} else {
		fmt.Fprintf(w, "Migrated %s -> %s (%s)\n", res.Repository, res.Slice, res.MountPath)
	}
	for i, step := range res.Steps {
		fmt.Fprintf(w, "  %d. %s\n", i+1, step)
	}
	fmt.Fprintln(w, "\nNext steps to keep your existing GitHub Actions gating gs submit:")
	fmt.Fprintln(w, "1. Add the mirrored draft branch pattern to your GitHub workflow (.github/workflows/ci.yml):")
	fmt.Fprintln(w)
	for _, line := range strings.Split(strings.TrimRight(res.WorkflowSnippet, "\n"), "\n") {
		fmt.Fprintf(w, "   %s\n", line)
	}
	fmt.Fprintln(w, "\n2. Add .gitslice/automations.yaml in the slice root:")
	fmt.Fprintln(w)
	for _, line := range strings.Split(strings.TrimRight(res.AutomationsSnippet, "\n"), "\n") {
		fmt.Fprintf(w, "   %s\n", line)
	}
	fmt.Fprintf(w, "\n3. Once green on a test draft, gate gs submit:\n   gs slice update %s --required-check %s\n", res.Slice, res.RequiredCheck)
	fmt.Fprintf(w, "\nZero lock-in: stop anytime with `gs slice mirror rm %s` — GitHub stays 100%% up to date.\n", res.Slice)
}

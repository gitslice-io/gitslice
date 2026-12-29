package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/configvalidate"
	"gitslice.io/gitslice/contracts/gitslicecfg"
	configv2 "gitslice.io/gitslice/proto/config/v2"
)

// ConfigValidateIssueOutput is a single validation issue reported by `gs validate`.
type ConfigValidateIssueOutput struct {
	Path     string `json:"path"`
	Kind     string `json:"kind"`
	Entry    string `json:"entry,omitempty"`
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
	Line     int32  `json:"line,omitempty"`
	Source   string `json:"source,omitempty"`
}

// ConfigValidateFileOutput is the per-file validation result reported by `gs validate`.
type ConfigValidateFileOutput struct {
	Path            string                      `json:"path"`
	Kind            string                      `json:"kind"`
	Valid           bool                        `json:"valid"`
	EntryCount      int32                       `json:"entry_count"`
	Entries         []string                    `json:"entries,omitempty"`
	LocalValidated  bool                        `json:"local_validated"`
	ServerValidated bool                        `json:"server_validated"`
	ServerWarning   string                      `json:"server_warning,omitempty"`
	Issues          []ConfigValidateIssueOutput `json:"issues,omitempty"`
}

// ConfigValidateOutput is the structured JSON output of `gs validate`.
type ConfigValidateOutput struct {
	Valid           bool                        `json:"valid"`
	SchemaVersion   string                      `json:"schema_version"`
	Target          string                      `json:"target"`
	Severity        string                      `json:"severity"`
	LocalValidated  bool                        `json:"local_validated"`
	ServerValidated bool                        `json:"server_validated"`
	ServerWarning   string                      `json:"server_warning,omitempty"`
	ErrorCount      int32                       `json:"error_count"`
	WarningCount    int32                       `json:"warning_count"`
	MigratedFiles   []string                    `json:"migrated_files,omitempty"`
	Files           []ConfigValidateFileOutput  `json:"files"`
	Issues          []ConfigValidateIssueOutput `json:"issues,omitempty"`
}

// ConfigValidateParams configures a config validation run.
type ConfigValidateParams struct {
	Targets      []string
	Severity     string
	Target       string
	StrictServer bool
	Kind         string
	WorkflowMode bool
	Migrate      bool
}

type discoveredConfigFile struct {
	absPath     string
	displayPath string
	kind        configv2.ConfigKind
	template    bool
}

// NewValidateCommand builds the `gs validate` command.
func NewValidateCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	var severity, target, kind string
	var offline, local, strictServer, migrate bool

	cmd := &cobra.Command{
		Use:     "validate [path...]",
		Aliases: []string{"lint"},
		Short:   "Validate .gitslice/ config files locally and against the connected server",
		Long: "Validate v2 .gitslice/config.yaml, .gitslice/workflows/*.yaml, .gitslice/slices/<slice>.yaml,\n" +
			"and standalone kind: template files (default: all supported config files in the current directory\n" +
			"or workspace) for YAML syntax, canonical v2 schema rules, local script/build paths, and live\n" +
			"server schema compatibility.\n\n" +
			"Use --migrate to automatically upgrade basic version: 1 .gitslice/config.yaml files (owners,\n" +
			"merge, cache, hooks, agent, schemas) to version: 2 in place before validating.\n\n" +
			"Use --target=both (default) to check both the local CLI schema and the connected server,\n" +
			"--target=local (or --offline/--local) for offline checks, or --target=server to require\n" +
			"server-side validation. Use --severity=warn to report issues as warnings and exit 0.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			effectiveTarget := target
			if offline || local {
				if cmd.Flags().Changed("target") && strings.ToLower(strings.TrimSpace(target)) != "local" {
					return clibase.UserError("invalid_argument", fmt.Sprintf("cannot combine --offline/--local with --target=%s", target), "Use either --target=local or drop --offline/--local.")
				}
				effectiveTarget = "local"
			}
			return runConfigValidate(app, deps, cmd.Context(), *opts, ConfigValidateParams{
				Targets:      args,
				Severity:     severity,
				Target:       effectiveTarget,
				StrictServer: strictServer,
				Kind:         kind,
				Migrate:      migrate,
			})
		},
	}
	cmd.Flags().StringVar(&severity, "severity", "error", "issue severity: error (exit non-zero) or warn (advisory, exit 0)")
	cmd.Flags().StringVar(&target, "target", "both", "validation target: both, server, or local")
	cmd.Flags().BoolVar(&offline, "offline", false, "validate locally only (alias for --target=local)")
	cmd.Flags().BoolVar(&local, "local", false, "validate locally only (alias for --target=local)")
	cmd.Flags().BoolVar(&strictServer, "strict-server", false, "fail if the connected server cannot verify compatibility")
	cmd.Flags().StringVar(&kind, "kind", "", "limit validation to one kind or section: config, workflow, template, slice, checks, owners, merge, cache, hooks, agent, or schemas")
	cmd.Flags().BoolVar(&migrate, "migrate", false, "automatically upgrade basic version: 1 .gitslice/config.yaml files to version: 2 in place")
	clibase.WithSchemaOutput[ConfigValidateOutput](cmd)
	return cmd
}

func runConfigValidate(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, params ConfigValidateParams) error {
	out, err := EvaluateConfigValidation(app, deps, ctx, opts, params)
	if err != nil {
		return err
	}

	if opts.JSONOutput() {
		if err := app.WriteJSONOutput(opts, out); err != nil {
			return err
		}
		if !out.Valid {
			return clibase.UserError("invalid_config", "one or more config files failed validation", "")
		}
		return nil
	}

	printConfigValidateText(app.Stdout(), app.Stderr(), opts, out)
	if !out.Valid {
		return clibase.UserError("invalid_config", "config validation failed", "Fix the errors above before submitting.")
	}
	return nil
}

func printConfigValidateText(stdout, stderr io.Writer, opts clibase.Options, out ConfigValidateOutput) {
	for _, f := range out.Files {
		var fileErrs, fileWarns int
		for _, iss := range f.Issues {
			if iss.Severity == "warning" {
				fileWarns++
			} else {
				fileErrs++
			}
		}
		mode := validationModeLabel(f.LocalValidated, f.ServerValidated)
		if !opts.Quiet {
			switch {
			case !f.Valid:
				fmt.Fprintf(stdout, "fail\t%s\t(%s, %d error(s), %s)\n", f.Path, f.Kind, fileErrs, mode)
			case fileWarns > 0:
				fmt.Fprintf(stdout, "warn\t%s\t(%s, %d %s, %d warning(s), %s)\n", f.Path, f.Kind, f.EntryCount, configEntryNoun(f.Kind, f.EntryCount), fileWarns, mode)
			default:
				fmt.Fprintf(stdout, "ok\t%s\t(%s, %d %s, %s)\n", f.Path, f.Kind, f.EntryCount, configEntryNoun(f.Kind, f.EntryCount), mode)
			}
		}
		for _, iss := range f.Issues {
			loc := iss.Path
			if iss.Line > 0 {
				loc = fmt.Sprintf("%s:%d", loc, iss.Line)
			}
			var metaParts []string
			if iss.Entry != "" {
				metaParts = append(metaParts, iss.Entry)
			}
			if iss.Source == "server" {
				metaParts = append(metaParts, "server")
			}
			meta := ""
			if len(metaParts) > 0 {
				meta = " (" + strings.Join(metaParts, ", ") + ")"
			}
			fmt.Fprintf(stderr, "%s: %s [%s]%s: %s\n", iss.Severity, loc, iss.Code, meta, iss.Message)
		}
	}
	if out.ServerWarning != "" && !opts.Quiet {
		fmt.Fprintf(stderr, "warning: %s\n", out.ServerWarning)
	}
	if !opts.Quiet && len(out.MigratedFiles) > 0 {
		for _, p := range out.MigratedFiles {
			fmt.Fprintf(stdout, "migrated\t%s\t(version: 1 -> version: 2)\n", p)
		}
	}
	if !opts.Quiet {
		fmt.Fprintf(stdout, "validated %d file(s): %d error(s), %d warning(s)\n", len(out.Files), out.ErrorCount, out.WarningCount)
	}
}

func validationModeLabel(localOK, serverOK bool) string {
	switch {
	case localOK && serverOK:
		return "local + server"
	case serverOK:
		return "server"
	default:
		return "local"
	}
}

func configEntryNoun(kind string, count int32) string {
	switch kind {
	case "workflow":
		if count == 1 {
			return "workflow"
		}
		return "workflows"
	case "checks":
		if count == 1 {
			return "check"
		}
		return "checks"
	case "owners", "merge":
		if count == 1 {
			return "rule"
		}
		return "rules"
	case "template":
		if count == 1 {
			return "template"
		}
		return "templates"
	default:
		if count == 1 {
			return "entry"
		}
		return "entries"
	}
}

// EvaluateConfigValidation discovers and validates v2 .gitslice/ config files
// locally and/or against the connected server. Shared by `gs validate` and
// `gs workflow validate`.
func EvaluateConfigValidation(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, params ConfigValidateParams) (ConfigValidateOutput, error) {
	sevName, protoSev, err := parseValidateSeverity(params.Severity)
	if err != nil {
		return ConfigValidateOutput{}, err
	}
	targetName, err := parseValidateTarget(params.Target)
	if err != nil {
		return ConfigValidateOutput{}, err
	}
	kindFilter, sectionFilter, templateOnly, schemasOnly, err := parseValidateKind(params.Kind)
	if err != nil {
		return ConfigValidateOutput{}, err
	}

	var discovered []discoveredConfigFile
	if !schemasOnly {
		discovered, err = discoverConfigFiles(app.Cwd(), params.Targets, kindFilter, sectionFilter, templateOnly, params.WorkflowMode)
		if err != nil {
			if clibase.IsUserErrorCode(err, "no_config_files") && !templateOnly && kindFilter == configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED && sectionFilter == "" && !params.WorkflowMode {
				if schemaResults, serr := ValidateWorkspaceFileSchemas(app.Cwd()); serr == nil && len(schemaResults) > 0 {
					err = nil
				}
			}
			if err != nil {
				return ConfigValidateOutput{}, err
			}
		}
	}

	inputs := make([]*configv2.ConfigFileInput, 0, len(discovered))
	absByDisplay := make(map[string]string, len(discovered))
	templateByDisplay := make(map[string]bool, len(discovered))
	var migratedFiles []string
	for _, f := range discovered {
		raw, readErr := os.ReadFile(f.absPath)
		if readErr != nil {
			return ConfigValidateOutput{}, clibase.UserError("file_not_found", fmt.Sprintf("cannot read %s: %v", f.displayPath, readErr), "")
		}
		if params.Migrate && f.kind == configv2.ConfigKind_CONFIG_KIND_CONFIG {
			if upgraded, changed, mErr := gitslicecfg.MigrateBasicConfigV1ToV2(raw); mErr == nil && changed {
				perm := os.FileMode(0o644)
				if st, stErr := os.Stat(f.absPath); stErr == nil {
					perm = st.Mode().Perm()
				}
				if wErr := os.WriteFile(f.absPath, upgraded, perm); wErr != nil {
					return ConfigValidateOutput{}, clibase.UserError("io_error", fmt.Sprintf("cannot write migrated %s: %v", f.displayPath, wErr), "")
				}
				raw = upgraded
				migratedFiles = append(migratedFiles, f.displayPath)
			}
		}
		inputs = append(inputs, &configv2.ConfigFileInput{
			Path:    f.displayPath,
			Kind:    f.kind,
			Content: raw,
		})
		absByDisplay[f.displayPath] = f.absPath
		if f.template {
			templateByDisplay[f.displayPath] = true
		}
	}

	runLocal := targetName == "local" || targetName == "both"
	runServer := targetName == "server" || targetName == "both"

	fileResults := make([]*ConfigValidateFileOutput, len(inputs))
	byPath := make(map[string]*ConfigValidateFileOutput, len(inputs))
	for i, in := range inputs {
		k := in.GetKind()
		if k == configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED {
			if detected, ok := configvalidate.KindFromPath(in.GetPath()); ok {
				k = detected
			}
		}
		kindLabel := configvalidate.KindName(k)
		if templateByDisplay[in.GetPath()] || k == configv2.ConfigKind_CONFIG_KIND_TEMPLATE ||
			(k == configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED && configvalidate.DetectStandaloneTemplate(in.GetPath(), in.GetContent())) {
			kindLabel = "template"
			templateByDisplay[in.GetPath()] = true
		}
		f := &ConfigValidateFileOutput{
			Path:  in.GetPath(),
			Kind:  kindLabel,
			Valid: true,
		}
		fileResults[i] = f
		byPath[in.GetPath()] = f
	}

	schemaVersion := configvalidate.SchemaVersion
	if runLocal {
		var standardInputs []*configv2.ConfigFileInput
		for _, in := range inputs {
			if templateByDisplay[in.GetPath()] {
				lr := configvalidate.ValidateTemplateFile(in.GetPath(), in.GetContent(), configvalidate.Options{
					Severity:      protoSev,
					IncludeParsed: true,
				})
				checkLocalWorkflowScripts(absByDisplay[lr.GetPath()], lr, protoSev)
				f := byPath[lr.GetPath()]
				if f != nil {
					f.Kind = "template"
					f.LocalValidated = true
					f.EntryCount = lr.GetEntryCount()
					f.Entries = append([]string(nil), lr.GetEntries()...)
					for _, iss := range lr.GetIssues() {
						f.Issues = append(f.Issues, protoIssueToOutput(iss, "local"))
					}
				}
				continue
			}
			standardInputs = append(standardInputs, in)
		}
		if len(standardInputs) > 0 {
			localResp := configvalidate.ValidateFiles(standardInputs, configvalidate.Options{
				Severity:      protoSev,
				IncludeParsed: true,
			})
			if localResp.GetSchemaVersion() != "" {
				schemaVersion = localResp.GetSchemaVersion()
			}
			for _, lr := range localResp.GetFiles() {
				checkLocalWorkflowScripts(absByDisplay[lr.GetPath()], lr, protoSev)
				f := byPath[lr.GetPath()]
				if f == nil {
					continue
				}
				f.Kind = configvalidate.KindName(lr.GetKind())
				f.LocalValidated = true
				f.EntryCount = lr.GetEntryCount()
				f.Entries = append([]string(nil), lr.GetEntries()...)
				for _, iss := range lr.GetIssues() {
					f.Issues = append(f.Issues, protoIssueToOutput(iss, "local"))
				}
			}
		}
	}

	var topServerWarning string
	var serverValidatedAny bool
	if runServer && len(inputs) > 0 {
		cfg, cfgErr := app.ReadUserConfig()
		if cfgErr != nil || strings.TrimSpace(cfg.Token) == "" || strings.TrimSpace(cfg.ServerAddr) == "" {
			if targetName == "server" {
				if cfgErr != nil {
					return ConfigValidateOutput{}, cfgErr
				}
				return ConfigValidateOutput{}, clibase.UserError("not_logged_in", "not logged in; cannot run server validation", "Run gs auth login or use --target=local.")
			}
			if !params.WorkflowMode {
				topServerWarning = "not logged in; skipped server schema validation"
				if params.StrictServer {
					return ConfigValidateOutput{}, clibase.UserError("server_validation_unavailable", topServerWarning, "Run gs auth login or drop --strict-server.")
				}
			} else if params.StrictServer {
				return ConfigValidateOutput{}, clibase.UserError("server_validation_unavailable", "not logged in; cannot verify compatibility with server", "Run gs auth login or drop --strict-server.")
			}
		} else {
			baseURL := deps.serverHTTPBaseURL(cfg.ServerAddr, opts.Insecure || deps.Insecure)
			httpClient := &http.Client{Timeout: 15 * time.Second}
			wsCfg, _ := app.ReadWorkspaceConfig()
			srvOut, srvErr := validateConfigsOnServer(ctx, httpClient, baseURL, cfg.Token, wsCfg.Account, wsCfg.RootPrefix, inputs, protoSev)
			if srvErr != nil {
				if targetName == "server" {
					return ConfigValidateOutput{}, clibase.UserError("server_validation_failed", srvErr.Error(), "Check server connectivity or use --target=local.")
				}
				topServerWarning = srvErr.Error()
				for _, f := range fileResults {
					f.ServerWarning = topServerWarning
				}
				if params.StrictServer {
					return ConfigValidateOutput{}, clibase.UserError("server_validation_failed", topServerWarning, "Check server connectivity or drop --strict-server.")
				}
			} else {
				if srvOut.warning != "" {
					topServerWarning = srvOut.warning
				}
				if srvOut.resp != nil && srvOut.resp.GetSchemaVersion() != "" && !runLocal {
					schemaVersion = srvOut.resp.GetSchemaVersion()
				}
				if srvOut.resp != nil {
					for _, sr := range srvOut.resp.GetFiles() {
						f := byPath[sr.GetPath()]
						if f == nil {
							continue
						}
						if srvOut.validatedPaths[sr.GetPath()] {
							f.ServerValidated = true
							serverValidatedAny = true
						}
						if !f.LocalValidated {
							f.Kind = configvalidate.KindName(sr.GetKind())
							f.EntryCount = sr.GetEntryCount()
							f.Entries = append([]string(nil), sr.GetEntries()...)
						}
						for _, iss := range sr.GetIssues() {
							srvIssue := protoIssueToOutput(iss, "server")
							if protoSev == configv2.ValidationSeverity_VALIDATION_SEVERITY_WARNING {
								srvIssue.Severity = "warning"
							}
							mergeFileIssue(f, srvIssue)
						}
					}
				}
				if topServerWarning != "" {
					for _, f := range fileResults {
						if !f.ServerValidated {
							f.ServerWarning = topServerWarning
						}
					}
					if targetName == "server" {
						for _, f := range fileResults {
							if !f.ServerValidated {
								return ConfigValidateOutput{}, clibase.UserError("server_validation_unavailable", topServerWarning, "Deploy an updated server supporting /v1/config/validate or use --target=local.")
							}
						}
					}
					if params.StrictServer {
						for _, f := range fileResults {
							if !f.ServerValidated {
								return ConfigValidateOutput{}, clibase.UserError("server_validation_unavailable", topServerWarning, "Deploy an updated server supporting /v1/config/validate or drop --strict-server.")
							}
						}
					}
				}
			}
		}
	}

	if runLocal && !params.WorkflowMode && (strings.TrimSpace(params.Kind) == "" || schemasOnly || kindFilter == configv2.ConfigKind_CONFIG_KIND_CONFIG) {
		if schemaResults, serr := ValidateWorkspaceFileSchemas(app.Cwd()); serr == nil {
			for i := range schemaResults {
				sr := schemaResults[i]
				if protoSev == configv2.ValidationSeverity_VALIDATION_SEVERITY_WARNING {
					for j := range sr.Issues {
						sr.Issues[j].Severity = "warning"
					}
				}
				if existing := byPath[sr.Path]; existing != nil {
					for _, iss := range sr.Issues {
						if iss.Code == "schema_config_invalid" && len(existing.Issues) > 0 {
							continue
						}
						mergeFileIssue(existing, iss)
					}
					continue
				}
				if kindFilter == configv2.ConfigKind_CONFIG_KIND_CONFIG && sr.Kind != "config" {
					continue
				}
				fileResults = append(fileResults, &sr)
				byPath[sr.Path] = &sr
			}
		}
		if schemasOnly && len(fileResults) == 0 {
			return ConfigValidateOutput{}, clibase.UserError("no_config_files", "no file schema rules found in .gitslice/config.yaml", "Add a schemas: section to .gitslice/config.yaml.")
		}
	}

	out := ConfigValidateOutput{
		Valid:           true,
		SchemaVersion:   schemaVersion,
		Target:          targetName,
		Severity:        sevName,
		LocalValidated:  runLocal,
		ServerValidated: serverValidatedAny,
		ServerWarning:   topServerWarning,
		MigratedFiles:   migratedFiles,
		Files:           make([]ConfigValidateFileOutput, 0, len(fileResults)),
	}

	for _, f := range fileResults {
		f.Valid = true
		for _, iss := range f.Issues {
			out.Issues = append(out.Issues, iss)
			if iss.Severity == "warning" {
				out.WarningCount++
			} else {
				out.ErrorCount++
				f.Valid = false
			}
		}
		if !f.Valid {
			out.Valid = false
		}
		out.Files = append(out.Files, *f)
	}
	return out, nil
}

func parseValidateSeverity(raw string) (string, configv2.ValidationSeverity, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "error":
		return "error", configv2.ValidationSeverity_VALIDATION_SEVERITY_ERROR, nil
	case "warn", "warning":
		return "warn", configv2.ValidationSeverity_VALIDATION_SEVERITY_WARNING, nil
	default:
		return "", configv2.ValidationSeverity_VALIDATION_SEVERITY_UNSPECIFIED, clibase.UserError("invalid_argument", fmt.Sprintf("invalid --severity %q", raw), "Use error or warn.")
	}
}

func parseValidateTarget(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "both":
		return "both", nil
	case "local":
		return "local", nil
	case "server":
		return "server", nil
	default:
		return "", clibase.UserError("invalid_argument", fmt.Sprintf("invalid --target %q", raw), "Use both, server, or local.")
	}
}

func parseValidateKind(raw string) (kind configv2.ConfigKind, section string, templateOnly bool, schemasOnly bool, err error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, "", false, false, nil
	case "config":
		return configv2.ConfigKind_CONFIG_KIND_CONFIG, "", false, false, nil
	case "workflow", "workflows":
		return configv2.ConfigKind_CONFIG_KIND_WORKFLOW, "workflows", false, false, nil
	case "slice", "slices":
		return configv2.ConfigKind_CONFIG_KIND_SLICE, "", false, false, nil
	case "template", "templates":
		return configv2.ConfigKind_CONFIG_KIND_TEMPLATE, "", true, false, nil
	case "schemas", "schema":
		return configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, "", false, true, nil
	case "checks", "check":
		return configv2.ConfigKind_CONFIG_KIND_CONFIG, "checks", false, false, nil
	case "owners", "owner":
		return configv2.ConfigKind_CONFIG_KIND_CONFIG, "owners", false, false, nil
	case "merge":
		return configv2.ConfigKind_CONFIG_KIND_CONFIG, "merge", false, false, nil
	case "cache":
		return configv2.ConfigKind_CONFIG_KIND_CONFIG, "cache", false, false, nil
	case "hooks", "hook":
		return configv2.ConfigKind_CONFIG_KIND_CONFIG, "hooks", false, false, nil
	case "agent":
		return configv2.ConfigKind_CONFIG_KIND_CONFIG, "agent", false, false, nil
	default:
		return configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, "", false, false, clibase.UserError("invalid_argument", fmt.Sprintf("invalid --kind %q", raw), "Use config, workflow, template, slice, checks, owners, merge, cache, hooks, agent, or schemas.")
	}
}

func unifiedConfigMatchesSection(absPath, section string) bool {
	if section == "" {
		return true
	}
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return false
	}
	env, err := gitslicecfg.ParseUnifiedEnvelope(raw)
	if err != nil {
		// Include broken config.yaml so syntax/version errors are surfaced rather than hidden.
		return true
	}
	switch section {
	case "owners":
		return env.Owners != nil
	case "merge":
		return env.Merge != nil
	case "cache":
		return env.Cache != nil
	case "hooks":
		return env.Hooks != nil
	case "agent":
		return env.Agent != nil
	case "checks", "workflows":
		return env.Defaults != nil || env.Services != nil || env.Checks != nil
	default:
		return false
	}
}

func discoverConfigFiles(cwd string, targets []string, kindFilter configv2.ConfigKind, sectionFilter string, templateOnly, workflowMode bool) ([]discoveredConfigFile, error) {
	seen := map[string]bool{}
	var found []discoveredConfigFile

	addFile := func(absPath string, kind configv2.ConfigKind, isTemplate bool) {
		cleaned := filepath.Clean(absPath)
		if seen[cleaned] {
			return
		}
		seen[cleaned] = true
		display := filepath.ToSlash(cleaned)
		if rel, err := filepath.Rel(cwd, cleaned); err == nil && rel != "" && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			display = filepath.ToSlash(rel)
		}
		found = append(found, discoveredConfigFile{
			absPath:     cleaned,
			displayPath: display,
			kind:        kind,
			template:    isTemplate,
		})
	}

	walkDir := func(root string) error {
		return filepath.WalkDir(root, func(walkPath string, d fs.DirEntry, werr error) error {
			if werr != nil {
				return werr
			}
			if d.IsDir() {
				switch d.Name() {
				case ".git", ".gs", "node_modules", ".tmp":
					return filepath.SkipDir
				}
				if templateOnly && d.Name() == ".gitslice" {
					return filepath.SkipDir
				}
				return nil
			}
			if templateOnly {
				ext := strings.ToLower(filepath.Ext(walkPath))
				if ext != ".yaml" && ext != ".yml" {
					return nil
				}
				data, rerr := os.ReadFile(walkPath)
				if rerr != nil || !configvalidate.DetectStandaloneTemplate(walkPath, data) {
					return nil
				}
				addFile(walkPath, configv2.ConfigKind_CONFIG_KIND_TEMPLATE, true)
				return nil
			}
			k, ok := configvalidate.KindFromPath(walkPath)
			if !ok {
				if kindFilter == configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED && !workflowMode &&
					(configvalidate.IsLegacyStandaloneConfigPath(walkPath) || configvalidate.IsLegacyAutomationsPath(walkPath)) {
					addFile(walkPath, configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false)
				} else if workflowMode && configvalidate.IsLegacyAutomationsPath(walkPath) {
					addFile(walkPath, configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, false)
				}
				return nil
			}
			if kindFilter != configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED {
				if k == kindFilter {
					if k == configv2.ConfigKind_CONFIG_KIND_CONFIG && sectionFilter != "" && !unifiedConfigMatchesSection(walkPath, sectionFilter) {
						return nil
					}
					addFile(walkPath, k, false)
					return nil
				}
				if kindFilter == configv2.ConfigKind_CONFIG_KIND_WORKFLOW && k == configv2.ConfigKind_CONFIG_KIND_CONFIG && unifiedConfigMatchesSection(walkPath, "workflows") {
					addFile(walkPath, k, false)
				}
				return nil
			}
			addFile(walkPath, k, false)
			return nil
		})
	}

	if len(targets) > 0 {
		for _, t := range targets {
			p := t
			if !filepath.IsAbs(p) {
				p = filepath.Join(cwd, p)
			}
			info, err := os.Stat(p)
			if err != nil {
				return nil, clibase.UserError("file_not_found", fmt.Sprintf("cannot read %s: %v", t, err), "")
			}
			if info.IsDir() {
				if err := walkDir(p); err != nil {
					return nil, err
				}
				continue
			}
			if templateOnly {
				addFile(p, configv2.ConfigKind_CONFIG_KIND_TEMPLATE, true)
				continue
			}
			detected, ok := configvalidate.KindFromPath(p)
			if kindFilter != configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED {
				if ok && detected == configv2.ConfigKind_CONFIG_KIND_CONFIG {
					addFile(p, detected, false)
					continue
				}
				if ok && detected != kindFilter {
					continue
				}
				addFile(p, kindFilter, false)
			} else {
				addFile(p, detected, false)
			}
		}
	} else {
		_ = walkDir(cwd)
		if len(found) == 0 {
			if root, err := workspace.FindRoot(cwd); err == nil && filepath.Clean(root) != filepath.Clean(cwd) {
				_ = walkDir(root)
			}
		}
	}

	if len(found) == 0 {
		if workflowMode {
			return nil, clibase.UserError("no_workflow_files", "no .gitslice/config.yaml or .gitslice/workflows/*.yaml files found", "Pass a path to .gitslice/config.yaml, .gitslice/workflows/*.yaml, or a folder containing one.")
		}
		if templateOnly {
			return nil, clibase.UserError("no_config_files", "no standalone workflow template YAML files found", "Pass a template file path or directory (for example: gs validate --kind template templates/).")
		}
		if sectionFilter != "" {
			return nil, clibase.UserError("no_config_files", fmt.Sprintf("no .gitslice/config.yaml (%s section) or workflow files found", sectionFilter), "Pass an explicit path or directory containing .gitslice/config.yaml or .gitslice/workflows/*.yaml.")
		}
		if kindFilter != configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED {
			return nil, clibase.UserError("no_config_files", fmt.Sprintf("no %s configuration files found", configvalidate.KindName(kindFilter)), "Pass an explicit path or directory containing .gitslice/config.yaml.")
		}
		return nil, clibase.UserError("no_config_files", "no .gitslice/ configuration files found", "Pass an explicit path or directory containing .gitslice/config.yaml, .gitslice/workflows/*.yaml, or .gitslice/slices/<slice>.yaml.")
	}

	sort.Slice(found, func(i, j int) bool {
		if found[i].displayPath != found[j].displayPath {
			return found[i].displayPath < found[j].displayPath
		}
		return found[i].absPath < found[j].absPath
	})
	return found, nil
}

func checkLocalWorkflowScripts(absPath string, res *configv2.FileValidationResult, sev configv2.ValidationSeverity) {
	if absPath == "" || res == nil {
		return
	}
	scriptBaseDir := filepath.Dir(absPath)
	slashPath := filepath.ToSlash(absPath)
	if gitslicecfg.IsWorkflowPath(slashPath) {
		scriptBaseDir = filepath.Dir(scriptBaseDir)
	}

	issueKind := res.GetKind()
	if issueKind == configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED {
		issueKind = configv2.ConfigKind_CONFIG_KIND_WORKFLOW
	}

	checkScript := func(entry, prefix, rel string) {
		rel = strings.TrimSpace(rel)
		if rel == "" {
			return
		}
		cleaned := path.Clean(strings.TrimPrefix(rel, "./"))
		if strings.HasPrefix(rel, "/") || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
			return
		}
		onDisk := filepath.Join(scriptBaseDir, filepath.FromSlash(cleaned))
		if _, err := os.Stat(onDisk); err != nil {
			res.Issues = append(res.Issues, &configv2.ValidationIssue{
				Path:     res.GetPath(),
				Kind:     issueKind,
				Entry:    entry,
				Code:     "missing_script",
				Severity: sev,
				Message:  fmt.Sprintf("%s: script %s not found at %s", prefix, rel, onDisk),
			})
			if sev == configv2.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
				res.Valid = false
			}
		}
	}

	folderDir := filepath.Dir(scriptBaseDir)
	checkBuild := func(entry, prefix string, b *configv2.BuildSpec) {
		if b == nil {
			return
		}
		ctxRel := strings.TrimSpace(b.GetContext())
		if ctxRel == "" {
			ctxRel = "."
		}
		if strings.HasPrefix(ctxRel, "/") {
			return
		}
		cleanedCtx := path.Clean(strings.TrimPrefix(ctxRel, "./"))
		if cleanedCtx == ".." || strings.HasPrefix(cleanedCtx, "../") {
			return
		}
		ctxPath := folderDir
		if cleanedCtx != "." {
			ctxPath = filepath.Join(folderDir, filepath.FromSlash(cleanedCtx))
		}
		info, err := os.Stat(ctxPath)
		if err != nil || !info.IsDir() {
			res.Issues = append(res.Issues, &configv2.ValidationIssue{
				Path:     res.GetPath(),
				Kind:     issueKind,
				Entry:    entry,
				Code:     "missing_build_context",
				Severity: sev,
				Message:  fmt.Sprintf("%s: build.context %q not found as a directory at %s", prefix, ctxRel, ctxPath),
			})
			if sev == configv2.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
				res.Valid = false
			}
			return
		}

		dfRel := strings.TrimSpace(b.GetDockerfile())
		if dfRel == "" {
			return
		}
		if strings.HasPrefix(dfRel, "/") {
			return
		}
		cleanedDF := path.Clean(strings.TrimPrefix(dfRel, "./"))
		if cleanedDF == "." || cleanedDF == ".." || strings.HasPrefix(cleanedDF, "../") {
			return
		}
		dfPath := filepath.Join(ctxPath, filepath.FromSlash(cleanedDF))
		if dfInfo, dfErr := os.Stat(dfPath); dfErr != nil || dfInfo.IsDir() {
			msg := fmt.Sprintf("%s: build.dockerfile %q not found at %s (resolved relative to build.context %q)", prefix, dfRel, dfPath, ctxRel)
			if cleanedCtx != "." {
				altPath := filepath.Join(folderDir, filepath.FromSlash(cleanedDF))
				if altInfo, altErr := os.Stat(altPath); altErr == nil && !altInfo.IsDir() {
					if relFromCtx, relErr := filepath.Rel(ctxPath, altPath); relErr == nil && !strings.HasPrefix(relFromCtx, "..") {
						msg = fmt.Sprintf("%s: build.dockerfile %q not found at %s (dockerfile is resolved relative to build.context %q; found at %s — use dockerfile: %q)", prefix, dfRel, dfPath, ctxRel, altPath, filepath.ToSlash(relFromCtx))
					} else {
						msg = fmt.Sprintf("%s: build.dockerfile %q not found at %s (dockerfile is resolved relative to build.context %q; found at %s — move it under build.context or set build.context: \".\")", prefix, dfRel, dfPath, ctxRel, altPath)
					}
				}
			}
			res.Issues = append(res.Issues, &configv2.ValidationIssue{
				Path:     res.GetPath(),
				Kind:     issueKind,
				Entry:    entry,
				Code:     "missing_dockerfile",
				Severity: sev,
				Message:  msg,
			})
			if sev == configv2.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
				res.Valid = false
			}
		}
	}

	checkExecBody := func(entry, prefix string, body *configv2.ExecutionBody) {
		if body == nil {
			return
		}
		if w := body.GetWorker(); w != nil && w.GetEntry() != "" {
			checkScript(entry, prefix, w.GetEntry())
		}
		if b := body.GetBash(); b != nil {
			if b.GetScript() != "" {
				checkScript(entry, prefix, b.GetScript())
			}
			if b.GetContainer() != nil && b.GetContainer().GetBuild() != nil {
				checkBuild(entry, prefix, b.GetContainer().GetBuild())
			}
		}
		if ag := body.GetAgent(); ag != nil && ag.GetPromptFile() != "" {
			rel := strings.TrimSpace(ag.GetPromptFile())
			cleaned := path.Clean(strings.TrimPrefix(rel, "./"))
			if !strings.HasPrefix(rel, "/") && cleaned != "." && cleaned != ".." && !strings.HasPrefix(cleaned, "../") {
				onFolder := filepath.Join(folderDir, filepath.FromSlash(cleaned))
				onGitslice := filepath.Join(scriptBaseDir, filepath.FromSlash(cleaned))
				if _, err := os.Stat(onFolder); err != nil {
					if _, err2 := os.Stat(onGitslice); err2 != nil {
						res.Issues = append(res.Issues, &configv2.ValidationIssue{
							Path:     res.GetPath(),
							Kind:     issueKind,
							Entry:    entry,
							Code:     "missing_script",
							Severity: sev,
							Message:  fmt.Sprintf("%s: prompt_file %s not found at %s", prefix, rel, onFolder),
						})
						if sev == configv2.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
							res.Valid = false
						}
					}
				}
			}
		}
	}

	if wf := res.GetWorkflow(); wf != nil {
		entry := wf.GetName()
		if entry == "" {
			entry = strings.TrimSuffix(strings.TrimSuffix(filepath.Base(absPath), ".yaml"), ".yml")
		}
		prefix := "workflow " + entry
		checkExecBody(entry, prefix, wf.GetExecution())
		for _, step := range wf.GetSteps() {
			if step == nil {
				continue
			}
			stepPrefix := fmt.Sprintf("%s: step %s", prefix, step.GetId())
			checkExecBody(entry, stepPrefix, step.GetExecution())
		}
	}
	if tmpl := res.GetTemplate(); tmpl != nil {
		entry := clibase.FirstNonEmpty(tmpl.GetName(), "template")
		checkExecBody(entry, "template "+entry, tmpl.GetExecution())
	}
	if cfg := res.GetConfig(); cfg != nil {
		if def := cfg.GetDefaults(); def != nil && def.GetContainer() != nil && def.GetContainer().GetBuild() != nil {
			checkBuild("defaults", "defaults", def.GetContainer().GetBuild())
		}
		checks := cfg.GetChecks()
		if len(checks) > 0 {
			names := make([]string, 0, len(checks))
			for name := range checks {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				chk := checks[name]
				if chk == nil {
					continue
				}
				prefix := "check " + name
				if chk.GetScript() != "" {
					checkScript(name, prefix, chk.GetScript())
				}
				if chk.GetContainer() != nil && chk.GetContainer().GetBuild() != nil {
					checkBuild(name, prefix, chk.GetContainer().GetBuild())
				}
			}
		}
	}
}

type serverValidateResult struct {
	resp           *configv2.ValidateConfigResponse
	validatedPaths map[string]bool
	warning        string
}

type serverSingleFileValidateReq struct {
	Account string `json:"account,omitempty"`
	Folder  string `json:"folder,omitempty"`
	Path    string `json:"path"`
	Content string `json:"content"`
}

type serverSingleFileValidateResp struct {
	Valid  bool `json:"valid"`
	Issues []struct {
		File    string `json:"file"`
		Name    string `json:"name,omitempty"`
		Code    string `json:"code,omitempty"`
		Message string `json:"message"`
	} `json:"issues"`
}

func validateConfigsOnServer(
	ctx context.Context,
	client *http.Client,
	baseURL, token, account, rootPrefix string,
	inputs []*configv2.ConfigFileInput,
	severity configv2.ValidationSeverity,
) (*serverValidateResult, error) {
	out := &configv2.ValidateConfigResponse{
		Valid:         true,
		SchemaVersion: configvalidate.SchemaVersion,
	}
	validated := make(map[string]bool, len(inputs))
	var warnMsg string

	for _, in := range inputs {
		k := in.GetKind()
		if k == configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED {
			if detected, ok := configvalidate.KindFromPath(in.GetPath()); ok {
				k = detected
			} else if configvalidate.DetectStandaloneTemplate(in.GetPath(), in.GetContent()) {
				k = configv2.ConfigKind_CONFIG_KIND_TEMPLATE
			}
		}
		fileRes := &configv2.FileValidationResult{
			Path:  in.GetPath(),
			Kind:  k,
			Valid: true,
		}
		// Server /v1/config/validate validates v2 config.yaml, workflows/*.yaml, and kind: template files.
		if k == configv2.ConfigKind_CONFIG_KIND_SLICE {
			out.Files = append(out.Files, fileRes)
			continue
		}

		reqFolder := serverFolderForPath(account, rootPrefix, in.GetPath())
		reqBody := serverSingleFileValidateReq{
			Account: strings.TrimSpace(account),
			Folder:  reqFolder,
			Path:    in.GetPath(),
			Content: string(in.GetContent()),
		}
		payload, err := json.Marshal(reqBody)
		if err != nil {
			return nil, fmt.Errorf("encode config validation request: %w", err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/config/validate", bytes.NewReader(payload))
		if err != nil {
			return nil, fmt.Errorf("build config validation request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("could not reach %s for server schema check (%v)", baseURL, err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		_ = resp.Body.Close()

		if resp.StatusCode == http.StatusNotFound {
			warnMsg = fmt.Sprintf("connected server (%s) does not support /v1/config/validate; deploy an updated server", baseURL)
			out.Files = append(out.Files, fileRes)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			msg := strings.TrimSpace(string(body))
			if len(msg) > 2048 {
				msg = msg[:2048]
			}
			return nil, fmt.Errorf("server schema check HTTP %d: %s", resp.StatusCode, msg)
		}
		if readErr != nil {
			return nil, fmt.Errorf("read server validation response: %w", readErr)
		}

		var parsed serverSingleFileValidateResp
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("decode server validation response: %w", err)
		}
		validated[in.GetPath()] = true
		for _, rawIss := range parsed.Issues {
			code := strings.TrimSpace(rawIss.Code)
			if code == "" {
				code = classifyServerErrorCode(rawIss.Message)
			}
			iss := &configv2.ValidationIssue{
				Path:     in.GetPath(),
				Kind:     k,
				Entry:    rawIss.Name,
				Code:     code,
				Severity: severity,
				Message:  rawIss.Message,
				Line:     extractYAMLLine(rawIss.Message),
			}
			fileRes.Issues = append(fileRes.Issues, iss)
			out.Issues = append(out.Issues, iss)
			if severity == configv2.ValidationSeverity_VALIDATION_SEVERITY_WARNING {
				out.WarningCount++
			} else {
				fileRes.Valid = false
				out.Valid = false
				out.ErrorCount++
			}
		}
		out.Files = append(out.Files, fileRes)
	}

	return &serverValidateResult{
		resp:           out,
		validatedPaths: validated,
		warning:        warnMsg,
	}, nil
}

func serverFolderForPath(account, rootPrefix, displayPath string) string {
	slash := path.Clean("/" + strings.TrimPrefix(filepath.ToSlash(displayPath), "/"))
	dir := path.Dir(slash)
	if strings.HasSuffix(dir, "/.gitslice/workflows") {
		dir = path.Dir(path.Dir(dir))
	} else if strings.HasSuffix(dir, "/.gitslice") {
		dir = path.Dir(dir)
	}
	base := strings.TrimRight(strings.TrimSpace(rootPrefix), "/")
	if base != "" {
		if dir == "/" || dir == "." {
			return base
		}
		return path.Clean(base + "/" + strings.TrimPrefix(dir, "/"))
	}
	if strings.TrimSpace(account) != "" {
		acctPrefix := "/" + strings.Trim(strings.TrimSpace(account), "/")
		if dir == "/" || dir == "." {
			return acctPrefix
		}
		if strings.HasPrefix(dir, acctPrefix+"/") || dir == acctPrefix {
			return dir
		}
		return path.Clean(acctPrefix + "/" + strings.TrimPrefix(dir, "/"))
	}
	return ""
}

func protoIssueToOutput(iss *configv2.ValidationIssue, source string) ConfigValidateIssueOutput {
	sev := "error"
	if iss.GetSeverity() == configv2.ValidationSeverity_VALIDATION_SEVERITY_WARNING {
		sev = "warning"
	}
	return ConfigValidateIssueOutput{
		Path:     iss.GetPath(),
		Kind:     configvalidate.KindName(iss.GetKind()),
		Entry:    iss.GetEntry(),
		Code:     iss.GetCode(),
		Severity: sev,
		Message:  iss.GetMessage(),
		Line:     iss.GetLine(),
		Source:   source,
	}
}

func mergeFileIssue(f *ConfigValidateFileOutput, incoming ConfigValidateIssueOutput) {
	for i := range f.Issues {
		existing := &f.Issues[i]
		if existing.Entry == incoming.Entry &&
			existing.Code == incoming.Code &&
			existing.Line == incoming.Line &&
			existing.Message == incoming.Message {
			if existing.Source == "local" && incoming.Source == "server" {
				existing.Source = "local+server"
			}
			return
		}
	}
	f.Issues = append(f.Issues, incoming)
}

var (
	serverUnknownFieldRe = regexp.MustCompile(`field .+ not found in type `)
	serverLineRe         = regexp.MustCompile(`\bline (\d+):`)
)

func classifyServerErrorCode(msg string) string {
	if serverUnknownFieldRe.MatchString(msg) {
		return configvalidate.CodeUnknownField
	}
	if strings.Contains(strings.ToLower(msg), "yaml:") {
		return configvalidate.CodeSyntaxError
	}
	return configvalidate.CodeSchemaError
}

func extractYAMLLine(msg string) int32 {
	m := serverLineRe.FindStringSubmatch(msg)
	if len(m) != 2 {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n <= 0 {
		return 0
	}
	return int32(n)
}

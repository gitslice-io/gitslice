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
	configv1 "gitslice.io/gitslice/proto/config/v1"
	"google.golang.org/protobuf/encoding/protojson"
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
	Files           []ConfigValidateFileOutput  `json:"files"`
	Issues          []ConfigValidateIssueOutput `json:"issues,omitempty"`
}

// ConfigValidateParams configures a config validation run.
type ConfigValidateParams struct {
	Targets              []string
	Severity             string
	Target               string
	StrictServer         bool
	Kind                 string
	LegacyAutomationMode bool
}

type discoveredConfigFile struct {
	absPath     string
	displayPath string
	kind        configv1.ConfigKind
	template    bool
}

// NewValidateCommand builds the `gs validate` command.
func NewValidateCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	var severity, target, kind string
	var offline, local, strictServer bool

	cmd := &cobra.Command{
		Use:     "validate [path...]",
		Aliases: []string{"lint"},
		Short:   "Validate .gitslice/ config files locally and against the connected server",
		Long: "Validate .gitslice/config.yaml, .gitslice/workflows/*.yaml, .gitslice/automations/*.yaml, and transitional legacy\n" +
			".gitslice/{agent,automations,cache,hooks,owners,merge,schemas}.yaml / .gitslice/slices/<slice>.yaml\n" +
			"files (default: all supported config files in the current directory or workspace) for YAML\n" +
			"syntax, canonical schema rules, local script paths, and live server schema compatibility.\n\n" +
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
			})
		},
	}
	cmd.Flags().StringVar(&severity, "severity", "error", "issue severity: error (exit non-zero) or warn (advisory, exit 0)")
	cmd.Flags().StringVar(&target, "target", "both", "validation target: both, server, or local")
	cmd.Flags().BoolVar(&offline, "offline", false, "validate locally only (alias for --target=local)")
	cmd.Flags().BoolVar(&local, "local", false, "validate locally only (alias for --target=local)")
	cmd.Flags().BoolVar(&strictServer, "strict-server", false, "fail if the connected server cannot verify compatibility")
	cmd.Flags().StringVar(&kind, "kind", "", "limit validation to one config kind: config, agent, automations, cache, hooks, owners, merge, schemas, slice, or template")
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
	case "automations":
		if count == 1 {
			return "automation"
		}
		return "automations"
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

// EvaluateConfigValidation discovers and validates .gitslice/ config files
// locally and/or against the connected server. Shared by `gs validate` and
// `gs automation validate`.
func EvaluateConfigValidation(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, params ConfigValidateParams) (ConfigValidateOutput, error) {
	sevName, protoSev, err := parseValidateSeverity(params.Severity)
	if err != nil {
		return ConfigValidateOutput{}, err
	}
	targetName, err := parseValidateTarget(params.Target)
	if err != nil {
		return ConfigValidateOutput{}, err
	}
	kindFilter, templateOnly, schemasOnly, err := parseValidateKind(params.Kind)
	if err != nil {
		return ConfigValidateOutput{}, err
	}

	var discovered []discoveredConfigFile
	if !schemasOnly {
		discovered, err = discoverConfigFiles(app.Cwd(), params.Targets, kindFilter, templateOnly, params.LegacyAutomationMode)
		if err != nil {
			// If no standard config files were found (e.g. a workspace with only legacy
			// .gitslice/schemas.yaml), check workspace file schemas before failing.
			if clibase.IsUserErrorCode(err, "no_config_files") && !templateOnly && kindFilter == configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED && !params.LegacyAutomationMode {
				if schemaResults, serr := ValidateWorkspaceFileSchemas(app.Cwd()); serr == nil && len(schemaResults) > 0 {
					err = nil
				}
			}
			if err != nil {
				return ConfigValidateOutput{}, err
			}
		}
	}

	inputs := make([]*configv1.ConfigFileInput, 0, len(discovered))
	absByDisplay := make(map[string]string, len(discovered))
	templateByDisplay := make(map[string]bool, len(discovered))
	for _, f := range discovered {
		raw, readErr := os.ReadFile(f.absPath)
		if readErr != nil {
			return ConfigValidateOutput{}, clibase.UserError("file_not_found", fmt.Sprintf("cannot read %s: %v", f.displayPath, readErr), "")
		}
		inputs = append(inputs, &configv1.ConfigFileInput{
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
		if k == configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED {
			if detected, ok := configvalidate.KindFromPath(in.GetPath()); ok {
				k = detected
			}
		}
		kindLabel := configvalidate.KindName(k)
		if templateByDisplay[in.GetPath()] || (k == configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED && configvalidate.DetectStandaloneTemplate(in.GetPath(), in.GetContent())) {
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
		var standardInputs []*configv1.ConfigFileInput
		for _, in := range inputs {
			if templateByDisplay[in.GetPath()] {
				lr := configvalidate.ValidateTemplateFile(in.GetPath(), in.GetContent(), configvalidate.Options{
					Severity:      protoSev,
					IncludeParsed: true,
				})
				checkLocalAutomationScripts(absByDisplay[lr.GetPath()], lr, protoSev)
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
				checkLocalAutomationScripts(absByDisplay[lr.GetPath()], lr, protoSev)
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
			if !params.LegacyAutomationMode {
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
			srvOut, srvErr := validateConfigsOnServer(ctx, httpClient, baseURL, cfg.Token, inputs, protoSev)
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
							if protoSev == configv1.ValidationSeverity_VALIDATION_SEVERITY_WARNING {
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
						// In --target=server mode, fail if any file could not be server-validated.
						for _, f := range fileResults {
							if !f.ServerValidated {
								return ConfigValidateOutput{}, clibase.UserError("server_validation_unavailable", topServerWarning, "Deploy an updated server supporting /config/validate or use --target=local.")
							}
						}
					}
					if params.StrictServer {
						for _, f := range fileResults {
							if !f.ServerValidated {
								return ConfigValidateOutput{}, clibase.UserError("server_validation_unavailable", topServerWarning, "Deploy an updated server supporting /config/validate or drop --strict-server.")
							}
						}
					}
				}
			}
		}
	}

	if runLocal && !params.LegacyAutomationMode && (strings.TrimSpace(params.Kind) == "" || schemasOnly || kindFilter == configv1.ConfigKind_CONFIG_KIND_CONFIG) {
		if schemaResults, serr := ValidateWorkspaceFileSchemas(app.Cwd()); serr == nil {
			for i := range schemaResults {
				sr := schemaResults[i]
				if protoSev == configv1.ValidationSeverity_VALIDATION_SEVERITY_WARNING {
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
				if kindFilter == configv1.ConfigKind_CONFIG_KIND_CONFIG && sr.Kind != "config" {
					continue
				}
				fileResults = append(fileResults, &sr)
				byPath[sr.Path] = &sr
			}
		}
		if schemasOnly && len(fileResults) == 0 {
			return ConfigValidateOutput{}, clibase.UserError("no_config_files", "no file schema rules found in .gitslice/config.yaml or .gitslice/schemas.yaml", "Add a schemas: section to .gitslice/config.yaml (or a legacy .gitslice/schemas.yaml file).")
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

func parseValidateSeverity(raw string) (string, configv1.ValidationSeverity, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "error":
		return "error", configv1.ValidationSeverity_VALIDATION_SEVERITY_ERROR, nil
	case "warn", "warning":
		return "warn", configv1.ValidationSeverity_VALIDATION_SEVERITY_WARNING, nil
	default:
		return "", configv1.ValidationSeverity_VALIDATION_SEVERITY_UNSPECIFIED, clibase.UserError("invalid_argument", fmt.Sprintf("invalid --severity %q", raw), "Use error or warn.")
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

func parseValidateKind(raw string) (kind configv1.ConfigKind, templateOnly bool, schemasOnly bool, err error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false, false, nil
	case "config":
		return configv1.ConfigKind_CONFIG_KIND_CONFIG, false, false, nil
	case "agent":
		return configv1.ConfigKind_CONFIG_KIND_AGENT, false, false, nil
	case "automations", "automation", "workflow", "workflows":
		return configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS, false, false, nil
	case "cache":
		return configv1.ConfigKind_CONFIG_KIND_CACHE, false, false, nil
	case "hooks", "hook":
		return configv1.ConfigKind_CONFIG_KIND_HOOKS, false, false, nil
	case "owners", "owner":
		return configv1.ConfigKind_CONFIG_KIND_OWNERS, false, false, nil
	case "merge":
		return configv1.ConfigKind_CONFIG_KIND_MERGE, false, false, nil
	case "slice", "slices":
		return configv1.ConfigKind_CONFIG_KIND_SLICE, false, false, nil
	case "schemas", "schema":
		return configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false, true, nil
	case "template", "templates":
		return configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, true, false, nil
	default:
		return configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false, false, clibase.UserError("invalid_argument", fmt.Sprintf("invalid --kind %q", raw), "Use config, agent, automations, cache, hooks, owners, merge, schemas, slice, or template.")
	}
}

func unifiedConfigMatchesKindFilter(absPath string, kindFilter configv1.ConfigKind) bool {
	if kindFilter == configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED || kindFilter == configv1.ConfigKind_CONFIG_KIND_CONFIG {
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
	switch kindFilter {
	case configv1.ConfigKind_CONFIG_KIND_OWNERS:
		return env.Owners != nil
	case configv1.ConfigKind_CONFIG_KIND_MERGE:
		return env.Merge != nil
	case configv1.ConfigKind_CONFIG_KIND_CACHE:
		return env.Cache != nil
	case configv1.ConfigKind_CONFIG_KIND_HOOKS:
		return env.Hooks != nil
	case configv1.ConfigKind_CONFIG_KIND_AGENT:
		return env.Agent != nil
	case configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS:
		return env.Defaults != nil || env.Services != nil || env.Checks != nil || env.Automations != nil
	default:
		return false
	}
}

func discoverConfigFiles(cwd string, targets []string, kindFilter configv1.ConfigKind, templateOnly bool, legacyAuto bool) ([]discoveredConfigFile, error) {
	seen := map[string]bool{}
	var found []discoveredConfigFile

	addFile := func(absPath string, kind configv1.ConfigKind, isTemplate bool) {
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
				addFile(walkPath, configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, true)
				return nil
			}
			k, ok := configvalidate.KindFromPath(walkPath)
			if !ok {
				if kindFilter == configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED && !legacyAuto && configvalidate.IsLegacyStandaloneConfigPath(walkPath) {
					addFile(walkPath, configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, false)
				}
				return nil
			}
			if kindFilter != configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED && k != kindFilter {
				if k == configv1.ConfigKind_CONFIG_KIND_CONFIG && unifiedConfigMatchesKindFilter(walkPath, kindFilter) {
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
				addFile(p, configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, true)
				continue
			}
			detected, ok := configvalidate.KindFromPath(p)
			if kindFilter != configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED {
				if ok && detected == configv1.ConfigKind_CONFIG_KIND_CONFIG {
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
		if legacyAuto {
			return nil, clibase.UserError("no_automation_files", "no .gitslice/config.yaml, .gitslice/workflows/*.yaml, or .gitslice/automations/*.yaml files found", "Pass a path to .gitslice/config.yaml, .gitslice/workflows/*.yaml, .gitslice/automations/*.yaml, or a folder containing one.")
		}
		if templateOnly {
			return nil, clibase.UserError("no_config_files", "no standalone automation template YAML files found", "Pass a template file path or directory (for example: gs validate --kind template templates/).")
		}
		if kindFilter != configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED {
			return nil, clibase.UserError("no_config_files", fmt.Sprintf("no .gitslice/config.yaml (%s section) found", configvalidate.KindName(kindFilter)), "Pass an explicit path or directory containing .gitslice/config.yaml.")
		}
		return nil, clibase.UserError("no_config_files", "no .gitslice/ configuration files found", "Pass an explicit path or directory containing .gitslice/config.yaml, .gitslice/workflows/*.yaml, .gitslice/automations/*.yaml, or .gitslice/slices/<slice>.yaml.")
	}

	sort.Slice(found, func(i, j int) bool {
		if found[i].displayPath != found[j].displayPath {
			return found[i].displayPath < found[j].displayPath
		}
		return found[i].absPath < found[j].absPath
	})
	return found, nil
}

func checkLocalAutomationScripts(absPath string, res *configv1.FileValidationResult, sev configv1.ValidationSeverity) {
	if absPath == "" || res == nil {
		return
	}
	scriptBaseDir := filepath.Dir(absPath)
	slashPath := filepath.ToSlash(absPath)
	if gitslicecfg.IsAutomationSplitPath(slashPath) || gitslicecfg.IsWorkflowPath(slashPath) {
		scriptBaseDir = filepath.Dir(scriptBaseDir)
	}

	issueKind := res.GetKind()
	if issueKind == configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED {
		issueKind = configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS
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
			res.Issues = append(res.Issues, &configv1.ValidationIssue{
				Path:     res.GetPath(),
				Kind:     issueKind,
				Entry:    entry,
				Code:     "missing_script",
				Severity: sev,
				Message:  fmt.Sprintf("%s: script %s not found at %s", prefix, rel, onDisk),
			})
			if sev == configv1.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
				res.Valid = false
			}
		}
	}

	folderDir := filepath.Dir(scriptBaseDir)
	checkBuild := func(entry, prefix string, b *configv1.BuildSpec) {
		if b == nil {
			return
		}
		ctxRel := strings.TrimSpace(b.GetContext())
		if ctxRel == "" {
			ctxRel = "."
		}
		if strings.HasPrefix(ctxRel, "/") {
			// Account-rooted context paths depend on workspace layout outside the folder.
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
			res.Issues = append(res.Issues, &configv1.ValidationIssue{
				Path:     res.GetPath(),
				Kind:     issueKind,
				Entry:    entry,
				Code:     "missing_build_context",
				Severity: sev,
				Message:  fmt.Sprintf("%s: build.context %q not found as a directory at %s", prefix, ctxRel, ctxPath),
			})
			if sev == configv1.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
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
			res.Issues = append(res.Issues, &configv1.ValidationIssue{
				Path:     res.GetPath(),
				Kind:     issueKind,
				Entry:    entry,
				Code:     "missing_dockerfile",
				Severity: sev,
				Message:  msg,
			})
			if sev == configv1.ValidationSeverity_VALIDATION_SEVERITY_ERROR {
				res.Valid = false
			}
		}
	}

	checkMap := func(label string, autos map[string]*configv1.Automation) {
		if len(autos) == 0 {
			return
		}
		names := make([]string, 0, len(autos))
		for name := range autos {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			a := autos[name]
			if a == nil || a.GetAction() == nil {
				continue
			}
			act := a.GetAction()
			if act.GetWorker() != "" {
				checkScript(name, label+" "+name, act.GetWorker())
			}
			if act.GetBash() != nil {
				if act.GetBash().GetScript() != "" {
					checkScript(name, label+" "+name, act.GetBash().GetScript())
				}
				if act.GetBash().GetBuild() != nil {
					checkBuild(name, label+" "+name, act.GetBash().GetBuild())
				}
			}
			for _, step := range act.GetSteps() {
				if step == nil || step.GetAction() == nil {
					continue
				}
				prefix := fmt.Sprintf("%s %s: step %s", label, name, step.GetId())
				if step.GetAction().GetWorker() != "" {
					checkScript(name, prefix, step.GetAction().GetWorker())
				}
				if step.GetAction().GetBash() != nil {
					if step.GetAction().GetBash().GetScript() != "" {
						checkScript(name, prefix, step.GetAction().GetBash().GetScript())
					}
					if step.GetAction().GetBash().GetBuild() != nil {
						checkBuild(name, prefix, step.GetAction().GetBash().GetBuild())
					}
				}
			}
		}
	}

	if res.GetAutomations() != nil {
		if def := res.GetAutomations().GetDefaults(); def != nil && def.GetBuild() != nil {
			checkBuild("defaults", "defaults", def.GetBuild())
		}
		checkMap("automation", res.GetAutomations().GetAutomations())
	}
	if cfg := res.GetConfig(); cfg != nil {
		if def := cfg.GetDefaults(); def != nil && def.GetBuild() != nil {
			checkBuild("defaults", "defaults", def.GetBuild())
		}
		checkMap("check", cfg.GetChecks())
		checkMap("automation", cfg.GetAutomations())
	}
}

type serverValidateResult struct {
	resp           *configv1.ValidateConfigResponse
	validatedPaths map[string]bool
	warning        string
}

func validateConfigsOnServer(
	ctx context.Context,
	client *http.Client,
	baseURL, token string,
	inputs []*configv1.ConfigFileInput,
	severity configv1.ValidationSeverity,
) (*serverValidateResult, error) {
	reqMsg := &configv1.ValidateConfigRequest{
		Files:    inputs,
		Severity: severity,
	}
	payload, err := (protojson.MarshalOptions{UseProtoNames: true}).Marshal(reqMsg)
	if err != nil {
		return nil, fmt.Errorf("encode config validation request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/config/validate", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build config validation request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach %s for server schema check (%v)", baseURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return validateConfigsViaLegacyFallback(ctx, client, baseURL, token, inputs, severity)
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("server schema check HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("read server validation response: %w", err)
	}
	var parsed configv1.ValidateConfigResponse
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode server validation response: %w", err)
	}
	validated := make(map[string]bool, len(parsed.GetFiles()))
	for _, f := range parsed.GetFiles() {
		validated[f.GetPath()] = true
	}
	return &serverValidateResult{
		resp:           &parsed,
		validatedPaths: validated,
	}, nil
}

func validateConfigsViaLegacyFallback(
	ctx context.Context,
	client *http.Client,
	baseURL, token string,
	inputs []*configv1.ConfigFileInput,
	severity configv1.ValidationSeverity,
) (*serverValidateResult, error) {
	out := &configv1.ValidateConfigResponse{
		Valid:         true,
		SchemaVersion: configvalidate.SchemaVersion,
	}
	validated := make(map[string]bool)
	var fallbackWarn string
	anyLegacyNotFound := false
	anyNonAutomation := false

	for _, in := range inputs {
		kind := in.GetKind()
		if kind == configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED {
			if detected, ok := configvalidate.KindFromPath(in.GetPath()); ok {
				kind = detected
			}
		}
		fileRes := &configv1.FileValidationResult{
			Path:  in.GetPath(),
			Kind:  kind,
			Valid: true,
		}
		if kind != configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS {
			anyNonAutomation = true
			out.Files = append(out.Files, fileRes)
			continue
		}

		srvValid, srvNames, srvWarn, srvErr := validateAutomationFileOnLegacyServer(ctx, client, baseURL, token, in.GetContent())
		if srvErr != nil {
			issue := &configv1.ValidationIssue{
				Path:     in.GetPath(),
				Kind:     configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS,
				Code:     classifyLegacyErrorCode(srvErr.Error()),
				Severity: severity,
				Message:  srvErr.Error(),
				Line:     extractLegacyLine(srvErr.Error()),
			}
			fileRes.Issues = append(fileRes.Issues, issue)
			out.Issues = append(out.Issues, issue)
			if severity == configv1.ValidationSeverity_VALIDATION_SEVERITY_WARNING {
				out.WarningCount++
			} else {
				fileRes.Valid = false
				out.Valid = false
				out.ErrorCount++
			}
			validated[in.GetPath()] = true
		} else if srvWarn != "" {
			if strings.Contains(srvWarn, "predates /automation-validate") {
				anyLegacyNotFound = true
			}
			fallbackWarn = srvWarn
		} else if srvValid {
			validated[in.GetPath()] = true
			fileRes.Entries = srvNames
			fileRes.EntryCount = int32(len(srvNames))
		}
		out.Files = append(out.Files, fileRes)
	}

	switch {
	case anyLegacyNotFound:
		fallbackWarn = fmt.Sprintf("connected server (%s) predates /config/validate and /automation-validate; deploy updated server before landing new config fields", baseURL)
	case fallbackWarn != "":
		// preserve specific transport/HTTP warning from legacy endpoint
	case anyNonAutomation:
		fallbackWarn = fmt.Sprintf("connected server (%s) only supports /automation-validate (not /config/validate); non-automation configs were not server-validated", baseURL)
	default:
		fallbackWarn = fmt.Sprintf("connected server (%s) only supports /automation-validate (not /config/validate); fell back to /automation-validate", baseURL)
	}

	return &serverValidateResult{
		resp:           out,
		validatedPaths: validated,
		warning:        fallbackWarn,
	}, nil
}

func validateAutomationFileOnLegacyServer(ctx context.Context, client *http.Client, baseURL, token string, raw []byte) (bool, []string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/automation-validate", bytes.NewReader(raw))
	if err != nil {
		return false, nil, "", nil
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/x-yaml")
	resp, err := client.Do(req)
	if err != nil {
		return false, nil, fmt.Sprintf("could not reach %s for server schema check (%v)", baseURL, err), nil
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil, fmt.Sprintf("connected server (%s) predates /automation-validate; deploy updated server before landing new automation fields", baseURL), nil
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return false, nil, fmt.Sprintf("server schema check HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg))), nil
	}
	var payload struct {
		Valid       bool     `json:"valid"`
		Automations []string `json:"automations"`
		Error       string   `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return false, nil, "", nil
	}
	if !payload.Valid {
		return false, nil, "", fmt.Errorf("%s", payload.Error)
	}
	return true, payload.Automations, "", nil
}

func protoIssueToOutput(iss *configv1.ValidationIssue, source string) ConfigValidateIssueOutput {
	sev := "error"
	if iss.GetSeverity() == configv1.ValidationSeverity_VALIDATION_SEVERITY_WARNING {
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
	legacyUnknownFieldRe = regexp.MustCompile(`field .+ not found in type `)
	legacyLineRe         = regexp.MustCompile(`\bline (\d+):`)
)

func classifyLegacyErrorCode(msg string) string {
	if legacyUnknownFieldRe.MatchString(msg) {
		return configvalidate.CodeUnknownField
	}
	if strings.Contains(strings.ToLower(msg), "yaml:") {
		return configvalidate.CodeSyntaxError
	}
	return configvalidate.CodeSchemaError
}

func extractLegacyLine(msg string) int32 {
	m := legacyLineRe.FindStringSubmatch(msg)
	if len(m) != 2 {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n <= 0 {
		return 0
	}
	return int32(n)
}

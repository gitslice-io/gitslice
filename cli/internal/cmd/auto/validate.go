package auto

import (
	"context"
	"fmt"

	"gitslice.io/gitslice/cli/clibase"
)

// ValidateFileResult is the per-file JSON output of `gs auto validate`.
type ValidateFileResult struct {
	Path            string   `json:"path"`
	Valid           bool     `json:"valid"`
	AutomationCount int      `json:"automation_count"`
	Automations     []string `json:"automations,omitempty"`
	ServerValidated bool     `json:"server_validated"`
	ServerWarning   string   `json:"server_warning,omitempty"`
	Errors          []string `json:"errors,omitempty"`
	Warnings        []string `json:"warnings,omitempty"`
}

// ValidateOutput is the structured JSON output of `gs auto validate`.
type ValidateOutput struct {
	Valid bool                 `json:"valid"`
	Files []ValidateFileResult `json:"files"`
}

func runValidate(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, targets []string, offline, strictServer bool, severity string) error {
	if deps.EvaluateConfigValidation == nil {
		return clibase.UserError("internal_error", "automation config validator is not configured", "")
	}
	target := "both"
	if offline {
		target = "local"
	}
	cfgOut, err := deps.EvaluateConfigValidation(ctx, opts, ConfigValidateParams{
		Targets:              targets,
		Severity:             severity,
		Target:               target,
		StrictServer:         strictServer,
		Kind:                 "automations",
		LegacyAutomationMode: true,
	})
	if err != nil {
		return err
	}

	out := ValidateOutput{
		Valid: cfgOut.Valid,
		Files: make([]ValidateFileResult, 0, len(cfgOut.Files)),
	}
	for _, f := range cfgOut.Files {
		res := ValidateFileResult{
			Path:            f.Path,
			Valid:           f.Valid,
			AutomationCount: int(f.EntryCount),
			Automations:     f.Entries,
			ServerValidated: f.ServerValidated,
			ServerWarning:   f.ServerWarning,
		}
		if res.ServerWarning == "" && cfgOut.ServerWarning != "" {
			res.ServerWarning = cfgOut.ServerWarning
		}
		for _, iss := range f.Issues {
			msg := iss.Message
			if iss.Source == "server" {
				msg = "server: " + msg
			}
			if iss.Severity == "warning" {
				res.Warnings = append(res.Warnings, msg)
			} else {
				res.Errors = append(res.Errors, msg)
			}
		}
		out.Files = append(out.Files, res)
	}

	if opts.JSONOutput() {
		if err := app.WriteJSONOutput(opts, out); err != nil {
			return err
		}
		if !out.Valid {
			return clibase.UserError("invalid_automations", "one or more automation files failed validation", "")
		}
		return nil
	}

	for _, f := range out.Files {
		if f.Valid {
			if !opts.Quiet {
				mode := "local"
				if f.ServerValidated {
					mode = "local + server"
				}
				fmt.Fprintf(app.Stdout(), "ok\t%s\t(%d automation(s), %s)\n", f.Path, f.AutomationCount, mode)
				if f.ServerWarning != "" {
					fmt.Fprintf(app.Stderr(), "warning: %s: %s\n", f.Path, f.ServerWarning)
				}
			}
			for _, w := range f.Warnings {
				fmt.Fprintf(app.Stderr(), "warning: %s: %s\n", f.Path, w)
			}
		} else {
			for _, e := range f.Errors {
				fmt.Fprintf(app.Stderr(), "error: %s: %s\n", f.Path, e)
			}
		}
	}
	if !out.Valid {
		return clibase.UserError("invalid_automations", "automation validation failed", "Fix the errors above before submitting.")
	}
	return nil
}

package workflow

import (
	"fmt"
	"io"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
)

const defaultCIFailureTailLines = 60

// CILogEntry is one saved local check result entry returned by `gs ci logs --json`.
type CILogEntry struct {
	Name                string   `json:"name"`
	CheckKeys           []string `json:"check_keys,omitempty"`
	Status              string   `json:"status"`
	ExitCode            int32    `json:"exit_code"`
	Summary             string   `json:"summary,omitempty"`
	Log                 string   `json:"log,omitempty"`
	SetupMs             int64    `json:"setup_ms,omitempty"`
	RunMs               int64    `json:"run_ms,omitempty"`
	Cached              bool     `json:"cached,omitempty"`
	Runtime             string   `json:"runtime,omitempty"`
	DockerfileHash      string   `json:"dockerfile_hash,omitempty"`
	ContainerSpecDigest string   `json:"container_spec_digest,omitempty"`
	ViaRunner           string   `json:"via_runner,omitempty"`
}

// CILogsOutput is the structured JSON output of `gs ci logs`.
type CILogsOutput struct {
	Workspace   string       `json:"workspace"`
	CreatedAt   string       `json:"created_at,omitempty"`
	Fingerprint string       `json:"fingerprint,omitempty"`
	Runs        []CILogEntry `json:"runs"`
}

// RunCILogs prints saved logs from the most recent local `gs ci` run in the
// current workspace.
func RunCILogs(app clibase.App, opts clibase.Options, target string, showAll bool, tail int) error {
	if tail < 0 {
		return clibase.UserError("invalid_args", "--tail must be zero or greater", "Pass a non-negative line count to --tail.")
	}
	root, err := workspaceRoot(app)
	if err != nil {
		return err
	}
	ws, err := app.ReadWorkspaceConfig()
	if err != nil {
		return err
	}
	file, exists, err := readLocalCICacheFile(root)
	if err != nil {
		return clibase.UserError("local_ci_logs_unreadable", fmt.Sprintf("unable to read local CI cache: %v", err), "Rerun gs ci to regenerate local check logs.")
	}
	if !exists || len(file.Runs) == 0 {
		return clibase.UserError("local_ci_logs_not_found", "no local gs ci results found in this workspace", "Run gs ci first.")
	}

	target = strings.TrimSpace(target)
	var selected []localCICachedResult
	if target != "" {
		for _, r := range file.Runs {
			if workflowNameMatches(r.Name, target) {
				selected = append(selected, r)
				continue
			}
			for _, k := range r.CheckKeys {
				if workflowNameMatches(k, target) {
					selected = append(selected, r)
					break
				}
			}
		}
		if len(selected) == 0 {
			var available []string
			for _, r := range file.Runs {
				available = append(available, r.Name)
			}
			return clibase.UserError(
				"local_ci_check_not_found",
				fmt.Sprintf("no saved local CI log matching %q (available: %s)", target, strings.Join(available, ", ")),
				"Run gs ci logs --all to view all saved check logs.",
			)
		}
	} else if showAll {
		selected = append(selected, file.Runs...)
	} else {
		for _, r := range file.Runs {
			if isFailedCheckStatus(r.Status) {
				selected = append(selected, r)
			}
		}
		if len(selected) == 0 {
			selected = append(selected, file.Runs...)
		}
	}

	entries := make([]CILogEntry, 0, len(selected))
	for _, r := range selected {
		logText := r.Log
		if tail > 0 {
			logText = tailLines(logText, tail)
		}
		entries = append(entries, CILogEntry{
			Name:                r.Name,
			CheckKeys:           append([]string(nil), r.CheckKeys...),
			Status:              r.Status,
			ExitCode:            r.ExitCode,
			Summary:             r.Summary,
			Log:                 logText,
			SetupMs:             r.SetupMs,
			RunMs:               r.RunMs,
			Cached:              r.Cached,
			Runtime:             r.Runtime,
			DockerfileHash:      r.DockerfileHash,
			ContainerSpecDigest: r.ContainerSpecDigest,
			ViaRunner:           r.ViaRunner,
		})
	}

	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, CILogsOutput{
			Workspace:   ws.Account + "/" + ws.Slice,
			CreatedAt:   file.CreatedAt,
			Fingerprint: file.Fingerprint,
			Runs:        entries,
		})
	}
	if opts.Quiet {
		return nil
	}

	for i, entry := range entries {
		if len(entries) > 1 {
			if i > 0 {
				fmt.Fprintln(app.Stdout())
			}
			fmt.Fprintf(app.Stdout(), "=== %s (%s) ===\n", entry.Name, entry.Status)
		}
		if entry.Log == "" {
			fmt.Fprintf(app.Stdout(), "(no output recorded for %s)\n", entry.Name)
			continue
		}
		_, _ = io.WriteString(app.Stdout(), entry.Log)
		if !strings.HasSuffix(entry.Log, "\n") {
			fmt.Fprintln(app.Stdout())
		}
	}
	return nil
}

func printCIFailureLog(app clibase.App, opts clibase.Options, result WorkspaceCheckResult) {
	if opts.Quiet || opts.JSONOutput() || !isFailedCheckStatus(result.Status) {
		return
	}
	raw := strings.TrimRight(result.Log, "\r\n")
	if strings.TrimSpace(raw) == "" {
		return
	}
	lines := strings.Split(raw, "\n")
	total := len(lines)
	if opts.Verbose || total <= defaultCIFailureTailLines {
		fmt.Fprintf(app.Stdout(), "--- %s output ---\n%s\n", result.Name, raw)
		return
	}
	tailText := strings.Join(lines[total-defaultCIFailureTailLines:], "\n")
	fmt.Fprintf(app.Stdout(), "--- %s output (last %d of %d lines; run \"gs ci logs %s\" for full log) ---\n%s\n",
		result.Name, defaultCIFailureTailLines, total, result.Name, tailText)
}

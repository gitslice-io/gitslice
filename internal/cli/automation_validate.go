package cli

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
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type automationValidateFileResult struct {
	Path            string   `json:"path"`
	Valid           bool     `json:"valid"`
	AutomationCount int      `json:"automation_count"`
	Automations     []string `json:"automations,omitempty"`
	ServerValidated bool     `json:"server_validated"`
	ServerWarning   string   `json:"server_warning,omitempty"`
	Errors          []string `json:"errors,omitempty"`
}

type automationValidateOutput struct {
	Valid bool                           `json:"valid"`
	Files []automationValidateFileResult `json:"files"`
}

var (
	cliAutoNameRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	cliAgentTargetRe = regexp.MustCompile(`^agent_[0-9a-f]{16,64}$`)
	cliGroupTargetRe = regexp.MustCompile(`^@[a-z0-9][a-z0-9-]{0,62}/[a-z0-9][a-z0-9._-]{0,63}$`)
	cliLabelTargetRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	cliHashFilesRe   = regexp.MustCompile(`\$\{\{\s*hashFiles\(([^)]*)\)\s*\}\}`)
)

type cliValidateFile struct {
	Version     int                              `yaml:"version"`
	Automations map[string]cliValidateAutomation `yaml:"automations"`
}

type cliValidateAutomation struct {
	Description      string                      `yaml:"description"`
	On               cliStringList               `yaml:"on"`
	Schedule         string                      `yaml:"schedule"`
	Paths            []string                    `yaml:"paths"`
	Branches         []string                    `yaml:"branches"`
	Secrets          []string                    `yaml:"secrets"`
	SecretBindings   map[string]string           `yaml:"secret_bindings"`
	Reveal           []string                    `yaml:"reveal"`
	Network          []string                    `yaml:"network"`
	Egress           string                      `yaml:"egress"`
	Concurrency      string                      `yaml:"concurrency"`
	ConcurrencyGroup string                      `yaml:"concurrency_group"`
	Timeout          string                      `yaml:"timeout"`
	Retry            any                         `yaml:"retry"`
	Checks           []string                    `yaml:"checks"`
	Inputs           map[string]cliValidateInput `yaml:"inputs"`
	Outputs          map[string]any              `yaml:"outputs"`
	Manual           *cliValidateManual          `yaml:"manual"`
	Action           cliValidateAction           `yaml:"action"`
}

type cliStringList []string

func (s *cliStringList) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		*s = []string{value.Value}
		return nil
	}
	var list []string
	if err := value.Decode(&list); err != nil {
		return err
	}
	*s = list
	return nil
}

type cliValidateInput struct {
	Type        string   `yaml:"type"`
	Description string   `yaml:"description"`
	Required    bool     `yaml:"required"`
	Default     any      `yaml:"default"`
	Options     []string `yaml:"options"`
	Pattern     string   `yaml:"pattern"`
}

type cliValidateManual struct {
	Roles        []string `yaml:"roles"`
	RequireHuman bool     `yaml:"require_human"`
	Confirm      string   `yaml:"confirm"`
}

type cliValidateAction struct {
	HTTP   *cliValidateHTTP  `yaml:"http"`
	Worker string            `yaml:"worker"`
	Bash   *cliValidateBash  `yaml:"bash"`
	Check  cliStringList     `yaml:"check"`
	Uses   string            `yaml:"uses"`
	With   map[string]string `yaml:"with"`
	Steps  []cliValidateStep `yaml:"steps"`
}

type cliValidateHTTP struct {
	URL             string            `yaml:"url"`
	Method          string            `yaml:"method"`
	Headers         map[string]string `yaml:"headers"`
	Sign            string            `yaml:"sign"`
	WaitForCallback bool              `yaml:"wait_for_callback"`
}

type cliValidateBash struct {
	Run        string                 `yaml:"run"`
	Script     string                 `yaml:"script"`
	Runtime    string                 `yaml:"runtime"`
	Size       string                 `yaml:"size"`
	Checkout   string                 `yaml:"checkout"`
	WorkingDir string                 `yaml:"working_dir"`
	Env        map[string]string      `yaml:"env"`
	RunsOn     cliStringList          `yaml:"runs_on"`
	Cache      []cliValidateBashCache `yaml:"cache"`
}

type cliValidateBashCache struct {
	Key         string   `yaml:"key"`
	RestoreKeys []string `yaml:"restore_keys"`
	Paths       []string `yaml:"paths"`
}

type cliValidateStep struct {
	ID             string            `yaml:"id"`
	If             string            `yaml:"if"`
	Timeout        string            `yaml:"timeout"`
	Secrets        []string          `yaml:"secrets"`
	SecretBindings map[string]string `yaml:"secret_bindings"`
	Reveal         []string          `yaml:"reveal"`
	Network        []string          `yaml:"network"`
	Egress         string            `yaml:"egress"`
	HTTP           *cliValidateHTTP  `yaml:"http"`
	Worker         string            `yaml:"worker"`
	Bash           *cliValidateBash  `yaml:"bash"`
	Check          cliStringList     `yaml:"check"`
	Uses           string            `yaml:"uses"`
	With           map[string]string `yaml:"with"`
}

func (r Runner) runAutomationValidate(ctx context.Context, opts commandOptions, targets []string, offline, strictServer bool) error {
	files, err := r.discoverAutomationFiles(targets)
	if err != nil {
		return err
	}
	var cfg UserConfig
	canCheckServer := false
	if !offline {
		if loaded, cerr := r.readUserConfig(); cerr == nil && strings.TrimSpace(loaded.Token) != "" && strings.TrimSpace(loaded.ServerAddr) != "" {
			cfg = loaded
			canCheckServer = true
		}
	}
	httpClient := &http.Client{Timeout: 15 * time.Second}
	baseURL := ""
	if canCheckServer {
		baseURL = serverHTTPBaseURL(cfg.ServerAddr, opts.Insecure || r.Insecure)
	}

	out := automationValidateOutput{Valid: true, Files: make([]automationValidateFileResult, 0, len(files))}
	for _, fpath := range files {
		res := validateAutomationFileLocal(fpath)
		if res.Valid && canCheckServer {
			raw, readErr := os.ReadFile(fpath)
			if readErr == nil {
				srvValid, srvNames, srvWarn, srvErr := validateAutomationFileOnServer(ctx, httpClient, baseURL, cfg.Token, raw)
				if srvErr != nil {
					res.Valid = false
					res.Errors = append(res.Errors, "server: "+srvErr.Error())
				} else if srvWarn != "" {
					res.ServerWarning = srvWarn
					if strictServer {
						res.Valid = false
						res.Errors = append(res.Errors, srvWarn)
					}
				} else if srvValid {
					res.ServerValidated = true
					if len(srvNames) > 0 {
						res.Automations = srvNames
						res.AutomationCount = len(srvNames)
					}
				}
			}
		}
		if !res.Valid {
			out.Valid = false
		}
		out.Files = append(out.Files, res)
	}

	if opts.JSONOutput() {
		if err := r.writeJSONOutput(opts, out); err != nil {
			return err
		}
		if !out.Valid {
			return userError("invalid_automations", "one or more automation files failed validation", "")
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
				fmt.Fprintf(r.Stdout, "ok\t%s\t(%d automation(s), %s)\n", f.Path, f.AutomationCount, mode)
				if f.ServerWarning != "" {
					fmt.Fprintf(r.stderr(), "warning: %s: %s\n", f.Path, f.ServerWarning)
				}
			}
		} else {
			for _, e := range f.Errors {
				fmt.Fprintf(r.stderr(), "error: %s: %s\n", f.Path, e)
			}
		}
	}
	if !out.Valid {
		return userError("invalid_automations", "automation validation failed", "Fix the errors above before submitting.")
	}
	return nil
}

func (r Runner) discoverAutomationFiles(targets []string) ([]string, error) {
	if len(targets) > 0 {
		var out []string
		for _, t := range targets {
			p := t
			if !filepath.IsAbs(p) {
				p = filepath.Join(r.cwd(), p)
			}
			info, err := os.Stat(p)
			if err != nil {
				return nil, userError("file_not_found", fmt.Sprintf("cannot read %s: %v", t, err), "")
			}
			if info.IsDir() {
				candidate := filepath.Join(p, ".gitslice", "automations.yaml")
				if _, cerr := os.Stat(candidate); cerr == nil {
					out = append(out, candidate)
					continue
				}
				err := filepath.WalkDir(p, func(walkPath string, d fs.DirEntry, werr error) error {
					if werr != nil {
						return werr
					}
					if d.IsDir() && (d.Name() == ".git" || d.Name() == ".gs" || d.Name() == "node_modules") {
						return filepath.SkipDir
					}
					if !d.IsDir() && filepath.ToSlash(walkPath) != "" && strings.HasSuffix(filepath.ToSlash(walkPath), "/.gitslice/automations.yaml") {
						out = append(out, walkPath)
					}
					return nil
				})
				if err != nil {
					return nil, err
				}
			} else {
				out = append(out, p)
			}
		}
		if len(out) == 0 {
			return nil, userError("no_automation_files", "no .gitslice/automations.yaml files found", "Pass a path to .gitslice/automations.yaml or a folder containing one.")
		}
		sort.Strings(out)
		return out, nil
	}

	cwd := r.cwd()
	direct := filepath.Join(cwd, ".gitslice", "automations.yaml")
	if _, err := os.Stat(direct); err == nil {
		return []string{direct}, nil
	}
	searchRoot := cwd
	if root, err := workspaceRootFrom(cwd); err == nil {
		searchRoot = root
	}
	var out []string
	_ = filepath.WalkDir(searchRoot, func(walkPath string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == ".gs" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if !d.IsDir() && strings.HasSuffix(filepath.ToSlash(walkPath), "/.gitslice/automations.yaml") {
			out = append(out, walkPath)
		}
		return nil
	})
	if len(out) == 0 {
		return nil, userError("no_automation_files", "no .gitslice/automations.yaml files found in workspace", "Pass an explicit file path: gs automation validate path/to/automations.yaml.")
	}
	sort.Strings(out)
	return out, nil
}

func validateAutomationFileLocal(fpath string) automationValidateFileResult {
	res := automationValidateFileResult{Path: fpath}
	raw, err := os.ReadFile(fpath)
	if err != nil {
		res.Errors = []string{err.Error()}
		return res
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var parsed cliValidateFile
	if err := dec.Decode(&parsed); err != nil {
		res.Errors = []string{err.Error()}
		return res
	}
	if parsed.Version != 1 {
		res.Errors = append(res.Errors, fmt.Sprintf("version must be 1 (got %d)", parsed.Version))
	}
	gitsliceDir := filepath.Dir(fpath)
	validEvents := map[string]bool{
		"push": true, "manual": true, "tag.created": true,
		"changeset.created": true, "changeset.updated": true,
		"changeset.approved": true, "changeset.abandoned": true,
		"call": true, "schedule": true,
	}
	var names []string
	for name, a := range parsed.Automations {
		names = append(names, name)
		if !cliAutoNameRe.MatchString(name) {
			res.Errors = append(res.Errors, fmt.Sprintf("automation %q: invalid name", name))
		}
		if len(a.On) == 0 && strings.TrimSpace(a.Schedule) == "" {
			res.Errors = append(res.Errors, fmt.Sprintf("automation %s: requires on or schedule", name))
		}
		for _, ev := range a.On {
			if !validEvents[strings.TrimSpace(ev)] {
				res.Errors = append(res.Errors, fmt.Sprintf("automation %s: unknown event %q", name, ev))
			}
		}
		switch strings.TrimSpace(a.Concurrency) {
		case "", "serial", "parallel", "collapse-queued":
		default:
			res.Errors = append(res.Errors, fmt.Sprintf("automation %s: invalid concurrency %q (use serial, parallel, or collapse-queued)", name, a.Concurrency))
		}
		kinds := 0
		for _, ok := range []bool{a.Action.HTTP != nil, a.Action.Worker != "", a.Action.Bash != nil, len(a.Action.Check) > 0, strings.TrimSpace(a.Action.Uses) != "", len(a.Action.Steps) > 0} {
			if ok {
				kinds++
			}
		}
		if kinds != 1 {
			res.Errors = append(res.Errors, fmt.Sprintf("automation %s: action must set exactly one of http, worker, bash, check, uses, or steps", name))
			continue
		}
		if a.Action.HTTP != nil && strings.TrimSpace(a.ConcurrencyGroup) != "" && !a.Action.HTTP.WaitForCallback {
			res.Errors = append(res.Errors, fmt.Sprintf("automation %s: http concurrency_group requires wait_for_callback: true", name))
		}
		if a.Action.Worker != "" {
			checkRelScriptExists(&res, fmt.Sprintf("automation %s", name), gitsliceDir, a.Action.Worker)
		}
		if a.Action.Bash != nil {
			validateLocalBash(&res, fmt.Sprintf("automation %s", name), gitsliceDir, *a.Action.Bash, a.Network, a.Egress)
		}
		for _, step := range a.Action.Steps {
			if !cliAutoNameRe.MatchString(step.ID) {
				res.Errors = append(res.Errors, fmt.Sprintf("automation %s: step id %q is invalid", name, step.ID))
			}
			stepNet := step.Network
			if len(stepNet) == 0 {
				stepNet = a.Network
			}
			stepEgress := strings.TrimSpace(step.Egress)
			if stepEgress == "" {
				stepEgress = strings.TrimSpace(a.Egress)
			}
			stepKinds := 0
			for _, ok := range []bool{step.HTTP != nil, step.Worker != "", step.Bash != nil, len(step.Check) > 0, strings.TrimSpace(step.Uses) != ""} {
				if ok {
					stepKinds++
				}
			}
			if stepKinds != 1 {
				res.Errors = append(res.Errors, fmt.Sprintf("automation %s: step %s: must set exactly one of uses, bash, worker, http, or check", name, step.ID))
				continue
			}
			if step.Worker != "" {
				checkRelScriptExists(&res, fmt.Sprintf("automation %s: step %s", name, step.ID), gitsliceDir, step.Worker)
			}
			if step.Bash != nil {
				validateLocalBash(&res, fmt.Sprintf("automation %s: step %s", name, step.ID), gitsliceDir, *step.Bash, stepNet, stepEgress)
			}
		}
	}
	sort.Strings(names)
	res.Automations = names
	res.AutomationCount = len(names)
	res.Valid = len(res.Errors) == 0
	return res
}

func checkRelScriptExists(res *automationValidateFileResult, prefix, gitsliceDir, rel string) {
	cleaned := path.Clean(strings.TrimPrefix(strings.TrimSpace(rel), "./"))
	if strings.HasPrefix(rel, "/") || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		res.Errors = append(res.Errors, fmt.Sprintf("%s: script path %q must stay inside .gitslice/", prefix, rel))
		return
	}
	onDisk := filepath.Join(gitsliceDir, filepath.FromSlash(cleaned))
	if filepath.Base(gitsliceDir) == ".gitslice" {
		if _, err := os.Stat(onDisk); err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: script %s not found at %s", prefix, rel, onDisk))
		}
	}
}

func validateLocalBash(res *automationValidateFileResult, prefix, gitsliceDir string, b cliValidateBash, network []string, egress string) {
	hasRun := strings.TrimSpace(b.Run) != ""
	hasScript := strings.TrimSpace(b.Script) != ""
	if hasRun == hasScript {
		res.Errors = append(res.Errors, fmt.Sprintf("%s: action.bash requires either run or script (not both)", prefix))
	}
	if hasScript {
		checkRelScriptExists(res, prefix, gitsliceDir, b.Script)
	}
	if len(b.RunsOn) > 0 {
		if len(b.RunsOn) > 16 {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: runs_on has %d entries (max 16)", prefix, len(b.RunsOn)))
		}
		for _, target := range b.RunsOn {
			low := strings.ToLower(strings.TrimSpace(target))
			if !cliAgentTargetRe.MatchString(low) && !cliGroupTargetRe.MatchString(low) && !cliLabelTargetRe.MatchString(low) {
				res.Errors = append(res.Errors, fmt.Sprintf("%s: invalid runs_on target %q (use agent_<id>, @account/group, or label)", prefix, target))
			}
		}
		if strings.TrimSpace(b.Runtime) != "" {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: action.bash.runtime cannot be combined with runs_on", prefix))
		}
		if strings.TrimSpace(b.Size) != "" {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: action.bash.size cannot be combined with runs_on", prefix))
		}
		if strings.TrimSpace(egress) != "" {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: egress cannot be combined with action.bash.runs_on", prefix))
		}
		if len(network) > 0 {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: network allowlist cannot be combined with action.bash.runs_on (put network on container steps only)", prefix))
		}
	}
	for i, c := range b.Cache {
		if strings.TrimSpace(c.Key) == "" || strings.Contains(c.Key, "..") {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: cache[%d].key is invalid", prefix, i))
		}
		for _, m := range cliHashFilesRe.FindAllStringSubmatch(c.Key, -1) {
			for _, arg := range strings.Split(m[1], ",") {
				s := strings.TrimSpace(arg)
				if len(s) < 2 || (s[0] != '\'' && s[0] != '"') || s[len(s)-1] != s[0] {
					res.Errors = append(res.Errors, fmt.Sprintf("%s: cache[%d].key hashFiles argument %q must be quoted", prefix, i, arg))
				}
			}
		}
		if len(c.Paths) == 0 {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: cache[%d].paths requires at least one path", prefix, i))
		}
		for _, p := range c.Paths {
			cleaned := path.Clean(strings.TrimSpace(p))
			for _, blocked := range []string{"/run/secrets", "/etc", "/proc", "/sys", "/dev"} {
				if cleaned == blocked || strings.HasPrefix(cleaned, blocked+"/") {
					res.Errors = append(res.Errors, fmt.Sprintf("%s: cache[%d] path %q is not allowed", prefix, i, p))
				}
			}
		}
	}
}

func validateAutomationFileOnServer(ctx context.Context, client *http.Client, baseURL, token string, raw []byte) (bool, []string, string, error) {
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

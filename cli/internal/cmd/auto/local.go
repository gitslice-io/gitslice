package auto

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/contracts/automationspec"
	"gitslice.io/gitslice/contracts/gitslicecfg"
)

//go:embed automation_local_harness.mjs
var localAutomationHarness string

// localWholeURLSecretMessage matches the dispatcher's
// (automation-dispatch/src/entry.ts WHOLE_URL_SECRET_MESSAGE).
const localWholeURLSecretMessage = "a secret cannot be the whole URL of a fetch: the gate opens secrets only where they cannot change the request's origin. " +
	"Write the scheme and host in the script and put the secret in the path, query or a header, " +
	"such as fetch(`https://api.example.com/hook?${gs.secret(\"HOOK_QUERY\")}`)."

// localAutomation is the subset of an automation definition a local worker run needs.
type localAutomation struct {
	On      []string
	Secrets []string
	Reveal  []string
	Network []string
	Action  struct {
		Worker string
	}
}

type localAutomationConfig struct {
	Script          string            `json:"script"`
	Root            string            `json:"root"`
	FolderDir       string            `json:"folderDir"`
	Event           map[string]any    `json:"event"`
	Secrets         []string          `json:"secrets"`
	Reveal          []string          `json:"reveal"`
	Network         []string          `json:"network"`
	SecretValues    map[string]string `json:"secretValues"`
	Callbacks       []string          `json:"callbacks"`
	WholeURLMessage string            `json:"wholeUrlMessage"`
}

func loadLocalFolderAutomations(folderDir string) (*automationspec.File, error) {
	var base *automationspec.File

	unifiedPath := filepath.Join(folderDir, ".gitslice", gitslicecfg.UnifiedConfigName)
	if data, err := os.ReadFile(unifiedPath); err == nil {
		parsed, _, present, perr := automationspec.ParseConfigPartial(data)
		if perr != nil {
			return nil, clibase.UserError("invalid_automations", fmt.Sprintf("%s: %v", unifiedPath, perr), "")
		}
		if present {
			base = parsed
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	var extras []*automationspec.File
	splitDir := filepath.Join(folderDir, filepath.FromSlash(gitslicecfg.AutomationsSplitDir))
	if entries, err := os.ReadDir(splitDir); err == nil {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if !e.IsDir() {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, entryName := range names {
			splitPath := filepath.Join(splitDir, entryName)
			if !gitslicecfg.IsAutomationSplitPath(filepath.ToSlash(splitPath)) {
				continue
			}
			data, rerr := os.ReadFile(splitPath)
			if rerr != nil {
				if errors.Is(rerr, os.ErrNotExist) {
					continue
				}
				return nil, rerr
			}
			parsed, _, perr := automationspec.ParseSplitPartialWithBase(gitslicecfg.AutomationSplitName(filepath.ToSlash(splitPath)), data, base)
			if perr != nil {
				return nil, clibase.UserError("invalid_automations", fmt.Sprintf("%s: %v", splitPath, perr), "")
			}
			if parsed != nil {
				extras = append(extras, parsed)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	wfDir := filepath.Join(folderDir, filepath.FromSlash(gitslicecfg.WorkflowsDir))
	if entries, err := os.ReadDir(wfDir); err == nil {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if !e.IsDir() {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, entryName := range names {
			wfPath := filepath.Join(wfDir, entryName)
			if !gitslicecfg.IsWorkflowPath(filepath.ToSlash(wfPath)) {
				continue
			}
			data, rerr := os.ReadFile(wfPath)
			if rerr != nil {
				if errors.Is(rerr, os.ErrNotExist) {
					continue
				}
				return nil, rerr
			}
			parsed, _, perr := automationspec.ParseWorkflowPartial(gitslicecfg.WorkflowName(filepath.ToSlash(wfPath)), data)
			if perr != nil {
				return nil, clibase.UserError("invalid_automations", fmt.Sprintf("%s: %v", wfPath, perr), "")
			}
			if parsed != nil {
				extras = append(extras, parsed)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	if len(extras) > 0 {
		base, _ = automationspec.MergeFiles(base, extras...)
	}

	return base, nil
}

// findLocalAutomation finds the automation definition above dir that defines
// automationID in account — checking unified .gitslice/config.yaml first,
// falling back to legacy .gitslice/automations.yaml, and merging optional
// .gitslice/automations/*.yaml split files. It returns the folder's directory,
// the workspace root, the local automation name, and the automation.
func findLocalAutomation(dir, account, automationID string) (string, string, string, localAutomation, error) {
	id := strings.Trim(strings.TrimSpace(automationID), "/")
	idDir, name := "", id
	if i := strings.LastIndex(id, "/"); i >= 0 {
		idDir, name = id[:i], id[i+1:]
	}
	suffix := string(filepath.Separator) + account
	if idDir != "" {
		suffix += string(filepath.Separator) + filepath.FromSlash(idDir)
	}
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		if strings.HasSuffix(d, suffix) {
			file, err := loadLocalFolderAutomations(d)
			if err != nil {
				return "", "", "", localAutomation{}, err
			}
			if file != nil {
				if a, ok := file.Automations[name]; ok {
					var la localAutomation
					la.On = append([]string(nil), a.On...)
					la.Secrets = append([]string(nil), a.Secrets...)
					la.Reveal = append([]string(nil), a.Reveal...)
					la.Network = append([]string(nil), a.Network...)
					la.Action.Worker = a.Action.Worker
					return d, strings.TrimSuffix(d, suffix), name, la, nil
				}
			}
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	return "", "", "", localAutomation{}, clibase.UserError("automation_not_found",
		fmt.Sprintf("no .gitslice/config.yaml, .gitslice/workflows/*.yaml, or .gitslice/automations/*.yaml defining %s at /%s/%s in or above %s", name, account, idDir, dir),
		"Run gs auto run --local from inside the workspace that has the automation's folder.")
}

// runLocalAutomation runs a worker automation's script from the workspace's
// files with node and a stand-in gs, so a script can be tried before it
// lands: no server, no real secrets unless given, callbacks from files.
func runLocalAutomation(app clibase.App, ctx context.Context, opts clibase.Options, account, automationID string, rawInputs, rawSecrets, callbackFiles []string) error {
	if strings.TrimSpace(account) == "" {
		ws, err := app.ReadWorkspaceConfig()
		if err != nil || ws.Account == "" {
			return clibase.UserError("account_required", "pass --account, or run inside a workspace", "")
		}
		account = ws.Account
	}
	inputs := map[string]string{}
	for _, raw := range rawInputs {
		key, value, ok := strings.Cut(raw, "=")
		if !ok || strings.TrimSpace(key) == "" {
			return clibase.UserError("invalid_argument", "--input "+raw+" is not key=value", "")
		}
		inputs[strings.TrimSpace(key)] = value
	}
	secretValues := map[string]string{}
	for _, raw := range rawSecrets {
		name, value, ok := strings.Cut(raw, "=")
		if !ok || strings.TrimSpace(name) == "" {
			return clibase.UserError("invalid_argument", "--secret takes NAME=value", "")
		}
		secretValues[strings.TrimSpace(name)] = value
	}
	folderDir, root, name, auto, err := findLocalAutomation(app.Cwd(), account, automationID)
	if err != nil {
		return err
	}
	if auto.Action.Worker == "" {
		return clibase.UserError("not_a_worker", "automation "+automationID+" has no worker action; --local runs worker scripts only", "")
	}
	gsDir := filepath.Join(folderDir, ".gitslice")
	script := filepath.Clean(filepath.Join(gsDir, filepath.FromSlash(auto.Action.Worker)))
	if rel, err := filepath.Rel(gsDir, script); err != nil || strings.HasPrefix(rel, "..") {
		return clibase.UserError("invalid_automations", "worker "+auto.Action.Worker+" must stay inside the .gitslice folder", "")
	}
	for name := range secretValues {
		if !containsString(auto.Secrets, name) {
			return clibase.UserError("invalid_argument", "--secret "+name+": the automation does not list it in secrets", "")
		}
	}
	var callbacks []string
	for _, path := range callbackFiles {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		callbacks = append(callbacks, string(data))
	}
	node, err := exec.LookPath("node")
	if err != nil {
		return clibase.UserError("node_required", "--local runs the script with node, which is not on PATH", "Install Node.js 20 or newer.")
	}
	id := strings.Trim(strings.TrimSpace(automationID), "/")
	folder := "/" + account
	if i := strings.LastIndex(id, "/"); i >= 0 {
		folder += "/" + id[:i]
	}
	meta := map[string]string{"id": id, "name": name, "folder": folder}
	event := map[string]any{
		"id": "evt_local", "event": "manual", "automation": meta, "trigger": meta,
		"sender":     map[string]string{"username": "local", "kind": "human"},
		"created_at": time.Now().UTC().Format(time.RFC3339), "definition_commit": "local",
	}
	if len(inputs) > 0 {
		event["inputs"] = inputs
	}
	cfgJSON, err := json.Marshal(localAutomationConfig{
		Script: script, Root: root, FolderDir: folderDir, Event: event,
		Secrets: auto.Secrets, Reveal: auto.Reveal, Network: auto.Network,
		SecretValues: secretValues, Callbacks: callbacks, WholeURLMessage: localWholeURLSecretMessage,
	})
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "gs-local-automation-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	harness := filepath.Join(tmp, "harness.mjs")
	if err := os.WriteFile(harness, []byte(localAutomationHarness), 0o600); err != nil {
		return err
	}
	if !opts.Quiet {
		fmt.Fprintf(app.Stderr(), "running %s locally (%s) with node\n", id, script)
	}
	cmd := exec.CommandContext(ctx, node, harness)
	cmd.Stdin = bytes.NewReader(cfgJSON)
	cmd.Stdout = app.Stdout()
	cmd.Stderr = app.Stderr()
	err = cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &exit) && exit.ExitCode() == 3:
		if !opts.Quiet {
			fmt.Fprintln(app.Stderr(), "the run is waiting for a callback; pass --callback <file> to send one")
		}
		return nil
	case errors.As(err, &exit):
		return clibase.UserError("automation_failed", "local run of "+id+" did not succeed", "")
	default:
		return err
	}
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

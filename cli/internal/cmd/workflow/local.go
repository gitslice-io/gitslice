package workflow

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/contracts/workflowspec"
)

//go:embed workflow_local_harness.mjs
var localWorkflowHarness string

// localWholeURLSecretMessage matches the dispatcher's secret-gating policy.
const localWholeURLSecretMessage = "a secret cannot be the whole URL of a fetch: the gate opens secrets only where they cannot change the request's origin. " +
	"Write the scheme and host in the script and put the secret in the path, query or a header, " +
	"such as fetch(`https://api.example.com/hook?${gs.secret(\"HOOK_QUERY\")}`)."

type localWorkflowConfig struct {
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

// singleFolderTreeReader adapts a single local folder on disk to
// workflowspec.TreeReader + workflowspec.DirLister for LoadFolder.
type singleFolderTreeReader struct {
	folder    string // canonical folder path, e.g. "/acme/services/api"
	folderDir string // absolute/clean OS path corresponding to folder
}

func (r singleFolderTreeReader) resolveOSPath(logicalPath string) (string, bool) {
	cleaned := path.Clean("/" + strings.TrimPrefix(strings.TrimSpace(logicalPath), "/"))
	prefix := strings.TrimRight(r.folder, "/")
	if cleaned == prefix {
		return r.folderDir, true
	}
	if !strings.HasPrefix(cleaned, prefix+"/") {
		return "", false
	}
	rel := strings.TrimPrefix(cleaned, prefix+"/")
	if rel == "" || strings.HasPrefix(rel, "..") {
		return "", false
	}
	return filepath.Join(r.folderDir, filepath.FromSlash(rel)), true
}

func (r singleFolderTreeReader) ReadFile(ctx context.Context, _ string, filePath string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	osPath, ok := r.resolveOSPath(filePath)
	if !ok {
		return nil, workflowspec.ErrNotFound
	}
	data, err := os.ReadFile(osPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, workflowspec.ErrNotFound
		}
		return nil, err
	}
	return data, nil
}

func (r singleFolderTreeReader) ListDir(ctx context.Context, _ string, dirPath string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleaned := path.Clean("/" + strings.TrimPrefix(strings.TrimSpace(dirPath), "/"))
	osPath, ok := r.resolveOSPath(cleaned)
	if !ok {
		return nil, workflowspec.ErrNotFound
	}
	entries, err := os.ReadDir(osPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, workflowspec.ErrNotFound
		}
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		out = append(out, path.Join(cleaned, e.Name()))
	}
	sort.Strings(out)
	return out, nil
}

// findLocalWorkflow walks up from dir looking for the folder defining
// workflowID in account using v2 workflowspec.LoadFolder (.gitslice/config.yaml
// and .gitslice/workflows/*.yaml).
func findLocalWorkflow(ctx context.Context, dir, account, workflowID string) (string, string, workflowspec.CompiledWorkflow, error) {
	id := strings.Trim(strings.TrimSpace(workflowID), "/")
	idDir, name := "", id
	if i := strings.LastIndex(id, "/"); i >= 0 {
		idDir, name = id[:i], id[i+1:]
	}
	canonFolder := "/" + account
	if idDir != "" {
		canonFolder += "/" + idDir
	}
	suffix := string(filepath.Separator) + account
	if idDir != "" {
		suffix += string(filepath.Separator) + filepath.FromSlash(idDir)
	}
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		if strings.HasSuffix(d, suffix) {
			cf, err := workflowspec.LoadFolder(ctx, singleFolderTreeReader{folder: canonFolder, folderDir: d}, "", account, canonFolder, workflowspec.ErrNotFound)
			if err != nil {
				return "", "", workflowspec.CompiledWorkflow{}, clibase.UserError("invalid_workflows", fmt.Sprintf("%s: %v", d, err), "")
			}
			if cf != nil {
				if wf, ok := cf.Workflows[name]; ok {
					return d, strings.TrimSuffix(d, suffix), wf, nil
				}
				for _, wf := range cf.Workflows {
					if wf.ID == id {
						return d, strings.TrimSuffix(d, suffix), wf, nil
					}
				}
				if len(cf.Problems) > 0 {
					return "", "", workflowspec.CompiledWorkflow{}, clibase.UserError("invalid_workflows", fmt.Sprintf("%s: %s", cf.Problems[0].File, cf.Problems[0].Message), "")
				}
			}
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	return "", "", workflowspec.CompiledWorkflow{}, clibase.UserError(
		"workflow_not_found",
		fmt.Sprintf("no v2 .gitslice/config.yaml or .gitslice/workflows/*.yaml defining %s at %s in or above %s", name, canonFolder, dir),
		"Run gs workflow run --local from inside the workspace that has the workflow's folder.",
	)
}

// runLocalWorkflow runs a worker workflow's script from the workspace's files
// with node and a stand-in gs, so a script can be tested before it lands: no
// server, no real secrets unless passed via --secret, and callbacks from files.
func runLocalWorkflow(app clibase.App, ctx context.Context, opts clibase.Options, account, workflowID string, rawInputs, rawSecrets, callbackFiles []string) error {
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
	folderDir, root, wf, err := findLocalWorkflow(ctx, app.Cwd(), account, workflowID)
	if err != nil {
		return err
	}
	if wf.ExecutorKind != workflowspec.ExecutorWorker || wf.Worker == nil || strings.TrimSpace(wf.Worker.Entry) == "" {
		return clibase.UserError("not_a_worker", "workflow "+workflowID+" has no worker executor; --local runs worker scripts only", "")
	}
	gsDir := filepath.Join(folderDir, ".gitslice")
	script := filepath.Clean(filepath.Join(gsDir, filepath.FromSlash(wf.Worker.Entry)))
	if rel, err := filepath.Rel(gsDir, script); err != nil || strings.HasPrefix(rel, "..") {
		return clibase.UserError("invalid_workflows", "worker "+wf.Worker.Entry+" must stay inside the .gitslice folder", "")
	}
	for name := range secretValues {
		if !containsString(wf.Secrets, name) {
			return clibase.UserError("invalid_argument", "--secret "+name+": the workflow does not list it in secrets", "")
		}
	}
	var callbacks []string
	for _, cbPath := range callbackFiles {
		data, err := os.ReadFile(cbPath)
		if err != nil {
			return err
		}
		callbacks = append(callbacks, string(data))
	}
	node, err := exec.LookPath("node")
	if err != nil {
		return clibase.UserError("node_required", "--local runs the script with node, which is not on PATH", "Install Node.js 20 or newer.")
	}
	meta := map[string]string{"id": wf.ID, "name": wf.LocalName, "folder": wf.Folder}
	event := map[string]any{
		"id":                "evt_local",
		"event":             "manual",
		"workflow":          meta,
		"trigger":           meta,
		"sender":            map[string]string{"username": "local", "kind": "human"},
		"created_at":        time.Now().UTC().Format(time.RFC3339),
		"definition_commit": "local",
	}
	if len(inputs) > 0 {
		event["inputs"] = inputs
	}
	cfgJSON, err := json.Marshal(localWorkflowConfig{
		Script:          script,
		Root:            root,
		FolderDir:       folderDir,
		Event:           event,
		Secrets:         wf.Secrets,
		Reveal:          wf.Reveal,
		Network:         wf.Network,
		SecretValues:    secretValues,
		Callbacks:       callbacks,
		WholeURLMessage: localWholeURLSecretMessage,
	})
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "gs-local-workflow-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	harness := filepath.Join(tmp, "harness.mjs")
	if err := os.WriteFile(harness, []byte(localWorkflowHarness), 0o600); err != nil {
		return err
	}
	if !opts.Quiet {
		fmt.Fprintf(app.Stderr(), "running %s locally (%s) with node\n", wf.ID, script)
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
		return clibase.UserError("workflow_failed", "local run of "+wf.ID+" did not succeed", "")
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

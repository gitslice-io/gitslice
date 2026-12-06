package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"google.golang.org/grpc"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/hooks"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type trustedHooksStore struct {
	// Workspaces maps absWorkspaceRoot -> configSlicePath -> sha256Hex.
	Workspaces map[string]map[string]string `json:"workspaces"`
}

type discoveredHookFile struct {
	Path    string
	Dir     string
	Hash    string
	File    *hooks.File
	Trusted bool
	Error   string
}

type hooksStatusOutput struct {
	Workspace string                 `json:"workspace"`
	Configs   []hooksConfigStatusOut `json:"configs"`
}

type hooksConfigStatusOut struct {
	Path    string   `json:"path"`
	Dir     string   `json:"dir"`
	Hash    string   `json:"hash"`
	Trusted bool     `json:"trusted"`
	Hooks   []string `json:"hooks,omitempty"`
	Error   string   `json:"error,omitempty"`
}

func (r Runner) hooksCommand(opts *commandOptions) *cobra.Command {
	hooksCmd := &cobra.Command{
		Use:   "hooks",
		Short: "Inspect, trust, or run local workspace hooks (.gitslice/hooks.yaml)",
		Long: "Manage local workspace hooks defined in .gitslice/hooks.yaml.\n\n" +
			"Hooks are always read from the workspace's landed base snapshot (never unreviewed\n" +
			"local edits) and must be explicitly trusted per workspace with 'gs hooks trust'\n" +
			"before 'gs create' or 'gs modify' will run them. Pass --no-verify on 'gs create'\n" +
			"or 'gs modify' to bypass hooks for a single command.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runHooksStatus(cmd.Context(), *opts)
		},
	}

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "List .gitslice/hooks.yaml files in the workspace base and their trust status",
		Args:  noArgs("gs hooks status [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runHooksStatus(cmd.Context(), *opts)
		},
	}

	trustCmd := &cobra.Command{
		Use:   "trust",
		Short: "Trust the current base .gitslice/hooks.yaml file(s) for this workspace",
		Args:  noArgs("gs hooks trust [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runHooksTrust(cmd.Context(), *opts)
		},
	}

	untrustCmd := &cobra.Command{
		Use:   "untrust",
		Short: "Revoke local hook trust for this workspace",
		Args:  noArgs("gs hooks untrust [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runHooksUntrust(*opts)
		},
	}

	runMsg := ""
	runCmd := &cobra.Command{
		Use:   "run [pre-create|pre-modify|commit-msg]",
		Short: "Run trusted matching hooks against current workspace changes",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			evName := string(hooks.EventPreCreate)
			if len(args) == 1 {
				evName = args[0]
			}
			ev, ok := hooks.ParseEvent(evName)
			if !ok {
				return userError("invalid_args", fmt.Sprintf("unknown hook event %q", evName), "Use pre-create, pre-modify, or commit-msg.")
			}
			return r.runHooksManual(cmd.Context(), *opts, ev, runMsg)
		},
	}
	runCmd.Flags().StringVarP(&runMsg, "message", "m", "", "changeset message to pass as GS_MESSAGE (for commit-msg hooks)")

	hooksCmd.AddCommand(statusCmd, trustCmd, untrustCmd, runCmd)
	return hooksCmd
}

func (r Runner) trustedHooksPath() string {
	return filepath.Join(filepath.Dir(r.userConfigPath()), "trusted_hooks.json")
}

func (r Runner) loadTrustedHooks() (trustedHooksStore, error) {
	p := r.trustedHooksPath()
	raw, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return trustedHooksStore{Workspaces: map[string]map[string]string{}}, nil
	}
	if err != nil {
		return trustedHooksStore{}, err
	}
	var store trustedHooksStore
	if err := json.Unmarshal(raw, &store); err != nil {
		return trustedHooksStore{Workspaces: map[string]map[string]string{}}, nil
	}
	if store.Workspaces == nil {
		store.Workspaces = map[string]map[string]string{}
	}
	return store, nil
}

func (r Runner) saveTrustedHooks(store trustedHooksStore) error {
	p := r.trustedHooksPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func canonicalWorkspaceKey(root string) (string, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	}
	return abs, nil
}

func isHooksConfigPath(p string) bool {
	cleaned := path.Clean(strings.ReplaceAll(strings.TrimSpace(p), "\\", "/"))
	return path.Base(cleaned) == "hooks.yaml" && path.Base(path.Dir(cleaned)) == ".gitslice"
}

func folderForHooksPath(p string) string {
	cleaned := path.Clean(strings.ReplaceAll(strings.TrimSpace(p), "\\", "/"))
	dir := path.Dir(path.Dir(cleaned))
	if dir == "." || dir == "/" {
		return ""
	}
	return dir
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (r Runner) loadWorkspaceBaseSnapshotForHooks(ws WorkspaceConfig) (BaseSnapshot, error) {
	if lazy, err := r.currentLazyWorkspace(); err != nil {
		return BaseSnapshot{}, err
	} else if lazy != nil {
		manifest, err := lazy.baseManifest()
		if err != nil {
			return BaseSnapshot{}, err
		}
		return manifestSnapshot(manifest), nil
	}
	return r.readBaseSnapshot()
}

func (r Runner) discoverBaseHookFiles(
	ctx context.Context,
	repo corev1.RepositoryServiceClient,
	cache *clientcache.ObjectCache,
	root string,
	base BaseSnapshot,
) ([]discoveredHookFile, error) {
	var cfgPaths []string
	for p := range base.Files {
		if isHooksConfigPath(p) {
			cfgPaths = append(cfgPaths, p)
		}
	}
	if len(cfgPaths) == 0 {
		return nil, nil
	}
	sort.Strings(cfgPaths)

	wsKey, err := canonicalWorkspaceKey(root)
	if err != nil {
		return nil, err
	}
	trustStore, err := r.loadTrustedHooks()
	if err != nil {
		return nil, err
	}
	trustedMap := trustStore.Workspaces[wsKey]

	out := make([]discoveredHookFile, 0, len(cfgPaths))
	for _, cfgPath := range cfgPaths {
		bf := base.Files[cfgPath]
		data, exists, err := r.remoteFileBytes(ctx, repo, cache, base.CommitID, bf, true)
		if err != nil {
			out = append(out, discoveredHookFile{
				Path:  cfgPath,
				Dir:   folderForHooksPath(cfgPath),
				Error: err.Error(),
			})
			continue
		}
		if !exists {
			continue
		}
		hash := sha256Hex(data)
		dir := folderForHooksPath(cfgPath)
		parsed, parseErr := hooks.Parse(dir, data)
		item := discoveredHookFile{
			Path:    cfgPath,
			Dir:     dir,
			Hash:    hash,
			File:    parsed,
			Trusted: trustedMap != nil && trustedMap[cfgPath] == hash,
		}
		if parseErr != nil {
			item.Error = parseErr.Error()
		}
		out = append(out, item)
	}
	return out, nil
}

func (r Runner) runHooksStatus(ctx context.Context, opts commandOptions) error {
	ws, err := r.readWorkspaceConfig()
	if err != nil {
		return err
	}
	root, err := r.workspaceRoot()
	if err != nil {
		return err
	}
	base, err := r.loadWorkspaceBaseSnapshotForHooks(ws)
	if err != nil {
		return err
	}
	cache, err := r.objectCache()
	if err != nil {
		return err
	}
	var repo corev1.RepositoryServiceClient
	if cfg, cfgErr := r.readUserConfig(); cfgErr == nil {
		if conn, dialErr := r.dialServer(ctx, cfg.ServerAddr); dialErr == nil {
			defer conn.Close()
			repo = corev1.NewRepositoryServiceClient(conn)
			ctx = authContext(ctx, cfg)
		}
	}
	files, err := r.discoverBaseHookFiles(ctx, repo, cache, root, base)
	if err != nil {
		return err
	}
	out := hooksStatusOutput{
		Workspace: root,
		Configs:   make([]hooksConfigStatusOut, 0, len(files)),
	}
	for _, f := range files {
		entry := hooksConfigStatusOut{
			Path:    f.Path,
			Dir:     f.Dir,
			Hash:    f.Hash,
			Trusted: f.Trusted,
			Error:   f.Error,
		}
		if f.File != nil {
			for _, h := range f.File.Hooks {
				entry.Hooks = append(entry.Hooks, h.Name)
			}
		}
		out.Configs = append(out.Configs, entry)
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	if len(out.Configs) == 0 {
		fmt.Fprintln(r.Stdout, "no .gitslice/hooks.yaml files in workspace base")
		return nil
	}
	for _, c := range out.Configs {
		state := "untrusted"
		if c.Trusted {
			state = "trusted"
		}
		if c.Error != "" {
			fmt.Fprintf(r.Stdout, "%s  invalid (%s)\n", c.Path, c.Error)
			continue
		}
		fmt.Fprintf(r.Stdout, "%s  %s  hooks: %s\n", c.Path, state, strings.Join(c.Hooks, ", "))
	}
	return nil
}

func (r Runner) runHooksTrust(ctx context.Context, opts commandOptions) error {
	ws, err := r.readWorkspaceConfig()
	if err != nil {
		return err
	}
	root, err := r.workspaceRoot()
	if err != nil {
		return err
	}
	base, err := r.loadWorkspaceBaseSnapshotForHooks(ws)
	if err != nil {
		return err
	}
	cache, err := r.objectCache()
	if err != nil {
		return err
	}
	var repo corev1.RepositoryServiceClient
	if cfg, cfgErr := r.readUserConfig(); cfgErr == nil {
		if conn, dialErr := r.dialServer(ctx, cfg.ServerAddr); dialErr == nil {
			defer conn.Close()
			repo = corev1.NewRepositoryServiceClient(conn)
			ctx = authContext(ctx, cfg)
		}
	}
	files, err := r.discoverBaseHookFiles(ctx, repo, cache, root, base)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return userError("hooks_not_found", "no .gitslice/hooks.yaml files found in workspace base",
			"Land a .gitslice/hooks.yaml file first (hooks are read from the landed base snapshot, never unreviewed local edits).")
	}
	for _, f := range files {
		if f.Error != "" {
			return userError("invalid_hooks_config", fmt.Sprintf("cannot trust invalid %s: %s", f.Path, f.Error), "Run 'gs validate' to fix the config.")
		}
	}
	wsKey, err := canonicalWorkspaceKey(root)
	if err != nil {
		return err
	}
	store, err := r.loadTrustedHooks()
	if err != nil {
		return err
	}
	trusted := make(map[string]string, len(files))
	for _, f := range files {
		trusted[f.Path] = f.Hash
	}
	store.Workspaces[wsKey] = trusted
	if err := r.saveTrustedHooks(store); err != nil {
		return err
	}
	out := hooksStatusOutput{
		Workspace: root,
		Configs:   make([]hooksConfigStatusOut, 0, len(files)),
	}
	for _, f := range files {
		entry := hooksConfigStatusOut{Path: f.Path, Dir: f.Dir, Hash: f.Hash, Trusted: true}
		if f.File != nil {
			for _, h := range f.File.Hooks {
				entry.Hooks = append(entry.Hooks, h.Name)
			}
		}
		out.Configs = append(out.Configs, entry)
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, out)
	}
	if !opts.Quiet {
		for _, c := range out.Configs {
			fmt.Fprintf(r.Stdout, "trusted %s (%s)\n", c.Path, strings.Join(c.Hooks, ", "))
		}
	}
	return nil
}

func (r Runner) runHooksUntrust(opts commandOptions) error {
	root, err := r.workspaceRoot()
	if err != nil {
		return err
	}
	wsKey, err := canonicalWorkspaceKey(root)
	if err != nil {
		return err
	}
	store, err := r.loadTrustedHooks()
	if err != nil {
		return err
	}
	delete(store.Workspaces, wsKey)
	if err := r.saveTrustedHooks(store); err != nil {
		return err
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, map[string]any{"workspace": root, "trusted": false})
	}
	if !opts.Quiet {
		fmt.Fprintf(r.Stdout, "untrusted local hooks for %s\n", root)
	}
	return nil
}

func (r Runner) runHooksManual(ctx context.Context, opts commandOptions, event hooks.Event, message string) error {
	cfg, ws, _, err := r.loadLocalState()
	if err != nil {
		return err
	}
	root, err := r.workspaceRoot()
	if err != nil {
		return err
	}
	base, err := r.loadWorkspaceBaseSnapshotForHooks(ws)
	if err != nil {
		return err
	}
	conn, err := r.dialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()

	var changedPaths []string
	if _, source, isLazy, lazyErr := r.lazyLayerEditSourceFor(ws, nil); lazyErr == nil && isLazy {
		found, _, scanErr := r.snapshotEditsFromSourceWithStats(ctx, conn, cfg, ws, source, BaseSnapshot{}, false, defaultCaptureHashConcurrency(), defaultUploadConcurrency(), nil)
		if scanErr != nil {
			return scanErr
		}
		changedPaths = editSlicePaths(found.edits)
	} else {
		edits, _, scanErr := r.snapshotEditsAgainstBase(ctx, conn, cfg, ws, base, false)
		if scanErr != nil {
			return scanErr
		}
		changedPaths = editSlicePaths(edits)
	}

	ran, _, err := r.runWorkspaceHooks(ctx, opts, conn, cfg, ws, root, base, []hooks.Event{event}, changedPaths, message, false)
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, map[string]any{"event": string(event), "ran": ran})
	}
	if !opts.Quiet && ran == 0 {
		fmt.Fprintf(r.Stdout, "no trusted %s hooks matched\n", event)
	}
	return nil
}

func editSlicePaths(edits []*corev1.FileEdit) []string {
	out := make([]string, 0, len(edits))
	seen := make(map[string]struct{}, len(edits))
	for _, e := range edits {
		if e == nil || e.GetPath() == "" {
			continue
		}
		if _, dup := seen[e.GetPath()]; dup {
			continue
		}
		seen[e.GetPath()] = struct{}{}
		out = append(out, e.GetPath())
	}
	sort.Strings(out)
	return out
}

// runWorkspaceHooks discovers landed base .gitslice/hooks.yaml files and runs
// every trusted hook matching events and changedPaths. It returns how many
// hooks executed and whether any executed hook had autofix=true.
func (r Runner) runWorkspaceHooks(
	ctx context.Context,
	opts commandOptions,
	conn *grpc.ClientConn,
	cfg UserConfig,
	ws WorkspaceConfig,
	root string,
	base BaseSnapshot,
	events []hooks.Event,
	changedPaths []string,
	message string,
	noVerify bool,
) (ranCount int, autofixRan bool, err error) {
	if noVerify || len(events) == 0 {
		return 0, false, nil
	}
	hasAny := false
	for p := range base.Files {
		if isHooksConfigPath(p) {
			hasAny = true
			break
		}
	}
	if !hasAny {
		return 0, false, nil
	}
	cache, err := r.objectCache()
	if err != nil {
		return 0, false, err
	}
	var repo corev1.RepositoryServiceClient
	callCtx := ctx
	if conn != nil {
		repo = corev1.NewRepositoryServiceClient(conn)
		callCtx = authContext(ctx, cfg)
	}
	files, err := r.discoverBaseHookFiles(callCtx, repo, cache, root, base)
	if err != nil {
		return 0, false, err
	}
	if len(files) == 0 {
		return 0, false, nil
	}

	absRoot, err := filepath.Abs(root)
	if err != nil {
		return 0, false, err
	}

	untrustedWarned := map[string]bool{}
	for _, ev := range events {
		for _, f := range files {
			if f.Error != "" || f.File == nil {
				continue
			}
			matched := f.File.Match(ev, changedPaths)
			if len(matched) == 0 {
				continue
			}
			if !f.Trusted {
				if !untrustedWarned[f.Path] && !opts.Quiet {
					untrustedWarned[f.Path] = true
					fmt.Fprintf(r.stderr(), "hooks: %s is not trusted (or changed since trust); run 'gs hooks trust' to enable local hooks\n", f.Path)
				}
				continue
			}
			for _, m := range matched {
				workDir := resolveHookWorkDir(ws, absRoot, m.Dir, m.Hook.WorkingDir)
				relFiles := make([]string, 0, len(m.MatchedPaths))
				for _, sp := range m.MatchedPaths {
					if rel, relErr := workspaceRelPath(ws, sp); relErr == nil && rel != "" {
						relFiles = append(relFiles, rel)
					} else {
						relFiles = append(relFiles, strings.TrimPrefix(sp, "/"))
					}
				}
				timeout := m.Hook.Timeout
				if timeout <= 0 {
					timeout = hooks.DefaultTimeout
				}
				runCtx, cancel := context.WithTimeout(ctx, timeout)
				cmd := exec.CommandContext(runCtx, "sh", "-c", m.Hook.Run)
				cmd.Dir = workDir
				cmd.Env = append(os.Environ(),
					"GS_HOOK_EVENT="+string(ev),
					"GS_HOOK_NAME="+m.Hook.Name,
					"GS_WORKSPACE_ROOT="+absRoot,
					"GS_CHANGED_FILES="+strings.Join(relFiles, "\n"),
					"GS_MESSAGE="+message,
				)
				var combined bytes.Buffer
				cmd.Stdout = &combined
				cmd.Stderr = &combined
				runErr := cmd.Run()
				cancel()
				if runErr != nil {
					snippet := strings.TrimSpace(combined.String())
					if len(snippet) > 1024 {
						snippet = snippet[:1024] + "..."
					}
					msg := fmt.Sprintf("hook %q (%s) failed: %v", m.Hook.Name, ev, runErr)
					if snippet != "" {
						msg += "\n" + snippet
					}
					return ranCount, autofixRan, userError("hook_failed", msg, "Fix the hook failure or pass --no-verify to bypass local hooks.")
				}
				ranCount++
				if m.Hook.Autofix {
					autofixRan = true
				}
			}
		}
	}
	return ranCount, autofixRan, nil
}

func resolveHookWorkDir(ws WorkspaceConfig, absRoot, folderDir, hookWorkingDir string) string {
	dir := absRoot
	if rel, err := workspaceRelPath(ws, folderDir); err == nil && rel != "" && rel != "." {
		candidate := filepath.Join(absRoot, filepath.FromSlash(rel))
		if isInsideRoot(absRoot, candidate) {
			if info, statErr := os.Stat(candidate); statErr == nil && info.IsDir() {
				dir = candidate
			}
		}
	}
	if hookWorkingDir != "" {
		candidate := filepath.Join(dir, filepath.FromSlash(hookWorkingDir))
		if isInsideRoot(absRoot, candidate) {
			if info, statErr := os.Stat(candidate); statErr == nil && info.IsDir() {
				dir = candidate
			}
		}
	}
	return dir
}

func isInsideRoot(absRoot, candidate string) bool {
	rel, err := filepath.Rel(absRoot, candidate)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

package hooks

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
	"path/filepath"
	"sort"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/gitslicecfg"
	hookcontract "gitslice.io/gitslice/contracts/hooks"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// TrustStore holds per-workspace and per-slice trusted hook config content
// hashes (.gitslice/config.yaml or legacy .gitslice/hooks.yaml).
type TrustStore struct {
	// Workspaces maps absWorkspaceRoot -> configSlicePath -> sha256Hex.
	Workspaces map[string]map[string]string `json:"workspaces"`
	// Slices maps canonical "account/slice" -> configSlicePath -> sha256Hex.
	Slices map[string]map[string]string `json:"slices,omitempty"`
}

// DiscoveredFile represents a hook config file (.gitslice/config.yaml with a
// hooks section, or legacy .gitslice/hooks.yaml) discovered in the workspace's
// landed base snapshot along with its parse and trust state.
type DiscoveredFile struct {
	Path       string
	Dir        string
	Hash       string
	File       *hookcontract.File
	Trusted    bool
	TrustScope string
	Error      string
}

// TrustedHooksPath returns the path to the per-user trusted_hooks.json store.
func TrustedHooksPath(app clibase.App) string {
	return filepath.Join(filepath.Dir(app.UserConfigPath()), "trusted_hooks.json")
}

// LoadTrustedHooks loads the user's trusted hooks store from disk.
func LoadTrustedHooks(app clibase.App) (TrustStore, error) {
	p := TrustedHooksPath(app)
	raw, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return TrustStore{
			Workspaces: map[string]map[string]string{},
			Slices:     map[string]map[string]string{},
		}, nil
	}
	if err != nil {
		return TrustStore{}, err
	}
	var store TrustStore
	if err := json.Unmarshal(raw, &store); err != nil {
		return TrustStore{
			Workspaces: map[string]map[string]string{},
			Slices:     map[string]map[string]string{},
		}, nil
	}
	if store.Workspaces == nil {
		store.Workspaces = map[string]map[string]string{}
	}
	if store.Slices == nil {
		store.Slices = map[string]map[string]string{}
	}
	return store, nil
}

// SaveTrustedHooks atomically writes store to the user's trusted_hooks.json file.
func SaveTrustedHooks(app clibase.App, store TrustStore) error {
	p := TrustedHooksPath(app)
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

func canonicalSliceKey(account, slice string) string {
	account = strings.TrimSpace(account)
	slice = strings.TrimSpace(slice)
	if account == "" || slice == "" {
		return ""
	}
	return account + "/" + slice
}

func parseExplicitSliceKey(raw string) (account, slice, key string, ok bool) {
	trimmed := strings.Trim(strings.TrimSpace(raw), "/")
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n\\") {
		return "", "", "", false
	}
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 {
		return "", "", "", false
	}
	account = strings.TrimSpace(parts[0])
	slice = strings.TrimSpace(parts[1])
	if account == "" || slice == "" || account == "." || account == ".." || slice == "." || slice == ".." {
		return "", "", "", false
	}
	return account, slice, account + "/" + slice, true
}

// IsHooksConfigPath reports whether p is a unified .gitslice/config.yaml or
// legacy .gitslice/hooks.yaml path.
func IsHooksConfigPath(p string) bool {
	return hookcontract.IsConfigPath(p)
}

// FolderForHooksPath returns the owning slice folder for a .gitslice/config.yaml
// or legacy .gitslice/hooks.yaml path.
func FolderForHooksPath(p string) string {
	dir := gitslicecfg.ConfigDir(p, hookcontract.ConfigName)
	if dir == "." || dir == "/" {
		return ""
	}
	return dir
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func loadBaseSnapshot(deps Deps, root string, ws workspace.Config) (workspace.BaseSnapshot, error) {
	if deps.LoadBaseSnapshot != nil {
		return deps.LoadBaseSnapshot(ws)
	}
	return workspace.ReadBaseSnapshot(root)
}

func readRemoteFileBytes(
	deps Deps,
	ctx context.Context,
	repo corev1.RepositoryServiceClient,
	cache *clientcache.ObjectCache,
	commitID string,
	file workspace.BaseSnapshotFile,
	exists bool,
) ([]byte, bool, error) {
	if deps.RemoteFileBytes != nil {
		return deps.RemoteFileBytes(ctx, repo, cache, commitID, file, exists)
	}
	if !exists {
		return nil, false, nil
	}
	if file.ContentHash != "" && cache.Exists(file.ContentHash) {
		data, err := cache.Read(file.ContentHash)
		if err != nil {
			return nil, false, err
		}
		if got := objectid.RawContentHash(data); got != file.ContentHash {
			return nil, false, fmt.Errorf("cached content hash mismatch for %s: got %s, want %s", file.Path, got, file.ContentHash)
		}
		return data, true, nil
	}
	if repo == nil {
		return nil, false, fmt.Errorf("cached blob missing for %s and repository server is unavailable", file.Path)
	}
	read, err := repo.ReadFile(ctx, &corev1.ReadFileRequest{CommitId: commitID, Path: file.Path})
	if grpcstatus.Code(err) == codes.NotFound {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	cached, err := cache.PutBytes(read.Data)
	if err != nil {
		return nil, false, err
	}
	if file.ContentHash != "" && cached.ContentHash != file.ContentHash {
		return nil, false, fmt.Errorf("remote content hash mismatch for %s: got %s, want %s", file.Path, cached.ContentHash, file.ContentHash)
	}
	return read.Data, true, nil
}

// DiscoverBaseHookFiles finds and parses every .gitslice/config.yaml in base
// that defines a hooks section, and annotates each entry with its
// per-workspace or per-slice trust state.
func DiscoverBaseHookFiles(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	repo corev1.RepositoryServiceClient,
	cache *clientcache.ObjectCache,
	root string,
	base workspace.BaseSnapshot,
) ([]DiscoveredFile, error) {
	wsKey := ""
	sliceKey := ""
	if strings.TrimSpace(root) != "" {
		var err error
		wsKey, err = canonicalWorkspaceKey(root)
		if err != nil {
			return nil, err
		}
		var ws workspace.Config
		if err := workspace.ReadJSONFile(filepath.Join(root, ".gs", "slice.json"), &ws); err == nil {
			sliceKey = canonicalSliceKey(ws.Account, ws.Slice)
		}
	}
	return discoverBaseHookFilesWithKeys(app, deps, ctx, repo, cache, wsKey, sliceKey, base)
}

func discoverBaseHookFilesWithKeys(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	repo corev1.RepositoryServiceClient,
	cache *clientcache.ObjectCache,
	wsKey string,
	sliceKey string,
	base workspace.BaseSnapshot,
) ([]DiscoveredFile, error) {
	byDir := map[string]string{}
	for p := range base.Files {
		if !gitslicecfg.IsUnifiedConfigPath(p) {
			continue
		}
		byDir[FolderForHooksPath(p)] = p
	}
	if len(byDir) == 0 {
		return nil, nil
	}
	dirs := make([]string, 0, len(byDir))
	for dir := range byDir {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)

	trustStore, err := LoadTrustedHooks(app)
	if err != nil {
		return nil, err
	}
	var trustedWS map[string]string
	if wsKey != "" {
		trustedWS = trustStore.Workspaces[wsKey]
	}
	var trustedSlice map[string]string
	if sliceKey != "" {
		trustedSlice = trustStore.Slices[sliceKey]
	}
	trustCheck := func(cfgPath, hash string) (bool, string) {
		if trustedWS != nil && trustedWS[cfgPath] == hash {
			return true, "workspace"
		}
		if trustedSlice != nil && trustedSlice[cfgPath] == hash {
			return true, "slice"
		}
		return false, ""
	}

	out := make([]DiscoveredFile, 0, len(dirs))
	for _, dir := range dirs {
		cfgPath := byDir[dir]
		bf := base.Files[cfgPath]
		data, exists, readErr := readRemoteFileBytes(deps, ctx, repo, cache, base.CommitID, bf, true)
		if readErr != nil {
			out = append(out, DiscoveredFile{
				Path:  cfgPath,
				Dir:   dir,
				Error: readErr.Error(),
			})
			continue
		}
		if !exists {
			continue
		}
		parsed, present, parseErr := hookcontract.ParseFile(cfgPath, data)
		if parseErr != nil {
			hash := sha256Hex(data)
			trusted, scope := trustCheck(cfgPath, hash)
			out = append(out, DiscoveredFile{
				Path:       cfgPath,
				Dir:        dir,
				Hash:       hash,
				Trusted:    trusted,
				TrustScope: scope,
				Error:      parseErr.Error(),
			})
			continue
		}
		if !present {
			continue
		}
		hash := sha256Hex(data)
		trusted, scope := trustCheck(cfgPath, hash)
		out = append(out, DiscoveredFile{
			Path:       cfgPath,
			Dir:        dir,
			Hash:       hash,
			File:       parsed,
			Trusted:    trusted,
			TrustScope: scope,
		})
	}
	return out, nil
}

// TrustStatus inspects the current workspace base snapshot and returns the
// discovered .gitslice/hooks.yaml files and their trust status.
func TrustStatus(app clibase.App, deps Deps, ctx context.Context) (StatusOutput, error) {
	ws, err := app.ReadWorkspaceConfig()
	if err != nil {
		return StatusOutput{}, err
	}
	root, err := workspaceRootFrom(app.Cwd())
	if err != nil {
		return StatusOutput{}, err
	}
	base, err := loadBaseSnapshot(deps, root, ws)
	if err != nil {
		return StatusOutput{}, err
	}
	cache, err := deps.objectCache()
	if err != nil {
		return StatusOutput{}, err
	}
	var repo corev1.RepositoryServiceClient
	if cfg, cfgErr := app.ReadUserConfig(); cfgErr == nil {
		if conn, dialErr := app.DialServer(ctx, cfg.ServerAddr); dialErr == nil && conn != nil {
			defer conn.Close()
			repo = corev1.NewRepositoryServiceClient(conn)
			ctx = deps.authContext(ctx, cfg)
		}
	}
	files, err := DiscoverBaseHookFiles(app, deps, ctx, repo, cache, root, base)
	if err != nil {
		return StatusOutput{}, err
	}
	out := StatusOutput{
		Workspace: root,
		Slice:     canonicalSliceKey(ws.Account, ws.Slice),
		Configs:   make([]ConfigStatusOut, 0, len(files)),
	}
	for _, f := range files {
		entry := ConfigStatusOut{
			Path:       f.Path,
			Dir:        f.Dir,
			Hash:       f.Hash,
			Trusted:    f.Trusted,
			TrustScope: f.TrustScope,
			Error:      f.Error,
		}
		if f.File != nil {
			for _, h := range f.File.Hooks {
				entry.Hooks = append(entry.Hooks, h.Name)
			}
		}
		out.Configs = append(out.Configs, entry)
	}
	return out, nil
}

// RunStatus executes `gs hooks` / `gs hooks status`.
func RunStatus(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options) error {
	out, err := TrustStatus(app, deps, ctx)
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	if len(out.Configs) == 0 {
		fmt.Fprintln(app.Stdout(), "no .gitslice/hooks.yaml files in workspace base")
		return nil
	}
	for _, c := range out.Configs {
		state := "untrusted"
		if c.Trusted {
			if c.TrustScope == "slice" {
				state = "trusted (slice)"
			} else {
				state = "trusted"
			}
		}
		if c.Error != "" {
			fmt.Fprintf(app.Stdout(), "%s  invalid (%s)\n", c.Path, c.Error)
			continue
		}
		fmt.Fprintf(app.Stdout(), "%s  %s  hooks: %s\n", c.Path, state, strings.Join(c.Hooks, ", "))
	}
	return nil
}

// TrustedWorkspaceBaseHookPaths reports which valid landed base hook config
// files in root are already trusted (by workspace or slice-level hash).
func TrustedWorkspaceBaseHookPaths(app clibase.App, deps Deps, ctx context.Context, root string) (map[string]bool, error) {
	var ws workspace.Config
	if err := workspace.ReadJSONFile(filepath.Join(root, ".gs", "slice.json"), &ws); err != nil {
		return nil, err
	}
	base, err := loadBaseSnapshot(deps, root, ws)
	if err != nil {
		return nil, err
	}
	cache, err := deps.objectCache()
	if err != nil {
		return nil, err
	}
	var repo corev1.RepositoryServiceClient
	if cfg, cfgErr := app.ReadUserConfig(); cfgErr == nil {
		if conn, dialErr := app.DialServer(ctx, cfg.ServerAddr); dialErr == nil && conn != nil {
			defer conn.Close()
			repo = corev1.NewRepositoryServiceClient(conn)
			ctx = deps.authContext(ctx, cfg)
		}
	}
	files, err := DiscoverBaseHookFiles(app, deps, ctx, repo, cache, root, base)
	if err != nil {
		return nil, err
	}
	trusted := make(map[string]bool, len(files))
	for _, f := range files {
		if f.Error == "" && f.Trusted {
			trusted[f.Path] = true
		}
	}
	return trusted, nil
}

// TrustWorkspaceBaseHooks discovers and trusts all valid landed base
// .gitslice/hooks.yaml files in root, returning their slice paths.
func TrustWorkspaceBaseHooks(app clibase.App, deps Deps, ctx context.Context, root string) ([]string, error) {
	ws, err := app.ReadWorkspaceConfig()
	if err != nil {
		return nil, err
	}
	base, err := loadBaseSnapshot(deps, root, ws)
	if err != nil {
		return nil, err
	}
	cache, err := deps.objectCache()
	if err != nil {
		return nil, err
	}
	var repo corev1.RepositoryServiceClient
	if cfg, cfgErr := app.ReadUserConfig(); cfgErr == nil {
		if conn, dialErr := app.DialServer(ctx, cfg.ServerAddr); dialErr == nil && conn != nil {
			defer conn.Close()
			repo = corev1.NewRepositoryServiceClient(conn)
			ctx = deps.authContext(ctx, cfg)
		}
	}
	files, err := DiscoverBaseHookFiles(app, deps, ctx, repo, cache, root, base)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, nil
	}
	for _, f := range files {
		if f.Error != "" {
			return nil, clibase.UserError("invalid_hooks_config", fmt.Sprintf("cannot trust invalid %s: %s", f.Path, f.Error), "Run 'gs validate' to fix the config.")
		}
	}
	wsKey, err := canonicalWorkspaceKey(root)
	if err != nil {
		return nil, err
	}
	store, err := LoadTrustedHooks(app)
	if err != nil {
		return nil, err
	}
	trusted := make(map[string]string, len(files))
	paths := make([]string, 0, len(files))
	for _, f := range files {
		trusted[f.Path] = f.Hash
		paths = append(paths, f.Path)
	}
	store.Workspaces[wsKey] = trusted
	if err := SaveTrustedHooks(app, store); err != nil {
		return nil, err
	}
	return paths, nil
}

// RunTrust executes `gs hooks trust` for the current workspace.
func RunTrust(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options) error {
	return RunTrustWithSlice(app, deps, ctx, opts, "")
}

// RunTrustWithSlice executes `gs hooks trust [--slice <account/slice>]`.
// When rawSlice is empty, trust is recorded for the current workspace only.
// When rawSlice is set, trust is recorded per slice in trusted_hooks.json,
// pinned to each config file's SHA-256 content hash so future workspaces for
// that slice trust unchanged configs automatically and re-prompt if any hash
// changes.
func RunTrustWithSlice(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, rawSlice string) error {
	rawSlice = strings.TrimSpace(rawSlice)
	if rawSlice != "" {
		return runTrustSlice(app, deps, ctx, opts, rawSlice)
	}
	ws, err := app.ReadWorkspaceConfig()
	if err != nil {
		return err
	}
	root, err := workspaceRootFrom(app.Cwd())
	if err != nil {
		return err
	}
	base, err := loadBaseSnapshot(deps, root, ws)
	if err != nil {
		return err
	}
	cache, err := deps.objectCache()
	if err != nil {
		return err
	}
	var repo corev1.RepositoryServiceClient
	if cfg, cfgErr := app.ReadUserConfig(); cfgErr == nil {
		if conn, dialErr := app.DialServer(ctx, cfg.ServerAddr); dialErr == nil && conn != nil {
			defer conn.Close()
			repo = corev1.NewRepositoryServiceClient(conn)
			ctx = deps.authContext(ctx, cfg)
		}
	}
	files, err := DiscoverBaseHookFiles(app, deps, ctx, repo, cache, root, base)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return clibase.UserError("hooks_not_found", "no .gitslice/hooks.yaml files found in workspace base",
			"Land a .gitslice/hooks.yaml file first (hooks are read from the landed base snapshot, never unreviewed local edits).")
	}
	for _, f := range files {
		if f.Error != "" {
			return clibase.UserError("invalid_hooks_config", fmt.Sprintf("cannot trust invalid %s: %s", f.Path, f.Error), "Run 'gs validate' to fix the config.")
		}
	}
	wsKey, err := canonicalWorkspaceKey(root)
	if err != nil {
		return err
	}
	store, err := LoadTrustedHooks(app)
	if err != nil {
		return err
	}
	trusted := make(map[string]string, len(files))
	for _, f := range files {
		trusted[f.Path] = f.Hash
	}
	store.Workspaces[wsKey] = trusted
	if err := SaveTrustedHooks(app, store); err != nil {
		return err
	}
	out := StatusOutput{
		Workspace: root,
		Slice:     canonicalSliceKey(ws.Account, ws.Slice),
		Configs:   make([]ConfigStatusOut, 0, len(files)),
	}
	for _, f := range files {
		entry := ConfigStatusOut{Path: f.Path, Dir: f.Dir, Hash: f.Hash, Trusted: true, TrustScope: "workspace"}
		if f.File != nil {
			for _, h := range f.File.Hooks {
				entry.Hooks = append(entry.Hooks, h.Name)
			}
		}
		out.Configs = append(out.Configs, entry)
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if !opts.Quiet {
		for _, c := range out.Configs {
			fmt.Fprintf(app.Stdout(), "trusted %s (%s)\n", c.Path, strings.Join(c.Hooks, ", "))
		}
	}
	return nil
}

func runTrustSlice(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, rawSlice string) error {
	var files []DiscoveredFile
	var sliceKey string
	usedLocalWorkspace := false

	// Prefer the current workspace's landed base snapshot if it matches rawSlice
	// (avoids redundant RPCs and works offline with a warm cache).
	if ws, wsErr := app.ReadWorkspaceConfig(); wsErr == nil {
		wsSliceKey := canonicalSliceKey(ws.Account, ws.Slice)
		_, _, parsedKey, parsedOK := parseExplicitSliceKey(rawSlice)
		matchesWS := (parsedOK && parsedKey == wsSliceKey) ||
			(!strings.Contains(rawSlice, "/") && strings.TrimSpace(rawSlice) == strings.TrimSpace(ws.Slice) && wsSliceKey != "")
		if matchesWS {
			root, rootErr := workspaceRootFrom(app.Cwd())
			if rootErr != nil {
				return rootErr
			}
			base, baseErr := loadBaseSnapshot(deps, root, ws)
			if baseErr != nil {
				return baseErr
			}
			cache, cacheErr := deps.objectCache()
			if cacheErr != nil {
				return cacheErr
			}
			var repo corev1.RepositoryServiceClient
			callCtx := ctx
			if cfg, cfgErr := app.ReadUserConfig(); cfgErr == nil {
				if conn, dialErr := app.DialServer(ctx, cfg.ServerAddr); dialErr == nil && conn != nil {
					defer conn.Close()
					repo = corev1.NewRepositoryServiceClient(conn)
					callCtx = deps.authContext(ctx, cfg)
				}
			}
			discovered, dErr := DiscoverBaseHookFiles(app, deps, callCtx, repo, cache, root, base)
			if dErr != nil {
				return dErr
			}
			files = discovered
			sliceKey = wsSliceKey
			usedLocalWorkspace = true
		}
	}

	if !usedLocalWorkspace {
		var err error
		sliceKey, files, err = discoverRemoteSliceHookFiles(app, deps, ctx, rawSlice)
		if err != nil {
			return err
		}
	}

	if len(files) == 0 {
		return clibase.UserError("hooks_not_found", fmt.Sprintf("no .gitslice/hooks.yaml files found in landed snapshot for %s", sliceKey),
			"Land a .gitslice/config.yaml with a hooks section first (hooks are read from landed snapshots, never unreviewed local edits).")
	}
	for _, f := range files {
		if f.Error != "" {
			return clibase.UserError("invalid_hooks_config", fmt.Sprintf("cannot trust invalid %s: %s", f.Path, f.Error), "Run 'gs validate' to fix the config.")
		}
	}
	store, err := LoadTrustedHooks(app)
	if err != nil {
		return err
	}
	trusted := make(map[string]string, len(files))
	for _, f := range files {
		trusted[f.Path] = f.Hash
	}
	store.Slices[sliceKey] = trusted
	if err := SaveTrustedHooks(app, store); err != nil {
		return err
	}
	out := StatusOutput{
		Slice:   sliceKey,
		Configs: make([]ConfigStatusOut, 0, len(files)),
	}
	for _, f := range files {
		entry := ConfigStatusOut{Path: f.Path, Dir: f.Dir, Hash: f.Hash, Trusted: true, TrustScope: "slice"}
		if f.File != nil {
			for _, h := range f.File.Hooks {
				entry.Hooks = append(entry.Hooks, h.Name)
			}
		}
		out.Configs = append(out.Configs, entry)
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if !opts.Quiet {
		for _, c := range out.Configs {
			fmt.Fprintf(app.Stdout(), "trusted %s for slice %s (%s)\n", c.Path, sliceKey, strings.Join(c.Hooks, ", "))
		}
	}
	return nil
}

func discoverRemoteSliceHookFiles(app clibase.App, deps Deps, ctx context.Context, rawSlice string) (string, []DiscoveredFile, error) {
	cache, err := deps.objectCache()
	if err != nil {
		return "", nil, err
	}
	var sliceKey string
	var files []DiscoveredFile
	err = app.WithSession(ctx, func(s clibase.Session) error {
		ref, rerr := s.ResolveSliceRef(rawSlice, false)
		if rerr != nil {
			return rerr
		}
		resolved, serr := s.Slice().ResolveSlice(s.Ctx(), &corev1.ResolveSliceRequest{Ref: ref})
		if serr != nil {
			return serr
		}
		account := clibase.FirstNonEmpty(resolved.GetRef().GetAccount(), ref.GetAccount())
		sliceName := clibase.FirstNonEmpty(resolved.GetRef().GetSlice(), ref.GetSlice())
		sliceKey = canonicalSliceKey(account, sliceName)
		if sliceKey == "" {
			return clibase.UserError("invalid_slice", fmt.Sprintf("invalid slice reference %q", rawSlice), "Use <account/slice>.")
		}
		commitID := resolved.GetHeadCommitId()
		if commitID == "" {
			headRef, gerr := s.Repository().GetRef(s.Ctx(), &corev1.GetRefRequest{
				RefName: model.DefaultTargetRef,
				Slice:   &corev1.SliceRef{Account: account, Slice: sliceName},
			})
			if gerr != nil {
				return gerr
			}
			commitID = headRef.GetCommitId()
		}
		virtualWS := workspace.Config{
			Account:       account,
			Slice:         sliceName,
			IncludedPaths: resolved.GetDefinition().GetIncludedPaths(),
		}
		remoteFiles, lerr := worktree.RemoteWorkspaceFiles(s.Ctx(), s.Repository(), virtualWS, commitID)
		if lerr != nil {
			return lerr
		}
		base := workspace.BaseSnapshot{
			CommitID: commitID,
			Files:    make(map[string]workspace.BaseSnapshotFile),
		}
		for p, rf := range remoteFiles {
			if gitslicecfg.IsUnifiedConfigPath(p) {
				base.Files[p] = rf.BaseSnapshotFile
			}
		}
		discovered, derr := discoverBaseHookFilesWithKeys(app, deps, s.Ctx(), s.Repository(), cache, "", sliceKey, base)
		if derr != nil {
			return derr
		}
		files = discovered
		return nil
	})
	return sliceKey, files, err
}

// RunUntrust executes `gs hooks untrust` for the current workspace.
func RunUntrust(app clibase.App, opts clibase.Options) error {
	return RunUntrustWithSlice(app, opts, "")
}

// RunUntrustWithSlice executes `gs hooks untrust [--slice <account/slice>]`.
func RunUntrustWithSlice(app clibase.App, opts clibase.Options, rawSlice string) error {
	rawSlice = strings.TrimSpace(rawSlice)
	if rawSlice != "" {
		_, _, sliceKey, ok := parseExplicitSliceKey(rawSlice)
		if !ok {
			if ws, wsErr := app.ReadWorkspaceConfig(); wsErr == nil && !strings.Contains(rawSlice, "/") && strings.TrimSpace(rawSlice) == strings.TrimSpace(ws.Slice) {
				sliceKey = canonicalSliceKey(ws.Account, ws.Slice)
				ok = sliceKey != ""
			}
		}
		if !ok {
			return clibase.UserError("invalid_slice", fmt.Sprintf("invalid slice reference %q", rawSlice), "Pass --slice <account/slice>.")
		}
		store, err := LoadTrustedHooks(app)
		if err != nil {
			return err
		}
		delete(store.Slices, sliceKey)
		if err := SaveTrustedHooks(app, store); err != nil {
			return err
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, UntrustOutput{Slice: sliceKey, Trusted: false})
		}
		if !opts.Quiet {
			fmt.Fprintf(app.Stdout(), "untrusted local hooks for slice %s\n", sliceKey)
		}
		return nil
	}
	root, err := workspaceRootFrom(app.Cwd())
	if err != nil {
		return err
	}
	wsKey, err := canonicalWorkspaceKey(root)
	if err != nil {
		return err
	}
	store, err := LoadTrustedHooks(app)
	if err != nil {
		return err
	}
	delete(store.Workspaces, wsKey)
	if err := SaveTrustedHooks(app, store); err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, UntrustOutput{Workspace: root, Trusted: false})
	}
	if !opts.Quiet {
		fmt.Fprintf(app.Stdout(), "untrusted local hooks for %s\n", root)
	}
	return nil
}

// RunManual executes `gs hooks run [pre-create|pre-modify|commit-msg]`.
func RunManual(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, event hookcontract.Event, message string) error {
	cfg, err := app.ReadUserConfig()
	if err != nil {
		return err
	}
	ws, err := app.ReadWorkspaceConfig()
	if err != nil {
		return err
	}
	root, err := workspaceRootFrom(app.Cwd())
	if err != nil {
		return err
	}
	var state workspace.State
	if err := workspace.ReadJSONFile(filepath.Join(root, ".gs", "state.json"), &state); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	base, err := loadBaseSnapshot(deps, root, ws)
	if err != nil {
		return err
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	if conn != nil {
		defer conn.Close()
	}
	if deps.ChangedPaths == nil {
		return clibase.UserError("unsupported", "workspace change scanner is not configured", "")
	}
	changedPaths, err := deps.ChangedPaths(ctx, conn, cfg, ws, base)
	if err != nil {
		return err
	}

	ran, _, err := RunLocalHooks(app, deps, ctx, opts, conn, cfg, ws, root, base, []hookcontract.Event{event}, changedPaths, message, false)
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, ManualRunOutput{Event: string(event), Ran: ran})
	}
	if !opts.Quiet && ran == 0 {
		fmt.Fprintf(app.Stdout(), "no trusted %s hooks matched\n", event)
	}
	return nil
}

// EditSlicePaths returns the sorted, deduplicated slice paths from edits.
func EditSlicePaths(edits []*corev1.FileEdit) []string {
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

// RunLocalHooks discovers landed base .gitslice/hooks.yaml files and runs
// every trusted hook matching events and changedPaths. It returns how many
// hooks executed and whether any executed hook had autofix=true.
func RunLocalHooks(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	opts clibase.Options,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	ws workspace.Config,
	root string,
	base workspace.BaseSnapshot,
	events []hookcontract.Event,
	changedPaths []string,
	message string,
	noVerify bool,
) (ranCount int, autofixRan bool, err error) {
	if noVerify || len(events) == 0 {
		return 0, false, nil
	}
	hasAny := false
	for p := range base.Files {
		if IsHooksConfigPath(p) {
			hasAny = true
			break
		}
	}
	if !hasAny {
		return 0, false, nil
	}
	cache, err := deps.objectCache()
	if err != nil {
		return 0, false, err
	}
	var repo corev1.RepositoryServiceClient
	callCtx := ctx
	if conn != nil {
		repo = corev1.NewRepositoryServiceClient(conn)
		callCtx = deps.authContext(ctx, cfg)
	}
	files, err := DiscoverBaseHookFiles(app, deps, callCtx, repo, cache, root, base)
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
					fmt.Fprintf(app.Stderr(), "hooks: %s is not trusted (or changed since trust); run 'gs hooks trust' to enable local hooks\n", f.Path)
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
					timeout = hookcontract.DefaultTimeout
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
					return ranCount, autofixRan, clibase.UserError("hook_failed", msg, "Fix the hook failure or pass --no-verify to bypass local hooks.")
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

func resolveHookWorkDir(ws workspace.Config, absRoot, folderDir, hookWorkingDir string) string {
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

func translateWorkspaceError(err error) error {
	if err == nil {
		return nil
	}
	var reserved *workspace.ReservedPathError
	if errors.As(err, &reserved) {
		return clibase.UserError("reserved_path", reserved.Error(), "Choose a path outside .gs.")
	}
	var damaged *workspace.DamagedError
	if errors.As(err, &damaged) {
		return clibase.UserError("workspace_damaged", damaged.Error(),
			"Restore .gs/slice.json, or move the files you want to keep out and run gs init <slice|account/slice> in a new empty directory.")
	}
	if errors.Is(err, workspace.ErrNotInWorkspace) {
		return clibase.UserError("not_in_workspace", "not in a gitslice workspace", "Run gs init <slice|account/slice>.")
	}
	var outside *workspace.OutsideSliceError
	if errors.As(err, &outside) {
		return clibase.UserError("outside_slice", outside.Error(), "Use a path under the workspace's bound slice.")
	}
	return err
}

func workspaceRootFrom(dir string) (string, error) {
	root, err := workspace.FindRoot(dir)
	return root, translateWorkspaceError(err)
}

func workspaceRelPath(ws workspace.Config, globalPath string) (string, error) {
	rel, err := workspace.RelPath(ws, globalPath)
	if err != nil {
		return "", translateWorkspaceError(err)
	}
	return rel, nil
}

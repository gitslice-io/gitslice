package workspace

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/warmcache"
	wsmeta "gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// ParseInitPositionalArgs parses the positional arguments for `gs init`.
func ParseInitPositionalArgs(args []string, changeset string) (sliceArg, dirArg string, err error) {
	hasChangeset := strings.TrimSpace(changeset) != ""
	switch len(args) {
	case 0:
		if !hasChangeset {
			return "", "", clibase.UserError("invalid_args", "init requires a slice argument", "Usage: gs init <slice|account/slice> [dir]  |  gs init --changeset <id-or-handle> [dir]")
		}
		return "", "", nil
	case 1:
		arg := strings.TrimSpace(args[0])
		if hasChangeset && IsExplicitInitDirArg(arg) {
			return "", arg, nil
		}
		return arg, "", nil
	case 2:
		return strings.TrimSpace(args[0]), strings.TrimSpace(args[1]), nil
	default:
		return "", "", clibase.UserError("invalid_args", "too many arguments", "Usage: gs init <slice|account/slice> [dir] [--changeset <id-or-handle>]")
	}
}

// IsExplicitInitDirArg reports whether arg explicitly looks like a directory
// path (., .., absolute, or ./ / ../ prefixed) rather than a slice handle.
func IsExplicitInitDirArg(arg string) bool {
	if arg == "." || arg == ".." {
		return true
	}
	if filepath.IsAbs(arg) || strings.HasPrefix(arg, "./") || strings.HasPrefix(arg, "../") {
		return true
	}
	return false
}

// PrepareInitDir makes dir (relative to cwd) ready for an eager gs init:
// created when missing, and required to be empty.
func PrepareInitDir(cwd, dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(cwd, dir)
	}
	dir = filepath.Clean(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", clibase.UserError("invalid_args", "cannot create "+dir+": "+err.Error(), "")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	if len(entries) > 0 {
		return "", clibase.UserError("invalid_args", dir+" is not empty", "gs init checks a slice out into an empty directory.")
	}
	return dir, nil
}

// Auto-sizing thresholds for `gs init` when neither --lazy nor --eager is given.
const (
	AutoLazyFileCountThreshold  int64 = 50_000
	AutoLazyTotalBytesThreshold int64 = 1 << 30 // 1 GiB
)

// ShouldAutoSelectLazyForSlice reports whether slice metadata exceeds the
// auto-sizing thresholds for automatically selecting a unified lazy mount.
func ShouldAutoSelectLazyForSlice(slice *corev1.Slice) bool {
	if slice == nil {
		return false
	}
	return slice.GetEstimatedFileCount() >= AutoLazyFileCountThreshold ||
		slice.GetEstimatedTotalBytes() >= AutoLazyTotalBytesThreshold
}

func shouldAutoSelectLazy(ctx context.Context, app clibase.App, deps Deps, sliceArg, changesetSelector string) (bool, int64, int64) {
	cfg, err := app.ReadUserConfig()
	if err != nil {
		return false, 0, 0
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return false, 0, 0
	}
	defer conn.Close()
	callCtx := deps.authContext(ctx, cfg)
	_, ref, err := ResolveInitChangesetTarget(app, deps, callCtx, cfg, conn, sliceArg, changesetSelector)
	if err != nil || ref == nil {
		return false, 0, 0
	}
	slice, err := corev1.NewSliceServiceClient(conn).ResolveSlice(callCtx, &corev1.ResolveSliceRequest{Ref: ref})
	if err != nil || slice == nil {
		return false, 0, 0
	}
	if !ShouldAutoSelectLazyForSlice(slice) {
		return false, 0, 0
	}
	return true, slice.GetEstimatedFileCount(), slice.GetEstimatedTotalBytes()
}

func formatAutoLazyBytes(n int64) string {
	const (
		kiB = 1024
		miB = 1024 * kiB
		giB = 1024 * miB
	)
	switch {
	case n >= giB:
		return fmt.Sprintf("%.1f GiB", float64(n)/float64(giB))
	case n >= miB:
		return fmt.Sprintf("%.1f MiB", float64(n)/float64(miB))
	case n >= kiB:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(kiB))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// FilesLocation says where a nested checked-out slice's files are, relative to
// the workspace root, when the slice has a single root folder (such as
// ./acme/app). Returns "" otherwise.
func FilesLocation(includedPaths []string) string {
	if len(includedPaths) != 1 {
		return ""
	}
	p := strings.Trim(includedPaths[0], "/")
	if p == "" {
		return ""
	}
	return "./" + p
}

// FilesLocationForLayout reports where slice files live relative to the
// workspace root, returning "./" for flat single-path workspaces.
func FilesLocationForLayout(includedPaths []string, layout string) string {
	if layout == wsmeta.LayoutFlat {
		return "./"
	}
	return FilesLocation(includedPaths)
}

// InitChangesetTarget describes an open changeset and its stack resolved for
// `gs init --changeset`.
type InitChangesetTarget struct {
	Changeset    *corev1.Changeset
	Stack        *corev1.ChangesetStack
	BaseCommitID string
}

// ResolveInitChangesetTarget resolves sliceRef and optional changesetSelector
// into a target changeset (when specified) and slice reference.
func ResolveInitChangesetTarget(app clibase.App, deps Deps, ctx context.Context, cfg wsmeta.UserConfig, conn *grpc.ClientConn, sliceRef, changesetSelector string) (*InitChangesetTarget, *corev1.SliceRef, error) {
	resolveSlice := func(value string) (*corev1.SliceRef, error) {
		if deps.ResolveSliceRefInput != nil {
			return deps.ResolveSliceRefInput(ctx, cfg, conn, value)
		}
		return clibase.ParseSliceRef(value)
	}
	changesetSelector = strings.TrimSpace(changesetSelector)
	if changesetSelector == "" {
		ref, err := resolveSlice(sliceRef)
		return nil, ref, err
	}
	cs, err := corev1.NewChangesetServiceClient(conn).GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: changesetSelector})
	if err != nil {
		return nil, nil, err
	}
	label := clibase.FirstNonEmpty(displayChangesetID(cs), cs.Id)
	if cs.Status == "submitted" || cs.Status == "abandoned" {
		return nil, nil, clibase.UserError(
			"invalid_changeset_status",
			fmt.Sprintf("changeset %s is %s; only open changesets can be initialized", label, cs.Status),
			"Initialize the slice directly with gs init <slice>.",
		)
	}
	if cs.AuthoringSlice == nil || strings.TrimSpace(cs.AuthoringSlice.Account) == "" || strings.TrimSpace(cs.AuthoringSlice.Slice) == "" {
		return nil, nil, clibase.UserError("invalid_changeset", fmt.Sprintf("changeset %s has no authoring slice", label), "")
	}
	var ref *corev1.SliceRef
	if strings.TrimSpace(sliceRef) != "" {
		ref, err = resolveSlice(sliceRef)
		if err != nil {
			return nil, nil, err
		}
		if ref.Account != cs.AuthoringSlice.Account || ref.Slice != cs.AuthoringSlice.Slice {
			return nil, nil, clibase.UserError(
				"slice_mismatch",
				fmt.Sprintf("changeset %s belongs to %s/%s, not %s/%s", label, cs.AuthoringSlice.Account, cs.AuthoringSlice.Slice, ref.Account, ref.Slice),
				"Pass the matching slice or omit the slice argument when using --changeset.",
			)
		}
	} else {
		ref = &corev1.SliceRef{Account: cs.AuthoringSlice.Account, Slice: cs.AuthoringSlice.Slice}
	}
	baseCommitID := strings.TrimSpace(cs.BaseCommitId)
	var targetStack *corev1.ChangesetStack
	if strings.TrimSpace(cs.StackId) != "" {
		targetStack, err = corev1.NewChangesetStackServiceClient(conn).GetStack(ctx, &corev1.GetStackRequest{StackId: cs.StackId})
		if err != nil {
			return nil, nil, err
		}
		baseCommitID = clibase.FirstNonEmpty(strings.TrimSpace(targetStack.BaseCommitId), baseCommitID)
	} else {
		targetStack = &corev1.ChangesetStack{
			BaseCommitId: baseCommitID,
			RootEntryId:  cs.Id,
			Entries: []*corev1.ChangesetStackEntry{{
				ChangesetId: cs.Id,
				Changeset:   cs,
			}},
		}
	}
	return &InitChangesetTarget{
		Changeset:    cs,
		Stack:        targetStack,
		BaseCommitID: baseCommitID,
	}, ref, nil
}

// InitOptions configures eager workspace initialization (`gs init`).
type InitOptions struct {
	AgentConversationID string
	ChangesetSelector   string
	CommitID            string
	WarmCache           bool
	TrustHooks          bool
	PreserveRoot        bool
}

// WarmCacheInitSummary reports best-effort warm build-cache hydration during `gs init --warm-cache`.
type WarmCacheInitSummary struct {
	Scope    string                  `json:"scope"`
	Hits     int                     `json:"hits"`
	Misses   int                     `json:"misses"`
	Mounts   []warmcache.MountResult `json:"mounts"`
	Warnings []string                `json:"warnings,omitempty"`
}

// RunInit initializes an eager workspace in app.Cwd() for sliceRef.
func RunInit(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, sliceRef, agentConversationID string) error {
	return RunInitWithOptions(app, deps, ctx, opts, sliceRef, InitOptions{
		AgentConversationID: agentConversationID,
	})
}

// RunInitWithChangeset initializes an eager workspace in app.Cwd() for sliceRef,
// optionally materializing an open changeset and setting it active.
func RunInitWithChangeset(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, sliceRef, agentConversationID, changesetSelector string) error {
	return RunInitWithOptions(app, deps, ctx, opts, sliceRef, InitOptions{
		AgentConversationID: agentConversationID,
		ChangesetSelector:   changesetSelector,
	})
}

// RunInitWithOptions initializes an eager workspace in app.Cwd() for sliceRef
// with optional changeset materialization and warm build-cache hydration.
func RunInitWithOptions(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, sliceRef string, initOpts InitOptions) error {
	agentConversationID := initOpts.AgentConversationID
	changesetSelector := initOpts.ChangesetSelector
	cfg, err := app.ReadUserConfig()
	if err != nil {
		return err
	}
	if err := RequireEmptyInitDir(app); err != nil {
		return err
	}
	cache, err := deps.objectCache(app)
	if err != nil {
		return err
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := deps.authContext(ctx, cfg)
	target, ref, err := ResolveInitChangesetTarget(app, deps, callCtx, cfg, conn, sliceRef, changesetSelector)
	if err != nil {
		return err
	}
	checkoutCommitID := strings.TrimSpace(initOpts.CommitID)
	if target != nil {
		checkoutCommitID = target.BaseCommitID
	}
	// One streamed call gives the slice, the base commit, the listing and, into an
	// empty cache, the files.
	checkout, err := worktree.ReceiveCheckoutAt(callCtx, conn, ref, checkoutCommitID, cache)
	if err != nil {
		return err
	}
	slice, commitID := checkout.Slice, checkout.CommitID
	layout, rootPrefix := wsmeta.DefaultLayout(slice.Definition.IncludedPaths)
	if initOpts.PreserveRoot {
		layout, rootPrefix = wsmeta.LayoutNested, ""
	}
	ws := wsmeta.Config{
		Account:        ref.Account,
		Slice:          ref.Slice,
		SliceID:        slice.Id,
		DefinitionHash: slice.DefinitionHash,
		IncludedPaths:  slice.Definition.IncludedPaths,
		Layout:         layout,
		RootPrefix:     rootPrefix,
		BaseCommitID:   commitID,
		ConversationID: strings.TrimSpace(agentConversationID),
	}
	wsState := wsmeta.State{BaseCommitID: commitID}
	if target != nil {
		wsState.ActiveStackID = target.Changeset.StackId
		wsState.CurrentChangesetID = target.Changeset.Id
		wsState.CurrentPatchsetID = target.Changeset.CurrentPatchsetId
	}
	root := app.Cwd()
	gsDir := filepath.Join(root, ".gs")
	initCommitted := false
	defer func() {
		if initCommitted {
			return
		}
		// RequireEmptyInitDir verified root was empty before any files were
		// written; clean up partial .gs/ and hydrated files so a retry does
		// not fail with already_in_workspace or workspace_not_empty.
		_ = os.RemoveAll(gsDir)
		if entries, err := os.ReadDir(root); err == nil {
			for _, entry := range entries {
				_ = os.RemoveAll(filepath.Join(root, entry.Name()))
			}
		}
	}()
	if err := os.MkdirAll(gsDir, 0o755); err != nil {
		return err
	}
	if err := wsmeta.WriteJSONFile(filepath.Join(gsDir, "state.json"), wsState, 0o644); err != nil {
		return err
	}
	if err := wsmeta.WriteBaseSnapshot(root, wsmeta.BaseSnapshot{CommitID: commitID, Files: map[string]wsmeta.BaseSnapshotFile{}}); err != nil {
		return err
	}
	hydrateCtx := callCtx
	if edge, edgeErr := transfer.NewEdgeClient(transfer.EdgeConfig{
		ServerAddr: cfg.ServerAddr,
		Token:      cfg.Token,
		SliceRef:   ref,
		CommitID:   commitID,
	}); edgeErr == nil && edge != nil {
		hydrateCtx = transfer.WithEdgeClient(callCtx, edge)
	}
	hydrated, err := worktree.HydrateListing(hydrateCtx, conn, root, ws, checkout, cache)
	if err != nil {
		return err
	}
	if target != nil {
		baseSnapshot, err := wsmeta.ReadBaseSnapshot(root)
		if err != nil {
			return err
		}
		effectiveSnapshot, err := worktree.StackSnapshotThroughChangesetFromBase(ctx, deps.worktreeHost(app), conn, cfg, ws, baseSnapshot, target.Stack, target.Changeset.Id)
		if err != nil {
			return err
		}
		if deps.MaterializeSnapshotDeltaAt == nil {
			return fmt.Errorf("snapshot delta materialization callback is not configured")
		}
		if err := deps.MaterializeSnapshotDeltaAt(ctx, conn, cfg, ws, root, baseSnapshot, effectiveSnapshot, nil); err != nil {
			return err
		}
		if target.Changeset.StackId != "" {
			_ = wsmeta.WriteJSONFile(filepath.Join(gsDir, "dependency-tree.json"), target.Stack, 0o644)
		}
	}
	// Write .gs/slice.json last so an aborted init never looks like an
	// initialized workspace.
	if err := wsmeta.WriteJSONFile(filepath.Join(gsDir, "slice.json"), ws, 0o644); err != nil {
		return err
	}
	initCommitted = true
	var warmSummary *WarmCacheInitSummary
	if initOpts.WarmCache {
		changesetID := ""
		if target != nil && target.Changeset != nil {
			changesetID = target.Changeset.Id
		}
		summary := hydrateInitWarmCaches(callCtx, app, cfg, conn, cache, root, ref, ws, changesetID)
		warmSummary = &summary
	}
	guides := DiscoverWorkspaceAgentGuidesAt(root, slice.Definition.IncludedPaths)
	ancestorGuides := worktree.HydrateAncestorAgentGuides(callCtx, corev1.NewRepositoryServiceClient(conn), root, commitID, slice.Definition.IncludedPaths)
	agentConfigs := DiscoverWorkspaceAgentConfigsAt(root, slice.Definition.IncludedPaths)
	hookConfigs := discoverBaseHookConfigPaths(root, ws, checkout.Entries)
	trustedHookMap := map[string]bool{}
	hooksTrusted := false
	if initOpts.TrustHooks && len(hookConfigs) > 0 && deps.TrustWorkspaceHooks != nil {
		if trusted, terr := deps.TrustWorkspaceHooks(ctx, root); terr != nil {
			return terr
		} else if len(trusted) > 0 {
			hookConfigs = trusted
			hooksTrusted = true
			for _, p := range trusted {
				trustedHookMap[p] = true
			}
		}
	} else if len(hookConfigs) > 0 && deps.TrustedHookPaths != nil {
		if existing, terr := deps.TrustedHookPaths(ctx, root); terr == nil && len(existing) > 0 {
			trustedHookMap = existing
			allTrusted := true
			for _, p := range hookConfigs {
				if !trustedHookMap[p] {
					allTrusted = false
					break
				}
			}
			hooksTrusted = allTrusted
		}
	}
	var caseCollisions [][]string
	if len(checkout.Entries) > 1 && wsmeta.IsCaseInsensitiveDir(gsDir) {
		filePaths := make([]string, 0, len(checkout.Entries))
		for _, entry := range checkout.Entries {
			if entry.GetKind() == corev1.EntryKind_ENTRY_KIND_FILE {
				filePaths = append(filePaths, entry.GetPath())
			}
		}
		caseCollisions = wsmeta.FindCaseCollisions(filePaths)
	}
	filesUnder := FilesLocationForLayout(slice.Definition.IncludedPaths, ws.Layout)
	if opts.JSONOutput() {
		payload := map[string]any{
			"kind":                "checkout",
			"root":                root,
			"workspace":           ref.Account + "/" + ref.Slice,
			"slice_ref":           ref.Account + "/" + ref.Slice,
			"slice_id":            slice.Id,
			"base_commit_id":      commitID,
			"client_object_cache": cache.Root(),
			"hydrated":            hydrated,
			"included_paths":      slice.Definition.IncludedPaths,
			"layout":              ws.Layout,
			"files_under":         filesUnder,
		}
		if ws.RootPrefix != "" {
			payload["root_prefix"] = ws.RootPrefix
		}
		if target != nil {
			payload["changeset_id"] = target.Changeset.Id
			if handle := displayChangesetID(target.Changeset); handle != "" {
				payload["changeset_handle"] = handle
			}
			if target.Changeset.CurrentPatchsetId != "" {
				payload["patchset_id"] = target.Changeset.CurrentPatchsetId
			}
			if target.Changeset.StackId != "" {
				payload["stack_id"] = target.Changeset.StackId
			}
		}
		if len(guides) > 0 {
			payload["agent_guides"] = guides
		}
		if len(ancestorGuides) > 0 {
			payload["ancestor_agent_guides"] = ancestorGuides
		}
		if len(agentConfigs) > 0 {
			payload["agent_configs"] = agentConfigs
		}
		if len(hookConfigs) > 0 {
			payload["hook_configs"] = hookConfigs
			payload["hooks_trusted"] = hooksTrusted
		}
		if len(caseCollisions) > 0 {
			payload["case_collisions"] = caseCollisions
		}
		if warmSummary != nil {
			payload["warm_cache"] = warmSummary
		}
		return app.WriteJSONOutput(opts, payload)
	}
	if opts.Quiet {
		return nil
	}
	stdout := app.Stdout()
	fmt.Fprintf(stdout, "initialized workspace for %s/%s\n", ref.Account, ref.Slice)
	if target != nil {
		fmt.Fprintf(stdout, "active changeset: %s\n", clibase.FirstNonEmpty(displayChangesetID(target.Changeset), target.Changeset.Id))
		if target.Changeset.StackId != "" && target.Stack != nil && len(target.Stack.Entries) > 1 {
			fmt.Fprintf(stdout, "dependencies: %s\n", target.Changeset.StackId)
		}
	}
	if filesUnder != "" {
		fmt.Fprintf(stdout, "files are under %s\n", filesUnder)
	}
	for _, guide := range guides {
		fmt.Fprintf(stdout, "found agent guide: %s\n", guide)
	}
	for _, guide := range ancestorGuides {
		fmt.Fprintf(stdout, "inherited ancestor agent guide: %s (from %s)\n", guide.LocalPath, guide.SourcePath)
	}
	for _, cfgPath := range agentConfigs {
		fmt.Fprintf(stdout, "found agent harness config: %s (run 'gs workspace agent-setup' to configure .claude/settings.json)\n", cfgPath)
	}
	for _, hookPath := range hookConfigs {
		if hooksTrusted || trustedHookMap[hookPath] {
			fmt.Fprintf(stdout, "trusted workspace hooks: %s\n", hookPath)
		} else {
			fmt.Fprintf(stdout, "found workspace hooks: %s (run 'gs hooks trust' or pass --trust-hooks to enable local hooks)\n", hookPath)
		}
	}
	if hydrated.CowClones > 0 {
		fmt.Fprintf(stdout, "hydrated %d file(s) through cache (%d hit(s), %d miss(es)) [%d copy-on-write]\n", hydrated.FileCount, hydrated.CacheHits, hydrated.CacheMisses, hydrated.CowClones)
	} else {
		fmt.Fprintf(stdout, "hydrated %d file(s) through cache (%d hit(s), %d miss(es))\n", hydrated.FileCount, hydrated.CacheHits, hydrated.CacheMisses)
	}
	if warmSummary != nil {
		printWarmCacheInitSummary(stdout, app.Stderr(), *warmSummary)
	}
	if len(caseCollisions) > 0 {
		examples := make([]string, 0, 3)
		for i := 0; i < len(caseCollisions) && i < 3; i++ {
			examples = append(examples, strings.Join(caseCollisions[i], " vs "))
		}
		fmt.Fprintf(app.Stderr(), "warning: %d case-colliding path group(s) on this case-insensitive filesystem (e.g. %s); colliding files overwrite each other — use a case-sensitive volume or gs init --lazy if you need all colliding paths\n", len(caseCollisions), strings.Join(examples, "; "))
	}
	return nil
}

func discoverBaseHookConfigPaths(root string, ws wsmeta.Config, entries []*corev1.TreeEntry) []string {
	var paths []string
	for _, entry := range entries {
		if entry == nil || entry.GetKind() != corev1.EntryKind_ENTRY_KIND_FILE {
			continue
		}
		cleaned := path.Clean("/" + strings.TrimPrefix(strings.TrimSpace(entry.GetPath()), "/"))
		if !gitslicecfg.IsUnifiedConfigPath(cleaned) {
			continue
		}
		if rel, err := worktree.RelPath(ws, cleaned); err == nil {
			if raw, rerr := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel))); rerr == nil {
				if env, perr := gitslicecfg.ParseUnifiedEnvelope(raw); perr == nil && env.Hooks != nil {
					paths = append(paths, cleaned)
				}
			}
		}
	}
	sort.Strings(paths)
	return paths
}

// HydrateWarmCacheBestEffort hydrates .gitslice/config.yaml cache mounts (or
// legacy .gitslice/cache.yaml) inside an already-initialized workspace (for
// example after `gs init --lazy --warm-cache`).
func HydrateWarmCacheBestEffort(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options) {
	cfg, ws, state, err := loadLocalState(app)
	if err != nil {
		return
	}
	root, err := workspaceRootFrom(app.Cwd())
	if err != nil {
		return
	}
	cache, err := deps.objectCache(app)
	if err != nil {
		return
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		if !opts.Quiet && !opts.JSONOutput() {
			fmt.Fprintf(app.Stderr(), "warning: warm cache hydration skipped: %v\n", err)
		}
		return
	}
	defer conn.Close()
	summary := hydrateInitWarmCaches(
		deps.authContext(ctx, cfg),
		app,
		cfg,
		conn,
		cache,
		root,
		&corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
		ws,
		state.CurrentChangesetID,
	)
	if !opts.Quiet && !opts.JSONOutput() {
		printWarmCacheInitSummary(app.Stdout(), app.Stderr(), summary)
	}
}

func hydrateInitWarmCaches(
	ctx context.Context,
	app clibase.App,
	cfg wsmeta.UserConfig,
	conn *grpc.ClientConn,
	objCache *clientcache.ObjectCache,
	root string,
	sliceRef *corev1.SliceRef,
	ws wsmeta.Config,
	changesetID string,
) WarmCacheInitSummary {
	scope, err := warmcache.ResolveScope("", changesetID)
	if err != nil {
		scope = warmcache.ScopeMain
	}
	summary := WarmCacheInitSummary{
		Scope:  scope,
		Mounts: []warmcache.MountResult{},
	}
	searchRoots := make([]string, 0, len(ws.IncludedPaths))
	for _, p := range ws.IncludedPaths {
		rel, rerr := worktree.RelPath(ws, p)
		if rerr != nil {
			continue
		}
		searchRoots = append(searchRoots, rel)
	}
	locs, err := warmcache.DiscoverConfigs(root, searchRoots)
	if err != nil {
		summary.Warnings = append(summary.Warnings, fmt.Sprintf("warm cache config error: %v", err))
		return summary
	}
	if len(locs) == 0 {
		return summary
	}
	selected, err := warmcache.SelectMounts(locs, "")
	if err != nil {
		summary.Warnings = append(summary.Warnings, err.Error())
		return summary
	}
	clients := warmcache.Clients{
		Cache:       corev1.NewCacheServiceClient(conn),
		Blob:        corev1.NewBlobServiceClient(conn),
		ObjectCache: objCache,
	}
	disableEdge := false
	edgeURL := ""
	if app != nil {
		if v := strings.ToLower(strings.TrimSpace(app.Getenv("GS_DISABLE_EDGE_READ"))); v == "1" || v == "true" || v == "yes" {
			disableEdge = true
		}
		edgeURL = app.Getenv("GS_EDGE_URL")
	}
	if !disableEdge {
		if edgeClient, edgeErr := transfer.NewEdgeClient(transfer.EdgeConfig{
			ServerAddr: cfg.ServerAddr,
			EdgeURL:    edgeURL,
			Token:      cfg.Token,
			SliceRef:   sliceRef,
		}); edgeErr == nil {
			clients.Edge = edgeClient
		}
	}
	for _, item := range selected {
		res, herr := warmcache.HydrateMount(ctx, clients, root, item.Location, item.Mount, sliceRef, scope, warmcache.MountOptions{})
		if herr != nil {
			res.Warning = herr.Error()
			summary.Warnings = append(summary.Warnings, fmt.Sprintf("warm cache %s: %v", item.Mount.Name, herr))
			summary.Misses++
			summary.Mounts = append(summary.Mounts, res)
			continue
		}
		summary.Mounts = append(summary.Mounts, res)
		if res.Hit {
			summary.Hits++
		} else {
			summary.Misses++
		}
	}
	return summary
}

func printWarmCacheInitSummary(stdout, stderr interface{ Write([]byte) (int, error) }, summary WarmCacheInitSummary) {
	if len(summary.Mounts) == 0 && len(summary.Warnings) == 0 {
		fmt.Fprintf(stdout, "warm cache: no cache mounts found in .gitslice/config.yaml or .gitslice/cache.yaml\n")
		return
	}
	for _, m := range summary.Mounts {
		if m.Warning != "" {
			fmt.Fprintf(stderr, "warning: warm cache %s (%s): %s\n", m.MountName, m.RelMountPath, m.Warning)
			continue
		}
		if !m.Hit {
			fmt.Fprintf(stdout, "warm cache %s (%s): miss (cold build)\n", m.MountName, m.RelMountPath)
			continue
		}
		matchKind := "exact"
		if !m.ExactMatch {
			matchKind = fmt.Sprintf("fallback %q", m.MatchedFallbackPrefix)
		}
		fmt.Fprintf(stdout, "warm cache %s (%s): hit (%s) — hydrated %d file(s)\n", m.MountName, m.RelMountPath, matchKind, m.FilesHydrated)
	}
	for _, w := range summary.Warnings {
		// Avoid duplicating mount-level warnings already emitted above.
		if !strings.HasPrefix(w, "warm cache ") {
			fmt.Fprintf(stderr, "warning: %s\n", w)
		}
	}
}

// RequireEmptyInitDir verifies app.Cwd() is not already inside a gitslice
// workspace and contains no existing files or directories.
func RequireEmptyInitDir(app clibase.App) error {
	if root, err := workspaceRootFrom(app.Cwd()); err == nil {
		return clibase.UserError("already_in_workspace", "already inside a gitslice workspace: "+root, "Create a new empty directory outside the existing workspace.")
	} else if !clibase.IsUserErrorCode(err, "not_in_workspace") {
		return err
	}
	entries, err := os.ReadDir(app.Cwd())
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	return clibase.UserError("workspace_not_empty", "workspace init requires an empty directory", "Create a new empty directory and run gs init <slice|account/slice> there.")
}

// RunHydrate hydrates requested workspace paths through the client object cache.
func RunHydrate(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requested []string) error {
	if err := refuseInLazyWorkspace(app.Cwd(), "gs workspace hydrate", "A lazy workspace fetches files when they are read; gs fetch [path...] fetches them ahead of time."); err != nil {
		return err
	}
	cfg, ws, state, err := loadLocalState(app)
	if err != nil {
		return err
	}
	cache, err := deps.objectCache(app)
	if err != nil {
		return err
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	baseCommitID := state.BaseCommitID
	if baseCommitID == "" {
		baseCommitID = ws.BaseCommitID
	}
	if baseCommitID == "" {
		return clibase.UserError("invalid_workspace_state", "workspace has no base commit", "Run gs init <slice|account/slice> again.")
	}
	hydrateCtx := deps.authContext(ctx, cfg)
	if edge, edgeErr := transfer.NewEdgeClient(transfer.EdgeConfig{
		ServerAddr: cfg.ServerAddr,
		Token:      cfg.Token,
		SliceRef:   &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
		CommitID:   baseCommitID,
	}); edgeErr == nil && edge != nil {
		hydrateCtx = transfer.WithEdgeClient(hydrateCtx, edge)
	}
	hydrated, err := worktree.HydrateWorkspacePaths(hydrateCtx, deps.worktreeHost(app), conn, ws, baseCommitID, requested, cache)
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{
			"workspace":           ws.Account + "/" + ws.Slice,
			"base_commit_id":      baseCommitID,
			"client_object_cache": cache.Root(),
			"hydrated":            hydrated,
		})
	}
	if opts.Quiet {
		return nil
	}
	if hydrated.CowClones > 0 {
		fmt.Fprintf(app.Stdout(), "hydrated %d file(s) through cache (%d hit(s), %d miss(es)) [%d copy-on-write]\n", hydrated.FileCount, hydrated.CacheHits, hydrated.CacheMisses, hydrated.CowClones)
	} else {
		fmt.Fprintf(app.Stdout(), "hydrated %d file(s) through cache (%d hit(s), %d miss(es))\n", hydrated.FileCount, hydrated.CacheHits, hydrated.CacheMisses)
	}
	return nil
}

func displayChangesetID(cs *corev1.Changeset) string {
	if cs == nil {
		return ""
	}
	return model.ShortChangesetID(cs.Id)
}

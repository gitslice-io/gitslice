package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	wsmeta "gitslice.io/gitslice/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

func parseInitPositionalArgs(args []string, changeset string) (sliceArg, dirArg string, err error) {
	hasChangeset := strings.TrimSpace(changeset) != ""
	switch len(args) {
	case 0:
		if !hasChangeset {
			return "", "", userError("invalid_args", "init requires a slice argument", "Usage: gs init <slice|account:slice> [dir]  |  gs init --changeset <id-or-handle> [dir]")
		}
		return "", "", nil
	case 1:
		arg := strings.TrimSpace(args[0])
		if hasChangeset && isExplicitInitDirArg(arg) {
			return "", arg, nil
		}
		return arg, "", nil
	case 2:
		return strings.TrimSpace(args[0]), strings.TrimSpace(args[1]), nil
	default:
		return "", "", userError("invalid_args", "too many arguments", "Usage: gs init <slice|account:slice> [dir] [--changeset <id-or-handle>]")
	}
}

func isExplicitInitDirArg(arg string) bool {
	if arg == "." || arg == ".." {
		return true
	}
	if filepath.IsAbs(arg) || strings.HasPrefix(arg, "./") || strings.HasPrefix(arg, "../") {
		return true
	}
	return false
}

type initChangesetTarget struct {
	cs           *corev1.Changeset
	stack        *corev1.ChangesetStack
	baseCommitID string
}

func (r Runner) resolveInitChangesetTarget(ctx context.Context, cfg UserConfig, conn *grpc.ClientConn, sliceRef, changesetSelector string) (*initChangesetTarget, *corev1.SliceRef, error) {
	changesetSelector = strings.TrimSpace(changesetSelector)
	if changesetSelector == "" {
		ref, err := r.resolveSliceRefInput(ctx, cfg, conn, sliceRef)
		return nil, ref, err
	}
	cs, err := corev1.NewChangesetServiceClient(conn).GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: changesetSelector})
	if err != nil {
		return nil, nil, err
	}
	label := firstNonEmpty(displayChangesetID(cs), cs.Id)
	if cs.Status == "submitted" || cs.Status == "abandoned" {
		return nil, nil, userError(
			"invalid_changeset_status",
			fmt.Sprintf("changeset %s is %s; only open changesets can be initialized", label, cs.Status),
			"Initialize the slice directly with gs init <slice>.",
		)
	}
	if cs.AuthoringSlice == nil || strings.TrimSpace(cs.AuthoringSlice.Account) == "" || strings.TrimSpace(cs.AuthoringSlice.Slice) == "" {
		return nil, nil, userError("invalid_changeset", fmt.Sprintf("changeset %s has no authoring slice", label), "")
	}
	var ref *corev1.SliceRef
	if strings.TrimSpace(sliceRef) != "" {
		ref, err = r.resolveSliceRefInput(ctx, cfg, conn, sliceRef)
		if err != nil {
			return nil, nil, err
		}
		if ref.Account != cs.AuthoringSlice.Account || ref.Slice != cs.AuthoringSlice.Slice {
			return nil, nil, userError(
				"slice_mismatch",
				fmt.Sprintf("changeset %s belongs to %s:%s, not %s:%s", label, cs.AuthoringSlice.Account, cs.AuthoringSlice.Slice, ref.Account, ref.Slice),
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
		baseCommitID = firstNonEmpty(strings.TrimSpace(targetStack.BaseCommitId), baseCommitID)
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
	return &initChangesetTarget{
		cs:           cs,
		stack:        targetStack,
		baseCommitID: baseCommitID,
	}, ref, nil
}

func (r Runner) runWorkspaceInit(ctx context.Context, opts commandOptions, sliceRef, agentConversationID string) error {
	return r.runWorkspaceInitWithChangeset(ctx, opts, sliceRef, agentConversationID, "")
}

func (r Runner) runWorkspaceInitWithChangeset(ctx context.Context, opts commandOptions, sliceRef, agentConversationID, changesetSelector string) error {
	cfg, err := r.readUserConfig()
	if err != nil {
		return err
	}
	if err := r.requireEmptyWorkspaceInitDir(); err != nil {
		return err
	}
	cache, err := r.objectCache()
	if err != nil {
		return err
	}
	conn, err := r.dialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := authContext(ctx, cfg)
	target, ref, err := r.resolveInitChangesetTarget(callCtx, cfg, conn, sliceRef, changesetSelector)
	if err != nil {
		return err
	}
	checkoutCommitID := ""
	if target != nil {
		checkoutCommitID = target.baseCommitID
	}
	// One streamed call gives the slice, the base commit, the listing and, into an
	// empty cache, the files.
	checkout, err := receiveCheckoutAt(callCtx, conn, ref, checkoutCommitID, cache)
	if err != nil {
		return err
	}
	slice, commitID := checkout.slice, checkout.commitID
	workspace := WorkspaceConfig{
		Account:        ref.Account,
		Slice:          ref.Slice,
		SliceID:        slice.Id,
		DefinitionHash: slice.DefinitionHash,
		IncludedPaths:  slice.Definition.IncludedPaths,
		BaseCommitID:   commitID,
		ConversationID: strings.TrimSpace(agentConversationID),
	}
	wsState := WorkspaceState{BaseCommitID: commitID}
	if target != nil {
		wsState.ActiveStackID = target.cs.StackId
		wsState.CurrentChangesetID = target.cs.Id
		wsState.CurrentPatchsetID = target.cs.CurrentPatchsetId
	}
	root := r.cwd()
	gsDir := filepath.Join(root, ".gs")
	initCommitted := false
	defer func() {
		if initCommitted {
			return
		}
		// requireEmptyWorkspaceInitDir verified root was empty before any
		// files were written; clean up partial .gs/ and hydrated files so a
		// retry does not fail with already_in_workspace or workspace_not_empty.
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
	if err := writeJSONFile(filepath.Join(gsDir, "state.json"), wsState, 0o644); err != nil {
		return err
	}
	if err := wsmeta.WriteBaseSnapshot(root, BaseSnapshot{CommitID: commitID, Files: map[string]BaseSnapshotFile{}}); err != nil {
		return err
	}
	hydrated, err := r.hydrateListing(callCtx, conn, root, workspace, checkout, cache)
	if err != nil {
		return err
	}
	if target != nil {
		baseSnapshot, err := wsmeta.ReadBaseSnapshot(root)
		if err != nil {
			return err
		}
		effectiveSnapshot, err := r.stackSnapshotThroughChangesetFromBase(ctx, conn, cfg, workspace, baseSnapshot, target.stack, target.cs.Id)
		if err != nil {
			return err
		}
		if err := r.materializeSnapshotDeltaAt(ctx, conn, cfg, workspace, root, baseSnapshot, effectiveSnapshot, nil); err != nil {
			return err
		}
		if target.cs.StackId != "" {
			_ = writeJSONFile(filepath.Join(gsDir, "dependency-tree.json"), target.stack, 0o644)
		}
	}
	// Write .gs/slice.json last so an aborted init never looks like an
	// initialized workspace.
	if err := writeJSONFile(filepath.Join(gsDir, "slice.json"), workspace, 0o644); err != nil {
		return err
	}
	initCommitted = true
	guides := r.discoverWorkspaceAgentGuides(slice.Definition.IncludedPaths)
	ancestorGuides := r.hydrateAncestorAgentGuides(callCtx, corev1.NewRepositoryServiceClient(conn), root, commitID, slice.Definition.IncludedPaths)
	agentConfigs := r.discoverWorkspaceAgentConfigs(slice.Definition.IncludedPaths)
	var caseCollisions [][]string
	if len(checkout.entries) > 1 && wsmeta.IsCaseInsensitiveDir(gsDir) {
		filePaths := make([]string, 0, len(checkout.entries))
		for _, entry := range checkout.entries {
			if entry.GetKind() == corev1.EntryKind_ENTRY_KIND_FILE {
				filePaths = append(filePaths, entry.GetPath())
			}
		}
		caseCollisions = wsmeta.FindCaseCollisions(filePaths)
	}
	if opts.JSONOutput() {
		payload := map[string]any{
			"workspace":           ref.Account + ":" + ref.Slice,
			"slice_ref":           ref.Account + "/" + ref.Slice,
			"slice_id":            slice.Id,
			"base_commit_id":      commitID,
			"client_object_cache": cache.Root(),
			"hydrated":            hydrated,
			"included_paths":      slice.Definition.IncludedPaths,
			"files_under":         workspaceFilesLocation(slice.Definition.IncludedPaths),
		}
		if target != nil {
			payload["changeset_id"] = target.cs.Id
			if handle := displayChangesetID(target.cs); handle != "" {
				payload["changeset_handle"] = handle
			}
			if target.cs.CurrentPatchsetId != "" {
				payload["patchset_id"] = target.cs.CurrentPatchsetId
			}
			if target.cs.StackId != "" {
				payload["stack_id"] = target.cs.StackId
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
		if len(caseCollisions) > 0 {
			payload["case_collisions"] = caseCollisions
		}
		return r.writeJSONOutput(opts, payload)
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(r.Stdout, "initialized workspace for %s:%s\n", ref.Account, ref.Slice)
	if target != nil {
		fmt.Fprintf(r.Stdout, "active changeset: %s\n", firstNonEmpty(displayChangesetID(target.cs), target.cs.Id))
		if target.cs.StackId != "" {
			fmt.Fprintf(r.Stdout, "dependencies: %s\n", target.cs.StackId)
		}
	}
	if where := workspaceFilesLocation(slice.Definition.IncludedPaths); where != "" {
		fmt.Fprintf(r.Stdout, "files are under %s\n", where)
	}
	for _, guide := range guides {
		fmt.Fprintf(r.Stdout, "found agent guide: %s\n", guide)
	}
	for _, guide := range ancestorGuides {
		fmt.Fprintf(r.Stdout, "inherited ancestor agent guide: %s (from %s)\n", guide.LocalPath, guide.SourcePath)
	}
	for _, cfgPath := range agentConfigs {
		fmt.Fprintf(r.Stdout, "found agent harness config: %s (run 'gs workspace agent-setup' to configure .claude/settings.json)\n", cfgPath)
	}
	if hydrated.CowClones > 0 {
		fmt.Fprintf(r.Stdout, "hydrated %d file(s) through cache (%d hit(s), %d miss(es)) [%d copy-on-write]\n", hydrated.FileCount, hydrated.CacheHits, hydrated.CacheMisses, hydrated.CowClones)
	} else {
		fmt.Fprintf(r.Stdout, "hydrated %d file(s) through cache (%d hit(s), %d miss(es))\n", hydrated.FileCount, hydrated.CacheHits, hydrated.CacheMisses)
	}
	if len(caseCollisions) > 0 {
		examples := make([]string, 0, 3)
		for i := 0; i < len(caseCollisions) && i < 3; i++ {
			examples = append(examples, strings.Join(caseCollisions[i], " vs "))
		}
		fmt.Fprintf(r.stderr(), "warning: %d case-colliding path group(s) on this case-insensitive filesystem (e.g. %s); colliding files overwrite each other — use a case-sensitive volume or gs init --lazy if you need all colliding paths\n", len(caseCollisions), strings.Join(examples, "; "))
	}
	return nil
}

func (r Runner) discoverWorkspaceAgentGuides(includedPaths []string) []string {
	var found []string
	seen := map[string]bool{}
	guideNames := []string{"AGENTS.md", "CLAUDE.md", "GEMINI.md"}
	roots := make([]string, 0, len(includedPaths)+1)
	for _, p := range includedPaths {
		rel := strings.TrimPrefix(strings.TrimSpace(p), "/")
		if rel != "" {
			roots = append(roots, rel)
		}
	}
	roots = append(roots, "")
	for _, relRoot := range roots {
		for _, name := range guideNames {
			relPath := name
			if relRoot != "" {
				relPath = relRoot + "/" + name
			}
			if seen[relPath] {
				continue
			}
			full := r.cwd() + "/" + relPath
			if info, err := os.Stat(full); err == nil && !info.IsDir() {
				seen[relPath] = true
				found = append(found, relPath)
			}
		}
	}
	return found
}

func (r Runner) discoverWorkspaceAgentConfigs(includedPaths []string) []string {
	var found []string
	seen := map[string]bool{}
	roots := make([]string, 0, len(includedPaths)+1)
	for _, p := range includedPaths {
		rel := strings.TrimPrefix(strings.TrimSpace(p), "/")
		if rel != "" {
			roots = append(roots, rel)
		}
	}
	roots = append(roots, "")
	for _, relRoot := range roots {
		relPath := ".gitslice/agent.yaml"
		if relRoot != "" {
			relPath = relRoot + "/" + relPath
		}
		if seen[relPath] {
			continue
		}
		full := filepath.Join(r.cwd(), filepath.FromSlash(relPath))
		if info, err := os.Stat(full); err == nil && !info.IsDir() {
			seen[relPath] = true
			found = append(found, relPath)
		}
	}
	return found
}

func (r Runner) requireEmptyWorkspaceInitDir() error {
	if root, err := r.workspaceRoot(); err == nil {
		return userError("already_in_workspace", "already inside a gitslice workspace: "+root, "Create a new empty directory outside the existing workspace.")
	} else if !isUserErrorCode(err, "not_in_workspace") {
		return err
	}
	entries, err := os.ReadDir(r.cwd())
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	return userError("workspace_not_empty", "workspace init requires an empty directory", "Create a new empty directory and run gs init <slice|account:slice> there.")
}

// requireAgentWorkspaceDir validates the working directory for `gs agent start`.
// Unlike requireEmptyWorkspaceInitDir (used by `gs init`), it tolerates the
// daemon's own prior state — the `conversations/` subdir written by an earlier
// run — so the daemon can restart in place and rehydrate those conversations
// (and their runtime thread continuity) from disk. It still refuses to run
// inside an existing gitslice workspace, and refuses a directory holding
// unrelated files so the daemon is not pointed at a populated dir by mistake.
func (r Runner) requireAgentWorkspaceDir() error {
	if root, err := r.workspaceRoot(); err == nil {
		return userError("already_in_workspace", "already inside a gitslice workspace: "+root, "Start the agent daemon in its own directory, outside any workspace.")
	} else if !isUserErrorCode(err, "not_in_workspace") {
		return err
	}
	entries, err := os.ReadDir(r.cwd())
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		// The daemon's own conversations and per-conversation isolated homes live
		// under conversations/ and run-homes/; ignore hidden dotfiles (e.g. .DS_Store)
		// that tools may drop. Anything else means this is not a daemon-owned directory.
		if name == "conversations" || name == "run-homes" || strings.HasPrefix(name, ".") {
			continue
		}
		return userError("agent_workspace_not_empty", "agent workspace directory has unexpected contents: "+name, "Start the agent daemon in an empty directory (a prior daemon's conversations/ and run-homes/ are allowed).")
	}
	return nil
}

func (r Runner) runWorkspaceHydrate(ctx context.Context, opts commandOptions, requested []string) error {
	if err := r.refuseInLazyWorkspace("gs workspace hydrate", "A lazy workspace fetches files when they are read; gs fetch [path...] fetches them ahead of time."); err != nil {
		return err
	}
	cfg, ws, state, err := r.loadLocalState()
	if err != nil {
		return err
	}
	cache, err := r.objectCache()
	if err != nil {
		return err
	}
	conn, err := r.dialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	baseCommitID := state.BaseCommitID
	if baseCommitID == "" {
		baseCommitID = ws.BaseCommitID
	}
	if baseCommitID == "" {
		return userError("invalid_workspace_state", "workspace has no base commit", "Run gs init <slice|account:slice> again.")
	}
	hydrated, err := r.hydrateWorkspacePaths(authContext(ctx, cfg), conn, ws, baseCommitID, requested, cache)
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, map[string]any{
			"workspace":           ws.Account + ":" + ws.Slice,
			"base_commit_id":      baseCommitID,
			"client_object_cache": cache.Root(),
			"hydrated":            hydrated,
		})
	}
	if opts.Quiet {
		return nil
	}
	if hydrated.CowClones > 0 {
		fmt.Fprintf(r.Stdout, "hydrated %d file(s) through cache (%d hit(s), %d miss(es)) [%d copy-on-write]\n", hydrated.FileCount, hydrated.CacheHits, hydrated.CacheMisses, hydrated.CowClones)
	} else {
		fmt.Fprintf(r.Stdout, "hydrated %d file(s) through cache (%d hit(s), %d miss(es))\n", hydrated.FileCount, hydrated.CacheHits, hydrated.CacheMisses)
	}
	return nil
}

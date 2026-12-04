package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	wsmeta "gitslice.io/gitslice/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func (r Runner) runWorkspaceInit(ctx context.Context, opts commandOptions, sliceRef, agentConversationID string) error {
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
	ref, err := r.resolveSliceRefInput(callCtx, cfg, conn, sliceRef)
	if err != nil {
		return err
	}
	// One streamed call gives the slice, the head, the listing and, into an
	// empty cache, the files.
	checkout, err := receiveCheckout(callCtx, conn, ref, cache)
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
	if err := writeJSONFile(filepath.Join(gsDir, "state.json"), WorkspaceState{BaseCommitID: commitID}, 0o644); err != nil {
		return err
	}
	if err := wsmeta.WriteBaseSnapshot(root, BaseSnapshot{CommitID: commitID, Files: map[string]BaseSnapshotFile{}}); err != nil {
		return err
	}
	hydrated, err := r.hydrateListing(callCtx, conn, root, workspace, checkout, cache)
	if err != nil {
		return err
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

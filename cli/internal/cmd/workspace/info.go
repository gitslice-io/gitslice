package workspace

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	wsmeta "gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/cli/mountd"
	"gitslice.io/gitslice/contracts/gitslicecfg"
)

// InfoOutput is the structured JSON output for `gs workspace info`.
type InfoOutput struct {
	Kind                string                        `json:"kind"` // "lazy" or "checkout"
	Root                string                        `json:"root"`
	Workspace           string                        `json:"workspace"`
	SliceRef            string                        `json:"slice_ref"`
	SliceID             string                        `json:"slice_id,omitempty"`
	BaseCommitID        string                        `json:"base_commit_id"`
	IncludedPaths       []string                      `json:"included_paths,omitempty"`
	Layout              string                        `json:"layout,omitempty"`
	RootPrefix          string                        `json:"root_prefix,omitempty"`
	FilesUnder          string                        `json:"files_under,omitempty"`
	MountID             string                        `json:"mount_id,omitempty"`
	Mounted             *bool                         `json:"mounted,omitempty"`
	Backend             string                        `json:"backend,omitempty"`
	ReadOnly            bool                          `json:"read_only,omitempty"`
	ChangesetID         string                        `json:"changeset_id,omitempty"`
	PatchsetID          string                        `json:"patchset_id,omitempty"`
	StackID             string                        `json:"stack_id,omitempty"`
	AgentGuides         []string                      `json:"agent_guides,omitempty"`
	AncestorAgentGuides []worktree.AncestorAgentGuide `json:"ancestor_agent_guides,omitempty"`
	AgentConfigs        []string                      `json:"agent_configs,omitempty"`
	Redirects           []string                      `json:"redirects,omitempty"`
}

// RunInfo inspects local workspace metadata for dirArg (default: app.Cwd())
// without making any network calls.
func RunInfo(app clibase.App, deps Deps, opts clibase.Options, dirArg string) error {
	target := strings.TrimSpace(dirArg)
	if target == "" {
		target = app.Cwd()
	} else if !filepath.IsAbs(target) {
		target = filepath.Join(app.Cwd(), target)
	}
	target, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	target = filepath.Clean(target)

	out, err := InspectLocal(app, deps, target)
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	stdout := app.Stdout()
	fmt.Fprintf(stdout, "workspace: %s (%s)\n", out.Workspace, out.Kind)
	fmt.Fprintf(stdout, "root: %s\n", out.Root)
	if out.FilesUnder != "" {
		fmt.Fprintf(stdout, "files_under: %s\n", out.FilesUnder)
	}
	if out.BaseCommitID != "" {
		fmt.Fprintf(stdout, "base_commit: %s\n", out.BaseCommitID)
	}
	if out.MountID != "" {
		state := "not mounted"
		if out.Mounted != nil && *out.Mounted {
			state = "mounted"
		}
		if out.Backend != "" {
			fmt.Fprintf(stdout, "mount: %s (%s, backend %s)\n", out.MountID, state, out.Backend)
		} else {
			fmt.Fprintf(stdout, "mount: %s (%s)\n", out.MountID, state)
		}
	}
	if out.ChangesetID != "" {
		fmt.Fprintf(stdout, "changeset: %s\n", out.ChangesetID)
	}
	if out.StackID != "" {
		fmt.Fprintf(stdout, "stack: %s\n", out.StackID)
	}
	if len(out.Redirects) > 0 {
		fmt.Fprintf(stdout, "redirects: %s\n", strings.Join(out.Redirects, ", "))
	}
	return nil
}

// InspectLocal returns local metadata for the lazy or checkout workspace
// containing dir.
func InspectLocal(app clibase.App, deps Deps, dir string) (InfoOutput, error) {
	if rec, ok := LazyWorkspaceContaining(deps, dir); ok {
		return InspectLazyLocal(deps, rec), nil
	}
	root, err := workspaceRootFrom(dir)
	if err != nil {
		return InfoOutput{}, err
	}
	var (
		ws    wsmeta.Config
		state wsmeta.State
	)
	if deps.WithDir != nil {
		subApp, _ := deps.WithDir(root)
		ws, err = subApp.ReadWorkspaceConfig()
		if err != nil {
			return InfoOutput{}, err
		}
		state, err = readWorkspaceState(subApp)
		if err != nil && !os.IsNotExist(err) {
			return InfoOutput{}, err
		}
	} else {
		if err := wsmeta.ReadJSONFile(filepath.Join(root, ".gs", "slice.json"), &ws); err != nil {
			if os.IsNotExist(err) {
				return InfoOutput{}, clibase.UserError("not_in_workspace", "not in a gitslice workspace", "Run gs init <slice|account:slice>.")
			}
			return InfoOutput{}, err
		}
		if err := wsmeta.ReadJSONFile(filepath.Join(root, ".gs", "state.json"), &state); err != nil && !os.IsNotExist(err) {
			return InfoOutput{}, err
		}
	}
	baseCommit := clibase.FirstNonEmpty(state.BaseCommitID, ws.BaseCommitID)
	return InfoOutput{
		Kind:                "checkout",
		Root:                root,
		Workspace:           ws.Account + ":" + ws.Slice,
		SliceRef:            ws.Account + "/" + ws.Slice,
		SliceID:             ws.SliceID,
		BaseCommitID:        baseCommit,
		IncludedPaths:       ws.IncludedPaths,
		Layout:              ws.Layout,
		RootPrefix:          ws.RootPrefix,
		FilesUnder:          FilesLocationForLayout(ws.IncludedPaths, ws.Layout),
		ChangesetID:         state.CurrentChangesetID,
		PatchsetID:          state.CurrentPatchsetID,
		StackID:             state.ActiveStackID,
		AgentGuides:         DiscoverWorkspaceAgentGuidesAt(root, ws.IncludedPaths),
		AncestorAgentGuides: ListLocalAncestorAgentGuides(filepath.Join(root, ".gs")),
		AgentConfigs:        DiscoverWorkspaceAgentConfigsAt(root, ws.IncludedPaths),
	}, nil
}

// InspectLazyLocal returns local metadata for a recorded lazy workspace.
func InspectLazyLocal(deps Deps, rec mountd.Record) InfoOutput {
	mounted := deps.isMounted(rec.MountPath)
	backend := clibase.FirstNonEmpty(rec.Backend, mountd.BackendAuto)
	if mounted && deps.CallMountDaemon != nil {
		if status, err := deps.CallMountDaemon(rec.ID, mountd.ControlRequest{Op: "status"}); err == nil && status.Backend != "" {
			backend = status.Backend
		}
	}
	gsDir := ""
	if deps.MountGsDir != nil {
		gsDir = deps.MountGsDir(rec.ID)
	}
	var state wsmeta.State
	if gsDir != "" {
		_ = wsmeta.ReadJSONFile(filepath.Join(gsDir, "state.json"), &state)
	}
	baseCommit := clibase.FirstNonEmpty(rec.BaseCommit, state.BaseCommitID)

	out := InfoOutput{
		Kind:                "lazy",
		Root:                rec.MountPath,
		Workspace:           rec.Account + ":" + rec.Slice,
		SliceRef:            rec.Account + "/" + rec.Slice,
		SliceID:             rec.SliceID,
		BaseCommitID:        baseCommit,
		IncludedPaths:       rec.IncludedPaths,
		Layout:              rec.Layout,
		RootPrefix:          rec.RootPrefix,
		FilesUnder:          FilesLocationForLayout(rec.IncludedPaths, rec.Layout),
		MountID:             rec.ID,
		Mounted:             &mounted,
		Backend:             backend,
		ReadOnly:            rec.ReadOnly,
		ChangesetID:         state.CurrentChangesetID,
		PatchsetID:          state.CurrentPatchsetID,
		StackID:             state.ActiveStackID,
		AncestorAgentGuides: ListLocalAncestorAgentGuides(gsDir),
		Redirects:           MountRedirectPaths(rec.Redirects),
	}
	if mounted {
		out.AgentGuides = DiscoverWorkspaceAgentGuidesAt(rec.MountPath, rec.IncludedPaths)
		out.AgentConfigs = DiscoverWorkspaceAgentConfigsAt(rec.MountPath, rec.IncludedPaths)
	}
	return out
}

// LazyWorkspaceContaining returns the recorded lazy workspace whose MountPath
// equals or contains dir (choosing the deepest match if multiple exist).
func LazyWorkspaceContaining(deps Deps, dir string) (mountd.Record, bool) {
	if deps.MountRecords == nil {
		return mountd.Record{}, false
	}
	records, err := deps.MountRecords()
	if err != nil {
		return mountd.Record{}, false
	}
	cleanDir := filepath.Clean(dir)
	var best mountd.Record
	found := false
	for _, rec := range records {
		mp := filepath.Clean(rec.MountPath)
		if mp == "" {
			continue
		}
		if cleanDir == mp || strings.HasPrefix(cleanDir, mp+string(filepath.Separator)) {
			if !found || len(mp) > len(best.MountPath) {
				best = rec
				found = true
			}
		}
	}
	return best, found
}

// MountRedirectPaths returns the sorted non-empty mount-relative redirect paths.
func MountRedirectPaths(redirects []mountd.Redirect) []string {
	if len(redirects) == 0 {
		return nil
	}
	out := make([]string, 0, len(redirects))
	for _, rd := range redirects {
		if rd.Path != "" {
			out = append(out, rd.Path)
		}
	}
	sort.Strings(out)
	return out
}

// ListLocalAncestorAgentGuides enumerates read-only ancestor agent guides
// already materialized under <gsDir>/ancestor-guides.
func ListLocalAncestorAgentGuides(gsDir string) []worktree.AncestorAgentGuide {
	if strings.TrimSpace(gsDir) == "" {
		return nil
	}
	ancRoot := filepath.Join(gsDir, worktree.AncestorGuidesDirName)
	info, err := os.Stat(ancRoot)
	if err != nil || !info.IsDir() {
		return nil
	}
	var out []worktree.AncestorAgentGuide
	_ = filepath.WalkDir(ancRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(ancRoot, p)
		if err != nil {
			return nil
		}
		slashRel := filepath.ToSlash(rel)
		out = append(out, worktree.AncestorAgentGuide{
			LocalPath:  ".gs/" + worktree.AncestorGuidesDirName + "/" + slashRel,
			SourcePath: "/" + slashRel,
		})
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].LocalPath < out[j].LocalPath })
	return out
}

func workspaceSearchRoots(root string, includedPaths []string) []string {
	var ws wsmeta.Config
	isFlat := wsmeta.ReadJSONFile(filepath.Join(root, ".gs", "slice.json"), &ws) == nil && wsmeta.IsFlat(ws)
	roots := make([]string, 0, len(includedPaths)+1)
	if isFlat {
		roots = append(roots, "")
	}
	for _, p := range includedPaths {
		var rel string
		if isFlat {
			if r, err := worktree.RelPath(ws, p); err == nil {
				rel = r
			}
		} else {
			rel = strings.TrimPrefix(strings.TrimSpace(p), "/")
		}
		if rel != "" {
			roots = append(roots, rel)
		}
	}
	if !isFlat {
		roots = append(roots, "")
	}
	return roots
}

// DiscoverWorkspaceAgentGuidesAt locates AGENTS.md, CLAUDE.md, and GEMINI.md
// files under root and its included slice folders.
func DiscoverWorkspaceAgentGuidesAt(root string, includedPaths []string) []string {
	var found []string
	seen := map[string]bool{}
	guideNames := []string{"AGENTS.md", "CLAUDE.md", "GEMINI.md"}
	for _, relRoot := range workspaceSearchRoots(root, includedPaths) {
		for _, name := range guideNames {
			relPath := name
			if relRoot != "" {
				relPath = relRoot + "/" + name
			}
			if seen[relPath] {
				continue
			}
			full := filepath.Join(root, filepath.FromSlash(relPath))
			if info, err := os.Stat(full); err == nil && !info.IsDir() {
				seen[relPath] = true
				found = append(found, relPath)
			}
		}
	}
	return found
}

// DiscoverWorkspaceAgentConfigsAt locates .gitslice/config.yaml (with an agent
// section) or legacy .gitslice/agent.yaml files under root and its included
// slice folders.
func DiscoverWorkspaceAgentConfigsAt(root string, includedPaths []string) []string {
	var found []string
	seen := map[string]bool{}
	for _, relRoot := range workspaceSearchRoots(root, includedPaths) {
		unifiedRel := gitslicecfg.UnifiedConfigPath
		if relRoot != "" {
			unifiedRel = relRoot + "/" + unifiedRel
		}
		if !seen[unifiedRel] {
			full := filepath.Join(root, filepath.FromSlash(unifiedRel))
			if raw, err := os.ReadFile(full); err == nil {
				if env, perr := gitslicecfg.ParseUnifiedEnvelope(raw); perr == nil && env.Agent != nil {
					seen[unifiedRel] = true
					found = append(found, unifiedRel)
					continue
				}
			}
		}
		relPath := ".gitslice/agent.yaml"
		if relRoot != "" {
			relPath = relRoot + "/" + relPath
		}
		if seen[relPath] {
			continue
		}
		full := filepath.Join(root, filepath.FromSlash(relPath))
		if info, err := os.Stat(full); err == nil && !info.IsDir() {
			seen[relPath] = true
			found = append(found, relPath)
		}
	}
	return found
}

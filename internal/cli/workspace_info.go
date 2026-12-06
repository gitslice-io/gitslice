package cli

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gitslice.io/gitslice/internal/mountd"
)

type workspaceInfoOutput struct {
	Kind                string               `json:"kind"` // "lazy" or "checkout"
	Root                string               `json:"root"`
	Workspace           string               `json:"workspace"`
	SliceRef            string               `json:"slice_ref"`
	SliceID             string               `json:"slice_id,omitempty"`
	BaseCommitID        string               `json:"base_commit_id"`
	IncludedPaths       []string             `json:"included_paths,omitempty"`
	FilesUnder          string               `json:"files_under,omitempty"`
	MountID             string               `json:"mount_id,omitempty"`
	Mounted             *bool                `json:"mounted,omitempty"`
	Backend             string               `json:"backend,omitempty"`
	ReadOnly            bool                 `json:"read_only,omitempty"`
	LazyTree            bool                 `json:"lazy_tree,omitempty"`
	ChangesetID         string               `json:"changeset_id,omitempty"`
	PatchsetID          string               `json:"patchset_id,omitempty"`
	StackID             string               `json:"stack_id,omitempty"`
	AgentGuides         []string             `json:"agent_guides,omitempty"`
	AncestorAgentGuides []AncestorAgentGuide `json:"ancestor_agent_guides,omitempty"`
	AgentConfigs        []string             `json:"agent_configs,omitempty"`
	Redirects           []string             `json:"redirects,omitempty"`
}

func (r Runner) runWorkspaceInfo(opts commandOptions, dirArg string) error {
	target := strings.TrimSpace(dirArg)
	if target == "" {
		target = r.cwd()
	} else if !filepath.IsAbs(target) {
		target = filepath.Join(r.cwd(), target)
	}
	target, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	target = filepath.Clean(target)

	out, err := r.inspectWorkspaceLocal(target)
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(r.Stdout, "workspace: %s (%s)\n", out.Workspace, out.Kind)
	fmt.Fprintf(r.Stdout, "root: %s\n", out.Root)
	if out.FilesUnder != "" {
		fmt.Fprintf(r.Stdout, "files_under: %s\n", out.FilesUnder)
	}
	if out.BaseCommitID != "" {
		fmt.Fprintf(r.Stdout, "base_commit: %s\n", out.BaseCommitID)
	}
	if out.MountID != "" {
		state := "not mounted"
		if out.Mounted != nil && *out.Mounted {
			state = "mounted"
		}
		if out.Backend != "" {
			fmt.Fprintf(r.Stdout, "mount: %s (%s, backend %s)\n", out.MountID, state, out.Backend)
		} else {
			fmt.Fprintf(r.Stdout, "mount: %s (%s)\n", out.MountID, state)
		}
	}
	if out.ChangesetID != "" {
		fmt.Fprintf(r.Stdout, "changeset: %s\n", out.ChangesetID)
	}
	if out.StackID != "" {
		fmt.Fprintf(r.Stdout, "stack: %s\n", out.StackID)
	}
	if len(out.Redirects) > 0 {
		fmt.Fprintf(r.Stdout, "redirects: %s\n", strings.Join(out.Redirects, ", "))
	}
	return nil
}

func (r Runner) inspectWorkspaceLocal(dir string) (workspaceInfoOutput, error) {
	if rec, ok := r.lazyWorkspaceContaining(dir); ok {
		return r.inspectLazyWorkspaceLocal(rec), nil
	}
	root, err := workspaceRootFrom(dir)
	if err != nil {
		return workspaceInfoOutput{}, err
	}
	sub := r
	sub.Dir = root
	ws, err := sub.readWorkspaceConfig()
	if err != nil {
		return workspaceInfoOutput{}, err
	}
	state, err := sub.readWorkspaceState()
	if err != nil && !os.IsNotExist(err) {
		return workspaceInfoOutput{}, err
	}
	baseCommit := firstNonEmpty(state.BaseCommitID, ws.BaseCommitID)
	return workspaceInfoOutput{
		Kind:                "checkout",
		Root:                root,
		Workspace:           ws.Account + ":" + ws.Slice,
		SliceRef:            ws.Account + "/" + ws.Slice,
		SliceID:             ws.SliceID,
		BaseCommitID:        baseCommit,
		IncludedPaths:       ws.IncludedPaths,
		FilesUnder:          workspaceFilesLocation(ws.IncludedPaths),
		ChangesetID:         state.CurrentChangesetID,
		PatchsetID:          state.CurrentPatchsetID,
		StackID:             state.ActiveStackID,
		AgentGuides:         discoverWorkspaceAgentGuidesAt(root, ws.IncludedPaths),
		AncestorAgentGuides: listLocalAncestorAgentGuides(filepath.Join(root, ".gs")),
		AgentConfigs:        discoverWorkspaceAgentConfigsAt(root, ws.IncludedPaths),
	}, nil
}

func (r Runner) inspectLazyWorkspaceLocal(rec mountRecord) workspaceInfoOutput {
	mounted := isMounted(rec.MountPath)
	backend := firstNonEmpty(rec.Backend, mountd.BackendAuto)
	if mounted {
		if status, err := r.callMountDaemon(rec.ID, mountControlRequest{Op: "status"}); err == nil && status.Backend != "" {
			backend = status.Backend
		}
	}
	gsDir := r.mountGsDir(rec.ID)
	var state WorkspaceState
	_ = readJSONFile(filepath.Join(gsDir, "state.json"), &state)
	baseCommit := firstNonEmpty(rec.BaseCommit, state.BaseCommitID)

	out := workspaceInfoOutput{
		Kind:                "lazy",
		Root:                rec.MountPath,
		Workspace:           rec.Account + ":" + rec.Slice,
		SliceRef:            rec.Account + "/" + rec.Slice,
		SliceID:             rec.SliceID,
		BaseCommitID:        baseCommit,
		IncludedPaths:       rec.IncludedPaths,
		FilesUnder:          workspaceFilesLocation(rec.IncludedPaths),
		MountID:             rec.ID,
		Mounted:             &mounted,
		Backend:             backend,
		ReadOnly:            rec.ReadOnly,
		LazyTree:            rec.LazyTree,
		ChangesetID:         state.CurrentChangesetID,
		PatchsetID:          state.CurrentPatchsetID,
		StackID:             state.ActiveStackID,
		AncestorAgentGuides: listLocalAncestorAgentGuides(gsDir),
		Redirects:           mountRedirectPaths(rec.Redirects),
	}
	if mounted {
		out.AgentGuides = discoverWorkspaceAgentGuidesAt(rec.MountPath, rec.IncludedPaths)
		out.AgentConfigs = discoverWorkspaceAgentConfigsAt(rec.MountPath, rec.IncludedPaths)
	}
	return out
}

// lazyWorkspaceContaining returns the recorded lazy workspace whose MountPath
// equals or contains dir (choosing the deepest match if multiple exist).
func (r Runner) lazyWorkspaceContaining(dir string) (mountRecord, bool) {
	records, err := r.mountRecords()
	if err != nil {
		return mountRecord{}, false
	}
	cleanDir := filepath.Clean(dir)
	var best mountRecord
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

func mountRedirectPaths(redirects []mountd.Redirect) []string {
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

func listLocalAncestorAgentGuides(gsDir string) []AncestorAgentGuide {
	ancRoot := filepath.Join(gsDir, ancestorGuidesDirName)
	info, err := os.Stat(ancRoot)
	if err != nil || !info.IsDir() {
		return nil
	}
	var out []AncestorAgentGuide
	_ = filepath.WalkDir(ancRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(ancRoot, p)
		if err != nil {
			return nil
		}
		slashRel := filepath.ToSlash(rel)
		out = append(out, AncestorAgentGuide{
			LocalPath:  ".gs/" + ancestorGuidesDirName + "/" + slashRel,
			SourcePath: "/" + slashRel,
		})
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].LocalPath < out[j].LocalPath })
	return out
}

func discoverWorkspaceAgentGuidesAt(root string, includedPaths []string) []string {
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
			full := filepath.Join(root, filepath.FromSlash(relPath))
			if info, err := os.Stat(full); err == nil && !info.IsDir() {
				seen[relPath] = true
				found = append(found, relPath)
			}
		}
	}
	return found
}

func discoverWorkspaceAgentConfigsAt(root string, includedPaths []string) []string {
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
		full := filepath.Join(root, filepath.FromSlash(relPath))
		if info, err := os.Stat(full); err == nil && !info.IsDir() {
			seen[relPath] = true
			found = append(found, relPath)
		}
	}
	return found
}

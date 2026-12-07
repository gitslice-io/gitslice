package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	mountcmd "gitslice.io/gitslice/cli/internal/cmd/mount"
	"gitslice.io/gitslice/cli/mountd"
)

func TestWorkspaceInfoCheckoutLocal(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	gsDir := filepath.Join(root, ".gs")
	if err := os.MkdirAll(filepath.Join(gsDir, ancestorGuidesDirName, "acme"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "acme", "app", "sub", ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "acme", "app", ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "acme", "app", "AGENTS.md"), []byte("# app guide\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "acme", "app", ".gitslice", "agent.yaml"), []byte("version: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gsDir, ancestorGuidesDirName, "acme", "AGENTS.md"), []byte("# org guide\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(gsDir, "slice.json"), WorkspaceConfig{
		Account:       "acme",
		Slice:         "app",
		SliceID:       "slc_123",
		IncludedPaths: []string{"/acme/app"},
		BaseCommitID:  "sha256:base1",
	}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(gsDir, "state.json"), WorkspaceState{
		BaseCommitID:       "sha256:base2",
		ActiveStackID:      "stk_abc",
		CurrentChangesetID: "cs_xyz",
		CurrentPatchsetID:  "ps_1",
	}, 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	r := Runner{
		Home:   home,
		Dir:    filepath.Join(root, "acme", "app", "sub"),
		Stdout: &stdout,
		Stderr: &stderr,
	}
	if err := r.Run(context.Background(), []string{"workspace", "info", "--local", "--json"}); err != nil {
		t.Fatalf("gs workspace info failed: %v (stderr=%s)", err, stderr.String())
	}
	var got workspaceInfoOutput
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode json: %v (raw=%s)", err, stdout.String())
	}
	if got.Kind != "checkout" {
		t.Fatalf("kind = %q, want checkout", got.Kind)
	}
	if got.Root != root {
		t.Fatalf("root = %q, want %q", got.Root, root)
	}
	if got.Workspace != "acme:app" || got.SliceRef != "acme/app" || got.SliceID != "slc_123" {
		t.Fatalf("unexpected slice identity: %+v", got)
	}
	if got.BaseCommitID != "sha256:base2" {
		t.Fatalf("base_commit_id = %q, want sha256:base2", got.BaseCommitID)
	}
	if got.FilesUnder != "./acme/app" {
		t.Fatalf("files_under = %q, want ./acme/app", got.FilesUnder)
	}
	if got.ChangesetID != "cs_xyz" || got.PatchsetID != "ps_1" || got.StackID != "stk_abc" {
		t.Fatalf("unexpected active changeset state: %+v", got)
	}
	if !reflect.DeepEqual(got.AgentGuides, []string{"acme/app/AGENTS.md"}) {
		t.Fatalf("agent_guides = %+v", got.AgentGuides)
	}
	wantAnc := []AncestorAgentGuide{{LocalPath: ".gs/ancestor-guides/acme/AGENTS.md", SourcePath: "/acme/AGENTS.md"}}
	if !reflect.DeepEqual(got.AncestorAgentGuides, wantAnc) {
		t.Fatalf("ancestor_agent_guides = %+v, want %+v", got.AncestorAgentGuides, wantAnc)
	}
	if !reflect.DeepEqual(got.AgentConfigs, []string{"acme/app/.gitslice/agent.yaml"}) {
		t.Fatalf("agent_configs = %+v", got.AgentConfigs)
	}
}

func TestWorkspaceInfoLazyLocalAndMountListEnriched(t *testing.T) {
	home := t.TempDir()
	mountDir := filepath.Join(t.TempDir(), "mnt")
	subDir := filepath.Join(mountDir, "acme", "app", "pkg")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	r := Runner{Home: home}
	id, err := newMountID()
	if err != nil {
		t.Fatal(err)
	}
	rec := mountRecord{
		ID:            id,
		Account:       "acme",
		Slice:         "app",
		SliceID:       "slc_lazy",
		MountPath:     mountDir,
		BaseCommit:    "sha256:lazybase",
		Files:         42,
		IncludedPaths: []string{"/acme/app"},
		Backend:       mountd.BackendNFS,
		LazyTree:      true,
		Redirects: []mountd.Redirect{
			{Path: "acme/app/target", Type: mountd.RedirectTypeAuto},
		},
	}
	if err := r.writeMountRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(r.mountGsDir(id), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(r.mountGsDir(id), "state.json"), WorkspaceState{
		BaseCommitID:       rec.BaseCommit,
		ActiveStackID:      "stk_lazy",
		CurrentChangesetID: "cs_lazy",
		CurrentPatchsetID:  "ps_lazy",
	}, 0o644); err != nil {
		t.Fatal(err)
	}

	prevIsMounted := mountcmd.IsMounted
	mountcmd.IsMounted = func(string) bool { return false }
	t.Cleanup(func() { mountcmd.IsMounted = prevIsMounted })

	var stdout, stderr bytes.Buffer
	r.Stdout = &stdout
	r.Stderr = &stderr
	if err := r.Run(context.Background(), []string{"workspace", "info", subDir, "--json"}); err != nil {
		t.Fatalf("gs workspace info (lazy) failed: %v (stderr=%s)", err, stderr.String())
	}
	var info workspaceInfoOutput
	if err := json.Unmarshal(stdout.Bytes(), &info); err != nil {
		t.Fatalf("decode workspace info: %v", err)
	}
	if info.Kind != "lazy" || info.Root != mountDir || info.MountID != id {
		t.Fatalf("unexpected lazy workspace info: %+v", info)
	}
	if info.Mounted == nil || *info.Mounted {
		t.Fatalf("mounted = %v, want false", info.Mounted)
	}
	if info.Backend != mountd.BackendNFS || !info.LazyTree || info.FilesUnder != "./acme/app" {
		t.Fatalf("unexpected lazy metadata: %+v", info)
	}
	if info.ChangesetID != "cs_lazy" || info.StackID != "stk_lazy" {
		t.Fatalf("unexpected changeset info: %+v", info)
	}
	if !reflect.DeepEqual(info.Redirects, []string{"acme/app/target"}) {
		t.Fatalf("redirects = %+v", info.Redirects)
	}

	// Verify gs mount list --json exposes the enriched metadata fields too.
	stdout.Reset()
	stderr.Reset()
	if err := r.Run(context.Background(), []string{"mount", "list", "--json"}); err != nil {
		t.Fatalf("gs mount list --json failed: %v (stderr=%s)", err, stderr.String())
	}
	var listResp struct {
		Workspaces []mountListEntry `json:"workspaces"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &listResp); err != nil {
		t.Fatalf("decode mount list: %v", err)
	}
	if len(listResp.Workspaces) != 1 {
		t.Fatalf("len(workspaces) = %d, want 1", len(listResp.Workspaces))
	}
	entry := listResp.Workspaces[0]
	if entry.SliceRef != "acme/app" || entry.FilesUnder != "./acme/app" || entry.Backend != mountd.BackendNFS || !entry.LazyTree {
		t.Fatalf("unexpected mount list entry: %+v", entry)
	}
	if entry.ChangesetID != "cs_lazy" || entry.StackID != "stk_lazy" || !reflect.DeepEqual(entry.Redirects, []string{"acme/app/target"}) {
		t.Fatalf("unexpected mount list changeset/redirects: %+v", entry)
	}
}

func TestWorkspaceInfoOutsideWorkspace(t *testing.T) {
	var stdout, stderr bytes.Buffer
	r := Runner{
		Home:   t.TempDir(),
		Dir:    t.TempDir(),
		Stdout: &stdout,
		Stderr: &stderr,
	}
	err := r.Run(context.Background(), []string{"workspace", "info", "--json"})
	if !isUserErrorCode(err, "not_in_workspace") {
		t.Fatalf("expected not_in_workspace error, got %v", err)
	}
}

func TestMountEnsureAlreadyMountedSucceedsWithUnifiedJSON(t *testing.T) {
	home := t.TempDir()
	mountDir := filepath.Join(t.TempDir(), "mnt")
	if err := os.MkdirAll(filepath.Join(mountDir, "acme", "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mountDir, "acme", "app", "AGENTS.md"), []byte("# guide\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	r := Runner{Home: home}
	id, err := newMountID()
	if err != nil {
		t.Fatal(err)
	}
	rec := mountRecord{
		ID:            id,
		Account:       "acme",
		Slice:         "app",
		SliceID:       "slc_1",
		MountPath:     mountDir,
		BaseCommit:    "sha256:abc123",
		Files:         7,
		IncludedPaths: []string{"/acme/app"},
		Backend:       mountd.BackendAuto,
	}
	if err := r.writeMountRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(r.mountGsDir(id), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(r.mountGsDir(id), "state.json"), WorkspaceState{
		BaseCommitID:       rec.BaseCommit,
		ActiveStackID:      "stk_1",
		CurrentChangesetID: "cs_1",
	}, 0o644); err != nil {
		t.Fatal(err)
	}

	// Start a fake per-mount control socket answering Op:"status".
	sockPath := r.mountControlPath(id)
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			var req mountControlRequest
			_ = json.NewDecoder(conn).Decode(&req)
			_ = json.NewEncoder(conn).Encode(mountControlReply{
				Backend: mountd.BackendNFS,
			})
			_ = conn.Close()
		}
	}()

	prevIsMounted := mountcmd.IsMounted
	mountcmd.IsMounted = func(path string) bool { return filepath.Clean(path) == filepath.Clean(mountDir) }
	t.Cleanup(func() { mountcmd.IsMounted = prevIsMounted })

	// 1. Without --ensure, gs mount still returns already_mounted error.
	var stdout, stderr bytes.Buffer
	r.Stdout = &stdout
	r.Stderr = &stderr
	err = r.Run(context.Background(), []string{"mount", mountDir})
	if !isUserErrorCode(err, "already_mounted") {
		t.Fatalf("expected already_mounted without --ensure, got %v", err)
	}

	// 2. With --ensure --json, gs mount succeeds with already_mounted=true and unified fields.
	stdout.Reset()
	stderr.Reset()
	if err := r.Run(context.Background(), []string{"mount", "--ensure", mountDir, "--json"}); err != nil {
		t.Fatalf("gs mount --ensure failed: %v (stderr=%s)", err, stderr.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("decode mount --ensure json: %v (raw=%s)", err, stdout.String())
	}
	if payload["kind"] != "lazy" || payload["root"] != mountDir || payload["slice_ref"] != "acme/app" {
		t.Fatalf("unexpected unified mount payload: %+v", payload)
	}
	if payload["files_under"] != "./acme/app" || payload["backend"] != mountd.BackendNFS || payload["already_mounted"] != true {
		t.Fatalf("unexpected backend/already_mounted fields: %+v", payload)
	}
	if payload["changeset_id"] != "cs_1" || payload["stack_id"] != "stk_1" {
		t.Fatalf("unexpected changeset fields: %+v", payload)
	}

	// 3. --ensure with --foreground is rejected cleanly.
	err = r.Run(context.Background(), []string{"mount", "--ensure", "--foreground", mountDir})
	if !isUserErrorCode(err, "invalid_args") {
		t.Fatalf("expected invalid_args for --ensure --foreground, got %v", err)
	}
}

func TestMountRedirectFlagValidationAndLiveEnsureApply(t *testing.T) {
	home := t.TempDir()
	mountDir := filepath.Join(t.TempDir(), "mnt")
	if err := os.MkdirAll(mountDir, 0o755); err != nil {
		t.Fatal(err)
	}

	r := Runner{Home: home, Dir: t.TempDir()}
	var stdout, stderr bytes.Buffer
	r.Stdout = &stdout
	r.Stderr = &stderr

	// 1. gs init --redirect without --lazy is rejected.
	err := r.Run(context.Background(), []string{"init", "acme/app", "--redirect", "acme/app/target"})
	if !isUserErrorCode(err, "invalid_args") {
		t.Fatalf("expected invalid_args without --lazy, got %v", err)
	}

	// 2. Invalid and overlapping --redirect flags fail before creating any state.
	err = r.Run(context.Background(), []string{"mount", "--redirect", "../escape", mountDir})
	if !isUserErrorCode(err, "invalid_redirect_path") {
		t.Fatalf("expected invalid_redirect_path for ../escape, got %v", err)
	}
	err = r.Run(context.Background(), []string{"mount", "--redirect", "acme/app/target", "--redirect", "acme/app/target/debug", mountDir})
	if !isUserErrorCode(err, "invalid_redirect_path") {
		t.Fatalf("expected invalid_redirect_path for overlapping redirects, got %v", err)
	}

	// 3. mergeMountRedirects deduplicates, sorts, and rejects overlaps with existing redirects.
	id, err := newMountID()
	if err != nil {
		t.Fatal(err)
	}
	rec := mountRecord{
		ID:            id,
		Account:       "acme",
		Slice:         "app",
		MountPath:     mountDir,
		BaseCommit:    "sha256:abc",
		IncludedPaths: []string{"/acme/app"},
		Redirects:     []mountd.Redirect{{Path: "acme/app/node_modules", Type: mountd.RedirectTypeAuto}},
	}
	parsed, err := parseMountFlagRedirects([]string{"acme/app/target", "acme/app/node_modules", "acme/app/target"})
	if err != nil {
		t.Fatalf("parseMountFlagRedirects: %v", err)
	}
	merged, added, changed, err := mergeMountRedirects(rec, parsed)
	if err != nil || !changed || len(merged) != 2 || len(added) != 1 || added[0].Path != "acme/app/target" {
		t.Fatalf("unexpected mergeMountRedirects result: merged=%+v added=%+v changed=%v err=%v", merged, added, changed, err)
	}
	if _, _, _, overlapErr := mergeMountRedirects(rec, []mountd.Redirect{{Path: "acme/app/node_modules/sub", Type: mountd.RedirectTypeAuto}}); !isUserErrorCode(overlapErr, "invalid_redirect_path") {
		t.Fatalf("expected overlap error, got %v", overlapErr)
	}

	// 4. gs mount --ensure --redirect applies missing redirects live on an already-mounted workspace.
	if err := r.writeMountRecord(rec); err != nil {
		t.Fatal(err)
	}
	sockPath := r.mountControlPath(id)
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	appliedPaths := make(chan string, 4)
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			var req mountControlRequest
			_ = json.NewDecoder(conn).Decode(&req)
			switch req.Op {
			case "status":
				_ = json.NewEncoder(conn).Encode(mountControlReply{Backend: mountd.BackendFUSE})
			case "redirect_apply":
				if req.Redirect != nil {
					appliedPaths <- req.Redirect.Path
				}
				_ = json.NewEncoder(conn).Encode(mountControlReply{})
			}
			_ = conn.Close()
		}
	}()

	prevIsMounted := mountcmd.IsMounted
	mountcmd.IsMounted = func(path string) bool { return filepath.Clean(path) == filepath.Clean(mountDir) }
	t.Cleanup(func() { mountcmd.IsMounted = prevIsMounted })

	stdout.Reset()
	stderr.Reset()
	if err := r.Run(context.Background(), []string{"mount", "--ensure", "--redirect", "acme/app/target", mountDir, "--json"}); err != nil {
		t.Fatalf("gs mount --ensure --redirect failed: %v (stderr=%s)", err, stderr.String())
	}
	select {
	case got := <-appliedPaths:
		if got != "acme/app/target" {
			t.Fatalf("redirect_apply path = %q, want acme/app/target", got)
		}
	default:
		t.Fatal("expected redirect_apply call for new redirect on --ensure")
	}
	var payload map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("decode json: %v", err)
	}
	rawRedirects, _ := payload["redirects"].([]any)
	gotRedirects := make([]string, 0, len(rawRedirects))
	for _, item := range rawRedirects {
		gotRedirects = append(gotRedirects, item.(string))
	}
	if !reflect.DeepEqual(gotRedirects, []string{"acme/app/node_modules", "acme/app/target"}) {
		t.Fatalf("payload redirects = %+v", gotRedirects)
	}
}

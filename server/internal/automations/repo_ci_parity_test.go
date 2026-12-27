package automations

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"gitslice.io/gitslice/contracts/automationspec"
	"gopkg.in/yaml.v3"
)

type osRepoTreeReader struct {
	dir string
}

func (r osRepoTreeReader) resolve(treePath string) string {
	rel := strings.TrimPrefix(treePath, "/gitslice")
	rel = strings.TrimPrefix(rel, "/")
	return filepath.Join(r.dir, filepath.FromSlash(rel))
}

func (r osRepoTreeReader) ReadFile(_ context.Context, _, treePath string) ([]byte, error) {
	return os.ReadFile(r.resolve(treePath))
}

func (r osRepoTreeReader) ListDir(_ context.Context, _, treeDir string) ([]string, error) {
	entries, err := os.ReadDir(r.resolve(treeDir))
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(treeDir, "/")
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		out = append(out, base+"/"+e.Name())
	}
	return out, nil
}

func loadRepoAutomationsFile(t *testing.T, dir string) (*File, string) {
	t.Helper()
	loaded, err := automationspec.LoadFolder(context.Background(), osRepoTreeReader{dir: dir}, "fs", "gitslice", "/gitslice", os.ErrNotExist)
	if err != nil {
		t.Fatalf("load %s: %v", dir, err)
	}
	if loaded.Found {
		if len(loaded.Problems) > 0 {
			t.Fatalf("parse %s: %+v", dir, loaded.Problems)
		}
		if loaded.File != nil && len(loaded.File.Automations) > 0 {
			src := filepath.Join(dir, ".gitslice", "config.yaml")
			if loaded.SourceFile != "" {
				src = osRepoTreeReader{dir: dir}.resolve(loaded.SourceFile)
			}
			return loaded.File, src
		}
	}
	unifiedPath := filepath.Join(dir, ".gitslice", "config.yaml")
	legacyPath := filepath.Join(dir, ".gitslice", "automations.yaml")
	raw, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatalf("read %s (or %s): %v", unifiedPath, legacyPath, err)
	}
	f, err := Parse(raw)
	if err != nil {
		t.Fatalf("parse %s: %v", legacyPath, err)
	}
	return f, legacyPath
}

type ghWorkflow struct {
	On struct {
		Push struct {
			Branches []string `yaml:"branches"`
			Paths    []string `yaml:"paths"`
		} `yaml:"push"`
	} `yaml:"on"`
	Jobs map[string]ghJob `yaml:"jobs"`
}

type ghJob struct {
	Name     string `yaml:"name"`
	If       string `yaml:"if"`
	Strategy struct {
		Matrix map[string][]string `yaml:"matrix"`
	} `yaml:"strategy"`
	Services map[string]struct {
		Image string `yaml:"image"`
	} `yaml:"services"`
	Steps []struct {
		Name string `yaml:"name"`
		Run  string `yaml:"run"`
	} `yaml:"steps"`
}

func loadRepoGitHubCIWorkflow(t *testing.T, root string) ghWorkflow {
	t.Helper()
	return loadRepoGitHubWorkflow(t, root, "ci.yml")
}

func loadRepoGitHubWorkflow(t *testing.T, root, name string) ghWorkflow {
	t.Helper()
	path := filepath.Join(root, ".github", "workflows", name)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read .github/workflows/%s: %v", name, err)
	}
	var wf ghWorkflow
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatalf("parse .github/workflows/%s: %v", name, err)
	}
	if len(wf.Jobs) == 0 {
		t.Fatalf(".github/workflows/%s defines no jobs", name)
	}
	return wf
}

func expandGitHubJobCheckNames(jobID string, job ghJob) []string {
	baseName := strings.TrimSpace(job.Name)
	if baseName == "" {
		baseName = jobID
	}
	if len(job.Strategy.Matrix) == 0 {
		return []string{baseName}
	}
	var keys []string
	for k := range job.Strategy.Matrix {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	names := []string{baseName}
	for _, k := range keys {
		vals := job.Strategy.Matrix[k]
		placeholder := "${{ matrix." + k + " }}"
		var next []string
		for _, n := range names {
			for _, v := range vals {
				if strings.Contains(n, placeholder) {
					next = append(next, strings.ReplaceAll(n, placeholder, v))
				} else {
					next = append(next, n+" ("+v+")")
				}
			}
		}
		names = next
	}
	return names
}

func discoverRepoGoModules(t *testing.T, root string) []string {
	t.Helper()
	var mods []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == ".gs" || name == "node_modules" || name == "web" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == "go.mod" {
			rel, err := filepath.Rel(root, filepath.Dir(p))
			if err != nil {
				return err
			}
			mods = append(mods, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo for go.mod: %v", err)
	}
	sort.Strings(mods)
	return mods
}

// TestRepositoryCIAndGitHubActionsParity enforces parity between Gitslice CI
// (.gitslice/automations.yaml + subfolder automations.yaml + ci/Dockerfile)
// and .github/workflows/ci.yml so Go modules, DB service versions, Worker/Web
// suites, and newly added CI jobs never silently drift apart.
func TestRepositoryCIAndGitHubActionsParity(t *testing.T) {
	root := filepath.Clean("../../..")
	if _, err := os.Stat(filepath.Join(root, ".github", "workflows", "ci.yml")); err != nil {
		t.Skip("repo .github/workflows/ci.yml not present in standalone server slice")
	}
	wf := loadRepoGitHubCIWorkflow(t, root)

	// 1. Parse root .gitslice/config.yaml (with legacy .gitslice/automations.yaml fallback).
	rootAuto, _ := loadRepoAutomationsFile(t, root)

	// Verify every expected Go CI automation exists, is required, and uses daemon container bash.
	for _, checkName := range []string{"gofmt", "vet", "test", "build", "proto", "e2e-postgres", "e2e-cli", "e2e-rpc", "e2e-mysql", "e2e-tidb"} {
		auto, ok := rootAuto.Automations[checkName]
		if !ok {
			t.Fatalf(".gitslice/automations.yaml missing required CI automation %q", checkName)
		}
		if !auto.Required {
			t.Errorf(".gitslice/automations.yaml automation %q must be required: true", checkName)
		}
		if auto.Action.Kind != ActionBash || !auto.Action.Bash.UsesDaemonContainer() {
			t.Errorf(".gitslice/automations.yaml automation %q must be a daemon-container action.bash", checkName)
		}
	}

	// 2. Go module parity across repo go.mod files, .gitslice/Dockerfile, .gitslice/automations.yaml, and ci.yml.
	goMods := discoverRepoGoModules(t, root)
	if len(goMods) == 0 {
		t.Fatal("discovered no go.mod files")
	}
	dockerfileBytes, err := os.ReadFile(filepath.Join(root, ".gitslice", "Dockerfile"))
	if err != nil {
		t.Fatalf("read .gitslice/Dockerfile: %v", err)
	}
	dockerfile := string(dockerfileBytes)

	ghGoJob, ok := wf.Jobs["go"]
	if !ok {
		t.Fatal(".github/workflows/ci.yml missing 'go' job")
	}
	var ghVetRun, ghTestRun, ghBuildAll string
	for _, step := range ghGoJob.Steps {
		if strings.Contains(step.Run, "go vet") {
			ghVetRun += "\n" + step.Run
		}
		if strings.Contains(step.Run, "go test") {
			ghTestRun += "\n" + step.Run
		}
		if strings.Contains(step.Run, "go build") {
			ghBuildAll += "\n" + step.Run
		}
	}
	vetAuto := rootAuto.Automations["vet"]
	testAuto := rootAuto.Automations["test"]
	buildAuto := rootAuto.Automations["build"]
	if rootAuto.Defaults == nil || rootAuto.Defaults.Build == nil {
		t.Fatal(".gitslice/automations.yaml must define defaults.build")
	}

	for _, modDir := range goMods {
		goModPath := "go.mod"
		goSumPath := "go.sum"
		if modDir != "." {
			goModPath = modDir + "/go.mod"
			goSumPath = modDir + "/go.sum"
		}
		if !slices.Contains(rootAuto.Defaults.Build.Inputs, goModPath) || !slices.Contains(rootAuto.Defaults.Build.Inputs, goSumPath) {
			t.Errorf(".gitslice/automations.yaml defaults.build.inputs missing %s / %s", goModPath, goSumPath)
		}
		if !strings.Contains(dockerfile, goModPath) {
			t.Errorf("ci/Dockerfile missing %s", goModPath)
		}
		if modDir != "." {
			if !strings.Contains(vetAuto.Action.Bash.Run, modDir) {
				t.Errorf(".gitslice/automations.yaml vet automation missing Go module %q", modDir)
			}
			if !strings.Contains(testAuto.Action.Bash.Run, modDir) {
				t.Errorf(".gitslice/automations.yaml test automation missing Go module %q", modDir)
			}
			if !strings.Contains(ghVetRun, modDir) {
				t.Errorf(".github/workflows/ci.yml go vet step missing Go module %q", modDir)
			}
			if !strings.Contains(ghTestRun, modDir) {
				t.Errorf(".github/workflows/ci.yml go test step missing Go module %q", modDir)
			}
		}
	}
	for _, targetOS := range []string{"darwin", "windows"} {
		if !strings.Contains(buildAuto.Action.Bash.Run, targetOS) {
			t.Errorf(".gitslice/automations.yaml build automation missing cross-OS target %q", targetOS)
		}
		if !strings.Contains(ghBuildAll, targetOS) {
			t.Errorf(".github/workflows/ci.yml go build step missing cross-OS target %q", targetOS)
		}
	}

	// 3. Database service image parity (postgres, mysql, tidb) and E2E package coverage.
	for _, svcName := range []string{"postgres", "mysql", "tidb"} {
		ghJobSpec, ok := wf.Jobs[svcName]
		if !ok {
			t.Errorf(".github/workflows/ci.yml missing %q job", svcName)
			continue
		}
		ghImg := ghJobSpec.Services[svcName].Image
		gsSvc, ok := rootAuto.Services[svcName]
		if !ok {
			t.Errorf(".gitslice/automations.yaml missing service %q", svcName)
			continue
		}
		if gsSvc.Image != ghImg {
			t.Errorf("service %q image drift: .gitslice/automations.yaml=%q vs .github/workflows/ci.yml=%q", svcName, gsSvc.Image, ghImg)
		}
	}
	var ghPGSteps string
	for _, st := range wf.Jobs["postgres"].Steps {
		ghPGSteps += "\n" + st.Run
	}
	for checkName, pkg := range map[string]string{
		"e2e-postgres": "./postgres",
		"e2e-cli":      "./tests/cli",
		"e2e-rpc":      "./tests/rpc",
	} {
		auto, ok := rootAuto.Automations[checkName]
		if !ok || auto.Action.Bash == nil || !strings.Contains(auto.Action.Bash.Run, pkg) {
			t.Errorf(".gitslice/automations.yaml automation %q missing package %s", checkName, pkg)
		}
		if !strings.Contains(ghPGSteps, pkg) {
			t.Errorf(".github/workflows/ci.yml postgres job missing package %s", pkg)
		}
	}
	for _, dbCheck := range []string{"e2e-mysql", "e2e-tidb"} {
		auto, ok := rootAuto.Automations[dbCheck]
		if !ok || auto.Action.Bash == nil || !strings.Contains(auto.Action.Bash.Run, "TestNormalizeMySQLDSN|TestMySQL") {
			t.Errorf(".gitslice/automations.yaml automation %q missing MySQL/TiDB test filter", dbCheck)
		}
	}

	// 4. Folder-scoped JS/TS CI parity (only for non-manual jobs still in ci.yml).
	var folderSuites []string
	if job, ok := wf.Jobs["web"]; ok && !strings.Contains(job.If, "workflow_dispatch") {
		folderSuites = append(folderSuites, "web")
	}
	if job, ok := wf.Jobs["edge-cache"]; ok && !strings.Contains(job.If, "workflow_dispatch") {
		folderSuites = append(folderSuites, filepath.Join("workers", "edge-cache"))
	}
	if workersJob, ok := wf.Jobs["workers"]; ok && !strings.Contains(workersJob.If, "workflow_dispatch") {
		for _, w := range workersJob.Strategy.Matrix["worker"] {
			folderSuites = append(folderSuites, filepath.Join("workers", w))
		}
	}
	for jobID, job := range wf.Jobs {
		if strings.Contains(job.If, "workflow_dispatch") {
			continue
		}
		if workerName, ok := strings.CutPrefix(jobID, "worker-"); ok && workerName != "" {
			folderSuites = append(folderSuites, filepath.Join("workers", workerName))
		}
	}
	sort.Strings(folderSuites)
	for _, dir := range folderSuites {
		autoFile, autoPath := loadRepoAutomationsFile(t, filepath.Join(root, dir))
		dfPath := filepath.Join(root, dir, "ci", "Dockerfile")
		requiredCount := 0
		for name, a := range autoFile.Automations {
			if !a.Required {
				continue
			}
			requiredCount++
			if !slices.Contains(a.On, EventChangesetCreated) || !slices.Contains(a.On, EventChangesetUpdated) {
				t.Errorf("%s required automation %q must trigger on changeset.created and changeset.updated, got %v", autoPath, name, a.On)
			}
			if a.Action.Kind != ActionBash || !a.Action.Bash.UsesDaemonContainer() {
				t.Errorf("%s required automation %q must be a daemon-container action.bash", autoPath, name)
			}
		}
		if requiredCount == 0 {
			t.Errorf("%s must define at least one required: true CI automation", autoPath)
		}
		if _, err := os.Stat(dfPath); err != nil {
			t.Errorf("missing CI Dockerfile for %s (%s): %v", dir, dfPath, err)
		}
	}

	// 5. Every non-manual job in .github/workflows/ci.yml must either be mirrored in
	//    Gitslice CI or explicitly allowlisted as GitHub-only (gated by github-ci).
	mirroredJobs := map[string]bool{
		"go":                         true,
		"proto":                      true,
		"web":                        true,
		"workers":                    true,
		"worker-agents":              true,
		"worker-automation-dispatch": true,
		"worker-doorbell":            true,
		"edge-cache":                 true,
		"postgres":                   true,
		"mysql":                      true,
		"tidb":                       true,
	}
	githubOnlyAllowlist := map[string]bool{
		// Path-filter orchestrator job synced from compiled proto/config/v1 checks via ops/ci/gh-path-filter.
		"changes": true,
		// Requires nested Docker Compose + Playwright Chromium; gated on every
		// changeset via the github-ci automation in .gitslice/automations.yaml.
		"selfhost-e2e": true,
	}
	for jobID, job := range wf.Jobs {
		if strings.Contains(job.If, "workflow_dispatch") {
			continue
		}
		if !mirroredJobs[jobID] && !githubOnlyAllowlist[jobID] {
			t.Errorf("GitHub Actions job %q in .github/workflows/ci.yml is neither mirrored in Gitslice CI nor allowlisted in repo_ci_parity_test.go", jobID)
		}
	}
}

// TestRepositoryGitHubCIMergeGateParity verifies that .github/workflows/ci.yml
// runs on mirrored draft changesets ("gitslice/cs-*") and that the github-ci
// automation in .gitslice/automations.yaml blocks gs submit on every non-manual
// job in .github/workflows/ci.yml.
func TestRepositoryGitHubCIMergeGateParity(t *testing.T) {
	root := filepath.Clean("../../..")
	if _, err := os.Stat(filepath.Join(root, ".github", "workflows", "ci.yml")); err != nil {
		t.Skip("repo .github/workflows/ci.yml not present in standalone server slice")
	}
	wf := loadRepoGitHubCIWorkflow(t, root)

	if !slices.Contains(wf.On.Push.Branches, "gitslice/cs-*") {
		t.Fatalf(".github/workflows/ci.yml on.push.branches = %v, must include \"gitslice/cs-*\" so mirrored draft changesets trigger full GitHub Actions CI", wf.On.Push.Branches)
	}

	var wantCheckNames []string
	for jobID, job := range wf.Jobs {
		if strings.Contains(job.If, "workflow_dispatch") {
			continue
		}
		wantCheckNames = append(wantCheckNames, expandGitHubJobCheckNames(jobID, job)...)
	}
	sort.Strings(wantCheckNames)

	autoFile, _ := loadRepoAutomationsFile(t, root)
	ghCI, ok := autoFile.Automations["github-ci"]
	if !ok {
		t.Fatal(".gitslice/automations.yaml missing required 'github-ci' merge-gate automation")
	}
	if !slices.Contains(ghCI.On, EventChangesetMirrored) {
		t.Errorf("github-ci on = %v, want %q", ghCI.On, EventChangesetMirrored)
	}
	if !ghCI.Required {
		t.Errorf("github-ci must set required: true so it blocks gs submit")
	}
	if !slices.Contains(ghCI.Checks, "github-ci") {
		t.Errorf("github-ci checks = %v, must declare [github-ci] so it blocks gs submit", ghCI.Checks)
	}
	if ghCI.Action.Kind != ActionUses || ghCI.Action.Uses == nil || ghCI.Action.Uses.Ref != "//gitslice/automations/github-actions-ci" {
		t.Fatalf("github-ci action = %+v, want uses //gitslice/automations/github-actions-ci", ghCI.Action)
	}
	if got := ghCI.Action.Uses.With["check_name"]; got != "github-ci" {
		t.Errorf("github-ci with.check_name = %q, want \"github-ci\"", got)
	}

	rawConfigured := strings.Split(ghCI.Action.Uses.With["checks"], ",")
	var gotCheckNames []string
	for _, s := range rawConfigured {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			gotCheckNames = append(gotCheckNames, trimmed)
		}
	}
	sort.Strings(gotCheckNames)
	if !slices.Equal(gotCheckNames, wantCheckNames) {
		t.Errorf("github-ci with.checks mismatch with .github/workflows/ci.yml:\n  got:  %v\n  want: %v", gotCheckNames, wantCheckNames)
	}

	// Verify the /gitslice/automations/github-actions-ci.yaml reference parses,
	// and when the sibling /gitslice/automations folder is present in the
	// checkout (e.g. gitslice:home), also verify template resolution and binding.
	ref, err := ParseUsesRef(ghCI.Action.Uses.Ref)
	if err != nil {
		t.Fatalf("ParseUsesRef: %v", err)
	}
	var tplBytes []byte
	for _, candidate := range []string{
		filepath.Join(root, "automations", "github-actions-ci.yaml"),
		filepath.Join(root, "..", "automations", "github-actions-ci.yaml"),
	} {
		if b, readErr := os.ReadFile(candidate); readErr == nil {
			tplBytes = b
			break
		}
	}
	if len(tplBytes) == 0 {
		return
	}
	tree := validateTestTree{
		"tree-main": {
			"/gitslice/automations/github-actions-ci.yaml": string(tplBytes),
		},
	}
	loaded, err := ResolveTemplate(context.Background(), tree, nil, "gitslice", "commit-1", "tree-main", ref)
	if err != nil {
		t.Fatalf("ResolveTemplate: %v", err)
	}
	bound, err := BindTemplate(ghCI, "gitslice", loaded, nil, nil)
	if err != nil {
		t.Fatalf("BindTemplate(github-ci): %v", err)
	}
	if bound.Inputs["check_name"] != "github-ci" {
		t.Errorf("bound check_name = %q, want github-ci", bound.Inputs["check_name"])
	}
}

// TestRepositoryRunnerCrossOSMergeGateParity verifies that
// .github/workflows/runner-cross-os.yml and the path-scoped required
// runner-cross-os automation in .gitslice/automations.yaml stay in sync on
// trigger paths, branch patterns, and matrix check names.
func TestRepositoryRunnerCrossOSMergeGateParity(t *testing.T) {
	root := filepath.Clean("../../..")
	if _, err := os.Stat(filepath.Join(root, ".github", "workflows", "runner-cross-os.yml")); err != nil {
		t.Skip("repo .github/workflows/runner-cross-os.yml not present in standalone server slice")
	}
	wf := loadRepoGitHubWorkflow(t, root, "runner-cross-os.yml")

	if !slices.Contains(wf.On.Push.Branches, "gitslice/cs-*") {
		t.Fatalf(".github/workflows/runner-cross-os.yml on.push.branches = %v, must include \"gitslice/cs-*\"", wf.On.Push.Branches)
	}

	var wantCheckNames []string
	for jobID, job := range wf.Jobs {
		if strings.Contains(job.If, "workflow_dispatch") {
			continue
		}
		wantCheckNames = append(wantCheckNames, expandGitHubJobCheckNames(jobID, job)...)
	}
	sort.Strings(wantCheckNames)

	autoFile, _ := loadRepoAutomationsFile(t, root)
	gate, ok := autoFile.Automations["runner-cross-os"]
	if !ok {
		t.Fatal(".gitslice/automations.yaml missing required 'runner-cross-os' merge-gate automation")
	}
	if !slices.Contains(gate.On, EventChangesetMirrored) {
		t.Errorf("runner-cross-os on = %v, want %q", gate.On, EventChangesetMirrored)
	}
	if !gate.Required {
		t.Errorf("runner-cross-os must set required: true so it blocks gs submit on relevant paths")
	}
	if !slices.Contains(gate.Checks, "runner-cross-os") {
		t.Errorf("runner-cross-os checks = %v, must declare [runner-cross-os]", gate.Checks)
	}
	if gate.Action.Kind != ActionUses || gate.Action.Uses == nil || gate.Action.Uses.Ref != "//gitslice/automations/github-actions-ci" {
		t.Fatalf("runner-cross-os action = %+v, want uses //gitslice/automations/github-actions-ci", gate.Action)
	}
	if got := gate.Action.Uses.With["check_name"]; got != "runner-cross-os" {
		t.Errorf("runner-cross-os with.check_name = %q, want \"runner-cross-os\"", got)
	}

	wantPaths := append([]string(nil), wf.On.Push.Paths...)
	gotPaths := append([]string(nil), gate.Paths...)
	sort.Strings(wantPaths)
	sort.Strings(gotPaths)
	if !slices.Equal(gotPaths, wantPaths) {
		t.Errorf("runner-cross-os paths mismatch with .github/workflows/runner-cross-os.yml:\n  got:  %v\n  want: %v", gotPaths, wantPaths)
	}

	rawConfigured := strings.Split(gate.Action.Uses.With["checks"], ",")
	var gotCheckNames []string
	for _, s := range rawConfigured {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			gotCheckNames = append(gotCheckNames, trimmed)
		}
	}
	sort.Strings(gotCheckNames)
	if !slices.Equal(gotCheckNames, wantCheckNames) {
		t.Errorf("runner-cross-os with.checks mismatch with .github/workflows/runner-cross-os.yml:\n  got:  %v\n  want: %v", gotCheckNames, wantCheckNames)
	}
}

// TestGitHubCIPathFilterSyncedWithGitsliceChecks verifies that
// .github/workflows/ci.yml invokes the type-safe Go path filter
// (ops/ci/gh-path-filter, backed by compiled proto/config/v1.ChecksFile and
// internal/checks.ResolvePlan) and that its rules stay in sync with
// .gitslice/checks.yaml.
func TestGitHubCIPathFilterSyncedWithGitsliceChecks(t *testing.T) {
	root := filepath.Clean("../../..")
	if _, err := os.Stat(filepath.Join(root, ".github", "workflows", "ci.yml")); err != nil {
		t.Skip("repo .github/workflows/ci.yml not present in standalone server slice")
	}
	wf := loadRepoGitHubCIWorkflow(t, root)

	changesJob, ok := wf.Jobs["changes"]
	if !ok {
		t.Fatal(".github/workflows/ci.yml missing 'changes' path-filter job")
	}
	var changesSteps string
	for _, st := range changesJob.Steps {
		changesSteps += "\n" + st.Run
	}
	if !strings.Contains(changesSteps, "go run ./ci/gh-path-filter") {
		t.Fatalf(".github/workflows/ci.yml changes job must invoke 'go run ./ci/gh-path-filter'")
	}

	// Verify --dump-rules contains every path glob from root .gitslice/checks.yaml.
	cmd := exec.Command("go", "run", "./ci/gh-path-filter", "--repo-root", ".", "--dump-rules")
	cmd.Dir = root
	dumpOut, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("gh-path-filter --dump-rules failed: %v\n%s", err, dumpOut)
	}
	var rules map[string][]string
	if err := json.Unmarshal(dumpOut, &rules); err != nil {
		t.Fatalf("parse --dump-rules JSON: %v\n%s", err, dumpOut)
	}

	rootAuto, _ := loadRepoAutomationsFile(t, root)

	checkGroups := map[string][]string{
		"go":       {"gofmt", "vet", "test", "build"},
		"proto":    {"proto"},
		"postgres": {"e2e-postgres", "e2e-cli", "e2e-rpc"},
		"mysql":    {"e2e-mysql"},
		"tidb":     {"e2e-tidb"},
	}
	for jobKey, checkNames := range checkGroups {
		gotPatterns := rules[jobKey]
		for _, checkName := range checkNames {
			auto, ok := rootAuto.Automations[checkName]
			if !ok {
				t.Fatalf("missing root automation %q", checkName)
			}
			for _, pat := range auto.Paths {
				if !slices.Contains(gotPatterns, pat) {
					t.Errorf("gh-path-filter rule %q missing path %q from .gitslice/automations.yaml automation %q (got %v)", jobKey, pat, checkName, gotPatterns)
				}
			}
		}
	}
}

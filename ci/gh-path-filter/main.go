// Command gh-path-filter evaluates which GitHub Actions CI jobs should run for
// a set of changed repository files by loading `.gitslice/config.yaml` and
// `.gitslice/workflows/*.yaml` through Gitslice's v2 workflow compiler
// (`contracts/workflowspec.LoadFolder`) and compiled protobuf converter
// (`contracts/configvalidate.WorkflowToProto`).
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"gitslice.io/gitslice/contracts/configvalidate"
	"gitslice.io/gitslice/contracts/workflowspec"
)

const repoFilterAccount = "gitslice"

type rootCheckGroup struct {
	checkNames         []string
	optionalCheckNames []string
	extraGlobs         []string
}

var rootCheckGroups = map[string]rootCheckGroup{
	"go": {
		checkNames: []string{"gofmt", "vet", "test", "build"},
		extraGlobs: []string{".gitslice/Dockerfile", "ci/Dockerfile"},
	},
	"proto": {
		checkNames: []string{"proto"},
	},
	"postgres": {
		optionalCheckNames: []string{"e2e-postgres", "e2e-cli", "e2e-rpc"},
		extraGlobs:         []string{"**/*.go", "**/go.mod", "**/go.sum", "go.work", "server/postgres/migrations/**"},
	},
	"mysql": {
		optionalCheckNames: []string{"e2e-mysql"},
		extraGlobs: []string{
			"server/postgres/**/*.go", "server/postgres/migrations/**", "server/postgres/migrations_mysql/**",
			"server/internal/sqldb/**/*.go", "server/internal/workflows/**/*.go", "server/storage/**/*.go",
			"server/service/**/*.go", "server/go.mod", "server/go.sum", "go.mod", "go.sum",
		},
	},
	"tidb": {
		optionalCheckNames: []string{"e2e-tidb"},
		extraGlobs: []string{
			"server/postgres/**/*.go", "server/postgres/migrations/**", "server/postgres/migrations_mysql/**",
			"server/internal/sqldb/**/*.go", "server/internal/workflows/**/*.go", "server/storage/**/*.go",
			"server/service/**/*.go", "server/go.mod", "server/go.sum", "go.mod", "go.sum",
		},
	},
}

var folderCheckJobs = map[string]string{}

var forceAllGlobs = []string{
	".github/workflows/ci.yml",
	"ci/gh-path-filter/**",
	".gitslice/config.yaml",
	".gitslice/workflows/*.yaml",
	".gitslice/workflows/*.yml",
}

type osTreeReader struct {
	repoRoot string
}

func (r osTreeReader) ReadFile(_ context.Context, _, logicalPath string) ([]byte, error) {
	cleaned := path.Clean("/" + strings.TrimPrefix(logicalPath, "/"))
	rel := strings.TrimPrefix(cleaned, "/"+repoFilterAccount)
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" {
		return nil, workflowspec.ErrNotFound
	}
	data, err := os.ReadFile(filepath.Join(r.repoRoot, filepath.FromSlash(rel)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, workflowspec.ErrNotFound
	}
	return data, err
}

func (r osTreeReader) ListDir(_ context.Context, _, dirPath string) ([]string, error) {
	cleaned := path.Clean("/" + strings.TrimPrefix(dirPath, "/"))
	rel := strings.TrimPrefix(cleaned, "/"+repoFilterAccount)
	rel = strings.TrimPrefix(rel, "/")
	target := r.repoRoot
	if rel != "" {
		target = filepath.Join(r.repoRoot, filepath.FromSlash(rel))
	}
	entries, err := os.ReadDir(target)
	if errors.Is(err, os.ErrNotExist) {
		return nil, workflowspec.ErrNotFound
	}
	if err != nil {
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

func loadFolderWorkflows(ctx context.Context, repoRoot, folder string) (map[string]workflowspec.CompiledWorkflow, error) {
	logicalFolder := "/" + repoFilterAccount
	if cleaned := strings.Trim(path.Clean("/"+strings.TrimSpace(folder)), "/"); cleaned != "" {
		logicalFolder += "/" + cleaned
	}
	compiled, err := workflowspec.LoadFolder(ctx, osTreeReader{repoRoot: repoRoot}, "working-tree", repoFilterAccount, logicalFolder, workflowspec.ErrNotFound)
	if err != nil {
		return nil, err
	}
	if !compiled.Found {
		return nil, fmt.Errorf("read %s/.gitslice/config.yaml: %w", logicalFolder, os.ErrNotExist)
	}
	if len(compiled.Problems) > 0 {
		return nil, fmt.Errorf("compile %s: %s", compiled.Problems[0].File, compiled.Problems[0].Message)
	}
	out := make(map[string]workflowspec.CompiledWorkflow, len(compiled.Workflows))
	for name, wf := range compiled.Workflows {
		wfCopy := wf
		if configvalidate.WorkflowToProto(&wfCopy) == nil {
			return nil, fmt.Errorf("convert workflow %q to proto: nil result", name)
		}
		out[name] = wfCopy
	}
	return out, nil
}

func workflowPaths(wf workflowspec.CompiledWorkflow) []string {
	var globs []string
	unfiltered := false
	for _, trig := range wf.Triggers {
		if len(trig.Paths) == 0 {
			unfiltered = true
			continue
		}
		globs = append(globs, trig.Paths...)
	}
	if unfiltered || len(globs) == 0 {
		return []string{"**"}
	}
	return dedupeStrings(globs)
}

func workflowHasRequiredCheck(wf workflowspec.CompiledWorkflow) bool {
	if !wf.Enabled {
		return false
	}
	for _, chk := range wf.Checks {
		if chk.Required {
			return true
		}
	}
	return false
}

func dedupeStrings(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	return out
}

func loadJobPatterns(repoRoot string) (map[string][]string, error) {
	ctx := context.Background()
	rootWFs, err := loadFolderWorkflows(ctx, repoRoot, "")
	if err != nil {
		return nil, err
	}

	patterns := make(map[string][]string, len(rootCheckGroups)+len(folderCheckJobs)+1)
	for jobKey, group := range rootCheckGroups {
		var globs []string
		for _, checkName := range group.checkNames {
			wf, ok := rootWFs[checkName]
			if !ok {
				return nil, fmt.Errorf(".gitslice/config.yaml missing check/workflow %q required by job %q", checkName, jobKey)
			}
			globs = append(globs, workflowPaths(wf)...)
		}
		for _, checkName := range group.optionalCheckNames {
			if wf, ok := rootWFs[checkName]; ok {
				globs = append(globs, workflowPaths(wf)...)
			}
		}
		globs = append(globs, group.extraGlobs...)
		patterns[jobKey] = dedupeStrings(globs)
	}

	for jobKey, folder := range folderCheckJobs {
		folderWFs, err := loadFolderWorkflows(ctx, repoRoot, folder)
		if err != nil {
			return nil, err
		}
		var globs []string
		for _, wf := range folderWFs {
			if !workflowHasRequiredCheck(wf) {
				continue
			}
			for _, p := range workflowPaths(wf) {
				globs = append(globs, path.Join(folder, strings.TrimPrefix(p, "/")))
			}
		}
		if len(globs) == 0 {
			globs = append(globs, folder+"/**")
		}
		patterns[jobKey] = dedupeStrings(globs)
	}

	return patterns, nil
}

func matchAnyGlob(filePath string, globs []string) (bool, error) {
	norm := strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(filePath)), "/")
	if norm == "" {
		return false, nil
	}
	for _, g := range globs {
		ok, err := doublestar.Match(strings.TrimPrefix(strings.TrimSpace(g), "/"), norm)
		if err != nil {
			return false, fmt.Errorf("invalid glob %q: %w", g, err)
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

func evaluateJobs(ctx context.Context, repoRoot string, changedFiles []string, forceAll bool) (map[string]bool, error) {
	// Validate every workflow/check config via compiled proto up front so broken configs fail fast.
	jobPatterns, err := loadJobPatterns(repoRoot)
	if err != nil {
		return nil, err
	}

	results := make(map[string]bool, len(jobPatterns))
	for jobKey := range jobPatterns {
		results[jobKey] = false
	}

	var normalized []string
	for _, f := range changedFiles {
		trimmed := strings.TrimSpace(f)
		if trimmed == "" {
			continue
		}
		rel := strings.TrimPrefix(path.Clean("/"+trimmed), "/")
		normalized = append(normalized, rel)
	}

	if !forceAll {
		for _, f := range normalized {
			matched, err := matchAnyGlob(f, forceAllGlobs)
			if err != nil {
				return nil, err
			}
			if matched {
				forceAll = true
				break
			}
		}
	}
	if forceAll {
		for jobKey := range results {
			results[jobKey] = true
		}
		return results, nil
	}
	if len(normalized) == 0 {
		return results, nil
	}

	rootWFs, err := loadFolderWorkflows(ctx, repoRoot, "")
	if err != nil {
		return nil, err
	}
	matchedChecks := make(map[string]bool, len(rootWFs))
	for name, wf := range rootWFs {
		if !workflowHasRequiredCheck(wf) {
			continue
		}
		globs := workflowPaths(wf)
		for _, f := range normalized {
			ok, err := matchAnyGlob(f, globs)
			if err != nil {
				return nil, err
			}
			if ok {
				matchedChecks[name] = true
				break
			}
		}
	}

	for jobKey, group := range rootCheckGroups {
		for _, checkName := range group.checkNames {
			if matchedChecks[checkName] {
				results[jobKey] = true
				break
			}
		}
		if !results[jobKey] {
			for _, checkName := range group.optionalCheckNames {
				if matchedChecks[checkName] {
					results[jobKey] = true
					break
				}
			}
		}
		if !results[jobKey] && len(group.extraGlobs) > 0 {
			for _, f := range normalized {
				ok, err := matchAnyGlob(f, group.extraGlobs)
				if err != nil {
					return nil, err
				}
				if ok {
					results[jobKey] = true
					break
				}
			}
		}
	}

	for jobKey := range folderCheckJobs {
		globs := jobPatterns[jobKey]
		for _, f := range normalized {
			ok, err := matchAnyGlob(f, globs)
			if err != nil {
				return nil, err
			}
			if ok {
				results[jobKey] = true
				break
			}
		}
	}

	return results, nil
}

func readStdinLines() ([]string, error) {
	info, err := os.Stdin.Stat()
	if err != nil {
		return nil, err
	}
	if (info.Mode() & os.ModeCharDevice) != 0 {
		return nil, nil
	}
	var lines []string
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		if line := strings.TrimSpace(scanner.Text()); line != "" {
			lines = append(lines, line)
		}
	}
	return lines, scanner.Err()
}

func writeGitHubOutput(path string, results map[string]bool) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	keys := make([]string, 0, len(results))
	for k := range results {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		val := "false"
		if results[k] {
			val = "true"
		}
		if _, err := fmt.Fprintf(f, "%s=%s\n", k, val); err != nil {
			return err
		}
	}
	return nil
}

func main() {
	repoRootFlag := flag.String("repo-root", ".", "Repository root containing .gitslice/config.yaml")
	allFlag := flag.Bool("all", false, "Enable every job unconditionally")
	dumpRulesFlag := flag.Bool("dump-rules", false, "Print proto-derived job->glob rules as JSON and exit")
	jsonFlag := flag.Bool("json", false, "Print evaluated job booleans as JSON")
	ghOutputFlag := flag.String("github-output", "", "Append key=true|false lines to GITHUB_OUTPUT file")
	flag.Parse()

	repoRoot, err := filepath.Abs(*repoRootFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "resolve repo-root: %v\n", err)
		os.Exit(1)
	}

	if *dumpRulesFlag {
		rules, err := loadJobPatterns(repoRoot)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rules); err != nil {
			fmt.Fprintf(os.Stderr, "encode rules: %v\n", err)
			os.Exit(1)
		}
		return
	}

	changed := flag.Args()
	if len(changed) == 0 && !*allFlag {
		changed, err = readStdinLines()
		if err != nil {
			fmt.Fprintf(os.Stderr, "read stdin: %v\n", err)
			os.Exit(1)
		}
	}

	results, err := evaluateJobs(context.Background(), repoRoot, changed, *allFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}

	if *ghOutputFlag != "" {
		if err := writeGitHubOutput(*ghOutputFlag, results); err != nil {
			fmt.Fprintf(os.Stderr, "write github-output: %v\n", err)
			os.Exit(1)
		}
	}

	if *jsonFlag || *ghOutputFlag == "" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(results); err != nil {
			fmt.Fprintf(os.Stderr, "encode results: %v\n", err)
			os.Exit(1)
		}
	}
}

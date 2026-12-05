// Command gh-path-filter evaluates which GitHub Actions CI jobs should run for
// a set of changed repository files by loading `.gitslice/checks.yaml` files
// through Gitslice's compiled protobuf schema (`proto/config/v1.ChecksFile`)
// and resolving matches via `internal/checks.ResolvePlan`.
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
	"gitslice.io/gitslice/internal/checks"
	"gitslice.io/gitslice/internal/configvalidate"
	configv1 "gitslice.io/gitslice/proto/config/v1"
)

type rootCheckGroup struct {
	checkNames []string
	extraGlobs []string
}

var rootCheckGroups = map[string]rootCheckGroup{
	"go": {
		checkNames: []string{"gofmt", "vet", "test", "build"},
		extraGlobs: []string{"ops/ci/Dockerfile"},
	},
	"proto": {
		checkNames: []string{"proto"},
		extraGlobs: []string{"web/src/gen/**"},
	},
	"postgres": {
		checkNames: []string{"e2e-postgres", "e2e-cli", "e2e-rpc"},
	},
	"mysql": {
		checkNames: []string{"e2e-mysql"},
	},
	"tidb": {
		checkNames: []string{"e2e-tidb"},
	},
}

var folderCheckJobs = map[string]string{
	"web":                        "web",
	"worker_agents":              "workers/agents",
	"worker_automation_dispatch": "workers/automation-dispatch",
	"worker_doorbell":            "workers/doorbell",
	"edge_cache":                 "workers/edge-cache",
}

var selfhostE2EExtraGlobs = []string{
	"deploy/**",
	"tests/selfhost/**",
}

var forceAllGlobs = []string{
	".github/workflows/ci.yml",
	"ops/ci/gh-path-filter/**",
	".gitslice/checks.yaml",
}

type osTreeReader struct {
	repoRoot string
}

func (r osTreeReader) ReadFile(_ context.Context, _, logicalPath string) ([]byte, error) {
	rel := strings.TrimPrefix(path.Clean("/"+logicalPath), "/")
	if rel == "" {
		return nil, checks.ErrNotFound
	}
	data, err := os.ReadFile(filepath.Join(r.repoRoot, filepath.FromSlash(rel)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, checks.ErrNotFound
	}
	return data, err
}

func loadChecksProto(repoRoot, folder string) (*configv1.ChecksFile, error) {
	rel := filepath.Join(".gitslice", "checks.yaml")
	if folder != "" {
		rel = filepath.Join(filepath.FromSlash(folder), ".gitslice", "checks.yaml")
	}
	raw, err := os.ReadFile(filepath.Join(repoRoot, rel))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", rel, err)
	}
	parsed, err := checks.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", rel, err)
	}
	return configvalidate.ChecksToProto(parsed), nil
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
	rootProto, err := loadChecksProto(repoRoot, "")
	if err != nil {
		return nil, err
	}
	rootChecks := rootProto.GetChecks()

	patterns := make(map[string][]string, len(rootCheckGroups)+len(folderCheckJobs)+1)
	for jobKey, group := range rootCheckGroups {
		var globs []string
		for _, checkName := range group.checkNames {
			chk, ok := rootChecks[checkName]
			if !ok {
				return nil, fmt.Errorf(".gitslice/checks.yaml missing check %q required by job %q", checkName, jobKey)
			}
			if len(chk.GetPaths()) == 0 {
				globs = append(globs, "**")
			} else {
				globs = append(globs, chk.GetPaths()...)
			}
		}
		globs = append(globs, group.extraGlobs...)
		patterns[jobKey] = dedupeStrings(globs)
	}

	for jobKey, folder := range folderCheckJobs {
		folderProto, err := loadChecksProto(repoRoot, folder)
		if err != nil {
			return nil, err
		}
		var globs []string
		for _, chk := range folderProto.GetChecks() {
			if len(chk.GetPaths()) == 0 {
				globs = append(globs, folder+"/**")
				continue
			}
			for _, p := range chk.GetPaths() {
				globs = append(globs, path.Join(folder, strings.TrimPrefix(p, "/")))
			}
		}
		if len(globs) == 0 {
			globs = append(globs, folder+"/**")
		}
		patterns[jobKey] = dedupeStrings(globs)
	}

	var selfhostGlobs []string
	selfhostGlobs = append(selfhostGlobs, patterns["go"]...)
	selfhostGlobs = append(selfhostGlobs, patterns["postgres"]...)
	selfhostGlobs = append(selfhostGlobs, patterns["web"]...)
	selfhostGlobs = append(selfhostGlobs, selfhostE2EExtraGlobs...)
	patterns["selfhost_e2e"] = dedupeStrings(selfhostGlobs)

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
	// Validate every checks.yaml via compiled proto up front so broken configs fail fast.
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
		normalized = append(normalized, strings.TrimPrefix(path.Clean("/"+trimmed), "/"))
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

	// Resolve applicable Gitslice checks directly via internal/checks.ResolvePlan
	// (the exact same resolver and doublestar matcher used by Gitslice CI).
	plan, err := checks.ResolvePlan(ctx, osTreeReader{repoRoot: repoRoot}, "working-tree", normalized, []string{"/"}, nil)
	if err != nil {
		return nil, fmt.Errorf("resolve Gitslice checks plan: %w", err)
	}
	if len(plan.Errored) > 0 {
		return nil, fmt.Errorf("Gitslice checks plan reported error on %s: %s", plan.Errored[0].Name, plan.Errored[0].Reason)
	}

	matchedChecks := make(map[string]bool, len(plan.Runnable)+len(plan.Triggered))
	for _, spec := range plan.Runnable {
		matchedChecks[spec.Name] = true
	}
	for _, spec := range plan.Triggered {
		matchedChecks[spec.Name] = true
	}

	for jobKey, group := range rootCheckGroups {
		for _, checkName := range group.checkNames {
			if matchedChecks[checkName] {
				results[jobKey] = true
				break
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

	for jobKey, folder := range folderCheckJobs {
		prefix := folder + "/"
		for checkID := range matchedChecks {
			if strings.HasPrefix(checkID, prefix) {
				results[jobKey] = true
				break
			}
		}
	}

	if results["go"] || results["postgres"] || results["web"] {
		results["selfhost_e2e"] = true
	} else {
		for _, f := range normalized {
			ok, err := matchAnyGlob(f, selfhostE2EExtraGlobs)
			if err != nil {
				return nil, err
			}
			if ok {
				results["selfhost_e2e"] = true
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
	repoRootFlag := flag.String("repo-root", ".", "Repository root containing .gitslice/checks.yaml")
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

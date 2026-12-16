// Command gh-path-filter evaluates which GitHub Actions CI jobs should run for
// a set of changed repository files by loading `.gitslice/config.yaml` (with
// transitional fallback to `.gitslice/automations.yaml`) plus optional split
// `.gitslice/automations/*.yaml` files through Gitslice's compiled protobuf
// schema (`proto/config/v1.AutomationsFile`) and resolving matches via
// `contracts/automationspec.ResolveChangesetBash`.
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
	"gitslice.io/gitslice/contracts/automationspec"
	"gitslice.io/gitslice/contracts/configvalidate"
	"gitslice.io/gitslice/contracts/gitslicecfg"
	configv1 "gitslice.io/gitslice/proto/config/v1"
)

const repoFilterAccount = "repo"

type rootCheckGroup struct {
	checkNames []string
	extraGlobs []string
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
		checkNames: []string{"e2e-postgres", "e2e-cli", "e2e-rpc"},
	},
	"mysql": {
		checkNames: []string{"e2e-mysql"},
	},
	"tidb": {
		checkNames: []string{"e2e-tidb"},
	},
}

var folderCheckJobs = map[string]string{}

var forceAllGlobs = []string{
	".github/workflows/ci.yml",
	"ci/gh-path-filter/**",
	".gitslice/config.yaml",
	".gitslice/automations.yaml",
	".gitslice/automations/*.yaml",
	".gitslice/automations/*.yml",
}

type osTreeReader struct {
	repoRoot string
}

func (r osTreeReader) ReadFile(_ context.Context, _, logicalPath string) ([]byte, error) {
	cleaned := path.Clean("/" + strings.TrimPrefix(logicalPath, "/"))
	rel := strings.TrimPrefix(cleaned, "/"+repoFilterAccount)
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" {
		return nil, automationspec.ErrNotFound
	}
	data, err := os.ReadFile(filepath.Join(r.repoRoot, filepath.FromSlash(rel)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, automationspec.ErrNotFound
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
		return nil, automationspec.ErrNotFound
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

func loadAutomationsProto(repoRoot, folder string) (*configv1.AutomationsFile, error) {
	baseDir := repoRoot
	if folder != "" {
		baseDir = filepath.Join(repoRoot, filepath.FromSlash(folder))
	}

	var base *automationspec.File

	unifiedRel := filepath.Join(".gitslice", gitslicecfg.UnifiedConfigName)
	if folder != "" {
		unifiedRel = filepath.Join(filepath.FromSlash(folder), unifiedRel)
	}
	if raw, err := os.ReadFile(filepath.Join(baseDir, ".gitslice", gitslicecfg.UnifiedConfigName)); err == nil {
		parsed, present, perr := automationspec.ParseConfig(raw)
		if perr != nil {
			return nil, fmt.Errorf("parse %s: %w", unifiedRel, perr)
		}
		if present {
			base = parsed
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read %s: %w", unifiedRel, err)
	}

	if base == nil {
		legacyRel := filepath.Join(".gitslice", "automations.yaml")
		if folder != "" {
			legacyRel = filepath.Join(filepath.FromSlash(folder), legacyRel)
		}
		if raw, err := os.ReadFile(filepath.Join(baseDir, ".gitslice", "automations.yaml")); err == nil {
			parsed, perr := automationspec.Parse(raw)
			if perr != nil {
				return nil, fmt.Errorf("parse %s: %w", legacyRel, perr)
			}
			base = parsed
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read %s: %w", legacyRel, err)
		}
	}

	splitDir := filepath.Join(baseDir, filepath.FromSlash(gitslicecfg.AutomationsSplitDir))
	if entries, err := os.ReadDir(splitDir); err == nil {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if !e.IsDir() {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		var extras []*automationspec.File
		for _, entryName := range names {
			splitPath := filepath.Join(splitDir, entryName)
			if !gitslicecfg.IsAutomationSplitPath(filepath.ToSlash(splitPath)) {
				continue
			}
			raw, rerr := os.ReadFile(splitPath)
			if rerr != nil {
				return nil, fmt.Errorf("read %s: %w", splitPath, rerr)
			}
			parsed, perr := automationspec.ParseSplit(gitslicecfg.AutomationSplitName(filepath.ToSlash(splitPath)), raw)
			if perr != nil {
				return nil, fmt.Errorf("parse %s: %w", splitPath, perr)
			}
			extras = append(extras, parsed)
		}
		if len(extras) > 0 {
			var probs []automationspec.AutomationProblem
			base, probs = automationspec.MergeFiles(base, extras...)
			if len(probs) > 0 {
				return nil, fmt.Errorf("merge %s: %s", splitDir, probs[0].Message)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read %s: %w", splitDir, err)
	}

	if base == nil {
		return nil, fmt.Errorf("read %s: %w", unifiedRel, os.ErrNotExist)
	}
	return configvalidate.AutomationsToProto(base), nil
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
	rootProto, err := loadAutomationsProto(repoRoot, "")
	if err != nil {
		return nil, err
	}
	rootAutos := rootProto.GetAutomations()

	patterns := make(map[string][]string, len(rootCheckGroups)+len(folderCheckJobs)+1)
	for jobKey, group := range rootCheckGroups {
		var globs []string
		for _, checkName := range group.checkNames {
			auto, ok := rootAutos[checkName]
			if !ok {
				return nil, fmt.Errorf(".gitslice/config.yaml (or .gitslice/automations.yaml) missing automation %q required by job %q", checkName, jobKey)
			}
			if len(auto.GetPaths()) == 0 {
				globs = append(globs, "**")
			} else {
				globs = append(globs, auto.GetPaths()...)
			}
		}
		globs = append(globs, group.extraGlobs...)
		patterns[jobKey] = dedupeStrings(globs)
	}

	for jobKey, folder := range folderCheckJobs {
		folderProto, err := loadAutomationsProto(repoRoot, folder)
		if err != nil {
			return nil, err
		}
		var globs []string
		for _, auto := range folderProto.GetAutomations() {
			if !auto.GetRequired() {
				continue
			}
			if len(auto.GetPaths()) == 0 {
				globs = append(globs, folder+"/**")
				continue
			}
			for _, p := range auto.GetPaths() {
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
	// Validate every automations.yaml via compiled proto up front so broken configs fail fast.
	jobPatterns, err := loadJobPatterns(repoRoot)
	if err != nil {
		return nil, err
	}

	results := make(map[string]bool, len(jobPatterns))
	for jobKey := range jobPatterns {
		results[jobKey] = false
	}

	var normalized []string
	var canonicalPaths []string
	for _, f := range changedFiles {
		trimmed := strings.TrimSpace(f)
		if trimmed == "" {
			continue
		}
		rel := strings.TrimPrefix(path.Clean("/"+trimmed), "/")
		normalized = append(normalized, rel)
		canonicalPaths = append(canonicalPaths, "/"+repoFilterAccount+"/"+rel)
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

	// Resolve applicable Gitslice CI automations directly via
	// internal/automationspec.ResolveChangesetBash (the exact same resolver and
	// doublestar matcher used by Gitslice).
	matches, err := automationspec.ResolveChangesetBash(ctx, osTreeReader{repoRoot: repoRoot}, "working-tree", repoFilterAccount, automationspec.DefaultRef, canonicalPaths)
	if err != nil {
		return nil, fmt.Errorf("resolve Gitslice CI automations: %w", err)
	}

	matchedChecks := make(map[string]bool, len(matches))
	for _, m := range matches {
		if m.Automation.Required {
			matchedChecks[m.ID] = true
		}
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
	repoRootFlag := flag.String("repo-root", ".", "Repository root containing .gitslice/config.yaml (or legacy .gitslice/automations.yaml)")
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

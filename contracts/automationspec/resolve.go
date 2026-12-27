package automationspec

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/bmatcuk/doublestar/v4"

	"gitslice.io/gitslice/contracts/gitslicecfg"
	gspaths "gitslice.io/gitslice/core/paths"
)

// DefaultRef is the default target ref when evaluating automations locally.
const DefaultRef = "refs/global/main"

// ErrNotFound is returned by TreeReader when a path does not exist in the tree.
var ErrNotFound = errors.New("not found")

// TreeReader reads a file at a canonical path (/account/dir/file).
type TreeReader interface {
	ReadFile(ctx context.Context, rootTreeID, logicalPath string) ([]byte, error)
}

// DirLister is an optional extension of TreeReader that lists canonical file
// paths directly under dirPath (e.g. "/account/dir/.gitslice/automations").
// When implemented, ResolveChangesetBash also loads split automation files from
// .gitslice/automations/*.yaml.
type DirLister interface {
	ListDir(ctx context.Context, rootTreeID, dirPath string) ([]string, error)
}

// LocalMatch is an automation matched against a local workspace's changed paths.
type LocalMatch struct {
	ID         string
	Name       string
	Folder     string
	Automation Automation
}

// ResolveChangesetBash reads .gitslice/config.yaml (falling back to legacy
// .gitslice/automations.yaml when absent or without automations/checks) plus
// any optional .gitslice/automations/*.yaml split files along the folder spines
// of changedPaths and returns matching changeset-triggered action.bash
// automations, sorted by ID.
func ResolveChangesetBash(ctx context.Context, tree TreeReader, rootTreeID, account, ref string, changedPaths []string) ([]LocalMatch, error) {
	if len(changedPaths) == 0 {
		return nil, nil
	}
	root := "/" + strings.Trim(account, "/")
	if root == "/" {
		return nil, nil
	}
	var folders []string
	seenFolder := map[string]bool{}
	cleanedPaths := make([]string, 0, len(changedPaths))
	for _, p := range changedPaths {
		cp := path.Clean("/" + strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(p), "\\", "/"), "/"))
		cleanedPaths = append(cleanedPaths, cp)
		for _, folder := range FolderSpine(root, cp) {
			if !seenFolder[folder] {
				seenFolder[folder] = true
				folders = append(folders, folder)
			}
		}
	}
	sort.Strings(folders)

	var matches []LocalMatch
	for _, folder := range folders {
		parsed, err := readFolderAutomations(ctx, tree, rootTreeID, folder)
		if err != nil {
			return nil, err
		}
		if parsed == nil || len(parsed.Automations) == 0 {
			continue
		}
		_, dfErr := tree.ReadFile(ctx, rootTreeID, folder+"/"+DockerfileName)
		hasFolderDockerfile := dfErr == nil
		names := make([]string, 0, len(parsed.Automations))
		for name := range parsed.Automations {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			a := parsed.Automations[name]
			if !a.IsEnabled() {
				continue
			}
			ApplyFolderDockerfileDefault(&a, hasFolderDockerfile)
			if a.Action.Kind != ActionBash || a.Action.Bash == nil {
				continue
			}
			if !hasChangesetTrigger(a.On) {
				continue
			}
			if len(a.Refs) > 0 && !RefMatches(a.Refs, ref) {
				continue
			}
			matched := false
			for _, cp := range cleanedPaths {
				if !gspaths.Contains(folder, cp) {
					continue
				}
				ok, gerr := GlobsMatch(root, folder, a.Paths, cp)
				if gerr == nil && ok {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
			matches = append(matches, LocalMatch{
				ID:         AutomationID(root, folder, name),
				Name:       name,
				Folder:     folder,
				Automation: a,
			})
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].ID < matches[j].ID })
	return matches, nil
}

func readFolderAutomations(ctx context.Context, tree TreeReader, rootTreeID, folder string) (*File, error) {
	var base *File

	unifiedFile := folder + "/" + gitslicecfg.UnifiedConfigPath
	data, err := tree.ReadFile(ctx, rootTreeID, unifiedFile)
	if err == nil {
		if parsed, _, present, perr := ParseConfigPartial(data); perr == nil && present {
			base = parsed
		}
	} else if !errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf("read %s: %w", unifiedFile, err)
	}

	if lister, ok := tree.(DirLister); ok {
		splitDir := folder + "/" + gitslicecfg.AutomationsSplitDir
		entries, listErr := lister.ListDir(ctx, rootTreeID, splitDir)
		if listErr != nil && !errors.Is(listErr, ErrNotFound) {
			return nil, fmt.Errorf("list %s: %w", splitDir, listErr)
		}
		if len(entries) > 0 {
			sort.Strings(entries)
			var extras []*File
			for _, p := range entries {
				if !gitslicecfg.IsAutomationSplitPath(p) {
					continue
				}
				splitData, serr := tree.ReadFile(ctx, rootTreeID, p)
				if errors.Is(serr, ErrNotFound) {
					continue
				}
				if serr != nil {
					return nil, fmt.Errorf("read %s: %w", p, serr)
				}
				if splitParsed, _, perr := ParseSplitPartialWithBase(gitslicecfg.AutomationSplitName(p), splitData, base); perr == nil && splitParsed != nil {
					extras = append(extras, splitParsed)
				}
			}
			if len(extras) > 0 {
				base, _ = MergeFiles(base, extras...)
			}
		}
	}
	return base, nil
}

func hasChangesetTrigger(on []string) bool {
	for _, ev := range on {
		if ev == EventChangesetCreated || ev == EventChangesetUpdated {
			return true
		}
	}
	return false
}

// isCanonicalAccountMainRef reports whether ref is a strictly canonical
// per-account main ref ("refs/accounts/<account-slug>/main").
func isCanonicalAccountMainRef(ref string) bool {
	const (
		prefix = "refs/accounts/"
		suffix = "/main"
	)
	if !strings.HasPrefix(ref, prefix) || !strings.HasSuffix(ref, suffix) {
		return false
	}
	slug := ref[len(prefix) : len(ref)-len(suffix)]
	if slug == "" || len(slug) > 63 || slug[0] == '-' || slug[len(slug)-1] == '-' {
		return false
	}
	for i := 0; i < len(slug); i++ {
		c := slug[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			continue
		}
		return false
	}
	return true
}

// RefMatches compares target refs against configured patterns. Short name
// "main" matches refs/global/main, refs/heads/main, and canonical per-account
// main refs (refs/accounts/<account>/main).
func RefMatches(refs []string, ref string) bool {
	for _, r := range refs {
		if r == ref || "refs/global/"+r == ref || "refs/heads/"+r == ref {
			return true
		}
		if r == "main" && isCanonicalAccountMainRef(ref) {
			return true
		}
	}
	return false
}

// FolderSpine lists the folders from root down to the folder holding p.
func FolderSpine(root, p string) []string {
	p = path.Clean("/" + strings.TrimSpace(p))
	if !gspaths.Contains(root, p) {
		return nil
	}
	out := []string{root}
	rel := strings.TrimPrefix(strings.TrimPrefix(path.Dir(p), root), "/")
	if rel == "" || path.Dir(p) == root {
		return out
	}
	current := root
	for _, segment := range strings.Split(rel, "/") {
		current += "/" + segment
		out = append(out, current)
	}
	return out
}

// AutomationID formats an automation's qualified id: its folder relative to
// the account root, then its name; just the name at the account root.
func AutomationID(root, folder, name string) string {
	dir := strings.TrimPrefix(strings.TrimPrefix(folder, root), "/")
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

// GlobsMatch applies an automation's paths globs to canonical path p under folder.
func GlobsMatch(root, folder string, patterns []string, p string) (bool, error) {
	included := true
	for _, pattern := range patterns {
		if !strings.HasPrefix(pattern, "!") {
			included = false
			break
		}
	}
	for _, pattern := range patterns {
		negate := strings.HasPrefix(pattern, "!")
		glob := strings.TrimPrefix(pattern, "!")
		var target string
		if strings.HasPrefix(glob, "/") {
			glob = strings.TrimPrefix(glob, "/")
			target = strings.TrimPrefix(strings.TrimPrefix(p, root), "/")
		} else {
			target = strings.TrimPrefix(strings.TrimPrefix(p, folder), "/")
		}
		ok, err := doublestar.Match(glob, target)
		if err != nil {
			return false, fmt.Errorf("paths glob %q: %w", pattern, err)
		}
		if ok && negate {
			return false, nil
		}
		if ok {
			included = true
		}
	}
	return included, nil
}

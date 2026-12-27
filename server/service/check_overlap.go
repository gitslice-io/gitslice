package service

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
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
)

// checkDefinitionOverlapsUpstream checks whether any upstream changed logical
// path overlaps a check's `paths:` trigger, defining directory (for subfolder
// checks without `paths:`), `working_dir`, `include:` paths, or `build:`
// Dockerfile/inputs declared in `.gitslice/config.yaml` or
// `.gitslice/automations/*.yaml`.
func checkDefinitionOverlapsUpstream(
	ctx context.Context,
	files TreeFiles,
	account string,
	rootTreeID string,
	qualifiedCheckName string,
	logicalUpstream []string,
	strictRootScope bool,
) (bool, string, error) {
	definingDir, localName := splitQualifiedCheckID(qualifiedCheckName)
	folder := "/" + strings.Trim(account, "/")
	if definingDir != "" {
		folder += "/" + definingDir
	}
	var base *automations.File
	cfgPath := folder + "/" + gitslicecfg.UnifiedConfigPath
	data, err := files.ReadFile(ctx, rootTreeID, cfgPath)
	if err == nil {
		parsed, _, present, perr := automations.ParseConfigPartial(data)
		if perr != nil {
			return true, fmt.Sprintf("error parsing %s", cfgPath), perr
		}
		if present {
			base = parsed
		}
	} else if !errors.Is(err, automations.ErrNotFound) {
		return true, fmt.Sprintf("error reading %s", cfgPath), err
	}

	splitDir := folder + "/" + gitslicecfg.AutomationsSplitDir
	if entries, listErr := files.ListDir(ctx, rootTreeID, splitDir); listErr == nil && len(entries) > 0 {
		sort.Strings(entries)
		var extras []*automations.File
		for _, p := range entries {
			if !gitslicecfg.IsAutomationSplitPath(p) {
				continue
			}
			splitData, serr := files.ReadFile(ctx, rootTreeID, p)
			if errors.Is(serr, automations.ErrNotFound) {
				continue
			}
			if serr != nil {
				return true, fmt.Sprintf("error reading %s", p), serr
			}
			sp, _, perr := automations.ParseSplitPartialWithBase(gitslicecfg.AutomationSplitName(p), splitData, base)
			if perr != nil {
				return true, fmt.Sprintf("error parsing %s", p), perr
			}
			if sp != nil {
				extras = append(extras, sp)
			}
		}
		if len(extras) > 0 {
			base, _ = automations.MergeFiles(base, extras...)
		}
	} else if listErr != nil && !errors.Is(listErr, automations.ErrNotFound) {
		return true, fmt.Sprintf("error listing %s", splitDir), listErr
	}

	if base == nil {
		return false, "", nil
	}
	file := base
	auto, ok := file.Automations[localName]
	if !ok {
		for _, candidate := range file.Automations {
			for _, c := range candidate.Checks {
				if c == localName {
					auto = candidate
					ok = true
					break
				}
			}
			if ok {
				break
			}
		}
	}
	if !ok {
		return false, "", nil
	}

	// 1. Explicit `paths:` trigger check.
	if len(auto.Paths) > 0 {
		for _, pattern := range auto.Paths {
			if !doublestar.ValidatePattern(pattern) {
				return true, fmt.Sprintf("invalid check paths glob %q", pattern), nil
			}
			absolute := strings.HasPrefix(pattern, "/")
			for _, u := range logicalUpstream {
				var target string
				if absolute {
					target = "/" + strings.TrimPrefix(path.Clean("/"+u), "/")
				} else {
					if !logicalPathUnderDir(definingDir, u) {
						continue
					}
					target = logicalRelativeToDir(definingDir, u)
				}
				matched, matchErr := doublestar.Match(pattern, target)
				if matchErr != nil {
					return true, fmt.Sprintf("match check paths glob %q failed", pattern), nil
				}
				if matched {
					return true, fmt.Sprintf("upstream path %q matched check paths trigger %q", u, pattern), nil
				}
			}
		}
	} else {
		// 2. Implicit scope when `paths:` is omitted:
		// For subfolder checks, the check runs on any change under definingDir.
		if definingDir != "" {
			for _, u := range logicalUpstream {
				if logicalPathUnderDir(definingDir, u) {
					return true, fmt.Sprintf("upstream path %q is inside check folder %q", u, definingDir), nil
				}
			}
		} else if strictRootScope {
			return true, "root-level check has no explicit paths filter (strict root scope enabled)", nil
		}
		// If a non-root working_dir is configured, any change under working_dir
		// invalidates carryover.
		if auto.Action.Bash != nil {
			if wd := resolveCheckInputPath(definingDir, auto.Action.Bash.WorkingDir); wd != "" && wd != "/" {
				for _, u := range logicalUpstream {
					if pathsOverlap("/"+strings.TrimPrefix(wd, "/"), "/"+strings.TrimPrefix(u, "/")) {
						return true, fmt.Sprintf("upstream path %q overlaps check working_dir %q", u, wd), nil
					}
				}
			}
		}
	}

	if auto.Action.Bash != nil {
		// 3. Extra materialized `include:` prefixes.
		for _, inc := range auto.Action.Bash.Include {
			resolved := resolveCheckInputPath(definingDir, inc)
			if resolved == "" {
				continue
			}
			for _, u := range logicalUpstream {
				if pathsOverlap("/"+strings.TrimPrefix(resolved, "/"), "/"+strings.TrimPrefix(u, "/")) {
					return true, fmt.Sprintf("upstream path %q overlaps check include %q", u, resolved), nil
				}
			}
		}

		// 4. Container `build:` Dockerfile and inputs.
		if auto.Action.Bash.Build != nil {
			buildCtx := resolveCheckInputPath(definingDir, auto.Action.Bash.Build.Context)
			inputs := make([]string, 0, 1+len(auto.Action.Bash.Build.Inputs))
			if strings.TrimSpace(auto.Action.Bash.Build.Dockerfile) != "" {
				inputs = append(inputs, auto.Action.Bash.Build.Dockerfile)
			}
			inputs = append(inputs, auto.Action.Bash.Build.Inputs...)
			for _, rel := range inputs {
				resolved := resolveCheckInputPath(buildCtx, rel)
				if resolved == "" {
					continue
				}
				for _, u := range logicalUpstream {
					if pathsOverlap("/"+strings.TrimPrefix(resolved, "/"), "/"+strings.TrimPrefix(u, "/")) {
						return true, fmt.Sprintf("upstream path %q overlaps check build input %q", u, resolved), nil
					}
				}
			}
		}
	}

	return false, "", nil
}

func splitQualifiedCheckID(id string) (string, string) {
	id = strings.Trim(strings.TrimSpace(id), "/")
	if idx := strings.LastIndex(id, "/"); idx >= 0 {
		return id[:idx], id[idx+1:]
	}
	return "", id
}

func logicalPathUnderDir(definingDir, logicalPath string) bool {
	if definingDir == "" || definingDir == "/" {
		return true
	}
	return gspaths.Contains("/"+strings.Trim(definingDir, "/"), "/"+strings.TrimPrefix(logicalPath, "/"))
}

func logicalRelativeToDir(definingDir, logicalPath string) string {
	logicalPath = strings.TrimPrefix(logicalPath, "/")
	if definingDir == "" || definingDir == "/" {
		if logicalPath == "" {
			return "."
		}
		return logicalPath
	}
	dir := strings.Trim(definingDir, "/")
	if logicalPath == dir {
		return "."
	}
	return strings.TrimPrefix(logicalPath, dir+"/")
}

func resolveCheckInputPath(baseDir, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "." {
		if baseDir == "" || baseDir == "/" {
			return "/"
		}
		return strings.Trim(baseDir, "/")
	}
	if strings.HasPrefix(raw, "/") {
		cleaned := path.Clean(raw)
		if cleaned == "/" {
			return "/"
		}
		return strings.TrimPrefix(cleaned, "/")
	}
	base := "/"
	if baseDir != "" && baseDir != "/" {
		base = "/" + strings.Trim(baseDir, "/")
	}
	cleaned := path.Clean(path.Join(base, raw))
	if cleaned == "/" {
		return "/"
	}
	return strings.TrimPrefix(cleaned, "/")
}

func latestCheckRunsByName(runs []*corev1.CheckRun) map[string]*corev1.CheckRun {
	latest := make(map[string]*corev1.CheckRun, len(runs))
	for _, run := range runs {
		if run == nil || run.GetIsPreview() {
			continue
		}
		name := strings.TrimSpace(run.GetCheckName())
		if name == "" {
			continue
		}
		cur := latest[name]
		if cur == nil || run.GetAttempt() > cur.GetAttempt() ||
			(run.GetAttempt() == cur.GetAttempt() && run.GetCreatedAt() >= cur.GetCreatedAt()) {
			latest[name] = run
		}
	}
	return latest
}

func immediatePriorPatchset(cs *corev1.Changeset, patchset *corev1.Patchset) *corev1.Patchset {
	if cs == nil || patchset == nil {
		return nil
	}
	patchsets := cs.GetPatchsets()
	for i := len(patchsets) - 1; i >= 0; i-- {
		if patchsets[i] != nil && patchsets[i].GetId() == patchset.GetId() {
			if i > 0 {
				return patchsets[i-1]
			}
			return nil
		}
	}
	for i := len(patchsets) - 1; i >= 0; i-- {
		if patchsets[i] != nil && patchsets[i].GetId() != "" && patchsets[i].GetId() != patchset.GetId() {
			return patchsets[i]
		}
	}
	return nil
}

func collectDiffPaths(changed []storage.TreeEntry, removed []string) []string {
	seen := make(map[string]struct{}, len(changed)+len(removed))
	out := make([]string, 0, len(changed)+len(removed))
	add := func(p string) {
		cleaned := canonicalCleanPath(p)
		if cleaned == "" || cleaned == "/" {
			return
		}
		if _, ok := seen[cleaned]; ok {
			return
		}
		seen[cleaned] = struct{}{}
		out = append(out, cleaned)
	}
	for _, entry := range changed {
		add(entry.Path)
	}
	for _, p := range removed {
		add(p)
	}
	sort.Strings(out)
	return out
}

func collectPatchsetEditedPaths(patchsets ...*corev1.Patchset) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(p string) {
		cleaned := canonicalCleanPath(p)
		if cleaned == "" || cleaned == "/" {
			return
		}
		if _, ok := seen[cleaned]; ok {
			return
		}
		seen[cleaned] = struct{}{}
		out = append(out, cleaned)
	}
	for _, ps := range patchsets {
		if ps == nil {
			continue
		}
		for _, p := range ps.GetChangedPaths() {
			add(p)
		}
		for _, edit := range ps.GetFileEdits() {
			if edit == nil {
				continue
			}
			add(edit.GetPath())
			add(edit.GetOldPath())
		}
	}
	sort.Strings(out)
	return out
}

func canonicalCleanPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return path.Clean(p)
}

func candidateLogicalPaths(canonicalPath, account string) []string {
	trimmed := strings.TrimPrefix(canonicalPath, "/")
	if trimmed == "" {
		return nil
	}
	account = strings.Trim(strings.TrimSpace(account), "/")
	if account != "" && strings.HasPrefix(trimmed, account+"/") {
		logical := strings.TrimPrefix(trimmed, account+"/")
		if logical != "" {
			return []string{logical, trimmed}
		}
	}
	return []string{trimmed}
}

// pathsOverlap reports whether two canonical paths are equal or one is an
// ancestor directory of the other.
func pathsOverlap(a, b string) bool {
	ca := canonicalCleanPath(a)
	cb := canonicalCleanPath(b)
	if ca == "" || cb == "" {
		return false
	}
	if ca == cb {
		return true
	}
	return gspaths.Contains(ca, cb) || gspaths.Contains(cb, ca)
}

func reusedCheckSummary(prevNumber int64, prevSummary string) string {
	base := fmt.Sprintf("reused passing result from patchset %d (identical tree)", prevNumber)
	prevSummary = strings.TrimSpace(prevSummary)
	if prevSummary == "" || strings.HasPrefix(prevSummary, "reused passing result from patchset ") {
		return base
	}
	return base + ": " + prevSummary
}

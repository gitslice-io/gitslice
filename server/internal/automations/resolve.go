package automations

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/automationspec"
	"gitslice.io/gitslice/contracts/gitslicecfg"
	gspaths "gitslice.io/gitslice/core/paths"
)

// ErrNotFound is what a TreeReader returns for a missing file.
var ErrNotFound = errors.New("not found")

// TreeReader reads a file at a canonical path (/account/dir/file) of a tree.
type TreeReader interface {
	ReadFile(ctx context.Context, rootTreeID, path string) ([]byte, error)
}

// DirLister is an optional extension of TreeReader that lists canonical file
// paths directly under dirPath (e.g. "/account/dir/.gitslice/automations").
type DirLister = automationspec.DirLister

// Change is one changed file, at canonical paths.
type Change struct {
	Path    string `json:"path"`
	Kind    string `json:"kind"`
	OldPath string `json:"old_path,omitempty"`
}

// BoundSliceScope describes a resolved target slice's immutable checkout
// prefixes used when matching slice-bound workflows during event dispatch.
type BoundSliceScope struct {
	SliceID          string
	Handle           string
	Version          int64
	CheckoutPrefixes []string
}

// Event is what happened, as far as choosing triggers goes.
type Event struct {
	Kind string
	// Account owns every folder involved: /<Account>/...
	Account string
	Ref     string
	// Changes are the files the event is about. Their folders and the
	// folders above them are searched for automations.
	Changes []Change
	// Folders are searched, with the folders above them, when the event is
	// not about files (a tag, issue, schedule, or inbound webhook).
	Folders []string
	// ExtraFolders are off-spine defining folders discovered via slice bindings
	// (CoveringIDsByPath + bound definitions or VFS lag fallback) to evaluate
	// through full matchAutomation rules alongside ancestor-spine folders.
	ExtraFolders []string
	// BoundSliceScopes maps normalized lower-case slice handles ("account/slice"
	// and aliases) to their resolved target slice scope.
	BoundSliceScopes map[string]BoundSliceScope
	// ResolveBoundSlice lazily resolves a declared slice: handle ("account/slice")
	// into a BoundSliceScope only when an enabled workflow with slice: is evaluated,
	// avoiding unnecessary Slices.Get calls for events with no slice-bound workflows.
	ResolveBoundSlice func(ctx context.Context, rawSlice string) (BoundSliceScope, bool, error)
	// CandidateSliceIDs contains the slice IDs covering the event's changed paths
	// or target slice (for non-file events like tag.created / issue.*).
	CandidateSliceIDs map[string]bool
	// EnableSliceBindings toggles Stage 4 slice-bound match scope evaluation.
	EnableSliceBindings bool
	// Only, when set, runs just this trigger id (manual, schedule, or inbound webhook).
	Only string
	// Labels holds the relevant issue labels (added labels for issue.labeled,
	// or current issue labels for other issue.* events).
	Labels []string
	// SliceFullName is "account/slice" when the event belongs to a slice.
	SliceFullName string
	// ActorRole is the actor's effective role ("admin", "writer", "contributor", "reader").
	ActorRole string
}

// Match is a trigger the event sets off.
type Match struct {
	// ID is "<dir>/<name>", the dir relative to the account root, or
	// "<name>" at the root, as check ids are.
	ID   string
	Name string
	// Folder is the canonical folder that holds the .gitslice folder.
	Folder string
	// ConfigFile is the canonical config path that defined this automation
	// (e.g. "/acme/.gitslice/config.yaml", "/acme/.gitslice/automations/deploy.yaml",
	// or legacy "/acme/.gitslice/automations.yaml").
	ConfigFile string
	Automation Automation
	// Changes are the event's changes this trigger matched.
	Changes []Change
	// DefinitionTree is set when the trigger was read from a tree that is
	// not a commit's (a changeset's patchset); scripts load from it.
	DefinitionTree string
}

// Problem is an automations file or single automation on the event's path that
// cannot be used.
type Problem struct {
	Folder  string
	File    string
	Name    string
	Message string
}

// readFolderFile loads a folder's automation/check/workflow definitions from
// unified .gitslice/config.yaml, legacy split .gitslice/automations/*.yaml,
// and standalone .gitslice/workflows/*.yaml via the shared automationspec
// folder loader.
func readFolderFile(ctx context.Context, tree TreeReader, rootTreeID, folder string) (parsed *File, sourceFile string, fileByName map[string]string, problems []Problem, found bool, hasDockerfile bool, err error) {
	loaded, err := automationspec.LoadFolder(ctx, tree, rootTreeID, "", folder, ErrNotFound)
	if err != nil {
		return nil, "", nil, nil, false, false, err
	}
	if loaded == nil {
		return nil, "", map[string]string{}, nil, false, false, nil
	}
	if len(loaded.Problems) > 0 {
		problems = make([]Problem, 0, len(loaded.Problems))
		for _, p := range loaded.Problems {
			problems = append(problems, Problem{
				Folder:  p.Folder,
				File:    p.File,
				Name:    p.Name,
				Message: p.Message,
			})
		}
	}
	return loaded.File, loaded.SourceFile, loaded.FileByName, problems, loaded.Found, loaded.HasDockerfile, nil
}

// Resolve reads the triggers files on the event's folders from the tree and
// returns the triggers it sets off, sorted by id, and the files that do not
// parse.
func Resolve(ctx context.Context, tree TreeReader, rootTreeID string, ev Event) ([]Match, []Problem, error) {
	root := "/" + strings.Trim(ev.Account, "/")
	var folders []string
	seen := map[string]bool{}
	onSpine := map[string]bool{}
	add := func(p string) {
		for _, folder := range folderSpine(root, p) {
			onSpine[folder] = true
			if !seen[folder] {
				seen[folder] = true
				folders = append(folders, folder)
			}
		}
	}
	if ev.Only != "" {
		dir, _ := splitID(ev.Only)
		add(path.Join(root, dir) + "/x")
	} else {
		for _, c := range ev.Changes {
			add(c.Path)
			if c.OldPath != "" {
				add(c.OldPath)
			}
		}
		for _, f := range ev.Folders {
			add(strings.TrimRight(f, "/") + "/x")
		}
		for _, extra := range ev.ExtraFolders {
			f := strings.TrimRight(strings.TrimSpace(extra), "/")
			if f == "" || !gspaths.Contains(root, f) {
				continue
			}
			if !seen[f] {
				seen[f] = true
				folders = append(folders, f)
			}
		}
	}
	sort.Strings(folders)

	var matches []Match
	var problems []Problem
	for _, folder := range folders {
		parsed, file, fileByName, folderProblems, found, hasFolderDockerfile, err := readFolderFile(ctx, tree, rootTreeID, folder)
		if err != nil {
			return nil, nil, err
		}
		if !found {
			continue
		}
		if onSpine[folder] || ev.Only != "" {
			for _, p := range folderProblems {
				if ev.Only != "" && p.Name != "" && ID(root, folder, p.Name) != ev.Only {
					continue
				}
				problems = append(problems, p)
			}
		}
		if parsed == nil {
			continue
		}
		for _, name := range sortedNames(parsed.Automations) {
			t := parsed.Automations[name]
			if !t.IsEnabled() {
				continue
			}
			// Off-spine extra folders only contribute explicitly slice-bound workflows.
			if ev.Only == "" && !onSpine[folder] && strings.TrimSpace(t.Slice) == "" {
				continue
			}
			automationspec.ApplyFolderDockerfileDefault(&t, hasFolderDockerfile)
			cfgFile := fileByName[name]
			if cfgFile == "" {
				cfgFile = file
			}
			id := ID(root, folder, name)
			if ev.Only != "" {
				if id == ev.Only {
					if ev.Kind == "" || ev.Kind == EventManual || contains(t.On, ev.Kind) {
						matches = append(matches, Match{ID: id, Name: name, Folder: folder, ConfigFile: cfgFile, Automation: t})
					}
				}
				continue
			}
			changes, ok, err := matchAutomation(ctx, root, folder, t, ev)
			if err != nil {
				problems = append(problems, Problem{Folder: folder, File: cfgFile, Name: name, Message: fmt.Sprintf("automation %s: %v", name, err)})
				continue
			}
			if ok {
				matches = append(matches, Match{ID: id, Name: name, Folder: folder, ConfigFile: cfgFile, Automation: t, Changes: changes})
			}
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].ID < matches[j].ID })
	return matches, problems, nil
}

// matchAutomation says whether an automation fires for the event, and for which of
// its changes.
func matchAutomation(ctx context.Context, root, folder string, t Automation, ev Event) ([]Change, bool, error) {
	if !contains(t.On, ev.Kind) {
		return nil, false, nil
	}
	if len(t.Refs) > 0 && !refMatches(t.Refs, ev.Ref) {
		return nil, false, nil
	}
	if !filterMatches(t.Filter, ev) {
		return nil, false, nil
	}
	boundHandle := strings.ToLower(strings.TrimSpace(t.Slice))
	if boundHandle != "" {
		if !ev.EnableSliceBindings {
			return nil, false, nil
		}
		scope, ok := ev.BoundSliceScopes[boundHandle]
		if !ok && ev.ResolveBoundSlice != nil {
			var rerr error
			scope, ok, rerr = ev.ResolveBoundSlice(ctx, t.Slice)
			if rerr != nil {
				return nil, false, rerr
			}
		}
		if !ok || scope.SliceID == "" || len(scope.CheckoutPrefixes) == 0 {
			return nil, false, nil
		}
		if len(ev.CandidateSliceIDs) > 0 && !ev.CandidateSliceIDs[scope.SliceID] {
			return nil, false, nil
		}
		if len(ev.Changes) == 0 {
			if !IsNonFileEvent(ev.Kind) {
				return nil, false, nil
			}
			return nil, ev.CandidateSliceIDs[scope.SliceID], nil
		}
		var matched []Change
		for _, c := range ev.Changes {
			if len(t.Changes) > 0 && !contains(t.Changes, c.Kind) {
				continue
			}
			ok, err := changeMatchesScope(root, scope.CheckoutPrefixes, t.Paths, c)
			if err != nil {
				return nil, false, err
			}
			if ok {
				matched = append(matched, c)
			}
		}
		return matched, len(matched) > 0, nil
	}
	if len(ev.Changes) == 0 {
		// Non-file events (tags, issues, schedules, inbound webhooks) fire on
		// matching folder spines directly. A changeset event without files
		// (created before its first patchset) has nothing to run on.
		return nil, IsNonFileEvent(ev.Kind), nil
	}
	var matched []Change
	for _, c := range ev.Changes {
		if len(t.Changes) > 0 && !contains(t.Changes, c.Kind) {
			continue
		}
		ok, err := changeMatches(root, folder, t.Paths, c)
		if err != nil {
			return nil, false, err
		}
		if ok {
			matched = append(matched, c)
		}
	}
	return matched, len(matched) > 0, nil
}

func filterMatches(f *EventFilter, ev Event) bool {
	if f == nil {
		return true
	}
	if len(f.Labels) > 0 {
		matched := false
		for _, want := range f.Labels {
			for _, got := range ev.Labels {
				if strings.EqualFold(strings.TrimSpace(got), want) {
					matched = true
					break
				}
			}
			if matched {
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(f.Slices) > 0 {
		sliceNorm := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(ev.SliceFullName), ":", "/"))
		matched := false
		for _, want := range f.Slices {
			if sliceNorm == want {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(f.ActorRoles) > 0 {
		roleNorm := strings.ToLower(strings.TrimSpace(ev.ActorRole))
		matched := false
		for _, want := range f.ActorRoles {
			if roleNorm == want || (roleNorm == "owner" && want == "admin") {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// changeMatchesScope applies a slice-bound trigger's account-relative paths
// globs to any change endpoint (new or old move path) contained in
// checkoutPrefixes.
func changeMatchesScope(root string, checkoutPrefixes []string, patterns []string, c Change) (bool, error) {
	for _, p := range []string{c.Path, c.OldPath} {
		if p == "" || !PathWithinPrefixes(p, checkoutPrefixes) {
			continue
		}
		ok, err := globsMatch(root, root, patterns, p)
		if err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// changeMatches applies a trigger's paths globs to a change under its
// folder: folder-relative globs, "/"-globs relative to the account root, and
// "!" to exclude. A move matches by its new or its old path.
func changeMatches(root, folder string, patterns []string, c Change) (bool, error) {
	for _, p := range []string{c.Path, c.OldPath} {
		if p == "" || !gspaths.Contains(folder, p) {
			continue
		}
		ok, err := globsMatch(root, folder, patterns, p)
		if err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

func globsMatch(root, folder string, patterns []string, p string) (bool, error) {
	return automationspec.GlobsMatch(root, folder, patterns, p)
}

func refMatches(refs []string, ref string) bool {
	return automationspec.RefMatches(refs, ref)
}

func folderSpine(root, p string) []string {
	return automationspec.FolderSpine(root, p)
}

// ID is a trigger's id: its folder relative to the account root, then its
// name; just the name at the root.
func ID(root, folder, name string) string {
	return automationspec.AutomationID(root, folder, name)
}

// splitID splits a trigger or check id into its folder (relative to the
// account root) and name.
func splitID(id string) (string, string) {
	id = strings.Trim(strings.TrimSpace(id), "/")
	if i := strings.LastIndex(id, "/"); i >= 0 {
		return id[:i], id[i+1:]
	}
	return "", id
}

// FolderOf returns the canonical folder of a trigger or check id in an
// account.
func FolderOf(account, id string) string {
	dir, _ := splitID(id)
	root := "/" + strings.Trim(account, "/")
	if dir == "" {
		return root
	}
	return root + "/" + dir
}

// CheckID is the id of a check a trigger reports: its folder, then the
// check's name, as for checks.yaml.
func CheckID(triggerID, checkName string) string {
	dir, _ := splitID(triggerID)
	if dir == "" {
		return checkName
	}
	return dir + "/" + checkName
}

func sortedNames(m map[string]Automation) []string {
	out := make([]string, 0, len(m))
	for name := range m {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// List returns every enabled trigger defined in folder or a folder above it,
// and the triggers files there that do not parse.
func List(ctx context.Context, tree TreeReader, rootTreeID, account, folder string) ([]Match, []Problem, error) {
	return ListWithOptions(ctx, tree, rootTreeID, account, folder, false)
}

// ListWithOptions returns every trigger defined in folder or a folder above it,
// optionally including disabled definitions when includeDisabled is true.
func ListWithOptions(ctx context.Context, tree TreeReader, rootTreeID, account, folder string, includeDisabled bool) ([]Match, []Problem, error) {
	root := "/" + strings.Trim(account, "/")
	var matches []Match
	var problems []Problem
	for _, f := range folderSpine(root, strings.TrimRight(folder, "/")+"/x") {
		parsed, file, fileByName, folderProblems, found, hasFolderDockerfile, err := readFolderFile(ctx, tree, rootTreeID, f)
		if err != nil {
			return nil, nil, err
		}
		if !found {
			// Files under legacy names are no longer read; report them where automations are listed.
			for _, legacyRel := range []string{LegacyFileName, FileName} {
				legacy := f + "/" + legacyRel
				if _, lerr := tree.ReadFile(ctx, rootTreeID, legacy); lerr == nil {
					problems = append(problems, Problem{Folder: f, File: legacy, Message: "automations are no longer read from " + legacyRel + ": migrate into " + gitslicecfg.UnifiedConfigPath})
				}
			}
			continue
		}
		problems = append(problems, folderProblems...)
		if parsed == nil {
			continue
		}
		for _, name := range sortedNames(parsed.Automations) {
			t := parsed.Automations[name]
			if !includeDisabled && !t.IsEnabled() {
				continue
			}
			automationspec.ApplyFolderDockerfileDefault(&t, hasFolderDockerfile)
			cfgFile := fileByName[name]
			if cfgFile == "" {
				cfgFile = file
			}
			matches = append(matches, Match{ID: ID(root, f, name), Name: name, Folder: f, ConfigFile: cfgFile, Automation: t})
		}
	}
	return matches, problems, nil
}

// ListFolderDirect returns every trigger defined directly inside folder (not
// walking ancestors), optionally including disabled definitions.
func ListFolderDirect(ctx context.Context, tree TreeReader, rootTreeID, account, folder string, includeDisabled bool) ([]Match, []Problem, error) {
	root := "/" + strings.Trim(account, "/")
	folder = strings.TrimRight(strings.TrimSpace(folder), "/")
	parsed, file, fileByName, folderProblems, found, hasFolderDockerfile, err := readFolderFile(ctx, tree, rootTreeID, folder)
	if err != nil {
		return nil, nil, err
	}
	if !found {
		return nil, nil, nil
	}
	var matches []Match
	if parsed != nil {
		for _, name := range sortedNames(parsed.Automations) {
			t := parsed.Automations[name]
			if !includeDisabled && !t.IsEnabled() {
				continue
			}
			automationspec.ApplyFolderDockerfileDefault(&t, hasFolderDockerfile)
			cfgFile := fileByName[name]
			if cfgFile == "" {
				cfgFile = file
			}
			matches = append(matches, Match{ID: ID(root, folder, name), Name: name, Folder: folder, ConfigFile: cfgFile, Automation: t})
		}
	}
	return matches, folderProblems, nil
}

// changesetEvents are the events that happen while a changeset is open, so
// a trigger listening for one of them can report a check before submit.
var changesetEvents = []string{EventChangesetCreated, EventChangesetUpdated, EventChangesetApproved, EventChangesetMirrored, EventCheckRunCompleted}

// CheckSkipped reports whether a check id is reported by a trigger
// (declared in the checks of a trigger in the check's folder) that no event
// of an open changeset with these changes would set off. Such a required
// check counts as passed, as a checks.yaml check whose paths do not match
// is skipped. declared is false when no trigger reports the check.
func CheckSkipped(ctx context.Context, tree TreeReader, rootTreeID, account, ref, checkID string, changes []Change) (skipped, declared bool, err error) {
	root := "/" + strings.Trim(account, "/")
	folder := FolderOf(account, checkID)
	_, checkName := splitID(checkID)
	parsed, _, _, _, found, _, err := readFolderFile(ctx, tree, rootTreeID, folder)
	if err != nil {
		return false, false, err
	}
	if !found || parsed == nil {
		return false, false, nil
	}
	for _, name := range sortedNames(parsed.Automations) {
		t := parsed.Automations[name]
		if !contains(t.Checks, checkName) {
			continue
		}
		declared = true
		if !t.IsEnabled() {
			continue
		}
		for _, kind := range changesetEvents {
			if !contains(t.On, kind) {
				continue
			}
			_, fires, err := matchAutomation(ctx, root, folder, t, Event{Kind: kind, Account: account, Ref: ref, Changes: changes})
			if err != nil {
				return false, true, err
			}
			if fires {
				return false, true, nil
			}
		}
	}
	return declared, declared, nil
}

// RequiredForChanges returns the sorted, deduplicated qualified check IDs
// declared by automations marked `required: true` in `.gitslice/config.yaml`,
// `.gitslice/automations/*.yaml`, or legacy `.gitslice/automations.yaml`
// files on the changes' ancestor folders that would fire for at least one
// open-changeset event on those changes.
func RequiredForChanges(ctx context.Context, tree TreeReader, rootTreeID, account, ref string, changes []Change) ([]string, error) {
	if tree == nil || strings.TrimSpace(rootTreeID) == "" || strings.TrimSpace(account) == "" || len(changes) == 0 {
		return nil, nil
	}
	if strings.TrimSpace(ref) == "" {
		ref = DefaultRef
	}
	root := "/" + strings.Trim(account, "/")
	var folders []string
	seenFolder := map[string]bool{}
	add := func(p string) {
		for _, folder := range folderSpine(root, p) {
			if !seenFolder[folder] {
				seenFolder[folder] = true
				folders = append(folders, folder)
			}
		}
	}
	for _, c := range changes {
		add(c.Path)
		if c.OldPath != "" {
			add(c.OldPath)
		}
	}
	sort.Strings(folders)

	seenCheck := map[string]struct{}{}
	var required []string
	for _, folder := range folders {
		parsed, _, _, _, found, _, err := readFolderFile(ctx, tree, rootTreeID, folder)
		if err != nil {
			return nil, err
		}
		if !found || parsed == nil {
			continue
		}
		for _, name := range sortedNames(parsed.Automations) {
			t := parsed.Automations[name]
			if !t.IsEnabled() || !t.Required || len(t.Checks) == 0 {
				continue
			}
			firesAny := false
			for _, kind := range changesetEvents {
				if !contains(t.On, kind) {
					continue
				}
				_, fires, err := matchAutomation(ctx, root, folder, t, Event{Kind: kind, Account: account, Ref: ref, Changes: changes})
				if err != nil {
					return nil, err
				}
				if fires {
					firesAny = true
					break
				}
			}
			if !firesAny {
				continue
			}
			for _, checkName := range t.Checks {
				id := ID(root, folder, checkName)
				if _, ok := seenCheck[id]; ok {
					continue
				}
				seenCheck[id] = struct{}{}
				required = append(required, id)
			}
		}
	}
	sort.Strings(required)
	return required, nil
}

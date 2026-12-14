package automations

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/automationspec"
	gspaths "gitslice.io/gitslice/core/paths"
)

// ErrNotFound is what a TreeReader returns for a missing file.
var ErrNotFound = errors.New("not found")

// TreeReader reads a file at a canonical path (/account/dir/file) of a tree.
type TreeReader interface {
	ReadFile(ctx context.Context, rootTreeID, path string) ([]byte, error)
}

// Change is one changed file, at canonical paths.
type Change struct {
	Path    string `json:"path"`
	Kind    string `json:"kind"`
	OldPath string `json:"old_path,omitempty"`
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
	Folder     string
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

// Resolve reads the triggers files on the event's folders from the tree and
// returns the triggers it sets off, sorted by id, and the files that do not
// parse.
func Resolve(ctx context.Context, tree TreeReader, rootTreeID string, ev Event) ([]Match, []Problem, error) {
	root := "/" + strings.Trim(ev.Account, "/")
	var folders []string
	seen := map[string]bool{}
	add := func(p string) {
		for _, folder := range folderSpine(root, p) {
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
	}
	sort.Strings(folders)

	var matches []Match
	var problems []Problem
	for _, folder := range folders {
		file := folder + "/" + FileName
		data, err := tree.ReadFile(ctx, rootTreeID, file)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("read %s: %w", file, err)
		}
		parsed, parseProblems, err := ParsePartial(data)
		if err != nil {
			problems = append(problems, Problem{Folder: folder, File: file, Message: err.Error()})
			continue
		}
		_, dfErr := tree.ReadFile(ctx, rootTreeID, folder+"/"+DockerfileName)
		hasFolderDockerfile := dfErr == nil
		for _, p := range parseProblems {
			if ev.Only != "" && ID(root, folder, p.Name) != ev.Only {
				continue
			}
			problems = append(problems, Problem{Folder: folder, File: file, Name: p.Name, Message: p.Message})
		}
		for _, name := range sortedNames(parsed.Automations) {
			t := parsed.Automations[name]
			if !t.IsEnabled() {
				continue
			}
			automationspec.ApplyFolderDockerfileDefault(&t, hasFolderDockerfile)
			id := ID(root, folder, name)
			if ev.Only != "" {
				if id == ev.Only {
					if ev.Kind == "" || ev.Kind == EventManual || contains(t.On, ev.Kind) {
						matches = append(matches, Match{ID: id, Name: name, Folder: folder, Automation: t})
					}
				}
				continue
			}
			changes, ok, err := matchAutomation(root, folder, t, ev)
			if err != nil {
				problems = append(problems, Problem{Folder: folder, File: file, Name: name, Message: fmt.Sprintf("automation %s: %v", name, err)})
				continue
			}
			if ok {
				matches = append(matches, Match{ID: id, Name: name, Folder: folder, Automation: t, Changes: changes})
			}
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].ID < matches[j].ID })
	return matches, problems, nil
}

// matchAutomation says whether an automation fires for the event, and for which of
// its changes.
func matchAutomation(root, folder string, t Automation, ev Event) ([]Change, bool, error) {
	if !contains(t.On, ev.Kind) {
		return nil, false, nil
	}
	if len(t.Refs) > 0 && !refMatches(t.Refs, ev.Ref) {
		return nil, false, nil
	}
	if !filterMatches(t.Filter, ev) {
		return nil, false, nil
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

// List returns every trigger defined in folder or a folder above it, and the
// triggers files there that do not parse.
func List(ctx context.Context, tree TreeReader, rootTreeID, account, folder string) ([]Match, []Problem, error) {
	root := "/" + strings.Trim(account, "/")
	var matches []Match
	var problems []Problem
	for _, f := range folderSpine(root, strings.TrimRight(folder, "/")+"/x") {
		file := f + "/" + FileName
		data, err := tree.ReadFile(ctx, rootTreeID, file)
		if errors.Is(err, ErrNotFound) {
			// A file under the old name is silently not read anywhere else;
			// say so where automations are listed.
			legacy := f + "/" + LegacyFileName
			if _, lerr := tree.ReadFile(ctx, rootTreeID, legacy); lerr == nil {
				problems = append(problems, Problem{Folder: f, File: legacy, Message: "automations are no longer read from " + LegacyFileName + ": rename it to " + FileName})
			}
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("read %s: %w", file, err)
		}
		parsed, parseProblems, err := ParsePartial(data)
		if err != nil {
			problems = append(problems, Problem{Folder: f, File: file, Message: err.Error()})
			continue
		}
		_, dfErr := tree.ReadFile(ctx, rootTreeID, f+"/"+DockerfileName)
		hasFolderDockerfile := dfErr == nil
		for _, p := range parseProblems {
			problems = append(problems, Problem{Folder: f, File: file, Name: p.Name, Message: p.Message})
		}
		for _, name := range sortedNames(parsed.Automations) {
			t := parsed.Automations[name]
			if !t.IsEnabled() {
				continue
			}
			automationspec.ApplyFolderDockerfileDefault(&t, hasFolderDockerfile)
			matches = append(matches, Match{ID: ID(root, f, name), Name: name, Folder: f, Automation: t})
		}
	}
	return matches, problems, nil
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
	data, err := tree.ReadFile(ctx, rootTreeID, folder+"/"+FileName)
	if errors.Is(err, ErrNotFound) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	parsed, _, err := ParsePartial(data)
	if err != nil {
		return false, false, nil
	}
	for _, name := range sortedNames(parsed.Automations) {
		t := parsed.Automations[name]
		if !contains(t.Checks, checkName) {
			continue
		}
		declared = true
		for _, kind := range changesetEvents {
			if !contains(t.On, kind) {
				continue
			}
			_, fires, err := matchAutomation(root, folder, t, Event{Kind: kind, Account: account, Ref: ref, Changes: changes})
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
// declared by automations marked `required: true` in `.gitslice/automations.yaml`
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
		file := folder + "/" + FileName
		data, err := tree.ReadFile(ctx, rootTreeID, file)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", file, err)
		}
		parsed, _, err := ParsePartial(data)
		if err != nil {
			continue
		}
		for _, name := range sortedNames(parsed.Automations) {
			t := parsed.Automations[name]
			if !t.Required || len(t.Checks) == 0 {
				continue
			}
			firesAny := false
			for _, kind := range changesetEvents {
				if !contains(t.On, kind) {
					continue
				}
				_, fires, err := matchAutomation(root, folder, t, Event{Kind: kind, Account: account, Ref: ref, Changes: changes})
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

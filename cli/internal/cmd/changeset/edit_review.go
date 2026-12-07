package changeset

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// An import adds many files under a directory the base lacks, and that is
// usually what the author meant. A copy of the slice nested inside itself
// looks the same and is a mistake that splits the slice in two. So before a
// changeset uploads anything, gs create says where new directories got files,
// and asks (or, with nobody to ask, refuses) when the additions look wrong.
const (
	// ReviewMinNewDirFiles is how many added files a new directory needs
	// before gs create mentions it.
	ReviewMinNewDirFiles = 20
	// ReviewConfirmNewDirFiles is how many added files under one new
	// directory make gs create ask before it uploads them.
	ReviewConfirmNewDirFiles = 100
)

// ReviewOptions controls pre-upload new-directory and repeated-slice-path checks.
type ReviewOptions struct {
	// Yes skips the question about large or repeated path additions.
	Yes bool
}

// AddFlags registers the --yes flag on cmd.
func (o *ReviewOptions) AddFlags(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&o.Yes, "yes", false, "create the changeset without asking about large or repeated path additions")
}

// NewDirAddition is a directory that did not exist at the base and now holds
// added files.
type NewDirAddition struct {
	Path  string
	Files int
	// RepeatsSlice is set when some of the files sit under their own slice's
	// path twice over (/acme/app/acme/app/...).
	RepeatsSlice bool
}

// NewDirAdditions groups the added files by the shallowest directory that is
// new. A base with no files (a first import) has no new directories to report.
func NewDirAdditions(edits []*corev1.FileEdit, base workspace.BaseSnapshot, includedPaths []string) []NewDirAddition {
	if len(base.Files) == 0 {
		return nil
	}
	added := AddedUpsertPaths(edits, func(p string) bool {
		_, exists := base.Files[p]
		return exists
	})
	if len(added) == 0 {
		return nil
	}
	candidateDirs := map[string]struct{}{}
	for _, p := range added {
		for dir := ParentPath(p); dir != ""; dir = ParentPath(dir) {
			if _, seen := candidateDirs[dir]; seen {
				break
			}
			candidateDirs[dir] = struct{}{}
		}
	}
	baseDirs := make(map[string]bool, len(candidateDirs))
	if len(candidateDirs) > 0 {
		for p := range base.Files {
			for dir := ParentPath(p); dir != "" && !baseDirs[dir]; dir = ParentPath(dir) {
				if _, wanted := candidateDirs[dir]; wanted {
					baseDirs[dir] = true
				}
			}
			if len(baseDirs) == len(candidateDirs) {
				break
			}
		}
	}
	return NewDirAdditionsFromDirs(added, baseDirs, includedPaths)
}

// AddedUpsertPaths returns upsert edit paths that do not exist according to fileExists.
func AddedUpsertPaths(edits []*corev1.FileEdit, fileExists func(string) bool) []string {
	var added []string
	for _, edit := range edits {
		if edit == nil || edit.Op != "upsert" {
			continue
		}
		if fileExists != nil && fileExists(edit.Path) {
			continue
		}
		added = append(added, edit.Path)
	}
	return added
}

// HasReviewableAdditions reports whether edits contain enough new files or any
// repeated slice path to warrant a pre-upload review.
func HasReviewableAdditions(edits []*corev1.FileEdit, fileExists func(string) bool, includedPaths []string) bool {
	addedCount := 0
	for _, edit := range edits {
		if edit == nil || edit.Op != "upsert" {
			continue
		}
		if fileExists != nil && fileExists(edit.Path) {
			continue
		}
		if RepeatsSlicePath(edit.Path, includedPaths) {
			return true
		}
		addedCount++
		if addedCount >= ReviewMinNewDirFiles {
			return true
		}
	}
	return false
}

// NewDirAdditionsWithLookup groups added files by shallowest new directory
// using dirExists instead of scanning a full BaseSnapshot map.
func NewDirAdditionsWithLookup(edits []*corev1.FileEdit, fileExists func(string) bool, dirExists func(string) bool, includedPaths []string) []NewDirAddition {
	added := AddedUpsertPaths(edits, fileExists)
	if len(added) == 0 {
		return nil
	}
	baseDirs := map[string]bool{}
	checked := map[string]bool{}
	for _, p := range added {
		for dir := ParentPath(p); dir != ""; dir = ParentPath(dir) {
			if checked[dir] {
				break
			}
			checked[dir] = true
			if dirExists(dir) {
				baseDirs[dir] = true
			}
		}
	}
	return NewDirAdditionsFromDirs(added, baseDirs, includedPaths)
}

// NewDirAdditionsFromDirs aggregates added paths under their shallowest directory not in baseDirs.
func NewDirAdditionsFromDirs(added []string, baseDirs map[string]bool, includedPaths []string) []NewDirAddition {
	byDir := map[string]*NewDirAddition{}
	for _, p := range added {
		dir := ShallowestNewDir(p, baseDirs)
		if dir == "" {
			continue
		}
		add := byDir[dir]
		if add == nil {
			add = &NewDirAddition{Path: dir}
			byDir[dir] = add
		}
		add.Files++
		if RepeatsSlicePath(p, includedPaths) {
			add.RepeatsSlice = true
		}
	}
	out := make([]NewDirAddition, 0, len(byDir))
	for _, add := range byDir {
		out = append(out, *add)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Files != out[j].Files {
			return out[i].Files > out[j].Files
		}
		return out[i].Path < out[j].Path
	})
	return out
}

// ManifestHasFiles reports whether m contains at least one non-directory entry.
func ManifestHasFiles(m *lazyfs.Manifest) bool {
	if m == nil || len(m.Children("/")) == 0 {
		return false
	}
	stack := []string{"/"}
	for len(stack) > 0 {
		dir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, name := range m.Children(dir) {
			p := "/" + name
			if dir != "/" {
				p = dir + "/" + name
			}
			entry, ok := m.Lookup(p)
			if !ok {
				continue
			}
			if entry.Kind != lazyfs.KindDir {
				return true
			}
			stack = append(stack, p)
		}
	}
	return false
}

// ParentPath returns the directory of a global path, or "" at the top.
func ParentPath(p string) string {
	idx := strings.LastIndex(p, "/")
	if idx <= 0 {
		return ""
	}
	return p[:idx]
}

// ShallowestNewDir returns the topmost ancestor of p that is not in baseDirs,
// or "" when the file's directory already exists.
func ShallowestNewDir(p string, baseDirs map[string]bool) string {
	var dirs []string
	for dir := ParentPath(p); dir != ""; dir = ParentPath(dir) {
		if baseDirs[dir] {
			break
		}
		dirs = append(dirs, dir)
	}
	if len(dirs) == 0 {
		return ""
	}
	return dirs[len(dirs)-1]
}

// RepeatsSlicePath reports whether p sits under one of the included paths
// twice in a row: /acme/app/acme/app/main.go for the path /acme/app.
func RepeatsSlicePath(p string, includedPaths []string) bool {
	for _, inc := range includedPaths {
		inc = strings.TrimSuffix(inc, "/")
		if inc != "" && strings.HasPrefix(p, inc+inc+"/") {
			return true
		}
	}
	return false
}

// ReviewEdits returns the review gs create runs before it uploads.
func ReviewEdits(app clibase.App, opts clibase.Options, ws workspace.Config, base workspace.BaseSnapshot, review ReviewOptions) worktree.EditReview {
	return func(edits []*corev1.FileEdit) error {
		if len(base.Files) == 0 {
			return nil
		}
		fileExists := func(p string) bool {
			_, ok := base.Files[p]
			return ok
		}
		if !HasReviewableAdditions(edits, fileExists, ws.IncludedPaths) {
			return nil
		}
		return ReviewAdditions(app, opts, NewDirAdditions(edits, base, ws.IncludedPaths), review)
	}
}

// ReviewLazyEdits reviews additions in a lazy workspace without reading
// .gs/base_snapshot.json. Common edits (modifications, deletes, or fewer than
// ReviewMinNewDirFiles non-repeated additions) skip manifest access entirely.
func ReviewLazyEdits(app clibase.App, deps Deps, opts clibase.Options, ws workspace.Config, view worktree.LayerView, ancestorEdits []*corev1.FileEdit, review ReviewOptions) func(worktree.Edits) error {
	return func(found worktree.Edits) error {
		fileExists := func(p string) bool {
			_, ok := found.BaseFiles[p]
			return ok
		}
		if !HasReviewableAdditions(found.Edits, fileExists, ws.IncludedPaths) {
			return nil
		}
		var adds []NewDirAddition
		if view != nil {
			if manifest := view.Base(); manifest != nil {
				if len(ancestorEdits) == 0 {
					if !ManifestHasFiles(manifest) {
						return nil
					}
					adds = NewDirAdditionsWithLookup(found.Edits, fileExists, func(dir string) bool {
						entry, ok := manifest.Lookup(dir)
						return ok && entry.Kind == lazyfs.KindDir
					}, ws.IncludedPaths)
				} else {
					base := ManifestSnapshot(manifest)
					if err := worktree.ApplyFileEditsToSnapshot(ws, &base, ancestorEdits); err != nil {
						return err
					}
					adds = NewDirAdditions(found.Edits, base, ws.IncludedPaths)
				}
				return ReviewAdditions(app, opts, adds, review)
			}
		}
		if base, err := deps.readBaseSnapshot(app); err == nil && len(base.Files) > 0 {
			if len(ancestorEdits) > 0 {
				if err := worktree.ApplyFileEditsToSnapshot(ws, &base, ancestorEdits); err != nil {
					return err
				}
			}
			adds = NewDirAdditions(found.Edits, base, ws.IncludedPaths)
		}
		return ReviewAdditions(app, opts, adds, review)
	}
}

// ReviewAdditions prints large or repeated new-directory additions and prompts
// (or refuses non-interactively for repeated slice paths) unless review.Yes is set.
func ReviewAdditions(app clibase.App, opts clibase.Options, adds []NewDirAddition, review ReviewOptions) error {
	shown, ask, repeats := 0, false, false
	for _, add := range adds {
		if add.Files < ReviewMinNewDirFiles && !add.RepeatsSlice {
			continue
		}
		shown++
		if shown == 1 && !opts.Quiet {
			fmt.Fprintln(app.Stderr(), "new directories with added files:")
		}
		if !opts.Quiet {
			note := ""
			if add.RepeatsSlice {
				note = " (repeats the slice path)"
			}
			fmt.Fprintf(app.Stderr(), "  %s: %d file(s) added%s\n", add.Path, add.Files, note)
		}
		if add.RepeatsSlice {
			repeats = true
		}
		if add.Files >= ReviewConfirmNewDirFiles {
			ask = true
		}
	}
	if (!ask && !repeats) || review.Yes {
		return nil
	}
	if opts.Quiet || opts.NonInteractive || os.Getenv("TERM") == "dumb" || !clibase.IsTerminal(app.Stdin()) {
		if !repeats {
			return nil
		}
		return clibase.UserError("repeated_slice_path",
			"files would be added under the slice's own path a second time, which splits the slice in two",
			"Look for a copied or nested workspace directory and remove it. To add these paths anyway, run again with --yes.")
	}
	return AskToAddFiles(app)
}

// AskToAddFiles asks whether to go ahead with the files listed above.
func AskToAddFiles(app clibase.App) error {
	fmt.Fprint(app.Stderr(), "Add these files? [y/N] ")
	line, err := bufio.NewReader(app.Stdin()).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return nil
	}
	return clibase.UserError("cancelled", "no changeset was created", "Remove the files you did not mean to add, or run again with --yes.")
}

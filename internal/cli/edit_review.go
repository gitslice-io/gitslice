package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/internal/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// An import adds many files under a directory the base lacks, and that is
// usually what the author meant. A copy of the slice nested inside itself
// looks the same and is a mistake that splits the slice in two. So before a
// changeset uploads anything, gs create says where new directories got files,
// and asks (or, with nobody to ask, refuses) when the additions look wrong.
const (
	// reviewMinNewDirFiles is how many added files a new directory needs
	// before gs create mentions it.
	reviewMinNewDirFiles = 20
	// reviewConfirmNewDirFiles is how many added files under one new
	// directory make gs create ask before it uploads them.
	reviewConfirmNewDirFiles = 100
)

// editReview looks at a workspace's edits before they are uploaded, and
// returns an error to stop the upload.
type editReview func(edits []*corev1.FileEdit) error

type reviewOptions struct {
	// yes skips the question about large or repeated path additions.
	yes bool
}

func (o *reviewOptions) addFlags(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&o.yes, "yes", false, "create the changeset without asking about large or repeated path additions")
}

// newDirAddition is a directory that did not exist at the base and now holds
// added files.
type newDirAddition struct {
	Path  string
	Files int
	// RepeatsSlice is set when some of the files sit under their own slice's
	// path twice over (/acme/app/acme/app/...).
	RepeatsSlice bool
}

// newDirAdditions groups the added files by the shallowest directory that is
// new. A base with no files (a first import) has no new directories to report.
func newDirAdditions(edits []*corev1.FileEdit, base BaseSnapshot, includedPaths []string) []newDirAddition {
	if len(base.Files) == 0 {
		return nil
	}
	added := addedUpsertPaths(edits, func(p string) bool {
		_, exists := base.Files[p]
		return exists
	})
	if len(added) == 0 {
		return nil
	}
	candidateDirs := map[string]struct{}{}
	for _, p := range added {
		for dir := parentPath(p); dir != ""; dir = parentPath(dir) {
			if _, seen := candidateDirs[dir]; seen {
				break
			}
			candidateDirs[dir] = struct{}{}
		}
	}
	baseDirs := make(map[string]bool, len(candidateDirs))
	if len(candidateDirs) > 0 {
		for p := range base.Files {
			for dir := parentPath(p); dir != "" && !baseDirs[dir]; dir = parentPath(dir) {
				if _, wanted := candidateDirs[dir]; wanted {
					baseDirs[dir] = true
				}
			}
			if len(baseDirs) == len(candidateDirs) {
				break
			}
		}
	}
	return newDirAdditionsFromDirs(added, baseDirs, includedPaths)
}

func addedUpsertPaths(edits []*corev1.FileEdit, fileExists func(string) bool) []string {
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

func hasReviewableAdditions(edits []*corev1.FileEdit, fileExists func(string) bool, includedPaths []string) bool {
	addedCount := 0
	for _, edit := range edits {
		if edit == nil || edit.Op != "upsert" {
			continue
		}
		if fileExists != nil && fileExists(edit.Path) {
			continue
		}
		if repeatsSlicePath(edit.Path, includedPaths) {
			return true
		}
		addedCount++
		if addedCount >= reviewMinNewDirFiles {
			return true
		}
	}
	return false
}

func newDirAdditionsWithLookup(edits []*corev1.FileEdit, fileExists func(string) bool, dirExists func(string) bool, includedPaths []string) []newDirAddition {
	added := addedUpsertPaths(edits, fileExists)
	if len(added) == 0 {
		return nil
	}
	baseDirs := map[string]bool{}
	checked := map[string]bool{}
	for _, p := range added {
		for dir := parentPath(p); dir != ""; dir = parentPath(dir) {
			if checked[dir] {
				break
			}
			checked[dir] = true
			if dirExists(dir) {
				baseDirs[dir] = true
			}
		}
	}
	return newDirAdditionsFromDirs(added, baseDirs, includedPaths)
}

func newDirAdditionsFromDirs(added []string, baseDirs map[string]bool, includedPaths []string) []newDirAddition {
	byDir := map[string]*newDirAddition{}
	for _, p := range added {
		dir := shallowestNewDir(p, baseDirs)
		if dir == "" {
			continue
		}
		add := byDir[dir]
		if add == nil {
			add = &newDirAddition{Path: dir}
			byDir[dir] = add
		}
		add.Files++
		if repeatsSlicePath(p, includedPaths) {
			add.RepeatsSlice = true
		}
	}
	out := make([]newDirAddition, 0, len(byDir))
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

func manifestHasFiles(m *lazyfs.Manifest) bool {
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

// parentPath returns the directory of a global path, or "" at the top.
func parentPath(p string) string {
	idx := strings.LastIndex(p, "/")
	if idx <= 0 {
		return ""
	}
	return p[:idx]
}

// shallowestNewDir returns the topmost ancestor of p that is not in baseDirs,
// or "" when the file's directory already exists.
func shallowestNewDir(p string, baseDirs map[string]bool) string {
	var dirs []string
	for dir := parentPath(p); dir != ""; dir = parentPath(dir) {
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

// repeatsSlicePath reports whether p sits under one of the included paths
// twice in a row: /acme/app/acme/app/main.go for the path /acme/app.
func repeatsSlicePath(p string, includedPaths []string) bool {
	for _, inc := range includedPaths {
		inc = strings.TrimSuffix(inc, "/")
		if inc != "" && strings.HasPrefix(p, inc+inc+"/") {
			return true
		}
	}
	return false
}

// reviewEdits returns the review gs create runs before it uploads.
func (r Runner) reviewEdits(opts commandOptions, ws WorkspaceConfig, base BaseSnapshot, review reviewOptions) editReview {
	return func(edits []*corev1.FileEdit) error {
		if len(base.Files) == 0 {
			return nil
		}
		fileExists := func(p string) bool {
			_, ok := base.Files[p]
			return ok
		}
		if !hasReviewableAdditions(edits, fileExists, ws.IncludedPaths) {
			return nil
		}
		return r.reviewAdditions(opts, newDirAdditions(edits, base, ws.IncludedPaths), review)
	}
}

// reviewLazyEdits reviews additions in a lazy workspace without reading
// .gs/base_snapshot.json. Common edits (modifications, deletes, or fewer than
// reviewMinNewDirFiles non-repeated additions) skip manifest access entirely.
func (r Runner) reviewLazyEdits(opts commandOptions, ws WorkspaceConfig, view *daemonLayerView, ancestorEdits []*corev1.FileEdit, review reviewOptions) func(workspaceEdits) error {
	return func(found workspaceEdits) error {
		fileExists := func(p string) bool {
			_, ok := found.baseFiles[p]
			return ok
		}
		if !hasReviewableAdditions(found.edits, fileExists, ws.IncludedPaths) {
			return nil
		}
		var adds []newDirAddition
		if view != nil {
			if manifest := view.Base(); manifest != nil {
				if len(ancestorEdits) == 0 {
					if !manifestHasFiles(manifest) {
						return nil
					}
					adds = newDirAdditionsWithLookup(found.edits, fileExists, func(dir string) bool {
						entry, ok := manifest.Lookup(dir)
						return ok && entry.Kind == lazyfs.KindDir
					}, ws.IncludedPaths)
				} else {
					base := manifestSnapshot(manifest)
					if err := applyFileEditsToSnapshot(ws, &base, ancestorEdits); err != nil {
						return err
					}
					adds = newDirAdditions(found.edits, base, ws.IncludedPaths)
				}
				return r.reviewAdditions(opts, adds, review)
			}
		}
		if base, err := r.readBaseSnapshot(); err == nil && len(base.Files) > 0 {
			if len(ancestorEdits) > 0 {
				if err := applyFileEditsToSnapshot(ws, &base, ancestorEdits); err != nil {
					return err
				}
			}
			adds = newDirAdditions(found.edits, base, ws.IncludedPaths)
		}
		return r.reviewAdditions(opts, adds, review)
	}
}

func (r Runner) reviewAdditions(opts commandOptions, adds []newDirAddition, review reviewOptions) error {
	shown, ask, repeats := 0, false, false
	for _, add := range adds {
		if add.Files < reviewMinNewDirFiles && !add.RepeatsSlice {
			continue
		}
		shown++
		if shown == 1 && !opts.Quiet {
			fmt.Fprintln(r.stderr(), "new directories with added files:")
		}
		if !opts.Quiet {
			note := ""
			if add.RepeatsSlice {
				note = " (repeats the slice path)"
			}
			fmt.Fprintf(r.stderr(), "  %s: %d file(s) added%s\n", add.Path, add.Files, note)
		}
		if add.RepeatsSlice {
			repeats = true
		}
		if add.Files >= reviewConfirmNewDirFiles {
			ask = true
		}
	}
	if (!ask && !repeats) || review.yes {
		return nil
	}
	if opts.Quiet || opts.NonInteractive || os.Getenv("TERM") == "dumb" || !isTerminal(r.stdin()) {
		if !repeats {
			return nil
		}
		return userError("repeated_slice_path",
			"files would be added under the slice's own path a second time, which splits the slice in two",
			"Look for a copied or nested workspace directory and remove it. To add these paths anyway, run again with --yes.")
	}
	return r.askToAddFiles()
}

// askToAddFiles asks whether to go ahead with the files listed above.
func (r Runner) askToAddFiles() error {
	fmt.Fprint(r.stderr(), "Add these files? [y/N] ")
	line, err := bufio.NewReader(r.stdin()).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return nil
	}
	return userError("cancelled", "no changeset was created", "Remove the files you did not mean to add, or run again with --yes.")
}

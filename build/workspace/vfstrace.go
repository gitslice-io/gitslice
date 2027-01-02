package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gitslice.io/gitslice/build/graph"
)

// VFSTraceObservation captures raw filesystem observations recorded during a
// lazy-mounted action run (from mountd/lazyfs open, stat, readdir, and ENOENT
// lookups).
type VFSTraceObservation struct {
	ReadPaths       []string `json:"read_paths,omitempty"`
	ReadDirs        []string `json:"read_dirs,omitempty"`
	NegativeLookups []string `json:"negative_lookups,omitempty"`
	Truncated       bool     `json:"truncated,omitempty"`
}

// DefaultMaxTracedPaths caps observed VFS paths before failing closed.
const DefaultMaxTracedPaths = 50000

// SnapshotObservedDeps evaluates a previously recorded VFSTraceObservation
// against workspaceRoot to produce an ObservedDepSnapshot for ActionKey
// hashing. Returns (snap, false) to fail closed if the trace was truncated,
// references paths escaping workspaceRoot (lexically or via symlinks), or hits
// unexpected filesystem errors (such as EACCES/ELOOP).
func SnapshotObservedDeps(workspaceRoot string, obs VFSTraceObservation) (graph.ObservedDepSnapshot, bool) {
	if obs.Truncated {
		return graph.ObservedDepSnapshot{}, false
	}
	if len(obs.ReadPaths)+len(obs.ReadDirs)+len(obs.NegativeLookups) > DefaultMaxTracedPaths {
		return graph.ObservedDepSnapshot{}, false
	}

	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return graph.ObservedDepSnapshot{}, false
	}
	canonRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		canonRoot = absRoot
	}

	var out graph.ObservedDepSnapshot

	// 1. Digest every observed read file (preserving symlink identity & confinement).
	reads := dedupeSorted(obs.ReadPaths)
	for _, rel := range reads {
		abs, ok := confinePath(absRoot, canonRoot, rel)
		if !ok {
			return graph.ObservedDepSnapshot{}, false
		}
		info, err := os.Lstat(abs)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				out.Reads = append(out.Reads, graph.FileDigest{Path: rel, SHA256: "missing"})
				continue
			}
			return graph.ObservedDepSnapshot{}, false
		}
		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, lerr := os.Readlink(abs)
			if lerr != nil {
				return graph.ObservedDepSnapshot{}, false
			}
			linkSum := sha256.Sum256([]byte(linkTarget))
			contentTag := "missing"
			if resolved, rerr := filepath.EvalSymlinks(abs); rerr == nil {
				if !isWithinRoot(canonRoot, resolved) {
					return graph.ObservedDepSnapshot{}, false
				}
				if targetInfo, serr := os.Stat(resolved); serr == nil {
					if targetInfo.IsDir() {
						contentTag = "dir"
					} else if targetInfo.Mode().IsRegular() {
						raw, readErr := os.ReadFile(resolved)
						if readErr != nil {
							return graph.ObservedDepSnapshot{}, false
						}
						csum := sha256.Sum256(raw)
						contentTag = hex.EncodeToString(csum[:])
					}
				} else if !errors.Is(serr, os.ErrNotExist) {
					return graph.ObservedDepSnapshot{}, false
				}
			} else if !errors.Is(rerr, os.ErrNotExist) {
				return graph.ObservedDepSnapshot{}, false
			}
			out.Reads = append(out.Reads, graph.FileDigest{
				Path:   rel,
				SHA256: "symlink:" + hex.EncodeToString(linkSum[:]) + ":" + contentTag,
				Mode:   uint32(os.ModeSymlink | info.Mode().Perm()),
			})
			continue
		}
		if info.IsDir() {
			out.Reads = append(out.Reads, graph.FileDigest{
				Path:   rel,
				SHA256: "dir",
				Mode:   uint32(os.ModeDir | info.Mode().Perm()),
			})
			continue
		}
		raw, err := os.ReadFile(abs)
		if err != nil {
			return graph.ObservedDepSnapshot{}, false
		}
		sum := sha256.Sum256(raw)
		out.Reads = append(out.Reads, graph.FileDigest{
			Path:   rel,
			SHA256: "sha256:" + hex.EncodeToString(sum[:]),
			Mode:   uint32(info.Mode().Perm()),
		})
	}

	// 2. Digest every observed directory listing (entry name + type) so newly
	// added or deleted sibling files deterministically invalidate the ActionKey.
	dirs := dedupeSorted(obs.ReadDirs)
	for _, relDir := range dirs {
		abs, ok := confinePath(absRoot, canonRoot, relDir)
		if !ok {
			return graph.ObservedDepSnapshot{}, false
		}
		entries, err := os.ReadDir(abs)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				out.Readdirs = append(out.Readdirs, graph.DirDigest{Dir: relDir, EntriesHash: "missing"})
				continue
			}
			return graph.ObservedDepSnapshot{}, false
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			prefix := "f:"
			if e.IsDir() {
				prefix = "d:"
			} else if e.Type()&os.ModeSymlink != 0 {
				prefix = "l:"
			}
			names = append(names, prefix+e.Name())
		}
		out.Readdirs = append(out.Readdirs, graph.DirDigest{
			Dir:         relDir,
			EntriesHash: graph.ComputeDirEntriesHash(names),
		})
	}

	// 3. Re-verify observed negative lookups using unambiguous disjoint tags
	// ("absent:" vs "present:") and fail closed on non-ENOENT errors.
	negs := dedupeSorted(obs.NegativeLookups)
	for _, rel := range negs {
		abs, ok := confinePath(absRoot, canonRoot, rel)
		if !ok {
			return graph.ObservedDepSnapshot{}, false
		}
		_, err := os.Lstat(abs)
		if err == nil {
			// Previously absent path now exists -> invalidate!
			out.NegativeLookups = append(out.NegativeLookups, "present:"+rel)
		} else if errors.Is(err, os.ErrNotExist) {
			out.NegativeLookups = append(out.NegativeLookups, "absent:"+rel)
		} else {
			return graph.ObservedDepSnapshot{}, false
		}
	}

	return out, true
}

func isWithinRoot(canonRoot, candidate string) bool {
	return candidate == canonRoot || strings.HasPrefix(candidate, canonRoot+string(filepath.Separator))
}

func confinePath(absRoot, canonRoot, rel string) (string, bool) {
	cleaned := filepath.Clean(filepath.FromSlash(strings.TrimSpace(rel)))
	if filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", false
	}
	joined := filepath.Join(absRoot, cleaned)
	if !isWithinRoot(absRoot, joined) {
		return "", false
	}

	// Verify realpath confinement: any symlink (leaf or ancestor) escaping
	// canonRoot fails closed immediately.
	if resolved, err := filepath.EvalSymlinks(joined); err == nil {
		if !isWithinRoot(canonRoot, resolved) {
			return "", false
		}
		return joined, true
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false
	}

	// Path or its symlink target does not exist: check nearest existing ancestor
	// and any dangling leaf symlink target so symlink escapes still fail closed.
	if linfo, lerr := os.Lstat(joined); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
		linkTarget, rerr := os.Readlink(joined)
		if rerr != nil {
			return "", false
		}
		parentCanon, perr := filepath.EvalSymlinks(filepath.Dir(joined))
		if perr != nil || !isWithinRoot(canonRoot, parentCanon) {
			return "", false
		}
		var dest string
		if filepath.IsAbs(linkTarget) {
			dest = filepath.Clean(linkTarget)
		} else {
			dest = filepath.Clean(filepath.Join(parentCanon, linkTarget))
		}
		if !isWithinRoot(canonRoot, dest) {
			return "", false
		}
		return joined, true
	}

	anc := filepath.Dir(joined)
	for {
		if resolved, err := filepath.EvalSymlinks(anc); err == nil {
			if !isWithinRoot(canonRoot, resolved) {
				return "", false
			}
			return joined, true
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", false
		}
		parent := filepath.Dir(anc)
		if parent == anc {
			return "", false
		}
		anc = parent
	}
}

func dedupeSorted(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		norm := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(s), "./"))
		if norm == "." {
			norm = ""
		}
		if _, ok := seen[norm]; !ok {
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
	}
	sort.Strings(out)
	return out
}

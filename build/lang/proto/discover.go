package proto

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang/langutil"
)

// --- Protobuf (buf.yaml / buf.work.yaml / buf.lock) ---

func isAncestorDir(anc, rel string) bool {
	if anc == rel {
		return false
	}
	if anc == "" {
		return rel != ""
	}
	return strings.HasPrefix(rel, anc+"/")
}

func isBufConfig(name string) bool {
	return name == "buf.yaml" || name == "buf.work.yaml" || name == "buf.lock"
}

func collectBufTreeInputs(workspaceRoot, dirAbs string) (inputs []string, hasProto bool) {
	_ = filepath.WalkDir(dirAbs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != dirAbs && langutil.ShouldSkipWalkDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		isProto := strings.EqualFold(filepath.Ext(name), ".proto")
		if !isProto && !isBufConfig(name) {
			return nil
		}
		if isProto {
			hasProto = true
		}
		if rel, relErr := filepath.Rel(workspaceRoot, p); relErr == nil {
			inputs = append(inputs, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(inputs)
	return inputs, hasProto
}

func discoverProtoTargets(workspaceRoot, account string, env map[string]string, g *graph.Graph) error {
	bufRootDirs := make(map[string]string) // relDir -> absDir

	_ = filepath.WalkDir(workspaceRoot, func(absPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if langutil.ShouldSkipWalkDir(d.Name()) || d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "buf.yaml" && d.Name() != "buf.work.yaml" {
			return nil
		}
		dirAbs := filepath.Dir(absPath)
		relDir, err := filepath.Rel(workspaceRoot, dirAbs)
		if err != nil {
			return nil
		}
		bufRootDirs[langutil.CleanRel(relDir)] = dirAbs
		return nil
	})

	if len(bufRootDirs) == 0 {
		return nil
	}

	// Keep top-level Buf roots so nested buf.yaml files under a root buf.yaml or
	// buf.work.yaml are included in the enclosing workspace target's Inputs.
	dirs := make([]string, 0, len(bufRootDirs))
	for d := range bufRootDirs {
		dirs = append(dirs, d)
	}
	sort.Slice(dirs, func(i, j int) bool {
		di := strings.Count(dirs[i], "/")
		dj := strings.Count(dirs[j], "/")
		if dirs[i] == "" {
			di = -1
		}
		if dirs[j] == "" {
			dj = -1
		}
		if di != dj {
			return di < dj
		}
		return dirs[i] < dirs[j]
	})

	var topRoots []string
	for _, d := range dirs {
		nested := false
		for _, anc := range topRoots {
			if isAncestorDir(anc, d) {
				nested = true
				break
			}
		}
		if !nested {
			topRoots = append(topRoots, d)
		}
	}

	bufVer := langutil.DetectToolVersionInEnv(env, "buf", "buf", "--version")

	for _, relDir := range topRoots {
		dirAbs := bufRootDirs[relDir]
		inputs, hasProto := collectBufTreeInputs(workspaceRoot, dirAbs)
		if !hasProto {
			continue
		}
		// Include root buf.lock if present alongside root config.
		if relDir == "" {
			if fi, err := os.Stat(filepath.Join(workspaceRoot, "buf.lock")); err == nil && !fi.IsDir() {
				found := false
				for _, in := range inputs {
					if in == "buf.lock" {
						found = true
						break
					}
				}
				if !found {
					inputs = append(inputs, "buf.lock")
					sort.Strings(inputs)
				}
			}
		}
		addrDir := relDir
		if addrDir == "" {
			addrDir = "proto"
		}
		_ = g.AddTarget(&graph.Target{
			Address:           (graph.Address{Account: account, Dir: addrDir, Name: "proto-lint"}).Canonical(),
			Language:          "proto",
			Kind:              graph.KindLint,
			Dir:               relDir,
			ModuleDir:         relDir,
			Command:           []string{"buf", "lint", "--error-format=json"},
			Inputs:            inputs,
			Toolchain:         bufVer,
			Platform:          "any",
			CacheMode:         graph.CacheStrict,
			DiagnosticsFormat: "buf-json",
		})
	}
	return nil
}

package automationspec

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/checks"
	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/contracts/model"
)

// FolderProblem describes a parse, validation, or duplicate-ID problem found
// while loading a folder's automation and workflow definitions.
type FolderProblem struct {
	Folder  string
	File    string
	Name    string
	Message string
}

// LoadedFolder holds the merged, deterministic result of loading every
// automation/workflow source in a single folder:
//  1. <folder>/.gitslice/config.yaml
//  2. <folder>/.gitslice/automations/*.{yaml,yml}
//  3. <folder>/.gitslice/workflows/*.{yaml,yml}
//
// Duplicate local IDs across any of those sources are disabled (removed from
// File.Automations) and recorded as actionable FolderProblems.
type LoadedFolder struct {
	Folder        string
	File          *File
	SourceFile    string
	FileByName    map[string]string
	Problems      []FolderProblem
	Found         bool
	HasDockerfile bool
}

// LoadFolder reads and merges all automation and workflow definitions in folder
// from tree at rootTreeID. When account is empty and folder is canonical
// ("/<account>" or "/<account>/..."), account is inferred from folder's first
// segment. notFoundErr optionally specifies an implementation-specific not-found
// sentinel in addition to automationspec.ErrNotFound.
func LoadFolder(ctx context.Context, tree TreeReader, rootTreeID, account, folder string, notFoundErr error) (*LoadedFolder, error) {
	folder = strings.TrimRight(strings.TrimSpace(folder), "/")
	account = strings.Trim(strings.TrimSpace(account), "/")
	if account == "" && strings.HasPrefix(folder, "/") {
		trimmed := strings.TrimPrefix(folder, "/")
		if seg, _, _ := strings.Cut(trimmed, "/"); seg != "" {
			account = seg
		}
	}

	isNotFound := func(err error) bool {
		if err == nil {
			return false
		}
		if errors.Is(err, ErrNotFound) {
			return true
		}
		if notFoundErr != nil && errors.Is(err, notFoundErr) {
			return true
		}
		return false
	}

	res := &LoadedFolder{
		Folder:     folder,
		FileByName: map[string]string{},
	}

	merged := &File{
		Version:     1,
		Automations: map[string]Automation{},
	}
	seenFile := map[string]string{}
	disabled := map[string]bool{}
	hasAnyParsed := false

	addDefinitions := func(sourcePath string, parsed *File) {
		if parsed == nil {
			return
		}
		hasAnyParsed = true
		names := make([]string, 0, len(parsed.Automations))
		for name := range parsed.Automations {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if prevFile, dup := seenFile[name]; dup {
				if !disabled[name] {
					delete(merged.Automations, name)
					delete(res.FileByName, name)
					disabled[name] = true
				}
				res.Problems = append(res.Problems, FolderProblem{
					Folder:  folder,
					File:    sourcePath,
					Name:    name,
					Message: fmt.Sprintf("automation %s: duplicate definition in %s and %s; disabled until resolved", name, prevFile, sourcePath),
				})
				continue
			}
			seenFile[name] = sourcePath
			merged.Automations[name] = parsed.Automations[name]
			res.FileByName[name] = sourcePath
		}
	}

	// 1. Unified .gitslice/config.yaml
	var configBase *File
	unifiedFile := folder + "/" + gitslicecfg.UnifiedConfigPath
	unifiedData, uerr := tree.ReadFile(ctx, rootTreeID, unifiedFile)
	if uerr == nil {
		uParsed, uProblems, present, perr := ParseConfigPartial(unifiedData)
		if perr != nil {
			res.Found = true
			res.SourceFile = unifiedFile
			res.Problems = append(res.Problems, FolderProblem{
				Folder:  folder,
				File:    unifiedFile,
				Message: perr.Error(),
			})
		} else if present {
			res.Found = true
			res.SourceFile = unifiedFile
			configBase = uParsed
			if uParsed != nil {
				merged.Defaults = uParsed.Defaults
				if len(uParsed.Services) > 0 {
					merged.Services = make(map[string]checks.Service, len(uParsed.Services))
					for k, v := range uParsed.Services {
						merged.Services[k] = v
					}
				}
				addDefinitions(unifiedFile, uParsed)
			}
			for _, p := range uProblems {
				if p.Name != "" && strings.Contains(p.Message, "duplicates") {
					seenFile[p.Name] = unifiedFile
					disabled[p.Name] = true
				}
				res.Problems = append(res.Problems, FolderProblem{
					Folder:  folder,
					File:    unifiedFile,
					Name:    p.Name,
					Message: p.Message,
				})
			}
		}
	} else if !isNotFound(uerr) {
		return nil, fmt.Errorf("read %s: %w", unifiedFile, uerr)
	}

	// 2. Legacy split .gitslice/automations/*.{yaml,yml} (inherits configBase defaults/services)
	// 3. Standalone .gitslice/workflows/*.{yaml,yml} (self-contained: no configBase inheritance)
	if lister, ok := tree.(DirLister); ok {
		splitDir := folder + "/" + gitslicecfg.AutomationsSplitDir
		splitEntries, listErr := lister.ListDir(ctx, rootTreeID, splitDir)
		if listErr != nil && !isNotFound(listErr) {
			return nil, fmt.Errorf("list %s: %w", splitDir, listErr)
		}
		if len(splitEntries) > 0 {
			sort.Strings(splitEntries)
			for _, p := range splitEntries {
				if !gitslicecfg.IsAutomationSplitPath(p) {
					continue
				}
				splitData, serr := tree.ReadFile(ctx, rootTreeID, p)
				if isNotFound(serr) {
					continue
				}
				if serr != nil {
					return nil, fmt.Errorf("read %s: %w", p, serr)
				}
				res.Found = true
				if res.SourceFile == "" {
					res.SourceFile = p
				}
				splitParsed, splitProblems, perr := ParseSplitPartialWithBase(gitslicecfg.AutomationSplitName(p), splitData, configBase)
				if perr != nil {
					res.Problems = append(res.Problems, FolderProblem{
						Folder:  folder,
						File:    p,
						Message: perr.Error(),
					})
					continue
				}
				for _, sp := range splitProblems {
					if sp.Name != "" && strings.Contains(sp.Message, "duplicates") {
						seenFile[sp.Name] = p
						disabled[sp.Name] = true
					}
					res.Problems = append(res.Problems, FolderProblem{
						Folder:  folder,
						File:    p,
						Name:    sp.Name,
						Message: sp.Message,
					})
				}
				addDefinitions(p, splitParsed)
			}
		}

		wfDir := folder + "/" + gitslicecfg.WorkflowsDir
		wfEntries, wfListErr := lister.ListDir(ctx, rootTreeID, wfDir)
		if wfListErr != nil && !isNotFound(wfListErr) {
			return nil, fmt.Errorf("list %s: %w", wfDir, wfListErr)
		}
		if len(wfEntries) > 0 {
			sort.Strings(wfEntries)
			for _, p := range wfEntries {
				if !gitslicecfg.IsWorkflowPath(p) {
					continue
				}
				wfData, werr := tree.ReadFile(ctx, rootTreeID, p)
				if isNotFound(werr) {
					continue
				}
				if werr != nil {
					return nil, fmt.Errorf("read %s: %w", p, werr)
				}
				res.Found = true
				if res.SourceFile == "" {
					res.SourceFile = p
				}
				wfName := gitslicecfg.WorkflowName(p)
				wfParsed, wfProblems, perr := ParseWorkflowPartial(wfName, wfData)
				if perr != nil {
					res.Problems = append(res.Problems, FolderProblem{
						Folder:  folder,
						File:    p,
						Name:    wfName,
						Message: perr.Error(),
					})
					continue
				}
				for _, wp := range wfProblems {
					res.Problems = append(res.Problems, FolderProblem{
						Folder:  folder,
						File:    p,
						Name:    wp.Name,
						Message: wp.Message,
					})
				}
				addDefinitions(p, wfParsed)
			}
		}
	}

	// 4. Enforce canonical length limits and same-account slice metadata validation.
	if hasAnyParsed && len(merged.Automations) > 0 {
		root := ""
		if account != "" {
			root = "/" + account
		}
		names := make([]string, 0, len(merged.Automations))
		for name := range merged.Automations {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			auto := merged.Automations[name]
			cfgFile := res.FileByName[name]
			if cfgFile == "" {
				cfgFile = res.SourceFile
			}
			if len(folder) > MaxFolderLen {
				delete(merged.Automations, name)
				delete(res.FileByName, name)
				res.Problems = append(res.Problems, FolderProblem{
					Folder:  folder,
					File:    cfgFile,
					Name:    name,
					Message: fmt.Sprintf("automation %s: folder path exceeds %d bytes", name, MaxFolderLen),
				})
				continue
			}
			if root != "" {
				if id := AutomationID(root, folder, name); len(id) > MaxAutomationIDLen {
					delete(merged.Automations, name)
					delete(res.FileByName, name)
					res.Problems = append(res.Problems, FolderProblem{
						Folder:  folder,
						File:    cfgFile,
						Name:    name,
						Message: fmt.Sprintf("automation %s: canonical ID %q exceeds %d bytes", name, id, MaxAutomationIDLen),
					})
					continue
				}
			}
			if account != "" && auto.Slice != "" {
				sliceAcct, _, ok := model.SplitSliceHandle(auto.Slice)
				if !ok || !strings.EqualFold(sliceAcct, account) {
					delete(merged.Automations, name)
					delete(res.FileByName, name)
					res.Problems = append(res.Problems, FolderProblem{
						Folder:  folder,
						File:    cfgFile,
						Name:    name,
						Message: fmt.Sprintf("automation %s: slice %q must belong to account %q", name, auto.Slice, account),
					})
					continue
				}
			}
		}
	}

	if hasAnyParsed {
		res.File = merged
		if len(merged.Automations) > 0 {
			_, dfErr := tree.ReadFile(ctx, rootTreeID, folder+"/"+DockerfileName)
			res.HasDockerfile = dfErr == nil
		}
	}
	return res, nil
}

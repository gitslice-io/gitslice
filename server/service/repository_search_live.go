package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/sync/errgroup"

	"gitslice.io/gitslice/contracts/codesearch"
	"gitslice.io/gitslice/contracts/fileschema"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

const (
	searchCodeLiveScanMaxFiles = 400
	searchCodeLiveScanMaxDirs  = 512
	searchCodeLiveScanMaxBytes = 512 << 10
	searchCodeLiveScanConc     = 16
)

func (s *RepositoryService) searchCodeLiveScan(
	ctx context.Context,
	commitID string,
	prefixes []string,
	pathFilter func(string) bool,
	query string,
	re *regexp.Regexp,
	caseSensitive bool,
	includeIgnored bool,
	maxResults int,
	fmPreds []fileschema.FrontmatterPredicate,
) ([]*corev1.SearchCodeMatch, bool, error) {
	rootTreeID, err := s.Repository.RootTreeForCommit(ctx, commitID)
	if err != nil {
		return nil, false, grpcError(err)
	}

	var (
		candidates []storage.TreeEntry
		seenFiles  = make(map[string]struct{})
		dirsLeft   = searchCodeLiveScanMaxDirs
		truncated  = false
	)

	var walk func(dir string) error
	walk = func(dir string) error {
		if len(candidates) >= searchCodeLiveScanMaxFiles || dirsLeft <= 0 {
			truncated = true
			return nil
		}
		dirsLeft--
		entries, err := s.Repository.ListDirectoryAtTree(ctx, rootTreeID, dir)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return nil
			}
			return grpcError(err)
		}
		for _, entry := range entries {
			ep := cleanSearchRepoPath(entry.Path)
			if ep == "" {
				continue
			}
			if entry.Kind == "directory" {
				if !includeIgnored && codesearch.IsDefaultIgnoredDir(entry.Name) {
					continue
				}
				if err := walk(ep); err != nil {
					return err
				}
				if truncated {
					return nil
				}
				continue
			}
			if entry.Kind != "file" {
				continue
			}
			if _, dup := seenFiles[ep]; dup {
				continue
			}
			if entry.Size <= 0 || entry.Size > searchCodeLiveScanMaxBytes {
				continue
			}
			if !pathFilter(ep) {
				continue
			}
			if len(candidates) >= searchCodeLiveScanMaxFiles {
				truncated = true
				return nil
			}
			seenFiles[ep] = struct{}{}
			entry.Path = ep
			candidates = append(candidates, entry)
		}
		return nil
	}

	for _, prefix := range prefixes {
		entry, err := s.Repository.GetEntryAtTree(ctx, rootTreeID, prefix)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			return nil, false, grpcError(err)
		}
		if entry.Kind == "file" {
			ep := cleanSearchRepoPath(entry.Path)
			if _, dup := seenFiles[ep]; !dup && entry.Size > 0 && entry.Size <= searchCodeLiveScanMaxBytes && pathFilter(ep) {
				seenFiles[ep] = struct{}{}
				entry.Path = ep
				candidates = append(candidates, *entry)
			}
			continue
		}
		if err := walk(prefix); err != nil {
			return nil, false, err
		}
		if truncated {
			break
		}
	}

	if len(candidates) == 0 {
		return nil, truncated, nil
	}

	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].Path < candidates[j].Path
	})

	perFile := make([][]*corev1.SearchCodeMatch, len(candidates))
	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(searchCodeLiveScanConc)
	for i, cand := range candidates {
		group.Go(func() error {
			rc, err := s.ObjectStore.Get(gctx, objectstore.BlobKey(cand.ContentHash), 0, 0)
			if err != nil {
				if errors.Is(err, storage.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return grpcError(err)
			}
			data, readErr := io.ReadAll(io.LimitReader(rc, searchCodeLiveScanMaxBytes+1))
			_ = rc.Close()
			if readErr != nil {
				return grpcError(readErr)
			}
			if len(data) == 0 || len(data) > searchCodeLiveScanMaxBytes {
				return nil
			}
			probe := data
			if len(probe) > 8192 {
				probe = probe[:8192]
			}
			if bytes.IndexByte(probe, 0) >= 0 {
				return nil
			}
			if len(fmPreds) > 0 {
				if _, ok := fileschema.MatchesFrontmatter(data, fmPreds); !ok {
					return nil
				}
				if query == "" {
					perFile[i] = []*corev1.SearchCodeMatch{firstFrontmatterMatch(cand.Path, string(data))}
					return nil
				}
			}
			perFile[i] = scanLinesForSearchMatches(cand.Path, string(data), query, re, caseSensitive, searchCodeMaxMatchesPerFile)
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, false, err
	}

	var matches []*corev1.SearchCodeMatch
	for _, fm := range perFile {
		for _, m := range fm {
			if len(matches) >= maxResults {
				truncated = true
				return matches, truncated, nil
			}
			matches = append(matches, m)
		}
	}
	return matches, truncated, nil
}

func isMarkdownSearchPath(repoPath string) bool {
	ext := strings.ToLower(path.Ext(repoPath))
	return ext == ".md" || ext == ".markdown" || ext == ".mdx"
}

func firstFrontmatterMatch(filePath, content string) *corev1.SearchCodeMatch {
	lines := strings.Split(content, "\n")
	for idx, raw := range lines {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || line == "---" {
			continue
		}
		return &corev1.SearchCodeMatch{
			Path:   filePath,
			Line:   int32(idx + 1),
			Column: 1,
			Text:   trimSearchSnippet(line, searchCodeMaxSnippetRunes),
		}
	}
	return &corev1.SearchCodeMatch{
		Path:   filePath,
		Line:   1,
		Column: 1,
		Text:   "---",
	}
}

func scanLinesForSearchMatches(filePath, content, query string, re *regexp.Regexp, caseSensitive bool, maxPerFile int) []*corev1.SearchCodeMatch {
	var out []*corev1.SearchCodeMatch
	lineNo := 0
	for len(content) > 0 {
		lineNo++
		var line string
		if idx := strings.IndexByte(content, '\n'); idx >= 0 {
			line = content[:idx]
			content = content[idx+1:]
		} else {
			line = content
			content = ""
		}
		line = strings.TrimSuffix(line, "\r")
		col := -1
		if re != nil {
			if loc := re.FindStringIndex(line); loc != nil {
				col = loc[0] + 1
			}
		} else if caseSensitive {
			if idx := strings.Index(line, query); idx >= 0 {
				col = idx + 1
			}
		}
		if col > 0 {
			out = append(out, &corev1.SearchCodeMatch{
				Path:   filePath,
				Line:   int32(lineNo),
				Column: int32(col),
				Text:   trimSearchSnippet(line, searchCodeMaxSnippetRunes),
			})
			if maxPerFile > 0 && len(out) >= maxPerFile {
				break
			}
		}
	}
	return out
}

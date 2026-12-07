// Package blame computes per-line commit attribution for files by walking
// version history, following file moves, consulting optional blame snapshots,
// and carrying line ownership forward across Myers line diffs.
package blame

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"gitslice.io/gitslice/core/diffutil"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/paths"
)

const (
	// DefaultMaxCommits bounds how many commits a single blame walk inspects.
	DefaultMaxCommits = 500
	// DefaultMaxBytes bounds the largest file size eligible for line blame.
	DefaultMaxBytes = 4 << 20
	// maxMatchEdits bounds Myers line-matching effort on huge diffs.
	maxMatchEdits = 4096
)

var (
	// ErrNotFound reports that the requested file does not exist at the commit.
	ErrNotFound = errors.New("file not found")
	// ErrTooLarge reports that the file exceeds MaxBytes and cannot be blamed.
	ErrTooLarge = errors.New("file too large to blame")
	// ErrBinary reports that the file contains NUL bytes and cannot be blamed.
	ErrBinary = errors.New("binary file")
)

// CommitInfo holds the commit metadata returned in a blame result.
type CommitInfo struct {
	ID        string
	Author    string
	Message   string
	CreatedAt int64
}

// FileVersion describes a file's content at a specific commit.
type FileVersion struct {
	Path        string
	ContentHash string
	Size        int64
}

// HistoryStep represents one commit in the reverse-chronological history of a
// file, optionally recording a rename from PreviousPath to Path.
type HistoryStep struct {
	Commit       CommitInfo
	Path         string
	PreviousPath string
	ContentHash  string
	Size         int64
}

// Range attributes a contiguous run of 1-based lines to one commit.
type Range struct {
	StartLine int
	LineCount int
	CommitID  string
}

// Snapshot stores precomputed blame ranges for a (commit, path) pair.
type Snapshot struct {
	CommitID    string
	Path        string
	ContentHash string
	LineCount   int
	Truncated   bool
	Ranges      []Range
}

// Result is the line-level attribution output for a file at a commit.
type Result struct {
	CommitID  string
	Path      string
	LineCount int
	Truncated bool
	Ranges    []Range
	Commits   map[string]CommitInfo
}

// HistoryReader provides the minimal version-history lookup needed by Engine.
type HistoryReader interface {
	// ResolveFile returns the file metadata at commitID and path.
	ResolveFile(ctx context.Context, commitID, path string) (FileVersion, error)
	// WalkFileHistory returns commits that touched path (newest first, up to
	// limit), following renames when PreviousPath is recorded.
	WalkFileHistory(ctx context.Context, startCommitID, path string, limit int) ([]HistoryStep, bool, error)
	// GetCommits loads metadata for the referenced commit IDs.
	GetCommits(ctx context.Context, ids []string) (map[string]CommitInfo, error)
}

// SnapshotStore optionally caches computed blame snapshots by (commitID, path).
type SnapshotStore interface {
	GetBlameSnapshot(ctx context.Context, commitID, path string) (*Snapshot, error)
	PutBlameSnapshot(ctx context.Context, snap Snapshot) error
}

// Engine executes blame walks against any HistoryReader and objectstore.Store.
type Engine struct {
	History    HistoryReader
	Objects    objectstore.Store
	Snapshots  SnapshotStore
	MaxCommits int
	MaxBytes   int64
}

// Blame computes line-level attribution for rawPath at commitID.
func (e *Engine) Blame(ctx context.Context, commitID, rawPath string) (*Result, error) {
	if e == nil || e.History == nil || e.Objects == nil {
		return nil, fmt.Errorf("blame engine requires history reader and object store")
	}
	p, err := paths.CanonicalPrefix(rawPath)
	if err != nil {
		return nil, err
	}
	maxCommits := e.MaxCommits
	if maxCommits <= 0 {
		maxCommits = DefaultMaxCommits
	}
	maxBytes := e.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}

	headFile, err := e.History.ResolveFile(ctx, commitID, p)
	if err != nil {
		return nil, err
	}
	if headFile.Size > maxBytes {
		return nil, ErrTooLarge
	}

	if e.Snapshots != nil {
		if snap, err := e.Snapshots.GetBlameSnapshot(ctx, commitID, p); err == nil && snap != nil && snap.ContentHash == headFile.ContentHash {
			commits, err := e.loadCommitsForRanges(ctx, snap.Ranges)
			if err != nil {
				return nil, err
			}
			return &Result{
				CommitID:  commitID,
				Path:      p,
				LineCount: snap.LineCount,
				Truncated: snap.Truncated,
				Ranges:    cloneRanges(snap.Ranges),
				Commits:   commits,
			}, nil
		}
	}

	headBytes, err := e.readBlob(ctx, headFile.ContentHash, maxBytes)
	if err != nil {
		return nil, err
	}
	if IsBinary(headBytes) {
		return nil, ErrBinary
	}
	headLines := SplitLines(headBytes)
	if len(headLines) == 0 {
		return &Result{
			CommitID:  commitID,
			Path:      p,
			LineCount: 0,
			Commits:   map[string]CommitInfo{},
		}, nil
	}

	steps, truncated, err := e.History.WalkFileHistory(ctx, commitID, p, maxCommits)
	if err != nil {
		return nil, err
	}
	if len(steps) == 0 {
		commits, err := e.History.GetCommits(ctx, []string{commitID})
		if err != nil {
			return nil, err
		}
		ranges := []Range{{StartLine: 1, LineCount: len(headLines), CommitID: commitID}}
		return &Result{
			CommitID:  commitID,
			Path:      p,
			LineCount: len(headLines),
			Truncated: truncated,
			Ranges:    ranges,
			Commits:   commits,
		}, nil
	}

	// Build oldest-to-newest timeline so ownership carries forward cleanly
	// across diffs (and reuses the newest cached snapshot if available).
	commitMap := make(map[string]CommitInfo, len(steps))
	for _, st := range steps {
		commitMap[st.Commit.ID] = st.Commit
	}

	startIdx := len(steps) - 1
	var owners []string
	var prevLines []string

	if e.Snapshots != nil {
		for i := 0; i < len(steps); i++ {
			snap, err := e.Snapshots.GetBlameSnapshot(ctx, steps[i].Commit.ID, steps[i].Path)
			if err != nil || snap == nil || snap.ContentHash != steps[i].ContentHash {
				continue
			}
			blob, err := e.readBlob(ctx, steps[i].ContentHash, maxBytes)
			if err != nil || IsBinary(blob) {
				continue
			}
			lines := SplitLines(blob)
			if len(lines) != snap.LineCount {
				continue
			}
			owners = ExpandRanges(snap.Ranges, snap.LineCount)
			prevLines = lines
			startIdx = i - 1
			truncated = truncated || snap.Truncated
			break
		}
	}

	for i := startIdx; i >= 0; i-- {
		step := steps[i]
		var curLines []string
		if i == 0 && step.ContentHash == headFile.ContentHash {
			curLines = headLines
		} else {
			if step.Size > maxBytes {
				return nil, ErrTooLarge
			}
			blob, err := e.readBlob(ctx, step.ContentHash, maxBytes)
			if err != nil {
				return nil, err
			}
			if IsBinary(blob) {
				return nil, ErrBinary
			}
			curLines = SplitLines(blob)
		}

		if owners == nil {
			owners = make([]string, len(curLines))
			for j := range owners {
				owners[j] = step.Commit.ID
			}
		} else {
			owners = CarryOwners(prevLines, owners, curLines, step.Commit.ID, maxMatchEdits)
		}
		prevLines = curLines
	}

	// If head content differs from the latest recorded history step (for
	// example when history was truncated), align against headLines.
	if len(prevLines) != len(headLines) || !linesEqual(prevLines, headLines) {
		owners = CarryOwners(prevLines, owners, headLines, commitID, maxMatchEdits)
	}

	ranges := CompressRanges(owners)
	needed := make([]string, 0, len(ranges))
	seen := map[string]bool{}
	for _, rg := range ranges {
		if _, ok := commitMap[rg.CommitID]; !ok && !seen[rg.CommitID] {
			seen[rg.CommitID] = true
			needed = append(needed, rg.CommitID)
		}
	}
	if len(needed) > 0 {
		extra, err := e.History.GetCommits(ctx, needed)
		if err != nil {
			return nil, err
		}
		for id, info := range extra {
			commitMap[id] = info
		}
	}

	// Keep only commits actually referenced by the output ranges.
	usedCommits := make(map[string]CommitInfo, len(ranges))
	for _, rg := range ranges {
		if info, ok := commitMap[rg.CommitID]; ok {
			usedCommits[rg.CommitID] = info
		} else {
			usedCommits[rg.CommitID] = CommitInfo{ID: rg.CommitID}
		}
	}

	if e.Snapshots != nil {
		_ = e.Snapshots.PutBlameSnapshot(ctx, Snapshot{
			CommitID:    commitID,
			Path:        p,
			ContentHash: headFile.ContentHash,
			LineCount:   len(headLines),
			Truncated:   truncated,
			Ranges:      cloneRanges(ranges),
		})
	}

	return &Result{
		CommitID:  commitID,
		Path:      p,
		LineCount: len(headLines),
		Truncated: truncated,
		Ranges:    ranges,
		Commits:   usedCommits,
	}, nil
}

func (e *Engine) loadCommitsForRanges(ctx context.Context, ranges []Range) (map[string]CommitInfo, error) {
	ids := make([]string, 0, len(ranges))
	seen := make(map[string]bool, len(ranges))
	for _, rg := range ranges {
		if !seen[rg.CommitID] {
			seen[rg.CommitID] = true
			ids = append(ids, rg.CommitID)
		}
	}
	return e.History.GetCommits(ctx, ids)
}

func (e *Engine) readBlob(ctx context.Context, contentHash string, maxBytes int64) ([]byte, error) {
	rc, err := e.Objects.Get(ctx, objectstore.BlobKey(contentHash), 0, 0)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, ErrTooLarge
	}
	return data, nil
}

// CarryOwners propagates per-line commit attribution from oldLines to newLines
// using diffutil.MatchLines; unmatched lines are attributed to commitID.
func CarryOwners(oldLines, oldOwners, newLines []string, commitID string, maxEdits int) []string {
	matched := diffutil.MatchLines(oldLines, newLines, maxEdits)
	next := make([]string, len(newLines))
	for i := range newLines {
		if matched != nil && i < len(matched) && matched[i] >= 0 && matched[i] < len(oldOwners) {
			next[i] = oldOwners[matched[i]]
		} else {
			next[i] = commitID
		}
	}
	return next
}

// CompressRanges run-length encodes per-line commit owners into 1-based Ranges.
func CompressRanges(owners []string) []Range {
	if len(owners) == 0 {
		return nil
	}
	out := make([]Range, 0, 8)
	start := 0
	for i := 1; i <= len(owners); i++ {
		if i == len(owners) || owners[i] != owners[start] {
			out = append(out, Range{
				StartLine: start + 1,
				LineCount: i - start,
				CommitID:  owners[start],
			})
			start = i
		}
	}
	return out
}

// ExpandRanges expands 1-based Ranges into a slice of lineCount commit owners.
func ExpandRanges(ranges []Range, lineCount int) []string {
	out := make([]string, lineCount)
	for _, rg := range ranges {
		for offset := 0; offset < rg.LineCount; offset++ {
			idx := rg.StartLine - 1 + offset
			if idx >= 0 && idx < lineCount {
				out[idx] = rg.CommitID
			}
		}
	}
	return out
}

func cloneRanges(in []Range) []Range {
	if len(in) == 0 {
		return nil
	}
	out := make([]Range, len(in))
	copy(out, in)
	return out
}

// IsBinary reports whether data contains a NUL byte in its first 8 KiB.
func IsBinary(data []byte) bool {
	return isBinarySample(data, 8192)
}

// SplitLines splits file data into newline-terminated line strings.
func SplitLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	lines := strings.SplitAfter(string(data), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func linesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

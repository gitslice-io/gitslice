package vfs

import (
	"bytes"
	"context"
	"io"

	"gitslice.io/gitslice/core/diffutil"
	"gitslice.io/gitslice/core/objectstore"
)

const (
	// DefaultMergeMaxBytes bounds the largest file eligible for 3-way text merge.
	DefaultMergeMaxBytes int64 = 4 << 20

	mergeBinarySampleBytes = 8000
)

// FileMergeInput holds the three versions of a file for a 3-way merge.
type FileMergeInput struct {
	Path   string
	Base   []byte
	Ours   []byte
	Theirs []byte
}

// FileMergeOutcome is the result of MergeFile.
type FileMergeOutcome struct {
	Merged         []byte
	Clean          bool
	ConflictClass  string
	ConflictReason string
	Hunks          []diffutil.ConflictHunk
	// KeepOurs instructs callers to preserve their original "ours" version
	// rather than replacing it with Merged (e.g. "ours" policy, binary, or
	// manual/regenerate conflicts).
	KeepOurs bool
}

// MergeHooks lets higher-level callers (such as gitslice-server) plug in
// per-path merge policies (.gitslice/merge.yaml), semantic validation, and
// structured AST/JSON/YAML merge fallbacks without coupling vfs to server
// configuration formats.
type MergeHooks struct {
	// BeforeMerge runs before line merging. When handled is true, MergeFile
	// returns outcome directly without running diffutil.Merge3WithHunks.
	BeforeMerge func(ctx context.Context, path string) (outcome FileMergeOutcome, handled bool, err error)
	// ValidateClean runs after a clean line merge to detect semantic conflicts.
	// Returning ok=false turns the merge into a conflict with reason and
	// conflictContent.
	ValidateClean func(path string, base, ours, theirs, merged []byte) (reason string, conflictContent []byte, ok bool)
	// ResolveConflict runs when line merging produces conflicting hunks.
	// Returning handled=true overrides the default conflict outcome.
	ResolveConflict func(path string, base, ours, theirs []byte, hunks []diffutil.ConflictHunk) (outcome FileMergeOutcome, handled bool)
}

// MergeOptions configures MergeFile.
type MergeOptions struct {
	OursLabel   string
	TheirsLabel string
	MaxBytes    int64
	Hooks       MergeHooks
}

func (o MergeOptions) normalized() MergeOptions {
	if o.OursLabel == "" {
		o.OursLabel = "ours"
	}
	if o.TheirsLabel == "" {
		o.TheirsLabel = "theirs"
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = DefaultMergeMaxBytes
	}
	return o
}

// IsMergeableText reports whether data is within maxBytes and contains no NUL
// bytes in its initial sample window.
func IsMergeableText(data []byte, maxBytes int64) bool {
	if maxBytes <= 0 {
		maxBytes = DefaultMergeMaxBytes
	}
	if int64(len(data)) > maxBytes {
		return false
	}
	sample := data
	if len(sample) > mergeBinarySampleBytes {
		sample = sample[:mergeBinarySampleBytes]
	}
	return bytes.IndexByte(sample, 0) < 0
}

// ReadMergeableText reads a blob from objects if it is non-binary and within
// maxBytes; ok is false for binary, oversized, or missing-hash payloads.
func ReadMergeableText(ctx context.Context, objects objectstore.Store, contentHash string, maxBytes int64) ([]byte, bool, error) {
	if contentHash == "" || objects == nil {
		return nil, false, nil
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMergeMaxBytes
	}
	rc, err := objects.Get(ctx, objectstore.BlobKey(contentHash), 0, 0)
	if err != nil {
		return nil, false, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxBytes+1))
	if err != nil {
		return nil, false, err
	}
	if !IsMergeableText(data, maxBytes) {
		return nil, false, nil
	}
	return data, true, nil
}

// MergeFile executes a 3-way merge of in.Base, in.Ours, and in.Theirs using
// diffutil.Merge3WithHunks plus any optional MergeHooks.
func MergeFile(ctx context.Context, in FileMergeInput, opts MergeOptions) (FileMergeOutcome, error) {
	opts = opts.normalized()
	if opts.Hooks.BeforeMerge != nil {
		if out, handled, err := opts.Hooks.BeforeMerge(ctx, in.Path); err != nil || handled {
			return out, err
		}
	}
	if !IsMergeableText(in.Base, opts.MaxBytes) ||
		!IsMergeableText(in.Ours, opts.MaxBytes) ||
		!IsMergeableText(in.Theirs, opts.MaxBytes) {
		return FileMergeOutcome{
			Clean:          false,
			ConflictClass:  "binary",
			ConflictReason: "binary or oversized file cannot be 3-way merged",
			KeepOurs:       true,
		}, nil
	}

	merged, hunks := diffutil.Merge3WithHunks(in.Base, in.Ours, in.Theirs, opts.OursLabel, opts.TheirsLabel)
	clean := len(hunks) == 0
	var semanticReason string
	if clean && opts.Hooks.ValidateClean != nil {
		if reason, conflictContent, ok := opts.Hooks.ValidateClean(in.Path, in.Base, in.Ours, in.Theirs, merged); !ok {
			clean = false
			semanticReason = reason
			if conflictContent != nil {
				merged = conflictContent
			}
		}
	}
	if !clean && semanticReason == "" && opts.Hooks.ResolveConflict != nil {
		if out, handled := opts.Hooks.ResolveConflict(in.Path, in.Base, in.Ours, in.Theirs, hunks); handled {
			return out, nil
		}
	}
	if !clean {
		reason := semanticReason
		if reason == "" {
			reason = "overlapping line changes"
		}
		return FileMergeOutcome{
			Merged:         merged,
			Clean:          false,
			ConflictClass:  "content",
			ConflictReason: reason,
			Hunks:          hunks,
		}, nil
	}
	return FileMergeOutcome{
		Merged: merged,
		Clean:  true,
	}, nil
}

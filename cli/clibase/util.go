package clibase

import (
	"context"
	"path/filepath"
	"strings"

	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// ShortID truncates a commit or content digest to 12 hex characters.
func ShortID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) <= 12 {
		return id
	}
	return id[:12]
}

// SliceRefLabel formats a SliceRef as "account/slice".
func SliceRefLabel(ref *corev1.SliceRef) string {
	return model.SliceHandle(ref)
}

// FormatDepotPath formats an internal canonical repository path ("/account/path")
// as a user-facing depot path ("//account/path").
func FormatDepotPath(p string) string {
	return model.FormatDepotPath(p)
}

// FormatDepotPaths formats internal canonical repository paths as user-facing
// depot paths ("//account/path").
func FormatDepotPaths(ps []string) []string {
	return model.FormatDepotPaths(ps)
}

// FormatDepotGlob formats an internal canonical glob ("/acme/app/**") as a
// user-facing depot glob ("//acme/app/**").
func FormatDepotGlob(glob string) string {
	return model.FormatDepotGlob(glob)
}

// WithSliceSession opens an authenticated session and resolves sliceRef before invoking fn.
func WithSliceSession(app App, ctx context.Context, slice string, fallbackToWorkspace bool, fn func(s Session, ref *corev1.SliceRef) error) error {
	return app.WithSession(ctx, func(s Session) error {
		ref, err := s.ResolveSliceRef(slice, fallbackToWorkspace)
		if err != nil {
			return err
		}
		return fn(s, ref)
	})
}

func FirstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func ContainsFold(items []string, target string) bool {
	for _, item := range items {
		if strings.EqualFold(item, target) {
			return true
		}
	}
	return false
}

// NonNilStrings returns a non-nil slice so JSON output encodes `[]` instead of `null`.
func NonNilStrings(items []string) []string {
	if items == nil {
		return []string{}
	}
	return items
}

func NormalizeSlug(value, name string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.ReplaceAll(value, "_", "-")
	if value == "" {
		return "", UserError("invalid_slug", name+" is required", "Use lower-case letters, numbers, '-' or '_'.")
	}
	if len(value) > 63 {
		return "", UserError("invalid_slug", name+" must be 63 characters or fewer", "Use a shorter "+name+".")
	}
	if strings.HasPrefix(value, "-") || strings.HasSuffix(value, "-") {
		return "", UserError("invalid_slug", name+" must not start or end with '-'", "Use lower-case letters, numbers, '-' or '_'.")
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			continue
		}
		return "", UserError("invalid_slug", name+" may contain only letters, numbers, '-' or '_'", "Use lower-case letters, numbers, '-' or '_'.")
	}
	return value, nil
}

func ParseSliceRef(value string) (*corev1.SliceRef, error) {
	accountPart, slicePart, ok := model.SplitSliceHandle(value)
	if !ok {
		return nil, UserError("invalid_slice_ref", "slice must be account/slice", "Pass a slice reference such as acme/payment.")
	}
	account, err := NormalizeSlug(accountPart, "account")
	if err != nil {
		return nil, err
	}
	slug, err := NormalizeSlug(slicePart, "slice")
	if err != nil {
		return nil, err
	}
	return &corev1.SliceRef{Account: account, Slice: slug}, nil
}

// WorkspaceRootFrom resolves the enclosing workspace root for dir, mapping
// workspace errors into structured user errors.
func WorkspaceRootFrom(dir string) (string, error) {
	root, err := workspace.FindRoot(dir)
	return root, TranslateWorkspaceError(err)
}

// WorkspaceRelPath maps a canonical global path inside ws to its
// workspace-relative path, mapping workspace errors into structured user errors.
func WorkspaceRelPath(ws workspace.Config, globalPath string) (string, error) {
	rel, err := workspace.RelPath(ws, globalPath)
	if err != nil {
		return "", TranslateWorkspaceError(err)
	}
	return rel, nil
}

// WorkspaceFolder resolves a canonical depot folder path (//acme/x or legacy
// /acme/x) or a directory inside a gitslice workspace rooted relative to cwd
// (supporting both flat and nested workspace layouts).
func WorkspaceFolder(cwd, raw string) (string, error) {
	if strings.HasPrefix(strings.TrimSpace(raw), "/") {
		folder, err := paths.CanonicalPrefix(strings.TrimSpace(raw))
		if err != nil {
			return "", UserError("invalid_argument", err.Error(), "")
		}
		return folder, nil
	}
	dir := cwd
	if raw != "" {
		dir = filepath.Join(dir, raw)
	}
	root, err := workspace.FindRoot(dir)
	if err != nil {
		return "", UserError("path_required", "not in a gitslice workspace", "Pass a canonical folder, such as //acme/services.")
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", UserError("path_required", "cannot tell which folder that is", "Pass a canonical folder, such as //acme/services.")
	}
	var ws workspace.Config
	if readErr := workspace.ReadJSONFile(filepath.Join(root, ".gs", "slice.json"), &ws); readErr == nil && workspace.IsFlat(ws) {
		prefix := workspace.EffectiveRootPrefix(ws)
		if rel == "." {
			return prefix, nil
		}
		folder, err := paths.CanonicalPrefix(prefix + "/" + filepath.ToSlash(rel))
		if err != nil {
			return "", UserError("invalid_argument", err.Error(), "")
		}
		return folder, nil
	}
	if rel == "." {
		return "", UserError("path_required", "cannot tell which folder that is", "Pass a canonical folder, such as //acme/services.")
	}
	folder, err := paths.CanonicalPrefix("/" + filepath.ToSlash(rel))
	if err != nil {
		return "", UserError("invalid_argument", err.Error(), "")
	}
	return folder, nil
}

package worktree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/mountd"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// Error represents a structured user-facing worktree error carrying a stable
// CLI error code and optional remediation hint. It satisfies clibase's
// UserCodedError interface without importing clibase or Cobra.
type Error struct {
	Code    string
	Message string
	Hint    string
}

func (e *Error) Error() string {
	if e.Hint == "" {
		return e.Message
	}
	return e.Message + "\nhint: " + e.Hint
}

// UserError returns the structured code, message, and hint for CLI error formatting.
func (e *Error) UserError() (string, string, string) {
	return e.Code, e.Message, e.Hint
}

// UserError constructs a structured user-facing worktree error.
func UserError(code, message, hint string) error {
	return &Error{Code: code, Message: message, Hint: hint}
}

// IsUserErrorCode reports whether err carries the given structured error code.
func IsUserErrorCode(err error, code string) bool {
	if err == nil {
		return false
	}
	var we *Error
	if errors.As(err, &we) {
		return we.Code == code
	}
	type userCoded interface {
		UserError() (string, string, string)
	}
	var coded userCoded
	if errors.As(err, &coded) {
		c, _, _ := coded.UserError()
		return c == code
	}
	return false
}

// TranslateWorkspaceError maps cli/internal/workspace sentinel and typed errors
// into structured UserErrors preserving CLI error codes and hints.
func TranslateWorkspaceError(err error) error {
	if err == nil {
		return nil
	}
	var reserved *workspace.ReservedPathError
	if errors.As(err, &reserved) {
		return UserError("reserved_path", reserved.Error(), "Choose a path outside .gs.")
	}
	var damaged *workspace.DamagedError
	if errors.As(err, &damaged) {
		return UserError("workspace_damaged", damaged.Error(),
			"Restore .gs/slice.json, or move the files you want to keep out and run gs init <slice|account/slice> in a new empty directory.")
	}
	if errors.Is(err, workspace.ErrNotInWorkspace) {
		return UserError("not_in_workspace", "not in a gitslice workspace", "Run gs init <slice|account/slice>.")
	}
	var outside *workspace.OutsideSliceError
	if errors.As(err, &outside) {
		return UserError("outside_slice", outside.Error(), "Use a path under the workspace's bound slice.")
	}
	return err
}

// EnsureNotReservedGsPath rejects paths targeting the reserved .gs directory.
func EnsureNotReservedGsPath(p string) error {
	return TranslateWorkspaceError(workspace.EnsureNotReservedGsPath(p))
}

// CleanConfinedRelPath validates and cleans a workspace-relative path.
func CleanConfinedRelPath(rel string) (string, error) {
	out, err := workspace.CleanConfinedRelPath(rel)
	return out, TranslateWorkspaceError(err)
}

// EnsureConfinedDir creates a confined directory inside root without traversing symlinks.
func EnsureConfinedDir(root, relDir string) (string, error) {
	out, err := workspace.EnsureConfinedDir(root, relDir)
	return out, TranslateWorkspaceError(err)
}

// WriteConfinedFile writes a file safely inside root using os.OpenRoot confinement.
func WriteConfinedFile(root, rel string, mode uint32, r io.Reader) (string, int64, error) {
	target, n, err := workspace.WriteConfinedFile(root, rel, mode, r)
	return target, n, TranslateWorkspaceError(err)
}

// CloneConfinedFile copy-on-write clones or copies srcPath safely inside root.
func CloneConfinedFile(root, rel string, mode uint32, srcPath string) (string, int64, bool, error) {
	target, n, cloned, err := workspace.CloneConfinedFile(root, rel, mode, srcPath)
	return target, n, cloned, TranslateWorkspaceError(err)
}

// RemoveConfinedFile removes a file safely inside root.
func RemoveConfinedFile(root, rel string) error {
	return TranslateWorkspaceError(workspace.RemoveConfinedFile(root, rel))
}

// ReadConfinedFile reads a file safely inside root.
func ReadConfinedFile(root, rel string) ([]byte, error) {
	data, err := workspace.ReadConfinedFile(root, rel)
	return data, TranslateWorkspaceError(err)
}

// Host supplies runtime callbacks and environment configuration to worktree
// operations so internal/worktree remains decoupled from the root CLI package.
// Zero-value fields fall back to sensible standalone defaults where possible.
type Host struct {
	Dir                  string
	Home                 string
	Stdout               io.Writer
	Stderr               io.Writer
	ExcludePatterns      []string
	AllowConflictMarkers bool

	AuthContext func(ctx context.Context, cfg workspace.UserConfig) context.Context
	Cwd         func() string
	HomeDir     func() (string, error)
	ObjectCache func() (*clientcache.ObjectCache, error)

	ReadUserConfig              func() (workspace.UserConfig, error)
	ReadWorkspaceConfig         func() (workspace.Config, error)
	ReadWorkspaceState          func() (workspace.State, error)
	WriteWorkspaceState         func(workspace.State) error
	ReadBaseSnapshot            func() (workspace.BaseSnapshot, error)
	WriteBaseSnapshot           func(workspace.BaseSnapshot) error
	ReadWorkspaceConflictState  func() (workspace.ConflictState, error)
	WriteWorkspaceConflictState func(workspace.ConflictState) error
	ClearWorkspaceConflictState func() error
	WorkspaceRoot               func() (string, error)

	NewDaemonLayerView func(rec mountd.Record, mountRoot string, manifest *lazyfs.Manifest) LayerView
	ReadMountRecord    func(id string) (mountd.Record, error)
	LoadMountManifest  func(rec mountd.Record) (*lazyfs.Manifest, error)
	LazyWorkspaceID    func(root string) string
	MountGsDir         func(id string) string
	MountStateDir      func(id string) string
	TraceEvent         func(name string, attrs map[string]any)
}

func (h Host) authContext(ctx context.Context, cfg workspace.UserConfig) context.Context {
	if h.AuthContext != nil {
		return h.AuthContext(ctx, cfg)
	}
	return ctx
}

func (h Host) cwd() string {
	if h.Cwd != nil {
		return h.Cwd()
	}
	if h.Dir != "" {
		return h.Dir
	}
	wd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return wd
}

func (h Host) homeDir() (string, error) {
	if h.HomeDir != nil {
		return h.HomeDir()
	}
	if h.Home != "" {
		return h.Home, nil
	}
	return os.UserHomeDir()
}

func (h Host) stdout() io.Writer {
	if h.Stdout != nil {
		return h.Stdout
	}
	return os.Stdout
}

func (h Host) stderr() io.Writer {
	if h.Stderr != nil {
		return h.Stderr
	}
	return os.Stderr
}

func (h Host) objectCache() (*clientcache.ObjectCache, error) {
	if h.ObjectCache != nil {
		return h.ObjectCache()
	}
	home, err := h.homeDir()
	if err != nil {
		return nil, err
	}
	return clientcache.New(filepath.Join(home, ".gitslice", "cache"))
}

func (h Host) workspaceRoot() (string, error) {
	if h.WorkspaceRoot != nil {
		return h.WorkspaceRoot()
	}
	root, err := workspace.FindRoot(h.cwd())
	return root, TranslateWorkspaceError(err)
}

func (h Host) readWorkspaceConfig() (workspace.Config, error) {
	if h.ReadWorkspaceConfig != nil {
		return h.ReadWorkspaceConfig()
	}
	var cfg workspace.Config
	root, err := h.workspaceRoot()
	if err != nil {
		return cfg, err
	}
	if err := workspace.ReadJSONFile(filepath.Join(root, ".gs", "slice.json"), &cfg); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, UserError("not_in_workspace", "not in a gitslice workspace", "Run gs init <slice|account/slice>.")
		}
		return cfg, err
	}
	return cfg, nil
}

func (h Host) readBaseSnapshot() (workspace.BaseSnapshot, error) {
	if h.ReadBaseSnapshot != nil {
		return h.ReadBaseSnapshot()
	}
	root, err := h.workspaceRoot()
	if err != nil {
		return workspace.BaseSnapshot{}, err
	}
	return workspace.ReadBaseSnapshot(root)
}

func (h Host) lazyWorkspaceID(root string) string {
	if h.LazyWorkspaceID != nil {
		return h.LazyWorkspaceID(root)
	}
	return mountd.LazyWorkspaceID(root)
}

// AppendUniqueString appends value to values if it is not already present.
func AppendUniqueString(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

// RemoveStringValue removes all occurrences of value from values in place.
func RemoveStringValue(values []string, value string) []string {
	out := values[:0]
	for _, existing := range values {
		if existing != value {
			out = append(out, existing)
		}
	}
	return out
}

// FirstNonZeroMode returns the first non-zero file mode, defaulting to 0100644.
func FirstNonZeroMode(values ...uint32) uint32 {
	for _, value := range values {
		if value != 0 {
			return value
		}
	}
	return 0o100644
}

// SortFileEdits sorts file edits deterministically by Path, then Op.
func SortFileEdits(edits []*corev1.FileEdit) {
	sort.Slice(edits, func(i, j int) bool {
		if edits[i].Path == edits[j].Path {
			return edits[i].Op < edits[j].Op
		}
		return edits[i].Path < edits[j].Path
	})
}

// CurrentPatchset returns the active patchset of cs, falling back to the last patchset.
func CurrentPatchset(cs *corev1.Changeset) *corev1.Patchset {
	if cs == nil || len(cs.Patchsets) == 0 {
		return nil
	}
	for _, patchset := range cs.Patchsets {
		if patchset.Id == cs.CurrentPatchsetId {
			return patchset
		}
	}
	return cs.Patchsets[len(cs.Patchsets)-1]
}

// SnapshotDigest computes an order-independent digest of base's tracked files.
func SnapshotDigest(base workspace.BaseSnapshot) string {
	var count int
	var sum1, sum2, xor1 uint64
	for p, file := range base.Files {
		count++
		s1, s2 := mountd.MultisetFileHash(p, file.ContentHash, file.Mode)
		sum1 += s1
		sum2 += s2
		xor1 ^= s1
	}
	return fmt.Sprintf("%d:%016x:%016x:%016x", count, sum1, sum2, xor1)
}

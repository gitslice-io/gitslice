package workspace

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

var (
	ErrNotInWorkspace   = errors.New("not in a gitslice workspace")
	ErrWorkspaceDamaged = errors.New("workspace has lost its slice binding")
	ErrReservedPath     = errors.New("path refers to reserved .gs metadata")
	ErrOutsideSlice     = errors.New("path is outside the workspace slice")
)

// DamagedError describes a .gs directory that is missing slice.json.
type DamagedError struct {
	GsDir string
}

func (e *DamagedError) Error() string {
	return fmt.Sprintf("found %s without slice.json, so this workspace has lost its slice binding", e.GsDir)
}

func (e *DamagedError) Unwrap() error { return ErrWorkspaceDamaged }

// ReservedPathError reports an attempt to access reserved .gs metadata.
type ReservedPathError struct {
	Path string
}

func (e *ReservedPathError) Error() string {
	return "path refers to reserved .gs metadata: " + e.Path
}

func (e *ReservedPathError) Unwrap() error { return ErrReservedPath }

// OutsideSliceError reports a path outside the workspace's bound slice.
type OutsideSliceError struct {
	Path string
}

func (e *OutsideSliceError) Error() string {
	return "path is outside the workspace slice: " + e.Path
}

func (e *OutsideSliceError) Unwrap() error { return ErrOutsideSlice }

// UserConfig is the CLI's persisted user configuration (~/.gitslice/config.json).
type UserConfig struct {
	ServerAddr string            `json:"server_addr"`
	Token      string            `json:"token"`
	SubjectID  string            `json:"subject_id"`
	Aliases    map[string]string `json:"aliases,omitempty"`
	// ActiveAccount is the account commands default to (gs account use), when
	// the user still belongs to it; otherwise their personal account.
	ActiveAccount string `json:"active_account,omitempty"`
	// AttachConversation enables automatic best-effort attachment of the scoped
	// coding-agent conversation slice on gs create / gs modify. Nil means the
	// user has not chosen a default yet (distinct from explicitly setting false).
	AttachConversation *bool `json:"attach_conversation,omitempty"`
	// ConversationMode selects the default capture verbosity ("messages" or "full").
	ConversationMode string `json:"conversation_mode,omitempty"`
	// ConversationHarness pins the default coding-agent harness (claude, codex,
	// cursor, opencode, agy) for automatic conversation attachment.
	ConversationHarness string `json:"conversation_harness,omitempty"`
	// LocalCI enables automatic containerized local CI execution and result
	// upload on gs push / gs create / gs modify unless --no-local-ci is passed.
	LocalCI *bool `json:"local_ci,omitempty"`
	// LocalCICPUs overrides the default container CPU limit for local `gs ci`
	// runs (e.g. "4", "8"). Empty uses the host-scaled local default.
	LocalCICPUs string `json:"local_ci_cpus,omitempty"`
	// LocalCIMemory overrides the default container memory limit for local
	// `gs ci` runs (e.g. "8g"). Empty uses the default container limit.
	LocalCIMemory string `json:"local_ci_memory,omitempty"`
	// FeedbackPrompt controls automatic session-friction reflection nudges:
	// "ask" (default), "auto" (agents may file feedback directly), or "off".
	FeedbackPrompt string `json:"feedback_prompt,omitempty"`
}

// AttachConversationEnabled reports whether automatic scoped conversation
// attachment is enabled in user config.
func (c UserConfig) AttachConversationEnabled() bool {
	return c.AttachConversation != nil && *c.AttachConversation
}

// AttachConversationConfigured reports whether the user has explicitly chosen
// a default (either true or false) for attach_conversation.
func (c UserConfig) AttachConversationConfigured() bool {
	return c.AttachConversation != nil
}

// SetAttachConversation records an explicit true or false default for
// attach_conversation in user config.
func (c *UserConfig) SetAttachConversation(enabled bool) {
	v := enabled
	c.AttachConversation = &v
}

// LocalCIEnabled reports whether automatic containerized local CI execution
// and upload is enabled in user config.
func (c UserConfig) LocalCIEnabled() bool {
	return c.LocalCI != nil && *c.LocalCI
}

// SetLocalCI records an explicit true or false default for local_ci in user config.
func (c *UserConfig) SetLocalCI(enabled bool) {
	v := enabled
	c.LocalCI = &v
}

const (
	// LayoutNested is the legacy workspace layout where files live under
	// <root>/<account>/<path>. An empty Layout in persisted .gs/slice.json
	// defaults to LayoutNested so existing checkouts remain readable.
	LayoutNested = ""
	// LayoutFlat places a single-path slice's files directly at the workspace
	// root by stripping RootPrefix (e.g. "/acme/app/main.go" -> "main.go").
	LayoutFlat = "flat"
)

// Config is the slice binding persisted at .gs/slice.json.
type Config struct {
	Account        string   `json:"account"`
	Slice          string   `json:"slice"`
	SliceID        string   `json:"slice_id"`
	DefinitionHash string   `json:"definition_hash"`
	IncludedPaths  []string `json:"included_paths"`
	BaseCommitID   string   `json:"base_commit_id"`
	// Layout selects how canonical slice paths map onto the local working tree
	// ("" = legacy nested, "flat" = single-path slice rooted directly at root).
	Layout string `json:"layout,omitempty"`
	// RootPrefix is the canonical included folder stripped in LayoutFlat mode
	// (e.g. "/acme/app"). Empty for nested or root ("/") slices.
	RootPrefix string `json:"root_prefix,omitempty"`
	// ConversationID links changesets authored in this workspace to an agent
	// conversation (set when an agent daemon hydrates a conversation workspace).
	ConversationID string `json:"conversation_id,omitempty"`
}

// State is the mutable workspace state persisted at .gs/state.json.
type State struct {
	CurrentChangesetID string `json:"current_changeset_id"`
	CurrentPatchsetID  string `json:"current_patchset_id"`
	BaseCommitID       string `json:"base_commit_id"`
	ActiveStackID      string `json:"active_stack_id,omitempty"`
}

// ConflictState is persisted at .gs/conflicts.json while sync/restack conflicts
// remain unresolved.
type ConflictState struct {
	OldBaseCommitID string     `json:"old_base_commit_id"`
	NewBaseCommitID string     `json:"new_base_commit_id"`
	ChangesetID     string     `json:"changeset_id,omitempty"`
	PatchsetID      string     `json:"patchset_id,omitempty"`
	Conflicts       []Conflict `json:"conflicts"`
}

// ConflictHunk describes one unresolved conflict region within a file.
type ConflictHunk struct {
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Base      string `json:"base,omitempty"`
	Ours      string `json:"ours,omitempty"`
	Theirs    string `json:"theirs,omitempty"`
	Symbol    string `json:"symbol,omitempty"`
}

// Conflict describes a single file conflict recorded in ConflictState.
type Conflict struct {
	Path              string         `json:"path"`
	ConflictClass     string         `json:"conflict_class"`
	OldBaseCommitID   string         `json:"old_base_commit_id"`
	NewBaseCommitID   string         `json:"new_base_commit_id"`
	BaseFingerprint   string         `json:"base_fingerprint,omitempty"`
	LocalFingerprint  string         `json:"local_fingerprint,omitempty"`
	RemoteFingerprint string         `json:"remote_fingerprint,omitempty"`
	BaseContentHash   string         `json:"base_content_hash,omitempty"`
	LocalContentHash  string         `json:"local_content_hash,omitempty"`
	RemoteContentHash string         `json:"remote_content_hash,omitempty"`
	Hunks             []ConflictHunk `json:"hunks,omitempty"`
}

// BaseSnapshot is the persisted .gs/base_snapshot.json file table.
type BaseSnapshot struct {
	CommitID string                      `json:"commit_id"`
	Files    map[string]BaseSnapshotFile `json:"files"`
}

// BaseSnapshotFile describes one tracked file in BaseSnapshot.
type BaseSnapshotFile struct {
	Path        string `json:"path"`
	RelPath     string `json:"rel_path"`
	ContentHash string `json:"content_hash"`
	Mode        uint32 `json:"mode"`
	Size        int64  `json:"size"`
}

// FindRoot walks upward from dir to find the enclosing gitslice workspace root.
func FindRoot(dir string) (string, error) {
	for {
		if _, err := os.Stat(filepath.Join(dir, ".gs", "slice.json")); err == nil {
			return dir, nil
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		// A .gs without its slice.json is a workspace that lost its binding.
		// Walking past it would make the next gs init or gs sync start a second
		// workspace inside it.
		if info, err := os.Stat(filepath.Join(dir, ".gs")); err == nil && info.IsDir() {
			return "", &DamagedError{GsDir: filepath.Join(dir, ".gs")}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", ErrNotInWorkspace
		}
		dir = parent
	}
}

func ReadJSONFile(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

func WriteJSONFile(path string, v any, mode fs.FileMode) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return WriteAtomicFile(path, data, mode)
}

func WriteCompactJSONFile(path string, v any, mode fs.FileMode) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return WriteAtomicFile(path, data, mode)
}

func WriteAtomicFile(path string, data []byte, mode fs.FileMode) error {
	dir := filepath.Dir(path)
	dirMode := fs.FileMode(0o755)
	if mode&0o077 == 0 {
		dirMode = 0o700
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, mode); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

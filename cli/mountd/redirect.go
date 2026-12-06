package mountd

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"gitslice.io/gitslice/client/lazyfs"
)

const (
	RedirectTypeAuto    = "auto"
	RedirectTypeBind    = "bind"
	RedirectTypeSymlink = "symlink"
)

const (
	RedirectStateOK          = "ok"
	RedirectStateNotMounted  = "not_mounted"
	RedirectStateMissing     = "missing"
	RedirectStateWrongTarget = "wrong_target"
	RedirectStateConflict    = "conflict"
	RedirectStateError       = "error"
)

var (
	ErrInvalidRedirectPath   = errors.New("invalid redirect path")
	ErrInvalidRedirectType   = errors.New("invalid redirect type")
	ErrInvalidRedirectTarget = errors.New("invalid redirect target")
)

// Redirect describes a build-output or cache path inside a lazy mount
// redirected onto native local disk so heavy write workloads bypass FUSE.
type Redirect struct {
	Path   string `json:"path"`
	Type   string `json:"type"` // "auto", "bind", or "symlink"
	Target string `json:"target,omitempty"`
}

// RedirectStatus reports the live state of a configured redirect.
type RedirectStatus struct {
	Path          string `json:"path"`
	Type          string `json:"type"`
	EffectiveType string `json:"effective_type,omitempty"`
	Target        string `json:"target"`
	State         string `json:"state"`
	Error         string `json:"error,omitempty"`
}

// NormalizeRedirectPath validates and normalizes a mount-relative slash path
// for a redirection. It rejects empty paths, absolute paths, ".", "..",
// reserved ".gs" segments, backslashes, and NUL bytes.
func NormalizeRedirectPath(raw string) (string, error) {
	if raw == "" || strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%w: path is empty", ErrInvalidRedirectPath)
	}
	if strings.ContainsRune(raw, '\x00') || strings.ContainsRune(raw, '\\') {
		return "", fmt.Errorf("%w: %q contains invalid characters", ErrInvalidRedirectPath, raw)
	}
	if strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("%w: %q must be relative to the mount root", ErrInvalidRedirectPath, raw)
	}
	trimmed := strings.TrimRight(raw, "/")
	if trimmed == "" {
		return "", fmt.Errorf("%w: cannot redirect mount root %q", ErrInvalidRedirectPath, raw)
	}
	parts := strings.Split(trimmed, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." || seg == ".gs" {
			return "", fmt.Errorf("%w: %q contains disallowed segment %q", ErrInvalidRedirectPath, raw, seg)
		}
	}
	return strings.Join(parts, "/"), nil
}

// NormalizeRedirectType validates and normalizes a redirect type. Empty maps
// to "auto".
func NormalizeRedirectType(raw string) (string, error) {
	t := strings.ToLower(strings.TrimSpace(raw))
	if t == "" {
		return RedirectTypeAuto, nil
	}
	switch t {
	case RedirectTypeAuto, RedirectTypeBind, RedirectTypeSymlink:
		return t, nil
	default:
		return "", fmt.Errorf("%w: %q (want auto, bind, or symlink)", ErrInvalidRedirectType, raw)
	}
}

// RedirectsDir returns the managed native-disk directory holding default
// redirect targets for workspace id under mountsRoot.
func RedirectsDir(mountsRoot, id string) string {
	return filepath.Join(StateDir(mountsRoot, id), "redirects")
}

// DefaultRedirectTarget returns the deterministic native-disk target directory
// for relPath under ~/.local/share/gitslice/mounts/<id>/redirects/<hash>.
func DefaultRedirectTarget(mountsRoot, id, relPath string) string {
	sum := sha256.Sum256([]byte(relPath))
	return filepath.Join(RedirectsDir(mountsRoot, id), hex.EncodeToString(sum[:8]))
}

// ResolveRedirectTarget returns the native-disk target directory for r.
func ResolveRedirectTarget(mountsRoot, id string, r Redirect) string {
	if t := strings.TrimSpace(r.Target); t != "" {
		return filepath.Clean(t)
	}
	return DefaultRedirectTarget(mountsRoot, id, r.Path)
}

// ValidateRedirect validates and normalizes r against rec.
func ValidateRedirect(rec Record, r Redirect) (Redirect, error) {
	if err := ValidateID(rec.ID); err != nil {
		return Redirect{}, err
	}
	rel, err := NormalizeRedirectPath(r.Path)
	if err != nil {
		return Redirect{}, err
	}
	typ, err := NormalizeRedirectType(r.Type)
	if err != nil {
		return Redirect{}, err
	}
	if rec.MountPath != "" {
		cleanMount := filepath.Clean(rec.MountPath)
		full := filepath.Join(cleanMount, filepath.FromSlash(rel))
		checkRel, err := filepath.Rel(cleanMount, full)
		if err != nil || checkRel == "." || strings.HasPrefix(checkRel, "..") {
			return Redirect{}, fmt.Errorf("%w: %q escapes mount path", ErrInvalidRedirectPath, r.Path)
		}
	}
	target := strings.TrimSpace(r.Target)
	if target != "" {
		if strings.ContainsRune(target, '\x00') {
			return Redirect{}, fmt.Errorf("%w: target contains NUL byte", ErrInvalidRedirectTarget)
		}
		if !filepath.IsAbs(target) {
			return Redirect{}, fmt.Errorf("%w: target %q must be an absolute path", ErrInvalidRedirectTarget, target)
		}
		target = filepath.Clean(target)
		if target == string(filepath.Separator) {
			return Redirect{}, fmt.Errorf("%w: target cannot be filesystem root", ErrInvalidRedirectTarget)
		}
		resolvedTarget, err := resolveExistingAncestorPath(target)
		if err != nil {
			return Redirect{}, fmt.Errorf("%w: cannot resolve target %q: %v", ErrInvalidRedirectTarget, target, err)
		}
		if resolvedTarget == string(filepath.Separator) {
			return Redirect{}, fmt.Errorf("%w: target %q resolves to filesystem root", ErrInvalidRedirectTarget, target)
		}
		if rec.MountPath != "" {
			cleanMount := filepath.Clean(rec.MountPath)
			resolvedMount, err := resolveExistingAncestorPath(cleanMount)
			if err != nil {
				resolvedMount = cleanMount
			}
			for _, pair := range [][2]string{
				{cleanMount, target},
				{resolvedMount, resolvedTarget},
			} {
				if err := checkTargetMountOverlap(pair[0], pair[1], target); err != nil {
					return Redirect{}, err
				}
			}
		}
	}
	return Redirect{Path: rel, Type: typ, Target: target}, nil
}

// resolveExistingAncestorPath resolves symlinks along the deepest existing
// ancestor of p and rejoins any non-existent trailing path segments.
func resolveExistingAncestorPath(p string) (string, error) {
	cur := filepath.Clean(p)
	var tail []string
	for {
		_, err := os.Lstat(cur)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
	resolved, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return "", err
	}
	for i := len(tail) - 1; i >= 0; i-- {
		resolved = filepath.Join(resolved, tail[i])
	}
	return filepath.Clean(resolved), nil
}

func checkTargetMountOverlap(mountPath, targetPath, displayTarget string) error {
	if relToMount, err := filepath.Rel(mountPath, targetPath); err == nil && (relToMount == "." || !strings.HasPrefix(relToMount, "..")) {
		return fmt.Errorf("%w: target %q cannot be inside the mount path %q", ErrInvalidRedirectTarget, displayTarget, mountPath)
	}
	if mountToTarget, err := filepath.Rel(targetPath, mountPath); err == nil && (mountToTarget == "." || !strings.HasPrefix(mountToTarget, "..")) {
		return fmt.Errorf("%w: target %q cannot enclose the mount path %q", ErrInvalidRedirectTarget, displayTarget, mountPath)
	}
	return nil
}

// CheckRedirectOverlap ensures candidate does not nest inside or enclose any
// other configured redirect path. Exact equality (updating an existing entry)
// is allowed.
func CheckRedirectOverlap(existing []Redirect, candidate string) error {
	for _, r := range existing {
		rp := strings.Trim(r.Path, "/")
		if rp == "" || rp == candidate {
			continue
		}
		if strings.HasPrefix(candidate, rp+"/") || strings.HasPrefix(rp, candidate+"/") {
			return fmt.Errorf("%w: %q overlaps existing redirect %q", ErrInvalidRedirectPath, candidate, rp)
		}
	}
	return nil
}

// IsRedirectedPath reports whether globalPath (e.g. "/acme/app/build" or
// "/acme/app/build/out.o") matches or lies beneath any configured redirect.
func IsRedirectedPath(redirects []Redirect, globalPath string) bool {
	if len(redirects) == 0 {
		return false
	}
	rel := strings.TrimPrefix(path.Clean("/"+strings.TrimPrefix(globalPath, "/")), "/")
	if rel == "" {
		return false
	}
	for _, r := range redirects {
		rp := strings.Trim(r.Path, "/")
		if rp == "" {
			continue
		}
		if rel == rp || strings.HasPrefix(rel, rp+"/") {
			return true
		}
	}
	return false
}

// EnsureRedirectTargetDir creates target (mode 0700) if missing and verifies
// it is a real directory rather than a symlink or regular file.
func EnsureRedirectTargetDir(dir string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
		info, err = os.Lstat(dir)
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%w: %q is not a real directory", ErrInvalidRedirectTarget, dir)
	}
	return nil
}

func isManagedRedirectTarget(mountsRoot, id, target string) bool {
	if mountsRoot == "" || !IsValidID(id) || target == "" {
		return false
	}
	base := filepath.Clean(RedirectsDir(mountsRoot, id))
	clean := filepath.Clean(target)
	rel, err := filepath.Rel(base, clean)
	return err == nil && rel != "." && !strings.HasPrefix(rel, "..")
}

// RedirectManager applies, inspects, repairs, and tears down build-output
// redirections for a mounted lazy workspace.
type RedirectManager struct {
	mountsRoot string
	rec        Record
	layer      *lazyfs.FS

	bindSupported   bool
	bindMountFn     func(source, target string) error
	bindUnmountFn   func(target string) error
	isBindMountedFn func(target string) bool

	mu          sync.Mutex
	activeBinds map[string]string // relPath -> mountPoint
}

// NewRedirectManager constructs a RedirectManager for rec and layer using the
// current platform's bind-mount implementation.
func NewRedirectManager(mountsRoot string, rec Record, layer *lazyfs.FS) *RedirectManager {
	return &RedirectManager{
		mountsRoot:      mountsRoot,
		rec:             rec,
		layer:           layer,
		bindSupported:   bindRedirectSupported,
		bindMountFn:     osBindMount,
		bindUnmountFn:   osBindUnmount,
		isBindMountedFn: osIsBindMounted,
		activeBinds:     make(map[string]string),
	}
}

func (m *RedirectManager) setRecord(rec Record) {
	m.mu.Lock()
	m.rec = rec
	m.mu.Unlock()
}

func (m *RedirectManager) mountPointFor(relPath string) string {
	m.mu.Lock()
	mountPath := m.rec.MountPath
	m.mu.Unlock()
	if mountPath == "" {
		return ""
	}
	return filepath.Join(mountPath, filepath.FromSlash(relPath))
}

func (m *RedirectManager) isBindActive(relPath, mountPoint string) bool {
	m.mu.Lock()
	_, tracked := m.activeBinds[relPath]
	m.mu.Unlock()
	if tracked {
		return true
	}
	if mountPoint != "" && m.isBindMountedFn != nil {
		return m.isBindMountedFn(mountPoint)
	}
	return false
}

// Apply applies or repairs redirect r. When invalidate is non-nil, it is invoked
// after layer mutations (and before any bind mount syscall) so the kernel sees
// newly created mountpoints or symlinks.
func (m *RedirectManager) Apply(r Redirect, invalidate func([]string)) RedirectStatus {
	m.mu.Lock()
	rec := m.rec
	m.mu.Unlock()

	norm, err := ValidateRedirect(rec, r)
	if err != nil {
		return RedirectStatus{
			Path:   r.Path,
			Type:   r.Type,
			Target: r.Target,
			State:  RedirectStateError,
			Error:  err.Error(),
		}
	}
	target := ResolveRedirectTarget(m.mountsRoot, rec.ID, norm)
	status := RedirectStatus{
		Path:   norm.Path,
		Type:   norm.Type,
		Target: target,
	}

	if err := EnsureRedirectTargetDir(target); err != nil {
		status.State = RedirectStateError
		status.Error = err.Error()
		return status
	}
	if m.layer == nil {
		status.State = RedirectStateNotMounted
		return status
	}

	if norm.Type == RedirectTypeBind && !m.bindSupported {
		status.State = RedirectStateError
		status.Error = "bind redirects are only supported on Linux (use --type symlink or --type auto)"
		return status
	}

	tryBind := norm.Type == RedirectTypeBind || (norm.Type == RedirectTypeAuto && m.bindSupported)
	if tryBind {
		st, fallback := m.applyBind(rec.ID, norm, target, invalidate)
		if !fallback {
			return st
		}
	}
	return m.applySymlink(rec.ID, norm, target, invalidate)
}

func (m *RedirectManager) applyBind(recID string, r Redirect, target string, invalidate func([]string)) (RedirectStatus, bool) {
	status := RedirectStatus{
		Path:   r.Path,
		Type:   r.Type,
		Target: target,
	}
	mountPoint := m.mountPointFor(r.Path)
	if mountPoint == "" {
		status.State = RedirectStateError
		status.Error = "mount path is empty"
		return status, false
	}
	if m.isBindActive(r.Path, mountPoint) {
		m.mu.Lock()
		m.activeBinds[r.Path] = mountPoint
		m.mu.Unlock()
		status.EffectiveType = RedirectTypeBind
		status.State = RedirectStateOK
		return status, false
	}

	globalPath := "/" + r.Path
	var changed []string
	createdDir := false
	attr, err := m.layer.Stat(globalPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		created, mkErr := mkdirAllLayer(m.layer, globalPath)
		if mkErr != nil {
			status.State = RedirectStateError
			status.Error = mkErr.Error()
			return status, false
		}
		changed = append(changed, created...)
		createdDir = true
	case err != nil:
		status.State = RedirectStateError
		status.Error = err.Error()
		return status, false
	case attr.Kind == lazyfs.KindDir:
		entries, rdErr := m.layer.ReadDir(globalPath)
		if rdErr != nil {
			status.State = RedirectStateError
			status.Error = rdErr.Error()
			return status, false
		}
		if len(entries) > 0 {
			status.State = RedirectStateConflict
			status.Error = fmt.Sprintf("directory %s is not empty; remove or move it before redirecting", r.Path)
			return status, false
		}
	case attr.Kind == lazyfs.KindSymlink:
		existing, rlErr := m.layer.Readlink(globalPath)
		if rlErr != nil {
			status.State = RedirectStateError
			status.Error = rlErr.Error()
			return status, false
		}
		if existing != target && !isManagedRedirectTarget(m.mountsRoot, recID, existing) {
			status.State = RedirectStateConflict
			status.Error = fmt.Sprintf("path %s is already a symlink to %s", r.Path, existing)
			return status, false
		}
		if rmErr := m.layer.Remove(globalPath); rmErr != nil {
			status.State = RedirectStateError
			status.Error = rmErr.Error()
			return status, false
		}
		if mkErr := m.layer.Mkdir(globalPath); mkErr != nil {
			status.State = RedirectStateError
			status.Error = mkErr.Error()
			return status, false
		}
		changed = append(changed, globalPath)
		createdDir = true
	default:
		status.State = RedirectStateConflict
		status.Error = fmt.Sprintf("path %s already exists as a %s; remove or move it before redirecting", r.Path, attr.Kind)
		return status, false
	}

	if len(changed) > 0 && invalidate != nil {
		invalidate(changed)
	}

	if err := m.bindMountFn(target, mountPoint); err != nil {
		if createdDir {
			_ = m.layer.Rmdir(globalPath)
			if invalidate != nil {
				invalidate([]string{globalPath})
			}
		}
		if r.Type == RedirectTypeAuto && isBindPermissionErr(err) {
			return status, true
		}
		status.State = RedirectStateError
		status.Error = fmt.Sprintf("bind mount %s -> %s failed: %v", r.Path, target, err)
		return status, false
	}

	m.mu.Lock()
	m.activeBinds[r.Path] = mountPoint
	m.mu.Unlock()
	status.EffectiveType = RedirectTypeBind
	status.State = RedirectStateOK
	return status, false
}

func (m *RedirectManager) applySymlink(recID string, r Redirect, target string, invalidate func([]string)) RedirectStatus {
	status := RedirectStatus{
		Path:          r.Path,
		Type:          r.Type,
		EffectiveType: RedirectTypeSymlink,
		Target:        target,
	}
	globalPath := "/" + r.Path
	mountPoint := m.mountPointFor(r.Path)

	// If switching from an active bind mount to symlink, unmount the bind first.
	if m.isBindActive(r.Path, mountPoint) {
		if err := m.bindUnmountFn(mountPoint); err != nil {
			status.State = RedirectStateError
			status.Error = fmt.Sprintf("unmount existing bind redirect %s failed: %v", r.Path, err)
			return status
		}
		m.mu.Lock()
		delete(m.activeBinds, r.Path)
		m.mu.Unlock()
	}

	var changed []string
	parent := path.Dir(globalPath)
	if parent != "/" {
		created, err := mkdirAllLayer(m.layer, parent)
		if err != nil {
			status.State = RedirectStateError
			status.Error = err.Error()
			return status
		}
		changed = append(changed, created...)
	}

	attr, err := m.layer.Stat(globalPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// Ready to create symlink.
	case err != nil:
		status.State = RedirectStateError
		status.Error = err.Error()
		return status
	case attr.Kind == lazyfs.KindSymlink:
		existing, rlErr := m.layer.Readlink(globalPath)
		if rlErr != nil {
			status.State = RedirectStateError
			status.Error = rlErr.Error()
			return status
		}
		if existing == target {
			status.State = RedirectStateOK
			return status
		}
		if !isManagedRedirectTarget(m.mountsRoot, recID, existing) {
			status.State = RedirectStateConflict
			status.Error = fmt.Sprintf("path %s is already a symlink to %s", r.Path, existing)
			return status
		}
		if rmErr := m.layer.Remove(globalPath); rmErr != nil {
			status.State = RedirectStateError
			status.Error = rmErr.Error()
			return status
		}
	case attr.Kind == lazyfs.KindDir:
		entries, rdErr := m.layer.ReadDir(globalPath)
		if rdErr != nil {
			status.State = RedirectStateError
			status.Error = rdErr.Error()
			return status
		}
		if len(entries) > 0 {
			status.State = RedirectStateConflict
			status.Error = fmt.Sprintf("directory %s is not empty; remove or move it before redirecting", r.Path)
			return status
		}
		if rmErr := m.layer.Rmdir(globalPath); rmErr != nil {
			status.State = RedirectStateError
			status.Error = rmErr.Error()
			return status
		}
	default:
		status.State = RedirectStateConflict
		status.Error = fmt.Sprintf("path %s already exists as a %s; remove or move it before redirecting", r.Path, attr.Kind)
		return status
	}

	if err := m.layer.Symlink(target, globalPath); err != nil {
		status.State = RedirectStateError
		status.Error = err.Error()
		return status
	}
	changed = append(changed, globalPath)
	if invalidate != nil {
		invalidate(changed)
	}
	status.State = RedirectStateOK
	return status
}

// Remove tears down a configured redirect (unmounting a bind mount or removing
// the redirection symlink in the local layer) and invalidates affected paths.
func (m *RedirectManager) Remove(r Redirect, invalidate func([]string)) error {
	rel, err := NormalizeRedirectPath(r.Path)
	if err != nil {
		return err
	}
	m.mu.Lock()
	rec := m.rec
	m.mu.Unlock()
	target := ResolveRedirectTarget(m.mountsRoot, rec.ID, Redirect{Path: rel, Target: r.Target})
	mountPoint := m.mountPointFor(rel)
	globalPath := "/" + rel
	var changed []string

	if m.isBindActive(rel, mountPoint) {
		if err := m.bindUnmountFn(mountPoint); err != nil {
			return fmt.Errorf("unmount bind redirect %s: %w", rel, err)
		}
		m.mu.Lock()
		delete(m.activeBinds, rel)
		m.mu.Unlock()
		if m.layer != nil {
			if _, inBase := m.layer.Base().Lookup(globalPath); !inBase {
				if entries, rdErr := m.layer.ReadDir(globalPath); rdErr == nil && len(entries) == 0 {
					if rmErr := m.layer.Rmdir(globalPath); rmErr == nil {
						changed = append(changed, globalPath)
					}
				}
			}
		}
		if len(changed) > 0 && invalidate != nil {
			invalidate(changed)
		}
		return nil
	}

	if m.layer == nil {
		return nil
	}
	attr, statErr := m.layer.Stat(globalPath)
	if errors.Is(statErr, fs.ErrNotExist) {
		return nil
	}
	if statErr != nil {
		return statErr
	}
	if attr.Kind == lazyfs.KindSymlink {
		existing, rlErr := m.layer.Readlink(globalPath)
		if rlErr == nil && (existing == target || isManagedRedirectTarget(m.mountsRoot, rec.ID, existing)) {
			if rmErr := m.layer.Remove(globalPath); rmErr != nil {
				return rmErr
			}
			changed = append(changed, globalPath)
		}
	}
	if len(changed) > 0 && invalidate != nil {
		invalidate(changed)
	}
	return nil
}

// Inspect returns the current live status of redirect r without modifying state.
func (m *RedirectManager) Inspect(r Redirect, mounted bool) RedirectStatus {
	m.mu.Lock()
	rec := m.rec
	m.mu.Unlock()

	target := ResolveRedirectTarget(m.mountsRoot, rec.ID, r)
	status := RedirectStatus{
		Path:   r.Path,
		Type:   r.Type,
		Target: target,
	}
	if !mounted || m.layer == nil {
		status.State = RedirectStateNotMounted
		return status
	}
	mountPoint := m.mountPointFor(r.Path)
	if m.isBindActive(r.Path, mountPoint) {
		status.EffectiveType = RedirectTypeBind
		status.State = RedirectStateOK
		return status
	}
	globalPath := "/" + r.Path
	attr, err := m.layer.Stat(globalPath)
	if errors.Is(err, fs.ErrNotExist) {
		status.State = RedirectStateMissing
		return status
	}
	if err != nil {
		status.State = RedirectStateError
		status.Error = err.Error()
		return status
	}
	if attr.Kind == lazyfs.KindSymlink {
		existing, rlErr := m.layer.Readlink(globalPath)
		if rlErr != nil {
			status.State = RedirectStateError
			status.Error = rlErr.Error()
			return status
		}
		status.EffectiveType = RedirectTypeSymlink
		if existing == target {
			status.State = RedirectStateOK
		} else {
			status.State = RedirectStateWrongTarget
			status.Error = fmt.Sprintf("symlink points to %s instead of %s", existing, target)
		}
		return status
	}
	if r.Type == RedirectTypeBind && attr.Kind == lazyfs.KindDir {
		status.State = RedirectStateMissing
		status.Error = "bind mount is not active"
		return status
	}
	status.State = RedirectStateConflict
	status.Error = fmt.Sprintf("path exists as %s", attr.Kind)
	return status
}

// TeardownBindMounts unmounts all active bind redirects in reverse path-depth
// order (deepest first) so the parent FUSE mount can unmount cleanly.
func (m *RedirectManager) TeardownBindMounts() []error {
	m.mu.Lock()
	rec := m.rec
	targets := make(map[string]string, len(m.activeBinds)+len(rec.Redirects))
	for rel, mp := range m.activeBinds {
		targets[rel] = mp
	}
	for _, r := range rec.Redirects {
		if _, exists := targets[r.Path]; !exists && rec.MountPath != "" {
			if rel, err := NormalizeRedirectPath(r.Path); err == nil {
				mp := filepath.Join(rec.MountPath, filepath.FromSlash(rel))
				if m.isBindMountedFn != nil && m.isBindMountedFn(mp) {
					targets[rel] = mp
				}
			}
		}
	}
	m.mu.Unlock()

	rels := make([]string, 0, len(targets))
	for rel := range targets {
		rels = append(rels, rel)
	}
	// Unmount deepest nested paths first.
	sort.Slice(rels, func(i, j int) bool {
		di := strings.Count(rels[i], "/")
		dj := strings.Count(rels[j], "/")
		if di != dj {
			return di > dj
		}
		return rels[i] > rels[j]
	})

	var errs []error
	for _, rel := range rels {
		mp := targets[rel]
		if err := m.bindUnmountFn(mp); err != nil {
			errs = append(errs, fmt.Errorf("unmount redirect %s (%s): %w", rel, mp, err))
			continue
		}
		m.mu.Lock()
		delete(m.activeBinds, rel)
		m.mu.Unlock()
	}
	return errs
}

// TeardownRecordBindMounts unmounts any active bind-mounted redirects listed in
// rec when tearing down a mount whose daemon is no longer reachable.
func TeardownRecordBindMounts(rec Record) []error {
	if !bindRedirectSupported || rec.MountPath == "" || len(rec.Redirects) == 0 {
		return nil
	}
	mgr := NewRedirectManager("", rec, nil)
	return mgr.TeardownBindMounts()
}

func mkdirAllLayer(layer *lazyfs.FS, dir string) ([]string, error) {
	dir = path.Clean(dir)
	if dir == "/" || dir == "." || dir == "" {
		return nil, nil
	}
	var toCreate []string
	for cur := dir; cur != "/" && cur != "."; cur = path.Dir(cur) {
		attr, err := layer.Stat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			toCreate = append(toCreate, cur)
			continue
		}
		if err != nil {
			return nil, err
		}
		if attr.Kind != lazyfs.KindDir {
			return nil, fmt.Errorf("parent %s is a %s, not a directory", cur, attr.Kind)
		}
		break
	}
	var created []string
	for i := len(toCreate) - 1; i >= 0; i-- {
		if err := layer.Mkdir(toCreate[i]); err != nil && !errors.Is(err, fs.ErrExist) {
			return created, err
		}
		created = append(created, toCreate[i])
	}
	return created, nil
}

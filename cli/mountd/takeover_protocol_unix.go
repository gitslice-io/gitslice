//go:build linux || darwin

package mountd

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// TakeoverProtocolVersion is the wire version for mountd SCM_RIGHTS handoff.
	TakeoverProtocolVersion = 1

	maxTakeoverFrameBytes  = 64 << 20 // 64 MiB safety cap per frame
	maxTakeoverWorkspaces  = 4096
	defaultTakeoverTimeout = 30 * time.Second
)

// ErrTakeoverUnsupported reports that the current platform or mount backend
// cannot transfer live mount file descriptors without unmounting.
var ErrTakeoverUnsupported = errors.New("mount takeover is not supported")

// TakeoverWorkspaceStats carries workspace counters across a graceful restart.
type TakeoverWorkspaceStats struct {
	Opens        int64  `json:"opens,omitempty"`
	Fetches      int64  `json:"fetches,omitempty"`
	FetchedFiles int64  `json:"fetched_files,omitempty"`
	FetchedBytes int64  `json:"fetched_bytes,omitempty"`
	Errors       int64  `json:"errors,omitempty"`
	LastError    string `json:"last_error,omitempty"`
}

// TakeoverWorkspaceMeta is the metadata transferred over the takeover control
// socket for one live workspace.
type TakeoverWorkspaceMeta struct {
	Record       Record                 `json:"record"`
	BaseCommit   string                 `json:"base_commit"`
	MountedAt    time.Time              `json:"mounted_at"`
	Backend      string                 `json:"backend"`
	Stats        TakeoverWorkspaceStats `json:"stats"`
	HasFD        bool                   `json:"has_fd"`
	BackendState []byte                 `json:"backend_state,omitempty"`
}

// TakeoverExport holds the live mount FD and serialized backend state returned
// by TakeoverProvider.Export.
type TakeoverExport struct {
	// FD is a duplicated live mount descriptor (e.g. /dev/fuse), or -1 when
	// HasFD is false. Ownership transfers to the takeover orchestrator, which
	// always closes it after the handshake finishes or aborts.
	FD int
	// HasFD indicates whether FD should be passed via SCM_RIGHTS.
	HasFD bool
	// Backend names the mount backend (e.g. "fuse", "nfs").
	Backend string
	// State is opaque JSON backend state (e.g. fusefs.TakeoverState).
	State []byte
}

// TakeoverProvider connects the mount supervisor takeover protocol to a mount
// backend implementation (such as fusefs.Mounted.ExportTakeover /
// ResumeTakeover / Detach / MountFromTakeover).
type TakeoverProvider interface {
	// Export pauses w without unmounting and returns a duplicated mount FD and
	// serialized state. On error, w must remain running undisturbed and no FD
	// may be leaked.
	Export(w *AttachedWorkspace) (TakeoverExport, error)

	// RollbackExport resumes w after Export succeeded if takeover fails or is
	// aborted before ACK.
	RollbackExport(w *AttachedWorkspace) error

	// ReleaseAfterTakeover detaches w's backend handles without unmounting its
	// mountpoint and unblocks w.Wait(). Used on the old supervisor after ACK
	// and on the new supervisor if a partial adoption must be aborted.
	ReleaseAfterTakeover(w *AttachedWorkspace)

	// Adopt reconstructs a live AttachedWorkspace in the new supervisor from
	// meta and fd (fd == -1 when !meta.HasFD). The caller retains ownership of
	// the raw wire fd and closes it after the handshake; Adopt must duplicate
	// fd (e.g. via DupFDCloseOnExec) if the adopted workspace keeps it open.
	Adopt(ctx context.Context, env Env, meta TakeoverWorkspaceMeta, fd int, logf func(format string, args ...any)) (*AttachedWorkspace, error)
}

type takeoverHeader struct {
	Version        int    `json:"version"`
	PID            int    `json:"pid"`
	WorkspaceCount int    `json:"workspace_count"`
	ErrorCode      string `json:"error_code,omitempty"`
	Error          string `json:"error,omitempty"`
	Hint           string `json:"hint,omitempty"`
}

type takeoverAck struct {
	OK    bool   `json:"ok"`
	PID   int    `json:"pid,omitempty"`
	Error string `json:"error,omitempty"`
}

type takeoverDone struct {
	OK bool `json:"ok"`
}

// DupFDCloseOnExec duplicates fd with FD_CLOEXEC set atomically.
func DupFDCloseOnExec(fd int) (int, error) {
	if fd < 0 {
		return -1, fmt.Errorf("invalid file descriptor %d", fd)
	}
	return unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
}

func closeFDs(fds []int) {
	for _, fd := range fds {
		if fd >= 0 {
			_ = syscall.Close(fd)
		}
	}
}

func parseReceivedFDs(oob []byte) ([]int, error) {
	scms, err := syscall.ParseSocketControlMessage(oob)
	if err != nil {
		return nil, err
	}
	var fds []int
	for _, scm := range scms {
		got, err := syscall.ParseUnixRights(&scm)
		if err != nil {
			closeFDs(fds)
			return nil, err
		}
		for _, fd := range got {
			syscall.CloseOnExec(fd)
			fds = append(fds, fd)
		}
	}
	return fds, nil
}

// writeTakeoverFrame writes a 4-byte length prefix (carrying any SCM_RIGHTS FDs)
// followed by payload bytes over a Unix stream socket.
func writeTakeoverFrame(conn *net.UnixConn, payload []byte, fds []int) error {
	if len(payload) > maxTakeoverFrameBytes {
		return fmt.Errorf("takeover frame payload too large (%d bytes)", len(payload))
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
	var oob []byte
	if len(fds) > 0 {
		oob = syscall.UnixRights(fds...)
	}
	for written := 0; written < len(hdr); {
		n, oobn, err := conn.WriteMsgUnix(hdr[written:], oob, nil)
		if len(oob) > 0 && oobn != len(oob) {
			if err != nil {
				return err
			}
			return io.ErrShortWrite
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		written += n
		oob = nil
	}
	for written := 0; written < len(payload); {
		n, err := conn.Write(payload[written:])
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		written += n
	}
	return nil
}

// readTakeoverFrame reads one length-prefixed takeover frame and any attached
// SCM_RIGHTS FDs from conn. On any error, all received FDs are closed before
// returning.
func readTakeoverFrame(conn *net.UnixConn) ([]byte, []int, error) {
	var hdr [4]byte
	oobBuf := make([]byte, syscall.CmsgSpace(4*8))
	var fds []int
	for got := 0; got < len(hdr); {
		n, oobn, flags, _, err := conn.ReadMsgUnix(hdr[got:], oobBuf)
		if oobn > 0 {
			parsed, parseErr := parseReceivedFDs(oobBuf[:oobn])
			fds = append(fds, parsed...)
			if parseErr != nil {
				closeFDs(fds)
				return nil, nil, parseErr
			}
		}
		if flags&syscall.MSG_CTRUNC != 0 {
			closeFDs(fds)
			return nil, nil, errors.New("takeover control message truncated")
		}
		if err != nil {
			closeFDs(fds)
			if got > 0 && errors.Is(err, io.EOF) {
				return nil, nil, io.ErrUnexpectedEOF
			}
			return nil, nil, err
		}
		if n == 0 {
			closeFDs(fds)
			return nil, nil, io.ErrUnexpectedEOF
		}
		got += n
	}

	rawLen := binary.BigEndian.Uint32(hdr[:])
	if rawLen > maxTakeoverFrameBytes {
		closeFDs(fds)
		return nil, nil, fmt.Errorf("takeover frame payload too large (%d bytes)", rawLen)
	}
	length := int(rawLen)
	if length == 0 {
		return nil, fds, nil
	}

	payload := make([]byte, length)
	strayOOB := make([]byte, syscall.CmsgSpace(4*8))
	for got := 0; got < length; {
		n, oobn, flags, _, err := conn.ReadMsgUnix(payload[got:], strayOOB)
		if oobn > 0 {
			stray, _ := parseReceivedFDs(strayOOB[:oobn])
			closeFDs(stray)
			closeFDs(fds)
			return nil, nil, errors.New("unexpected control message in takeover payload")
		}
		if flags&syscall.MSG_CTRUNC != 0 {
			closeFDs(fds)
			return nil, nil, errors.New("unexpected truncated control message in takeover payload")
		}
		if err != nil {
			closeFDs(fds)
			if errors.Is(err, io.EOF) {
				return nil, nil, io.ErrUnexpectedEOF
			}
			return nil, nil, err
		}
		if n == 0 {
			closeFDs(fds)
			return nil, nil, io.ErrUnexpectedEOF
		}
		got += n
	}
	return payload, fds, nil
}

func listenTempControlSocket(runtimeDir string) (net.Listener, string, error) {
	if err := EnsureRuntimeDir(runtimeDir); err != nil {
		return nil, "", err
	}
	id, err := NewID()
	if err != nil {
		return nil, "", err
	}
	// Keep filename short ("gs-t-<16hex>.sock" = 26 bytes) so it always fits
	// inside macOS's 104-byte sun_path limit when len(runtimeDir) <= MaxRuntimeDirLen.
	tmpPath := filepath.Join(runtimeDir, "gs-t-"+id+".sock")
	listener, err := net.Listen("unix", tmpPath)
	if err != nil {
		return nil, "", err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		_ = listener.Close()
		_ = os.Remove(tmpPath)
		return nil, "", err
	}
	disableListenerUnlink(listener)
	return listener, tmpPath, nil
}

func verifySocketReplaceTarget(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("refusing to overwrite non-socket %s", path)
	}
	return nil
}

func buildTakeoverWorkspaceMeta(w *AttachedWorkspace, exp TakeoverExport) TakeoverWorkspaceMeta {
	backend := exp.Backend
	if backend == "" && w.mounted != nil {
		backend = w.mounted.Backend()
	}
	if backend == "" {
		backend = BackendFUSE
	}
	meta := TakeoverWorkspaceMeta{
		Record:       w.rec,
		BaseCommit:   w.rec.BaseCommit,
		MountedAt:    w.mountedAt,
		Backend:      backend,
		HasFD:        exp.HasFD,
		BackendState: exp.State,
	}
	if w.layer != nil && w.layer.Base() != nil {
		meta.BaseCommit = w.layer.Base().CommitID()
	}
	if w.mounted != nil {
		st := w.mounted.Stats()
		meta.Stats.Opens = st.Opens
		meta.Stats.Fetches = st.Fetches
		meta.Stats.Errors = st.Errors
		meta.Stats.LastError = st.LastError
	}
	if w.fetcher != nil {
		files, bytes := w.fetcher.Stats()
		meta.Stats.FetchedFiles = files
		meta.Stats.FetchedBytes = bytes
	}
	return meta
}

func takeoverHeaderError(err error) takeoverHeader {
	hdr := takeoverHeader{
		Version: TakeoverProtocolVersion,
		PID:     os.Getpid(),
		Error:   err.Error(),
	}
	var mErr *Error
	if errors.As(err, &mErr) {
		hdr.ErrorCode, hdr.Error, hdr.Hint = mErr.Code, mErr.Message, mErr.Hint
		return hdr
	}
	if errors.Is(err, ErrTakeoverUnsupported) {
		hdr.ErrorCode = "takeover_unsupported"
		hdr.Hint = "Unmount and remount workspaces, or run on a platform whose mount backend supports FD takeover."
		return hdr
	}
	hdr.ErrorCode = "takeover_failed"
	return hdr
}

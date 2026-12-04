//go:build linux

package fusefs

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"gitslice.io/gitslice/client/lazyfs"
	"golang.org/x/sys/unix"
)

func mountPlatform(dir string, m *mount, root *node, opts Options, gofsOpts *gofs.Options, mountTimeout time.Duration) (*Mounted, error) {
	absDir, err := filepath.Abs(filepath.Clean(dir))
	if err != nil {
		return nil, err
	}
	proxy := &callbackProxy{}
	gofsOpts.ServerCallbacks = proxy
	rawFS := gofs.NewNodeFS(root, gofsOpts)
	wrapped := newTakeoverRawFS(rawFS)

	type outcome struct {
		mounted *Mounted
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		mounted, err := mountLinuxSession(absDir, m, root, wrapped, proxy, opts, gofsOpts, mountTimeout)
		done <- outcome{mounted, err}
	}()

	timer := time.NewTimer(mountTimeout)
	defer timer.Stop()
	select {
	case res := <-done:
		return res.mounted, res.err
	case <-timer.C:
		go func() {
			if late := <-done; late.err == nil && late.mounted != nil {
				_ = late.mounted.Unmount()
			}
		}()
		return nil, ErrMountTimeout
	}
}

func mountLinuxSession(
	absDir string,
	m *mount,
	root *node,
	wrapped *takeoverRawFS,
	proxy *callbackProxy,
	opts Options,
	gofsOpts *gofs.Options,
	mountTimeout time.Duration,
) (*Mounted, error) {
	fuseFD, err := openAndMountDevFuseLinux(absDir, &gofsOpts.MountOptions)
	if err != nil {
		return nil, err
	}
	session, err := newDevFuseSession(absDir, fuseFD, opts, gofsOpts.MaxWrite, unmountLinux)
	if err != nil {
		_ = syscall.Close(fuseFD)
		_ = unmountLinux(absDir)
		return nil, err
	}
	proxy.set(session)

	ps := fuse.NewProtocolServer(wrapped, &gofsOpts.MountOptions)
	session.bind(wrapped, ps)

	mounted := &Mounted{
		m:       m,
		root:    root,
		session: session,
	}
	mounted.bindLifecycle()

	if err := session.start(); err != nil {
		_ = session.unmount()
		mounted.stopBackground()
		return nil, err
	}

	initCtx, cancel := context.WithTimeout(context.Background(), mountTimeout)
	defer cancel()
	if err := session.waitInit(initCtx); err != nil {
		_ = session.unmount()
		mounted.stopBackground()
		return nil, err
	}
	_ = pollHackLinux(absDir)

	return mounted, nil
}

// MountFromTakeover adopts a live /dev/fuse file descriptor and serialized
// TakeoverState without invoking fusermount3 or waiting for FUSE_INIT. On
// success it takes ownership of fuseFD; on error the caller remains responsible
// for closing fuseFD.
func MountFromTakeover(dir string, fuseFD int, state []byte, layer *lazyfs.FS, fetcher Fetcher, opts Options) (*Mounted, error) {
	absDir, err := filepath.Abs(filepath.Clean(dir))
	if err != nil {
		return nil, err
	}
	return mountFromTakeoverSession(absDir, fuseFD, state, layer, fetcher, opts, unmountLinux)
}

func escapeMountOption(v string) string {
	return strings.ReplaceAll(strings.ReplaceAll(v, `\`, `\\`), `,`, `\,`)
}

func formatLinuxMountOptions(mo *fuse.MountOptions) []string {
	var r []string
	r = append(r, mo.Options...)
	if mo.AllowOther {
		r = append(r, "allow_other")
	}
	if mo.FsName != "" {
		r = append(r, "fsname="+mo.FsName)
	}
	if mo.Name != "" {
		r = append(r, "subtype="+mo.Name)
	}
	if mo.MaxWrite > 0 {
		r = append(r, fmt.Sprintf("max_read=%d", mo.MaxWrite))
	}
	escaped := make([]string, len(r))
	for i, s := range r {
		escaped[i] = escapeMountOption(s)
	}
	return escaped
}

func openAndMountDevFuseLinux(mountPoint string, mo *fuse.MountOptions) (int, error) {
	bin, err := findFusermountBinary()
	if err != nil {
		return mountDirectLinux(mountPoint, mo)
	}
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_SEQPACKET, 0)
	if err != nil {
		return -1, os.NewSyscallError("socketpair", err)
	}
	local := os.NewFile(uintptr(fds[0]), "fusermount-local")
	remote := os.NewFile(uintptr(fds[1]), "fusermount-remote")
	defer local.Close()
	defer remote.Close()

	args := []string{bin, mountPoint}
	if optStrs := formatLinuxMountOptions(mo); len(optStrs) > 0 {
		args = append(args, "-o", strings.Join(optStrs, ","))
	}
	proc, err := os.StartProcess(bin, args, &os.ProcAttr{
		Env:   []string{"_FUSE_COMMFD=3"},
		Files: []*os.File{os.Stdin, os.Stdout, os.Stderr, remote},
	})
	if err != nil {
		return -1, err
	}
	ws, err := proc.Wait()
	if err != nil {
		return -1, err
	}
	if !ws.Success() {
		return -1, fmt.Errorf("fusermount exited with status %v", ws.Sys())
	}

	fd, err := recvFuseFD(local)
	if err != nil {
		return -1, err
	}
	syscall.CloseOnExec(fd)
	return fd, nil
}

func recvFuseFD(local *os.File) (int, error) {
	conn, err := net.FileConn(local)
	if err != nil {
		return -1, err
	}
	defer conn.Close()
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return -1, fmt.Errorf("fusefs: expected UnixConn, got %T", conn)
	}
	var data [4]byte
	control := make([]byte, 4*256)
	_, oobn, _, _, err := uc.ReadMsgUnix(data[:], control)
	if err != nil {
		return -1, err
	}
	msgs, err := syscall.ParseSocketControlMessage(control[:oobn])
	if err != nil {
		return -1, err
	}
	if len(msgs) != 1 {
		return -1, fmt.Errorf("fusefs: expected 1 control message from fusermount, got %d", len(msgs))
	}
	fds, err := syscall.ParseUnixRights(&msgs[0])
	if err != nil {
		return -1, err
	}
	if len(fds) != 1 || fds[0] < 0 {
		return -1, fmt.Errorf("fusefs: invalid fd list from fusermount: %v", fds)
	}
	return fds[0], nil
}

func mountDirectLinux(mountPoint string, mo *fuse.MountOptions) (int, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(mountPoint, &st); err != nil {
		return -1, err
	}
	fd, err := syscall.Open("/dev/fuse", os.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	source := mo.FsName
	if source == "" {
		source = mo.Name
	}
	var flags uintptr = syscall.MS_NOSUID | syscall.MS_NODEV
	opts := []string{
		fmt.Sprintf("fd=%d", fd),
		fmt.Sprintf("rootmode=%o", st.Mode&syscall.S_IFMT),
		fmt.Sprintf("user_id=%d", os.Geteuid()),
		fmt.Sprintf("group_id=%d", os.Getegid()),
		fmt.Sprintf("max_read=%d", mo.MaxWrite),
	}
	for _, o := range mo.Options {
		switch o {
		case "ro":
			flags |= syscall.MS_RDONLY
		case "nodev":
			flags |= syscall.MS_NODEV
		case "nosuid":
			flags |= syscall.MS_NOSUID
		case "noexec":
			flags |= syscall.MS_NOEXEC
		default:
			opts = append(opts, o)
		}
	}
	if mo.AllowOther {
		opts = append(opts, "allow_other")
	}
	if err := syscall.Mount(source, mountPoint, "fuse."+mo.Name, flags, strings.Join(opts, ",")); err != nil {
		_ = syscall.Close(fd)
		return -1, err
	}
	return fd, nil
}

func unmountLinux(mountPoint string) error {
	if bin, err := findFusermountBinary(); err == nil {
		var errBuf bytes.Buffer
		cmd := exec.Command(bin, "-u", mountPoint)
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			if errBuf.Len() > 0 {
				return fmt.Errorf("%s (%w)", strings.TrimSpace(errBuf.String()), err)
			}
			return err
		}
		return nil
	}
	return syscall.Unmount(mountPoint, 0)
}

func findFusermountBinary() (string, error) {
	for _, name := range []string{"fusermount3", "fusermount"} {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
		if p, err := exec.LookPath(path.Join("/bin", name)); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("fusermount3/fusermount not found")
}

// pollHackLinux triggers a single FUSE_POLL on a virtual sentinel so the kernel
// disables future POLL requests (preventing Go's runtime epoll from deadlocking
// on FUSE files).
func pollHackLinux(mountPoint string) error {
	fd, err := syscall.Open(filepath.Join(mountPoint, ".go-fuse-epoll-hack"), syscall.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	pollData := []unix.PollFd{{
		Fd:     int32(fd),
		Events: unix.POLLIN | unix.POLLPRI | unix.POLLOUT,
	}}
	_, _ = unix.Poll(pollData, 0)
	return nil
}

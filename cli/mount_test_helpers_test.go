package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"net"

	mountcmd "gitslice.io/gitslice/cli/internal/cmd/mount"
	"gitslice.io/gitslice/cli/mountd"
	"gitslice.io/gitslice/client/lazyfs"
	"google.golang.org/grpc"
)

const maxMountRuntimeDirLen = mountd.MaxRuntimeDirLen

var errInvalidMountID = mountd.ErrInvalidID

func validateMountID(id string) error          { return mountd.ValidateID(id) }
func manifestDigest(m *lazyfs.Manifest) string { return mountd.ManifestDigest(m) }
func populateReplyBaseFiles(reply *mountd.ControlReply, manifest *lazyfs.Manifest, digest string, edits []lazyfs.Edit) {
	mountd.PopulateReplyBaseFiles(reply, manifest, digest, edits)
}

func (r Runner) lazySnapshotDiff(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, manifest *lazyfs.Manifest, snapshot BaseSnapshot) (map[string]*lazyfs.BaseEntry, error) {
	return mountcmd.LazySnapshotDiff(r.mountDeps(), ctx, conn, cfg, ws, manifest, snapshot)
}

func (r Runner) runRestore(ctx context.Context, opts commandOptions, args []string, all bool) error {
	return mountcmd.RunRestore(r.asApp(), r.mountDeps(), ctx, opts, args, all)
}

func serveMountControl(listener net.Listener, handler func(mountd.ControlRequest) mountd.ControlReply) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			line, err := bufio.NewReader(c).ReadBytes('\n')
			if err != nil {
				return
			}
			var req mountd.ControlRequest
			if err := json.Unmarshal(line, &req); err != nil {
				return
			}
			reply := handler(req)
			data, err := json.Marshal(reply)
			if err != nil {
				return
			}
			_, _ = c.Write(append(data, '\n'))
		}(conn)
	}
}

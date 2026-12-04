package nfsfs

import (
	"context"
	"path"
	"strings"
)

type activeMount struct {
	Host string
	Dir  string
}

func (s *Server) dispatchMount(_ context.Context, call rpcCall) []byte {
	switch call.Proc {
	case mountProcNull:
		return encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 0).bytes()
	case mountProcMnt:
		return s.handleMountMnt(call)
	case mountProcDump:
		return s.handleMountDump(call)
	case mountProcUmnt:
		return s.handleMountUmnt(call)
	case mountProcUmntAll:
		return s.handleMountUmntAll(call)
	case mountProcExport:
		return s.handleMountExport(call)
	default:
		return encodeRPCAcceptHeader(call.XID, rpcAcceptProcUnavail, 0).bytes()
	}
}

func cleanMountPath(raw string) (string, bool) {
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.IndexByte(raw, 0) >= 0 {
		return "", false
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." || seg == "." {
			return "", false
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "" || !strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	return cleaned, true
}

func (s *Server) handleMountMnt(call rpcCall) []byte {
	dirpath, err := call.Args.getString(mntPathMaxLen)
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}

	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 64)
	cleaned, ok := cleanMountPath(dirpath)
	if !ok || cleaned != s.exportPath {
		enc.putUint32(mnt3ErrAcces)
		return enc.bytes()
	}

	s.mountsMu.Lock()
	found := false
	for _, m := range s.activeMounts {
		if m.Host == call.Cred.Host && m.Dir == cleaned {
			found = true
			break
		}
	}
	if !found {
		s.activeMounts = append(s.activeMounts, activeMount{Host: call.Cred.Host, Dir: cleaned})
	}
	s.mountsMu.Unlock()

	enc.putUint32(mnt3OK)
	enc.putOpaque(s.handles.rootFH())
	enc.putUint32(2) // auth_flavors count
	enc.putUint32(authSys)
	enc.putUint32(authNone)
	return enc.bytes()
}

func (s *Server) handleMountDump(call rpcCall) []byte {
	s.mountsMu.Lock()
	mounts := make([]activeMount, len(s.activeMounts))
	copy(mounts, s.activeMounts)
	s.mountsMu.Unlock()

	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 64+len(mounts)*32)
	for _, m := range mounts {
		enc.putBool(true)
		enc.putString(m.Host)
		enc.putString(m.Dir)
	}
	enc.putBool(false)
	return enc.bytes()
}

func (s *Server) handleMountUmnt(call rpcCall) []byte {
	dirpath, err := call.Args.getString(mntPathMaxLen)
	if err != nil {
		return encodeRPCAcceptHeader(call.XID, rpcAcceptGarbageArgs, 0).bytes()
	}
	cleaned, ok := cleanMountPath(dirpath)
	if ok {
		s.mountsMu.Lock()
		kept := s.activeMounts[:0]
		for _, m := range s.activeMounts {
			if m.Dir == cleaned && (m.Host == call.Cred.Host || call.Cred.Host == "") {
				continue
			}
			kept = append(kept, m)
		}
		s.activeMounts = kept
		onUmnt := s.onUmnt
		s.mountsMu.Unlock()
		if onUmnt != nil && cleaned == s.exportPath {
			go onUmnt(cleaned)
		}
	}
	return encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 0).bytes()
}

func (s *Server) handleMountUmntAll(call rpcCall) []byte {
	s.mountsMu.Lock()
	kept := s.activeMounts[:0]
	for _, m := range s.activeMounts {
		if m.Host == call.Cred.Host {
			continue
		}
		kept = append(kept, m)
	}
	s.activeMounts = kept
	onUmnt := s.onUmnt
	s.mountsMu.Unlock()
	if onUmnt != nil {
		go onUmnt(s.exportPath)
	}
	return encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 0).bytes()
}

func (s *Server) handleMountExport(call rpcCall) []byte {
	enc := encodeRPCAcceptHeader(call.XID, rpcAcceptSuccess, 64)
	enc.putBool(true)           // export entry follows
	enc.putString(s.exportPath) // ex_dir
	enc.putBool(true)           // group follows
	enc.putString("127.0.0.1")  // gr_name (loopback only)
	enc.putBool(false)          // end of groups
	enc.putBool(false)          // end of exports
	return enc.bytes()
}

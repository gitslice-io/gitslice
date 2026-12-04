package nfsfs

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
)

const (
	// maxRPCMessageSize caps a single reassembled ONC RPC message (8 MiB,
	// well above maxWriteSize + protocol headers while preventing OOM).
	maxRPCMessageSize = 8 << 20

	// maxRPCFragments bounds the number of RFC 5531 record-marking fragments
	// allowed in a single RPC message to prevent fragment-flood spinning.
	maxRPCFragments = 1024

	// maxConcurrentRPCsPerConn bounds in-flight pipelined RPC goroutines per
	// TCP connection.
	maxConcurrentRPCsPerConn = 64

	rmLastFragment uint32 = 0x80000000
	rmLenMask      uint32 = 0x7fffffff
)

type rpcCred struct {
	Flavor uint32
	UID    uint32
	GID    uint32
	GIDs   []uint32
	Host   string
}

type rpcCall struct {
	XID  uint32
	Prog uint32
	Vers uint32
	Proc uint32
	Cred rpcCred
	Args *xdrDecoder
}

// readRPCMessage reads one complete RFC 5531 record-marked RPC message from r.
func readRPCMessage(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	var msg []byte
	for frags := 0; ; frags++ {
		if frags >= maxRPCFragments {
			return nil, fmt.Errorf("rpc: message exceeds fragment limit %d", maxRPCFragments)
		}
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return nil, err
		}
		word := binary.BigEndian.Uint32(hdr[:])
		last := (word & rmLastFragment) != 0
		fragLen := word & rmLenMask
		if fragLen == 0 && !last {
			return nil, errors.New("rpc: empty non-last record fragment")
		}
		if uint64(len(msg))+uint64(fragLen) > maxRPCMessageSize {
			return nil, fmt.Errorf("rpc: message exceeds limit %d", maxRPCMessageSize)
		}
		if fragLen > 0 {
			if msg == nil && last {
				msg = make([]byte, fragLen)
				if _, err := io.ReadFull(r, msg); err != nil {
					return nil, err
				}
				return msg, nil
			}
			oldLen := len(msg)
			if cap(msg) < oldLen+int(fragLen) {
				grown := make([]byte, oldLen+int(fragLen))
				copy(grown, msg)
				msg = grown
			} else {
				msg = msg[:oldLen+int(fragLen)]
			}
			if _, err := io.ReadFull(r, msg[oldLen:]); err != nil {
				return nil, err
			}
		}
		if last {
			if msg == nil {
				return []byte{}, nil
			}
			return msg, nil
		}
	}
}

// writeRPCMessage writes one complete RFC 5531 record-marked RPC reply to w in
// a single writev/WriteTo operation so TCP_NODELAY does not split the 4-byte
// record header and payload into two packets.
func writeRPCMessage(w io.Writer, payload []byte) error {
	if len(payload) > int(rmLenMask) {
		return fmt.Errorf("rpc: reply too large (%d)", len(payload))
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], rmLastFragment|uint32(len(payload)))
	if len(payload) == 0 {
		_, err := w.Write(hdr[:])
		return err
	}
	bufs := net.Buffers{hdr[:], payload}
	_, err := bufs.WriteTo(w)
	return err
}

func parseAuthSys(body []byte) rpcCred {
	cred := rpcCred{Flavor: authSys}
	dec := newXDRDecoder(body)
	if _, err := dec.getUint32(); err != nil { // stamp
		return cred
	}
	host, err := dec.getString(255)
	if err != nil {
		return cred
	}
	uid, err := dec.getUint32()
	if err != nil {
		return cred
	}
	gid, err := dec.getUint32()
	if err != nil {
		return cred
	}
	n, err := dec.getUint32()
	if err != nil || n > 64 {
		cred.Host, cred.UID, cred.GID = host, uid, gid
		return cred
	}
	gids := make([]uint32, 0, n)
	for i := uint32(0); i < n; i++ {
		g, err := dec.getUint32()
		if err != nil {
			break
		}
		gids = append(gids, g)
	}
	cred.Host, cred.UID, cred.GID, cred.GIDs = host, uid, gid, gids
	return cred
}

func encodeRPCAcceptHeader(xid uint32, stat uint32, capHint int) *xdrEncoder {
	enc := newXDREncoder(capHint + 28)
	enc.putUint32(xid)
	enc.putUint32(rpcMsgReply)
	enc.putUint32(rpcReplyAccepted)
	enc.putUint32(authNone) // verf flavor
	enc.putUint32(0)        // verf length
	enc.putUint32(stat)
	return enc
}

func encodeRPCProgMismatch(xid, low, high uint32) []byte {
	enc := encodeRPCAcceptHeader(xid, rpcAcceptProgMismatch, 8)
	enc.putUint32(low)
	enc.putUint32(high)
	return enc.bytes()
}

func encodeRPCVersionMismatch(xid uint32) []byte {
	enc := newXDREncoder(24)
	enc.putUint32(xid)
	enc.putUint32(rpcMsgReply)
	enc.putUint32(rpcReplyDenied)
	enc.putUint32(rpcRejectMismatch)
	enc.putUint32(rpcVersion)
	enc.putUint32(rpcVersion)
	return enc.bytes()
}

func (s *Server) serveConn(conn net.Conn) {
	defer s.wg.Done()
	defer func() {
		s.untrackConn(conn)
		_ = conn.Close()
	}()

	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}

	// Defense-in-depth: refuse any non-loopback peer even though the listener
	// is bound strictly to 127.0.0.1.
	if addr, ok := conn.RemoteAddr().(*net.TCPAddr); ok && !addr.IP.IsLoopback() {
		return
	}

	remoteHost := "127.0.0.1"
	if addr, ok := conn.RemoteAddr().(*net.TCPAddr); ok && addr.IP != nil {
		remoteHost = addr.IP.String()
	}

	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()

	var (
		writeMu sync.Mutex
		reqWG   sync.WaitGroup
		sem     = make(chan struct{}, maxConcurrentRPCsPerConn)
	)
	defer reqWG.Wait()

	sendReply := func(payload []byte) {
		writeMu.Lock()
		err := writeRPCMessage(conn, payload)
		writeMu.Unlock()
		if err != nil {
			_ = conn.Close()
		}
	}

	for {
		msg, err := readRPCMessage(conn)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				s.debugf("rpc read error from %s: %v", remoteHost, err)
			}
			return
		}

		// Acquire worker slot before dispatching so pipelined requests cannot
		// spawn unbounded goroutines.
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return
		}

		reqWG.Add(1)
		go func(raw []byte) {
			defer reqWG.Done()
			defer func() { <-sem }()
			reply := s.handleRPCMessage(ctx, remoteHost, raw)
			if reply != nil {
				sendReply(reply)
			}
		}(msg)
	}
}

func (s *Server) handleRPCMessage(ctx context.Context, remoteHost string, raw []byte) []byte {
	dec := newXDRDecoder(raw)
	xid, err := dec.getUint32()
	if err != nil {
		return nil
	}
	mtype, err := dec.getUint32()
	if err != nil || mtype != rpcMsgCall {
		return nil
	}
	rpcvers, err := dec.getUint32()
	if err != nil {
		return nil
	}
	if rpcvers != rpcVersion {
		return encodeRPCVersionMismatch(xid)
	}
	prog, err := dec.getUint32()
	if err != nil {
		return encodeRPCAcceptHeader(xid, rpcAcceptGarbageArgs, 0).bytes()
	}
	vers, err := dec.getUint32()
	if err != nil {
		return encodeRPCAcceptHeader(xid, rpcAcceptGarbageArgs, 0).bytes()
	}
	proc, err := dec.getUint32()
	if err != nil {
		return encodeRPCAcceptHeader(xid, rpcAcceptGarbageArgs, 0).bytes()
	}
	credFlavor, err := dec.getUint32()
	if err != nil {
		return encodeRPCAcceptHeader(xid, rpcAcceptGarbageArgs, 0).bytes()
	}
	credBody, err := dec.getOpaqueSlice(maxAuthBodyLen)
	if err != nil {
		return encodeRPCAcceptHeader(xid, rpcAcceptGarbageArgs, 0).bytes()
	}
	if _, err := dec.getUint32(); err != nil { // verf flavor
		return encodeRPCAcceptHeader(xid, rpcAcceptGarbageArgs, 0).bytes()
	}
	if _, err := dec.getOpaqueSlice(maxAuthBodyLen); err != nil { // verf body
		return encodeRPCAcceptHeader(xid, rpcAcceptGarbageArgs, 0).bytes()
	}

	cred := rpcCred{Flavor: credFlavor}
	if credFlavor == authSys {
		cred = parseAuthSys(credBody)
	}
	if cred.Host == "" {
		cred.Host = remoteHost
	}

	call := rpcCall{
		XID:  xid,
		Prog: prog,
		Vers: vers,
		Proc: proc,
		Cred: cred,
		Args: dec,
	}

	switch prog {
	case mountProgram:
		if vers != mountVersion {
			return encodeRPCProgMismatch(xid, mountVersion, mountVersion)
		}
		return s.dispatchMount(ctx, call)
	case nfsProgram:
		if vers != nfsVersion {
			return encodeRPCProgMismatch(xid, nfsVersion, nfsVersion)
		}
		return s.dispatchNFS(ctx, call)
	default:
		return encodeRPCAcceptHeader(xid, rpcAcceptProgUnavail, 0).bytes()
	}
}

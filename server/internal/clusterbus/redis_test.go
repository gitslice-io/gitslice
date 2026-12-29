package clusterbus

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRedisServer is an in-process RESP2 Pub/Sub server supporting AUTH,
// SELECT, PING, SUBSCRIBE, and PUBLISH so RedisBus can be tested end-to-end
// over real TCP sockets without an external redis-server binary.
type fakeRedisClient struct {
	mu sync.Mutex
	w  *bufio.Writer
}

func (fc *fakeRedisClient) write(s string) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	_, _ = fc.w.WriteString(s)
	_ = fc.w.Flush()
}

type fakeRedisServer struct {
	ln       net.Listener
	username string
	password string
	wantDB   int

	mu    sync.Mutex
	conns map[net.Conn]struct{}
	subs  map[string]map[net.Conn]*fakeRedisClient
}

func startFakeRedisServer(t *testing.T, username, password string, wantDB int) *fakeRedisServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake redis: %v", err)
	}
	s := &fakeRedisServer{
		ln:       ln,
		username: username,
		password: password,
		wantDB:   wantDB,
		conns:    map[net.Conn]struct{}{},
		subs:     map[string]map[net.Conn]*fakeRedisClient{},
	}
	go s.acceptLoop()
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func (s *fakeRedisServer) Addr() string { return s.ln.Addr().String() }

func (s *fakeRedisServer) Close() error {
	err := s.ln.Close()
	s.dropAllConnections()
	return err
}

func (s *fakeRedisServer) dropAllConnections() {
	s.mu.Lock()
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (s *fakeRedisServer) acceptLoop() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns[c] = struct{}{}
		s.mu.Unlock()
		go s.serveConn(c)
	}
}

func (s *fakeRedisServer) serveConn(c net.Conn) {
	defer func() {
		s.mu.Lock()
		delete(s.conns, c)
		for ch, m := range s.subs {
			delete(m, c)
			if len(m) == 0 {
				delete(s.subs, ch)
			}
		}
		s.mu.Unlock()
		_ = c.Close()
	}()

	r := bufio.NewReader(c)
	client := &fakeRedisClient{w: bufio.NewWriter(c)}
	authed := s.password == "" && s.username == ""
	subscribed := false

	for {
		args, err := readRESPCommand(r)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		cmd := strings.ToUpper(args[0])
		switch cmd {
		case "AUTH":
			ok := false
			if len(args) == 2 && s.username == "" && args[1] == s.password {
				ok = true
			} else if len(args) == 3 && args[1] == s.username && args[2] == s.password {
				ok = true
			}
			if !ok {
				client.write("-WRONGPASS invalid credentials\r\n")
				continue
			}
			authed = true
			client.write("+OK\r\n")
		case "SELECT":
			if !authed {
				client.write("-NOAUTH authentication required\r\n")
				continue
			}
			if len(args) < 2 || args[1] != strconv.Itoa(s.wantDB) {
				client.write("-ERR unexpected db\r\n")
				continue
			}
			client.write("+OK\r\n")
		case "PING":
			if subscribed {
				client.write("*2\r\n$4\r\npong\r\n$0\r\n\r\n")
			} else {
				client.write("+PONG\r\n")
			}
		case "SUBSCRIBE":
			if !authed {
				client.write("-NOAUTH authentication required\r\n")
				continue
			}
			ch := args[1]
			subscribed = true
			s.mu.Lock()
			if s.subs[ch] == nil {
				s.subs[ch] = map[net.Conn]*fakeRedisClient{}
			}
			s.subs[ch][c] = client
			count := len(s.subs[ch])
			s.mu.Unlock()
			client.write(fmt.Sprintf("*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(ch), ch, count))
		case "PUBLISH":
			if !authed {
				client.write("-NOAUTH authentication required\r\n")
				continue
			}
			ch, msg := args[1], args[2]
			delivered := s.broadcast(ch, msg)
			client.write(fmt.Sprintf(":%d\r\n", delivered))
		default:
			client.write(fmt.Sprintf("-ERR unknown command %s\r\n", cmd))
		}
	}
}

func (s *fakeRedisServer) broadcast(ch, msg string) int {
	s.mu.Lock()
	targets := make([]*fakeRedisClient, 0, len(s.subs[ch]))
	for _, cl := range s.subs[ch] {
		targets = append(targets, cl)
	}
	s.mu.Unlock()
	frame := fmt.Sprintf("*3\r\n$7\r\nmessage\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(ch), ch, len(msg), msg)
	for _, cl := range targets {
		cl.write(frame)
	}
	return len(targets)
}

func readRESPCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("expected array header, got %q", line)
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil {
		return nil, err
	}
	out := make([]string, n)
	for i := 0; i < n; i++ {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimRight(hdr, "\r\n")
		sz, err := strconv.Atoi(strings.TrimPrefix(hdr, "$"))
		if err != nil {
			return nil, err
		}
		buf := make([]byte, sz+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		out[i] = string(buf[:sz])
	}
	return out, nil
}

func TestParseRedisURLValidation(t *testing.T) {
	ep, err := parseRedisURL("rediss://alice:s3cr3t@redis.internal:6380/2")
	if err != nil {
		t.Fatalf("parseRedisURL: %v", err)
	}
	if !ep.useTLS || ep.addr != "redis.internal:6380" || ep.username != "alice" || ep.password != "s3cr3t" || ep.db != 2 {
		t.Fatalf("unexpected endpoint: %+v", ep)
	}
	epDefault, err := parseRedisURL("redis://localhost")
	if err != nil || epDefault.addr != "localhost:6379" || epDefault.useTLS || epDefault.db != 0 {
		t.Fatalf("default endpoint = %+v, err=%v", epDefault, err)
	}
	for _, bad := range []string{"", "http://localhost:6379", "redis:///0", "redis://localhost/notadb"} {
		if err := ValidateRedisURL(bad); err == nil {
			t.Fatalf("expected error for invalid redis URL %q", bad)
		}
	}
}

func TestRedisBusPublishSubscribeReconnectAndAuth(t *testing.T) {
	srv := startFakeRedisServer(t, "acluser", "secretpw", 2)
	redisURL := fmt.Sprintf("redis://acluser:secretpw@%s/2", srv.Addr())

	busA, err := NewRedis(redisURL, RedisOptions{Channel: "gitslice:test", Origin: "node-a"})
	if err != nil {
		t.Fatalf("NewRedis(A): %v", err)
	}
	defer busA.Close()
	busA.pingInterval = 80 * time.Millisecond

	busB, err := NewRedis(redisURL, RedisOptions{Channel: "gitslice:test", Origin: "node-b"})
	if err != nil {
		t.Fatalf("NewRedis(B): %v", err)
	}
	defer busB.Close()
	busB.pingInterval = 80 * time.Millisecond

	gotA := make(chan Signal, 8)
	gotB := make(chan Signal, 8)
	busA.Subscribe(func(sig Signal) { gotA <- sig })
	busB.Subscribe(func(sig Signal) { gotB <- sig })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go busA.Run(ctx)
	go busB.Run(ctx)

	// Wait until both listeners have subscribed.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		srv.mu.Lock()
		n := len(srv.subs["gitslice:test"])
		srv.mu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Publish from A -> B receives, A ignores its own echo.
	if err := busA.Publish(ctx, Signal{Kind: KindWorkflowRunQueued, Target: "runner-1"}); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	select {
	case sig := <-gotB:
		if sig.Kind != KindWorkflowRunQueued || sig.Target != "runner-1" || sig.Origin != "node-a" {
			t.Fatalf("unexpected signal on B: %+v", sig)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for signal on bus B")
	}
	select {
	case sig := <-gotA:
		t.Fatalf("bus A should not receive its own published signal, got %+v", sig)
	case <-time.After(120 * time.Millisecond):
	}

	// Let at least one keepalive PING cycle succeed without dropping.
	time.Sleep(120 * time.Millisecond)

	// Drop all connections on the server: subscriber must reconnect and emit
	// KindBusReconnected, and publisher must transparently redial on next publish.
	srv.dropAllConnections()

	select {
	case sig := <-gotB:
		if sig.Kind != KindBusReconnected {
			t.Fatalf("expected KindBusReconnected after drop, got %+v", sig)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for KindBusReconnected on bus B")
	}

	if err := busA.Publish(ctx, Signal{Kind: KindWorkflowRunLog, Target: "run-99"}); err != nil {
		t.Fatalf("Publish after drop: %v", err)
	}
	select {
	case sig := <-gotB:
		if sig.Kind != KindWorkflowRunLog || sig.Target != "run-99" {
			t.Fatalf("unexpected signal after reconnect: %+v", sig)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for post-reconnect signal on bus B")
	}
}

package clusterbus

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultRedisChannel is the default Redis Pub/Sub channel used for
	// cross-replica wakeups.
	DefaultRedisChannel = "gitslice:cluster"

	maxRedisPayloadBytes    = 64 * 1024
	redisDialTimeout        = 5 * time.Second
	redisPublishTimeout     = 2 * time.Second
	redisReconnectMinDelay  = 250 * time.Millisecond
	redisReconnectMaxDelay  = 10 * time.Second
	redisListenPingInterval = 30 * time.Second
	redisPongTimeout        = 5 * time.Second
)

// RedisOptions configures a RedisBus.
type RedisOptions struct {
	// Channel overrides DefaultRedisChannel when non-empty.
	Channel string
	// Origin identifies this replica so its own messages are not echoed back
	// to local subscribers. Generated randomly when empty.
	Origin string
	// TLSConfig optionally overrides the default TLS configuration for
	// rediss:// connections (primarily useful for custom CAs or tests).
	TLSConfig *tls.Config
}

type redisEndpoint struct {
	addr     string
	host     string
	username string
	password string
	db       int
	useTLS   bool
}

// ValidateRedisURL verifies that rawURL is a syntactically valid redis:// or
// rediss:// connection URL.
func ValidateRedisURL(rawURL string) error {
	_, err := parseRedisURL(rawURL)
	return err
}

func parseRedisURL(rawURL string) (redisEndpoint, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return redisEndpoint{}, fmt.Errorf("clusterbus: redis URL is required")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return redisEndpoint{}, fmt.Errorf("clusterbus: invalid redis URL: %w", err)
	}
	var ep redisEndpoint
	switch strings.ToLower(u.Scheme) {
	case "redis":
		ep.useTLS = false
	case "rediss":
		ep.useTLS = true
	default:
		return redisEndpoint{}, fmt.Errorf("clusterbus: unsupported redis URL scheme %q (want redis or rediss)", u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return redisEndpoint{}, fmt.Errorf("clusterbus: redis URL missing host")
	}
	port := u.Port()
	if port == "" {
		port = "6379"
	}
	ep.host = host
	ep.addr = net.JoinHostPort(host, port)
	if u.User != nil {
		ep.username = u.User.Username()
		ep.password, _ = u.User.Password()
	}
	dbPath := strings.TrimPrefix(u.Path, "/")
	if dbPath != "" {
		dbNum, err := strconv.Atoi(dbPath)
		if err != nil || dbNum < 0 {
			return redisEndpoint{}, fmt.Errorf("clusterbus: invalid redis db index %q", dbPath)
		}
		ep.db = dbNum
	}
	return ep, nil
}

// RedisBus implements Bus over Redis/Valkey Pub/Sub (RESP2). Publishing reuses
// a mutex-guarded TCP/TLS connection that transparently redials on stale-socket
// errors; listening holds a dedicated SUBSCRIBE connection that reconnects with
// exponential backoff and emits KindBusReconnected after every reconnect.
type RedisBus struct {
	ep           redisEndpoint
	channel      string
	origin       string
	tlsConfig    *tls.Config
	pingInterval time.Duration

	pubMu   sync.Mutex
	pubConn *redisConn

	mu   sync.Mutex
	next int64
	subs map[int64]func(Signal)
}

// NewRedis creates a Redis/Valkey Pub/Sub cluster bus. Call Run in a background
// goroutine to start listening for peer signals, and Close on shutdown.
func NewRedis(redisURL string, opts RedisOptions) (*RedisBus, error) {
	ep, err := parseRedisURL(redisURL)
	if err != nil {
		return nil, err
	}
	channel := strings.TrimSpace(opts.Channel)
	if channel == "" {
		channel = DefaultRedisChannel
	}
	if strings.ContainsAny(channel, "\r\n") {
		return nil, fmt.Errorf("clusterbus: invalid redis channel %q", channel)
	}
	origin := strings.TrimSpace(opts.Origin)
	if origin == "" {
		origin = NewNodeID()
	}
	return &RedisBus{
		ep:           ep,
		channel:      channel,
		origin:       origin,
		tlsConfig:    opts.TLSConfig,
		pingInterval: redisListenPingInterval,
		subs:         map[int64]func(Signal){},
	}, nil
}

// Origin returns this replica's node identifier.
func (b *RedisBus) Origin() string {
	return b.origin
}

// Close releases the cached publisher connection.
func (b *RedisBus) Close() error {
	if b == nil {
		return nil
	}
	b.pubMu.Lock()
	conn := b.pubConn
	b.pubConn = nil
	b.pubMu.Unlock()
	if conn != nil {
		return conn.Close()
	}
	return nil
}

// Publish sends sig on the configured Redis Pub/Sub channel.
func (b *RedisBus) Publish(ctx context.Context, sig Signal) error {
	if b == nil {
		return nil
	}
	if sig.Origin == "" {
		sig.Origin = b.origin
	}
	raw, err := json.Marshal(sig)
	if err != nil {
		return fmt.Errorf("clusterbus: marshal signal: %w", err)
	}
	if len(raw) > maxRedisPayloadBytes {
		return fmt.Errorf("clusterbus: signal payload too large (%d bytes)", len(raw))
	}

	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), redisPublishTimeout)
	defer cancel()

	b.pubMu.Lock()
	defer b.pubMu.Unlock()

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if b.pubConn == nil {
			conn, err := b.dial(pubCtx)
			if err != nil {
				return fmt.Errorf("clusterbus: redis dial: %w", err)
			}
			b.pubConn = conn
		}
		if deadline, ok := pubCtx.Deadline(); ok {
			_ = b.pubConn.netConn.SetDeadline(deadline)
		}
		if err := b.pubConn.writeCommand("PUBLISH", b.channel, string(raw)); err == nil {
			if _, err = b.pubConn.readValue(); err == nil {
				_ = b.pubConn.netConn.SetDeadline(time.Time{})
				return nil
			}
		}
		lastErr = err
		_ = b.pubConn.Close()
		b.pubConn = nil
	}
	return fmt.Errorf("clusterbus: redis publish: %w", lastErr)
}

// Subscribe registers fn to receive decoded signals from peer replicas.
func (b *RedisBus) Subscribe(fn func(Signal)) func() {
	if b == nil || fn == nil {
		return func() {}
	}
	b.mu.Lock()
	b.next++
	id := b.next
	b.subs[id] = fn
	b.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.subs, id)
			b.mu.Unlock()
		})
	}
}

// Run maintains a dedicated Redis SUBSCRIBE connection until ctx is canceled.
func (b *RedisBus) Run(ctx context.Context) {
	if b == nil {
		return
	}
	backoff := redisReconnectMinDelay
	connectedOnce := false
	for ctx.Err() == nil {
		startedAt := time.Now()
		err := b.listenOnce(ctx, connectedOnce)
		if ctx.Err() != nil {
			return
		}
		connectedOnce = true
		if time.Since(startedAt) > 10*time.Second {
			backoff = redisReconnectMinDelay
		}
		if err != nil {
			slog.Warn("redis cluster bus listener disconnected; reconnecting", "channel", b.channel, "backoff", backoff, "error", err)
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff *= 2
		if backoff > redisReconnectMaxDelay {
			backoff = redisReconnectMaxDelay
		}
	}
}

func (b *RedisBus) listenOnce(ctx context.Context, isReconnect bool) error {
	dialCtx, cancel := context.WithTimeout(ctx, redisDialTimeout)
	conn, err := b.dial(dialCtx)
	cancel()
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	// Close the socket promptly when ctx is canceled so Read unblocks.
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stopWatch:
		}
	}()

	_ = conn.netConn.SetDeadline(time.Now().Add(redisDialTimeout))
	if err := conn.writeCommand("SUBSCRIBE", b.channel); err != nil {
		return fmt.Errorf("subscribe %s: %w", b.channel, err)
	}
	if _, err := conn.readValue(); err != nil {
		return fmt.Errorf("subscribe ack %s: %w", b.channel, err)
	}
	_ = conn.netConn.SetDeadline(time.Time{})

	if isReconnect {
		slog.Info("redis cluster bus listener reconnected", "channel", b.channel)
		b.deliver(Signal{Kind: KindBusReconnected})
	}

	pingEvery := b.pingInterval
	if pingEvery <= 0 {
		pingEvery = redisListenPingInterval
	}

	for {
		_ = conn.netConn.SetReadDeadline(time.Now().Add(pingEvery))
		val, err := conn.readValue()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				if pingErr := b.pingSubscribed(conn); pingErr != nil {
					return fmt.Errorf("listener ping: %w", pingErr)
				}
				continue
			}
			return err
		}
		b.handlePubSubValue(val)
	}
}

func (b *RedisBus) pingSubscribed(conn *redisConn) error {
	_ = conn.netConn.SetDeadline(time.Now().Add(redisPongTimeout))
	defer func() { _ = conn.netConn.SetDeadline(time.Time{}) }()
	if err := conn.writeCommand("PING"); err != nil {
		return err
	}
	// Drain any queued pub/sub messages that arrived ahead of the PONG frame.
	for {
		val, err := conn.readValue()
		if err != nil {
			return err
		}
		if isPongValue(val) {
			return nil
		}
		b.handlePubSubValue(val)
	}
}

func isPongValue(v respValue) bool {
	if v.kind == '+' && strings.EqualFold(v.str, "PONG") {
		return true
	}
	if v.kind == '*' && len(v.arr) >= 1 && strings.EqualFold(v.arr[0].str, "pong") {
		return true
	}
	return false
}

func (b *RedisBus) handlePubSubValue(v respValue) {
	if v.kind != '*' || len(v.arr) < 3 {
		return
	}
	if !strings.EqualFold(v.arr[0].str, "message") {
		return
	}
	payload := v.arr[2].str
	var sig Signal
	if err := json.Unmarshal([]byte(payload), &sig); err != nil {
		slog.Warn("redis cluster bus ignored malformed signal", "channel", b.channel, "error", err)
		return
	}
	if sig.Origin != "" && sig.Origin == b.origin {
		return
	}
	b.deliver(sig)
}

func (b *RedisBus) deliver(sig Signal) {
	b.mu.Lock()
	fns := make([]func(Signal), 0, len(b.subs))
	for _, fn := range b.subs {
		fns = append(fns, fn)
	}
	b.mu.Unlock()
	for _, fn := range fns {
		fn(sig)
	}
}

func (b *RedisBus) dial(ctx context.Context) (*redisConn, error) {
	var rawConn net.Conn
	var err error
	dialer := &net.Dialer{Timeout: redisDialTimeout, KeepAlive: 30 * time.Second}
	if b.ep.useTLS {
		tlsCfg := &tls.Config{ServerName: b.ep.host, MinVersion: tls.VersionTLS12}
		if b.tlsConfig != nil {
			tlsCfg = b.tlsConfig.Clone()
			if tlsCfg.ServerName == "" {
				tlsCfg.ServerName = b.ep.host
			}
		}
		tlsDialer := &tls.Dialer{NetDialer: dialer, Config: tlsCfg}
		rawConn, err = tlsDialer.DialContext(ctx, "tcp", b.ep.addr)
	} else {
		rawConn, err = dialer.DialContext(ctx, "tcp", b.ep.addr)
	}
	if err != nil {
		return nil, err
	}
	conn := &redisConn{
		netConn: rawConn,
		r:       bufio.NewReaderSize(rawConn, 16*1024),
		w:       bufio.NewWriterSize(rawConn, 16*1024),
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = rawConn.SetDeadline(deadline)
	} else {
		_ = rawConn.SetDeadline(time.Now().Add(redisDialTimeout))
	}
	if b.ep.password != "" || b.ep.username != "" {
		var authErr error
		if b.ep.username != "" {
			authErr = conn.execOK("AUTH", b.ep.username, b.ep.password)
		} else {
			authErr = conn.execOK("AUTH", b.ep.password)
		}
		if authErr != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("auth: %w", authErr)
		}
	}
	if b.ep.db > 0 {
		if err := conn.execOK("SELECT", strconv.Itoa(b.ep.db)); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("select db %d: %w", b.ep.db, err)
		}
	}
	_ = rawConn.SetDeadline(time.Time{})
	return conn, nil
}

type redisConn struct {
	netConn net.Conn
	r       *bufio.Reader
	w       *bufio.Writer
}

func (c *redisConn) Close() error {
	return c.netConn.Close()
}

func (c *redisConn) execOK(args ...string) error {
	if err := c.writeCommand(args...); err != nil {
		return err
	}
	_, err := c.readValue()
	return err
}

func (c *redisConn) writeCommand(args ...string) error {
	if _, err := fmt.Fprintf(c.w, "*%d\r\n", len(args)); err != nil {
		return err
	}
	for _, arg := range args {
		if _, err := fmt.Fprintf(c.w, "$%d\r\n%s\r\n", len(arg), arg); err != nil {
			return err
		}
	}
	return c.w.Flush()
}

type respValue struct {
	kind byte
	str  string
	num  int64
	arr  []respValue
}

func (c *redisConn) readLine() (string, error) {
	line, err := c.r.ReadString('\n')
	if err != nil {
		return "", err
	}
	line = strings.TrimSuffix(line, "\n")
	line = strings.TrimSuffix(line, "\r")
	return line, nil
}

func (c *redisConn) readValue() (respValue, error) {
	prefix, err := c.r.ReadByte()
	if err != nil {
		return respValue{}, err
	}
	switch prefix {
	case '+':
		line, err := c.readLine()
		return respValue{kind: '+', str: line}, err
	case '-':
		line, err := c.readLine()
		if err != nil {
			return respValue{}, err
		}
		return respValue{}, fmt.Errorf("redis error: %s", line)
	case ':':
		line, err := c.readLine()
		if err != nil {
			return respValue{}, err
		}
		n, err := strconv.ParseInt(line, 10, 64)
		return respValue{kind: ':', num: n}, err
	case '$':
		line, err := c.readLine()
		if err != nil {
			return respValue{}, err
		}
		n, err := strconv.Atoi(line)
		if err != nil {
			return respValue{}, fmt.Errorf("invalid bulk length %q: %w", line, err)
		}
		if n < 0 {
			return respValue{kind: '$'}, nil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(c.r, buf); err != nil {
			return respValue{}, err
		}
		return respValue{kind: '$', str: string(buf[:n])}, nil
	case '*':
		line, err := c.readLine()
		if err != nil {
			return respValue{}, err
		}
		n, err := strconv.Atoi(line)
		if err != nil {
			return respValue{}, fmt.Errorf("invalid array length %q: %w", line, err)
		}
		if n < 0 {
			return respValue{kind: '*'}, nil
		}
		arr := make([]respValue, n)
		for i := 0; i < n; i++ {
			v, err := c.readValue()
			if err != nil {
				return respValue{}, err
			}
			arr[i] = v
		}
		return respValue{kind: '*', arr: arr}, nil
	default:
		return respValue{}, fmt.Errorf("unexpected RESP prefix %q", prefix)
	}
}

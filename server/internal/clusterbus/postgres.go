package clusterbus

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// DefaultPostgresChannel is the PostgreSQL LISTEN/NOTIFY channel used for
	// cross-replica signals.
	DefaultPostgresChannel = "gitslice_cluster"

	maxNotifyBytes       = 7500 // PostgreSQL NOTIFY payload limit is 8000 bytes
	pgPublishTimeout     = 2 * time.Second
	pgReconnectMinDelay  = 250 * time.Millisecond
	pgReconnectMaxDelay  = 10 * time.Second
	pgListenPingInterval = 30 * time.Second
)

// PostgresBus implements Bus over PostgreSQL LISTEN/NOTIFY. Publishing uses the
// shared *sql.DB pool (cheap, works through poolers); listening holds one
// dedicated pgx.Conn that reconnects automatically with exponential backoff.
type PostgresBus struct {
	db          *sql.DB
	databaseURL string
	channel     string
	origin      string

	mu   sync.Mutex
	next int64
	subs map[int64]func(Signal)
}

// PostgresOptions configures a PostgresBus.
type PostgresOptions struct {
	// Channel overrides DefaultPostgresChannel when non-empty. Must be a simple
	// ASCII identifier ([a-zA-Z_][a-zA-Z0-9_]*).
	Channel string
	// Origin identifies this replica so its own notifications are not echoed
	// back to local subscribers. Generated randomly when empty.
	Origin string
}

// NewPostgres creates a PostgreSQL LISTEN/NOTIFY cluster bus. Call Run in a
// background goroutine to start listening for peer signals.
func NewPostgres(db *sql.DB, databaseURL string, opts PostgresOptions) (*PostgresBus, error) {
	if db == nil {
		return nil, fmt.Errorf("clusterbus: database pool is required")
	}
	databaseURL = strings.TrimSpace(databaseURL)
	if databaseURL == "" {
		return nil, fmt.Errorf("clusterbus: database URL is required")
	}
	channel := strings.TrimSpace(opts.Channel)
	if channel == "" {
		channel = DefaultPostgresChannel
	}
	if !validSQLIdentifier(channel) {
		return nil, fmt.Errorf("clusterbus: invalid channel %q", channel)
	}
	origin := strings.TrimSpace(opts.Origin)
	if origin == "" {
		origin = NewNodeID()
	}
	return &PostgresBus{
		db:          db,
		databaseURL: databaseURL,
		channel:     channel,
		origin:      origin,
		subs:        map[int64]func(Signal){},
	}, nil
}

// Origin returns this replica's node identifier.
func (b *PostgresBus) Origin() string {
	return b.origin
}

// Publish sends sig on the PostgreSQL NOTIFY channel.
func (b *PostgresBus) Publish(ctx context.Context, sig Signal) error {
	if b == nil || b.db == nil {
		return nil
	}
	if sig.Origin == "" {
		sig.Origin = b.origin
	}
	raw, err := json.Marshal(sig)
	if err != nil {
		return fmt.Errorf("clusterbus: marshal signal: %w", err)
	}
	if len(raw) > maxNotifyBytes {
		return fmt.Errorf("clusterbus: signal payload too large (%d bytes)", len(raw))
	}
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pgPublishTimeout)
	defer cancel()
	if _, err := b.db.ExecContext(pubCtx, `select pg_notify($1, $2)`, b.channel, string(raw)); err != nil {
		return fmt.Errorf("clusterbus: pg_notify: %w", err)
	}
	return nil
}

// Subscribe registers fn to receive decoded signals from peer replicas.
func (b *PostgresBus) Subscribe(fn func(Signal)) func() {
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

// Run maintains a dedicated LISTEN connection until ctx is canceled.
func (b *PostgresBus) Run(ctx context.Context) {
	if b == nil {
		return
	}
	backoff := pgReconnectMinDelay
	connectedOnce := false
	for ctx.Err() == nil {
		started := time.Now()
		err := b.listenOnce(ctx, connectedOnce)
		if ctx.Err() != nil {
			return
		}
		connectedOnce = true
		if time.Since(started) > 10*time.Second {
			backoff = pgReconnectMinDelay
		}
		if err != nil {
			slog.Warn("cluster bus listener disconnected; reconnecting", "channel", b.channel, "backoff", backoff, "error", err)
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff *= 2
		if backoff > pgReconnectMaxDelay {
			backoff = pgReconnectMaxDelay
		}
	}
}

func (b *PostgresBus) listenOnce(ctx context.Context, isReconnect bool) error {
	conn, err := pgx.Connect(ctx, b.databaseURL)
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()

	if _, err := conn.Exec(ctx, "LISTEN "+b.channel); err != nil {
		return fmt.Errorf("listen %s: %w", b.channel, err)
	}
	if isReconnect {
		slog.Info("cluster bus listener reconnected", "channel", b.channel)
		b.deliver(Signal{Kind: KindBusReconnected})
	}

	for {
		waitCtx, cancel := context.WithTimeout(ctx, pgListenPingInterval)
		notif, err := conn.WaitForNotification(waitCtx)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, context.DeadlineExceeded) {
				pingCtx, pingCancel := context.WithTimeout(ctx, 5*time.Second)
				pingErr := conn.Ping(pingCtx)
				pingCancel()
				if pingErr != nil {
					return fmt.Errorf("listener ping: %w", pingErr)
				}
				continue
			}
			return err
		}
		var sig Signal
		if err := json.Unmarshal([]byte(notif.Payload), &sig); err != nil {
			slog.Warn("cluster bus ignored malformed signal", "channel", b.channel, "error", err)
			continue
		}
		if sig.Origin != "" && sig.Origin == b.origin {
			continue
		}
		b.deliver(sig)
	}
}

func (b *PostgresBus) deliver(sig Signal) {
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

func validSQLIdentifier(s string) bool {
	if s == "" || len(s) > 63 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

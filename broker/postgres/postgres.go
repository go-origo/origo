// Package postgres is a core.Broker on PostgreSQL LISTEN/NOTIFY, on pgx, so that
// every instance of an app sees the events the others publish without another
// server than its database:
//
//	b, err := postgres.Open(os.Getenv("DATABASE_URL"), "myapp_prod_events")
//	if err != nil { ... }
//	defer b.Close()
//	cfg.Broker = b
//
// Every topic of a broker travels on its one PostgreSQL channel, named by Open,
// so apps and environments that share a database stay apart with their own
// channel. A notification carries the topic and the data as
// "<len(topic)>:<topic><data>", and each instance hands it to its local
// subscribers of that exact topic. One channel, rather than one per topic, keeps
// clear of the 63-byte limit of channel names and needs no LISTEN or UNLISTEN as
// subscribers come and go; the price is that every instance receives every event
// of the channel and drops those nobody subscribed to locally.
//
// PostgreSQL limits a notification to 7999 bytes of text: Publish fails with
// ErrPayloadTooLarge above it and with ErrInvalidPayload on data that is not
// UTF-8 or holds a NUL byte, before sending anything. Event payloads are JSON,
// which fits; send an ID and let subscribers load larger records.
//
// Each instance holds one dedicated LISTEN connection, which must reach the
// server directly or through a session-mode pooler (LISTEN does not survive
// PgBouncer's transaction mode), and publishes with pg_notify through a pool.
//
// Delivery is at most once. A notification sent while an instance is
// disconnected is lost for that instance: on a lost connection (a failed read or
// an unanswered ping) it reconnects with bounded, jittered backoff and listens
// again. Publish is never retried, since a statement that timed out may have run.
//
// Inside a database transaction, origo's Dispatch waits for the commit before it
// calls Publish (see core.Events), so a rolled-back event is never notified, and
// Publish runs on the broker's own pool, outside the transaction.
//
// Callbacks run on the LISTEN connection's reader one after the other, so a
// callback must not block (ws queues each frame and drops a slow client) and must
// not call Close.
//
// It is a separate module, so that pgx stays out of apps that do not use it.
package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/go-origo/origo/core"
)

var (
	// ErrClosed is returned by Publish and Subscribe after Close.
	ErrClosed = errors.New("postgres: broker is closed")
	// ErrPayloadTooLarge is returned by Publish when the topic and the data do
	// not fit in one notification.
	ErrPayloadTooLarge = errors.New("postgres: notification payload too large")
	// ErrInvalidPayload is returned for a topic or data that is not UTF-8 text
	// without NUL bytes, which a notification cannot carry.
	ErrInvalidPayload = errors.New("postgres: notification payload must be UTF-8 text without NUL bytes")
	// ErrSQLite is returned by Open for a sqlite:// URL: the broker needs
	// PostgreSQL LISTEN/NOTIFY, which SQLite does not have. Use broker/redis,
	// or the default in-process broker for a single instance.
	ErrSQLite = errors.New("postgres: the broker is unsupported on SQLite: it needs PostgreSQL LISTEN/NOTIFY")
)

const (
	// maxPayload is PostgreSQL's limit: shorter than 8000 bytes.
	maxPayload = 7999
	// maxChannel is NAMEDATALEN-1.
	maxChannel = 63
	pingEvery  = 3 * time.Second
	minBackoff = 100 * time.Millisecond
	maxBackoff = 5 * time.Second
	opTimeout  = 5 * time.Second
)

// conn is what the broker needs from PostgreSQL, so that tests can drive
// reconnects without a server.
type conn interface {
	// notify sends payload on channel.
	notify(ctx context.Context, channel, payload string) error
	// listen opens a connection that listens on channel and calls onNotify with
	// each payload received.
	listen(ctx context.Context, channel string, onNotify func(string)) (listener, error)
	close()
}

type listener interface {
	// serve receives until the connection fails or ctx is canceled.
	serve(ctx context.Context) error
	close()
}

// Broker is a core.Broker on PostgreSQL LISTEN/NOTIFY. It is safe for
// concurrent use.
type Broker struct {
	conn    conn
	channel string
	local   core.MemoryBroker

	ctx    context.Context // canceled by Close
	cancel context.CancelFunc
	exited chan struct{} // closed when the reader returns

	mu      sync.Mutex
	ready   chan struct{} // closed while the LISTEN connection is up
	lastErr error         // why the last connection attempt failed
	closed  bool
}

var _ core.Broker = (*Broker)(nil)

// Open returns a broker on the database of url
// (postgres://user:password@host:5432/name, or any pgx connection string) and
// its notification channel, such as "myapp_prod_events". It connects in the
// background: Subscribe waits for the LISTEN connection. Errors never quote the
// URL. A sqlite:// URL fails with ErrSQLite: SQLite has no LISTEN/NOTIFY.
func Open(url, channel string) (*Broker, error) {
	if err := checkChannel(channel); err != nil {
		return nil, err
	}
	if strings.HasPrefix(strings.ToLower(url), "sqlite:") {
		return nil, ErrSQLite
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		// pgx's message can quote the URL, password included.
		return nil, errors.New("postgres: invalid URL: use postgres://user:password@host:5432/name")
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		return nil, sanitize(err)
	}
	return newBroker(&pgConn{pool: pool, cfg: cfg.ConnConfig.Config.Copy()}, channel), nil
}

func newBroker(c conn, channel string) *Broker {
	ctx, cancel := context.WithCancel(context.Background())
	b := &Broker{
		conn:    c,
		channel: channel,
		ctx:     ctx,
		cancel:  cancel,
		exited:  make(chan struct{}),
		ready:   make(chan struct{}),
	}
	go b.run()
	return b
}

// checkChannel requires a channel name, so that two apps on one database never
// share events by accident, and one PostgreSQL accepts whole.
func checkChannel(channel string) error {
	switch {
	case strings.TrimSpace(channel) == "":
		return errors.New("postgres: channel is required, such as \"myapp_prod_events\"")
	case len(channel) > maxChannel:
		return fmt.Errorf("postgres: channel is %d bytes, at most %d", len(channel), maxChannel)
	case !utf8.ValidString(channel) || strings.ContainsRune(channel, 0):
		return errors.New("postgres: channel must be UTF-8 text without NUL bytes")
	}
	return nil
}

// encode is the notification payload of topic and data.
func encode(topic string, data []byte) (string, error) {
	if !utf8.ValidString(topic) || strings.ContainsRune(topic, 0) || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return "", ErrInvalidPayload
	}
	payload := strconv.Itoa(len(topic)) + ":" + topic + string(data)
	if len(payload) > maxPayload {
		return "", fmt.Errorf("%w: %d bytes, at most %d", ErrPayloadTooLarge, len(payload), maxPayload)
	}
	return payload, nil
}

// decode splits a payload from encode. Notifications of anything else on the
// channel are not ours.
func decode(payload string) (topic, data string, ok bool) {
	n, rest, ok := strings.Cut(payload, ":")
	if !ok {
		return "", "", false
	}
	size, err := strconv.Atoi(n)
	if err != nil || size < 0 || size > len(rest) || strconv.Itoa(size) != n {
		return "", "", false
	}
	return rest[:size], rest[size:], true
}

// Publish sends data to the subscribers of topic on every instance.
func (b *Broker) Publish(ctx context.Context, topic string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.isClosed() {
		return ErrClosed
	}
	payload, err := encode(topic, data)
	if err != nil {
		return err
	}
	if err := b.conn.notify(ctx, b.channel, payload); err != nil {
		if b.isClosed() {
			return ErrClosed
		}
		return sanitize(err)
	}
	return nil
}

// Subscribe returns once the LISTEN connection is up, so that any publish that
// starts afterwards reaches deliver. While the broker is disconnected it waits
// for the next connection, until ctx is done.
func (b *Broker) Subscribe(ctx context.Context, topic string, deliver func([]byte)) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if deliver == nil {
		return nil, errors.New("postgres: deliver callback is nil")
	}
	if _, err := encode(topic, nil); err != nil {
		return nil, err
	}
	unsub, _ := b.local.Subscribe(ctx, topic, deliver)

	b.mu.Lock()
	closed, ready := b.closed, b.ready
	b.mu.Unlock()
	if closed {
		unsub()
		return nil, ErrClosed
	}
	select {
	case <-ready:
		return unsub, nil
	case <-ctx.Done():
		unsub()
		b.mu.Lock()
		last := b.lastErr
		b.mu.Unlock()
		if last != nil {
			return nil, fmt.Errorf("%w (not connected: %w)", ctx.Err(), last)
		}
		return nil, ctx.Err()
	case <-b.ctx.Done():
		unsub()
		return nil, ErrClosed
	}
}

func (b *Broker) isClosed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

// Close stops deliveries, which have all returned when it returns, and closes
// the connections. It is safe to call repeatedly.
func (b *Broker) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		<-b.exited
		return nil
	}
	b.closed = true
	b.mu.Unlock()
	b.cancel()
	<-b.exited
	b.conn.close()
	return nil
}

// run keeps one LISTEN connection until Close, replacing it after a failure.
func (b *Broker) run() {
	defer close(b.exited)
	failures := 0
	for {
		l, err := b.conn.listen(b.ctx, b.channel, b.handle)
		if err == nil {
			failures = 0
			b.mu.Lock()
			b.lastErr = nil
			close(b.ready)
			b.mu.Unlock()

			err = l.serve(b.ctx)
			l.close()

			b.mu.Lock()
			b.ready = make(chan struct{})
			b.mu.Unlock()
		}
		if b.ctx.Err() != nil {
			return
		}
		b.mu.Lock()
		b.lastErr = sanitize(err)
		b.mu.Unlock()
		failures++
		select {
		case <-time.After(backoff(failures)):
		case <-b.ctx.Done():
			return
		}
	}
}

func (b *Broker) handle(payload string) {
	if topic, data, ok := decode(payload); ok {
		_ = b.local.Publish(context.Background(), topic, []byte(data))
	}
}

// backoff doubles from minBackoff to maxBackoff, with a random half of it as
// jitter so that instances restarted together don't reconnect together.
func backoff(failures int) time.Duration {
	d := maxBackoff
	if failures < 7 {
		d = min(maxBackoff, minBackoff<<(failures-1))
	}
	return d/2 + rand.N(d/2+1) //nolint:gosec // jitter, not a secret
}

// sanitize keeps server errors and context errors, and replaces connection
// errors, whose text names the user, database and host, with a fixed message.
func sanitize(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		return pgErr
	}
	if _, ok := errors.AsType[*pgconn.ConnectError](err); ok {
		return errors.New("postgres: cannot connect to the server")
	}
	return err
}

// pgConn is the conn of a real server.
type pgConn struct {
	pool *pgxpool.Pool
	cfg  *pgconn.Config
}

func (c *pgConn) notify(ctx context.Context, channel, payload string) error {
	_, err := c.pool.Exec(ctx, "SELECT pg_notify($1, $2)", channel, payload)
	return err
}

func (c *pgConn) listen(ctx context.Context, channel string, onNotify func(string)) (listener, error) {
	cfg := c.cfg.Copy()
	cfg.OnNotification = func(_ *pgconn.PgConn, n *pgconn.Notification) { onNotify(n.Payload) }
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	pc, err := pgconn.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pc.Exec(ctx, "LISTEN "+pgx.Identifier{channel}.Sanitize()).Close(); err != nil {
		closeConn(ctx, pc)
		return nil, err
	}
	return &pgListener{pc}, nil
}

func (c *pgConn) close() { c.pool.Close() }

type pgListener struct{ conn *pgconn.PgConn }

// serve waits for notifications, which pgconn hands to OnNotification, and
// pings after pingEvery of silence so that a half-open connection is noticed.
// pgconn's default context handler only sets a deadline, so a timed-out wait
// leaves the connection usable.
func (l *pgListener) serve(ctx context.Context) error {
	for {
		wctx, cancel := context.WithTimeout(ctx, pingEvery)
		err := l.conn.WaitForNotification(wctx)
		cancel()
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case err == nil:
			continue
		case !pgconn.Timeout(err):
			return err
		}
		pctx, cancel := context.WithTimeout(ctx, opTimeout)
		err = l.conn.Ping(pctx)
		cancel()
		if err != nil {
			return err
		}
	}
}

func (l *pgListener) close() { closeConn(context.Background(), l.conn) }

func closeConn(ctx context.Context, pc *pgconn.PgConn) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_ = pc.Close(ctx)
}

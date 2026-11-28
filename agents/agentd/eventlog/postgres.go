package eventlog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"platform/agents/shared/db"
)

// Migrations of the agents schema (egress writes the audit table).
var Migrations = []string{
	`CREATE TABLE {schema}.sessions (
		id uuid PRIMARY KEY,
		org_id text NOT NULL,
		config jsonb NOT NULL,
		status text NOT NULL DEFAULT 'idle',
		created_at timestamptz NOT NULL DEFAULT now())`,
	`CREATE TABLE {schema}.events (
		session_id uuid NOT NULL REFERENCES {schema}.sessions(id),
		seq bigint NOT NULL,
		type text NOT NULL,
		payload jsonb NOT NULL,
		epoch bigint NOT NULL,
		created_at timestamptz NOT NULL DEFAULT now(),
		PRIMARY KEY (session_id, seq))`,
	`CREATE TABLE {schema}.leases (
		session_id uuid PRIMARY KEY REFERENCES {schema}.sessions(id),
		owner text NOT NULL,
		epoch bigint NOT NULL,
		expires_at timestamptz NOT NULL)`,
	`CREATE TABLE {schema}.audit (
		id bigserial PRIMARY KEY,
		session_id uuid,
		method text NOT NULL,
		host text NOT NULL,
		path text NOT NULL,
		status int NOT NULL,
		bytes bigint NOT NULL,
		duration_ms int NOT NULL,
		decision text NOT NULL,
		created_at timestamptz NOT NULL DEFAULT now())`,
}

// Postgres is the production Log. Notifications use channels named after
// the schema, so separate schemas (tests) never see each other's events.
type Postgres struct {
	pool   *pgxpool.Pool
	schema string
	hub    struct {
		mu   sync.Mutex
		subs map[chan Notification]struct{}
		stop context.CancelFunc // nil when no listener runs
		gen  int
	}
}

func NewPostgres(pool *pgxpool.Pool, schema string) *Postgres {
	return &Postgres{pool: pool, schema: schema}
}

func (p *Postgres) Migrate(ctx context.Context) error {
	return db.Migrate(ctx, p.pool, p.schema, Migrations)
}

func (p *Postgres) q(sql string) string { return strings.ReplaceAll(sql, "{s}", p.schema) }

func (p *Postgres) eventsChannel() string { return p.schema + "_events" }

func (p *Postgres) CreateSession(ctx context.Context, s Session) error {
	cfg, err := json.Marshal(s.Config)
	if err != nil {
		return err
	}
	status := s.Status
	if status == "" {
		status = StatusIdle
	}
	_, err = p.pool.Exec(ctx, p.q(`INSERT INTO {s}.sessions (id, org_id, config, status) VALUES ($1, $2, $3, $4)`),
		s.ID, s.OrgID, cfg, status)
	return err
}

func (p *Postgres) Session(ctx context.Context, id string) (Session, error) {
	var s Session
	var cfg []byte
	err := p.pool.QueryRow(ctx, p.q(`SELECT id::text, org_id, config, status FROM {s}.sessions WHERE id = $1`), id).
		Scan(&s.ID, &s.OrgID, &cfg, &s.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	if err != nil {
		return Session{}, err
	}
	return s, json.Unmarshal(cfg, &s.Config)
}

func (p *Postgres) SetStatus(ctx context.Context, id, status string) error {
	tag, err := p.pool.Exec(ctx, p.q(`UPDATE {s}.sessions SET status = $2 WHERE id = $1`), id, status)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// Append is the conditional append of spec §5.1: one statement checks the
// next seq and the lease epoch; the primary key settles concurrent writers.
func (p *Postgres) Append(ctx context.Context, sessionID string, seq, epoch int64, typ string, payload any) error {
	raw, err := marshal(payload)
	if err != nil {
		return err
	}
	raw = stripNUL(raw)
	tag, err := p.pool.Exec(ctx, p.q(`
		WITH ins AS (
			INSERT INTO {s}.events (session_id, seq, type, payload, epoch)
			SELECT $1::uuid, $2::bigint, $3::text, $4::jsonb, $5::bigint
			WHERE $2::bigint = (SELECT coalesce(max(seq), 0) + 1 FROM {s}.events WHERE session_id = $1::uuid)
			  AND (($5::bigint = 0 AND NOT EXISTS (SELECT 1 FROM {s}.leases WHERE session_id = $1::uuid AND expires_at > now()))
			    OR ($5::bigint > 0 AND $5::bigint = (SELECT epoch FROM {s}.leases WHERE session_id = $1::uuid)))
			ON CONFLICT DO NOTHING
			RETURNING session_id, seq)
		SELECT pg_notify($6::text, session_id::text || ':' || seq::text) FROM ins`),
		sessionID, seq, typ, raw, epoch, p.eventsChannel())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrConflict
	}
	return nil
}

func (p *Postgres) Events(ctx context.Context, sessionID string, after int64) ([]Event, error) {
	rows, err := p.pool.Query(ctx, p.q(`SELECT seq, type, payload, epoch, created_at FROM {s}.events
		WHERE session_id = $1 AND seq > $2 ORDER BY seq`), sessionID, after)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Event, error) {
		e := Event{SessionID: sessionID}
		var payload []byte
		err := r.Scan(&e.Seq, &e.Type, &payload, &e.Epoch, &e.CreatedAt)
		e.Payload = payload
		return e, err
	})
}

func secs(d time.Duration) float64 { return d.Seconds() }

func (p *Postgres) Claim(ctx context.Context, sessionID, owner string, ttl time.Duration) (int64, bool, error) {
	var epoch int64
	err := p.pool.QueryRow(ctx, p.q(`
		INSERT INTO {s}.leases (session_id, owner, epoch, expires_at)
		VALUES ($1, $2, 1, now() + make_interval(secs => $3))
		ON CONFLICT (session_id) DO UPDATE
		  SET owner = $2, epoch = {s}.leases.epoch + 1, expires_at = now() + make_interval(secs => $3)
		  WHERE {s}.leases.expires_at < now()
		RETURNING epoch`), sessionID, owner, secs(ttl)).Scan(&epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return epoch, err == nil, err
}

func (p *Postgres) Renew(ctx context.Context, sessionID, owner string, epoch int64, ttl time.Duration) error {
	tag, err := p.pool.Exec(ctx, p.q(`UPDATE {s}.leases SET expires_at = now() + make_interval(secs => $4)
		WHERE session_id = $1 AND owner = $2 AND epoch = $3`), sessionID, owner, epoch, secs(ttl))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrLeaseLost
	}
	return nil
}

func (p *Postgres) Release(ctx context.Context, sessionID string, epoch int64) error {
	_, err := p.pool.Exec(ctx, p.q(`UPDATE {s}.leases SET expires_at = now() - interval '1 second'
		WHERE session_id = $1 AND epoch = $2`), sessionID, epoch)
	return err
}

func (p *Postgres) Runnable(ctx context.Context, limit int) ([]string, error) {
	rows, err := p.pool.Query(ctx, p.q(`
		SELECT e.session_id::text FROM {s}.events e
		JOIN (SELECT session_id, max(seq) AS m FROM {s}.events GROUP BY session_id) last
		  ON last.session_id = e.session_id AND last.m = e.seq
		LEFT JOIN {s}.leases l ON l.session_id = e.session_id
		WHERE e.type NOT IN ('ASSISTANT_DONE', 'CANCELLED', 'FAILED')
		  AND (l.expires_at IS NULL OR l.expires_at < now())
		LIMIT $1`), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Subscribe listens on a dedicated connection until ctx is done.
// Subscribe fans one LISTEN connection out to every subscriber (SSE streams
// subscribe too, so a connection each would starve the pool). The listener
// starts with the first subscriber and stops with the last; if its
// connection dies, every subscriber's channel is closed.
func (p *Postgres) Subscribe(ctx context.Context) (<-chan Notification, error) {
	p.hub.mu.Lock()
	defer p.hub.mu.Unlock()
	if p.hub.stop == nil {
		if err := p.startListener(ctx); err != nil {
			return nil, err
		}
	}
	ch := make(chan Notification, 256)
	p.hub.subs[ch] = struct{}{}
	go func() {
		<-ctx.Done()
		p.hub.mu.Lock()
		defer p.hub.mu.Unlock()
		if _, ok := p.hub.subs[ch]; ok {
			delete(p.hub.subs, ch)
			close(ch)
			if len(p.hub.subs) == 0 {
				p.hub.stop()
				p.hub.stop = nil
			}
		}
	}()
	return ch, nil
}

// startListener runs with hub.mu held.
func (p *Postgres) startListener(ctx context.Context) error {
	conn, err := p.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{p.eventsChannel()}.Sanitize()); err != nil {
		conn.Release()
		return err
	}
	lctx, cancel := context.WithCancel(context.Background())
	p.hub.gen++
	p.hub.stop = cancel
	if p.hub.subs == nil {
		p.hub.subs = map[chan Notification]struct{}{}
	}
	go p.listen(lctx, conn, p.hub.gen)
	return nil
}

func (p *Postgres) listen(ctx context.Context, conn *pgxpool.Conn, gen int) {
	defer func() {
		_, _ = conn.Exec(context.Background(), "UNLISTEN *") // fails harmlessly if the conn is gone
		conn.Release()
	}()
	for {
		n, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			p.hub.mu.Lock()
			defer p.hub.mu.Unlock()
			if ctx.Err() == nil && p.hub.gen == gen { // died on its own: tell subscribers
				slog.Warn("eventlog: listen stopped", "err", err)
				for ch := range p.hub.subs {
					close(ch)
					delete(p.hub.subs, ch)
				}
				p.hub.stop()
				p.hub.stop = nil
			}
			return
		}
		id, seqStr, ok := strings.Cut(n.Payload, ":")
		seq, perr := strconv.ParseInt(seqStr, 10, 64)
		if !ok || perr != nil {
			continue
		}
		p.hub.mu.Lock()
		for ch := range p.hub.subs {
			select {
			case ch <- Notification{SessionID: id, Seq: seq}:
			default: // slow subscriber: it re-reads from the log
			}
		}
		p.hub.mu.Unlock()
	}
}

// stripNUL rewrites \u0000 escapes (not escaped backslashes followed by
// "u0000") to U+FFFD: jsonb cannot store NUL, and tool output may contain it.
func stripNUL(raw []byte) []byte {
	if !bytes.Contains(raw, []byte(`\u0000`)) {
		return raw
	}
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\\' && i+1 < len(raw) {
			if bytes.HasPrefix(raw[i:], []byte(`\u0000`)) {
				out = append(out, `\ufffd`...)
				i += 5
				continue
			}
			out = append(out, raw[i], raw[i+1])
			i++
			continue
		}
		out = append(out, raw[i])
	}
	return out
}

func (p *Postgres) Lease(ctx context.Context, sessionID string) (int64, error) {
	var epoch int64
	err := p.pool.QueryRow(ctx, p.q(`SELECT coalesce(max(epoch), 0) FROM {s}.leases WHERE session_id = $1`), sessionID).Scan(&epoch)
	return epoch, err
}

package ratelimit

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const schema = `CREATE TABLE IF NOT EXISTS assistant_chat_rate_limits (
  subject text NOT NULL,
  window_start timestamptz NOT NULL,
  count bigint NOT NULL,
  PRIMARY KEY (subject, window_start)
)`

const windowStartIndex = `CREATE INDEX IF NOT EXISTS assistant_chat_rate_limits_window_start_idx
  ON assistant_chat_rate_limits (window_start)`

const pruneInterval = 10 * time.Minute

type PostgresStore struct {
	pool  *pgxpool.Pool
	prune *pruneSchedule
}

type pruneSchedule struct {
	mu   sync.Mutex
	next time.Time
	now  func() time.Time
}

func (p *pruneSchedule) due() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	if now.Before(p.next) {
		return false
	}
	p.next = now.Add(pruneInterval)
	return true
}

func (p *pruneSchedule) retry() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.next = time.Time{}
}

func NewPostgresStore(ctx context.Context, databaseURL string) (*PostgresStore, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("chat rate limit store: connect: %w", err)
	}
	for _, stmt := range []string{schema, windowStartIndex} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			pool.Close()
			return nil, fmt.Errorf("chat rate limit store: schema: %w", err)
		}
	}
	return &PostgresStore{pool: pool, prune: &pruneSchedule{now: time.Now}}, nil
}

func (s *PostgresStore) Close() { s.pool.Close() }

func (s *PostgresStore) Increment(ctx context.Context, subject string, windowStart time.Time) (int64, error) {
	s.pruneIfDue(ctx, windowStart)
	var count int64
	err := s.pool.QueryRow(ctx, `INSERT INTO assistant_chat_rate_limits (subject, window_start, count)
		VALUES ($1, $2, 1)
		ON CONFLICT (subject, window_start)
		DO UPDATE SET count = assistant_chat_rate_limits.count + 1
		RETURNING count`, subject, windowStart).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("chat rate limit increment: %w", err)
	}
	return count, nil
}

func (s *PostgresStore) pruneIfDue(ctx context.Context, windowStart time.Time) {
	if !s.prune.due() {
		return
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM assistant_chat_rate_limits
		WHERE window_start < $1`, windowStart); err != nil {
		s.prune.retry()
		slog.WarnContext(ctx, "ratelimit.prune_failed", "error", err.Error())
	}
}

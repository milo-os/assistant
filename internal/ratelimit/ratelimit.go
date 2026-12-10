package ratelimit

import (
	"context"
	"log/slog"
	"math"
	"sync"
	"time"

	appmetrics "github.com/milo-os/assistant/internal/metrics"
)

type Store interface {
	Increment(ctx context.Context, subject string, windowStart time.Time) (int64, error)
}

type Limiter struct {
	store   Store
	limit   int64
	window  time.Duration
	now     func() time.Time
	logger  *slog.Logger
	metrics *appmetrics.Metrics
}

func New(store Store, limit int, window time.Duration, logger *slog.Logger, metrics *appmetrics.Metrics) *Limiter {
	if store == nil || limit <= 0 || window <= 0 {
		return nil
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Limiter{
		store:   store,
		limit:   int64(limit),
		window:  window,
		now:     time.Now,
		logger:  logger,
		metrics: metrics,
	}
}

func (l *Limiter) Allow(ctx context.Context, subject, route string) (time.Duration, bool) {
	if l == nil {
		return 0, true
	}
	now := l.now()
	start := now.Truncate(l.window)
	count, err := l.store.Increment(ctx, subject, start)
	if err != nil {
		l.logger.Warn("ratelimit.store_failed", "route", route, "error", err.Error())
		return 0, true
	}
	if count <= l.limit {
		return 0, true
	}
	l.metrics.RecordChatRateLimited(route)
	return start.Add(l.window).Sub(now), false
}

func RetryAfterSeconds(wait time.Duration) int {
	return max(1, int(math.Ceil(wait.Seconds())))
}

type MemoryStore struct {
	mu     sync.Mutex
	start  time.Time
	counts map[string]int64
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{counts: map[string]int64{}}
}

func (s *MemoryStore) Increment(_ context.Context, subject string, windowStart time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if windowStart.After(s.start) {
		s.start = windowStart
		s.counts = map[string]int64{}
	}
	s.counts[subject]++
	return s.counts[subject], nil
}

package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	appmetrics "github.com/milo-os/assistant/internal/metrics"
	"github.com/milo-os/assistant/internal/testdb"
)

type failingStore struct{}

func (failingStore) Increment(context.Context, string, time.Time) (int64, error) {
	return 0, errors.New("database unavailable")
}

func newTestLimiter(store Store, limit int, window time.Duration, at time.Time, metrics *appmetrics.Metrics) *Limiter {
	l := New(store, limit, window, nil, metrics)
	l.now = func() time.Time { return at }
	return l
}

func TestNewDisabled(t *testing.T) {
	if New(NewMemoryStore(), 0, time.Minute, nil, nil) != nil {
		t.Error("a zero limit built a limiter")
	}
	if New(nil, 10, time.Minute, nil, nil) != nil {
		t.Error("a nil store built a limiter")
	}
	if New(NewMemoryStore(), 10, 0, nil, nil) != nil {
		t.Error("a zero window built a limiter")
	}
}

func TestNilLimiterAllows(t *testing.T) {
	var l *Limiter
	if _, ok := l.Allow(context.Background(), "alice", "chat"); !ok {
		t.Fatal("a nil limiter refused a turn")
	}
}

func TestLimiterRefusesPastTheLimit(t *testing.T) {
	ctx := context.Background()
	metrics := appmetrics.New()
	at := time.Date(2026, 12, 10, 9, 0, 45, 0, time.UTC)
	l := newTestLimiter(NewMemoryStore(), 3, time.Minute, at, metrics)

	for i := range 3 {
		if _, ok := l.Allow(ctx, "alice", "chat"); !ok {
			t.Fatalf("turn %d refused within the limit", i+1)
		}
	}
	wait, ok := l.Allow(ctx, "alice", "chat")
	if ok {
		t.Fatal("turn past the limit was allowed")
	}
	if wait != 15*time.Second {
		t.Errorf("wait = %v, want 15s to the end of the window", wait)
	}
	if got := testutil.ToFloat64(metrics.ChatRateLimited.WithLabelValues("chat")); got != 1 {
		t.Errorf("refusals counted = %v, want 1", got)
	}
	if _, ok := l.Allow(ctx, "bob", "chat"); !ok {
		t.Error("another caller was refused on alice's count")
	}
}

func TestLimiterResetsEachWindow(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 10, 9, 0, 59, 0, time.UTC)
	l := New(NewMemoryStore(), 1, time.Minute, nil, nil)
	l.now = func() time.Time { return at }

	if _, ok := l.Allow(ctx, "alice", "chat"); !ok {
		t.Fatal("first turn refused")
	}
	if _, ok := l.Allow(ctx, "alice", "chat"); ok {
		t.Fatal("second turn in the same window was allowed")
	}
	at = at.Add(time.Second)
	if _, ok := l.Allow(ctx, "alice", "chat"); !ok {
		t.Fatal("first turn of the next window refused")
	}
}

func TestLimiterAllowsWhenTheStoreFails(t *testing.T) {
	l := New(failingStore{}, 1, time.Minute, nil, nil)
	for range 3 {
		if _, ok := l.Allow(context.Background(), "alice", "chat"); !ok {
			t.Fatal("a store failure refused a turn")
		}
	}
}

func TestRetryAfterSeconds(t *testing.T) {
	for _, tc := range []struct {
		wait time.Duration
		want int
	}{
		{0, 1},
		{200 * time.Millisecond, 1},
		{1500 * time.Millisecond, 2},
		{30 * time.Second, 30},
	} {
		if got := RetryAfterSeconds(tc.wait); got != tc.want {
			t.Errorf("RetryAfterSeconds(%v) = %d, want %d", tc.wait, got, tc.want)
		}
	}
}

func TestMemoryStoreConcurrentIncrements(t *testing.T) {
	store := NewMemoryStore()
	testConcurrentIncrements(t, store, store)
}

func TestPostgresStoreSharedAcrossReplicas(t *testing.T) {
	url := testdb.URL(t)
	ctx := context.Background()
	a, err := NewPostgresStore(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := NewPostgresStore(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	testConcurrentIncrements(t, a, b)
}

func TestPostgresStorePrunesPastWindows(t *testing.T) {
	url := testdb.URL(t)
	ctx := context.Background()
	store, err := NewPostgresStore(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	subject := fmt.Sprintf("prune-%d", time.Now().UnixNano())
	past := time.Now().Truncate(time.Minute).Add(-time.Hour)
	if _, err := store.Increment(ctx, subject, past); err != nil {
		t.Fatal(err)
	}

	clock := time.Now().Add(pruneInterval)
	store.prune.now = func() time.Time { return clock }
	current := time.Now().Truncate(time.Minute)
	if n, err := store.Increment(ctx, subject, current); err != nil || n != 1 {
		t.Fatalf("increment in the current window: n=%d err=%v", n, err)
	}

	var rows int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM assistant_chat_rate_limits
		WHERE subject = $1 AND window_start = $2`, subject, past).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatal("a past window's count was not pruned")
	}
}

func testConcurrentIncrements(t *testing.T, a, b Store) {
	t.Helper()
	ctx := context.Background()
	subject := fmt.Sprintf("concurrent-%d", time.Now().UnixNano())
	start := time.Now().Truncate(time.Minute)

	const perStore = 20
	var wg sync.WaitGroup
	errs := make(chan error, 2*perStore)
	for _, store := range []Store{a, b} {
		for range perStore {
			wg.Go(func() {
				if _, err := store.Increment(ctx, subject, start); err != nil {
					errs <- err
				}
			})
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	want := int64(2*perStore + 1)
	got, err := a.Increment(ctx, subject, start)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("count after %d increments = %d, want %d", want-1, got, want)
	}
}

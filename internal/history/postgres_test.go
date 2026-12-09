package history

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/milo-os/assistant/internal/testdb"
)

// TestBuildPoolConfigAppliesBounds pins that the pool is constructed with the
// safety bounds finding #8 requires — a capped MaxConns and a server-side
// statement_timeout — without needing a database. NewPostgresStore pings on
// open, so the config seam is the only place these can be asserted offline.
func TestBuildPoolConfigAppliesBounds(t *testing.T) {
	cfg, err := buildPoolConfig("postgres://user:pw@localhost:5432/db")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxConns != poolMaxConns {
		t.Fatalf("MaxConns = %d, want %d", cfg.MaxConns, poolMaxConns)
	}
	if got := cfg.ConnConfig.RuntimeParams["statement_timeout"]; got != statementTimeout {
		t.Fatalf("statement_timeout = %q, want %q", got, statementTimeout)
	}
}

// TestBuildPoolConfigRespectsOperatorStatementTimeout pins that an operator's
// URL-supplied statement_timeout is not clobbered by our default.
func TestBuildPoolConfigRespectsOperatorStatementTimeout(t *testing.T) {
	cfg, err := buildPoolConfig("postgres://user:pw@localhost:5432/db?statement_timeout=42000")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.ConnConfig.RuntimeParams["statement_timeout"]; got != "42000" {
		t.Fatalf("statement_timeout = %q, want operator value 42000", got)
	}
}

// TestPostgresStoreEnforcesPerConversationCap pins finding #9's Postgres bound:
// once a conversation exceeds maxTurns, the oldest message pairs are deleted at
// append time so only the newest maxTurns survive. Gated on TEST_DATABASE_URL,
// matching the conformance suite; the store's maxTurns is lowered so the test
// stays fast.
func TestPostgresStoreEnforcesPerConversationCap(t *testing.T) {
	url := testdb.URL(t)
	ctx := context.Background()
	s, err := NewPostgresStore(ctx, url, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(s.Close)

	const capTurns = 3
	s.maxTurns = capTurns
	project := "proj-cap-" + uniqueSuffix(t)
	contextID := "ctx-cap-" + uniqueSuffix(t)

	const total = capTurns + 4
	for i := 0; i < total; i++ {
		if err := s.Append(ctx, project, contextID, Turn{
			UserText:      fmt.Sprintf("u%d", i),
			AssistantText: fmt.Sprintf("a%d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}

	turns, err := s.Turns(ctx, project, contextID)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != capTurns {
		t.Fatalf("got %d turns, want cap of %d", len(turns), capTurns)
	}
	// Only the newest `capTurns` turns remain, oldest-first.
	for i, turn := range turns {
		wantIdx := total - capTurns + i
		if turn.UserText != fmt.Sprintf("u%d", wantIdx) {
			t.Fatalf("turn %d = %q, want u%d", i, turn.UserText, wantIdx)
		}
	}
}

// TestPostgresStoreCapsStoredContentLength pins finding #9's content clamp in
// the durable path. Gated on TEST_DATABASE_URL.
func TestPostgresStoreCapsStoredContentLength(t *testing.T) {
	url := testdb.URL(t)
	ctx := context.Background()
	s, err := NewPostgresStore(ctx, url, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(s.Close)

	project := "proj-clamp-" + uniqueSuffix(t)
	contextID := "ctx-clamp-" + uniqueSuffix(t)
	huge := make([]byte, MaxStoredContentLen+4096)
	for i := range huge {
		huge[i] = 'x'
	}
	if err := s.Append(ctx, project, contextID, Turn{UserText: string(huge), AssistantText: string(huge)}); err != nil {
		t.Fatal(err)
	}
	turns, err := s.Turns(ctx, project, contextID)
	if err != nil || len(turns) != 1 {
		t.Fatalf("got %d turns, %v; want 1", len(turns), err)
	}
	if len(turns[0].UserText) != MaxStoredContentLen || len(turns[0].AssistantText) != MaxStoredContentLen {
		t.Fatalf("content not capped: user=%d assistant=%d, want %d",
			len(turns[0].UserText), len(turns[0].AssistantText), MaxStoredContentLen)
	}
}

// TestPostgresStoreMigratesRowsWrittenBeforeTurnStatus pins the upgrade path:
// a database whose messages table predates the status column gets it on open,
// and its existing rows, which were only ever written for completed turns,
// read back as completed and stay in replay. It runs in a schema of its own so
// the old table shape does not collide with the shared one.
func TestPostgresStoreMigratesRowsWrittenBeforeTurnStatus(t *testing.T) {
	url := testdb.URL(t)
	ctx := context.Background()
	schemaName := "legacy_" + strings.ReplaceAll(uniqueSuffix(t), "-", "_")

	admin, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+schemaName+` CASCADE`)
		_ = admin.Close(context.Background())
	})
	if _, err := admin.Exec(ctx, `CREATE SCHEMA `+schemaName); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `SET search_path TO `+schemaName); err != nil {
		t.Fatal(err)
	}
	// Every statement before the status column, then one turn written the
	// way the old Append wrote it.
	for _, stmt := range schema[:len(schema)-1] {
		if _, err := admin.Exec(ctx, stmt); err != nil {
			t.Fatalf("old schema: %v", err)
		}
	}
	if _, err := admin.Exec(ctx,
		`INSERT INTO conversations (project_name, context_id, turn_count) VALUES ('p', 'c', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx,
		`INSERT INTO messages (project_name, context_id, seq, role, content)
		 VALUES ('p', 'c', 1, 'user', 'old question'), ('p', 'c', 2, 'assistant', 'old answer')`); err != nil {
		t.Fatal(err)
	}

	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	s, err := NewPostgresStore(ctx, url+sep+"search_path="+schemaName, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("open on the old schema: %v", err)
	}
	t.Cleanup(s.Close)

	turns, err := s.Turns(ctx, "p", "c")
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 1 || turns[0].UserText != "old question" || turns[0].Status != TurnCompleted {
		t.Fatalf("turns = %+v, want the old turn replayed as completed", turns)
	}
	msgs, err := s.Messages(ctx, "p", "c")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].Status != TurnCompleted || msgs[1].Status != TurnCompleted {
		t.Fatalf("messages = %+v, want both completed", msgs)
	}
	// And the migrated table takes new statuses.
	if err := s.Append(ctx, "p", "c", Turn{UserText: "new", Status: TurnInterrupted}); err != nil {
		t.Fatal(err)
	}
}

// TestPostgresStoreReplayCapCountsOnlyCompletedTurns pins that interrupted
// and failed turns do not use up the replay window: with room for two turns,
// two completed turns followed by three failed ones still replay both.
func TestPostgresStoreReplayCapCountsOnlyCompletedTurns(t *testing.T) {
	url := testdb.URL(t)
	ctx := context.Background()
	s, err := NewPostgresStore(ctx, url, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(s.Close)
	s.maxRecentTurns = 2
	project := "proj-replaycap-" + uniqueSuffix(t)
	contextID := "ctx-replaycap-" + uniqueSuffix(t)

	appendTurns(t, s, project, contextID, 1, 2)
	for i := 0; i < 3; i++ {
		if err := s.Append(ctx, project, contextID, Turn{UserText: fmt.Sprintf("f%d", i), Status: TurnFailed}); err != nil {
			t.Fatal(err)
		}
	}
	turns, err := s.Turns(ctx, project, contextID)
	if err != nil {
		t.Fatal(err)
	}
	if got := userTexts(turns); got != "u1 u2" {
		t.Fatalf("replayed %q, want u1 u2", got)
	}
}

package telemetry

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/roots/wp-packages/internal/db"
)

func setupSpool(t *testing.T) *Spool {
	t.Helper()
	s, err := OpenSpool(t.TempDir() + "/install_spool.db")
	if err != nil {
		t.Fatalf("opening spool: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func newIngester(s *Spool, database *sql.DB) *Ingester {
	return &Ingester{Spool: s, DB: database, DedupeWindowSeconds: 3600, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func spoolEvents(t *testing.T, s *Spool, at time.Time, versions ...string) {
	t.Helper()
	var events []SpoolEvent
	for _, v := range versions {
		events = append(events, SpoolEvent{PackageName: "wp-plugin/akismet", Version: v, IPHash: "ip", UserAgentHash: "ua", ReceivedAt: at})
	}
	if err := s.Append(context.Background(), events); err != nil {
		t.Fatalf("appending to spool: %v", err)
	}
}

func eventCount(t *testing.T, database *sql.DB) int {
	t.Helper()
	var n int
	if err := database.QueryRow(`SELECT COUNT(*) FROM install_events`).Scan(&n); err != nil {
		t.Fatalf("counting install_events: %v", err)
	}
	return n
}

func spoolLen(t *testing.T, s *Spool) int64 {
	t.Helper()
	n, err := s.Len(context.Background())
	if err != nil {
		t.Fatalf("spool length: %v", err)
	}
	return n
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestIngester_MovesSpooledEventsWithReceiveTime(t *testing.T) {
	database := setupTestDB(t)
	s := setupSpool(t)

	received := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	spoolEvents(t, s, received, "1.0", "2.0")
	// Unknown packages are skipped, as the request path always did.
	if err := s.Append(context.Background(), []SpoolEvent{{PackageName: "wp-plugin/nope", Version: "1.0", IPHash: "ip", UserAgentHash: "ua", ReceivedAt: received}}); err != nil {
		t.Fatal(err)
	}

	if err := newIngester(s, database).Drain(context.Background()); err != nil {
		t.Fatalf("drain: %v", err)
	}

	if n := eventCount(t, database); n != 2 {
		t.Fatalf("install_events = %d, want 2", n)
	}
	if n := spoolLen(t, s); n != 0 {
		t.Fatalf("spool still has %d events", n)
	}
	var createdAt string
	_ = database.QueryRow(`SELECT MIN(created_at) FROM install_events`).Scan(&createdAt)
	if createdAt != received.Format(time.RFC3339) {
		t.Errorf("created_at = %s, want receive time %s", createdAt, received.Format(time.RFC3339))
	}
}

func TestIngester_ReplayIsIdempotent(t *testing.T) {
	database := setupTestDB(t)
	s := setupSpool(t)
	in := newIngester(s, database)

	// A crash after the main-database commit but before the spool delete
	// means the same received events get ingested again.
	received := time.Now().UTC().Add(-time.Minute)
	spoolEvents(t, s, received, "1.0", "2.0")
	if err := in.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	spoolEvents(t, s, received, "1.0", "2.0")
	if err := in.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}

	if n := eventCount(t, database); n != 2 {
		t.Fatalf("install_events = %d after replay, want 2", n)
	}
}

func TestIngester_KeepsEventsThroughLockAndErrors(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/test.db"
	database := setupTestDBAt(t, path)
	s := setupSpool(t)

	// Another process holds the main database's write lock.
	other, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	holder, err := other.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		newIngester(s, database).Run(runCtx)
	}()
	t.Cleanup(func() { stop(); <-done })

	spoolEvents(t, s, time.Now(), "1.0")
	time.Sleep(300 * time.Millisecond)
	if n := spoolLen(t, s); n != 1 {
		t.Fatalf("event should stay spooled while the main database is locked, spool = %d", n)
	}
	_ = holder.Rollback()
	waitFor(t, "event ingested after lock released", func() bool { return eventCount(t, database) == 1 })

	// Inserts fail outright (table missing): events stay spooled and are
	// retried, never dropped.
	if _, err := other.Exec(`ALTER TABLE install_events RENAME TO install_events_away`); err != nil {
		t.Fatal(err)
	}
	spoolEvents(t, s, time.Now(), "2.0", "3.0")
	time.Sleep(300 * time.Millisecond)
	if n := spoolLen(t, s); n != 2 {
		t.Fatalf("events should stay spooled while inserts fail, spool = %d", n)
	}
	if _, err := other.Exec(`ALTER TABLE install_events_away RENAME TO install_events`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "events ingested after recovery", func() bool { return eventCount(t, database) == 3 && spoolLen(t, s) == 0 })
}

func TestSpool_IDsNotReusedAcrossIngesters(t *testing.T) {
	ctx := context.Background()
	database := setupTestDB(t)
	s := setupSpool(t)

	// Ingester A reads a batch, then stalls (e.g. waiting for the main
	// database's write lock).
	spoolEvents(t, s, time.Now(), "1.0", "2.0")
	stale, err := s.peek(ctx, ingestBatchSize)
	if err != nil {
		t.Fatal(err)
	}

	// Ingester B ingests and empties the spool; then a new event arrives.
	if err := newIngester(s, database).Drain(ctx); err != nil {
		t.Fatal(err)
	}
	spoolEvents(t, s, time.Now(), "3.0")

	// A finishes and removes what it read. The new event must survive.
	if err := s.remove(ctx, stale[len(stale)-1].id); err != nil {
		t.Fatal(err)
	}
	if n := spoolLen(t, s); n != 1 {
		t.Fatalf("spool = %d after stale remove, want 1 (the new event)", n)
	}
	if err := newIngester(s, database).Drain(ctx); err != nil {
		t.Fatal(err)
	}
	if n := eventCount(t, database); n != 3 {
		t.Fatalf("install_events = %d, want 3", n)
	}
}

func TestIngester_RecordsInstallsForPackagesClosedSinceReceipt(t *testing.T) {
	database := setupTestDB(t)
	s := setupSpool(t)

	spoolEvents(t, s, time.Now(), "1.0")
	// The package is closed after the install was received but before ingest.
	if _, err := database.Exec(`UPDATE packages SET is_active = 0 WHERE name = 'akismet'`); err != nil {
		t.Fatal(err)
	}
	if err := newIngester(s, database).Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := eventCount(t, database); n != 1 {
		t.Fatalf("install_events = %d, want 1", n)
	}
}

func TestIngester_JunkOnlyBatchSkipsWriteLock(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/test.db"
	database := setupTestDBAt(t, path)
	s := setupSpool(t)

	// Another process holds the main database's write lock.
	other, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	holder, err := other.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()

	if err := s.Append(ctx, []SpoolEvent{{PackageName: "wp-plugin/nope", Version: "1.0", IPHash: "ip", UserAgentHash: "ua", ReceivedAt: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	drainCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := newIngester(s, database).Drain(drainCtx); err != nil {
		t.Fatalf("a batch of unknown names should drain without the write lock: %v", err)
	}
	if n := spoolLen(t, s); n != 0 {
		t.Fatalf("spool = %d, want 0", n)
	}
}

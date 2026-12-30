package telemetry

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/roots/wp-packages/internal/db"
)

func addEvent(t *testing.T, database *sql.DB, version, hash string, at time.Time) {
	t.Helper()
	if _, err := database.Exec(`INSERT INTO install_events (package_id, version, ip_hash, user_agent_hash, dedupe_bucket, dedupe_hash, created_at) VALUES (1, ?, 'a', 'b', 1, ?, ?)`,
		version, hash, at.UTC().Format(time.RFC3339)); err != nil {
		t.Fatalf("inserting event %s: %v", hash, err)
	}
}

func queryInt(t *testing.T, database *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := database.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func setDailyBatchSize(t *testing.T, n int64) {
	t.Helper()
	orig := dailyBatchSize
	dailyBatchSize = n
	t.Cleanup(func() { dailyBatchSize = orig })
}

func TestAggregateInstalls_DailyCountsByDayAndVersion(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	day := time.Now().UTC().AddDate(0, 0, -5).Truncate(24 * time.Hour)
	addEvent(t, database, "5.0", "h1", day)
	addEvent(t, database, "5.0", "h2", day.Add(24*time.Hour-time.Second))
	addEvent(t, database, "5.1", "h3", day)
	addEvent(t, database, "5.0", "h4", day.Add(24*time.Hour))

	check := func(d time.Time, version string, want int) {
		t.Helper()
		got := queryInt(t, database, `SELECT COALESCE(SUM(installs), 0) FROM daily_installs WHERE package_id = 1 AND day = ? AND version = ?`, d.Format("2006-01-02"), version)
		if got != want {
			t.Errorf("%s %s = %d, want %d", d.Format("2006-01-02"), version, got, want)
		}
	}
	// The second run has nothing new and must not change anything.
	for range 2 {
		if _, err := AggregateInstalls(ctx, database); err != nil {
			t.Fatalf("aggregate: %v", err)
		}
		check(day, "5.0", 2)
		check(day, "5.1", 1)
		check(day.AddDate(0, 0, 1), "5.0", 1)
	}

	// New events add to the existing row.
	addEvent(t, database, "5.0", "h5", day)
	if _, err := AggregateInstalls(ctx, database); err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	check(day, "5.0", 3)
}

// On the first run after the upgrade, monthly_installs has already counted
// the existing events and daily_installs is empty.
func TestAggregateInstalls_DailyCatchesUpInBatches(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()
	setDailyBatchSize(t, 3)

	at := time.Now().Add(-24 * time.Hour)
	for i := range 10 {
		addEvent(t, database, "5.0", fmt.Sprint("h", i), at)
	}
	if _, err := database.Exec(`
		INSERT INTO monthly_installs (package_id, month, installs) SELECT 1, strftime('%Y-%m', MIN(created_at)), COUNT(*) FROM install_events;
		INSERT INTO site_meta (key, value) VALUES ('aggregate_watermark', '10')`); err != nil {
		t.Fatalf("seeding monthly state: %v", err)
	}

	result, err := AggregateInstalls(ctx, database)
	if err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	batches := 0
	for _, s := range result.Steps {
		if s.Name == "daily" {
			batches++
		}
	}
	if batches != 4 {
		t.Errorf("daily batches = %d, want 4", batches)
	}
	if n := queryInt(t, database, `SELECT SUM(installs) FROM daily_installs`); n != 10 {
		t.Errorf("daily installs = %d, want 10", n)
	}
	if n := queryInt(t, database, `SELECT SUM(installs) FROM monthly_installs`); n != 10 {
		t.Errorf("monthly installs = %d, want 10 (already counted)", n)
	}
}

func TestAggregateInstalls_ConcurrentRunsCountOnce(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/test.db"
	database := setupTestDBAt(t, path)
	setDailyBatchSize(t, 7)

	at := time.Now().Add(-24 * time.Hour)
	for i := range 20 {
		addEvent(t, database, "5.0", fmt.Sprint("h", i), at)
	}

	// Hold the write lock so both runs are waiting on it together.
	holderDB, err := db.Open(path)
	if err != nil {
		t.Fatalf("opening holder: %v", err)
	}
	t.Cleanup(func() { _ = holderDB.Close() })
	holder, err := holderDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin holder: %v", err)
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		conn, err := db.Open(path)
		if err != nil {
			t.Fatalf("opening connection: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		wg.Go(func() { _, errs[i] = AggregateInstalls(ctx, conn) })
	}
	time.Sleep(200 * time.Millisecond)
	_ = holder.Rollback()
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			t.Fatalf("aggregate: %v", err)
		}
	}
	for _, table := range []string{"monthly_installs", "daily_installs"} {
		if n := queryInt(t, database, `SELECT SUM(installs) FROM `+table); n != 20 {
			t.Errorf("%s = %d, want 20 (one per event)", table, n)
		}
	}
}

func TestAggregateInstalls_PruneKeepsNewestEvent(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	old := time.Now().AddDate(0, 0, -retentionDays-10)
	addEvent(t, database, "5.0", "h1", old)
	addEvent(t, database, "5.0", "h2", old)
	if _, err := AggregateInstalls(ctx, database); err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	if n := queryInt(t, database, `SELECT COUNT(*) FROM install_events`); n != 1 {
		t.Errorf("events after prune = %d, want 1 (the newest)", n)
	}

	// Had the newest been pruned, this event would reuse a counted ID.
	addEvent(t, database, "5.1", "h3", time.Now())
	if _, err := AggregateInstalls(ctx, database); err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	for _, table := range []string{"monthly_installs", "daily_installs"} {
		if n := queryInt(t, database, `SELECT SUM(installs) FROM `+table); n != 3 {
			t.Errorf("%s = %d, want 3 (history kept, new event counted)", table, n)
		}
	}
}

func inTx(t *testing.T, database *sql.DB, fn func(tx *sql.Tx) error) {
	t.Helper()
	tx, err := database.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		t.Fatalf("in transaction: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

func TestPruneEvents_KeepsUncountedEvents(t *testing.T) {
	for _, tc := range []struct {
		name           string
		monthly, daily int64
	}{
		{"daily behind", 4, 2},
		{"monthly behind", 2, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := setupTestDB(t)
			ctx := context.Background()
			old := time.Now().AddDate(0, 0, -retentionDays-10)
			for i := range 4 {
				addEvent(t, database, "5.0", fmt.Sprint("h", i), old)
			}
			inTx(t, database, func(tx *sql.Tx) error {
				if err := saveWatermark(ctx, tx, metaKeyWatermark, tc.monthly); err != nil {
					return err
				}
				if err := saveWatermark(ctx, tx, metaKeyDailyWatermark, tc.daily); err != nil {
					return err
				}
				_, err := pruneEvents(ctx, tx, time.Now().UTC().Format(time.RFC3339))
				return err
			})
			if n := queryInt(t, database, `SELECT COUNT(*) FROM install_events WHERE id IN (3, 4)`); n != 2 {
				t.Errorf("uncounted events left = %d, want 2", n)
			}
			if n := queryInt(t, database, `SELECT COUNT(*) FROM install_events`); n != 2 {
				t.Errorf("events left = %d, want 2 (counted ones pruned)", n)
			}
		})
	}
}

func TestAggregateInstalls_DailyResumesInterruptedCatchUp(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()
	setDailyBatchSize(t, 3)
	for i := range 10 {
		addEvent(t, database, "5.0", fmt.Sprint("h", i), time.Now().Add(-24*time.Hour))
	}

	// One batch commits, then the next is rolled back partway.
	inTx(t, database, func(tx *sql.Tx) error {
		_, err := aggregateDailyBatch(ctx, tx)
		return err
	})
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := aggregateDailyBatch(ctx, tx); err != nil {
		t.Fatalf("second batch: %v", err)
	}
	_ = tx.Rollback()
	if n := queryInt(t, database, `SELECT SUM(installs) FROM daily_installs`); n != 3 {
		t.Fatalf("daily installs after interruption = %d, want 3", n)
	}

	if _, err := AggregateInstalls(ctx, database); err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	if n := queryInt(t, database, `SELECT SUM(installs) FROM daily_installs`); n != 10 {
		t.Errorf("daily installs = %d, want 10", n)
	}
}

// A concurrent run can count a package's first install after this run listed
// the package as stale.
func TestResetStaleTotals_SkipsPackageCountedSince(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()
	if _, err := database.Exec(`
		UPDATE packages SET wp_packages_installs_total = 1, last_installed_at = '2026-12-01T00:00:00Z';
		INSERT INTO monthly_installs (package_id, month, installs) VALUES (1, '2026-12', 1);
		CREATE TEMP TABLE reset_total_ids AS SELECT id FROM packages`); err != nil {
		t.Fatalf("seeding: %v", err)
	}
	inTx(t, database, func(tx *sql.Tx) error { return resetStaleTotals(ctx, tx) })
	if n := queryInt(t, database, `SELECT COUNT(*) FROM packages WHERE id = 1 AND last_installed_at IS NOT NULL`); n != 1 {
		t.Error("package 1 has installs and must keep last_installed_at")
	}
	if n := queryInt(t, database, `SELECT COUNT(*) FROM packages WHERE id = 2 AND last_installed_at IS NULL`); n != 1 {
		t.Error("package 2 has no installs and should be reset")
	}
}

func TestAggregateInstalls_DailyKeepsPackagesSeparate(t *testing.T) {
	database := setupTestDB(t)
	at := time.Now().Add(-24 * time.Hour)
	for i := range 3 {
		addEvent(t, database, "5.0", fmt.Sprint("h", i), at)
	}
	if _, err := database.Exec(`UPDATE install_events SET package_id = 2 WHERE id = 3`); err != nil {
		t.Fatalf("moving event: %v", err)
	}
	if _, err := AggregateInstalls(context.Background(), database); err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	for pkg, want := range map[int]int{1: 2, 2: 1} {
		if n := queryInt(t, database, `SELECT COALESCE(SUM(installs), 0) FROM daily_installs WHERE package_id = ?`, pkg); n != want {
			t.Errorf("package %d = %d, want %d", pkg, n, want)
		}
	}
}

// Both runs start their first daily batch while the write lock is held, so a
// watermark read outside the transaction would be stale for one of them.
func TestAggregateDaily_ConcurrentBatchesCountOnce(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/test.db"
	database := setupTestDBAt(t, path)
	for i := range 20 {
		addEvent(t, database, "5.0", fmt.Sprint("h", i), time.Now().Add(-24*time.Hour))
	}

	holder, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin holder: %v", err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		other, err := db.Open(path)
		if err != nil {
			t.Fatalf("opening connection: %v", err)
		}
		t.Cleanup(func() { _ = other.Close() })
		conn, err := other.Conn(ctx)
		if err != nil {
			t.Fatalf("acquiring connection: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		wg.Go(func() { errs[i] = aggregateDaily(ctx, &stepRecorder{conn: conn}) })
	}
	time.Sleep(200 * time.Millisecond)
	_ = holder.Rollback()
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			t.Fatalf("aggregate daily: %v", err)
		}
	}
	if n := queryInt(t, database, `SELECT SUM(installs) FROM daily_installs`); n != 20 {
		t.Errorf("daily installs = %d, want 20 (one per event)", n)
	}
}

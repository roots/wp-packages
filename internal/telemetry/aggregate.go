package telemetry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/roots/wp-packages/internal/packages"
)

const (
	// metaKeyWatermark is the site_meta key for the last event ID counted in
	// monthly_installs.
	metaKeyWatermark = "aggregate_watermark"

	// metaKeyDailyWatermark is the same for daily_installs. It is separate so
	// that a binary that doesn't know about daily_installs (one still running
	// during a deploy, or after a rollback) can't move it past events that
	// were never counted there.
	metaKeyDailyWatermark = "aggregate_daily_watermark"

	// dailyBatchPause separates daily_installs batches so other writers can
	// take the write lock in between.
	dailyBatchPause = 100 * time.Millisecond

	// retentionDays controls how long raw events are kept after aggregation.
	// Must be > 30 so the 30d window query has full data. Set conservatively
	// high since incremental aggregation decouples retention from performance.
	retentionDays = 365
)

// dailyBatchSize bounds how many event IDs one daily_installs transaction
// covers, and so how long it holds the write lock. A variable for tests.
var dailyBatchSize int64 = 50_000

// AggregateResult holds the outcome of an aggregation run.
type AggregateResult struct {
	PackagesUpdated int64
	PackagesReset   int64
	EventsPruned    int64
	Steps           []StepTiming
}

// StepTiming records how long one aggregation step took. For steps that write
// to the main database, LockWait is the time spent waiting for the write lock
// and Duration is how long the lock was then held (exec + commit) — i.e. how
// long every other writer (pipeline, server, check-status) was blocked.
type StepTiming struct {
	Name     string
	Write    bool
	Failed   bool // the write lock couldn't be acquired
	LockWait time.Duration
	Duration time.Duration
}

// AggregateInstalls incrementally aggregates install events into monthly_installs
// and daily_installs and recomputes per-package counters. Only events newer than the stored watermark
// are processed, keeping runtime proportional to new events rather than total history.
//
// Each write runs in its own short transaction rather than one long one, so the
// write lock is released between steps and other processes can interleave.
func AggregateInstalls(ctx context.Context, db *sql.DB) (AggregateResult, error) {
	now := time.Now().UTC()
	thirtyDaysAgo := now.AddDate(0, 0, -30).Format(time.RFC3339)
	retentionCutoff := now.AddDate(0, 0, -retentionDays).Format(time.RFC3339)

	// Everything below runs on one connection: the TEMP tables used by the
	// counter recompute are per-connection.
	conn, err := db.Conn(ctx)
	if err != nil {
		return AggregateResult{}, fmt.Errorf("acquiring connection: %w", err)
	}
	defer func() { _ = conn.Close() }()

	r := &stepRecorder{conn: conn}
	var result AggregateResult
	// Return the steps that ran even on failure: a step that timed out
	// waiting for the write lock is exactly what the timings are for.
	fail := func(err error) (AggregateResult, error) {
		return AggregateResult{Steps: r.steps}, err
	}

	// 1. Incrementally upsert monthly counts and update last_installed_at
	//    from new events only.
	if err := r.write(ctx, "incremental", func(tx *sql.Tx) error {
		return aggregateMonthly(ctx, tx)
	}); err != nil {
		return fail(err)
	}

	// 2. Recompute per-package total and 30d counters.
	if err := recomputeCounters(ctx, r, thirtyDaysAgo, &result); err != nil {
		return fail(err)
	}

	// 3. Catch daily_installs up with new events. The first run after the
	//    table is created works through the whole event history here.
	if err := aggregateDaily(ctx, r); err != nil {
		return fail(err)
	}

	// 4. Prune old events beyond the retention window
	if err := r.write(ctx, "prune", func(tx *sql.Tx) error {
		var err error
		result.EventsPruned, err = pruneEvents(ctx, tx, retentionCutoff)
		return err
	}); err != nil {
		return fail(err)
	}

	// 5. Refresh site-wide stats
	if err := r.write(ctx, "refresh_site_stats", func(tx *sql.Tx) error {
		return packages.RefreshSiteStats(ctx, tx)
	}); err != nil {
		return fail(err)
	}

	result.Steps = r.steps
	return result, nil
}

// aggregateMonthly adds events past the monthly watermark to monthly_installs
// and advances the watermark. It must run in a single write transaction that
// also covers reading the watermark: a crash or a concurrent run then can't
// count an event twice.
func aggregateMonthly(ctx context.Context, tx *sql.Tx) error {
	watermark, err := readWatermark(ctx, tx, metaKeyWatermark)
	if err != nil {
		return err
	}
	newWatermark, err := maxEventID(ctx, tx)
	if err != nil {
		return err
	}
	if newWatermark <= watermark {
		return nil
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO monthly_installs (package_id, month, installs)
		SELECT package_id,
			strftime('%Y-%m', created_at, 'utc') AS month,
			COUNT(*) AS installs
		FROM install_events
		WHERE id > ? AND id <= ?
		GROUP BY package_id, strftime('%Y-%m', created_at, 'utc')
		ON CONFLICT(package_id, month) DO UPDATE SET installs = installs + excluded.installs`,
		watermark, newWatermark); err != nil {
		return fmt.Errorf("upserting monthly installs: %w", err)
	}

	// Update last_installed_at only if we have a newer timestamp
	if _, err := tx.ExecContext(ctx, `
		UPDATE packages SET last_installed_at = sub.last_at
		FROM (
			SELECT package_id, MAX(created_at) AS last_at
			FROM install_events
			WHERE id > ? AND id <= ?
			GROUP BY package_id
		) sub
		WHERE packages.id = sub.package_id
		AND (packages.last_installed_at IS NULL OR sub.last_at > packages.last_installed_at)`,
		watermark, newWatermark); err != nil {
		return fmt.Errorf("updating last_installed_at: %w", err)
	}

	return saveWatermark(ctx, tx, metaKeyWatermark, newWatermark)
}

// aggregateDaily adds events past the daily watermark to daily_installs, one
// bounded transaction per batch. Each batch saves its progress, so an
// interrupted catch-up resumes where it stopped.
func aggregateDaily(ctx context.Context, r *stepRecorder) error {
	for {
		var more bool
		if err := r.write(ctx, "daily", func(tx *sql.Tx) error {
			var err error
			more, err = aggregateDailyBatch(ctx, tx)
			return err
		}); err != nil {
			return err
		}
		if !more {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(dailyBatchPause):
		}
	}
}

// aggregateDailyBatch counts one batch and reports whether events remain.
// Like aggregateMonthly, it reads the watermark inside the transaction.
func aggregateDailyBatch(ctx context.Context, tx *sql.Tx) (more bool, err error) {
	watermark, err := readWatermark(ctx, tx, metaKeyDailyWatermark)
	if err != nil {
		return false, err
	}
	newest, err := maxEventID(ctx, tx)
	if err != nil {
		return false, err
	}
	if newest <= watermark {
		return false, nil
	}

	end := min(watermark+dailyBatchSize, newest)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO daily_installs (package_id, day, version, installs)
		SELECT package_id,
			strftime('%Y-%m-%d', created_at) AS day,
			version,
			COUNT(*) AS installs
		FROM install_events
		WHERE id > ? AND id <= ?
		GROUP BY package_id, strftime('%Y-%m-%d', created_at), version
		ON CONFLICT(package_id, day, version) DO UPDATE SET installs = installs + excluded.installs`,
		watermark, end); err != nil {
		return false, fmt.Errorf("upserting daily installs: %w", err)
	}
	if err := saveWatermark(ctx, tx, metaKeyDailyWatermark, end); err != nil {
		return false, err
	}
	return end < newest, nil
}

// pruneEvents deletes events created before cutoff, but only those already
// counted in both monthly_installs and daily_installs. The newest event always
// stays: without AUTOINCREMENT, deleting it would let SQLite reuse its ID, and
// the event that got it would fall below the watermarks and go uncounted.
func pruneEvents(ctx context.Context, tx *sql.Tx, cutoff string) (int64, error) {
	monthly, err := readWatermark(ctx, tx, metaKeyWatermark)
	if err != nil {
		return 0, err
	}
	daily, err := readWatermark(ctx, tx, metaKeyDailyWatermark)
	if err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `
		DELETE FROM install_events
		WHERE created_at < ? AND id <= ?
		AND id < (SELECT MAX(id) FROM install_events)`,
		cutoff, min(monthly, daily))
	if err != nil {
		return 0, fmt.Errorf("pruning old events: %w", err)
	}
	return res.RowsAffected()
}

// resetStaleTotals zeroes the packages listed in temp.reset_total_ids. That
// list is built before the write lock is taken, so it rechecks
// monthly_installs: a concurrent run may have counted a package's first
// install since, and last_installed_at would not be set again until the next.
func resetStaleTotals(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE packages SET
			wp_packages_installs_total = 0,
			last_installed_at = NULL
		WHERE id IN (SELECT id FROM temp.reset_total_ids)
		AND (wp_packages_installs_total > 0 OR last_installed_at IS NOT NULL)
		AND NOT EXISTS (SELECT 1 FROM monthly_installs m WHERE m.package_id = packages.id)`); err != nil {
		return fmt.Errorf("resetting stale total counts: %w", err)
	}
	return nil
}

// recomputeCounters refreshes wp_packages_installs_total (from
// monthly_installs) and wp_packages_installs_30d (from install_events).
//
// SQLite takes the database write lock as soon as an UPDATE starts, so an
// UPDATE ... FROM (aggregate subquery) holds that lock for the whole scan and
// GROUP BY. Instead the aggregates are computed into TEMP tables first, which
// only needs a WAL read snapshot of the main database, and the UPDATEs then
// touch only rows whose value actually changed, keeping both the lock window
// and the WAL small.
//
// The reset steps' candidate rows are found the same way. Their filters are on
// counter columns stored after versions_json, so evaluating them means reading
// every row's overflow pages (~the whole table, seconds on production); done
// under the write lock that blocked every other writer for that long.
func recomputeCounters(ctx context.Context, r *stepRecorder, thirtyDaysAgo string, result *AggregateResult) error {
	dropTemp := func() {
		_, _ = r.conn.ExecContext(context.WithoutCancel(ctx), `DROP TABLE IF EXISTS temp.agg_totals`)
		_, _ = r.conn.ExecContext(context.WithoutCancel(ctx), `DROP TABLE IF EXISTS temp.agg_30d`)
		_, _ = r.conn.ExecContext(context.WithoutCancel(ctx), `DROP TABLE IF EXISTS temp.reset_total_ids`)
		_, _ = r.conn.ExecContext(context.WithoutCancel(ctx), `DROP TABLE IF EXISTS temp.reset_30d_ids`)
	}
	dropTemp()
	defer dropTemp()

	// Read-only against main: no write lock held while aggregating.
	if err := r.read(ctx, "aggregate_totals", `
		CREATE TEMP TABLE agg_totals AS
		SELECT package_id, SUM(installs) AS total
		FROM monthly_installs
		GROUP BY package_id`); err != nil {
		return fmt.Errorf("aggregating total installs: %w", err)
	}
	if err := r.read(ctx, "aggregate_30d", `
		CREATE TEMP TABLE agg_30d AS
		SELECT package_id, COUNT(*) AS recent
		FROM install_events
		WHERE created_at >= ?
		GROUP BY package_id`, thirtyDaysAgo); err != nil {
		return fmt.Errorf("aggregating 30d installs: %w", err)
	}

	// Packages whose counters should drop to zero. update_totals/update_30d
	// only touch packages that are in agg_totals/agg_30d, so these sets don't
	// change between here and the reset writes below.
	if err := r.read(ctx, "find_reset_totals", `
		CREATE TEMP TABLE reset_total_ids AS
		SELECT id FROM packages
		WHERE (wp_packages_installs_total > 0 OR last_installed_at IS NOT NULL)
		AND id NOT IN (SELECT package_id FROM temp.agg_totals)`); err != nil {
		return fmt.Errorf("finding stale total counts: %w", err)
	}
	if err := r.read(ctx, "find_reset_30d", `
		CREATE TEMP TABLE reset_30d_ids AS
		SELECT id FROM packages
		WHERE wp_packages_installs_30d > 0
		AND id NOT IN (SELECT package_id FROM temp.agg_30d)`); err != nil {
		return fmt.Errorf("finding stale 30d counts: %w", err)
	}

	if err := r.write(ctx, "update_totals", func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE packages SET wp_packages_installs_total = t.total
			FROM temp.agg_totals t
			WHERE packages.id = t.package_id
			AND packages.wp_packages_installs_total IS NOT t.total`)
		if err != nil {
			return fmt.Errorf("updating total installs: %w", err)
		}
		result.PackagesUpdated, _ = res.RowsAffected()
		return nil
	}); err != nil {
		return err
	}

	// Reset totals for packages with no monthly data
	if err := r.write(ctx, "reset_totals", func(tx *sql.Tx) error {
		return resetStaleTotals(ctx, tx)
	}); err != nil {
		return err
	}

	if err := r.write(ctx, "update_30d", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE packages SET wp_packages_installs_30d = r.recent
			FROM temp.agg_30d r
			WHERE packages.id = r.package_id
			AND packages.wp_packages_installs_30d IS NOT r.recent`); err != nil {
			return fmt.Errorf("updating 30d installs: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	// Reset 30d for packages with no recent events
	return r.write(ctx, "reset_30d", func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE packages SET wp_packages_installs_30d = 0
			WHERE id IN (SELECT id FROM temp.reset_30d_ids)
			AND wp_packages_installs_30d > 0`)
		if err != nil {
			return fmt.Errorf("resetting stale 30d counts: %w", err)
		}
		result.PackagesReset, _ = res.RowsAffected()
		return nil
	})
}

// stepRecorder runs aggregation steps on a single connection and records
// their timings.
type stepRecorder struct {
	conn  *sql.Conn
	steps []StepTiming
}

// read runs a statement that doesn't write to the main database (e.g. filling
// a TEMP table) and records its duration.
func (r *stepRecorder) read(ctx context.Context, name, query string, args ...any) error {
	start := time.Now()
	if _, err := r.conn.ExecContext(ctx, query, args...); err != nil {
		return err
	}
	r.steps = append(r.steps, StepTiming{Name: name, Duration: time.Since(start)})
	return nil
}

// write runs fn in its own transaction and records the time spent waiting for
// the write lock separately from the time it was held. The DSN's
// _txlock=immediate makes BeginTx issue BEGIN IMMEDIATE, so the write lock is
// acquired (or waited for) inside BeginTx.
func (r *stepRecorder) write(ctx context.Context, name string, fn func(tx *sql.Tx) error) error {
	start := time.Now()
	tx, err := r.conn.BeginTx(ctx, nil)
	if err != nil {
		wait := time.Since(start)
		r.steps = append(r.steps, StepTiming{Name: name, Write: true, Failed: true, LockWait: wait})
		return fmt.Errorf("%s: beginning transaction after %v: %w", name, wait.Round(time.Millisecond), err)
	}
	defer func() { _ = tx.Rollback() }()
	acquired := time.Now()

	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s: committing: %w", name, err)
	}

	r.steps = append(r.steps, StepTiming{
		Name:     name,
		Write:    true,
		LockWait: acquired.Sub(start),
		Duration: time.Since(acquired),
	})
	return nil
}

func maxEventID(ctx context.Context, tx *sql.Tx) (int64, error) {
	var id int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(id), 0) FROM install_events`,
	).Scan(&id); err != nil {
		return 0, fmt.Errorf("reading max event id: %w", err)
	}
	return id, nil
}

// readWatermark returns the event ID stored under key, or 0 if there is none.
func readWatermark(ctx context.Context, tx *sql.Tx, key string) (int64, error) {
	var val string
	err := tx.QueryRowContext(ctx, `SELECT value FROM site_meta WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("reading %s: %w", key, err)
	}
	n, err := strconv.ParseInt(val, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parsing %s %q: %w", key, val, err)
	}
	return n, nil
}

func saveWatermark(ctx context.Context, tx *sql.Tx, key string, id int64) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO site_meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, strconv.FormatInt(id, 10)); err != nil {
		return fmt.Errorf("saving %s: %w", key, err)
	}
	return nil
}
